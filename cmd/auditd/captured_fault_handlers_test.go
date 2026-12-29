package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
	"helpdesk/internal/identity"
)

type captureRig struct {
	srv   *capturedFaultServer
	store *audit.Store
}

func newCaptureRig(t *testing.T) *captureRig {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	return newCaptureRigOn(t, store)
}

// newCaptureRigOn builds the rig on a store the caller made (SQLite here, PostgreSQL in captured_fault_pg_test.go).
func newCaptureRigOn(t *testing.T, store *audit.Store) *captureRig {
	t.Helper()
	t.Cleanup(func() { store.Close() })
	cs, err := audit.NewCaptureStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return &captureRig{srv: &capturedFaultServer{store: cs, auditStore: store}, store: store}
}

var (
	// A person an identity provider checked (static, api_key or jwt).
	verifiedLead = identity.ResolvedPrincipal{UserID: "lead@example.com", AuthMethod: "static", Roles: []string{"dba_lead"}}
	verifiedDana = identity.ResolvedPrincipal{UserID: "dana@example.com", AuthMethod: "static", Roles: []string{"dba"}}
	// The "none" provider: the name is whatever X-User said.
	unverifiedBob = identity.ResolvedPrincipal{UserID: "bob@example.com", AuthMethod: "header"}
)

func capReq(method, path, body, captureID string, p identity.ResolvedPrincipal) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if captureID != "" {
		req.SetPathValue("captureID", captureID)
	}
	return req.WithContext(authz.WithPrincipal(req.Context(), p))
}

func run(h http.HandlerFunc, req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

const goodProposal = `{"entry_run_id":"plr_h1","incident_id":"inc_h1","series_id":"pbs_pgbackrest_pitr_triage","target_key":"prod",
"attribution":"dropped-table","origin":"real","status":"proposed","based_on":"db-pitr-dropped-table","match_basis":"series+class","fault_impact":"data",
"parameters":{"recovery_target":"2026-12-01 02:57:00+00"},"evidence":["relation \"orders\" does not exist"],
"criteria":[{"kind":"diagnosis","source":"fault","text":"the diagnosis names the category dropped_table"},{"kind":"state","source":"fault","text":"the recovery check passes"}],
"hops":[{"run_id":"plr_h1","series_id":"pbs_pgbackrest_pitr_triage","model_name":"claude-haiku-4-5","agent_build":"v0.37.0-a","usage_reported":true}]}`

func propose(t *testing.T, rig *captureRig, body string, p identity.ResolvedPrincipal) (*httptest.ResponseRecorder, audit.CapturedFault) {
	t.Helper()
	w := run(rig.srv.handleProposeCapture, capReq(http.MethodPost, "/v1/captures", body, "", p))
	var c audit.CapturedFault
	_ = json.Unmarshal(w.Body.Bytes(), &c)
	return w, c
}

func captureEvents(t *testing.T, s *audit.Store) []audit.CapturedFault {
	t.Helper()
	evs, err := s.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeCapturedFault, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []audit.CapturedFault
	for i := len(evs) - 1; i >= 0; i-- { // oldest first
		if evs[i].CapturedFault != nil {
			out = append(out, *evs[i].CapturedFault)
		}
	}
	return out
}

func TestProposeCapture_NamesTheProposerFromTheVerifiedCallerAndWritesAnEvent(t *testing.T) {
	rig := newCaptureRig(t)
	// The body claims another proposer, an approval and a time: the server decides all of them.
	body := strings.Replace(goodProposal, `"status"`, `"proposed_by":"mallory@example.com","reviewed_by":"lead@example.com","review_note":"fine","capture_id":"cf_mine","audit_event_id":"evt_fake","proposed_unverified":true,"status"`, 1)
	w, c := propose(t, rig, body, verifiedDana)
	if w.Code != http.StatusCreated {
		t.Fatalf("%d: %s", w.Code, w.Body.String())
	}
	if c.ProposedBy != "dana@example.com" || c.ProposedUnverified || c.ReviewedBy != "" || c.ReviewNote != "" || c.Status != audit.CaptureProposed {
		t.Errorf("the body's claims were kept: %+v", c)
	}
	if c.CaptureID == "cf_mine" || !strings.HasPrefix(c.CaptureID, "cf_") || c.AuditEventID == "" || c.AuditEventID == "evt_fake" {
		t.Errorf("ids: capture %q, event %q: the server chooses both", c.CaptureID, c.AuditEventID)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 1 || evs[0].CaptureID != c.CaptureID || evs[0].ProposedBy != "dana@example.com" || evs[0].BasedOn != "db-pitr-dropped-table" {
		t.Errorf("events = %+v, want one for this capture", evs)
	}
	// It reads back, with the event's id.
	got := run(rig.srv.handleGetCapture, capReq(http.MethodGet, "/x", "", c.CaptureID, verifiedDana))
	var read audit.CapturedFault
	_ = json.Unmarshal(got.Body.Bytes(), &read)
	if got.Code != http.StatusOK || read.AuditEventID != c.AuditEventID || read.Hops[0].ModelName != "claude-haiku-4-5" {
		t.Errorf("read back: %d %+v", got.Code, read)
	}
}

func TestProposeCapture_WithNoIdentityEnforcedTheNameIsMarkedUnverified(t *testing.T) {
	rig := newCaptureRig(t)
	w, c := propose(t, rig, goodProposal, unverifiedBob)
	if w.Code != http.StatusCreated || c.ProposedBy != "bob@example.com" || !c.ProposedUnverified {
		t.Errorf("%d %+v: want recorded, by bob, marked unverified", w.Code, c)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 1 || !evs[0].ProposedUnverified {
		t.Errorf("the event must say the name is unverified: %+v", evs)
	}
}

func TestProposeCapture_RefusesWhatItMust(t *testing.T) {
	rig := newCaptureRig(t)
	nobody := identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key"} // X-User matched no user
	if w, _ := propose(t, rig, goodProposal, nobody); w.Code != http.StatusForbidden {
		t.Errorf("a service account acting for nobody: %d %s, want 403", w.Code, w.Body.String())
	}
	if w, _ := propose(t, rig, `{not json`, verifiedDana); w.Code != http.StatusBadRequest {
		t.Errorf("a body that does not parse: %d, want 400", w.Code)
	}
	bad := strings.Replace(goodProposal, `"based_on":"db-pitr-dropped-table",`, ``, 1)
	if w, _ := propose(t, rig, bad, verifiedDana); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "based_on") {
		t.Errorf("a proposal that names no fault: %d %s, want 400 about based_on", w.Code, w.Body.String())
	}
	badImpact := strings.Replace(goodProposal, `"fault_impact":"data"`, `"fault_impact":"persistent"`, 1)
	if w, _ := propose(t, rig, badImpact, verifiedDana); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "fault_impact") {
		t.Errorf("a fault impact that is not the catalog's: %d %s, want 400 about fault_impact", w.Code, w.Body.String())
	}
	noImpact := strings.Replace(goodProposal, `,"fault_impact":"data"`, ``, 1)
	if w, _ := propose(t, rig, noImpact, verifiedDana); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "fault_impact") {
		t.Errorf("a proposal with no fault impact: %d %s, want 400 about fault_impact", w.Code, w.Body.String())
	}
	leak := strings.Replace(goodProposal, `"relation \"orders\" does not exist"`, `"the app used postgres://app:s3cret@db1/orders"`, 1)
	if w, _ := propose(t, rig, leak, verifiedDana); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "connection string") {
		t.Errorf("evidence that carries a DSN: %d %s, want 400", w.Code, w.Body.String())
	}
	born := strings.Replace(goodProposal, `"status":"proposed"`, `"status":"approved"`, 1)
	if w, _ := propose(t, rig, born, verifiedDana); w.Code != http.StatusBadRequest {
		t.Errorf("a capture born approved: %d, want 400", w.Code)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 0 {
		t.Errorf("%d event(s) left by refused proposals", len(evs))
	}
	// The same incident twice is a conflict, and leaves no second event.
	if w, _ := propose(t, rig, goodProposal, verifiedDana); w.Code != http.StatusCreated {
		t.Fatalf("first: %d", w.Code)
	}
	if w, _ := propose(t, rig, goodProposal, verifiedDana); w.Code != http.StatusConflict {
		t.Errorf("second capture of the same incident: %d, want 409", w.Code)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 1 {
		t.Errorf("%d events after a refused duplicate, want 1: a capture that does not exist must not have an event", len(evs))
	}
}

// A capture whose event cannot be written is rolled back: a row with no event is not the authority, and must not stay.
func TestProposeCapture_AnEventThatCannotBeWrittenLeavesNothingBehind(t *testing.T) {
	rig := newCaptureRig(t)
	rig.srv.recordEvent = func(context.Context, *audit.Event) error { return errors.New("disk full") }
	w, _ := propose(t, rig, goodProposal, verifiedDana)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "nothing was recorded") {
		t.Errorf("%d %s, want 500 saying nothing was recorded", w.Code, w.Body.String())
	}
	if l, _ := rig.srv.store.List(audit.CaptureQuery{}); len(l) != 0 {
		t.Errorf("%d row(s) left without an event", len(l))
	}
	// And the incident can be captured once the event can be written: the failed attempt did not hold it.
	rig.srv.recordEvent = nil
	if w, _ := propose(t, rig, goodProposal, verifiedDana); w.Code != http.StatusCreated {
		t.Errorf("after the failure: %d %s, want 201", w.Code, w.Body.String())
	}
}

func decide(t *testing.T, rig *captureRig, verb, id, body string, p identity.ResolvedPrincipal) *httptest.ResponseRecorder {
	t.Helper()
	d := audit.CaptureApproved
	if verb == "reject" {
		d = audit.CaptureRejected
	}
	return run(rig.srv.review(d), capReq(http.MethodPost, "/x", body, id, p))
}

func TestReviewCapture_ApproveAndRejectNameTheVerifiedPersonAndWriteAnEvent(t *testing.T) {
	rig := newCaptureRig(t)
	_, c := propose(t, rig, goodProposal, verifiedDana)

	if w := decide(t, rig, "reject", c.CaptureID, ``, verifiedLead); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "says why") {
		t.Errorf("a rejection with no reason: %d %s, want 400", w.Code, w.Body.String())
	}
	if w := decide(t, rig, "approve", c.CaptureID, `{"note":"checked on `+"postgres://u:p@h/db"+`"}`, verifiedLead); w.Code != http.StatusBadRequest {
		t.Errorf("a note with a DSN: %d, want 400 (and not a 500)", w.Code)
	}
	if got, _ := rig.srv.store.Get(c.CaptureID); got.Status != audit.CaptureProposed {
		t.Fatalf("a refused decision changed the capture: %+v", got)
	}

	w := decide(t, rig, "approve", c.CaptureID, `{"note":"same shape as the dropped-table drill"}`, verifiedLead)
	var rec audit.CapturedFault
	_ = json.Unmarshal(w.Body.Bytes(), &rec)
	if w.Code != http.StatusOK || rec.Status != audit.CaptureApproved || rec.ReviewedBy != "lead@example.com" || rec.ReviewNote == "" || rec.AuditEventID == "" {
		t.Fatalf("approve: %d %+v", w.Code, rec)
	}
	evs := captureEvents(t, rig.store)
	if len(evs) != 2 || evs[1].Status != audit.CaptureApproved || evs[1].ReviewedBy != "lead@example.com" || evs[0].Status != audit.CaptureProposed {
		t.Errorf("events = %+v, want the proposal then the approval, each as it stood", evs)
	}
	// An approval with no body at all is allowed to carry no note.
	_, c2 := propose(t, rig, strings.Replace(goodProposal, "plr_h1", "plr_h2", -1), verifiedDana)
	if w := decide(t, rig, "approve", c2.CaptureID, ``, verifiedLead); w.Code != http.StatusOK {
		t.Errorf("an approval with no body: %d %s, want 200", w.Code, w.Body.String())
	}
	// Decided once: a second decision, of either kind, is a conflict; an unknown capture is a 404.
	for _, verb := range []string{"approve", "reject"} {
		if w := decide(t, rig, verb, c.CaptureID, `{"note":"again"}`, verifiedLead); w.Code != http.StatusConflict {
			t.Errorf("%s of a decided capture: %d, want 409", verb, w.Code)
		}
	}
	if w := decide(t, rig, "approve", "cf_nope", ``, verifiedLead); w.Code != http.StatusNotFound {
		t.Errorf("an unknown capture: %d, want 404", w.Code)
	}
}

// Deciding is refused, not recorded as unverified, when no provider checks who is asking.
func TestReviewCapture_IsRefusedWhenNoIdentityIsEnforced(t *testing.T) {
	rig := newCaptureRig(t)
	_, c := propose(t, rig, goodProposal, unverifiedBob)
	for _, verb := range []string{"approve", "reject"} {
		w := decide(t, rig, verb, c.CaptureID, `{"note":"x"}`, unverifiedBob)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "identity provider") {
			t.Errorf("%s with none enforcing: %d %s, want 403 saying an identity provider is needed", verb, w.Code, w.Body.String())
		}
	}
	nobody := identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key"}
	if w := decide(t, rig, "approve", c.CaptureID, ``, nobody); w.Code != http.StatusForbidden {
		t.Errorf("a service account acting for nobody: %d, want 403", w.Code)
	}
	if got, _ := rig.srv.store.Get(c.CaptureID); got.Status != audit.CaptureProposed {
		t.Errorf("a refused decision changed the capture: %+v", got)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 1 {
		t.Errorf("%d events, want only the proposal's", len(evs))
	}
}

// If the decision's event cannot be written the caller is told, loudly: the decision stands in the table and has no event.
func TestReviewCapture_AnEventThatCannotBeWrittenIsReportedNotHidden(t *testing.T) {
	rig := newCaptureRig(t)
	_, c := propose(t, rig, goodProposal, verifiedDana)
	rig.srv.recordEvent = func(context.Context, *audit.Event) error { return errors.New("disk full") }
	w := decide(t, rig, "approve", c.CaptureID, ``, verifiedLead)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "audit event") {
		t.Errorf("%d %s, want 500 saying the event was not recorded", w.Code, w.Body.String())
	}
}

// Only a proposal is decided. A capture born no_match or not_reproducible is a record, and deciding it is a conflict, with no event.
func TestReviewCapture_ARecordThatWasNeverAProposalCannotBeDecided(t *testing.T) {
	rig := newCaptureRig(t)
	noMatch := `{"entry_run_id":"plr_nm","status":"no_match","reason":"no catalog fault has this series"}`
	notRepro := `{"entry_run_id":"plr_nr","status":"not_reproducible","reason":"the host lost power"}`
	for name, body := range map[string]string{"no_match": noMatch, "not_reproducible": notRepro} {
		w, c := propose(t, rig, body, verifiedDana)
		if w.Code != http.StatusCreated || c.Status != name {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body.String())
		}
		before := len(captureEvents(t, rig.store))
		for _, verb := range []string{"approve", "reject"} {
			if w := decide(t, rig, verb, c.CaptureID, `{"note":"x"}`, verifiedLead); w.Code != http.StatusConflict {
				t.Errorf("%s of a %s capture: %d %s, want 409", verb, name, w.Code, w.Body.String())
			}
		}
		if got, _ := rig.srv.store.Get(c.CaptureID); got.Status != name || got.ReviewedBy != "" {
			t.Errorf("a refused decision changed a %s capture: %+v", name, got)
		}
		if after := len(captureEvents(t, rig.store)); after != before {
			t.Errorf("%s: %d event(s) left by refused decisions", name, after-before)
		}
	}
}

// A body larger than the cap is refused, and leaves no record and no event behind.
func TestProposeCapture_AnOversizedBodyIsRefusedAndLeavesNothing(t *testing.T) {
	rig := newCaptureRig(t)
	huge := strings.Replace(goodProposal, `"fidelity"`, `"x"`, 1)
	huge = huge[:len(huge)-1] + `,"fidelity":"` + strings.Repeat("a", maxCaptureBody+10) + `"}`
	w, _ := propose(t, rig, huge, verifiedDana)
	// The refusal must come from the size cap, before the body is parsed: the field's own length limit would refuse it too, later.
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid request body") {
		t.Errorf("an oversized body: %d %.120s, want 400 from the size cap (invalid request body)", w.Code, w.Body.String())
	}
	if l, _ := rig.srv.store.List(audit.CaptureQuery{}); len(l) != 0 {
		t.Errorf("%d record(s) left by an oversized body", len(l))
	}
	if evs := captureEvents(t, rig.store); len(evs) != 0 {
		t.Errorf("%d event(s) left by an oversized body", len(evs))
	}
}

// A limit that is not a number is ignored (the default applies), and one over the cap is clamped: a list never fails for it.
func TestListCaptures_ALimitThatIsNotUsableDoesNotFailTheList(t *testing.T) {
	rig := newCaptureRig(t)
	propose(t, rig, goodProposal, verifiedDana)
	for _, q := range []string{"limit=abc", "limit=-3", "limit=0", "limit=99999999"} {
		w := run(rig.srv.handleListCaptures, capReq(http.MethodGet, "/v1/captures?"+q, "", "", verifiedDana))
		var out []audit.CapturedFault
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		if w.Code != http.StatusOK || len(out) != 1 {
			t.Errorf("%s: %d, %d captures, want 200 and 1", q, w.Code, len(out))
		}
	}
}

// What a replay is judged by is fixed at the proposal; an approval may add to it, as the person's, and the event of the approval
// carries the whole list.
func TestReviewCapture_AnApprovalAddsCriteriaAsThePersonsAndTheEventCarriesThem(t *testing.T) {
	rig := newCaptureRig(t)
	_, c := propose(t, rig, goodProposal, verifiedDana)
	if len(c.Criteria) != 2 || c.Criteria[0].Source != audit.CriterionFromFault {
		t.Fatalf("the criteria sent with the proposal were not kept: %+v", c.Criteria)
	}
	// Source in the body is not believed: an added criterion is the person's.
	body := `{"note":"ok","criteria":[{"kind":"objective","source":"fault","text":"the recovery is within the rto of one hour"}]}`
	w := decide(t, rig, "approve", c.CaptureID, body, verifiedLead)
	var rec audit.CapturedFault
	_ = json.Unmarshal(w.Body.Bytes(), &rec)
	if w.Code != http.StatusOK || len(rec.Criteria) != 3 || rec.Criteria[2].Source != audit.CriterionFromPerson || rec.Criteria[2].Kind != audit.CriterionObjective ||
		rec.Criteria[0] != c.Criteria[0] || rec.Criteria[1] != c.Criteria[1] {
		t.Fatalf("approve: %d %+v", w.Code, rec.Criteria)
	}
	evs := captureEvents(t, rig.store)
	if len(evs) != 2 || len(evs[0].Criteria) != 2 || len(evs[1].Criteria) != 3 || evs[1].Criteria[2].Source != audit.CriterionFromPerson {
		t.Errorf("events = %+v: the proposal's event has its two, the approval's has the three", evs)
	}
}

func TestReviewCapture_CriteriaThatCannotBeAddedAreRefusedWithNothingChanged(t *testing.T) {
	rig := newCaptureRig(t)
	_, c := propose(t, rig, goodProposal, verifiedDana)
	for name, tc := range map[string]struct{ verb, body string }{
		"a rejection with criteria":  {"reject", `{"note":"no","criteria":[{"kind":"objective","text":"x"}]}`},
		"an unknown kind":            {"approve", `{"criteria":[{"kind":"weird","text":"x"}]}`},
		"no text":                    {"approve", `{"criteria":[{"kind":"objective","text":""}]}`},
		"a connection string in one": {"approve", `{"criteria":[{"kind":"state","text":"connect as postgres://app:s3cret@db1/orders"}]}`},
	} {
		if w := decide(t, rig, tc.verb, c.CaptureID, tc.body, verifiedLead); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400 (the caller's to fix, not a 500)", name, w.Code, w.Body.String())
		}
	}
	if got, _ := rig.srv.store.Get(c.CaptureID); got.Status != audit.CaptureProposed || len(got.Criteria) != 2 {
		t.Errorf("refused reviews changed the capture: %+v", got)
	}
	if evs := captureEvents(t, rig.store); len(evs) != 1 {
		t.Errorf("%d events, want only the proposal's", len(evs))
	}
}

func TestProposeCapture_AProposalNeedsSomethingToBeJudgedBy(t *testing.T) {
	rig := newCaptureRig(t)
	none := strings.Replace(goodProposal, `"criteria":[{"kind":"diagnosis","source":"fault","text":"the diagnosis names the category dropped_table"},{"kind":"state","source":"fault","text":"the recovery check passes"}],`, ``, 1)
	if w, _ := propose(t, rig, none, verifiedDana); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "criteria") {
		t.Errorf("a proposal with no criteria: %d %s, want 400 about criteria", w.Code, w.Body.String())
	}
	if evs := captureEvents(t, rig.store); len(evs) != 0 {
		t.Errorf("%d event(s) left by a refused proposal", len(evs))
	}
}

func TestListCaptures_FiltersAndReturnsAnEmptyListNotNull(t *testing.T) {
	rig := newCaptureRig(t)
	w := run(rig.srv.handleListCaptures, capReq(http.MethodGet, "/v1/captures", "", "", verifiedDana))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Errorf("an empty list: %d %q, want 200 and []", w.Code, w.Body.String())
	}
	propose(t, rig, goodProposal, verifiedDana)
	propose(t, rig, strings.Replace(strings.Replace(goodProposal, "plr_h1", "plr_h2", -1), "db-pitr-dropped-table", "db-other", 1), verifiedDana)
	list := func(q string) []audit.CapturedFault {
		w := run(rig.srv.handleListCaptures, capReq(http.MethodGet, "/v1/captures?"+q, "", "", verifiedDana))
		var out []audit.CapturedFault
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return out
	}
	if all := list(""); len(all) != 2 {
		t.Errorf("all: %d, want 2", len(all))
	} else {
		for _, c := range all {
			if len(c.Criteria) != 2 || c.Criteria[0].Kind != audit.CriterionDiagnosis || c.Criteria[1].Kind != audit.CriterionState {
				t.Errorf("%s: a list must carry what a capture is judged by, in order: %+v", c.CaptureID, c.Criteria)
			}
		}
	}
	if l := list("based_on=db-other"); len(l) != 1 || l[0].EntryRunID != "plr_h2" {
		t.Errorf("based_on filter: %+v", l)
	}
	if n := len(list("status=approved")); n != 0 {
		t.Errorf("status filter: %d, want 0", n)
	}
	if w := run(rig.srv.handleGetCapture, capReq(http.MethodGet, "/x", "", "cf_nope", verifiedDana)); w.Code != http.StatusNotFound {
		t.Errorf("an unknown capture: %d, want 404", w.Code)
	}
}
