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
	"helpdesk/internal/authz"
	"helpdesk/internal/identity"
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
	draft := makeVersion(t, srv, "pbs_act2", "1.0", false, false, "APPROVE")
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

// Until v0.37 the judge's verdict was checked only by the command-line client, which itself printed a curl for the route: a
// direct call put any version live. The server now refuses a version the judge did not approve, and names why.
func TestActivate_RefusesAVersionTheJudgeDidNotApprove(t *testing.T) {
	for _, c := range []struct{ name, verdict, want string }{
		{"never reviewed", "", "no judge verdict"},
		{"needs review", "NEEDS_REVIEW", "NEEDS_REVIEW (judge-model), not APPROVE"},
		{"rejected", "REJECT", "REJECT (judge-model), not APPROVE"},
	} {
		srv, store := activationServer(t)
		makeVersion(t, srv, "pbs_judge", "1.0", true, true, "")
		draft := makeVersion(t, srv, "pbs_judge", "1.1", false, false, c.verdict)
		w := post(t, srv.handleActivate, draft.PlaybookID, `{"reason":"x"}`, "alice")
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), c.want) || !strings.Contains(w.Body.String(), "force") {
			t.Errorf("%s: %d %q, want 409 saying %q and how to go on", c.name, w.Code, w.Body.String(), c.want)
		}
		if got, _ := srv.store.Get(context.Background(), draft.PlaybookID); got == nil || got.IsActive {
			t.Errorf("%s: a refused version was activated", c.name)
		}
		if got := activations(t, store); len(got) != 0 {
			t.Errorf("%s: a refused activation left %d event(s)", c.name, len(got))
		}
	}
}

// postAs is post with a principal in the request context, as the authorization middleware leaves one.
func postAs(t *testing.T, h http.HandlerFunc, id, body string, p identity.ResolvedPrincipal) *httptest.ResponseRecorder {
	t.Helper()
	return noteCall(t, h, http.MethodPost, "/x", body, p, "playbookID", id)
}

// `force` is a waiver: it activates over the judge, on purpose, and the event says so.
func TestActivate_ForceIsAWaiverAndTheEventSaysSo(t *testing.T) {
	srv, store := activationServer(t)
	makeVersion(t, srv, "pbs_force", "1.0", true, true, "")
	draft := makeVersion(t, srv, "pbs_force", "1.1", false, false, "NEEDS_REVIEW")
	w := postAs(t, srv.handleActivate, draft.PlaybookID, `{"reason":"P1 plumbing test","force":true}`, alice)
	if w.Code != http.StatusOK {
		t.Fatalf("forced activation = %d: %s", w.Code, w.Body.String())
	}
	got := activations(t, store)
	if len(got) != 1 || !got[0].Forced || got[0].Unverified || got[0].JudgeVerdict != "NEEDS_REVIEW" ||
		got[0].By != "alice@example.com" || got[0].Reason != "P1 plumbing test" {
		t.Errorf("event = %+v, want forced, with the verdict that was waived, who (verified), and why", got)
	}
}

// A waiver has to say why. It was possible to waive the judge with no reason, leaving an event that said `forced` and nothing else.
func TestActivate_AWaiverNeedsAReason(t *testing.T) {
	srv, store := activationServer(t)
	makeVersion(t, srv, "pbs_force5", "1.0", true, true, "")
	draft := makeVersion(t, srv, "pbs_force5", "1.1", false, false, "REJECT")
	for _, body := range []string{`{"force":true}`, `{"force":true,"reason":"   "}`} {
		w := postAs(t, srv.handleActivate, draft.PlaybookID, body, alice)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "a waiver needs a reason") {
			t.Errorf("%s = %d %q, want 400 saying a waiver needs a reason", body, w.Code, w.Body.String())
		}
	}
	if got, _ := srv.store.Get(context.Background(), draft.PlaybookID); got == nil || got.IsActive {
		t.Error("a reasonless waiver activated the version")
	}
	if got := activations(t, store); len(got) != 0 {
		t.Errorf("a reasonless waiver left %d event(s)", len(got))
	}
	// With the reason it goes, and the reason is on the event.
	if w := postAs(t, srv.handleActivate, draft.PlaybookID, `{"force":true,"reason":"the judge was wrong about the second step"}`, alice); w.Code != http.StatusOK {
		t.Fatalf("a waiver with a reason = %d: %s", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 1 || !got[0].Forced || got[0].Reason != "the judge was wrong about the second step" {
		t.Errorf("events = %+v", got)
	}
	// Forcing an approved version is no waiver, so it needs no reason.
	ok := makeVersion(t, srv, "pbs_force6", "1.0", false, false, "APPROVE")
	if w := postAs(t, srv.handleActivate, ok.PlaybookID, `{"force":true}`, alice); w.Code != http.StatusOK {
		t.Errorf("--force over an approved version with no reason = %d: %s", w.Code, w.Body.String())
	}
}

// With no identity provider enforcing, the name on a waiver would be the caller's own word: refused, and nothing is
// activated or recorded. A plain activation of an approved version still works there, marked unverified.
func TestActivate_AWaiverIsRefusedWhenNoIdentityIsEnforced(t *testing.T) {
	srv, store := activationServer(t)
	draft := makeVersion(t, srv, "pbs_force3", "1.0", false, false, "REJECT")
	// The "none" provider: a principal whose name came from the X-User header, AuthMethod "header".
	none := identity.ResolvedPrincipal{UserID: "alice@example.com", AuthMethod: "header"}
	w := postAs(t, srv.handleActivate, draft.PlaybookID, `{"reason":"x","force":true}`, none)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "identity provider") {
		t.Errorf("waiver with no identity enforced = %d %q, want 403 saying an identity provider is needed", w.Code, w.Body.String())
	}
	if got, _ := srv.store.Get(context.Background(), draft.PlaybookID); got == nil || got.IsActive {
		t.Error("a refused waiver activated the version")
	}
	if got := activations(t, store); len(got) != 0 {
		t.Errorf("a refused waiver left %d event(s)", len(got))
	}
	// Having the judge approve it is the way through, and it is recorded as unverified.
	approved := makeVersion(t, srv, "pbs_force3", "1.1", false, false, "APPROVE")
	if w := postAs(t, srv.handleActivate, approved.PlaybookID, `{"reason":"ok"}`, none); w.Code != http.StatusOK {
		t.Fatalf("plain activation with no identity enforced = %d: %s", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 1 || !got[0].Unverified || got[0].Forced {
		t.Errorf("events = %+v, want one plain activation marked unverified", got)
	}
}

// A service account acting for nobody it can name is not a person, for an activation as for a note.
func TestActivate_ARequestWithNoNamedPersonIsRefused(t *testing.T) {
	srv, store := activationServer(t)
	draft := makeVersion(t, srv, "pbs_force4", "1.0", false, false, "APPROVE")
	nobody := identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key"} // X-User matched no user
	w := postAs(t, srv.handleActivate, draft.PlaybookID, `{"reason":"x"}`, nobody)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "an activation needs a named person") {
		t.Errorf("activation by a service account acting for nobody = %d %q", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 0 {
		t.Errorf("%d event(s) left by a refused activation", len(got))
	}
}

// Forcing a version the judge approved is not a waiver and is not recorded as one.
func TestActivate_ForceOverAnApprovedVersionIsNotAWaiver(t *testing.T) {
	srv, store := activationServer(t)
	draft := makeVersion(t, srv, "pbs_force2", "1.0", false, false, "APPROVE")
	if w := postAs(t, srv.handleActivate, draft.PlaybookID, `{"force":true}`, alice); w.Code != http.StatusOK {
		t.Fatalf("%d: %s", w.Code, w.Body.String())
	}
	if got := activations(t, store); len(got) != 1 || got[0].Forced {
		t.Errorf("event = %+v, want not forced: the judge had approved it", got)
	}
}

// Putting back the version that is already live changes nothing, so it needs no verdict.
func TestActivate_TheAlreadyActiveVersionNeedsNoVerdict(t *testing.T) {
	srv, _ := activationServer(t)
	live := makeVersion(t, srv, "pbs_live", "1.0", false, true, "")
	if w := post(t, srv.handleActivate, live.PlaybookID, "", "alice"); w.Code != http.StatusOK {
		t.Errorf("re-activating the active version = %d: %s", w.Code, w.Body.String())
	}
}

// The event names the verified identity when one is enforced, not the X-User header any caller can set; with none
// enforced the name is the caller's word and the event says so.
func TestActivate_TheEventNamesTheVerifiedCallerNotTheHeader(t *testing.T) {
	srv, store := activationServer(t)
	a := makeVersion(t, srv, "pbs_who", "1.0", false, false, "APPROVE")
	b := makeVersion(t, srv, "pbs_who", "1.1", false, false, "APPROVE")

	req := httptest.NewRequest(http.MethodPost, "/x", strings.NewReader(`{"reason":"r"}`))
	req.SetPathValue("playbookID", a.PlaybookID)
	req.Header.Set("X-User", "mallory@example.com") // the name a caller can send
	req = req.WithContext(authz.WithPrincipal(req.Context(), alice))
	if w := httptest.NewRecorder(); func() int { srv.handleActivate(w, req); return w.Code }() != http.StatusOK {
		t.Fatal("activation with a verified caller failed")
	}
	if w := post(t, srv.handleActivate, b.PlaybookID, `{"reason":"r"}`, "bob@example.com"); w.Code != http.StatusOK {
		t.Fatalf("activation with no identity enforced failed: %d", w.Code)
	}
	got := activations(t, store)
	if len(got) != 2 {
		t.Fatalf("events = %d, want 2", len(got))
	}
	if got[0].By != "alice@example.com" || got[0].Unverified {
		t.Errorf("verified caller: %+v, want by alice@example.com and not unverified (the header said mallory)", got[0])
	}
	if got[1].By != "bob@example.com" || !got[1].Unverified {
		t.Errorf("no identity enforced: %+v, want the name given and marked unverified", got[1])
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
	a := makeVersion(t, srv, "pbs_chain", "1.0", false, false, "APPROVE")
	b := makeVersion(t, srv, "pbs_chain", "1.1", false, false, "APPROVE")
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
