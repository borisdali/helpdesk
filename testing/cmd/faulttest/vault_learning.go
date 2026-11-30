package main

// `faulttest vault learning <database>`: is what aiHelpDesk learns from a
// server's restores being kept? Today it answers one loop, the recovery estimate:
// each restore's planned time, what it was planned from and what the restore took,
// and whether the plans are getting closer to the restores. It reads the
// recovery_decision events of the incidents the gateway already holds and
// estimates nothing itself. Formatting and the assessment are pure, so they can be
// checked without a gateway.

import (
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

const (
	// learningMinSamples is how many restores with a plan and an outcome it takes
	// before the command says anything about a trend: half of them are the early
	// ones and half the late ones, three each. With fewer it says so.
	learningMinSamples = 6
	// A later half whose median error is under learningImprovedBelow of the earlier
	// half's is improving, and over learningWorseAbove is worse. In between is flat:
	// with this few restores a smaller change is noise.
	learningImprovedBelow = 0.75
	learningWorseAbove    = 1.33
)

// Verdicts of the recovery-estimate loop.
const (
	learningNotEnough = "not_enough_data"
	learningImproving = "improving"
	learningFlat      = "flat"
	learningWorse     = "worse"
)

// restoreSample is one restore that ended resolved, with the time its plan was made
// with and the time it took.
type restoreSample struct {
	IncidentID string
	At         time.Time
	Origin     string
	// PlannedSeconds and PlannedBasis are what the budget check assumed and what
	// that was taken from (an empty basis is the declared rto).
	PlannedSeconds int64
	PlannedBasis   string
	// ActualSeconds is how long the remediation hop took.
	ActualSeconds int64
	// RestoreBytes is the size of the cluster in the backup, when it was recorded.
	RestoreBytes *uint64
}

// relativeError is how far the plan was from the restore, as a share of what the
// restore took (so 0 is exact and 1 is off by as much as the restore took).
func (s restoreSample) relativeError() float64 {
	return math.Abs(float64(s.PlannedSeconds-s.ActualSeconds)) / float64(s.ActualSeconds)
}

// restoreSampleFrom is the restore in an incident's recovery decisions, or false
// when there is none to learn from: no plan, a restore that was refused, or one
// that did not end resolved (a failed hop's duration is the time to give up, not to
// recover).
func restoreSampleFrom(inc *audit.Incident, ds []narrativeRecoveryDecision) (restoreSample, bool) {
	st, ok := rdStages(ds)
	if !ok {
		return restoreSample{}, false
	}
	planned, basis := st.plannedDuration()
	out := ds[st.outcomeIdx]
	actual := out.Decision.DurationSeconds
	if planned == nil || actual == nil || *actual <= 0 || out.Decision.Decision != "resolved" {
		return restoreSample{}, false
	}
	s := restoreSample{
		IncidentID:     inc.IncidentID,
		At:             out.At,
		Origin:         inc.Origin,
		PlannedSeconds: *planned,
		PlannedBasis:   basis,
		ActualSeconds:  *actual,
	}
	if s.At.IsZero() {
		s.At = inc.DetectedAt
	}
	if st.exec != nil {
		s.RestoreBytes = st.exec.RestoreBytes
	}
	return s, true
}

// learningSamples reads the restores of one database out of a list of incidents.
// decisions fetches an incident's recovery decisions by its entry run. An incident
// that cannot be read is counted in unread and left out; it does not stop the rest.
func learningSamples(incs []*audit.Incident, database string, decisions func(runID string) ([]narrativeRecoveryDecision, error)) (samples []restoreSample, unread int) {
	for _, inc := range incs {
		if inc == nil || inc.EntryRunID == "" || !strings.EqualFold(inc.TargetKey, database) {
			continue
		}
		ds, err := decisions(inc.EntryRunID)
		if err != nil {
			unread++
			continue
		}
		if s, ok := restoreSampleFrom(inc, ds); ok {
			samples = append(samples, s)
		}
	}
	sort.SliceStable(samples, func(i, j int) bool { return samples[i].At.Before(samples[j].At) })
	return samples, unread
}

// estimateLoop is what the restores say about whether the plans are improving.
type estimateLoop struct {
	Samples []restoreSample // oldest first
	Verdict string
	// EarlyMedian and LateMedian are the median relative errors of the first and
	// last half of the samples. Zero unless the verdict is not learningNotEnough.
	EarlyMedian, LateMedian float64
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// assessEstimateLoop sets the plans of the earlier restores against those of the
// later ones. With fewer than learningMinSamples it makes no claim.
func assessEstimateLoop(samples []restoreSample) estimateLoop {
	l := estimateLoop{Samples: samples, Verdict: learningNotEnough}
	if len(samples) < learningMinSamples {
		return l
	}
	half := len(samples) / 2
	errs := func(ss []restoreSample) []float64 {
		out := make([]float64, 0, len(ss))
		for _, s := range ss {
			out = append(out, s.relativeError())
		}
		return out
	}
	l.EarlyMedian = median(errs(samples[:half]))
	l.LateMedian = median(errs(samples[len(samples)-half:]))
	switch {
	case l.EarlyMedian == 0 && l.LateMedian == 0:
		l.Verdict = learningFlat
	case l.EarlyMedian == 0:
		l.Verdict = learningWorse
	case l.LateMedian/l.EarlyMedian < learningImprovedBelow:
		l.Verdict = learningImproving
	case l.LateMedian/l.EarlyMedian > learningWorseAbove:
		l.Verdict = learningWorse
	default:
		l.Verdict = learningFlat
	}
	return l
}

// learningBasisLabel is the short name of what a plan was made from.
func learningBasisLabel(basis string) string {
	switch basis {
	case "history_p90", "history":
		return "p90 of past restores"
	case "history_longest":
		return "longest past restore"
	case "drill_p90":
		return "p90 of drills"
	case "drill_longest":
		return "longest drill"
	}
	return "declared rto"
}

func learningPercent(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

func formatEstimateLoop(database, origin string, l estimateLoop) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Recovery-estimate loop: %s\n", database)
	if len(l.Samples) == 0 {
		fmt.Fprintf(&b, "  No restore of this database with a plan and a resolved outcome among the %s incidents.\n", originWords(origin))
		return b.String()
	}
	fmt.Fprintf(&b, "  %d restore(s) with a plan and a resolved outcome (%s incidents)\n\n", len(l.Samples), originWords(origin))
	for i, s := range l.Samples {
		line := fmt.Sprintf("  %2d  %s  planned %-9s %-24s took %-9s %s",
			i+1, s.At.UTC().Format("2006-01-02 15:04"), rdSpan(s.PlannedSeconds), "("+learningBasisLabel(s.PlannedBasis)+")",
			rdSpan(s.ActualSeconds), rdDelta(s.ActualSeconds, s.PlannedSeconds, rdSpan, "longer than planned", "shorter than planned"))
		if origin == "all" && s.Origin != "" {
			line += "  [" + s.Origin + "]"
		}
		b.WriteString(line + "\n")
	}

	// By what the plan rested on, in the order each was first used: the evidence
	// the plan had grows from the declared rto to drills to real restores.
	var order []string
	byBasis := map[string][]float64{}
	for _, s := range l.Samples {
		k := learningBasisLabel(s.PlannedBasis)
		if _, seen := byBasis[k]; !seen {
			order = append(order, k)
		}
		byBasis[k] = append(byBasis[k], s.relativeError())
	}
	b.WriteString("\n  Median error by what the plan rested on (as a share of the time the restore took):\n")
	for _, k := range order {
		fmt.Fprintf(&b, "    %-24s %s  (%d restore(s))\n", k, learningPercent(median(byBasis[k])), len(byBasis[k]))
	}

	b.WriteString("\n  ")
	switch l.Verdict {
	case learningNotEnough:
		fmt.Fprintf(&b, "Not enough restores to say whether the estimate is improving: it takes %d with a plan and an outcome, there are %d.\n",
			learningMinSamples, len(l.Samples))
	default:
		half := len(l.Samples) / 2
		fmt.Fprintf(&b, "%s: the median error of the first %d restores was %s, of the last %d %s.\n",
			strings.ToUpper(l.Verdict[:1])+l.Verdict[1:], half, learningPercent(l.EarlyMedian), half, learningPercent(l.LateMedian))
	}
	if origin != "real" {
		b.WriteString("  These include fault-injection restores. They never count toward the estimate itself.\n")
	}
	return b.String()
}

func originWords(origin string) string {
	if origin == "all" {
		return "real and fault-injection"
	}
	return origin
}

func vaultLearning(args []string) {
	fs := flag.NewFlagSet("vault learning", flag.ExitOnError)
	origin := fs.String("origin", "real", "Which incidents to read: real, faulttest or all")
	limit := fs.Int("limit", 200, "How many of the most recent incidents to look through")
	cfg := loadConfig(fs, args)
	if cfg.GatewayURL == "" {
		fmt.Fprintln(os.Stderr, "Error: --gateway URL is required for vault learning")
		os.Exit(1)
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "Usage: faulttest vault learning <database> [--origin real|faulttest|all] [--limit N]   (a db_servers key)")
		os.Exit(1)
	}
	switch *origin {
	case "real", "faulttest", "all":
	default:
		fmt.Fprintf(os.Stderr, "Error: --origin must be real, faulttest or all, not %q\n", *origin)
		os.Exit(1)
	}
	listOrigin := *origin
	if listOrigin == "all" {
		listOrigin = ""
	}
	incs, err := fetchIncidentsList(cfg.GatewayURL, cfg.GatewayAPIKey, *limit, listOrigin, "", "")
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	database := fs.Args()[0]
	samples, unread := learningSamples(incs, database, func(runID string) ([]narrativeRecoveryDecision, error) {
		n, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, runID)
		if err != nil {
			return nil, err
		}
		return n.RecoveryDecisions, nil
	})
	fmt.Print(formatEstimateLoop(database, *origin, assessEstimateLoop(samples)))
	if unread > 0 {
		fmt.Printf("  %d incident(s) of this database could not be read and are left out.\n", unread)
	}
}
