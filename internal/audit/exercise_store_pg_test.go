package audit

import (
	"strings"
	"testing"
	"time"
)

// The exercise store on PostgreSQL, where the dev and production auditd run. It uses the throwaway database of the multi-writer
// test (HELPDESK_TEST_PG_ADMIN_DSN; a skip is a failure under HELPDESK_REQUIRE_INFRA), because what differs is exactly what SQLite
// cannot show: placeholder rewriting, text timestamps compared in SQL, ON CONFLICT on the claims, and writers that really race.

func newExercisePGStore(t *testing.T) *ExerciseStore {
	t.Helper()
	store, err := NewStore(StoreConfig{DSN: pgTestDSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if !store.IsPostgres() {
		t.Fatal("the store is not on PostgreSQL")
	}
	es, err := NewExerciseStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestExerciseStore_PostgreSQLRoundTripImmutabilityAndFilters(t *testing.T) {
	es := newExercisePGStore(t)
	base := time.Now().UTC().Truncate(time.Second)

	in := goodExercise("db-pitr-dropped-table", base.Add(-3*time.Hour))
	in.ExerciseID, in.RecordedBy = "exr_pg000001", "alice"
	saved, err := es.Save(in)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := es.Get(saved.ExerciseID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FaultID != in.FaultID || got.LicenseDrillID != "drl_good" || got.RecordedBy != "alice" ||
		!got.FinishedAt.Equal(in.FinishedAt) || len(got.Hops) != 1 || got.Hops[0].RunID != "plr_aaaa0001" || got.Hops[0].DurationSeconds != 37 {
		t.Errorf("round trip lost fields: %+v", got)
	}
	if _, err := es.Save(in); err == nil {
		t.Error("saving the same exercise id twice must fail on PostgreSQL too")
	}
	if _, err := es.Get("exr_nope"); err != ErrExerciseNotFound {
		t.Errorf("Get of an unknown id = %v, want ErrExerciseNotFound", err)
	}

	mk := func(id, fault, sys, outcome string, finished time.Time) {
		t.Helper()
		e := goodExercise(fault, finished)
		e.ExerciseID, e.RunID, e.TargetSystemID, e.Outcome, e.Hops = id, "run-"+id, sys, outcome, nil
		if _, err := es.Save(e); err != nil {
			t.Fatal(err)
		}
	}
	mk("exr_pg000002", "f-a", "2", ExerciseAgentFailed, base.Add(-2*time.Hour))
	mk("exr_pg000003", "f-b", "1", ExerciseCompleted, base.Add(-1*time.Hour))

	count := func(q ExerciseQuery) int {
		t.Helper()
		out, err := es.List(q)
		if err != nil {
			t.Fatal(err)
		}
		return len(out)
	}
	for name, c := range map[string]struct {
		q    ExerciseQuery
		want int
	}{
		"all":        {ExerciseQuery{}, 3},
		"a fault":    {ExerciseQuery{FaultID: "f-a"}, 1},
		"a system":   {ExerciseQuery{TargetSystemID: "1"}, 1},
		"an outcome": {ExerciseQuery{Outcome: ExerciseAgentFailed}, 1},
		"a drill":    {ExerciseQuery{LicenseDrillID: "drl_good"}, 3},
		"since":      {ExerciseQuery{Since: base.Add(-150 * time.Minute)}, 2},
		"a limit":    {ExerciseQuery{Limit: 1}, 1},
	} {
		if got := count(c.q); got != c.want {
			t.Errorf("%s: %d exercises, want %d", name, got, c.want)
		}
	}
	out, _ := es.List(ExerciseQuery{})
	if out[0].ExerciseID != "exr_pg000003" || out[2].ExerciseID != "exr_pg000001" {
		t.Errorf("not newest first: %s, %s, %s", out[0].ExerciseID, out[1].ExerciseID, out[2].ExerciseID)
	}
}

// Writers that really race: on PostgreSQL the primary key, not the single-writer lock of SQLite, is what says who got there first.
func TestExerciseStore_PostgreSQLClaimsHoldUnderConcurrentWriters(t *testing.T) {
	claimSuite(t, newExercisePGStore(t))
}

func TestExerciseStore_PostgreSQLADeadRequestsClaimIsTakenOver(t *testing.T) {
	deadClaimSuite(t, newExercisePGStore(t))
}

// A claim is a string key; whatever a writer puts in a run id must be a value, never part of the SQL.
func TestExerciseStore_PostgreSQLClaimsTakeAnyRunIDAsAValue(t *testing.T) {
	es := newExercisePGStore(t)
	for _, id := range []string{"plr_'; DROP TABLE exercises; --", `plr_"quoted"`, "plr_%_wild", strings.Repeat("x", 500)} {
		if c, err := es.Claim("exr_inj", []string{HopClaim(id)}); err != nil || c != nil {
			t.Errorf("run id %q: %+v, %v", id, c, err)
		}
	}
	if _, err := es.List(ExerciseQuery{}); err != nil {
		t.Errorf("the exercises table is gone: %v", err)
	}
}
