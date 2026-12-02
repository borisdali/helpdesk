package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// activationServer is a playbook server that records activation events into a store
// the test can read back.
func activationServer(t *testing.T) (*playbookServer, *audit.Store) {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	ps, err := audit.NewPlaybookStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("NewPlaybookStore: %v", err)
	}
	return &playbookServer{store: ps, auditStore: store}, store
}

func makeVersion(t *testing.T, s *playbookServer, series, version string, system, active bool, verdict string) *audit.Playbook {
	t.Helper()
	pb := &audit.Playbook{Name: "pb " + version, SeriesID: series, Version: version, IsSystem: system, IsActive: active,
		Source: map[bool]string{true: "system", false: "generated"}[system], ExecutionMode: "agent", ProblemClass: "test"}
	if err := s.store.Create(context.Background(), pb); err != nil {
		t.Fatalf("Create %s: %v", version, err)
	}
	if verdict != "" {
		if err := s.store.SetJudgeVerdict(context.Background(), pb.PlaybookID, verdict, "judge-model"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(2 * time.Millisecond)
	return pb
}

func post(t *testing.T, h http.HandlerFunc, id, body, user string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader([]byte(body)))
	req.SetPathValue("playbookID", id)
	if user != "" {
		req.Header.Set("X-User", user)
	}
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func activations(t *testing.T, store *audit.Store) []*audit.PlaybookActivation {
	t.Helper()
	evs, err := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypePlaybookActivated, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var out []*audit.PlaybookActivation
	for i := len(evs) - 1; i >= 0; i-- { // oldest first
		if evs[i].PlaybookActivation == nil {
			t.Fatalf("a playbook_activated event without its payload: %+v", evs[i])
		}
		out = append(out, evs[i].PlaybookActivation)
	}
	return out
}

// Activating a draft leaves a playbook_activated event: who, which version replaced which,
// the reason when one was given and the judge's verdict at the time.
func TestActivate_RecordsAnEvent(t *testing.T) {
	srv, store := activationServer(t)
	makeVersion(t, srv, "pbs_act", "1.5", true, true, "")
	draft := makeVersion(t, srv, "pbs_act", "1.6", false, false, "APPROVE")

	w := post(t, srv.handleActivate, draft.PlaybookID, `{"reason":"adds the lock check"}`, "alice")
	if w.Code != http.StatusOK {
		t.Fatalf("activate = %d: %s", w.Code, w.Body.String())
	}
	got := activations(t, store)
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1", len(got))
	}
	a := got[0]
	if a.Kind != audit.ActivationPromote || a.PlaybookID != draft.PlaybookID || a.Version != "1.6" || a.PreviousVersion != "1.5" ||
		a.By != "alice" || a.Reason != "adds the lock check" || a.JudgeVerdict != "APPROVE" || a.SeriesID != "pbs_act" {
		t.Errorf("activation event = %+v", a)
	}
}

// A reason is optional for an activation, and with no body at all it still works.
func TestActivate_NeedsNoReason(t *testing.T) {
	srv, store := activationServer(t)
	draft := makeVersion(t, srv, "pbs_act2", "1.0", false, false, "")
	if w := post(t, srv.handleActivate, draft.PlaybookID, "", ""); w.Code != http.StatusOK {
		t.Fatalf("activate with no body = %d: %s", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 1 || got[0].Reason != "" || got[0].PreviousVersion != "" {
		t.Errorf("events = %+v", got)
	}
}

func TestActivate_StillRefusesASystemVersion_AndSaysHowToPutOneBack(t *testing.T) {
	srv, store := activationServer(t)
	sys := makeVersion(t, srv, "pbs_act3", "1.5", true, false, "")
	w := post(t, srv.handleActivate, sys.PlaybookID, "", "")
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "rollback") {
		t.Errorf("activate of a system version = %d %q: want 400 pointing to rollback", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 0 {
		t.Errorf("a refused activation left %d event(s)", len(got))
	}
}

// Rollback puts the shipped version back, needs a reason, and records both.
func TestRollback_SystemVersionWithAReason(t *testing.T) {
	srv, store := activationServer(t)
	sys := makeVersion(t, srv, "pbs_rb", "1.5", true, false, "")
	cur := makeVersion(t, srv, "pbs_rb", "1.6", false, true, "APPROVE")

	if w := post(t, srv.handleRollback, sys.PlaybookID, `{}`, "bob"); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "reason") {
		t.Errorf("rollback with no reason = %d %q, want 400 asking for one", w.Code, w.Body.String())
	}
	if w := post(t, srv.handleRollback, sys.PlaybookID, `{"reason":"   "}`, "bob"); w.Code != http.StatusBadRequest {
		t.Errorf("a blank reason = %d, want 400", w.Code)
	}
	if got := activations(t, store); len(got) != 0 {
		t.Fatalf("a refused rollback left %d event(s)", len(got))
	}

	w := post(t, srv.handleRollback, sys.PlaybookID, `{"reason":"1.6 added a step and no gain"}`, "bob")
	if w.Code != http.StatusOK {
		t.Fatalf("rollback = %d: %s", w.Code, w.Body.String())
	}
	got := activations(t, store)
	if len(got) != 1 {
		t.Fatalf("events = %d, want 1", len(got))
	}
	a := got[0]
	if a.Kind != audit.ActivationRollback || a.Version != "1.5" || a.PreviousPlaybookID != cur.PlaybookID || a.PreviousVersion != "1.6" ||
		a.By != "bob" || a.Reason != "1.6 added a step and no gain" || a.Source != "system" {
		t.Errorf("rollback event = %+v", a)
	}

	// Rolling back to what is already active is a conflict, not a second event.
	if w := post(t, srv.handleRollback, sys.PlaybookID, `{"reason":"again"}`, "bob"); w.Code != http.StatusConflict {
		t.Errorf("rollback to the active version = %d, want 409", w.Code)
	}
	if w := post(t, srv.handleRollback, "pb_missing", `{"reason":"x"}`, "bob"); w.Code != http.StatusNotFound {
		t.Errorf("rollback to a missing version = %d, want 404", w.Code)
	}
	if got := activations(t, store); len(got) != 1 {
		t.Errorf("events after the refusals = %d, want still 1", len(got))
	}
}

func TestActivationEvents_VerifyInTheChain(t *testing.T) {
	srv, store := activationServer(t)
	a := makeVersion(t, srv, "pbs_chain", "1.0", false, false, "")
	b := makeVersion(t, srv, "pbs_chain", "1.1", false, false, "")
	post(t, srv.handleActivate, a.PlaybookID, "", "u")
	post(t, srv.handleActivate, b.PlaybookID, "", "u")
	post(t, srv.handleRollback, a.PlaybookID, `{"reason":"back"}`, "u")
	evs, err := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypePlaybookActivated, Limit: 10})
	if err != nil || len(evs) != 3 {
		t.Fatalf("events: %v %d", err, len(evs))
	}
	for i := range evs {
		if !audit.VerifyEventHash(&evs[i]) {
			t.Errorf("event %s does not verify", evs[i].EventID)
		}
	}
}
