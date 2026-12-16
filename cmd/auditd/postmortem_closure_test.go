package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

func closureServerWithIncident(t *testing.T) *closureServer {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	incs, err := audit.NewIncidentStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	if err := incs.Create(context.Background(), &audit.Incident{EntryRunID: "plr_real", TraceID: "t", SeriesID: "pbs_x", TargetKey: "prod"}); err != nil {
		t.Fatal(err)
	}
	return &closureServer{store: store, incidents: incs}
}

func TestClosureHandlers_RecordsInTheCallersNameNotTheBodys(t *testing.T) {
	s := closureServerWithIncident(t)
	// A name in the body is ignored: a closure is made in the verified caller's name.
	body := `{"run_id":"plr_real","kind":"accepted","reason":"the objective was a lab setting","closed_by":"someone-else@example.com","owner":"bob@example.com"}`
	w := noteCall(t, s.handleRecord, "POST", "/x", body, oncall)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var rec audit.ClosureRecord
	if err := json.Unmarshal(w.Body.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.ClosedBy != "oncall@example.com" || rec.Kind != audit.ClosureAccepted || rec.RunID != "plr_real" || rec.Owner != "bob@example.com" || rec.EventID == "" || rec.At.IsZero() {
		t.Errorf("closure = %+v, want it made by oncall (the verified caller), not the name in the body", rec)
	}
	// Any named, authenticated person may close: it is a record of a decision, like a note.
	if w := noteCall(t, s.handleRecord, "POST", "/x", `{"run_id":"plr_real","kind":"policy","reason":"moved the rto","ref":"CHG-9"}`, alice); w.Code != http.StatusCreated {
		t.Errorf("a dba_lead: %d %s", w.Code, w.Body)
	}
}

func TestClosureHandlers_Refusals(t *testing.T) {
	s := closureServerWithIncident(t)
	nobody := who("")
	for _, c := range []struct {
		name string
		body string
		p    interface{}
		code int
		want string
	}{
		{"a run that is not an incident", `{"run_id":"plr_nope","kind":"accepted","reason":"r"}`, oncall, http.StatusNotFound, "is not the entry run of an incident"},
		{"no reason", `{"run_id":"plr_real","kind":"accepted","reason":"  "}`, oncall, http.StatusBadRequest, "say why"},
		{"a lesson is not a closure", `{"run_id":"plr_real","kind":"lesson","reason":"r"}`, oncall, http.StatusBadRequest, "--lesson"},
		{"a policy change with no ref", `{"run_id":"plr_real","kind":"policy","reason":"r"}`, oncall, http.StatusBadRequest, "give a ref"},
		{"not json", `nope`, oncall, http.StatusBadRequest, "kind"},
	} {
		w := noteCall(t, s.handleRecord, "POST", "/x", c.body, oncall)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %q, want %d mentioning %q", c.name, w.Code, w.Body, c.code, c.want)
		}
	}
	// A service account acting for nobody it can name is not a person.
	// The refusal names the act: it once said "a note needs a named person" to someone closing a postmortem.
	w := noteCall(t, s.handleRecord, "POST", "/x", `{"run_id":"plr_real","kind":"accepted","reason":"r"}`, nobody)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "a closure needs a named person") || strings.Contains(w.Body.String(), "a note") {
		t.Errorf("no named person: %d %q, want 400 saying a closure needs a named person", w.Code, w.Body)
	}
	recs, _ := s.store.PostmortemClosures(context.Background(), "")
	if len(recs) != 0 {
		t.Errorf("%d closure(s) recorded for refused requests", len(recs))
	}
}

func TestClosureHandlers_ListIsOldestFirstFilteredAndNeverNull(t *testing.T) {
	s := closureServerWithIncident(t)
	empty := noteCall(t, s.handleList, "GET", "/x", "", oncall)
	if strings.TrimSpace(empty.Body.String()) != "[]" {
		t.Errorf("with none recorded the answer is %q, want []: a client decodes a list, not null", empty.Body)
	}
	noteCall(t, s.handleRecord, "POST", "/x", `{"run_id":"plr_real","kind":"accepted","reason":"first"}`, oncall)
	noteCall(t, s.handleRecord, "POST", "/x", `{"run_id":"plr_real","kind":"policy","reason":"second","ref":"T-1"}`, alice)
	var recs []audit.ClosureRecord
	w := noteCall(t, s.handleList, "GET", "/x?run_id=plr_real", "", oncall)
	if err := json.Unmarshal(w.Body.Bytes(), &recs); err != nil || len(recs) != 2 || recs[0].Reason != "first" || recs[1].Reason != "second" {
		t.Errorf("closures = %+v, %v: both, oldest first (the later one supersedes the earlier, which stays)", recs, err)
	}
	w = noteCall(t, s.handleList, "GET", "/x?run_id=plr_other", "", oncall)
	if strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("another incident's closures = %q", w.Body)
	}
}
