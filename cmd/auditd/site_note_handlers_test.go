package main

import (
	"bytes"
	"context"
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
	ps, err := audit.NewPlaybookStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	// The series the notes in these tests name exist, so a note on them draws no warning.
	for _, series := range []string{"pbs_connection_remediate", "pbs_connection_triage", "pbs_x", "pbs_other"} {
		pb := &audit.Playbook{Name: series, SeriesID: series, Version: "1.0", Source: "system", IsSystem: true, IsActive: true,
			ExecutionMode: "agent", ProblemClass: "test"}
		if err := ps.Create(context.Background(), pb); err != nil {
			t.Fatalf("seed %s: %v", series, err)
		}
	}
	return &siteNoteServer{store: ns, authorizer: authz.NewAuthorizer(authz.DefaultAuditdPermissions, enforcing), auditStore: store, playbooks: ps}
}

// noteChanges reads the site_note events recorded so far, oldest first.
func noteChanges(t *testing.T, s *siteNoteServer) []*audit.SiteNoteChange {
	t.Helper()
	evs, err := s.auditStore.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeSiteNote, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	var out []*audit.SiteNoteChange
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].SiteNoteChange == nil {
			t.Fatalf("a site_note event without its payload: %+v", evs[i])
		}
		out = append(out, evs[i].SiteNoteChange)
	}
	return out
}

// who is a caller: the operator behind the gateway's service key, as in production.
func who(id string, roles ...string) identity.ResolvedPrincipal {
	return identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key", OperatorID: id, OperatorRoles: roles}
}

var (
	alice  = who("alice@example.com", "dba", "dba_lead") // may confirm
	oncall = who("oncall@example.com", "sre", "oncall")  // may not
	root   = who("root@example.com", "admin")            // may redact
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

// A note on a series nothing belongs to is recorded, with a warning: knowledge can be written
// ahead of a playbook, but a typo would otherwise record fine and reach nothing.
func TestSiteNoteHandlers_WarnsOnASeriesThatDoesNotExist(t *testing.T) {
	s := noteServer(t, true)
	create := func(series string) (int, map[string]any) {
		t.Helper()
		w := noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"`+series+`","text":"a thing"}`, alice)
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return w.Code, out
	}
	warnings := func(out map[string]any) []string {
		var ws []string
		if raw, ok := out["warnings"].([]any); ok {
			for _, w := range raw {
				ws = append(ws, w.(string))
			}
		}
		return ws
	}

	code, out := create("pbs_connection_remediate")
	if code != http.StatusCreated || warnings(out) != nil || out["note_id"] == nil {
		t.Errorf("a series that exists: %d %v, want a recorded note and no warnings key", code, out)
	}

	code, out = create("pbs_connection_remediat") // a typo
	ws := warnings(out)
	if code != http.StatusCreated || out["note_id"] == nil {
		t.Fatalf("a warning must not stop the note being recorded: %d %v", code, out)
	}
	if len(ws) != 1 || !strings.Contains(ws[0], `no playbook series "pbs_connection_remediat" exists`) || !strings.Contains(ws[0], "Did you mean pbs_connection_remediate") {
		t.Errorf("typo warning = %q, want it to name the series and suggest the close one", ws)
	}

	// A forgotten suffix finds every series the name is a prefix of.
	_, out = create("pbs_connection")
	if ws = warnings(out); len(ws) != 1 || !strings.Contains(ws[0], "pbs_connection_remediate") || !strings.Contains(ws[0], "pbs_connection_triage") {
		t.Errorf("forgotten-suffix warning = %q, want both pbs_connection_ series suggested", ws)
	}

	// Nothing close: say it reaches nothing, and do not invent a suggestion.
	_, out = create("zz_something_else_entirely")
	if ws = warnings(out); len(ws) != 1 || strings.Contains(ws[0], "Did you mean") || !strings.Contains(ws[0], "reaches nothing") {
		t.Errorf("no-match warning = %q, want a warning with no suggestion", ws)
	}
}

// With no playbook store to ask, no warning is made up.
func TestSiteNoteHandlers_NoPlaybookStoreMeansNoWarning(t *testing.T) {
	s := noteServer(t, true)
	s.playbooks = nil
	w := noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_nonexistent","text":"a thing"}`, alice)
	if w.Code != http.StatusCreated || strings.Contains(w.Body.String(), "warnings") {
		t.Errorf("%d %s, want a recorded note and no warnings", w.Code, w.Body)
	}
}

func TestClosestSeries(t *testing.T) {
	names := []string{"pbs_connection_remediate", "pbs_connection_triage", "pbs_slow_query_triage", "pbs_vacuum_triage"}
	cases := []struct {
		series string
		n      int
		want   []string
	}{
		{"pbs_connection_remediat", 3, []string{"pbs_connection_remediate"}},
		{"pbs_vaccum_triage", 3, []string{"pbs_vacuum_triage"}},
		{"pbs_connection", 3, []string{"pbs_connection_triage", "pbs_connection_remediate"}}, // fewer characters to add comes first
		{"pbs_connection", 1, []string{"pbs_connection_triage"}},                             // limited to the nearest
		{"nothing_alike_at_all", 3, nil},
		{"", 3, nil},
	}
	for _, c := range cases {
		got := closestSeries(c.series, names, c.n)
		if strings.Join(got, ",") != strings.Join(c.want, ",") {
			t.Errorf("closestSeries(%q, %d) = %v, want %v", c.series, c.n, got, c.want)
		}
	}
	for _, c := range []struct {
		a, b string
		want int
	}{{"", "", 0}, {"abc", "abc", 0}, {"abc", "abd", 1}, {"abc", "", 3}, {"kitten", "sitting", 3}, {"flaw", "lawn", 2}} {
		if got := editDistance(c.a, c.b); got != c.want {
			t.Errorf("editDistance(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// Every change leaves a site_note event: who, what happened, the note's status after, and a
// digest of the content: never the text, so a later redaction cannot break the chain.
func TestSiteNoteHandlers_EveryChangeIsAuditedWithoutTheText(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, oncall))
	noteCall(t, s.handleConfirm, "POST", "/x", "", alice, "noteID", created.NoteID)
	noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_draft1"}`, alice, "noteID", created.NoteID)
	noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"loader decommissioned"}`, alice, "noteID", created.NoteID)

	got := noteChanges(t, s)
	type want struct{ kind, status, by, reason, playbook string }
	wants := []want{
		{audit.NoteChangeRecorded, audit.NoteProposed, "oncall@example.com", "", ""},
		{audit.NoteChangeConfirmed, audit.NoteConfirmed, "alice@example.com", "", ""},
		{audit.NoteChangeUsed, audit.NoteConfirmed, "alice@example.com", "", "pb_draft1"},
		{audit.NoteChangeRetired, audit.NoteRetired, "alice@example.com", "loader decommissioned", ""},
	}
	if len(got) != len(wants) {
		t.Fatalf("%d site_note events, want %d: %+v", len(got), len(wants), got)
	}
	digest := audit.DigestSiteNoteContent(created.Text, created.AppliesTo)
	for i, w := range wants {
		c := got[i]
		if c.Kind != w.kind || c.Status != w.status || c.By != w.by || c.Reason != w.reason || c.PlaybookID != w.playbook {
			t.Errorf("event %d = %+v, want %+v", i, c, w)
		}
		if c.NoteID != created.NoteID || c.SeriesID != "pbs_connection_remediate" || c.Source != audit.NotePreRegistered {
			t.Errorf("event %d identifies the wrong note: %+v", i, c)
		}
		if c.ContentDigest != digest {
			t.Errorf("event %d digest = %q, want %q", i, c.ContentDigest, digest)
		}
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "ldgr_sync") || strings.Contains(string(raw), "ledger-db") {
		t.Errorf("the note's words are in the audit events: %s", raw)
	}
}

// A note is a person's word. The gateway's own service account, acting for an X-User that matched
// no user (a typo in the operator, say), is not a person: the note would carry the name of a machine
// as the one who said it. Each act that has to be a person's is refused, and nothing is stored or
// audited. The gateway's own "used" call is not one of them.
func TestSiteNoteHandlers_AServiceAccountActingForNobodyIsNotAnAuthor(t *testing.T) {
	s := noteServer(t, true)
	existing := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))
	before := len(noteChanges(t, s))
	nobody := identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key"} // no OperatorID: X-User matched nobody

	for name, w := range map[string]*httptest.ResponseRecorder{
		"create":  noteCall(t, s.handleCreate, "POST", "/x", protectLoader, nobody),
		"confirm": noteCall(t, s.handleConfirm, "POST", "/x", "", nobody, "noteID", existing.NoteID),
		"retire":  noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"r"}`, nobody, "noteID", existing.NoteID),
		"redact":  noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"r"}`, nobody, "noteID", existing.NoteID),
	} {
		// confirm and redact are refused for their role first when the caller has none; the
		// requirement that matters is that none of them goes through.
		if w.Code == http.StatusOK || w.Code == http.StatusCreated {
			t.Errorf("%s as a service account acting for nobody: %d %q, want a refusal", name, w.Code, w.Body)
		}
	}
	// Create is the one with no role in the way: it must be refused for the author, with the reason.
	w := noteCall(t, s.handleCreate, "POST", "/x", protectLoader, nobody)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "a note needs a named person") || !strings.Contains(w.Body.String(), `"gateway"`) {
		t.Errorf("create: %d %q, want 400 saying a note needs a named person and naming the service account", w.Code, w.Body)
	}
	if all, _ := s.store.List(context.Background(), audit.SiteNoteQuery{}); len(all) != 1 {
		t.Errorf("%d notes stored, want only the one written by alice", len(all))
	}
	if after := len(noteChanges(t, s)); after != before {
		t.Errorf("%d audit event(s) recorded by refused requests", after-before)
	}

	// The role check passes for an admin-held service account, so the person requirement is what stops it.
	admin := identity.ResolvedPrincipal{Service: "gateway", AuthMethod: "api_key", Roles: []string{"admin"}}
	if w := noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"r"}`, admin, "noteID", existing.NoteID); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "named person") {
		t.Errorf("retire as an admin service account acting for nobody: %d %q, want 400 about a named person", w.Code, w.Body)
	}
	// Recording a use is the gateway's own act.
	if w := noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_1"}`, nobody, "noteID", existing.NoteID); w.Code != http.StatusNoContent {
		t.Errorf("record use as the gateway: %d %q, want 204", w.Code, w.Body)
	}
}

// A refused or invalid request changes nothing and so records nothing.
func TestSiteNoteHandlers_RefusalsLeaveNoEvent(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, oncall))
	before := len(noteChanges(t, s))
	noteCall(t, s.handleConfirm, "POST", "/x", "", oncall, "noteID", created.NoteID)               // 403
	noteCall(t, s.handleRetire, "POST", "/x", `{}`, alice, "noteID", created.NoteID)               // 400
	noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_x"}`, alice)                      // 400
	noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"p"}`, alice, "noteID", "note_x") // 404
	noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"r"}`, alice, "noteID", created.NoteID)   // 403
	if after := len(noteChanges(t, s)); after != before {
		t.Errorf("%d event(s) recorded by refused requests", after-before)
	}
}

func TestSiteNoteHandlers_RedactIsAdminOnlyAndKeepsTheDigest(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))

	if w := noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"a password was pasted"}`, alice, "noteID", created.NoteID); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "admin") {
		t.Errorf("redact by a dba_lead: %d %q, want 403 naming the admin role: it is not the confirming role's to do", w.Code, w.Body)
	}
	if w := noteCall(t, s.handleRedact, "POST", "/x", `{}`, root, "noteID", created.NoteID); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "reason") {
		t.Errorf("redact without a reason: %d %q, want 400 naming the reason", w.Code, w.Body)
	}
	w := noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"a password was pasted"}`, root, "noteID", created.NoteID)
	if w.Code != http.StatusOK {
		t.Fatalf("redact by an admin: %d %s", w.Code, w.Body)
	}
	n := decodeNote(t, w)
	if n.Text != "[redacted]" || n.Status != audit.NoteRetired || n.RedactedBy != "root@example.com" || n.RedactedAt.IsZero() {
		t.Errorf("after redact: %+v", n)
	}
	changes := noteChanges(t, s)
	last := changes[len(changes)-1]
	if last.Kind != audit.NoteChangeRedacted || last.Status != audit.NoteRetired || last.By != "root@example.com" ||
		last.ContentDigest != audit.DigestSiteNoteContent(created.Text, created.AppliesTo) {
		t.Errorf("redaction event = %+v, want one carrying the digest of the content that was removed", last)
	}
	if w := noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"again"}`, root, "noteID", created.NoteID); w.Code != http.StatusConflict {
		t.Errorf("redacting twice: %d, want 409", w.Code)
	}
	if w := noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"r"}`, root, "noteID", "note_missing"); w.Code != http.StatusNotFound {
		t.Errorf("redacting a missing note: %d, want 404", w.Code)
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
	// Redacting is the admin's alone: a dba_lead may confirm what the system will do, not
	// remove what it was told.
	const redact = "POST /v1/fleet/site-notes/{noteID}/redact"
	if err := a.Authorize(redact, alice); err == nil {
		t.Errorf("%s: a dba_lead was allowed, want admin only", redact)
	}
	if err := a.Authorize(redact, root); err != nil {
		t.Errorf("%s: an admin was refused: %v", redact, err)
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

// The change stands when its audit event cannot be written, as it does for an activation: the
// failure is logged loudly, and the caller is not told nothing happened.
func TestSiteNoteHandlers_ChangeStandsWhenTheAuditEventCannotBeWritten(t *testing.T) {
	s := noteServer(t, true)
	dead, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "dead.db")})
	if err != nil {
		t.Fatal(err)
	}
	dead.Close()
	s.auditStore = dead

	w := noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice)
	if w.Code != http.StatusCreated {
		t.Fatalf("create with a dead audit store: %d %s, want the note recorded", w.Code, w.Body)
	}
	n := decodeNote(t, w)
	if got, err := s.store.Get(context.Background(), n.NoteID); err != nil || got.Status != audit.NoteConfirmed {
		t.Errorf("the note was not stored: %+v %v", got, err)
	}
	// In this order, on one note: redacting also retires, and retiring a retired note is refused,
	// so the reverse order would fail (a map here made it fail about half the time).
	for _, h := range []struct {
		name string
		fn   http.HandlerFunc
		body string
	}{
		{"retire", s.handleRetire, `{"reason":"gone"}`},
		{"redact", s.handleRedact, `{"reason":"r"}`},
	} {
		if w := noteCall(t, h.fn, "POST", "/x", h.body, root, "noteID", n.NoteID); w.Code != http.StatusOK {
			t.Errorf("%s with a dead audit store: %d %s, want it to stand", h.name, w.Code, w.Body)
		}
	}
}

// With no audit store configured nothing is recorded and nothing breaks.
func TestSiteNoteHandlers_NoAuditStoreOrAuthorizerStillWorks(t *testing.T) {
	s := noteServer(t, true)
	s.auditStore = nil
	s.authorizer = nil // no authorizer: everyone may confirm, as with authorization not enforcing
	w := noteCall(t, s.handleCreate, "POST", "/x", protectLoader, oncall)
	if w.Code != http.StatusCreated || decodeNote(t, w).Status != audit.NoteConfirmed {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	id := decodeNote(t, w).NoteID
	if w := noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"r"}`, oncall, "noteID", id); w.Code != http.StatusOK {
		t.Errorf("redact with no authorizer: %d %s", w.Code, w.Body)
	}
}

// A failure of the database is the service's, not the caller's: 500, and not the SQL error.
func TestSiteNoteHandlers_DatabaseFailureIsA500WithoutLeakingTheError(t *testing.T) {
	s := noteServer(t, true)
	created := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))
	s.auditStore.Close() // the same database underneath the note store

	cases := map[string]*httptest.ResponseRecorder{
		"create":  noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice),
		"list":    noteCall(t, s.handleList, "GET", "/x?series_id=pbs_x", "", alice),
		"get":     noteCall(t, s.handleGet, "GET", "/x", "", alice, "noteID", created.NoteID),
		"confirm": noteCall(t, s.handleConfirm, "POST", "/x", "", alice, "noteID", created.NoteID),
		"retire":  noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"r"}`, alice, "noteID", created.NoteID),
		"redact":  noteCall(t, s.handleRedact, "POST", "/x", `{"reason":"r"}`, root, "noteID", created.NoteID),
		"use":     noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_1"}`, alice, "noteID", created.NoteID),
	}
	for name, w := range cases {
		if w.Code != http.StatusInternalServerError {
			t.Errorf("%s: %d %q, want 500", name, w.Code, w.Body)
		}
		if body := strings.ToLower(w.Body.String()); strings.Contains(body, "sql") || strings.Contains(body, "closed") {
			t.Errorf("%s: the database error reached the caller: %q", name, w.Body)
		}
	}
}

func TestSiteNoteHandlers_BadBodiesAreTheCallersToFix(t *testing.T) {
	s := noteServer(t, true)
	n := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))
	for name, w := range map[string]*httptest.ResponseRecorder{
		"retire, not json": noteCall(t, s.handleRetire, "POST", "/x", `{`, alice, "noteID", n.NoteID),
		"redact, not json": noteCall(t, s.handleRedact, "POST", "/x", `nope`, root, "noteID", n.NoteID),
		"use, not json":    noteCall(t, s.handleRecordUse, "POST", "/x", `[`, alice, "noteID", n.NoteID),
	} {
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %q, want 400", name, w.Code, w.Body)
		}
	}
}

// "What was this version told": list with used_by returns the notes a draft was built with,
// whatever their status is now, and nothing for a draft built with none.
func TestSiteNoteHandlers_ListUsedBy(t *testing.T) {
	s := noteServer(t, true)
	a := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", protectLoader, alice))
	b := decodeNote(t, noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_connection_remediate","text":"second"}`, alice))
	for _, n := range []audit.SiteNote{a, b} {
		noteCall(t, s.handleRecordUse, "POST", "/x", `{"playbook_id":"pb_draft1"}`, alice, "noteID", n.NoteID)
	}
	noteCall(t, s.handleRetire, "POST", "/x", `{"reason":"gone"}`, alice, "noteID", a.NoteID)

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
	got := list("used_by=pb_draft1")
	if len(got) != 2 || got[0].NoteID != a.NoteID || got[0].Status != audit.NoteRetired || got[1].NoteID != b.NoteID {
		t.Errorf("used_by = %+v, want both notes, the retired one still listed with its status now", got)
	}
	if got := list("used_by=pb_never"); got == nil || len(got) != 0 {
		t.Errorf("used_by of a draft built with none = %v, want an empty list (not null)", got)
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
