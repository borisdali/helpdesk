package main

// The playbook loop and the recurrence loop of `faulttest vault learning`.
//
// The playbook loop asks whether a playbook is better in its latest version than
// in an earlier one: the per-version stats `vault versions` prints, judged
// between the first and the last version that has enough runs. The recurrence loop
// asks whether a failure seen before is handled faster the next time: resolved
// incidents grouped by the root-cause class they were attributed to, the first of
// each class against the later ones. Both make no claim on too little data, and
// neither says why a number moved: a faster repeat is not shown to be the work of
// any one playbook. Beside a number that moved, vault_learning_changes.go lists what the
// vault has on record in the same window and vault_learning_hypothesis.go, when asked,
// adds a model's labelled hypothesis; neither changes a verdict. Everything here is pure,
// so it can be checked without a gateway.

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

const (
	// playbookMinRuns is how many runs a version needs before it is judged.
	playbookMinRuns = 5
	// A step count or a recovery time that moved by playbookRelChange (a fifth) either
	// way has changed; a success rate or a score that moved by playbookPointChange
	// (ten points) has. Anything smaller is noise at this number of runs.
	playbookRelChange   = 0.20
	playbookPointChange = 0.10
	// recurrenceMinSeen is how many times a failure class must have been seen
	// (the first time and at least two more) before it is judged.
	recurrenceMinSeen = 3
)

// Verdicts of the playbook loop, in addition to learningNotEnough.
const (
	playbookMixed = "mixed"
)

// ── playbook loop ───────────────────────────────────────────────────────────

// metricChange is one measure between the baseline and the latest version.
type metricChange struct {
	Name     string
	From, To string
	// Direction is better, worse or same.
	Direction string
}

// playbookLoop is what the versions of a series say about whether it improves.
type playbookLoop struct {
	SeriesID string
	Versions []versionStats // oldest first
	// Baseline and Latest are the first and last version with enough runs, nil when
	// there are not two of them.
	Baseline, Latest *versionStats
	Changes          []metricChange
	Verdict          string
}

func successRate(v versionStats) float64 { return v.ResolutionRate + v.TransitionRate }

// assessPlaybookLoop sets the first version with enough runs against the last.
func assessPlaybookLoop(seriesID string, vs []versionStats) playbookLoop {
	l := playbookLoop{SeriesID: seriesID, Versions: append([]versionStats(nil), vs...), Verdict: learningNotEnough}
	// Put the versions in release order, whatever order they came in.
	sort.SliceStable(l.Versions, func(i, j int) bool { return compareVersions(l.Versions[i].Version, l.Versions[j].Version) < 0 })

	var eligible []int
	for i, v := range l.Versions {
		if v.TotalRuns >= playbookMinRuns {
			eligible = append(eligible, i)
		}
	}
	if len(eligible) < 2 {
		return l
	}
	l.Baseline, l.Latest = &l.Versions[eligible[0]], &l.Versions[eligible[len(eligible)-1]]
	b, n := *l.Baseline, *l.Latest

	pct := pctText
	secs := formatDuration
	steps := func(f float64) string { return fmt.Sprintf("%.1f", f) }
	// points judges a rate or a score, where higher is better; relative judges a
	// count or a time, where lower is better.
	points := func(name string, from, to float64) {
		d := "same"
		switch {
		case to-from >= playbookPointChange:
			d = "better"
		case from-to >= playbookPointChange:
			d = "worse"
		}
		l.Changes = append(l.Changes, metricChange{Name: name, From: pct(from), To: pct(to), Direction: d})
	}
	relative := func(name string, from, to float64, show func(float64) string) {
		d := "same"
		switch {
		case to <= from*(1-playbookRelChange):
			d = "better"
		case to >= from*(1+playbookRelChange):
			d = "worse"
		}
		l.Changes = append(l.Changes, metricChange{Name: name, From: show(from), To: show(to), Direction: d})
	}
	points("success", successRate(b), successRate(n))
	if b.AvgStepCount > 0 && n.AvgStepCount > 0 {
		relative("steps", b.AvgStepCount, n.AvgStepCount, steps)
	}
	if b.AvgRecoverySecs > 0 && n.AvgRecoverySecs > 0 {
		relative("run time", b.AvgRecoverySecs, n.AvgRecoverySecs, secs)
	}
	if b.DiagEvalCount >= playbookMinRuns && n.DiagEvalCount >= playbookMinRuns {
		points("diagnosis score", b.AvgDiagnosisScore, n.AvgDiagnosisScore)
	}
	if b.RemedEvalCount >= playbookMinRuns && n.RemedEvalCount >= playbookMinRuns {
		points("remediation score", b.AvgRemediationScore, n.AvgRemediationScore)
	}

	l.Verdict = verdictOf(l.Changes)
	return l
}

// verdictOf is the one rule that turns a set of measured changes into a verdict: improving
// when something got better and nothing got worse, worse the other way round, mixed when
// both happened, flat otherwise. The playbook loop and a version certification use it.
func verdictOf(changes []metricChange) string {
	better, worse := 0, 0
	for _, c := range changes {
		switch c.Direction {
		case "better":
			better++
		case "worse":
			worse++
		}
	}
	switch {
	case better > 0 && worse > 0:
		return playbookMixed
	case better > 0:
		return learningImproving
	case worse > 0:
		return learningWorse
	}
	return learningFlat
}

// changeSummary groups the measured changes by direction: "Better: success. Same: steps,
// run time." An empty group is left out.
func changeSummary(changes []metricChange) string {
	groups := map[string][]string{}
	for _, c := range changes {
		groups[c.Direction] = append(groups[c.Direction], c.Name)
	}
	var parts []string
	for _, d := range []struct{ key, label string }{{"better", "Better"}, {"worse", "Worse"}, {"same", "Same"}} {
		if names := groups[d.key]; len(names) > 0 {
			parts = append(parts, d.label+": "+strings.Join(names, ", ")+".")
		}
	}
	return strings.Join(parts, " ")
}

func formatPlaybookLoop(l playbookLoop) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Playbook loop: %s\n", l.SeriesID)
	if len(l.Versions) == 0 {
		b.WriteString("  No run history for this series.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "\n  %-10s %5s  %8s  %9s  %9s\n", "VERSION", "RUNS", "SUCCESS", "AVG STEPS", "AVG TIME")
	for _, v := range l.Versions {
		name := v.Version
		if v.IsActive {
			name += " *"
		}
		steps, took := "–", "–"
		if v.AvgStepCount > 0 {
			steps = fmt.Sprintf("%.1f", v.AvgStepCount)
		}
		if v.AvgRecoverySecs > 0 {
			took = formatDuration(v.AvgRecoverySecs)
		}
		note := ""
		switch {
		case l.Baseline != nil && v.Version == l.Baseline.Version:
			note = "  ← baseline"
		case l.Latest != nil && v.Version == l.Latest.Version:
			note = "  ← latest judged"
		case v.TotalRuns < playbookMinRuns:
			note = fmt.Sprintf("  (under %d runs, not judged)", playbookMinRuns)
		}
		fmt.Fprintf(&b, "  %-10s %5d  %8s  %9s  %9s%s\n", name, v.TotalRuns, pctText(successRate(v)), steps, took, note)
	}
	b.WriteString("  * = the active version   SUCCESS = resolved + transitioned\n")

	b.WriteString("\n  ")
	if l.Baseline == nil {
		fmt.Fprintf(&b, "Not enough versions to say whether this playbook is improving: it takes two with at least %d runs each.\n", playbookMinRuns)
		return b.String()
	}
	fmt.Fprintf(&b, "%s (%d runs) against %s (%d runs):\n", l.Baseline.Version, l.Baseline.TotalRuns, l.Latest.Version, l.Latest.TotalRuns)
	for _, c := range l.Changes {
		fmt.Fprintf(&b, "    %-18s %8s → %-8s %s\n", c.Name, c.From, c.To, c.Direction)
	}
	fmt.Fprintf(&b, "\n  %s.\n", strings.ToUpper(l.Verdict[:1])+l.Verdict[1:])
	// Say what the verdict rests on: a verdict resting on one rate while the steps and
	// the time did not move reads very differently from one that moved all three.
	if line := changeSummary(l.Changes); line != "" {
		b.WriteString("  " + line + "\n")
	}
	b.WriteString("  The runs include fault-injection runs, which is where most of a version's evidence comes from.\n")
	b.WriteString("  Every run of a version counts, including ones that failed for a reason outside the playbook\n")
	b.WriteString("  (a broken fault, an unreachable database): a version's figures are only as clean as its runs.\n")
	b.WriteString("  To judge a version against another on clean certification batches instead:\n")
	fmt.Fprintf(&b, "  faulttest vault playbook-compare %s\n", l.SeriesID)
	return b.String()
}

// ── recurrence loop ─────────────────────────────────────────────────────────

// occurrence is one resolved incident of a failure class.
type occurrence struct {
	IncidentID string
	// RunID is the incident's entry run (plr_...), what `vault incidents` takes.
	RunID  string
	At     time.Time
	Origin string
	// WorkSeconds is the time the runs took, summed: the investigation and the
	// repair, without the time spent waiting for a person between them. It is what a
	// better playbook can change. WallSeconds is from detection to resolution.
	WorkSeconds, WallSeconds int64
	// DraftCaptured says a playbook draft was made from this incident: the memory
	// was written down.
	DraftCaptured bool
	// Series are the playbook series the incident's runs used, in the order they started, each once.
	Series []string
	// Used maps each of those series to the version (pb_...) its first run in this incident
	// started with, as the run recorded it. A run with no version recorded leaves the series out.
	Used map[string]string
}

// recurrenceGroup is one failure class and how often and how fast it was handled.
type recurrenceGroup struct {
	Attribution string
	Occurrences []occurrence // oldest first
	Verdict     string       // learningNotEnough, or faster, slower or same
	// First is the first occurrence's work time and LaterMedian the median of the
	// later ones, when there are enough of them.
	FirstSeconds int64
	LaterMedian  float64
}

// Recurrence verdicts, in addition to learningNotEnough.
const (
	recurrenceFaster = "faster"
	recurrenceSlower = "slower"
	recurrenceSame   = "same"
)

// workSeconds is the time an incident's runs took.
func workSeconds(runs []audit.RunSpan) int64 {
	var total time.Duration
	for _, r := range runs {
		if !r.StartedAt.IsZero() && !r.CompletedAt.IsZero() && r.CompletedAt.After(r.StartedAt) {
			total += r.CompletedAt.Sub(r.StartedAt)
		}
	}
	return int64(total.Round(time.Second) / time.Second)
}

// recurrenceGroups groups the resolved incidents of a listing (fetched with
// include=runs) by the root-cause class they were attributed to. An incident with
// no class, or one the classifier could not name, cannot be grouped: it is counted
// in unattributed and left out. Groups come sorted by class.
func recurrenceGroups(l *audit.IncidentListing) (groups []recurrenceGroup, unattributed int) {
	byClass := map[string]*recurrenceGroup{}
	if l != nil {
		for _, inc := range l.Incidents {
			i := inc.Incident
			if i == nil || i.Status != audit.IncidentStatusResolved {
				continue
			}
			class := strings.TrimSpace(i.Attribution)
			if class == "" || strings.EqualFold(class, "unknown") {
				unattributed++
				continue
			}
			work := workSeconds(inc.Runs)
			if work <= 0 {
				continue
			}
			o := occurrence{IncidentID: i.IncidentID, RunID: i.EntryRunID, At: i.DetectedAt, Origin: i.Origin, WorkSeconds: work, DraftCaptured: i.DraftPlaybookID != ""}
			for _, r := range inc.Runs {
				if r.SeriesID != "" && !slices.Contains(o.Series, r.SeriesID) {
					o.Series = append(o.Series, r.SeriesID)
				}
				if r.SeriesID != "" && r.PlaybookID != "" {
					if o.Used == nil {
						o.Used = map[string]string{}
					}
					if _, seen := o.Used[r.SeriesID]; !seen {
						o.Used[r.SeriesID] = r.PlaybookID
					}
				}
			}
			if !i.ResolvedAt.IsZero() && i.ResolvedAt.After(i.DetectedAt) {
				o.WallSeconds = int64(i.ResolvedAt.Sub(i.DetectedAt).Round(time.Second) / time.Second)
			}
			g := byClass[class]
			if g == nil {
				g = &recurrenceGroup{Attribution: class, Verdict: learningNotEnough}
				byClass[class] = g
			}
			g.Occurrences = append(g.Occurrences, o)
		}
	}
	for _, g := range byClass {
		sort.SliceStable(g.Occurrences, func(i, j int) bool { return g.Occurrences[i].At.Before(g.Occurrences[j].At) })
		if len(g.Occurrences) >= recurrenceMinSeen {
			g.FirstSeconds = g.Occurrences[0].WorkSeconds
			later := make([]float64, 0, len(g.Occurrences)-1)
			for _, o := range g.Occurrences[1:] {
				later = append(later, float64(o.WorkSeconds))
			}
			g.LaterMedian = median(later)
			ratio := g.LaterMedian / float64(g.FirstSeconds)
			switch {
			case ratio < learningImprovedBelow:
				g.Verdict = recurrenceFaster
			case ratio > learningWorseAbove:
				g.Verdict = recurrenceSlower
			default:
				g.Verdict = recurrenceSame
			}
		}
		groups = append(groups, *g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].Attribution < groups[j].Attribution })
	return groups, unattributed
}

func formatRecurrence(scope, origin string, groups []recurrenceGroup, unattributed int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Recurrence loop: %s\n", scope)
	seen := 0
	for _, g := range groups {
		seen += len(g.Occurrences)
	}
	if seen == 0 {
		fmt.Fprintf(&b, "  No resolved incident with a root-cause class among the %s incidents.\n", originWords(origin))
	} else {
		fmt.Fprintf(&b, "  %d resolved incident(s) in %d failure class(es) (%s incidents)\n\n", seen, len(groups), originWords(origin))
		fmt.Fprintf(&b, "  %-34s %5s  %10s  %14s  %s\n", "FAILURE CLASS", "SEEN", "FIRST", "LATER (MEDIAN)", "VERDICT")
		for _, g := range groups {
			first, later, verdict := "–", "–", ""
			switch {
			case g.Verdict != learningNotEnough:
				first, later, verdict = rdSpan(g.FirstSeconds), rdSpan(int64(g.LaterMedian+0.5)), g.Verdict
			case len(g.Occurrences) == 1:
				first, verdict = rdSpan(g.Occurrences[0].WorkSeconds), "seen once"
			default:
				first, later = rdSpan(g.Occurrences[0].WorkSeconds), rdSpan(g.Occurrences[1].WorkSeconds)
				verdict = fmt.Sprintf("seen %d times: it takes %d to say", len(g.Occurrences), recurrenceMinSeen)
			}
			fmt.Fprintf(&b, "  %-34s %5d  %10s  %14s  %s\n", g.Attribution, len(g.Occurrences), first, later, verdict)
		}
		for _, g := range groups {
			if len(g.Occurrences) < 2 {
				continue
			}
			fmt.Fprintf(&b, "\n  %s\n", g.Attribution)
			for i, o := range g.Occurrences {
				line := fmt.Sprintf("    %2d  %s  %-13s  worked %-9s wall %-9s", i+1, o.At.UTC().Format("2006-01-02 15:04"), o.RunID, rdSpan(o.WorkSeconds), rdSpan(o.WallSeconds))
				if o.DraftCaptured {
					line += "  draft captured"
				}
				if origin == "all" && o.Origin != "" {
					line += "  [" + o.Origin + "]"
				}
				b.WriteString(line + "\n")
			}
		}
	}
	if unattributed > 0 {
		fmt.Fprintf(&b, "\n  %d resolved incident(s) have no root-cause class and cannot be grouped.\n", unattributed)
	}
	b.WriteString("\n  \"worked\" is the time the runs took, without the waits for a person between them;\n")
	b.WriteString("  \"wall\" is from detection to resolution. A faster repeat is not shown to be the work of\n")
	b.WriteString("  any one playbook change: it can also be a different target or a warmer system.\n")
	return b.String()
}
