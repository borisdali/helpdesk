package main

import (
	"errors"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func ptr64(v int64) *int64 { return &v }

// restoreDecisions is a restore that was planned from basis with planned seconds,
// proceeded and ended with the given decision after took seconds.
func restoreDecisions(at time.Time, planned int64, basis string, took int64, outcome string) []narrativeRecoveryDecision {
	opt := audit.DecisionOption{Name: "restore", Chosen: true, BudgetDurationSeconds: ptr64(planned), BudgetDurationBasis: basis}
	bytes := uint64(22 << 20)
	return []narrativeRecoveryDecision{
		{At: at.Add(-time.Minute), Decision: audit.RecoveryDecision{Stage: audit.RecoveryStagePlan, Options: []audit.DecisionOption{opt}}},
		{At: at.Add(-30 * time.Second), Decision: audit.RecoveryDecision{Stage: audit.RecoveryStageExecution, Decision: audit.RecoveryDecisionProceeded, RestoreBytes: &bytes, Options: []audit.DecisionOption{opt}}},
		{At: at, Decision: audit.RecoveryDecision{Stage: audit.RecoveryStageOutcome, Decision: outcome, DurationSeconds: ptr64(took)}},
	}
}

func TestRestoreSampleFrom(t *testing.T) {
	at := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	inc := &audit.Incident{IncidentID: "inc_1", Origin: "real"}

	s, ok := restoreSampleFrom(inc, restoreDecisions(at, 1800, "", 37, "resolved"))
	if !ok {
		t.Fatal("a resolved restore with a plan is a sample")
	}
	if s.PlannedSeconds != 1800 || s.ActualSeconds != 37 || s.PlannedBasis != "" || s.IncidentID != "inc_1" || !s.At.Equal(at) {
		t.Errorf("sample = %+v", s)
	}
	if s.RestoreBytes == nil || *s.RestoreBytes != 22<<20 {
		t.Errorf("the restore size is kept, got %v", s.RestoreBytes)
	}

	if _, ok := restoreSampleFrom(inc, restoreDecisions(at, 1800, "", 37, "escalated")); ok {
		t.Error("a restore that did not end resolved has a time to give up, not to recover: it is not a sample")
	}
	refused := restoreDecisions(at, 1800, "", 37, "resolved")
	refused[1].Decision.Decision = audit.RecoveryDecisionRefused
	if _, ok := restoreSampleFrom(inc, refused); ok {
		t.Error("a refused restore stopped nothing: it is not a sample")
	}
	if _, ok := restoreSampleFrom(inc, restoreDecisions(at, 1800, "", 37, "resolved")[2:]); ok {
		t.Error("an outcome with no plan has nothing to compare with")
	}
	noPlanned := restoreDecisions(at, 1800, "", 37, "resolved")
	noPlanned[0].Decision.Options[0].BudgetDurationSeconds = nil
	noPlanned[1].Decision.Options[0].BudgetDurationSeconds = nil
	if _, ok := restoreSampleFrom(inc, noPlanned); ok {
		t.Error("a plan that recorded no restore time has nothing to compare with")
	}
}

func samplesWithErrors(rel ...float64) []restoreSample {
	var out []restoreSample
	for i, e := range rel {
		// The restore took 100s; the plan was off by e of that.
		out = append(out, restoreSample{
			IncidentID: "inc", At: time.Date(2026, 11, 1+i, 0, 0, 0, 0, time.UTC),
			PlannedSeconds: 100 + int64(e*100), ActualSeconds: 100,
		})
	}
	return out
}

func TestAssessEstimateLoop(t *testing.T) {
	cases := []struct {
		name    string
		rel     []float64
		verdict string
	}{
		{"too few says nothing", []float64{5, 4, 3, 2, 1}, learningNotEnough},
		{"none", nil, learningNotEnough},
		{"plans closing in", []float64{10, 9, 8, 1, 1, 1}, learningImproving},
		{"plans drifting away", []float64{1, 1, 1, 8, 9, 10}, learningWorse},
		{"within noise", []float64{2, 2, 2, 2, 2, 2}, learningFlat},
		{"exact then off", []float64{0, 0, 0, 1, 1, 1}, learningWorse},
		{"exact throughout", []float64{0, 0, 0, 0, 0, 0}, learningFlat},
		{"odd count ignores the middle one", []float64{10, 10, 10, 99, 1, 1, 1}, learningImproving},
	}
	for _, c := range cases {
		l := assessEstimateLoop(samplesWithErrors(c.rel...))
		if l.Verdict != c.verdict {
			t.Errorf("%s: verdict = %s, want %s (early %.2f, late %.2f)", c.name, l.Verdict, c.verdict, l.EarlyMedian, l.LateMedian)
		}
	}
}

func TestLearningSamples_OnlyThisDatabaseSortedAndUnreadCounted(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	incs := []*audit.Incident{
		{IncidentID: "late", EntryRunID: "plr_late", TargetKey: "prod", Origin: "real"},
		{IncidentID: "other", EntryRunID: "plr_other", TargetKey: "staging", Origin: "real"},
		{IncidentID: "early", EntryRunID: "plr_early", TargetKey: "PROD", Origin: "real"},
		{IncidentID: "broken", EntryRunID: "plr_broken", TargetKey: "prod", Origin: "real"},
		{IncidentID: "norun", TargetKey: "prod"},
		nil,
	}
	fetched := map[string]bool{}
	got := learningSamples(incs, "prod", func(run string) ([]narrativeRecoveryDecision, error) {
		fetched[run] = true
		switch run {
		case "plr_late":
			return restoreDecisions(t0.Add(48*time.Hour), 100, "history_longest", 90, "resolved"), nil
		case "plr_early":
			return restoreDecisions(t0, 1800, "", 40, "resolved"), nil
		}
		return nil, errors.New("gateway returned 500")
	})
	if fetched["plr_other"] {
		t.Error("another database's incident must not be fetched")
	}
	if got.Unread != 1 || got.Incidents != 3 {
		t.Errorf("unread = %d, incidents = %d, want 1 and 3", got.Unread, got.Incidents)
	}
	if len(got.Samples) != 2 || got.Samples[0].IncidentID != "early" || got.Samples[1].IncidentID != "late" {
		t.Fatalf("samples = %+v, want early then late", got.Samples)
	}
}

func TestLearningSamples_AccountsForIncidentsThatGaveNoRestore(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	incs := []*audit.Incident{
		{EntryRunID: "plr_slow", TargetKey: "prod"},
		{EntryRunID: "plr_esc", TargetKey: "prod"},
		{EntryRunID: "plr_old", TargetKey: "prod"},
		{EntryRunID: "plr_none", TargetKey: "prod"},
	}
	noTime := restoreDecisions(t0, 1800, "", 40, "resolved")
	noTime[0].Decision.Options[0].BudgetDurationSeconds = nil
	noTime[1].Decision.Options[0].BudgetDurationSeconds = nil
	byRun := map[string][]narrativeRecoveryDecision{
		"plr_slow": restoreDecisions(t0, 1800, "", 40, "escalated"),
		"plr_esc":  restoreDecisions(t0, 1800, "", 40, "escalated"),
		"plr_old":  noTime,
		"plr_none": nil, // an incident with no recovery decision at all
	}
	r := learningSamples(incs, "prod", func(run string) ([]narrativeRecoveryDecision, error) { return byRun[run], nil })
	if len(r.Samples) != 0 || r.Incidents != 4 {
		t.Fatalf("read = %+v", r)
	}
	if r.Skipped[skipNotResolve] != 2 || r.Skipped[skipNoDuration] != 1 || r.Skipped[skipNoRestore] != 1 {
		t.Errorf("skipped = %v", r.Skipped)
	}

	out := formatLearningRead(r, "prod")
	for _, want := range []string{"Of 4 incident(s) of this database, 4 gave no restore to learn from:", skipNotResolve, skipNoDuration, skipNoRestore} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestFormatLearningRead_NoIncidentSaysWhereToLook(t *testing.T) {
	out := formatLearningRead(learningRead{}, "pgbackrest-ubuntu-vm")
	if !strings.Contains(out, `holds no incident of "pgbackrest-ubuntu-vm"`) || !strings.Contains(out, "with no database lists the keys") {
		t.Errorf("output:\n%s", out)
	}
	if got := formatLearningRead(learningRead{Incidents: 2, Samples: make([]restoreSample, 2), Skipped: map[string]int{}}, "prod"); got != "" {
		t.Errorf("every incident gave a restore, so there is nothing to account for:\n%s", got)
	}
}

func TestFormatEstimateLoop(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	samples := []restoreSample{
		{IncidentID: "a", RunID: "plr_a", At: t0, Origin: "real", PlannedSeconds: 1800, ActualSeconds: 37},
		{IncidentID: "b", At: t0.Add(24 * time.Hour), Origin: "real", PlannedSeconds: 3, PlannedBasis: "drill_longest", ActualSeconds: 35},
		{IncidentID: "c", At: t0.Add(48 * time.Hour), Origin: "real", PlannedSeconds: 41, PlannedBasis: "history_longest", ActualSeconds: 41},
	}
	out := formatEstimateLoop("prod", "real", assessEstimateLoop(samples))
	for _, want := range []string{
		"Recovery-estimate loop: prod",
		"3 restore(s) with a plan and a resolved outcome (real incidents)",
		"plr_a", "planned 30m 00s", "(declared rto)", "took 37s", "29m 23s shorter than planned",
		"(longest drill)", "32s longer than planned",
		"as planned",
		"Median error by what the plan rested on",
		"Not enough restores to say whether the estimate is improving: it takes 6 with a plan and an outcome, there are 3.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "fault-injection restores") {
		t.Error("a real-only view has no fault-injection caveat")
	}

	if got := formatEstimateLoop("prod", "all", assessEstimateLoop(samples)); !strings.Contains(got, "never count toward the estimate itself") || !strings.Contains(got, "[real]") {
		t.Errorf("a mixed view says so and labels each restore:\n%s", got)
	}

	empty := formatEstimateLoop("prod", "real", assessEstimateLoop(nil))
	if !strings.Contains(empty, "No restore of this database") {
		t.Errorf("empty:\n%s", empty)
	}

	trend := formatEstimateLoop("prod", "real", assessEstimateLoop(samplesWithErrors(10, 9, 8, 1, 1, 1)))
	if !strings.Contains(trend, "Improving: the median error of the first 3 restores was 900%, of the last 3 100%.") {
		t.Errorf("trend line:\n%s", trend)
	}
}
