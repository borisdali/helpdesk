package availability

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// exercise is a drill-licensed exercise of the clone of "prod-orders" with one restore hop of the given seconds, finished daysAgo
// days before now. The licensing drill is the given one.
func exercise(id, drillID string, seconds int64, daysAgo int) audit.ExerciseRecord {
	fin := now.Add(-time.Duration(daysAgo) * 24 * time.Hour)
	return audit.ExerciseRecord{
		ExerciseID: id, Kind: audit.ExerciseKindFaulttest, FaultID: "db-pitr-dropped-table", Outcome: audit.ExerciseCompleted,
		License: audit.ExerciseLicenseDrill, LicenseDrillID: drillID, TargetSystemID: "7001",
		StartedAt: fin.Add(-3 * time.Minute), FinishedAt: fin, RecordedAt: fin,
		Hops: []audit.ExerciseHop{{SeriesID: restoreSeries, RunID: "plr_" + id, Outcome: audit.OutcomeResolved,
			DurationSeconds: seconds, DurationSource: audit.DrillDurationObserved}},
	}
}

// exercisesTook is len(secs) exercises licensed by the drill "drl_lic" (a 10 GiB verified drill of prod-orders).
func exercisesTook(secs ...int64) []audit.ExerciseRecord {
	var out []audit.ExerciseRecord
	for i, s := range secs {
		out = append(out, exercise("exr_"+string(rune('a'+i)), "drl_lic", s, 5+i))
	}
	return out
}

func licenseDrill() []audit.DrillRecord { return []audit.DrillRecord{drill("drl_lic", 60, 6, 10*gib)} }

func TestAddExercises_PlanOnlyWhereNeitherRealRestoresNorDrillsDo(t *testing.T) {
	in := DrillInputs{RestoreBytes: 10 * gib}

	// Three exercises, no real restore, no drill that plans: the longest hop plans the restore, and says where from.
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37, 41), in, now, nil)
	if e.Exercises == nil || e.Exercises.Status != EstimateEstimated || e.Exercises.Samples != 3 || *e.Exercises.P50Seconds != 37 {
		t.Fatalf("exercises: %+v", e.Exercises)
	}
	if e.PlanningSource != PlanningFromExercises || e.PlanningBasis != PlanningLongest || *e.PlanningSeconds != 41 {
		t.Errorf("planning %v from %q (%q)", ptr(e.PlanningSeconds), e.PlanningSource, e.PlanningBasis)
	}
	if e.Samples != 0 || e.Status != EstimateNone {
		t.Errorf("exercises leaked into the real restores: %d samples, status %q", e.Samples, e.Status)
	}
	if !strings.Contains(e.Exercises.Basis, "measured by a test harness on a verified clone") {
		t.Errorf("basis %q does not say what the numbers are", e.Exercises.Basis)
	}
	if got := strings.Join(e.Exercises.ExerciseIDs, ","); got != "exr_a,exr_b,exr_c" {
		t.Errorf("exercise ids = %s, want the three that count", got)
	}

	// Ten: a p90.
	e = noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(10, 20, 30, 40, 50, 60, 70, 80, 90, 600), in, now, nil)
	if e.PlanningBasis != PlanningP90 || *e.PlanningSeconds != 90 {
		t.Errorf("ten exercises: planning %v (%q)", ptr(e.PlanningSeconds), e.PlanningBasis)
	}

	// Two are too few; none is said, not left blank.
	e = noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37), in, now, nil)
	if e.Exercises.Status != EstimateTooFew || e.PlanningSeconds != nil || e.PlanningSource != "" {
		t.Errorf("two exercises: %+v planning %v from %q", e.Exercises, ptr(e.PlanningSeconds), e.PlanningSource)
	}
	e = noRealRestores()
	AddExercises(&e, licenseDrill(), nil, in, now, nil)
	if e.Exercises.Status != EstimateNone || !strings.Contains(e.Exercises.Basis, "no test exercise of this server") {
		t.Errorf("none: %+v", e.Exercises)
	}
}

// Three sets, three counts: a plan comes from the strongest set that has enough, and the others are shown beside it unchanged.
func TestAddExercises_NeverPooledAndTheStrongerSetWins(t *testing.T) {
	in := DrillInputs{RestoreBytes: 10 * gib}
	end := func(h int) string { return now.Add(-time.Duration(h) * time.Hour).Format(time.RFC3339) }
	start := func(h, took int) string {
		return now.Add(-time.Duration(h)*time.Hour - time.Duration(took)*time.Minute).Format(time.RFC3339)
	}
	run := func(h, took int) string {
		return `{"series_id": "` + restoreSeries + `", "outcome": "resolved", "started_at": "` + start(h, took) + `", "completed_at": "` + end(h) + `"}`
	}

	// Three real restores win over three exercises that took far less.
	l := mustListing(t, `{"count":3,"incidents":[{"incident_id":"a","origin":"real","runs":[`+run(30, 10)+`]},{"incident_id":"b","origin":"real","runs":[`+run(60, 20)+`]},{"incident_id":"c","origin":"real","runs":[`+run(90, 30)+`]}]}`)
	e := EstimateRecovery(l, []string{restoreSeries}, now, EstimateWindow, nil)
	before := *e.PlanningSeconds
	AddExercises(&e, licenseDrill(), exercisesTook(3, 4, 5), in, now, nil)
	if e.PlanningSource != PlanningFromRestores || *e.PlanningSeconds != before || e.Samples != 3 {
		t.Errorf("three real restores must keep the plan: %v from %q, %d samples", ptr(e.PlanningSeconds), e.PlanningSource, e.Samples)
	}
	if e.Exercises.Samples != 3 {
		t.Errorf("the exercises are still shown beside them: %+v", e.Exercises)
	}

	// Three drills win over three exercises.
	e = noRealRestores()
	AddDrills(&e, append(drillsTook(60, 90, 120), licenseDrill()...), in, now, nil)
	AddExercises(&e, append(drillsTook(60, 90, 120), licenseDrill()...), exercisesTook(3, 4, 5), in, now, nil)
	if e.PlanningSource != PlanningFromDrills || *e.PlanningSeconds != 120 {
		t.Errorf("three drills must keep the plan over exercises: %v from %q", ptr(e.PlanningSeconds), e.PlanningSource)
	}

	// Two real restores and three exercises are not five samples: the exercises plan, the real count stays two.
	l = mustListing(t, `{"count":2,"incidents":[{"incident_id":"a","origin":"real","runs":[`+run(30, 10)+`]},{"incident_id":"b","origin":"real","runs":[`+run(60, 20)+`]}]}`)
	e = EstimateRecovery(l, []string{restoreSeries}, now, EstimateWindow, nil)
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37, 41), in, now, nil)
	if e.Samples != 2 || e.Status != EstimateTooFew || e.Exercises.Samples != 3 || e.PlanningSource != PlanningFromExercises {
		t.Errorf("pooled? real %d (%s), exercises %d, planning from %q", e.Samples, e.Status, e.Exercises.Samples, e.PlanningSource)
	}
}

func TestAddExercises_WhatDoesNotCount(t *testing.T) {
	in := DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"}
	count := func(drills []audit.DrillRecord, xs ...audit.ExerciseRecord) *ExerciseEstimate {
		e := noRealRestores()
		AddExercises(&e, drills, xs, in, now, nil)
		return e.Exercises
	}
	good := exercise("exr_good", "drl_lic", 37, 5)
	if x := count(licenseDrill(), good); x.Samples != 1 {
		t.Fatalf("the control exercise does not count: %+v", x)
	}

	// An exemption: no drill vouches for it, so it is never counted, whatever it says.
	exempt := good
	exempt.ExerciseID, exempt.License, exempt.LicenseDrillID, exempt.LicenseExemptWhy = "exr_lab", audit.ExerciseLicenseExempt, "", audit.ExerciseExemptLabTag
	if x := count(licenseDrill(), exempt); x.Samples != 0 || x.NotCounted["exempt"] != 1 || !strings.Contains(x.Basis, "exempted from the clone license") {
		t.Errorf("an exempt exercise: %+v", x)
	}

	// A licensing drill that was refused, superseded or is not this server's: the exercise stops counting with it.
	refused := licenseDrill()
	refused[0].Status = audit.DrillRefused
	refused[0].CloneSystemID = ""
	if x := count(refused, good); x.Samples != 0 || x.NotCounted["license_gone"] != 1 {
		t.Errorf("a refused licensing drill: %+v", x)
	}
	superseding := drill("drl_redo", 60, 1, 10*gib)
	superseding.Supersedes, superseding.Status, superseding.CloneSystemID = "drl_lic", audit.DrillRefused, ""
	if x := count(append(licenseDrill(), superseding), good); x.Samples != 0 || x.NotCounted["license_gone"] != 1 {
		t.Errorf("a licensing drill that a failed re-verification superseded: %+v", x)
	}
	if x := count(nil, good); x.Samples != 0 || x.NotCounted["license_gone"] != 1 {
		t.Errorf("a licensing drill that is not on record: %+v", x)
	}
	// A re-verification that passed supersedes it too, but its exercises were run under a clone that was since re-restored.
	other := licenseDrill()
	other[0].SourceSystemID = "9999"
	if x := count(other, good); x.Samples != 0 || x.NotCounted["other_system"] != 1 {
		t.Errorf("an exercise of an earlier system: %+v", x)
	}

	// The window.
	if x := count(licenseDrill(), exercise("exr_old", "drl_lic", 37, 120)); x.Samples != 0 || x.NotCounted["older"] != 1 {
		t.Errorf("an exercise older than the window: %+v", x)
	}

	// The hop: not a restore (said nothing about one, not even recorded), not resolved, no duration.
	notRestore := good
	notRestore.Hops = []audit.ExerciseHop{{SeriesID: "pbs_pgbackrest_health_triage", RunID: "plr_t", Outcome: audit.OutcomeResolved, DurationSeconds: 11, DurationSource: "observed"}}
	if x := count(licenseDrill(), notRestore); x.Samples != 0 || x.Recorded != 0 || x.NotCounted != nil {
		t.Errorf("a hop that is not a restore: %+v", x)
	}
	failed := good
	failed.Hops = []audit.ExerciseHop{{SeriesID: restoreSeries, RunID: "plr_f", Outcome: "abandoned", DurationSeconds: 5, DurationSource: "observed"}}
	if x := count(licenseDrill(), failed); x.Samples != 0 || x.Recorded != 1 || x.NotCounted["hop_outcome"] != 1 {
		t.Errorf("a restore that did not resolve: %+v", x)
	}
	zero := good
	zero.Hops = []audit.ExerciseHop{{SeriesID: restoreSeries, RunID: "plr_z", Outcome: audit.OutcomeResolved, DurationSeconds: 0, DurationSource: "observed"}}
	if x := count(licenseDrill(), zero); x.Samples != 0 || x.NotCounted["no_duration"] != 1 {
		t.Errorf("a hop with no duration: %+v", x)
	}

	// The size: the licensing drill's is compared with the restore's.
	big := licenseDrill()
	big[0].RestoreBytes = 40 * gib
	if x := count(big, good); x.Samples != 0 || x.NotCounted["size"] != 1 {
		t.Errorf("a clone of another size: %+v", x)
	}
	noSize := licenseDrill()
	noSize[0].RestoreBytes = 0
	if x := count(noSize, good); x.Samples != 0 || x.NotCounted["size_unknown"] != 1 {
		t.Errorf("a drill that recorded no size: %+v", x)
	}
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), []audit.ExerciseRecord{good}, DrillInputs{SystemID: "7001"}, now, nil)
	if e.Exercises.Samples != 0 || e.Exercises.NotCounted["size_unknown"] != 1 {
		t.Errorf("no restore in view to compare with: %+v", e.Exercises)
	}
	// ...unless the caller says to size against the newest drill.
	e = noRealRestores()
	AddExercises(&e, licenseDrill(), []audit.ExerciseRecord{good}, DrillInputs{SystemID: "7001", SizeFromNewestDrill: true}, now, nil)
	if e.Exercises.Samples != 1 || !strings.Contains(e.Exercises.Basis, "sized against the newest drill") {
		t.Errorf("sized by the newest drill: %+v", e.Exercises)
	}
}

func TestAddExercises_TheServersSystemIsReadOnlyWhenThereIsAnExerciseToMatch(t *testing.T) {
	reads := 0
	in := DrillInputs{RestoreBytes: 10 * gib, ReadSystemID: func() string { reads++; return "7001" }}
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), nil, in, now, nil)
	if reads != 0 {
		t.Errorf("the server was asked for its system identifier %d time(s) with no exercise to match", reads)
	}
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37, 41), in, now, nil)
	if reads != 1 || e.Exercises.MatchedBy != "system_identifier" {
		t.Errorf("reads = %d, matched by %q", reads, e.Exercises.MatchedBy)
	}
	// Not known: matched by the drills' key, and said so.
	e = noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37, 41), DrillInputs{RestoreBytes: 10 * gib}, now, nil)
	if e.Exercises.MatchedBy != "name" || !strings.Contains(e.Exercises.Basis, "matched by name") {
		t.Errorf("unknown system: %q %q", e.Exercises.MatchedBy, e.Exercises.Basis)
	}
}

func TestAddExercises_AgainstTheRTOIsReportedAndPlansNothingByItself(t *testing.T) {
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(30, 37, 900), DrillInputs{RestoreBytes: 10 * gib}, now, rto(10*time.Minute))
	x := e.Exercises
	if x.VsRTO != "exceeds" || *x.OverRTO != 1 || x.RTOSeconds == nil || *x.RTOSeconds != 600 {
		t.Errorf("against the rto: %+v", x)
	}
	if e.VsRTO != "" {
		t.Errorf("the real restores' verdict against the rto was set by exercises: %q", e.VsRTO)
	}
}

// ── the verdict ───────────────────────────────────────────────────────────────

func exerciseEstimate(secs ...int64) *RecoveryEstimate {
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), exercisesTook(secs...), DrillInputs{RestoreBytes: 10 * gib}, now, nil)
	return &e
}

// A budget verdict that rests on exercises says what they are: a harness's measurement on a clone, a lower bound, not this
// server's history. It must never read as "past restores" or as drills.
func TestCompareToBudget_PlansFromExercisesAndSaysWhatTheyAre(t *testing.T) {
	l := ledgerSpending(rtoBudget(), 10*time.Minute) // 33m12s left
	in := inputs(rtoBudget(), l)

	// The longest of three is 40m: more than is left.
	in.Estimate = exerciseEstimate(20*60, 30*60, 40*60)
	v := CompareToBudget(in)
	if v.Status != BudgetMayExceed || v.DurationBasis != DurationFromExerciseLongest || *v.DurationSeconds != 40*60 {
		t.Fatalf("%+v", v)
	}
	for _, frag := range []string{"only 33m12s left", "this server's test exercises have taken up to 40m", "the longest of 3 exercises",
		"measured by a test harness on a clone, a lower bound and not this server's history"} {
		if !strings.Contains(v.Detail, frag) {
			t.Errorf("detail %q lacks %q", v.Detail, frag)
		}
	}
	for _, wrong := range []string{"past restores", "drills", "demonstrated on a copy"} {
		if strings.Contains(v.Detail, wrong) {
			t.Errorf("exercises described as %q: %q", wrong, v.Detail)
		}
	}

	// Quick ones fit.
	in.Estimate = exerciseEstimate(5*60, 6*60, 7*60)
	v = CompareToBudget(in)
	if v.Status != BudgetWithin || v.DurationBasis != DurationFromExerciseLongest ||
		!strings.Contains(v.Detail, "enough for a restore as long as this server's test exercises took (7m, the longest of 3 exercises") {
		t.Errorf("quick: %+v", v)
	}

	// Ten: a p90.
	in.Estimate = exerciseEstimate(60, 120, 180, 240, 300, 360, 420, 480, 540, 3600)
	v = CompareToBudget(in)
	if v.DurationBasis != DurationFromExerciseP90 || *v.DurationSeconds != 540 || !strings.Contains(v.Detail, "at the p90 of 10 exercises") {
		t.Errorf("ten: %+v", v)
	}
	if got := durationPhrase(v); got != "the p90 of 10 test exercises on a clone, a lower bound" {
		t.Errorf("phrase %q", got)
	}
	in.Estimate = exerciseEstimate(60, 120, 180)
	if got := durationPhrase(CompareToBudget(in)); got != "the longest of 3 test exercises on a clone, a lower bound" {
		t.Errorf("phrase %q", got)
	}
}

// With exercises that do not plan (too few), the verdict is the declared rto's, as without them.
func TestCompareToBudget_TooFewExercisesLeaveTheDeclaredRTO(t *testing.T) {
	in := inputs(rtoBudget(), ledgerSpending(rtoBudget(), 10*time.Minute))
	in.Estimate = exerciseEstimate(60, 120)
	v := CompareToBudget(in)
	if v.DurationBasis != DurationFromRTO {
		t.Errorf("two exercises changed the basis to %q", v.DurationBasis)
	}
}

// ── the client, with the switches ─────────────────────────────────────────────

type exerciseAuditd struct {
	mu           sync.Mutex
	drills       []audit.DrillRecord
	byDrill      map[string][]audit.ExerciseRecord
	exStatus     int
	paths        []string
	exQueries    []url.Values
	drillQueries []url.Values
}

func (a *exerciseAuditd) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.paths = append(a.paths, r.URL.Path)
		switch r.URL.Path {
		case "/v1/incidents":
			w.Write([]byte(`{"count":0,"incidents":[]}`)) //nolint:errcheck
		case "/v1/drills":
			// As auditd does: drills finished at or after `since`, all of them when there is none.
			a.drillQueries = append(a.drillQueries, r.URL.Query())
			out := a.drills
			if s := r.URL.Query().Get("since"); s != "" {
				since, err := time.Parse(time.RFC3339, s)
				if err != nil {
					http.Error(w, "bad since", http.StatusBadRequest)
					return
				}
				out = nil
				for _, d := range a.drills {
					if !drillWhen(d).Before(since) {
						out = append(out, d)
					}
				}
			}
			if out == nil {
				out = []audit.DrillRecord{}
			}
			json.NewEncoder(w).Encode(out) //nolint:errcheck
		case "/v1/exercises":
			a.exQueries = append(a.exQueries, r.URL.Query())
			if a.exStatus != 0 {
				http.Error(w, "boom", a.exStatus)
				return
			}
			out := a.byDrill[r.URL.Query().Get("drill")]
			if out == nil {
				out = []audit.ExerciseRecord{}
			}
			json.NewEncoder(w).Encode(out) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (a *exerciseAuditd) read(path string) int {
	n := 0
	for _, p := range a.paths {
		if p == path {
			n++
		}
	}
	return n
}

func TestClient_RecoveryEstimate_ExercisesAreOffByDefault(t *testing.T) {
	a := &exerciseAuditd{drills: licenseDrill(), byDrill: map[string][]audit.ExerciseRecord{"drl_lic": exercisesTook(30, 37, 41)}}
	srv := a.serve(t)
	t.Setenv(UseExercisesEnv, "")
	t.Setenv(UseDrillsEnv, "")
	e, err := (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"})
	if err != nil {
		t.Fatal(err)
	}
	if e.Exercises != nil || a.read("/v1/exercises") != 0 {
		t.Errorf("exercises used with the switch off: %+v, %d reads", e.Exercises, a.read("/v1/exercises"))
	}
	if e.Drills == nil {
		t.Error("the drills are on by default")
	}
	if e.PlanningSource == PlanningFromExercises {
		t.Error("a plan from exercises with the switch off")
	}
}

func TestClient_RecoveryEstimate_ExercisesOnReadThoseOfTheServersDrillsAndPlan(t *testing.T) {
	a := &exerciseAuditd{drills: licenseDrill(), byDrill: map[string][]audit.ExerciseRecord{"drl_lic": exercisesTook(30, 37, 41)}}
	srv := a.serve(t)
	t.Setenv(UseExercisesEnv, "1")
	e, err := (&Client{URL: srv.URL, APIKey: "k"}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"})
	if err != nil {
		t.Fatal(err)
	}
	if e.Exercises == nil || e.Exercises.Samples != 3 || e.PlanningSource != PlanningFromExercises || *e.PlanningSeconds != 41 {
		t.Fatalf("estimate: exercises %+v planning %v from %q", e.Exercises, ptr(e.PlanningSeconds), e.PlanningSource)
	}
	// Asked about the drill that licenses them, and only drill-licensed ones, within the window.
	if len(a.exQueries) != 1 {
		t.Fatalf("%d reads of exercises, want one per drill", len(a.exQueries))
	}
	q := a.exQueries[0]
	if q.Get("drill") != "drl_lic" || q.Get("license") != "drill" || q.Get("since") == "" {
		t.Errorf("exercises were asked for with %v", q)
	}
	// There is one drill, which is too few to plan from, so it is the exercises that plan.
	if e.Drills == nil || e.Drills.Status == EstimateEstimated {
		t.Errorf("drills: %+v", e.Drills)
	}
}

func TestClient_RecoveryEstimate_AnExercisesFailureIsSaidNotTakenForNone(t *testing.T) {
	a := &exerciseAuditd{drills: licenseDrill(), exStatus: http.StatusInternalServerError}
	srv := a.serve(t)
	t.Setenv(UseExercisesEnv, "1")
	e, err := (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{RestoreBytes: 10 * gib})
	if err != nil {
		t.Fatalf("a failure to read exercises must not fail the estimate: %v", err)
	}
	if e.Exercises == nil || e.Exercises.Status != EstimateUnavailable || !strings.Contains(e.Exercises.Basis, "could not be read") {
		t.Errorf("exercises: %+v", e.Exercises)
	}
	if e.Drills == nil || e.Drills.Status == EstimateUnavailable {
		t.Errorf("the drills were read fine and must be reported: %+v", e.Drills)
	}
}

// A failure to read the drills makes both unavailable: an exercise counts only through its drill.
func TestClient_RecoveryEstimate_NoDrillsReadableMeansNoExercisesReadable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/incidents" {
			w.Write([]byte(`{"count":0,"incidents":[]}`)) //nolint:errcheck
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	t.Setenv(UseExercisesEnv, "1")
	e, err := (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{})
	if err != nil {
		t.Fatal(err)
	}
	if e.Drills == nil || e.Drills.Status != EstimateUnavailable || e.Exercises == nil || e.Exercises.Status != EstimateUnavailable {
		t.Errorf("drills %+v exercises %+v", e.Drills, e.Exercises)
	}
}

func TestClient_RecoveryEstimate_DrillsCanBeSwitchedOffWithoutLosingTheirLicense(t *testing.T) {
	a := &exerciseAuditd{drills: licenseDrill(), byDrill: map[string][]audit.ExerciseRecord{"drl_lic": exercisesTook(30, 37, 41)}}
	srv := a.serve(t)
	t.Setenv(UseDrillsEnv, "0")
	t.Setenv(UseExercisesEnv, "1")
	e, err := (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"})
	if err != nil {
		t.Fatal(err)
	}
	if e.Drills != nil {
		t.Errorf("drills shown with HELPDESK_ESTIMATE_USE_DRILLS=0: %+v", e.Drills)
	}
	if e.Exercises == nil || e.Exercises.Samples != 3 {
		t.Errorf("the exercises are still licensed by the drills that are not shown: %+v", e.Exercises)
	}

	// Both off: nothing but the real restores is read.
	a2 := &exerciseAuditd{drills: licenseDrill()}
	srv2 := a2.serve(t)
	t.Setenv(UseExercisesEnv, "")
	e, err = (&Client{URL: srv2.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, DrillInputs{})
	if err != nil || e.Drills != nil || e.Exercises != nil || a2.read("/v1/drills") != 0 || a2.read("/v1/exercises") != 0 {
		t.Errorf("drills off and exercises off: err %v, drills %+v, exercises %+v, %d drill reads", err, e.Drills, e.Exercises, a2.read("/v1/drills"))
	}
}

// A drill vouches that the target is a clone, and the license has no age limit: an exercise run last week under a drill verified
// four months ago counts, and is not silently dropped because the drill is older than the window. Only the hop is held to it.
func TestClient_RecoveryEstimate_AnExerciseUnderAnOldDrillStillCounts(t *testing.T) {
	old := drill("drl_lic", 60, 120, 10*gib) // verified 120 days ago: outside the 90-day window
	a := &exerciseAuditd{drills: []audit.DrillRecord{old}, byDrill: map[string][]audit.ExerciseRecord{"drl_lic": {
		exercise("exr_a", "drl_lic", 30, 2), exercise("exr_b", "drl_lic", 37, 3), exercise("exr_c", "drl_lic", 41, 4),
		exercise("exr_old", "drl_lic", 5, 100), // the HOP is outside the window, and that is held
	}}}
	srv := a.serve(t)
	t.Setenv(UseExercisesEnv, "1")
	in := DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"}

	e, err := (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, in)
	if err != nil {
		t.Fatal(err)
	}
	if e.Exercises == nil || e.Exercises.Samples != 3 || e.Exercises.NotCounted["older"] != 1 || e.PlanningSource != PlanningFromExercises {
		t.Fatalf("exercises under an old drill: %+v (planning from %q)", e.Exercises, e.PlanningSource)
	}
	// The drill set is unchanged by it: that drill is outside ITS window, as it always was.
	if e.Drills == nil || e.Drills.Recorded != 0 || e.Drills.Samples != 0 {
		t.Errorf("the old drill leaked into the drill set: %+v", e.Drills)
	}

	// With the drills switched off the exercises are still licensed by it.
	t.Setenv(UseDrillsEnv, "0")
	e, err = (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, in)
	if err != nil || e.Drills != nil || e.Exercises == nil || e.Exercises.Samples != 3 {
		t.Errorf("drills off: err %v, drills %+v, exercises %+v", err, e.Drills, e.Exercises)
	}

	// A drill that a failed re-verification superseded still withdraws the license, however old: the listing is current-only.
	redo := drill("drl_redo", 60, 1, 10*gib)
	redo.Supersedes, redo.Status, redo.CloneSystemID = "drl_lic", audit.DrillRefused, ""
	a.drills = append(a.drills, redo)
	a.byDrill["drl_redo"] = nil
	e, err = (&Client{URL: srv.URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, in)
	if err != nil || e.Exercises == nil || e.Exercises.Samples != 0 {
		t.Errorf("the license was withdrawn but the exercises still count: %+v (%v)", e.Exercises, err)
	}
}

// The reads are limited, and a limit that was reached says so: the estimate must not look complete when it may not be.
func TestClient_RecoveryEstimate_SaysWhenTheExercisesWereReadUpToALimit(t *testing.T) {
	t.Setenv(UseExercisesEnv, "1")
	in := DrillInputs{RestoreBytes: 10 * gib, SystemID: "7001"}
	many := func(n int) []audit.ExerciseRecord {
		var xs []audit.ExerciseRecord
		for i := 0; i < n; i++ {
			xs = append(xs, exercise("exr_"+string(rune('a'+i%26))+string(rune('a'+i/26)), "drl_lic", 30+int64(i%10), 1+i%80))
		}
		return xs
	}
	estimate := func(a *exerciseAuditd) *ExerciseEstimate {
		t.Helper()
		e, err := (&Client{URL: a.serve(t).URL}).RecoveryEstimate(context.Background(), "prod-orders", []string{restoreSeries}, nil, now, in)
		if err != nil || e.Exercises == nil {
			t.Fatalf("estimate: %v %+v", err, e)
		}
		return e.Exercises
	}

	// A drill's list that came back full may have more behind it.
	full := &exerciseAuditd{drills: licenseDrill(), byDrill: map[string][]audit.ExerciseRecord{"drl_lic": many(exerciseListLimit)}}
	if x := estimate(full); !x.Truncated || !strings.Contains(x.Basis, "read up to a limit") {
		t.Errorf("a full list: truncated=%v basis %q", x.Truncated, x.Basis)
	}
	// One short of it is the whole list.
	short := &exerciseAuditd{drills: licenseDrill(), byDrill: map[string][]audit.ExerciseRecord{"drl_lic": many(exerciseListLimit - 1)}}
	if x := estimate(short); x.Truncated || strings.Contains(x.Basis, "read up to a limit") {
		t.Errorf("a list that was not full: truncated=%v basis %q", x.Truncated, x.Basis)
	}

	// More drills than are asked about: the newest are, and it says the rest were not.
	var drills []audit.DrillRecord
	for i := 0; i < maxExerciseDrills+3; i++ {
		d := drill("drl_"+string(rune('A'+i/26))+string(rune('a'+i%26)), 60, 1+i%60, 10*gib)
		drills = append(drills, d)
	}
	crowded := &exerciseAuditd{drills: drills, byDrill: map[string][]audit.ExerciseRecord{}}
	x := estimate(crowded)
	if !x.Truncated || len(crowded.exQueries) != maxExerciseDrills {
		t.Errorf("%d drills: truncated=%v, exercises read for %d of them, want %d", len(drills), x.Truncated, len(crowded.exQueries), maxExerciseDrills)
	}
	exactly := &exerciseAuditd{drills: drills[:maxExerciseDrills], byDrill: map[string][]audit.ExerciseRecord{}}
	if x := estimate(exactly); x.Truncated {
		t.Errorf("exactly %d drills, all asked about, reported as cut off", maxExerciseDrills)
	}
}

// An exercise can carry several restore hops (a chain that restored twice): each is a sample of its own, and the exercise is named
// once. A hop that is not a restore is not one.
func TestAddExercises_AnExerciseWithSeveralRestoreHopsCountsEachOnceAndIsNamedOnce(t *testing.T) {
	x := exercise("exr_two", "drl_lic", 30, 3)
	x.Hops = []audit.ExerciseHop{
		{SeriesID: restoreSeries, RunID: "plr_1", Outcome: audit.OutcomeResolved, DurationSeconds: 30, DurationSource: audit.DrillDurationObserved},
		{SeriesID: "pbs_pgbackrest_restore_remediate", RunID: "plr_2", Outcome: audit.OutcomeResolved, DurationSeconds: 50, DurationSource: audit.DrillDurationObserved},
		{SeriesID: "pbs_pgbackrest_health_triage", RunID: "plr_3", Outcome: audit.OutcomeResolved, DurationSeconds: 9, DurationSource: audit.DrillDurationObserved},
		{SeriesID: restoreSeries, RunID: "plr_4", Outcome: "abandoned", DurationSeconds: 70, DurationSource: audit.DrillDurationObserved},
	}
	e := noRealRestores()
	AddExercises(&e, licenseDrill(), []audit.ExerciseRecord{x, exercise("exr_one", "drl_lic", 40, 4)}, DrillInputs{RestoreBytes: 10 * gib}, now, nil)
	got := e.Exercises
	if got.Samples != 3 || got.Recorded != 4 || got.NotCounted["hop_outcome"] != 1 {
		t.Errorf("samples %d, recorded %d, not counted %v: want 3 counted of 4 restore hops, the abandoned one left out", got.Samples, got.Recorded, got.NotCounted)
	}
	if strings.Join(got.ExerciseIDs, ",") != "exr_two,exr_one" {
		t.Errorf("exercise ids = %v, want each exercise once", got.ExerciseIDs)
	}
	if *got.MaxSeconds != 50 {
		t.Errorf("longest %d, want 50: the hop that is not a restore (9s) and the abandoned one (70s) must not count", *got.MaxSeconds)
	}
}

func TestSwitches(t *testing.T) {
	for v, want := range map[string]bool{"": false, "1": true, "true": true, " TRUE ": true, "0": false, "yes": false, "on": false} {
		t.Setenv(UseExercisesEnv, v)
		if got := ExercisesEnabled(); got != want {
			t.Errorf("ExercisesEnabled with %q = %v, want %v", v, got, want)
		}
	}
	for v, want := range map[string]bool{"": true, "1": true, "true": true, "0": false, "false": false, "off": false, "no": false, " NO ": false, "x": true} {
		t.Setenv(UseDrillsEnv, v)
		if got := DrillsEnabled(); got != want {
			t.Errorf("DrillsEnabled with %q = %v, want %v", v, got, want)
		}
	}
}
