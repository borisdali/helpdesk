package audit

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newExerciseTestStore(t *testing.T) (*ExerciseStore, *Store) {
	t.Helper()
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	es, err := NewExerciseStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("NewExerciseStore: %v", err)
	}
	return es, store
}

func goodExercise(fault string, finished time.Time) ExerciseRecord {
	return ExerciseRecord{
		Kind: ExerciseKindFaulttest, RunID: "ftr_" + fault, FaultID: fault, FaultImpact: "data",
		TargetKey: "orders-clone", TargetEndpoint: "clone.test:5433", TargetSystemID: "7001",
		License: ExerciseLicenseDrill, LicenseDrillID: "drl_good",
		Outcome:   ExerciseCompleted,
		StartedAt: finished.Add(-2 * time.Minute), FinishedAt: finished,
		Hops: []ExerciseHop{{SeriesID: "pbs_pgbackrest_pitr_remediate", RunID: "plr_aaaa0001", Outcome: "resolved",
			DurationSeconds: 37, DurationSource: DrillDurationObserved}},
	}
}

func TestExerciseStore_SaveGetRoundTrip(t *testing.T) {
	es, _ := newExerciseTestStore(t)
	fin := time.Now().UTC().Truncate(time.Second)
	in := goodExercise("db-pitr-dropped-table", fin)
	in.RecordedBy = "alice"
	saved, err := es.Save(in)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if !strings.HasPrefix(saved.ExerciseID, "exr_") || saved.RecordedAt.IsZero() {
		t.Fatalf("id / recorded_at not assigned: %+v", saved)
	}
	got, err := es.Get(saved.ExerciseID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.FaultID != "db-pitr-dropped-table" || got.License != ExerciseLicenseDrill || got.LicenseDrillID != "drl_good" ||
		got.TargetEndpoint != "clone.test:5433" || got.TargetSystemID != "7001" || got.RecordedBy != "alice" ||
		!got.FinishedAt.Equal(fin) || len(got.Hops) != 1 || got.Hops[0].RunID != "plr_aaaa0001" ||
		got.Hops[0].DurationSeconds != 37 || got.Hops[0].Outcome != "resolved" {
		t.Errorf("round trip lost fields: %+v", got)
	}
	if _, err := es.Get("exr_nope"); err != ErrExerciseNotFound {
		t.Errorf("Get of an unknown id = %v, want ErrExerciseNotFound", err)
	}
}

func TestExerciseStore_RecordsAreImmutable(t *testing.T) {
	es, _ := newExerciseTestStore(t)
	e := goodExercise("f", time.Now())
	e.ExerciseID = "exr_fixed01"
	if _, err := es.Save(e); err != nil {
		t.Fatal(err)
	}
	if _, err := es.Save(e); err == nil {
		t.Fatal("saving the same exercise id twice must fail, records are immutable")
	}
}

// Everything Validate refuses, each on its own: a record that gets past a check it should not have is the harm.
func TestExerciseRecord_Validate(t *testing.T) {
	fin := time.Now().UTC()
	exempt := func() ExerciseRecord {
		e := goodExercise("f", fin)
		e.License, e.LicenseDrillID, e.LicenseExemptWhy = ExerciseLicenseExempt, "", ExerciseExemptLabTag
		return e
	}
	if err := goodExercise("f", fin).Validate(); err != nil {
		t.Fatalf("a good drill-licensed exercise: %v", err)
	}
	if err := exempt().Validate(); err != nil {
		t.Fatalf("a good exempt exercise: %v", err)
	}
	for _, c := range []struct {
		name   string
		mutate func() ExerciseRecord
		want   string
	}{
		{"no fault", func() ExerciseRecord { e := goodExercise("f", fin); e.FaultID = ""; return e }, "fault_id is required"},
		{"an unknown kind", func() ExerciseRecord { e := goodExercise("f", fin); e.Kind = "failover"; return e }, `kind "failover"`},
		{"an unknown outcome", func() ExerciseRecord { e := goodExercise("f", fin); e.Outcome = "refused"; return e }, `outcome "refused"`},
		{"no license", func() ExerciseRecord { e := goodExercise("f", fin); e.License = ""; return e }, "license"},
		{"a drill license with no drill", func() ExerciseRecord { e := goodExercise("f", fin); e.LicenseDrillID = ""; return e }, "needs license_drill_id"},
		{"a drill license with no endpoint", func() ExerciseRecord { e := goodExercise("f", fin); e.TargetEndpoint = ""; return e }, "needs target_endpoint"},
		{"a drill license with no system id", func() ExerciseRecord { e := goodExercise("f", fin); e.TargetSystemID = ""; return e }, "needs target_endpoint and target_system_id"},
		{"a drill license that also says exempt", func() ExerciseRecord {
			e := goodExercise("f", fin)
			e.LicenseExemptWhy = ExerciseExemptLabTag
			return e
		}, "not one licensed by a drill"},
		{"an exempt license with no reason", func() ExerciseRecord { e := exempt(); e.LicenseExemptWhy = ""; return e }, "needs license_exempt_why"},
		{"an exempt license with an invented reason", func() ExerciseRecord { e := exempt(); e.LicenseExemptWhy = "trust-me"; return e }, "needs license_exempt_why"},
		{"an exempt license that names a drill", func() ExerciseRecord { e := exempt(); e.LicenseDrillID = "drl_x"; return e }, "not an exempt one"},
		{"finish before start", func() ExerciseRecord {
			e := goodExercise("f", fin)
			e.FinishedAt = e.StartedAt.Add(-time.Second)
			return e
		}, "finished_at is before started_at"},
		{"a hop with no series", func() ExerciseRecord { e := goodExercise("f", fin); e.Hops[0].SeriesID = ""; return e }, "series_id is required"},
		{"a hop with no run", func() ExerciseRecord { e := goodExercise("f", fin); e.Hops[0].RunID = ""; return e }, "run_id is required"},
		{"a hop with a negative duration", func() ExerciseRecord { e := goodExercise("f", fin); e.Hops[0].DurationSeconds = -1; return e }, "cannot be negative"},
		{"a hop whose duration is reported", func() ExerciseRecord {
			e := goodExercise("f", fin)
			e.Hops[0].DurationSource = DrillDurationReported
			return e
		}, `must be "observed"`},
		{"a hop with no duration source", func() ExerciseRecord { e := goodExercise("f", fin); e.Hops[0].DurationSource = ""; return e }, `must be "observed"`},
	} {
		err := c.mutate().Validate()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one containing %q", c.name, err, c.want)
		}
	}
}

func TestExerciseStore_ListFiltersAndOrder(t *testing.T) {
	es, _ := newExerciseTestStore(t)
	base := time.Now().UTC().Truncate(time.Second)
	mk := func(fault, sys, outcome, license, drill string, finished time.Time) {
		t.Helper()
		e := goodExercise(fault, finished)
		e.RunID = "run-" + fault + "-" + finished.Format("150405")
		e.TargetSystemID, e.Outcome, e.Hops = sys, outcome, nil
		if license == ExerciseLicenseExempt {
			e.License, e.LicenseDrillID, e.LicenseExemptWhy = license, "", ExerciseExemptLabTag
		} else {
			e.LicenseDrillID = drill
		}
		if _, err := es.Save(e); err != nil {
			t.Fatal(err)
		}
	}
	mk("f-a", "1", ExerciseCompleted, ExerciseLicenseDrill, "drl_1", base.Add(-3*time.Hour))
	mk("f-a", "2", ExerciseAgentFailed, ExerciseLicenseDrill, "drl_2", base.Add(-2*time.Hour))
	mk("f-b", "1", ExerciseCompleted, ExerciseLicenseExempt, "", base.Add(-1*time.Hour))

	count := func(q ExerciseQuery) int {
		t.Helper()
		out, err := es.List(q)
		if err != nil {
			t.Fatal(err)
		}
		return len(out)
	}
	for _, c := range []struct {
		name string
		q    ExerciseQuery
		want int
	}{
		{"all", ExerciseQuery{}, 3},
		{"a fault", ExerciseQuery{FaultID: "f-a"}, 2},
		{"a system", ExerciseQuery{TargetSystemID: "1"}, 2},
		{"an outcome", ExerciseQuery{Outcome: ExerciseAgentFailed}, 1},
		{"a license", ExerciseQuery{License: ExerciseLicenseExempt}, 1},
		{"a drill", ExerciseQuery{LicenseDrillID: "drl_2"}, 1},
		{"a kind", ExerciseQuery{Kind: ExerciseKindFaulttest}, 3},
		{"since", ExerciseQuery{Since: base.Add(-150 * time.Minute)}, 2},
		{"a limit", ExerciseQuery{Limit: 1}, 1},
		{"nothing matches", ExerciseQuery{FaultID: "f-a", License: ExerciseLicenseExempt}, 0},
	} {
		if got := count(c.q); got != c.want {
			t.Errorf("%s: %d exercises, want %d", c.name, got, c.want)
		}
	}
	out, _ := es.List(ExerciseQuery{})
	if out[0].FaultID != "f-b" || out[2].FaultID != "f-a" {
		t.Errorf("not newest first: %s, %s, %s", out[0].FaultID, out[1].FaultID, out[2].FaultID)
	}
}

// A run is one restore: the store can say which exercise already has it. The LIKE that finds candidates treats an underscore as
// "any character", so the answer must be checked exactly.
func TestExerciseStore_UsingRunIsExact(t *testing.T) {
	es, _ := newExerciseTestStore(t)
	e := goodExercise("f", time.Now())
	e.Hops[0].RunID = "plr_ab12cd34"
	saved, err := es.Save(e)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := es.UsingRun("plr_ab12cd34"); err != nil || got == nil || got.ExerciseID != saved.ExerciseID {
		t.Errorf("UsingRun of a hop's run = %v, %v, want %s", got, err, saved.ExerciseID)
	}
	for _, other := range []string{"plr_ab12cd35", "plrXab12cd34", "plr_ab12cd3", "", "%"} {
		if got, err := es.UsingRun(other); err != nil || got != nil {
			t.Errorf("UsingRun(%q) = %v, %v, want nil", other, got, err)
		}
	}
}

func TestExerciseEvent_Wire(t *testing.T) {
	ev := Event{EventType: EventTypeExercise, Exercise: &ExerciseRecord{ExerciseID: "exr_1"}}
	b, err := json.Marshal(ev)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["exercise"]; !ok || string(EventTypeExercise) != "exercise" {
		t.Errorf("the event lost its exercise payload: %s", b)
	}
	// An event without one does not carry the key (and so hashes as it always did).
	b, _ = json.Marshal(Event{EventType: EventTypeDelegation})
	if strings.Contains(string(b), `"exercise"`) {
		t.Errorf("an ordinary event carries an exercise key: %s", b)
	}
}

// The estimator can read a hop's duration, so the event that records it is hash-covered: editing the license, the outcome or a
// duration afterwards breaks the chain. Events without an exercise keep their hash (TestComputeEventHash_UnchangedForEventsWithoutADrill).
func TestComputeEventHash_CoversTheExercise(t *testing.T) {
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	mk := func(mutate func(*ExerciseRecord)) *Event {
		e := goodExercise("f", ts)
		e.ExerciseID, e.RecordedAt = "exr_1", ts
		if mutate != nil {
			mutate(&e)
		}
		return &Event{EventID: "evt_x", Timestamp: ts, EventType: EventTypeExercise, Exercise: &e}
	}
	base := ComputeEventHash(mk(nil))
	if base == legacyHash(mk(nil)) {
		t.Error("an exercise event hashes like one without an exercise")
	}
	for name, mutate := range map[string]func(*ExerciseRecord){
		"the license": func(e *ExerciseRecord) {
			e.License, e.LicenseDrillID, e.LicenseExemptWhy = ExerciseLicenseExempt, "", ExerciseExemptLabTag
		},
		"the drill":        func(e *ExerciseRecord) { e.LicenseDrillID = "drl_other" },
		"the outcome":      func(e *ExerciseRecord) { e.Outcome = ExerciseAgentFailed },
		"a hop's duration": func(e *ExerciseRecord) { e.Hops[0].DurationSeconds = 3 },
		"a hop's run":      func(e *ExerciseRecord) { e.Hops[0].RunID = "plr_other" },
		"the target":       func(e *ExerciseRecord) { e.TargetEndpoint = "prod.test:5432" },
	} {
		if ComputeEventHash(mk(mutate)) == base {
			t.Errorf("changing %s did not change the hash", name)
		}
	}
}

func TestStoreChain_VerifiesWithExerciseEventsAndCatchesAnEditedHop(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	rec := func(e *Event) {
		t.Helper()
		if err := store.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	rec(&Event{EventType: EventTypeDelegation, Session: Session{ID: "s"}, Input: Input{UserQuery: "one"}})
	e := goodExercise("f", time.Now().UTC())
	e.ExerciseID, e.RecordedAt = "exr_x", time.Now().UTC()
	rec(&Event{EventType: EventTypeExercise, TraceID: e.ExerciseID, Exercise: &e})
	rec(&Event{EventType: EventTypeDelegation, Session: Session{ID: "s"}, Input: Input{UserQuery: "three"}})

	if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid || st.TotalEvents != 3 {
		t.Fatalf("chain with an exercise in it: %+v (%v)", st, err)
	}
	// Make a restore look faster, behind the store's back: the raw JSON is what verification reads.
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE audit_events SET raw_json = REPLACE(raw_json, '"duration_seconds":37', '"duration_seconds":3') WHERE event_type = 'exercise'`); err != nil {
		t.Fatal(err)
	}
	st, err := store.VerifyIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid {
		t.Error("editing a recorded hop's duration did not break the chain")
	}
}

func TestNormalizeEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"localhost:5432":              "localhost:5432",
		"127.0.0.1:5432":              "localhost:5432",
		"[::1]:5432":                  "localhost:5432",
		"DB1.Example.com:5433":        "db1.example.com:5433",
		"db1.example.com":             "db1.example.com:5432",
		"db1.example.com:5433/orders": "db1.example.com:5433",
		"  clone.test:5433 ":          "clone.test:5433",
	} {
		if got := NormalizeEndpoint(in); got != want {
			t.Errorf("NormalizeEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}
