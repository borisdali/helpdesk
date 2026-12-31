package main

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"sort"
	"strings"

	"helpdesk/internal/audit"
)

// ── vault capture scenario: was the replay the same scenario as the original? ──
//
// A replay is only a replay of the original if the same thing happened: the incident went through the same playbooks, was the same
// kind of failure, and recovered by the same kind of restore. Before a replay's result is read as better or worse than anything,
// this says whether it was the same scenario. Both sides are read from the record the same way (two incident narratives, the
// original's and the replay's), so nothing is compared that was recorded differently.
//
// It is a comparison of what happened, not of how well. It does not read a faster restore or a better diagnosis as a result.

const (
	scenarioSame          = "same"
	scenarioDiffers       = "differs"
	scenarioNotComparable = "not comparable"

	verdictSame  = "SAME"
	verdictClose = "CLOSE"
	verdictVoid  = "NOT THE SAME: the result is void"
)

// scenarioDim is one thing compared. A decisive dimension that differs means the replay did not reproduce the scenario at all.
type scenarioDim struct {
	Name     string
	Original string
	Replay   string
	Result   string
	Decisive bool
	Why      string // what it means when it differs
}

type scenarioFidelity struct {
	CaptureID string
	Original  string // entry run
	ReplayRun string
	Dims      []scenarioDim
	Verdict   string
	Reasons   []string // the dimensions that decided the verdict
	Context   []string // what differs but is not a scenario dimension (the model, the origin)
}

func dim(name, orig, replay string, decisive bool, why string) scenarioDim {
	d := scenarioDim{Name: name, Original: blankOr(orig, "not recorded"), Replay: blankOr(replay, "not recorded"), Decisive: decisive, Why: why}
	switch {
	case strings.TrimSpace(orig) == "" || strings.TrimSpace(replay) == "":
		d.Result = scenarioNotComparable
	case orig == replay:
		d.Result = scenarioSame
	default:
		d.Result = scenarioDiffers
	}
	return d
}

// restoreKind is the kind of restore an incident went ahead with and the kind of target it recovered to: what the plan chose, not
// how it went. "no restore" says there was none on record, which is a fact when both sides say it.
func restoreKind(n *incidentNarrative) string {
	st, ok := rdStages(n.RecoveryDecisions)
	if !ok {
		return "no restore"
	}
	opt := st.execOpt
	if opt == nil || opt.Name == "" {
		opt = st.planOpt
	}
	if opt == nil || opt.Name == "" {
		return "a restore, its kind not recorded"
	}
	out := opt.Name
	for _, d := range n.RecoveryDecisions {
		if t := recoveryTargetType(strings.TrimSpace(d.Decision.RecoveryTarget)); t != "" {
			return out + " to a " + t + " target"
		}
	}
	return out
}

// breachKinds are the objectives the incident went past or acknowledged, by kind and objective and without the figures (a
// replay's restore takes the time it takes; whether the same objectives were in the way is what is compared).
func breachKinds(n *incidentNarrative) string {
	var keys []string
	for _, b := range recoveryBreaches(n.RecoveryDecisions) {
		keys = append(keys, b.Key())
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return "none"
	}
	return strings.Join(keys, ", ")
}

// hasVerifiedDiagnosis says whether the incident ended with a primary hypothesis whose quoted evidence the verification layers
// found in a tool output.
func hasVerifiedDiagnosis(n *incidentNarrative) string {
	quotes, _ := captureEvidence(n)
	for _, q := range quotes {
		if strings.HasPrefix(q, "diagnosis (") {
			return "a verified quote"
		}
	}
	return "no verified quote"
}

func classOf(n *incidentNarrative) string {
	if n.IncidentRecord == nil {
		return ""
	}
	return strings.TrimSpace(n.IncidentRecord.Attribution)
}

func modelOf(n *incidentNarrative) string {
	hops := captureHops(n)
	var names []string
	seen := map[string]bool{}
	for _, h := range hops {
		m := strings.TrimSpace(h.ModelName)
		if m == "" {
			m = "no model on record"
		}
		if !seen[m] {
			seen[m] = true
			names = append(names, m)
		}
	}
	return strings.Join(names, ", ")
}

// scenarioFidelityOf compares the original incident with the replay's.
func scenarioFidelityOf(captureID string, orig, replay *incidentNarrative) scenarioFidelity {
	f := scenarioFidelity{CaptureID: captureID, Original: orig.Triage.RunID, ReplayRun: replay.Triage.RunID}
	f.Dims = []scenarioDim{
		dim("Playbooks it went through", chainOf(orig).path(), chainOf(replay).path(), true,
			"the replay was handled by different playbooks, so it is a different incident"),
		dim("Kind of failure (class)", classOf(orig), classOf(replay), true,
			"the incident was classified as a different failure"),
		dim("Restore it went ahead with", restoreKind(orig), restoreKind(replay), true,
			"a different kind of restore, or to a different kind of target, is not the same recovery"),
		dim("Objectives in the way", breachKinds(orig), breachKinds(replay), false,
			"different objectives were breached or acknowledged: the recovery was judged against something else"),
		dim("Diagnosis evidence", hasVerifiedDiagnosis(orig), hasVerifiedDiagnosis(replay), false,
			"one diagnosis rests on a verified quote and the other does not"),
	}
	var void, close []string
	for _, d := range f.Dims {
		switch {
		case d.Result == scenarioDiffers && d.Decisive:
			void = append(void, fmt.Sprintf("%s: %s", d.Name, d.Why))
		case d.Result != scenarioSame:
			if d.Result == scenarioDiffers {
				close = append(close, fmt.Sprintf("%s differs: %s", d.Name, d.Why))
			} else {
				close = append(close, fmt.Sprintf("%s could not be compared (one side did not record it)", d.Name))
			}
		}
	}
	switch {
	case len(void) > 0:
		f.Verdict, f.Reasons = verdictVoid, void
	case len(close) > 0:
		f.Verdict, f.Reasons = verdictClose, close
	default:
		f.Verdict = verdictSame
	}
	if om, rm := modelOf(orig), modelOf(replay); om != rm {
		f.Context = append(f.Context, fmt.Sprintf("the original ran on %s and the replay on %s: a difference in how they diagnosed may be the model's", om, rm))
	}
	if a, b := originOf(orig), originOf(replay); a != b {
		f.Context = append(f.Context, fmt.Sprintf("the original is of origin %s and the replay of origin %s", a, b))
	}
	return f
}

func originOf(n *incidentNarrative) string {
	if n.IncidentRecord == nil || n.IncidentRecord.Origin == "" {
		return "not recorded"
	}
	return n.IncidentRecord.Origin
}

// renderScenarioFidelity says whether it was the same scenario, and on what that rests.
func renderScenarioFidelity(w io.Writer, f scenarioFidelity) {
	fmt.Fprintf(w, "Scenario fidelity: replay %s against the original %s of capture %s\n\n", f.ReplayRun, f.Original, f.CaptureID)
	fmt.Fprintf(w, "%s\n\n", f.Verdict)
	for _, d := range f.Dims {
		mark := map[string]string{scenarioSame: "same", scenarioDiffers: "DIFFERS", scenarioNotComparable: "not comparable"}[d.Result]
		fmt.Fprintf(w, "  %-28s %s\n", d.Name+":", mark)
		fmt.Fprintf(w, "      original: %s\n      replay:   %s\n", d.Original, d.Replay)
	}
	if len(f.Reasons) > 0 {
		fmt.Fprintln(w, "\nBecause:")
		for _, r := range f.Reasons {
			fmt.Fprintf(w, "  - %s\n", r)
		}
	}
	switch f.Verdict {
	case verdictVoid:
		fmt.Fprintln(w, "\nDo not read this replay's result as better or worse than anything: it did not reproduce the scenario.")
	case verdictClose:
		fmt.Fprintln(w, "\nThe scenario is the same where it could be compared. Read a result with the differences above in mind.")
	}
	for _, c := range f.Context {
		fmt.Fprintf(w, "Note: %s\n", c)
	}
	fmt.Fprintln(w, "This compares what happened, not how well: a faster restore or a better diagnosis is not read here as a result.")
}

// runCapturesScenario is `vault capture scenario <cf_id> <replay-run>`.
func runCapturesFidelityScenario(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture fidelity-scenario", flag.ExitOnError)
	cfg := loadConfig(fs, args)
	if len(fs.Args()) != 2 || !strings.HasPrefix(fs.Args()[0], "cf_") || !strings.HasPrefix(fs.Args()[1], "plr_") {
		return fmt.Errorf("usage: faulttest vault capture fidelity-scenario <cf_id> <replay entry run, plr_...>")
	}
	id, replayRun := fs.Args()[0], fs.Args()[1]
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(id), nil, &c); err != nil {
		return err
	}
	f, err := gatherScenarioFidelity(cfg, c, replayRun)
	if err != nil {
		return err
	}
	renderScenarioFidelity(out, f)
	return nil
}

// gatherScenarioFidelity reads the original incident and the replay's and compares them. It prints nothing.
func gatherScenarioFidelity(cfg *HarnessConfig, c audit.CapturedFault, replayRun string) (scenarioFidelity, error) {
	if replayRun == c.EntryRunID {
		return scenarioFidelity{}, fmt.Errorf("%s is the run the capture was made from: a replay is a different run", replayRun)
	}
	orig, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, c.EntryRunID)
	if err != nil {
		return scenarioFidelity{}, fmt.Errorf("could not read the original incident %s: %w", c.EntryRunID, err)
	}
	replay, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, replayRun)
	if err != nil {
		return scenarioFidelity{}, fmt.Errorf("could not read the replay %s: %w", replayRun, err)
	}
	return scenarioFidelityOf(c.CaptureID, orig, replay), nil
}
