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

// `vault playbook-compare` is `vault cert-compare` for playbook versions: where cert-compare
// sets two diagnosis models against each other, fault by fault, this sets a playbook version
// against another, series by series. It is the question after a release ships new playbook
// versions, or after `vault activate`: did any series get worse?
//
// It judges by CERTIFICATION BATCHES only, the clean N-run batches `vault certify` records
// (steps and work time of the version, the certs earned on it), through the same
// readFaultCertification that `vault certify` prints after a batch, so the two cannot say
// different things about the same pair. The per-version run statistics that `vault versions`
// and `vault learning --series` show (every run a version ever had, broken ones included)
// are shown as numbers beside it in series mode and never judged here: there is exactly one
// verdict per pair.

const verdictNotCompared = "not compared"

// seriesComparison is one series: its active version (or the one asked for) against another.
type seriesComparison struct {
	SeriesID string
	To       string // the version judged
	From     string // the version it is set against, "" when none could be found
	Status   string // whether the certs on record cover To (certTrusted, certStale, ...)
	Faults   []faultCertification
	Verdict  string // improving, worse, mixed, flat, or verdictNotCompared
	Reason   string // why a series is not compared
	Compared int    // faults with a batch on both versions
}

// seriesVerdict puts the changes of every fault that has a batch on both versions through
// the one rule (verdictOf): improving when something got better and nothing got worse, and
// so on, across the faults of the series. It reports how many faults could be compared and,
// when none could, why.
func seriesVerdict(faults []faultCertification, certIDs int) (verdict, reason string, compared int, from string) {
	var changes []metricChange
	var withCurrent int
	for _, f := range faults {
		if f.Err != nil {
			reason = "could not read what a batch cost: " + f.Err.Error()
			continue
		}
		if f.Cmp.Current != nil {
			withCurrent++
		}
		if f.Cmp.Current != nil && f.Cmp.Previous != nil {
			compared++
			changes = append(changes, f.Cmp.Changes...)
			if from == "" {
				from = f.Cmp.Previous.PlaybookVersion
			}
		}
	}
	switch {
	case compared > 0:
		return verdictOf(changes), "", compared, from
	case certIDs == 0:
		return verdictNotCompared, "no certification on record for this model", 0, ""
	case reason != "":
		return verdictNotCompared, reason, 0, ""
	case withCurrent == 0:
		return verdictNotCompared, "the active version has no certification batch", 0, ""
	}
	return verdictNotCompared, "no other version has a batch to compare with", 0, ""
}

// certIDsOnSeries are the cert IDs on record for a series and model: the fault's own for
// the series it is diagnosed by, the "<fault>::hop:<series>" ones for later hops.
func certIDsOnSeries(certs []audit.FaultStabilityCert, series, model string) []string {
	seen := map[string]bool{}
	var ids []string
	for _, c := range certs {
		if c.PlaybookSeriesID == series && c.DiagnosisModel == model && !seen[c.FaultID] {
			seen[c.FaultID] = true
			ids = append(ids, c.FaultID)
		}
	}
	sort.Strings(ids)
	return ids
}

// faultReader reads one cert ID's certification of a version against another ("" = the most
// recent other certified version). It is a parameter so the assembly can be tested on its own.
type faultReader func(faultID, version, against string) faultCertification

// compareSeries sets a version of a series against another across the faults it was certified
// through.
func compareSeries(series, version, against string, certs []audit.FaultStabilityCert, model string, read faultReader) seriesComparison {
	sc := seriesComparison{SeriesID: series, To: version}
	ids := certIDsOnSeries(certs, series, model)
	for _, id := range ids {
		sc.Faults = append(sc.Faults, read(id, version, against))
	}
	sc.Verdict, sc.Reason, sc.Compared, sc.From = seriesVerdict(sc.Faults, len(ids))
	if against != "" {
		sc.From = against
	}
	if rows := assessSeriesCerts([]playbookRef{{SeriesID: series, Version: version}}, certs, nil, model); len(rows) == 1 {
		sc.Status = rows[0].Status
	}
	return sc
}

var verdictRank = map[string]int{learningWorse: 0, playbookMixed: 1, learningImproving: 2, learningFlat: 3, verdictNotCompared: 4}

// compareFleet compares every active playbook version against the last other version that
// was certified, worst first.
func compareFleet(active []playbookRef, certs []audit.FaultStabilityCert, model string, read faultReader) []seriesComparison {
	var out []seriesComparison
	for _, pb := range active {
		out = append(out, compareSeries(pb.SeriesID, pb.Version, "", certs, model, read))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := verdictRank[out[i].Verdict], verdictRank[out[j].Verdict]; ri != rj {
			return ri < rj
		}
		return out[i].SeriesID < out[j].SeriesID
	})
	return out
}

func verdictWord(v string) string {
	if v == verdictNotCompared {
		return "NOT COMPARED"
	}
	return strings.ToUpper(v)
}

// changedMetrics lists the metrics that moved, "steps 5.0 → 8.0 worse", for the rows that need a look.
func changedMetrics(f faultCertification) []string {
	var out []string
	for _, c := range f.Cmp.Changes {
		if c.Direction != "same" {
			out = append(out, fmt.Sprintf("%s %s → %s %s", c.Name, c.From, c.To, c.Direction))
		}
	}
	return out
}

func formatFleetComparison(rows []seriesComparison, model string, problemsOnly, all bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Playbook versions compared by certification batches (model %s)\n", model)
	b.WriteString("Each active version against the last other version that was certified.\n\n")
	fmt.Fprintf(&b, "%-40s %-8s %-8s %-13s %s\n", "SERIES", "ACTIVE", "AGAINST", "VERDICT", "CERT")

	counts := map[string]int{}
	shown := 0
	for _, r := range rows {
		counts[r.Verdict]++
		hide := (problemsOnly && r.Verdict != learningWorse && r.Verdict != playbookMixed) ||
			(!all && r.Verdict == verdictNotCompared)
		if hide {
			continue
		}
		shown++
		from := r.From
		if from == "" {
			from = "–"
		}
		fmt.Fprintf(&b, "%-40s %-8s %-8s %-13s %s\n", r.SeriesID, r.To, from, verdictWord(r.Verdict), r.Status)
		switch r.Verdict {
		case learningWorse, playbookMixed:
			for _, f := range r.Faults {
				if ms := changedMetrics(f); len(ms) > 0 {
					fmt.Fprintf(&b, "    %s: %s\n", f.FaultID, strings.Join(ms, "; "))
				}
			}
			fmt.Fprintf(&b, "    to put %s back: faulttest vault playbook rollback %s --to %s --reason \"...\"\n", r.From, r.SeriesID, r.From)
		case verdictNotCompared:
			fmt.Fprintf(&b, "    %s\n", r.Reason)
		}
	}
	if shown == 0 {
		b.WriteString("  (none)\n")
	}
	compared := len(rows) - counts[verdictNotCompared]
	fmt.Fprintf(&b, "\n%d series compared: %d worse, %d mixed, %d improving, %d flat.\n",
		compared, counts[learningWorse], counts[playbookMixed], counts[learningImproving], counts[learningFlat])
	if n := counts[verdictNotCompared]; n > 0 {
		hidden := ""
		if !all {
			hidden = " (--all lists them)"
		}
		fmt.Fprintf(&b, "%d have no comparison yet%s: `faulttest vault uncertified` says what each lacks, and\n", n, hidden)
		b.WriteString("`faulttest vault certify <series>` (or `vault activate --certify --baseline`) makes one.\n")
	}
	if counts[learningWorse]+counts[playbookMixed] > 0 {
		b.WriteString("A worse or mixed series is a reason to look before it goes on, not an instruction: nothing was rolled back.\n")
	}
	return b.String()
}

// ── series mode ─────────────────────────────────────────────────────────────

// summarizeTextChange says what changed between two versions of a playbook without
// reprinting it: lines of guidance added and removed, symptoms and escalation conditions
// added and removed, and whether an operational field moved.
func summarizeTextChange(before, after *diffPlaybook) []string {
	var out []string
	lineDelta := func(a, b []string) (added, removed int) {
		count := map[string]int{}
		for _, l := range a {
			if l = strings.TrimSpace(l); l != "" {
				count[l]++
			}
		}
		for _, l := range b {
			if l = strings.TrimSpace(l); l == "" {
				continue
			}
			if count[l] > 0 {
				count[l]--
			} else {
				added++
			}
		}
		for _, n := range count {
			removed += n
		}
		return added, removed
	}
	if before.Name != after.Name {
		out = append(out, "name changed")
	}
	if before.Description != after.Description {
		out = append(out, "description changed")
	}
	if a, r := lineDelta(strings.Split(before.Guidance, "\n"), strings.Split(after.Guidance, "\n")); a+r > 0 {
		out = append(out, fmt.Sprintf("guidance: +%d −%d lines", a, r))
	}
	if a, r := lineDelta(before.Symptoms, after.Symptoms); a+r > 0 {
		out = append(out, fmt.Sprintf("symptoms: +%d −%d", a, r))
	}
	if a, r := lineDelta(before.Escalation, after.Escalation); a+r > 0 {
		out = append(out, fmt.Sprintf("escalation conditions: +%d −%d", a, r))
	}
	if before.ExecutionMode != after.ExecutionMode || before.ApprovalMode != after.ApprovalMode {
		out = append(out, fmt.Sprintf("OPERATIONAL fields changed (execution %s → %s, approval %s → %s)",
			before.ExecutionMode, after.ExecutionMode, before.ApprovalMode, after.ApprovalMode))
	}
	if len(out) == 0 {
		out = append(out, "no change in the compared fields")
	}
	return out
}

// statsLine is one version's run statistics, as numbers only.
func statsLine(v versionStats) string {
	if v.TotalRuns == 0 {
		// A version with a judge verdict and no run yet (vault versions lists it as a preview).
		return fmt.Sprintf("%-8s no runs yet", v.Version)
	}
	steps, took := "–", "–"
	if v.AvgStepCount > 0 {
		steps = fmt.Sprintf("%.1f steps", v.AvgStepCount)
	}
	if v.AvgRecoverySecs > 0 {
		took = formatDuration(v.AvgRecoverySecs)
	}
	return fmt.Sprintf("%-8s %4d runs   success %-5s %-11s %s", v.Version, v.TotalRuns, pctText(successRate(v)), steps, took)
}

// seriesDetail is everything series mode prints about one pair.
type seriesDetail struct {
	Cmp      seriesComparison
	FromRef  *playbookRef
	ToRef    *playbookRef
	Text     []string // nil when either text could not be read
	TextNote string
	Stats    []versionStats // the two versions' run statistics, from then to
}

func formatSeriesDetail(d seriesDetail, model string) string {
	var b strings.Builder
	from := d.Cmp.From
	if from == "" {
		from = "(no other certified version)"
	}
	fmt.Fprintf(&b, "Playbook %s: %s → %s   (model %s)\n", d.Cmp.SeriesID, from, d.Cmp.To, model)
	if d.ToRef != nil {
		verdict := d.ToRef.JudgeVerdict
		switch {
		case verdict == "":
			verdict = "none stored"
		case d.ToRef.JudgeModel != "":
			verdict += " (" + d.ToRef.JudgeModel + ")"
		}
		fmt.Fprintf(&b, "  %s: source %s, judge verdict %s\n", d.Cmp.To, d.ToRef.Source, verdict)
	}

	b.WriteString("\nWhat changed in the text\n")
	switch {
	case d.Text != nil:
		for _, l := range d.Text {
			fmt.Fprintf(&b, "  %s\n", l)
		}
		if d.FromRef != nil && d.ToRef != nil {
			fmt.Fprintf(&b, "  full diff: faulttest vault playbook diff %s %s\n", d.FromRef.PlaybookID, d.ToRef.PlaybookID)
		}
	default:
		fmt.Fprintf(&b, "  %s\n", d.TextNote)
	}

	b.WriteString("\nCertification batches (the basis of the verdict)\n")
	if len(d.Cmp.Faults) == 0 {
		fmt.Fprintf(&b, "  none on record for %s under model %s: `faulttest vault certify %s` makes one\n", d.Cmp.SeriesID, model, d.Cmp.SeriesID)
	}
	for _, f := range d.Cmp.Faults {
		if f.Err != nil {
			fmt.Fprintf(&b, "  %s\n    could not read what the batch cost: %v\n", f.FaultID, f.Err)
			continue
		}
		if f.CurCert != nil {
			b.WriteString(certVerdictLine(f.FaultID, f.CurCert))
		}
		b.WriteString(formatCertComparison(f.Cmp, d.Cmp.SeriesID))
	}
	if d.Cmp.Verdict == verdictNotCompared {
		fmt.Fprintf(&b, "\nVerdict: not compared. %s.\n", d.Cmp.Reason)
	} else {
		fmt.Fprintf(&b, "\nVerdict: %s (across %d fault(s) with a batch on both versions).\n", d.Cmp.Verdict, d.Cmp.Compared)
	}
	if d.ToRef != nil && d.ToRef.JudgeVerdict == "APPROVE" && (d.Cmp.Verdict == learningWorse || d.Cmp.Verdict == playbookMixed) {
		b.WriteString("The judge approved this version; the batches say otherwise. The judge sees the two texts, not how the playbook performs.\n")
	}

	if len(d.Stats) > 0 {
		b.WriteString("\nAll runs of each version (monitoring, not a verdict: broken runs count)\n")
		for _, v := range d.Stats {
			fmt.Fprintf(&b, "  %s\n", statsLine(v))
		}
		b.WriteString("  `faulttest vault learning --series " + d.Cmp.SeriesID + "` reads these over time.\n")
	}
	return b.String()
}

// ── command ─────────────────────────────────────────────────────────────────

type playbookCompareCommand struct {
	Series, From, To string
	Problems, All    bool
	Cfg              *HarnessConfig
}

const playbookCompareUsage = `Usage: faulttest vault playbook-compare [<series-id>] [--from V] [--to V] [--problems] [--all] [--agent-model MODEL]
  No series: every active playbook version against the last other version that was certified, worst first.
  A series: that pair in detail (what changed in the text, the certification batches, the run statistics);
  --to defaults to the active version, --from to the last other version that was certified.
  The verdict rests on certification batches (faulttest vault certify), the same comparison vault certify prints.`

func parsePlaybookCompareArgs(args []string) (*playbookCompareCommand, error) {
	fs := flag.NewFlagSet("vault playbook-compare", flag.ContinueOnError)
	var from, to string
	var problems, all bool
	fs.StringVar(&from, "from", "", "The version to compare against (series mode); default: the last other version that was certified")
	fs.StringVar(&to, "to", "", "The version to judge (series mode); default: the active version")
	fs.BoolVar(&problems, "problems", false, "Fleet mode: only the series that got worse or mixed")
	fs.BoolVar(&all, "all", false, "Fleet mode: also list the series with no comparison yet")
	cfg := loadConfig(fs, args)
	c := &playbookCompareCommand{From: from, To: to, Problems: problems, All: all, Cfg: cfg}
	switch fs.NArg() {
	case 0:
		if from != "" || to != "" {
			return nil, fmt.Errorf("--from and --to need a series: faulttest vault playbook-compare <series-id> --from 1.5 --to 1.6")
		}
	case 1:
		c.Series = fs.Arg(0)
		if !strings.HasPrefix(c.Series, "pbs_") {
			return nil, fmt.Errorf("%q is not a series ID (pbs_...): 'faulttest vault playbook list <series>' lists versions", c.Series)
		}
	default:
		return nil, fmt.Errorf("%s", playbookCompareUsage)
	}
	if cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault playbook-compare")
	}
	if cfg.DiagnosisModel == "" {
		return nil, fmt.Errorf("the model is unknown: certs are kept per model, pass --agent-model or set HELPDESK_MODEL_NAME")
	}
	return c, nil
}

func fetchActivePlaybooks(gatewayURL, apiKey string) ([]playbookRef, error) {
	var out struct {
		Playbooks []playbookRef `json:"playbooks"`
	}
	if err := getJSON(gatewayURL, apiKey, "/api/v1/fleet/playbooks?active_only=true&include_system=true", &out); err != nil {
		return nil, fmt.Errorf("reading the active playbooks: %w", err)
	}
	return out.Playbooks, nil
}

func runPlaybookCompare(out io.Writer, c *playbookCompareCommand) error {
	cfg := c.Cfg
	certs, err := fetchAllCerts(cfg.GatewayURL, cfg.GatewayAPIKey)
	if err != nil {
		return fmt.Errorf("reading the certs: %w", err)
	}
	read := func(faultID, version, against string) faultCertification {
		return readFaultCertification(cfg.GatewayURL, cfg.GatewayAPIKey, faultID, cfg.DiagnosisModel, version, against)
	}
	if c.Series == "" {
		active, err := fetchActivePlaybooks(cfg.GatewayURL, cfg.GatewayAPIKey)
		if err != nil {
			return err
		}
		fmt.Fprint(out, formatFleetComparison(compareFleet(active, certs, cfg.DiagnosisModel, read), cfg.DiagnosisModel, c.Problems, c.All))
		return nil
	}

	versions, err := fetchSeriesVersions(cfg.GatewayURL, cfg.GatewayAPIKey, c.Series)
	if err != nil {
		return err
	}
	byVersion := map[string]*playbookRef{}
	var active *playbookRef
	for i := range versions {
		byVersion[versions[i].Version] = &versions[i]
		if versions[i].IsActive {
			active = &versions[i]
		}
	}
	to := c.To
	if to == "" {
		if active == nil {
			return fmt.Errorf("%s has no active version: pass --to", c.Series)
		}
		to = active.Version
	}
	if byVersion[to] == nil {
		return fmt.Errorf("no version %q in %s (stored: %s)", to, c.Series, storedVersions(versions))
	}
	if c.From != "" && byVersion[c.From] == nil {
		return fmt.Errorf("no version %q in %s (stored: %s)", c.From, c.Series, storedVersions(versions))
	}

	d := seriesDetail{Cmp: compareSeries(c.Series, to, c.From, certs, cfg.DiagnosisModel, read), ToRef: byVersion[to]}
	if d.Cmp.From != "" {
		d.FromRef = byVersion[d.Cmp.From]
	}
	if d.FromRef == nil {
		// No certified version to set it against: say what the text change is against the
		// version before it in release order, so the section is not empty.
		for i := range versions {
			if versions[i].Version == to && i > 0 {
				d.FromRef = &versions[i-1]
			}
		}
	}
	d.TextNote = "no other version to compare the text with"
	if d.FromRef != nil && d.ToRef != nil {
		before, errB := fetchPlaybookByID(cfg.GatewayURL, cfg.GatewayAPIKey, d.FromRef.PlaybookID)
		after, errA := fetchPlaybookByID(cfg.GatewayURL, cfg.GatewayAPIKey, d.ToRef.PlaybookID)
		if errB == nil && errA == nil {
			d.Text = summarizeTextChange(before, after)
			if d.Cmp.From == "" {
				d.TextNote = ""
				d.Text = append([]string{"(against " + d.FromRef.Version + ", the version before it: neither was compared by a batch)"}, d.Text...)
			}
		} else {
			d.TextNote = fmt.Sprintf("could not read the texts: %v %v", errB, errA)
		}
	}
	if stats, err := fetchVersionStats(cfg.GatewayURL, cfg.GatewayAPIKey, c.Series); err == nil {
		for _, want := range []string{d.FromVersion(), to} {
			for _, v := range stats {
				if want != "" && v.Version == want {
					d.Stats = append(d.Stats, v)
				}
			}
		}
	}
	fmt.Fprint(out, formatSeriesDetail(d, cfg.DiagnosisModel))
	return nil
}

// FromVersion is the version the pair is set against, "" when there is none.
func (d seriesDetail) FromVersion() string {
	if d.FromRef != nil {
		return d.FromRef.Version
	}
	return ""
}

func storedVersions(vs []playbookRef) string {
	var s []string
	for _, v := range vs {
		mark := ""
		if v.IsActive {
			mark = "*"
		}
		s = append(s, v.Version+mark)
	}
	return strings.Join(s, ", ")
}

func vaultPlaybookCompare(args []string) {
	c, err := parsePlaybookCompareArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := runPlaybookCompare(os.Stdout, c); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
