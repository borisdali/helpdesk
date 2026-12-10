package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

func TestPostmortem_NoIncidentRecordStillGivesAReportAndNeverPanics(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.IncidentRecord = nil
	out, breaches := buildPostmortem(postmortemInput{N: n}, "")
	if !strings.Contains(out, "Origin: not recorded") {
		t.Errorf("a missing record says so:\n%s", out)
	}
	if len(breaches) == 0 || !strings.Contains(out, "On run plr_b3, a recovery") {
		t.Errorf("with no record the note is worded on the narrative's own id and names no database:\n%s", out)
	}
	if got := pmSameClass(postmortemInput{N: n, Group: &recurrenceGroup{Attribution: "x"}}); !strings.Contains(got, "not among the resolved incidents") {
		t.Errorf("same class with no record = %q", got)
	}
}

func TestPostmortemSameClass_NotInTheClassAndTheFirstOfThree(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	elsewhere := &recurrenceGroup{Attribution: "x", Occurrences: []occurrence{{RunID: "plr_other", IncidentID: "inc_other", WorkSeconds: 5}}}
	if got := pmSameClass(postmortemInput{N: n, Group: elsewhere}); !strings.Contains(got, "not among the resolved incidents of its class") {
		t.Errorf("an incident outside the class is not compared: %q", got)
	}
	first := &recurrenceGroup{Attribution: "x", Occurrences: []occurrence{
		{RunID: "plr_b3", IncidentID: "inc_b3", WorkSeconds: 90}, {RunID: "plr_c", WorkSeconds: 80}, {RunID: "plr_d", WorkSeconds: 70}}}
	got := pmSameClass(postmortemInput{N: n, Group: first})
	if !strings.Contains(got, "this is number 1") || !strings.Contains(got, "it is the baseline") || strings.Contains(got, "median") {
		t.Errorf("the first of a class with three on record is the baseline, with nothing before it to compare with: %q", got)
	}
}

func TestPmObjectives_WhatIsRecordedAndWhatIsNot(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	// A recovery whose stages recorded no objectives.
	ds := restoreDecisions(at, 1800, "history_p90", 1500, "resolved")
	if got := pmObjectives(ds); !strings.Contains(got, "No objective was recorded as in force") {
		t.Errorf("no objectives recorded:\n%s", got)
	}
	// With an availability objective and no rto or rpo set.
	slo, budget := 99.9, int64(2592)
	ds[0].Decision.Objectives = &audit.ObjectivesInForce{AvailabilitySLO: &slo, AvailabilityBudgetSeconds: &budget}
	got := pmObjectives(ds)
	for _, want := range []string{"rto not set (no source), rpo not set (no source)", "Availability objective: 99.9% over the window, a downtime budget of 43m 12s", "No breach on record."} {
		if !strings.Contains(got, want) {
			t.Errorf("objectives lack %q:\n%s", want, got)
		}
	}
	if got := pmBreachLine(recoveryBreach{Kind: "other"}); got != "other" {
		t.Errorf("an unknown kind is printed as it is, got %q", got)
	}
}

// pmIncidentServer serves the narrative, with a configurable answer for everything else.
func pmIncidentServer(t *testing.T, other http.HandlerFunc) *httptest.Server {
	t.Helper()
	narrative := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/incidents/plr_b3" {
			json.NewEncoder(w).Encode(narrative) //nolint:errcheck
			return
		}
		other(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestGatherPostmortem_AFailedListingIsReportedNotHidden(t *testing.T) {
	srv := pmIncidentServer(t, func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) })
	in, err := gatherPostmortem(srv.URL, "", "plr_b3")
	if err != nil {
		t.Fatalf("a failed read of the earlier incidents must not fail the report: %v", err)
	}
	if !strings.Contains(in.GroupErr, "500") || in.Group != nil {
		t.Errorf("group error = %q, group = %v", in.GroupErr, in.Group)
	}
	out, _ := buildPostmortem(in, "")
	if !strings.Contains(out, "could not be read") || strings.Contains(out, "first occurrence of its class on record") {
		t.Errorf("a failed read is not passed off as a first occurrence:\n%s", out)
	}
}

func TestGatherPostmortem_UnknownIncidentIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	if _, err := gatherPostmortem(srv.URL, "", "plr_none"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("err = %v, want not found", err)
	}
}

// When the notes already on the series cannot be read, filing could file a note twice. So it
// files nothing and says why.
func TestPostmortemWith_FilesNothingWhenItCannotSeeWhatIsAlreadyFiled(t *testing.T) {
	var posts atomic.Int32
	srv := pmIncidentServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodGet:
			http.Error(w, "boom", http.StatusInternalServerError)
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodPost:
			posts.Add(1)
		default:
			http.NotFound(w, r)
		}
	})
	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL, OperatorID: "alice@example.com"}}
	_, err := postmortemWith(io.Discard, cfg, "plr_b3", postmortemOpts{FileNotes: true})
	if err == nil || !strings.Contains(err.Error(), "nothing was filed") {
		t.Errorf("err = %v, want a refusal that says nothing was filed", err)
	}
	if posts.Load() != 0 {
		t.Errorf("%d note(s) filed blind", posts.Load())
	}
	// Without --file-notes the same unreadable store is not an error: the report is still useful.
	if _, err := postmortemWith(io.Discard, cfg, "plr_b3", postmortemOpts{}); err != nil {
		t.Errorf("a report that files nothing does not need the notes: %v", err)
	}
}

// A failure part-way through says how many were filed, so that nobody re-files by hand.
func TestFilePostmortemNotes_SaysHowManyWereFiledBeforeAFailure(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if posts.Add(1) == 2 {
			http.Error(w, "the audit store is down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(audit.SiteNote{NoteID: "note_first", Status: audit.NoteProposed}) //nolint:errcheck
	}))
	defer srv.Close()
	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL, OperatorID: "alice@example.com"}}
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	breaches := recoveryBreaches(n.RecoveryDecisions)
	if len(breaches) < 2 {
		t.Fatalf("fixture has %d breaches, want at least two", len(breaches))
	}
	ids, err := filePostmortemNotes(cfg, postmortemInput{N: n}, breaches, "prod", "plr_b3")
	if err == nil || !strings.Contains(err.Error(), "1 filed before it") || !strings.Contains(err.Error(), "audit store is down") {
		t.Errorf("err = %v, want it to name how many were filed before the failure and why it failed", err)
	}
	if len(ids) != 1 || ids[0] != "note_first" {
		t.Errorf("ids = %v, want the one that was filed", ids)
	}
}
