package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	neturl "net/url"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/availability"
)

func TestAssessEstimateLoop_ThresholdsAreStrict(t *testing.T) {
	// The earlier half's median error is 100 (the plan was off by 100x what the
	// restore took) and the later half's is the figure in each case.
	cases := []struct {
		late    float64
		verdict string
	}{
		{74, learningImproving}, // under three quarters
		{75, learningFlat},      // exactly three quarters is not an improvement
		{133, learningFlat},     // exactly a third more is not worse
		{134, learningWorse},
	}
	for _, c := range cases {
		l := assessEstimateLoop(samplesWithErrors(100, 100, 100, c.late, c.late, c.late))
		if l.Verdict != c.verdict {
			t.Errorf("late median %.0f: verdict = %s, want %s", c.late, l.Verdict, c.verdict)
		}
	}
}

func TestRestoreSampleFrom_ExecutionFigureWinsAndTimeFallsBack(t *testing.T) {
	at := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	detected := time.Date(2026, 11, 20, 1, 30, 0, 0, time.UTC)
	inc := &audit.Incident{IncidentID: "inc_1", DetectedAt: detected}

	ds := restoreDecisions(at, 1800, "", 37, "resolved")
	// The execution recorded a better-informed figure than the plan did.
	ds[1].Decision.Options[0].BudgetDurationSeconds = ptr64(41)
	ds[1].Decision.Options[0].BudgetDurationBasis = "history_p90"
	s, ok := restoreSampleFrom(inc, ds)
	if !ok || s.PlannedSeconds != 41 || s.PlannedBasis != "history_p90" {
		t.Errorf("the execution's own figure is the one the restore ran with: %+v", s)
	}

	ds[2].At = time.Time{}
	if s, _ := restoreSampleFrom(inc, ds); !s.At.Equal(detected) {
		t.Errorf("an outcome with no time falls back to when the incident was detected, got %v", s.At)
	}
}

func TestLearningBasisLabel(t *testing.T) {
	for basis, want := range map[string]string{
		"":                "declared rto",
		"anything else":   "declared rto",
		"history_p90":     "p90 of past restores",
		"history":         "p90 of past restores", // a record from before the p90 needed ten samples
		"history_longest": "longest past restore",
		"drill_p90":       "p90 of drills",
		"drill_longest":   "longest drill",
		// Test exercises: restore hops a harness measured on a clone, named as what they are, never as drills or past restores.
		"exercise_p90":     "p90 of test exercises",
		"exercise_longest": "longest test exercise",
	} {
		if got := learningBasisLabel(basis); got != want {
			t.Errorf("learningBasisLabel(%q) = %q, want %q", basis, got, want)
		}
	}
}

func TestDiscoverRestoreDatabases(t *testing.T) {
	done := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	later := done.Add(48 * time.Hour)
	run := func(series, outcome string, at time.Time) audit.RunSpan {
		return audit.RunSpan{SeriesID: series, Outcome: outcome, CompletedAt: at}
	}
	l := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		{Incident: &audit.Incident{TargetKey: "prod"}, Runs: []audit.RunSpan{
			run("pbs_db_data_loss_triage", "diagnosed", done), // not a restore
			run("pbs_pgbackrest_restore_remediate", audit.OutcomeResolved, done),
		}},
		{Incident: &audit.Incident{TargetKey: "prod"}, Runs: []audit.RunSpan{
			run("pbs_pgbackrest_pitr_remediate", audit.OutcomeResolved, later),
		}},
		{Incident: &audit.Incident{TargetKey: "prod"}, Runs: []audit.RunSpan{
			run("pbs_pgbackrest_restore_remediate", "escalated", later),                 // did not resolve
			run("pbs_pgbackrest_restore_remediate", audit.OutcomeResolved, time.Time{}), // not finished
		}},
		{Incident: &audit.Incident{TargetKey: "analytics"}, Runs: []audit.RunSpan{
			run("pbs_pgbackrest_restore_remediate", audit.OutcomeResolved, done),
		}},
		{Incident: &audit.Incident{TargetKey: ""}, Runs: []audit.RunSpan{
			run("pbs_pgbackrest_restore_remediate", audit.OutcomeResolved, done),
		}},
		{Incident: nil},
	}}
	got := discoverRestoreDatabases(l)
	if len(got) != 3 {
		t.Fatalf("databases = %+v", got)
	}
	if got[0].Key != "analytics" || got[0].Restores != 1 {
		t.Errorf("sorted by key, analytics first: %+v", got[0])
	}
	if got[1].Key != "prod" || got[1].Restores != 2 || !got[1].Latest.Equal(later) {
		t.Errorf("prod has the two resolved restores, latest at %v: %+v", later, got[1])
	}
	if got[2].Key != "" || got[2].Restores != 1 {
		t.Errorf("the unresolved database comes last: %+v", got[2])
	}
	if len(discoverRestoreDatabases(nil)) != 0 {
		t.Error("no listing, no databases")
	}
}

func TestFormatLearningDatabases(t *testing.T) {
	at := time.Date(2026, 11, 25, 10, 30, 0, 0, time.UTC)
	out := formatLearningDatabases([]learningDatabase{
		{Key: "prod", Restores: 2, Latest: at},
		{Key: "", Restores: 1, Latest: at},
	}, "real", true, 200)
	for _, want := range []string{
		"Databases with a resolved restore on record (real incidents)",
		"prod", "2026-11-25 10:30",
		"(database not resolved)", "cannot be counted in that database's loop",
		"faulttest vault learning <database>",
		"Only the 200 most recent incidents were looked through",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if none := formatLearningDatabases(nil, "all", false, 200); !strings.Contains(none, "None.") || !strings.Contains(none, "real and fault-injection") {
		t.Errorf("no databases:\n%s", none)
	}
}

func TestLearningQuery(t *testing.T) {
	q := learningQuery("real", "prod", 200, false)
	if q.Get("origin") != "real" || q.Get("target_key") != "prod" || q.Get("limit") != "200" || q.Has("include") {
		t.Errorf("query = %v", q)
	}
	q = learningQuery("all", "", 50, true)
	if q.Has("origin") || q.Has("target_key") || q.Get("include") != "runs" || q.Get("limit") != "50" {
		t.Errorf("an all-origin, all-database query adds no filter: %v", q)
	}
}

// fakeIncidentGateway answers the two reads the command makes: the incident list
// and an incident's narrative.
type fakeIncidentGateway struct {
	t         *testing.T
	listing   audit.IncidentListing
	narrative map[string][]narrativeRecoveryDecision // by entry run
	failRuns  map[string]bool
	lastQuery neturl.Values
	fetched   []string
	srv       *httptest.Server
}

func newFakeIncidentGateway(t *testing.T) *fakeIncidentGateway {
	f := &fakeIncidentGateway{t: t, narrative: map[string][]narrativeRecoveryDecision{}, failRuns: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/incidents", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer key" {
			t.Errorf("Authorization = %q", got)
		}
		f.lastQuery = r.URL.Query()
		json.NewEncoder(w).Encode(f.listing) //nolint:errcheck
	})
	mux.HandleFunc("/api/v1/incidents/", func(w http.ResponseWriter, r *http.Request) {
		run := strings.TrimPrefix(r.URL.Path, "/api/v1/incidents/")
		f.fetched = append(f.fetched, run)
		if f.failRuns[run] {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"recovery_decisions": f.narrative[run]}) //nolint:errcheck
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func TestLearningReport(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	gw := newFakeIncidentGateway(t)
	gw.listing = audit.IncidentListing{Truncated: true, Incidents: []audit.IncidentWithSeries{
		{Incident: &audit.Incident{IncidentID: "a", EntryRunID: "plr_a", TargetKey: "prod", Origin: "real"}, Runs: restoreRuns()},
		{Incident: &audit.Incident{IncidentID: "b", EntryRunID: "plr_b", TargetKey: "prod", Origin: "real"}, Runs: restoreRuns()},
		{Incident: &audit.Incident{IncidentID: "c", EntryRunID: "plr_c", TargetKey: "prod", Origin: "real"}, Runs: restoreRuns()},
	}}
	gw.narrative["plr_a"] = restoreDecisions(t0, 1800, "", 37, "resolved")
	gw.narrative["plr_b"] = restoreDecisions(t0.Add(24*time.Hour), 41, "history_longest", 40, "resolved")
	gw.failRuns["plr_c"] = true

	out, err := learningReport(gw.srv.URL, "key", "prod", "real", 200)
	if err != nil {
		t.Fatal(err)
	}
	if gw.lastQuery.Get("target_key") != "prod" || gw.lastQuery.Get("origin") != "real" || gw.lastQuery.Get("limit") != "200" {
		t.Errorf("the database and origin are asked for by the server: %v", gw.lastQuery)
	}
	for _, want := range []string{
		"Recovery-estimate loop: prod",
		"2 restore(s) with a plan and a resolved outcome (real incidents)",
		"(declared rto)", "(longest past restore)",
		"1 incident(s) of this database could not be read and are left out.",
		"Only the 200 most recent incidents of this database were looked through",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func restoreRuns() []audit.RunSpan {
	return []audit.RunSpan{{SeriesID: availability.RestoreSeries[0], Outcome: audit.OutcomeResolved}}
}

// An incident whose runs include no restore series cannot hold a restore plan, so its
// narrative is not requested: a database with hundreds of fault-injection incidents
// and no restore made the command look hung, one request per incident.
func TestLearningReport_DoesNotFetchIncidentsThatRanNoRestore(t *testing.T) {
	t0 := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	gw := newFakeIncidentGateway(t)
	gw.listing = audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		{Incident: &audit.Incident{IncidentID: "a", EntryRunID: "plr_a", TargetKey: "prod", Origin: "faulttest"}, Runs: []audit.RunSpan{{SeriesID: "pbs_connection_remediate"}}},
		{Incident: &audit.Incident{IncidentID: "b", EntryRunID: "plr_b", TargetKey: "prod", Origin: "faulttest"}},
		{Incident: &audit.Incident{IncidentID: "c", EntryRunID: "plr_c", TargetKey: "prod", Origin: "real"}, Runs: restoreRuns()},
	}}
	gw.narrative["plr_c"] = restoreDecisions(t0, 1800, "", 37, "resolved")

	out, err := learningReport(gw.srv.URL, "key", "prod", "all", 200)
	if err != nil {
		t.Fatal(err)
	}
	if len(gw.fetched) != 1 || gw.fetched[0] != "plr_c" {
		t.Errorf("fetched narratives of %v, want only plr_c (the one that ran a restore)", gw.fetched)
	}
	if !strings.Contains(out, "1 restore(s) with a plan and a resolved outcome") {
		t.Errorf("the restore is still read:\n%s", out)
	}
}

func TestLearningReport_GatewayErrorIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	defer srv.Close()
	if _, err := learningReport(srv.URL, "key", "prod", "real", 200); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("err = %v, want the gateway's 403", err)
	}
}

func TestLearningDiscover(t *testing.T) {
	done := time.Date(2026, 11, 20, 1, 41, 0, 0, time.UTC)
	gw := newFakeIncidentGateway(t)
	gw.listing = audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		{Incident: &audit.Incident{TargetKey: "prod"}, Runs: []audit.RunSpan{
			{SeriesID: "pbs_pgbackrest_restore_remediate", Outcome: audit.OutcomeResolved, CompletedAt: done},
		}},
	}}
	out, err := learningDiscover(gw.srv.URL, "key", "all", 200)
	if err != nil {
		t.Fatal(err)
	}
	if gw.lastQuery.Get("include") != "runs" || gw.lastQuery.Has("origin") || gw.lastQuery.Has("target_key") {
		t.Errorf("one list call with the runs, for every database and origin: %v", gw.lastQuery)
	}
	if len(gw.fetched) != 0 {
		t.Errorf("listing databases reads no narrative, fetched %v", gw.fetched)
	}
	if !strings.Contains(out, "prod") || !strings.Contains(out, "2026-11-20 01:41") {
		t.Errorf("output:\n%s", out)
	}
}
