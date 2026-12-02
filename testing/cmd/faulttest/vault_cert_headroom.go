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

// `vault cert-headroom` answers "where is aiHelpDesk's handling weakest, so where should I
// certify, correct or add knowledge first?". It reads the certs already on record for a model
// (`make recertify` or `vault certify` makes them) and ranks them, worst first. A row is a
// cert: a fault, or a later hop of a fault's chain ("<fault>::hop:<series>"); one playbook
// series can therefore appear on several rows, and --by-series rolls them up.
//
// It ranks in tiers, not by a weighted score, so no weights have to be defended:
//
//	0  UNSTABLE        the cert fails (pass rate under 80%, or the confidence swings)
//	1  DIRTY           a verified warning signal tripped in a run
//	2  attribution     the runs did not reach the same root cause, or none could be named
//	3  pass < 100%     stable, clean and consistent, but not every run passed
//	4  clean           nothing in the cert; whatever room is left is in the cost
//
// What it cannot say: a weak row can be a defect of the fault or the harness (a recovery check
// that was true before anyone acted, a taxonomy with no class for the cause) and not a weakness of
// the agent, and a real weakness is not always one that memory can fix. It ranks candidates.

const (
	tierUnstable    = 0
	tierDirty       = 1
	tierAttribution = 2
	tierPassRate    = 3
	tierClean       = 4
)

var tierLabel = map[int]string{
	tierUnstable: "UNSTABLE", tierDirty: "DIRTY", tierAttribution: "ATTRIBUTION",
	tierPassRate: "PASS<100%", tierClean: "CLEAN",
}

// headroomRow is one cert on record for the model, with what the ranking and its WHY need.
type headroomRow struct {
	CertID   string // the cert's fault_id: a fault, or "<fault>::hop:<series>"
	FaultID  string // the catalog fault, with any hop suffix removed
	Name     string
	Category string
	Severity string
	Series   string
	Cert     audit.FaultStabilityCert
	Cost     *audit.CertCost // the newest batch of the cert's version, nil when none is recorded
	Tier     int
	Why      []string
	// Stale is set when the cert was earned on a version other than the series' active one,
	// so the row may describe a playbook that is no longer live.
	Stale         bool
	ActiveVersion string
}

func baseFaultID(certID string) string {
	return strings.SplitN(certID, "::hop:", 2)[0]
}

func headroomTier(c audit.FaultStabilityCert) int {
	switch {
	case !c.IsStable:
		return tierUnstable
	case !c.IsClean:
		return tierDirty
	case !c.AttributionConsistent:
		return tierAttribution
	case c.PassRate < 1:
		return tierPassRate
	}
	return tierClean
}

// sortedCounts renders a count map largest first: "protocol_violation ×2, mismatch ×1".
func sortedCounts(m map[string]int) string {
	type kv struct {
		k string
		n int
	}
	var kvs []kv
	for k, n := range m {
		kvs = append(kvs, kv{k, n})
	}
	sort.Slice(kvs, func(i, j int) bool {
		if kvs[i].n != kvs[j].n {
			return kvs[i].n > kvs[j].n
		}
		return kvs[i].k < kvs[j].k
	})
	parts := make([]string, 0, len(kvs))
	for _, e := range kvs {
		parts = append(parts, fmt.Sprintf("%s ×%d", e.k, e.n))
	}
	return strings.Join(parts, ", ")
}

// headroomWhy says in words what is weak about a cert, from its own fields. Every reason that
// applies is listed, not only the one that set the tier.
func headroomWhy(c audit.FaultStabilityCert) []string {
	var why []string
	if !c.IsStable {
		why = append(why, fmt.Sprintf("UNSTABLE (pass %s, confidence spread %dpp)", pctText(c.PassRate), c.ConfRangePP))
	}
	if !c.IsClean {
		w := "DIRTY"
		if c.WarningCount > 0 {
			w += fmt.Sprintf(" (%d run(s) tripped a verified warning", c.WarningCount)
			if len(c.WarningDistribution) > 0 {
				w += ": " + sortedCounts(c.WarningDistribution)
			}
			w += ")"
		}
		why = append(why, w)
	}
	if !c.AttributionConsistent {
		switch {
		case c.PrimaryAttribution == "" || c.PrimaryAttribution == attributionUnknown:
			why = append(why, "attribution UNKNOWN: no run could be named a root cause, so the triage playbook's taxonomy may lack a class for this fault")
		case len(c.AttributionDistribution) > 1:
			why = append(why, "attribution inconsistent ("+sortedCounts(c.AttributionDistribution)+")")
		default:
			why = append(why, "attribution inconsistent")
		}
	}
	if c.IsStable && c.PassRate < 1 {
		why = append(why, fmt.Sprintf("pass rate %s", pctText(c.PassRate)))
	}
	if c.NRuns > 0 && c.NRuns < certifyDefaultRuns {
		why = append(why, fmt.Sprintf("only %d run(s): thin evidence", c.NRuns))
	}
	if len(why) == 0 {
		why = append(why, "nothing in the cert")
	}
	return why
}

// assessHeadroom ranks the certs on record for a model. cat may be nil; active maps a series
// to its active version (for the stale mark); costOf returns the cost of a cert's batch.
func assessHeadroom(certs []audit.FaultStabilityCert, model string, cat *Catalog, active map[string]string, costOf func(certID, version string) *audit.CertCost) []headroomRow {
	byID := map[string]Failure{}
	if cat != nil {
		for _, f := range cat.Failures {
			byID[f.ID] = f
		}
	}
	var rows []headroomRow
	for _, c := range certs {
		if c.DiagnosisModel != model {
			continue
		}
		f := byID[baseFaultID(c.FaultID)]
		r := headroomRow{
			CertID: c.FaultID, FaultID: baseFaultID(c.FaultID), Name: f.Name, Category: f.Category, Severity: f.Severity,
			Series: c.PlaybookSeriesID, Cert: c, Tier: headroomTier(c), Why: headroomWhy(c),
		}
		if v, ok := active[c.PlaybookSeriesID]; ok && c.PlaybookVersion != v {
			r.Stale, r.ActiveVersion = true, v
		}
		if costOf != nil {
			r.Cost = costOf(c.FaultID, c.PlaybookVersion)
		}
		rows = append(rows, r)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.Tier != b.Tier {
			return a.Tier < b.Tier
		}
		if a.Cert.PassRate != b.Cert.PassRate {
			return a.Cert.PassRate < b.Cert.PassRate
		}
		if a.Cert.WarningCount != b.Cert.WarningCount {
			return a.Cert.WarningCount > b.Cert.WarningCount
		}
		if as, bs := steps(a), steps(b); as != bs {
			return as > bs
		}
		return a.CertID < b.CertID
	})
	return rows
}

func steps(r headroomRow) float64 {
	if r.Cost == nil {
		return 0
	}
	return r.Cost.AvgSteps
}

// seriesRollup is one playbook series: its weakest cert and the faults that exercise it.
type seriesRollup struct {
	Series string
	Worst  headroomRow
	Certs  int
	IDs    []string
}

// rollupBySeries groups the ranked rows per playbook series. A series is as weak as its weakest
// cert; the rows arrive ranked, so the first row seen for a series is that one.
func rollupBySeries(rows []headroomRow) []seriesRollup {
	idx := map[string]int{}
	var out []seriesRollup
	for _, r := range rows {
		i, ok := idx[r.Series]
		if !ok {
			idx[r.Series] = len(out)
			out = append(out, seriesRollup{Series: r.Series, Worst: r})
			i = len(out) - 1
		}
		out[i].Certs++
		out[i].IDs = append(out[i].IDs, r.CertID)
	}
	return out
}

type headroomOptions struct {
	Limit    int
	All      bool
	BySeries bool
}

func headroomLine(rank int, r headroomRow) string {
	mark := ""
	if r.Stale {
		mark = " †"
	}
	var meta []string
	if r.Category != "" {
		meta = append(meta, r.Category)
	}
	if r.Severity != "" {
		meta = append(meta, r.Severity)
	}
	tail := ""
	if r.Cost != nil {
		tail += fmt.Sprintf("  %.1f steps, %s", r.Cost.AvgSteps, formatDuration(r.Cost.AvgWorkSecs))
	}
	if len(meta) > 0 {
		tail += "  (" + strings.Join(meta, ", ") + ")"
	}
	return fmt.Sprintf("%2d. %-52s %-11s %2d run(s)  pass %-5s%s\n      series %s: %s\n",
		rank, r.CertID+mark, tierLabel[r.Tier], r.Cert.NRuns, pctText(r.Cert.PassRate), tail,
		r.Series, strings.Join(r.Why, "; "))
}

func formatHeadroom(rows []headroomRow, model string, opts headroomOptions, catalogFaultsWithoutCert int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Headroom: where the certified handling is weakest (model %s), worst first\n\n", model)

	counts := map[int]int{}
	for _, r := range rows {
		counts[r.Tier]++
	}
	var shown []headroomRow
	for _, r := range rows {
		if opts.All || r.Tier != tierClean {
			shown = append(shown, r)
		}
	}
	stale := false
	if opts.BySeries {
		// Rolled up over every cert, so a series' count includes its clean ones, and only then
		// filtered: a series whose weakest cert is clean is hidden like a clean row.
		var roll []seriesRollup
		for _, s := range rollupBySeries(rows) {
			if opts.All || s.Worst.Tier != tierClean {
				roll = append(roll, s)
			}
		}
		if opts.Limit > 0 && len(roll) > opts.Limit {
			roll = roll[:opts.Limit]
		}
		for i, s := range roll {
			fmt.Fprint(&b, headroomLine(i+1, s.Worst))
			if s.Certs > 1 {
				fmt.Fprintf(&b, "      %d certs on this series: %s\n", s.Certs, strings.Join(s.IDs, ", "))
			}
			stale = stale || s.Worst.Stale
		}
		if len(roll) == 0 {
			b.WriteString("  (none)\n")
		}
	} else {
		if opts.Limit > 0 && len(shown) > opts.Limit {
			shown = shown[:opts.Limit]
		}
		for i, r := range shown {
			fmt.Fprint(&b, headroomLine(i+1, r))
			stale = stale || r.Stale
		}
		if len(shown) == 0 {
			b.WriteString("  (none)\n")
		}
	}

	fmt.Fprintf(&b, "\n%d cert(s) for this model: %d unstable, %d dirty, %d attribution, %d pass<100%%, %d clean.\n",
		len(rows), counts[tierUnstable], counts[tierDirty], counts[tierAttribution], counts[tierPassRate], counts[tierClean])
	if catalogFaultsWithoutCert > 0 {
		fmt.Fprintf(&b, "%d catalog fault(s) have no cert for this model and are not ranked: `make recertify` (or `faulttest vault certify <series>`) makes them.\n", catalogFaultsWithoutCert)
	}
	if stale {
		b.WriteString("† the cert was earned on a version other than the series' active one: the row may describe a playbook that is no longer live.\n")
	}
	b.WriteString("A weak row is a candidate, not a verdict: it can be a defect of the fault or the harness (a recovery check that is true before anyone acts,\n")
	b.WriteString("a taxonomy with no class for the cause) rather than a weakness of the agent, and not every weakness is one that a playbook change can fix.\n")
	return b.String()
}

// ── command ─────────────────────────────────────────────────────────────────

type certHeadroomCommand struct {
	Opts headroomOptions
	Cfg  *HarnessConfig
}

const certHeadroomUsage = `Usage: faulttest vault cert-headroom [--limit N] [--all] [--by-series] [--categories database,kubernetes] [--agent-model MODEL]
  Ranks the certs on record for a model, worst first: UNSTABLE, then DIRTY, then attribution, then pass rate under 100%.
  --all also lists the clean certs (ordered by cost); --by-series gives one row per playbook series.
  Run 'make recertify' or 'faulttest vault certify <series>' first: no certs, no list.`

func parseCertHeadroomArgs(args []string) (*certHeadroomCommand, error) {
	fs := flag.NewFlagSet("vault cert-headroom", flag.ContinueOnError)
	var opts headroomOptions
	fs.IntVar(&opts.Limit, "limit", 15, "How many rows to show (0 for all)")
	fs.BoolVar(&opts.All, "all", false, "Also list the certs with nothing weak in them")
	fs.BoolVar(&opts.BySeries, "by-series", false, "One row per playbook series, its weakest cert")
	cfg := loadConfig(fs, args)
	if fs.NArg() != 0 {
		return nil, fmt.Errorf("%s", certHeadroomUsage)
	}
	if opts.Limit < 0 {
		return nil, fmt.Errorf("--limit must be 0 or more")
	}
	if cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault cert-headroom")
	}
	if cfg.DiagnosisModel == "" {
		return nil, fmt.Errorf("the model is unknown: certs are kept per model, pass --agent-model or set HELPDESK_MODEL_NAME")
	}
	return &certHeadroomCommand{Opts: opts, Cfg: cfg}, nil
}

func runCertHeadroom(out io.Writer, c *certHeadroomCommand) error {
	cfg := c.Cfg
	certs, err := fetchAllCerts(cfg.GatewayURL, cfg.GatewayAPIKey)
	if err != nil {
		return fmt.Errorf("reading the certs: %w", err)
	}
	var cat *Catalog
	if loaded, err := loadActiveCatalog(cfg); err == nil {
		cat = loaded
	} else {
		fmt.Fprintf(out, "(the fault catalog could not be read, so category and severity are left out: %v)\n\n", err)
	}
	active := map[string]string{}
	if pbs, err := fetchActivePlaybooks(cfg.GatewayURL, cfg.GatewayAPIKey); err == nil {
		for _, p := range pbs {
			active[p.SeriesID] = p.Version
		}
	}
	// The cost of the cert's own version, read once per cert; a cert whose cost cannot be read
	// is still ranked, without one.
	costOf := func(certID, version string) *audit.CertCost {
		list, err := fetchCertCosts(cfg.GatewayURL, cfg.GatewayAPIKey, certID, cfg.DiagnosisModel)
		if err != nil {
			return nil
		}
		return costOfVersion(list, version)
	}
	rows := assessHeadroom(certs, cfg.DiagnosisModel, cat, active, costOf)

	// --categories narrows by the catalog's category.
	if len(cfg.Categories) > 0 {
		want := map[string]bool{}
		for _, cname := range cfg.Categories {
			want[cname] = true
		}
		kept := rows[:0]
		for _, r := range rows {
			if want[r.Category] {
				kept = append(kept, r)
			}
		}
		rows = kept
	}
	fmt.Fprint(out, formatHeadroom(rows, cfg.DiagnosisModel, c.Opts, faultsWithoutCert(cat, certs, cfg.DiagnosisModel)))
	return nil
}

// faultsWithoutCert counts catalog faults that have no cert at all for the model, entry point
// or hop: they are not in the ranking because there is nothing to rank.
func faultsWithoutCert(cat *Catalog, certs []audit.FaultStabilityCert, model string) int {
	if cat == nil {
		return 0
	}
	have := map[string]bool{}
	for _, c := range certs {
		if c.DiagnosisModel == model {
			have[baseFaultID(c.FaultID)] = true
		}
	}
	n := 0
	for _, f := range cat.Failures {
		if !have[f.ID] {
			n++
		}
	}
	return n
}

func vaultCertHeadroom(args []string) {
	c, err := parseCertHeadroomArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := runCertHeadroom(os.Stdout, c); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
