package audit

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func costTestStores(t *testing.T) (*Store, *PlaybookRunStore, *PlaybookRunStepStore, *CertCostStore) {
	t.Helper()
	raw, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	runs, err := NewPlaybookRunStore(raw.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := NewPlaybookRunStepStore(raw.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	costs, err := NewCertCostStore(raw.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	return raw, runs, steps, costs
}

// RecentCost reads the n most recent runs of one version: their average steps and the
// average time they took. Older runs, and other versions' runs, are left out.
func TestRecentCost_MeasuresTheMostRecentRunsOfOneVersion(t *testing.T) {
	ctx := context.Background()
	_, runs, steps, _ := costTestStores(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	add := func(id, pb string, startOffset time.Duration, took time.Duration, nsteps int) {
		t.Helper()
		started := base.Add(startOffset)
		r := &PlaybookRun{RunID: id, PlaybookID: pb, SeriesID: "pbs_c", Outcome: "resolved", StartedAt: started, CompletedAt: started.Add(took)}
		if err := runs.Record(ctx, r); err != nil {
			t.Fatalf("Record %s: %v", id, err)
		}
		for i := 0; i < nsteps; i++ {
			if err := steps.CreateStep(ctx, &PlaybookRunStep{RunID: id, StepIndex: i + 1, Agent: "a", Tool: "t"}); err != nil {
				t.Fatalf("step: %v", err)
			}
		}
	}
	// An old run of the version, outside the last three, then three recent ones, and a run
	// of another version in between that must not count.
	add("r_old", "pb_new", 0, 600*time.Second, 20)
	add("r1", "pb_new", 1*time.Hour, 40*time.Second, 4)
	add("r_other", "pb_old", 90*time.Minute, 500*time.Second, 9)
	add("r2", "pb_new", 2*time.Hour, 50*time.Second, 5)
	add("r3", "pb_new", 3*time.Hour, 60*time.Second, 6)

	got, err := runs.RecentCost(ctx, "pb_new", 3)
	if err != nil {
		t.Fatal(err)
	}
	if got.Runs != 3 || math.Abs(got.AvgSteps-5) > 1e-9 || math.Abs(got.AvgWorkSecs-50) > 1e-9 {
		t.Errorf("RecentCost(3) = %+v, want 3 runs, 5 steps, 50s", got)
	}
	if got, _ := runs.RecentCost(ctx, "pb_new", 10); got.Runs != 4 {
		t.Errorf("asking for more than there are returns what there is, got %d runs", got.Runs)
	}
	if got, err := runs.RecentCost(ctx, "pb_missing", 3); err != nil || got != (RunCost{}) {
		t.Errorf("a version with no runs is a zero cost: %+v %v", got, err)
	}
	if got, err := runs.RecentCost(ctx, "", 3); err != nil || got != (RunCost{}) {
		t.Errorf("no version is a zero cost: %+v %v", got, err)
	}
}

// A run still in progress counts for its steps and not for a time.
func TestRecentCost_UnfinishedRunHasNoTime(t *testing.T) {
	ctx := context.Background()
	_, runs, _, _ := costTestStores(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	if err := runs.Record(ctx, &PlaybookRun{RunID: "a", PlaybookID: "pb", SeriesID: "s", StartedAt: base, CompletedAt: base.Add(30 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	if err := runs.Record(ctx, &PlaybookRun{RunID: "b", PlaybookID: "pb", SeriesID: "s", StartedAt: base.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	got, err := runs.RecentCost(ctx, "pb", 5)
	if err != nil || got.Runs != 2 || math.Abs(got.AvgWorkSecs-30) > 1e-9 {
		t.Errorf("RecentCost = %+v %v, want 2 runs and the finished one's 30s", got, err)
	}
}

func TestCertCostStore_HistoryNewestFirst(t *testing.T) {
	ctx := context.Background()
	_, _, _, costs := costTestStores(t)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for i, v := range []string{"1.5", "1.6", "1.7"} {
		if err := costs.Record(ctx, &CertCost{FaultID: "f", DiagnosisModel: "m", SeriesID: "pbs_x", PlaybookID: "pb_" + v, PlaybookVersion: v,
			NRuns: 5, Runs: 5, AvgSteps: 4.8 + float64(i), AvgWorkSecs: 50, RecordedAt: base.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	// Another fault and another model are kept apart.
	if err := costs.Record(ctx, &CertCost{FaultID: "other", DiagnosisModel: "m", PlaybookVersion: "9.9"}); err != nil {
		t.Fatal(err)
	}
	if err := costs.Record(ctx, &CertCost{FaultID: "f", DiagnosisModel: "other-model", PlaybookVersion: "8.8"}); err != nil {
		t.Fatal(err)
	}
	got, err := costs.History(ctx, "f", "m", 10)
	if err != nil || len(got) != 3 {
		t.Fatalf("History = %d rows, %v", len(got), err)
	}
	for i, want := range []string{"1.7", "1.6", "1.5"} {
		if got[i].PlaybookVersion != want {
			t.Errorf("row %d = %s, want %s (newest first)", i, got[i].PlaybookVersion, want)
		}
	}
	if fmt.Sprintf("%.1f", got[0].AvgSteps) != "6.8" || got[0].Runs != 5 || got[0].PlaybookID != "pb_1.7" {
		t.Errorf("a row loses a field: %+v", got[0])
	}
	if lim, _ := costs.History(ctx, "f", "m", 1); len(lim) != 1 {
		t.Errorf("limit 1 = %d rows", len(lim))
	}
	if err := costs.Record(ctx, &CertCost{}); err == nil {
		t.Error("a cost with no fault_id must be refused")
	}
}
