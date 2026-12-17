package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// withSeries gives an incident's runs the series they used, which the helper leaves empty.
func withSeries(inc audit.IncidentWithSeries, series ...string) audit.IncidentWithSeries {
	for i := range inc.Runs {
		inc.Runs[i].SeriesID = series[i%len(series)]
	}
	return inc
}

// recurrenceGateway serves a listing in which "bloat" got slower and "vacuum" did not move,
// plus the playbook and site-note endpoints the change section reads. versionCalls counts
// how often the version list of a series was fetched.
func recurrenceGateway(t *testing.T, versionCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	listing := audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		withSeries(resolvedIncident("b1", "bloat", base, 50, false), "pbs_x"),
		withSeries(resolvedIncident("b2", "bloat", base.Add(time.Hour), 100, false), "pbs_x"),
		withSeries(resolvedIncident("b3", "bloat", base.Add(2*time.Hour), 110, false), "pbs_x"),
		withSeries(resolvedIncident("v1", "vacuum", base, 60, false), "pbs_x", "pbs_y"),
		withSeries(resolvedIncident("v2", "vacuum", base.Add(time.Hour), 60, false), "pbs_x", "pbs_y"),
		withSeries(resolvedIncident("v3", "vacuum", base.Add(2*time.Hour), 60, false), "pbs_x", "pbs_y"),
	}}
	for i := range listing.Incidents {
		listing.Incidents[i].TargetKey = "prod"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/incidents":
			json.NewEncoder(w).Encode(listing) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbooks":
			versionCalls.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []playbookRef{ //nolint:errcheck
				{PlaybookID: "pb_early", Version: "1.0", CreatedAt: base.Add(-48 * time.Hour)},
				{PlaybookID: "pb_mid", Version: "1.1", Source: "system", CreatedAt: base.Add(30 * time.Minute)},
			}})
		case r.URL.Path == "/api/v1/fleet/site-notes":
			json.NewEncoder(w).Encode([]audit.SiteNote{{NoteID: "note_mid", Text: "never kill ldgr_sync", ConfirmedAt: base.Add(90 * time.Minute)}}) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRecurrenceGroups_RecordTheSeriesTheRunsUsed(t *testing.T) {
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	l := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		withSeries(resolvedIncident("a", "x", base, 100, false), "pbs_a", "pbs_b"),
	}}
	g, _ := recurrenceGroups(l)
	if got := strings.Join(g[0].Occurrences[0].Series, ","); got != "pbs_a,pbs_b" {
		t.Errorf("series = %q, want pbs_a,pbs_b in the order the runs started", got)
	}
}

func TestLearningReport_RecurrenceShowsRecordedChangesForAClassThatMoved(t *testing.T) {
	var calls atomic.Int32
	srv := recurrenceGateway(t, &calls)
	out, err := learningReport(srv.URL, "key", "prod", "real", 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"bloat: slower",
		"What changed, as recorded (bloat, ",
		"pbs_x: version 1.1 (pb_mid) stored (source system)", // inside the window
		"pbs_x: site note note_mid confirmed",                // inside the window
		notRecordedVersion,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "version 1.0 stored") {
		t.Errorf("a version stored before the first occurrence is not a change in the window:\n%s", out)
	}
	if strings.Contains(out, "vacuum: same") || strings.Contains(out, "vacuum: slower") || strings.Contains(out, "vacuum: faster") {
		t.Errorf("a class that did not move has nothing to explain:\n%s", out)
	}
	if strings.Contains(out, "Hypothesis, not a finding") {
		t.Errorf("a hypothesis is printed only when asked for:\n%s", out)
	}
	// One class moved and it used one series, so its versions were read once. The class that
	// did not move reads nothing.
	if got := calls.Load(); got != 1 {
		t.Errorf("version lists fetched %d times, want 1", got)
	}
}

func TestLearningReport_RecurrenceHypothesisMayCiteRunsAndChangesButNotInventions(t *testing.T) {
	var calls atomic.Int32
	srv := recurrenceGateway(t, &calls)
	var prompt string
	completer := func(_ context.Context, p string) (string, error) {
		prompt = p
		return `{"hypotheses":[
		  {"claim":"the version stored mid-way may have added a step","cites":["pb_mid","plr_b2"],"test":"certify 1.0 against 1.1"},
		  {"claim":"invented run","cites":["plr_nope"],"test":"t"}]}`, nil
	}
	out, err := learningReportWith(srv.URL, "key", "prod", "real", 200, learningOpts{Completer: completer, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{hypothesisLabel, "may have added a step", "Rests on: pb_mid, plr_b2", "1 proposed hypothesis(es) were discarded"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "invented run") {
		t.Errorf("a hypothesis citing a run that does not exist must be discarded:\n%s", out)
	}
	for _, want := range []string{"plr_b1", "plr_b2", "plr_b3", "[pb_mid]", "[note_mid]"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the model is given the runs and the changes it may cite, lacks %q", want)
		}
	}
}
