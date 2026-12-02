package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"helpdesk/internal/audit"
)

// Certification statuses of a series' active version, for a model.
const (
	certTrusted     = "TRUSTED"     // every cert on this version earns the gate's trust
	certNotTrusted  = "NOT TRUSTED" // certified on this version, but a cert fails (unstable, dirty, inconsistent)
	certStale       = "STALE"       // the certs on record were earned on another version
	certUncertified = "UNCERTIFIED" // no cert on record at all
	certOtherModel  = "OTHER MODEL" // certs exist, for other models only: the gate looks up the current one
)

// certStatusRank sorts the worst first.
var certStatusRank = map[string]int{certNotTrusted: 0, certStale: 1, certUncertified: 2, certOtherModel: 3, certTrusted: 4}

// seriesCert is one active playbook version and whether it has a cert that covers it.
type seriesCert struct {
	SeriesID string
	Version  string
	Source   string
	Status   string
	Detail   []string
	Faults   []string // catalog faults that name the series as their diagnosis or remediation playbook
}

// assessSeriesCerts says, for each active playbook version, whether the certs on record
// cover it for a model. A cert covers a version only when it was earned on that version:
// a cert on another version is STALE, not trusted. The trust gate itself does not compare
// versions today (it looks certs up by series and model); this is the check it does not make.
func assessSeriesCerts(active []playbookRef, certs []audit.FaultStabilityCert, cat *Catalog, model string) []seriesCert {
	var out []seriesCert
	for _, pb := range active {
		sc := seriesCert{SeriesID: pb.SeriesID, Version: pb.Version, Source: pb.Source}
		if cat != nil {
			for _, f := range faultsForSeries(cat, pb.SeriesID, nil) {
				sc.Faults = append(sc.Faults, f.ID)
			}
			sort.Strings(sc.Faults)
		}
		var forModel, otherModels []audit.FaultStabilityCert
		for _, c := range certs {
			if c.PlaybookSeriesID != pb.SeriesID {
				continue
			}
			if c.DiagnosisModel == model {
				forModel = append(forModel, c)
			} else {
				otherModels = append(otherModels, c)
			}
		}
		sort.SliceStable(forModel, func(i, j int) bool { return forModel[i].FaultID < forModel[j].FaultID })

		switch {
		case len(forModel) == 0 && len(otherModels) > 0:
			sc.Status = certOtherModel
			sc.Detail = append(sc.Detail, fmt.Sprintf("certs exist for %d other model(s) only", len(otherModels)))
		case len(forModel) == 0:
			sc.Status = certUncertified
		default:
			sc.Status = certTrusted
			for _, c := range forModel {
				switch {
				case c.PlaybookVersion == "":
					sc.Status = worseOf(sc.Status, certStale)
					sc.Detail = append(sc.Detail, fmt.Sprintf("%s: cert predates version tracking", c.FaultID))
				case c.PlaybookVersion != pb.Version:
					sc.Status = worseOf(sc.Status, certStale)
					sc.Detail = append(sc.Detail, fmt.Sprintf("%s: earned on %s", c.FaultID, c.PlaybookVersion))
				case !c.EarnsTrust():
					sc.Status = worseOf(sc.Status, certNotTrusted)
					sc.Detail = append(sc.Detail, fmt.Sprintf("%s: %s", c.FaultID, whyNotTrusted(c)))
				}
			}
		}
		out = append(out, sc)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := certStatusRank[out[i].Status], certStatusRank[out[j].Status]; ri != rj {
			return ri < rj
		}
		return out[i].SeriesID < out[j].SeriesID
	})
	return out
}

func worseOf(a, b string) string {
	if certStatusRank[b] < certStatusRank[a] {
		return b
	}
	return a
}

// whyNotTrusted names what a cert on the active version lacks.
func whyNotTrusted(c audit.FaultStabilityCert) string {
	var why []string
	if !c.IsStable {
		why = append(why, "UNSTABLE")
	}
	if !c.IsClean {
		why = append(why, "DIRTY")
	}
	if !c.AttributionConsistent {
		why = append(why, "attribution inconsistent")
	}
	if len(why) == 0 {
		return "does not earn trust"
	}
	return strings.Join(why, ", ")
}

func formatSeriesCerts(rows []seriesCert, model string, problemsOnly bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Certification of the active playbooks (model %s)\n\n", model)
	fmt.Fprintf(&b, "%-40s %-8s %-12s %s\n", "SERIES", "VERSION", "STATUS", "FAULTS THAT NAME IT / DETAIL")
	trusted := 0
	shown := 0
	for _, r := range rows {
		if r.Status == certTrusted {
			trusted++
			if problemsOnly {
				continue
			}
		}
		shown++
		faults := strings.Join(r.Faults, ", ")
		if faults == "" {
			faults = "(no catalog fault names it: it can be certified only as a hop of another fault's chain)"
		}
		fmt.Fprintf(&b, "%-40s %-8s %-12s %s\n", r.SeriesID, r.Version, r.Status, faults)
		for _, d := range r.Detail {
			fmt.Fprintf(&b, "%-62s %s\n", "", d)
		}
	}
	if shown == 0 {
		b.WriteString("  (none)\n")
	}
	fmt.Fprintf(&b, "\n%d of %d active series are trusted for this model; %d are not.\n", trusted, len(rows), len(rows)-trusted)
	b.WriteString("A cert covers a version only when it was earned on it: certify with `faulttest vault certify <series>`.\n")
	return b.String()
}

func vaultUncertified(args []string) {
	fs := flag.NewFlagSet("vault uncertified", flag.ExitOnError)
	var problems bool
	fs.BoolVar(&problems, "problems", false, "Show only the series that are not trusted")
	cfg := loadConfig(fs, args)
	if cfg.GatewayURL == "" {
		fmt.Fprintln(os.Stderr, "Error: --gateway URL is required for vault uncertified")
		os.Exit(1)
	}
	if cfg.DiagnosisModel == "" {
		fmt.Fprintln(os.Stderr, "Error: the model is unknown: certs are kept per model, pass --agent-model or set HELPDESK_MODEL_NAME")
		os.Exit(1)
	}
	if err := printUncertified(os.Stdout, cfg, problems); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUncertified(out io.Writer, cfg *HarnessConfig, problemsOnly bool) error {
	var active struct {
		Playbooks []playbookRef `json:"playbooks"`
	}
	if err := getJSON(cfg.GatewayURL, cfg.GatewayAPIKey, "/api/v1/fleet/playbooks?active_only=true&include_system=true", &active); err != nil {
		return fmt.Errorf("reading the active playbooks: %w", err)
	}
	certs, err := fetchAllCerts(cfg.GatewayURL, cfg.GatewayAPIKey)
	if err != nil {
		return fmt.Errorf("reading the certs: %w", err)
	}
	cat, err := loadActiveCatalog(cfg)
	if err != nil {
		fmt.Fprintf(out, "(the fault catalog could not be read, so the faults column is empty: %v)\n\n", err)
		cat = nil
	}
	fmt.Fprint(out, formatSeriesCerts(assessSeriesCerts(active.Playbooks, certs, cat, cfg.DiagnosisModel), cfg.DiagnosisModel, problemsOnly))
	return nil
}
