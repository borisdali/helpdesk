//go:build integration

package integration

import (
	"context"
	"math"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// What a certification batch cost, on Postgres: RecentCost reads the n most recent runs
// of one version (a LEFT JOIN on a step-count subquery, ORDER BY and LIMIT with bound
// parameters) and the cost history keeps one row per batch, newest first. The SQLite tests
// check the same behaviour; this checks the placeholder rewriting and the text timestamps
// on the other backend.
func TestCertCost_Postgres(t *testing.T) {
	dsn := postgresTestDSN(t)
	store, err := audit.NewStore(audit.StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	runs, err := audit.NewPlaybookRunStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	steps, err := audit.NewPlaybookRunStepStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	costs, err := audit.NewCertCostStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	add := func(id, pb string, offset, took time.Duration, nsteps int) {
		t.Helper()
		started := base.Add(offset)
		if err := runs.Record(ctx, &audit.PlaybookRun{RunID: id, PlaybookID: pb, SeriesID: "pbs_pg_cost", Outcome: "resolved",
			StartedAt: started, CompletedAt: started.Add(took)}); err != nil {
			t.Fatalf("Record %s: %v", id, err)
		}
		for i := 0; i < nsteps; i++ {
			if err := steps.CreateStep(ctx, &audit.PlaybookRunStep{RunID: id, StepIndex: i + 1, Agent: "a", Tool: "t"}); err != nil {
				t.Fatalf("step: %v", err)
			}
		}
	}
	add("pgc_old", "pb_pg_cost_v", 0, 600*time.Second, 20)
	add("pgc_1", "pb_pg_cost_v", time.Hour, 40*time.Second, 4)
	add("pgc_2", "pb_pg_cost_v", 2*time.Hour, 60*time.Second, 6)
	add("pgc_other", "pb_pg_cost_other", 90*time.Minute, 500*time.Second, 9)

	got, err := runs.RecentCost(ctx, "pb_pg_cost_v", 2)
	if err != nil {
		t.Fatalf("RecentCost: %v", err)
	}
	if got.Runs != 2 || math.Abs(got.AvgSteps-5) > 1e-9 || math.Abs(got.AvgWorkSecs-50) > 1e-9 {
		t.Errorf("RecentCost = %+v, want the two recent runs of the version: 5 steps, 50s", got)
	}

	for i, v := range []string{"1.5", "1.6"} {
		if err := costs.Record(ctx, &audit.CertCost{FaultID: "pg_cost_fault", DiagnosisModel: "m", SeriesID: "pbs_pg_cost",
			PlaybookID: "pb_" + v, PlaybookVersion: v, NRuns: 5, Runs: 5, AvgSteps: 4.8 + float64(i), AvgWorkSecs: 50,
			RecordedAt: base.Add(time.Duration(i) * time.Hour)}); err != nil {
			t.Fatalf("Record cost: %v", err)
		}
	}
	h, err := costs.History(ctx, "pg_cost_fault", "m", 10)
	if err != nil || len(h) != 2 || h[0].PlaybookVersion != "1.6" || h[1].PlaybookVersion != "1.5" {
		t.Fatalf("History = %v %v, want 1.6 then 1.5", h, err)
	}
	if !h[0].RecordedAt.Equal(base.Add(time.Hour)) {
		t.Errorf("recorded_at round trip = %v, want %v", h[0].RecordedAt, base.Add(time.Hour))
	}
}
