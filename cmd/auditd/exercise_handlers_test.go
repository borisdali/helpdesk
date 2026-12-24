package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

const restoreSeries = "pbs_pgbackrest_pitr_remediate"

type exerciseRig struct {
	srv    *exerciseServer
	drills *audit.RestoreDrillStore
	runs   *audit.PlaybookRunStore
	store  *audit.Store
}

func newExerciseRig(t *testing.T) *exerciseRig {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	es, err := audit.NewExerciseStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := audit.NewRestoreDrillStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := audit.NewPlaybookRunStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	return &exerciseRig{
		srv:    &exerciseServer{store: es, drills: ds, runs: rs, auditStore: store},
		drills: ds, runs: rs, store: store,
	}
}

// drill records a verified drill of prod.test:5432 onto clone.test:5433 (system 7001) and returns its id.
func (g *exerciseRig) drill(t *testing.T, mutate func(*audit.DrillRecord)) string {
	t.Helper()
	fin := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	d := audit.DrillRecord{
		SourceKey: "prod-orders", CloneKey: "orders-clone",
		SourceSystemID: "7001", CloneSystemID: "7001",
		SourceEndpoint: "prod.test:5432", CloneEndpoint: "clone.test:5433",
		Method: audit.DrillMethodPgBackRest, Status: audit.DrillVerified,
		StartedAt: fin.Add(-time.Minute), FinishedAt: fin,
	}
	if mutate != nil {
		mutate(&d)
	}
	saved, err := g.drills.Save(d)
	if err != nil {
		t.Fatal(err)
	}
	return saved.DrillID
}

// run records a playbook run of the series that took the given time and returns its id.
func (g *exerciseRig) run(t *testing.T, series string, took time.Duration, finished bool) string {
	t.Helper()
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	r := &audit.PlaybookRun{SeriesID: series, Outcome: audit.OutcomeResolved, StartedAt: start}
	if finished {
		r.CompletedAt = start.Add(took)
	}
	if err := g.runs.Record(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	return r.RunID
}

func (g *exerciseRig) events(t *testing.T) []audit.Event {
	t.Helper()
	ev, err := g.store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeExercise})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

func exerciseBody(drillID, runID string) map[string]any {
	fin := time.Now().UTC().Add(-30 * time.Minute)
	b := map[string]any{
		"kind": "faulttest", "run_id": "ftr_1", "fault_id": "db-pitr-dropped-table", "fault_impact": "data",
		"target_key": "orders-clone", "target_endpoint": "clone.test:5433", "target_system_id": "7001",
		"license": "drill", "license_drill_id": drillID, "outcome": "completed",
		"started_at": fin.Add(-2 * time.Minute).Format(time.RFC3339), "finished_at": fin.Format(time.RFC3339),
	}
	if runID != "" {
		b["hops"] = []map[string]any{{"series_id": restoreSeries, "run_id": runID, "duration_seconds": 37, "duration_source": "observed"}}
	}
	return b
}

func TestExerciseHandlers_RecordWritesRowAndHashedEvent(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	run := g.run(t, restoreSeries, 37*time.Second, true)
	body := exerciseBody(drill, run)
	body["recorded_by"] = "alice"
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("record: %d %s", rec.Code, rec.Body.String())
	}
	var saved audit.ExerciseRecord
	if err := json.NewDecoder(rec.Body).Decode(&saved); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(saved.ExerciseID, "exr_") || saved.AuditEventID == "" || len(saved.Hops) != 1 || saved.Hops[0].Outcome != audit.OutcomeResolved {
		t.Fatalf("id / event link / hop outcome missing: %+v", saved)
	}
	events := g.events(t)
	if len(events) != 1 {
		t.Fatalf("exercise events: %d", len(events))
	}
	ev := events[0]
	if ev.EventID != saved.AuditEventID || ev.Exercise == nil || ev.Exercise.ExerciseID != saved.ExerciseID || ev.Exercise.LicenseDrillID != drill {
		t.Errorf("event does not carry the exercise: %+v", ev)
	}
	if ev.EventHash == "" || !audit.VerifyEventHash(&ev) {
		t.Error("event is not hash-covered")
	}
	ev.Exercise.Hops[0].DurationSeconds = 3
	if audit.VerifyEventHash(&ev) {
		t.Error("changing a hop's duration did not change the event hash")
	}
}

// A writer holds no license: the server checks the one it names against what is on record. Each refusal leaves nothing behind.
func TestExerciseHandlers_ALicenseThatIsNotOnRecordIsRefused(t *testing.T) {
	g := newExerciseRig(t)
	good := g.drill(t, nil)
	refused := g.drill(t, func(d *audit.DrillRecord) {
		d.Status = audit.DrillRefused
		d.SourceSystemID = "7001"
		d.CloneSystemID = ""
	})
	// A drill that a later record supersedes (a re-verification that failed).
	old := g.drill(t, func(d *audit.DrillRecord) {
		d.SourceKey, d.CloneKey = "prod-b", "clone-b"
		d.CloneEndpoint = "clone-b.test:5433"
	})
	g.drill(t, func(d *audit.DrillRecord) {
		d.SourceKey, d.CloneKey, d.CloneEndpoint = "prod-b", "clone-b", "clone-b.test:5433"
		d.Status, d.Supersedes, d.CloneSystemID = audit.DrillRefused, old, ""
		d.StartedAt = time.Now().UTC().Add(-10 * time.Minute)
		d.FinishedAt = d.StartedAt.Add(time.Minute)
	})
	sameEndpoint := g.drill(t, func(d *audit.DrillRecord) {
		d.SourceKey, d.CloneKey, d.SourceEndpoint = "prod-c", "clone-c", "clone.test:5433"
	})
	otherID := g.drill(t, func(d *audit.DrillRecord) {
		d.SourceKey, d.CloneKey = "prod-d", "clone-d"
		d.SourceSystemID, d.CloneSystemID = "9999", "9999"
	})
	noEndpoints := g.drill(t, func(d *audit.DrillRecord) {
		d.SourceKey, d.CloneKey, d.SourceEndpoint, d.CloneEndpoint = "prod-e", "clone-e", "", ""
	})

	for _, c := range []struct {
		name  string
		drill string
		edit  func(map[string]any)
		want  string
	}{
		{"a drill that is not on record", "drl_nope0000", nil, "drill not found"},
		{"a refused drill", refused, nil, "was refused"},
		{"a superseded drill", old, func(b map[string]any) { b["target_endpoint"] = "clone-b.test:5433" }, "superseded"},
		{"a drill of a clone elsewhere", good, func(b map[string]any) { b["target_endpoint"] = "elsewhere.test:5433" }, "names clone.test:5433 as the clone, not elsewhere.test:5433"},
		{"the real server named as the target", good, func(b map[string]any) { b["target_endpoint"] = "prod.test:5432" }, "names clone.test:5433 as the clone"},
		{"a drill whose source is at the target", sameEndpoint, nil, "source at the target's own endpoint"},
		{"a drill of another system", otherID, func(b map[string]any) { b["target_endpoint"] = "clone.test:5433" }, "different system identifier"},
		{"a drill with no endpoints", noEndpoints, nil, "records no endpoints"},
		{"a target that reports another identifier", good, func(b map[string]any) { b["target_system_id"] = "1234" }, "different system identifier"},
	} {
		body := exerciseBody(c.drill, "")
		if c.edit != nil {
			c.edit(body)
		}
		rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %q, want 400 saying %q", c.name, rec.Code, strings.TrimSpace(rec.Body.String()), c.want)
		}
	}
	if n := len(g.events(t)); n != 0 {
		t.Errorf("%d exercise events left behind by refused records", n)
	}
}

// The loopback names are one place, as they are for the license itself.
func TestExerciseHandlers_TheLicenseComparesEndpointsAsTheHarnessDoes(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, func(d *audit.DrillRecord) { d.CloneEndpoint = "127.0.0.1:5433" })
	body := exerciseBody(drill, "")
	body["target_endpoint"] = "LOCALHOST:5433"
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusCreated {
		t.Errorf("127.0.0.1 and LOCALHOST are one address: %d %s", rec.Code, rec.Body.String())
	}
}

func TestExerciseHandlers_AnExemptExerciseNeedsNoDrill(t *testing.T) {
	g := newExerciseRig(t)
	body := exerciseBody("", "")
	body["license"], body["license_exempt_why"] = "exempt", "lab-tag"
	delete(body, "license_drill_id")
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusCreated {
		t.Fatalf("an exempt exercise: %d %s", rec.Code, rec.Body.String())
	}
	// And an invented reason is not accepted.
	body["license_exempt_why"] = "because"
	body["run_id"] = "ftr_2"
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("an invented exemption: %d, want 400", rec.Code)
	}
}

// A hop's duration is its run's own finish minus its start. A caller that can post an exercise cannot post a faster restore.
func TestExerciseHandlers_AHopIsHeldToItsRun(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	restore := g.run(t, restoreSeries, 37*time.Second, true)
	other := g.run(t, "pbs_something_else", 37*time.Second, true)
	unfinished := g.run(t, restoreSeries, 0, false)

	for _, c := range []struct {
		name string
		hops []map[string]any
		want string
	}{
		{"a run that is not on record", []map[string]any{{"series_id": restoreSeries, "run_id": "plr_nope0000", "duration_seconds": 37, "duration_source": "observed"}}, "is not on record"},
		{"a run of another series", []map[string]any{{"series_id": restoreSeries, "run_id": other, "duration_seconds": 37, "duration_source": "observed"}}, "is a run of pbs_something_else"},
		{"a run that has not finished", []map[string]any{{"series_id": restoreSeries, "run_id": unfinished, "duration_seconds": 5, "duration_source": "observed"}}, "has not finished"},
		{"a faster restore than the run's own", []map[string]any{{"series_id": restoreSeries, "run_id": restore, "duration_seconds": 3, "duration_source": "observed"}}, "took 37s by its own record, not the 3s stated"},
		{"a slower one", []map[string]any{{"series_id": restoreSeries, "run_id": restore, "duration_seconds": 400, "duration_source": "observed"}}, "took 37s by its own record"},
		{"the same run twice", []map[string]any{
			{"series_id": restoreSeries, "run_id": restore, "duration_seconds": 37, "duration_source": "observed"},
			{"series_id": restoreSeries, "run_id": restore, "duration_seconds": 37, "duration_source": "observed"}}, "is listed twice"},
	} {
		body := exerciseBody(drill, "")
		body["hops"] = c.hops
		rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s: %d %q, want 400 saying %q", c.name, rec.Code, strings.TrimSpace(rec.Body.String()), c.want)
		}
	}
	if n := len(g.events(t)); n != 0 {
		t.Errorf("%d exercise events left behind by refused records", n)
	}

	// A second of rounding is allowed, and the server writes the run's own number, not the writer's.
	body := exerciseBody(drill, restore)
	body["hops"] = []map[string]any{{"series_id": restoreSeries, "run_id": restore, "duration_seconds": 38, "duration_source": "observed"}}
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a hop within a second of its run: %d %s", rec.Code, rec.Body.String())
	}
	var saved audit.ExerciseRecord
	_ = json.NewDecoder(rec.Body).Decode(&saved)
	if saved.Hops[0].DurationSeconds != 37 {
		t.Errorf("the stored duration is %ds, want the run's own 37s", saved.Hops[0].DurationSeconds)
	}
}

// One restore is one sample. A run already counted as a hop cannot be a hop of a second exercise, even one for another fault.
func TestExerciseHandlers_ARunIsCountedOnce(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	run := g.run(t, restoreSeries, 37*time.Second, true)
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", exerciseBody(drill, run), nil); rec.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	again := exerciseBody(drill, run)
	again["run_id"], again["fault_id"] = "ftr_other", "db-another-fault"
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", again, nil)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "already a hop of exercise") {
		t.Errorf("the same restore counted in a second exercise: %d %q, want 409", rec.Code, rec.Body.String())
	}
	if n := len(g.events(t)); n != 1 {
		t.Errorf("%d exercise events, want 1", n)
	}
}

func TestExerciseHandlers_OneRunOfOneFaultIsOneExercise(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", exerciseBody(drill, ""), nil); rec.Code != http.StatusCreated {
		t.Fatalf("first: %d %s", rec.Code, rec.Body.String())
	}
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", exerciseBody(drill, ""), nil); rec.Code != http.StatusConflict {
		t.Errorf("the same run of the same fault again: %d, want 409", rec.Code)
	}
	other := exerciseBody(drill, "")
	other["fault_id"] = "db-another-fault"
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", other, nil); rec.Code != http.StatusCreated {
		t.Errorf("the same run id for another fault is a different exercise: %d %s", rec.Code, rec.Body.String())
	}
	// A record with a chosen id that exists is refused, not replaced.
	fixed := exerciseBody(drill, "")
	fixed["exercise_id"], fixed["run_id"] = "exr_fixed001", "ftr_fixed"
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", fixed, nil); rec.Code != http.StatusCreated {
		t.Fatalf("fixed: %d", rec.Code)
	}
	fixed["run_id"] = "ftr_fixed2"
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", fixed, nil); rec.Code != http.StatusConflict {
		t.Errorf("an existing id: %d, want 409: records are immutable", rec.Code)
	}
}

func TestExerciseHandlers_BadBodiesAreRefused(t *testing.T) {
	g := newExerciseRig(t)
	for name, body := range map[string]any{
		"not JSON":         "{",
		"no fault":         map[string]any{"kind": "faulttest", "outcome": "completed", "license": "exempt", "license_exempt_why": "lab-tag"},
		"a refusal as one": map[string]any{"kind": "faulttest", "fault_id": "f", "outcome": "refused", "license": "exempt", "license_exempt_why": "lab-tag"},
	} {
		if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	if n := len(g.events(t)); n != 0 {
		t.Errorf("%d events left behind", n)
	}
}

func TestExerciseHandlers_ListAndGet(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	a := exerciseBody(drill, "")
	b := exerciseBody(drill, "")
	b["fault_id"], b["outcome"] = "db-other", "agent_failed"
	for _, body := range []map[string]any{a, b} {
		if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusCreated {
			t.Fatalf("record: %d %s", rec.Code, rec.Body.String())
		}
	}
	list := func(query string) []audit.ExerciseRecord {
		t.Helper()
		rec := callPV(g.srv.handleListExercises, http.MethodGet, "/v1/exercises"+query, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, rec.Code, rec.Body.String())
		}
		var out []audit.ExerciseRecord
		if err := json.NewDecoder(rec.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if n := len(list("")); n != 2 {
		t.Errorf("all: %d", n)
	}
	if out := list("?fault_id=db-other"); len(out) != 1 || out[0].Outcome != "agent_failed" {
		t.Errorf("by fault: %+v", out)
	}
	if n := len(list("?outcome=completed&license=drill&drill=" + drill + "&system_id=7001&kind=faulttest")); n != 1 {
		t.Errorf("by several filters: %d", n)
	}
	if out := list("?fault_id=nothing"); out == nil || len(out) != 0 {
		t.Errorf("no match must be an empty list, not null: %#v", out)
	}
	if rec := callPV(g.srv.handleListExercises, http.MethodGet, "/v1/exercises?since=yesterday", nil, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad since: %d, want 400", rec.Code)
	}

	id := list("?fault_id=db-other")[0].ExerciseID
	rec := callPV(g.srv.handleGetExercise, http.MethodGet, "/v1/exercises/"+id, nil, map[string]string{"exerciseID": id})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), id) {
		t.Errorf("get: %d %s", rec.Code, rec.Body.String())
	}
	if rec := callPV(g.srv.handleGetExercise, http.MethodGet, "/v1/exercises/exr_none", nil, map[string]string{"exerciseID": "exr_none"}); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown id: %d, want 404", rec.Code)
	}
}

// The circularity guard: what a harness writes is never read as proof. An exercise that names an endpoint as its target puts
// nothing in the drill records the license reads.
func TestExerciseHandlers_AnExerciseIsNeverADrill(t *testing.T) {
	g := newExerciseRig(t)
	drillSrv := &restoreDrillServer{store: g.drills, auditStore: g.store}
	body := exerciseBody("", "")
	body["license"], body["license_exempt_why"] = "exempt", "lab-tag"
	delete(body, "license_drill_id")
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusCreated {
		t.Fatalf("record: %d %s", rec.Code, rec.Body.String())
	}
	rec := callPV(drillSrv.handleListDrills, http.MethodGet, "/v1/drills?system_id=7001&current=true", nil, nil)
	var drills []audit.DrillRecord
	if err := json.NewDecoder(rec.Body).Decode(&drills); err != nil || len(drills) != 0 {
		t.Errorf("the license reads %d drill(s) after an exercise was recorded: %v (%v)", len(drills), drills, err)
	}
}

// Twelve writers post an exercise for the same restore at once, each as a different run of a different fault so that only the
// restore is shared. One gets it. A check followed by an insert lets several through; the claim does not.
func TestExerciseHandlers_ConcurrentWritersCountARestoreOnce(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	run := g.run(t, restoreSeries, 37*time.Second, true)

	const writers = 12
	codes := make([]int, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body := exerciseBody(drill, run)
			body["run_id"], body["fault_id"] = fmt.Sprintf("ftr_race%02d", i), fmt.Sprintf("db-fault-%02d", i)
			codes[i] = callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil).Code
		}(i)
	}
	wg.Wait()

	created, conflicts := 0, 0
	for _, c := range codes {
		switch c {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			conflicts++
		}
	}
	if created != 1 || conflicts != writers-1 {
		t.Errorf("%d created, %d conflicts (codes %v), want exactly 1 and %d: the same restore was counted more than once", created, conflicts, codes, writers-1)
	}
	if n := len(g.events(t)); n != 1 {
		t.Errorf("%d exercise events, want 1: a writer that lost left an event behind", n)
	}
	listed, err := g.srv.store.List(audit.ExerciseQuery{})
	if err != nil || len(listed) != 1 {
		t.Errorf("%d exercises stored (%v), want 1", len(listed), err)
	}
}

// A request that takes its claims and then fails gives them back, or that restore could never be recorded by a request that works.
func TestExerciseHandlers_AFailedRequestGivesItsRunsBack(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	run := g.run(t, restoreSeries, 37*time.Second, true)

	g.srv.recordEvent = func(context.Context, *audit.Event) error { return errors.New("disk full") }
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", exerciseBody(drill, run), nil)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("an event that cannot be written: %d %s, want 500", rec.Code, rec.Body.String())
	}
	if listed, _ := g.srv.store.List(audit.ExerciseQuery{}); len(listed) != 0 {
		t.Errorf("%d exercises stored by a request that failed", len(listed))
	}

	g.srv.recordEvent = nil
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", exerciseBody(drill, run), nil); rec.Code != http.StatusCreated {
		t.Errorf("the same restore after the failure: %d %s, want 201: the failed request kept its claims", rec.Code, rec.Body.String())
	}
}

// The real path: the gateway records a run when it starts and the audit service stamps its finish. A hop of such a run is held to
// the duration between the two, as the estimate reads it.
func TestExerciseHandlers_AHopOfARunThatWasStartedAndThenFinished(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	start := time.Now().UTC().Add(-40 * time.Second).Truncate(time.Second)
	run := &audit.PlaybookRun{SeriesID: restoreSeries, StartedAt: start}
	if err := g.runs.Record(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	if err := g.runs.Update(context.Background(), run.RunID, audit.OutcomeResolved, "", "", "", "", "", nil, false, ""); err != nil {
		t.Fatal(err)
	}
	got, err := g.runs.GetByRunID(context.Background(), run.RunID)
	if err != nil {
		t.Fatal(err)
	}
	took := int64(got.CompletedAt.Sub(got.StartedAt).Seconds())
	if took < 39 || took > 42 {
		t.Fatalf("the run took %ds by its own record, want about 40", took)
	}

	body := exerciseBody(drill, "")
	body["hops"] = []map[string]any{{"series_id": restoreSeries, "run_id": run.RunID, "duration_seconds": took, "duration_source": "observed"}}
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("a hop of a run that was started and finished: %d %s", rec.Code, rec.Body.String())
	}
	// Claiming a different duration for it is still refused.
	body["run_id"] = "ftr_other"
	body["hops"] = []map[string]any{{"series_id": restoreSeries, "run_id": run.RunID, "duration_seconds": 4, "duration_source": "observed"}}
	if rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a faster restore than the run's own: %d, want 400", rec.Code)
	}
}

// What one request may weigh is bounded, so a writer cannot make the audit service read an unbounded body.
func TestExerciseHandlers_ABodyThatIsTooLargeIsRefused(t *testing.T) {
	g := newExerciseRig(t)
	body := exerciseBody("", "")
	body["license"], body["license_exempt_why"] = "exempt", "lab-tag"
	delete(body, "license_drill_id")
	body["fault_id"] = strings.Repeat("x", 2<<20)
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "too large") {
		t.Errorf("a 2 MB record: %d %q, want 400 saying the body is too large", rec.Code, strings.TrimSpace(rec.Body.String()))
	}
	if n := len(g.events(t)); n != 0 {
		t.Errorf("%d events left behind", n)
	}
}

// More hops than the cap is refused before any run is looked up.
func TestExerciseHandlers_TooManyHopsAreRefused(t *testing.T) {
	g := newExerciseRig(t)
	drill := g.drill(t, nil)
	body := exerciseBody(drill, "")
	var hops []map[string]any
	for i := 0; i <= audit.MaxExerciseHops; i++ {
		hops = append(hops, map[string]any{"series_id": restoreSeries, "run_id": fmt.Sprintf("plr_%08d", i), "duration_seconds": 1, "duration_source": "observed"})
	}
	body["hops"] = hops
	rec := callPV(g.srv.handleRecordExercise, http.MethodPost, "/v1/exercises", body, nil)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most") {
		t.Errorf("%d hops: %d %q, want 400 saying so", len(hops), rec.Code, strings.TrimSpace(rec.Body.String()))
	}
}
