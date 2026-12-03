package main

import (
	"bytes"
	"encoding/json"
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

// noteServer builds a site note server. enforcing=true makes dba_lead mean
// something; with it off every caller may confirm, as for every role-gated action.
func noteServer(t *testing.T, enforcing bool) *siteNoteServer {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	ns, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return &siteNoteServer{store: ns, authorizer: authz.NewAuthorizer(authz.DefaultAuditdPermissions, enforcing)}
}

// who is a caller: the operator behind the gateway's service key, as in production.
func who(id string, roles ...string) identity.ResolvedPrincipal {
	return identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key", OperatorID: id, OperatorRoles: roles}
}

var (
	alice  = who("alice@example.com", "dba", "dba_lead") // may confirm
	oncall = who("oncall@example.com", "sre", "oncall")  // may not
)

func noteCall(t *testing.T, h http.HandlerFunc, method, target, body string, p identity.ResolvedPrincipal, pathValues ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, bytes.NewReader([]byte(body)))
	for i := 0; i+1 < len(pathValues); i += 2 {
		req.SetPathValue(pathValues[i], pathValues[i+1])
	}
	req = req.WithContext(authz.WithPrincipal(req.Context(), p))
	w := httptest.NewRecorder()
	h(w, req)
	return w
}

func decodeNote(t *testing.T, w *httptest.ResponseRecorder) audit.SiteNote {
	t.Helper()
	var n audit.SiteNote
	if err := json.Unmarshal(w.Body.Bytes(), &n); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return n
}

const protectLoader = `{"series_id":"pbs_connection_remediate","text":"ldgr_sync is the nightly ledger loader; never terminate its sessions","applies_to":"ledger-db, nightly 01:00-03:00"}`

// A pre-registered note is born confirmed when its author may confirm, and
// proposed when not: the note changes what the system will do, so it takes standing.
func TestSiteNoteHandlers_BornConfirmedOnlyForTheConfirmingRole(t *testing.T) {
	s := noteServer(t, true)

	w := noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create by a dba_lead: %d %s", w.Code, w.Body)
	}
	if n := decodeNote(t, w); n.Status != audit.NoteConfirmed || n.CreatedBy != "alice@example.com" || n.Source != audit.NotePreRegistered {
		t.Errorf("a dba_lead's note = %+v, want confirmed, by alice, pre-registered", n)
	}

	w = noteCall(t, s.handleCreate, "POST", "/x", protectLoader, oncall)
	if w.Code != http.StatusCreated {
		t.Fatalf("create by an on-call: %d %s", w.Code, w.Body)
	}
	if n := decodeNote(t, w); n.Status != audit.NoteProposed || n.ConfirmedBy != "" {
		t.Errorf("an on-call's note = %+v, want proposed and unconfirmed", n)
	}
}

// A gate flag is a proposal whoever raises it, even the person who could confirm.
func TestSiteNoteHandlers_GateFlagIsAlwaysProposed(t *testing.T) {
	s := noteServer(t, true)
	body := `{"series_id":"pbs_x","text":"this was the ETL, don't kill it","source":"gate-flag","run_id":"plr_abc"}`
	w := noteCall(t, s.handleCreate, "POST", "/x", body, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("flag: %d %s", w.Code, w.Body)
	}
	if n := decodeNote(t, w); n.Status != audit.NoteProposed || n.RunID != "plr_abc" {
		t.Errorf("a gate flag by a dba_lead = %+v, want proposed and linked to plr_abc", n)
	}
	// ...and it names the run, or it is refused.
	w = noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_x","text":"t","source":"gate-flag"}`, oncall)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "run_id") {
		t.Errorf("flag without a run: %d %q, want 400 naming run_id", w.Code, w.Body)
	}
}

func TestSiteNoteHandlers_ConfirmTakesTheConfirmingRole(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, oncall))

	w := noteCall(t, s.handleConfirm, "POST", "/x", "", oncall, "noteID", created.NoteID)
	if w.Code != http.StatusForbidden {
		t.Errorf("confirm by an on-call: %d, want 403", w.Code)
	}
	w = noteCall(t, s.handleConfirm, "POST", "/x", "", alice, "noteID", created.NoteID)
	if w.Code != http.StatusOK {
		t.Fatalf("confirm by a dba_lead: %d %s", w.Code, w.Body)
	}
	if n := decodeNote(t, w); n.Status != audit.NoteConfirmed || n.ConfirmedBy != "alice@example.com" || n.CreatedBy != "oncall@example.com" {
		t.Errorf("after confirm: %+v, want confirmed by alice, written by the on-call", n)
	}
	if w = noteCall(t, s.handleConfirm, "POST", "/x", "", alice, "noteID", created.NoteID); w.Code != http.StatusConflict {
		t.Errorf("confirming twice: %d, want 409", w.Code)
	}
	if w = noteCall(t, s.handleConfirm, "POST", "/x", "", alice, "noteID", "note_missing"); w.Code != http.StatusNotFound {
		t.Errorf("confirming a missing note: %d, want 404", w.Code)
	}
}

func TestSiteNoteHandlers_RetireTakesTheRoleAndAReason(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))

	if w := noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"gone"}`, oncall, "noteID", created.NoteID); w.Code != http.StatusForbidden {
		t.Errorf("retire by an on-call: %d, want 403", w.Code)
	}
	if w := noteCall(t, s.handleRetire, "POST", "/x", `{}`, alice, "noteID", created.NoteID); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "reason") {
		t.Errorf("retire without a reason: %d %q, want 400 naming the reason", w.Code, w.Body)
	}
	w := noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"loader decommissioned"}`, alice, "noteID", created.NoteID)
	if w.Code != http.StatusOK {
		t.Fatalf("retire: %d %s", w.Code, w.Body)
	}
	if n := decodeNote(t, w); n.Status != audit.NoteRetired || n.RetiredReason != "loader decommissioned" || n.RetiredBy != "alice@example.com" {
		t.Errorf("after retire: %+v", n)
	}
	if w = noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"again"}`, alice, "noteID", created.NoteID); w.Code != http.StatusConflict {
		t.Errorf("retiring twice: %d, want 409", w.Code)
	}
}

// The route table says the same as the handlers: confirm and retire take dba_lead,
// writing and reading a note take any authenticated caller.
func TestSiteNoteRoutes_AuthzTable(t *testing.T) {
	a := authz.NewAuthorizer(authz.DefaultAuditdPermissions, true)
	for _, route := range []string{"POST /v1/fleet/site-notes/{noteID}/confirm", "POST /v1/fleet/site-notes/{noteID}/retire"} {
		if err := a.Authorize(route, oncall); err == nil {
			t.Errorf("%s: an on-call was allowed, want it to take dba_lead", route)
		}
		if err := a.Authorize(route, alice); err != nil {
			t.Errorf("%s: a dba_lead was refused: %v", route, err)
		}
	}
	for _, route := range []string{"POST /v1/fleet/site-notes", "GET /v1/fleet/site-notes", "GET /v1/fleet/site-notes/{noteID}"} {
		if err := a.Authorize(route, oncall); err != nil {
			t.Errorf("%s: an authenticated on-call was refused: %v", route, err)
		}
		if err := a.Authorize(route, identity.ResolvedPrincipal{AuthMethod: "header"}); err == nil {
			t.Errorf("%s: an anonymous caller was allowed", route)
		}
	}
}

// With authorization not enforcing nobody carries roles, and everyone may confirm.
func TestSiteNoteHandlers_NotEnforcingEveryoneMayConfirm(t *testing.T) {
	s := noteServer(t, false)
	w := noteCall(t, s.handleCreate, "POST", "/x", protectLoader, who("anyone@example.com"))
	if n := decodeNote(t, w); n.Status != audit.NoteConfirmed {
		t.Errorf("not enforcing: note = %+v, want confirmed", n)
	}
}

// With no verified identity the X-User header names the author; with neither
// there is nobody to name and the note is refused.
func TestSiteNoteHandlers_AuthorFromHeaderOrRefused(t *testing.T) {
	s := noteServer(t, false)
	req := httptest.NewRequest("POST", "/x", strings.NewReader(protectLoader))
	req.Header.Set("X-User", "carol@example.com")
	w := httptest.NewRecorder()
	s.handleCreate(w, req)
	if w.Code != http.StatusCreated || decodeNote(t, w).CreatedBy != "carol@example.com" {
		t.Errorf("author from X-User: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	s.handleCreate(w, httptest.NewRequest("POST", "/x", strings.NewReader(protectLoader)))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "anonymous") {
		t.Errorf("no author: %d %q, want 400 about anonymous notes", w.Code, w.Body)
	}
}

func TestSiteNoteHandlers_DatesAndValidation(t *testing.T) {
	s := noteServer(t, true)
	future := time.Now().AddDate(0, 1, 0).Format("2006-01-02")

	w := noteCall(t, s.handleCreate, "POST", "/x",
		`{"series_id":"pbs_x","text":"t","valid_until":"`+future+`","review_by":"2026-12-31"}`, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("with dates: %d %s", w.Code, w.Body)
	}
	n := decodeNote(t, w)
	if n.ValidUntil.Format("2006-01-02 15:04:05") != future+" 23:59:59" {
		t.Errorf("a bare valid_until date means the end of that day, got %v", n.ValidUntil)
	}
	if n.ReviewBy.Format("2006-01-02 15:04:05") != "2026-12-31 00:00:00" {
		t.Errorf("a bare review_by date means the start of that day, got %v", n.ReviewBy)
	}

	cases := []struct{ name, body, want string }{
		{"valid_until already past", `{"series_id":"pbs_x","text":"t","valid_until":"2020-01-01"}`, "already past"},
		{"bad date", `{"series_id":"pbs_x","text":"t","review_by":"next tuesday"}`, "review_by"},
		{"no series", `{"text":"t"}`, "series_id"},
		{"no text", `{"series_id":"pbs_x"}`, "text is required"},
		{"not json", `{`, "invalid JSON"},
	}
	for _, c := range cases {
		w := noteCall(t, s.handleCreate, "POST", "/x", c.body, alice)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("%s: %d %q, want 400 containing %q", c.name, w.Code, w.Body, c.want)
		}
	}
}

func TestSiteNoteHandlers_ListFiltersAndEligible(t *testing.T) {
	s := noteServer(t, true)
	live := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))
	noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_other","text":"elsewhere"}`, alice)
	proposed := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_connection_remediate","text":"unconfirmed"}`, oncall))

	list := func(query string) []audit.SiteNote {
		t.Helper()
		w := noteCall(t, s.handleList, "GET", "/x?"+query, "", alice)
		if w.Code != http.StatusOK {
			t.Fatalf("list %s: %d %s", query, w.Code, w.Body)
		}
		var out []audit.SiteNote
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := list("series_id=pbs_connection_remediate"); len(got) != 2 {
		t.Errorf("series filter: %d notes, want 2 (confirmed and proposed)", len(got))
	}
	if got := list("series_id=pbs_connection_remediate&status=proposed"); len(got) != 1 || got[0].NoteID != proposed.NoteID {
		t.Errorf("status filter: %+v, want only the proposed note", got)
	}
	if got := list("series_id=pbs_connection_remediate&eligible=true"); len(got) != 1 || got[0].NoteID != live.NoteID {
		t.Errorf("eligible: %+v, want only the confirmed, unexpired note", got)
	}
	if got := list("series_id=pbs_nothing"); got == nil || len(got) != 0 {
		t.Errorf("no match: %v, want an empty list (not null)", got)
	}
	w := noteCall(t, s.handleList, "GET", "/x?eligible=true", "", alice)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "series_id") {
		t.Errorf("eligible without a series: %d %q, want 400", w.Code, w.Body)
	}
}

// The note and the drafts built with it, in one read.
func TestSiteNoteHandlers_GetAndRecordUse(t *testing.T) {
	s := noteServer(t, true)
	n := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))

	w := noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_draft1"}`, alice, "noteID", n.NoteID)
	if w.Code != http.StatusNoContent {
		t.Fatalf("record use: %d %s", w.Code, w.Body)
	}
	if w = noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":""}`, alice, "noteID", n.NoteID); w.Code != http.StatusBadRequest {
		t.Errorf("record use without a playbook: %d, want 400", w.Code)
	}
	if w = noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_x"}`, alice, "noteID", "note_missing"); w.Code != http.StatusNotFound {
		t.Errorf("record use on a missing note: %d, want 404", w.Code)
	}

	w = noteCall(t, s.handleGet, "GET", "/x", "", alice, "noteID", n.NoteID)
	if w.Code != http.StatusOK {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	var detail struct {
		audit.SiteNote
		Uses []audit.SiteNoteUse `json:"uses"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.NoteID != n.NoteID || len(detail.Uses) != 1 || detail.Uses[0].PlaybookID != "pb_draft1" {
		t.Errorf("get = %+v, want the note with one use, pb_draft1", detail)
	}
	if w = noteCall(t, s.handleGet, "GET", "/x", "", alice, "noteID", "note_missing"); w.Code != http.StatusNotFound {
		t.Errorf("get a missing note: %d, want 404", w.Code)
	}
}
