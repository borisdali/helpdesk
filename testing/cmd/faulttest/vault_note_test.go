package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// notesGateway is a small stateful stand-in for the gateway's site note routes and the two
// playbook lookups the commands make. It applies the rules the real one does where the
// commands depend on them: a pre-registered note is born confirmed only for a dba_lead, a gate
// flag never is, and confirm and retire refuse anyone else.
type notesGateway struct {
	t         *testing.T
	srv       *httptest.Server
	leads     map[string]bool // operators holding dba_lead
	notes     []audit.SiteNote
	uses      map[string][]audit.SiteNoteUse
	versions  map[string][]playbookRef // by series
	runs      map[string]string        // run ID -> series
	origins   map[string]string        // run ID -> the origin of its incident (absent: the incident is not found)
	detailBad bool                     // GET one note fails
	// versionsBad makes the playbook versions lookup fail, as opposed to finding none.
	versionsBad    bool
	createWarnings []string // what a create says besides recording the note
	requests       []string // "METHOD path?query"
	bodies         []string
	users          []string
}

func newNotesGateway(t *testing.T) *notesGateway {
	t.Helper()
	g := &notesGateway{
		t:        t,
		leads:    map[string]bool{"alice@example.com": true},
		uses:     map[string][]audit.SiteNoteUse{},
		versions: map[string][]playbookRef{},
		runs:     map[string]string{},
		origins:  map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/incidents/{id}", func(w http.ResponseWriter, r *http.Request) {
		origin, ok := g.origins[r.PathValue("id")]
		if !ok {
			http.Error(w, "incident not found", http.StatusNotFound)
			return
		}
		g.reply(w, http.StatusOK, map[string]any{"incident_id": r.PathValue("id"), "incident_record": map[string]string{"origin": origin}})
	})
	mux.HandleFunc("POST /api/v1/fleet/site-notes", g.create)
	mux.HandleFunc("GET /api/v1/fleet/site-notes", g.list)
	mux.HandleFunc("GET /api/v1/fleet/site-notes/{id}", g.get)
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{id}/confirm", g.confirm)
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{id}/retire", g.retire)
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{id}/redact", g.redact)
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		series, ok := g.runs[r.PathValue("id")]
		if !ok {
			http.Error(w, "run not found", http.StatusNotFound)
			return
		}
		g.reply(w, http.StatusOK, map[string]string{"series_id": series})
	})
	mux.HandleFunc("GET /api/v1/fleet/playbooks", func(w http.ResponseWriter, r *http.Request) {
		if g.versionsBad {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		g.reply(w, http.StatusOK, map[string]any{"playbooks": g.versions[r.URL.Query().Get("series_id")]})
	})
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(bytes.Buffer)
		body.ReadFrom(r.Body) //nolint:errcheck
		r.Body = nopCloser{bytes.NewReader(body.Bytes())}
		q := ""
		if r.URL.RawQuery != "" {
			q = "?" + r.URL.RawQuery
		}
		g.requests = append(g.requests, r.Method+" "+r.URL.Path+q)
		g.bodies = append(g.bodies, body.String())
		g.users = append(g.users, r.Header.Get("X-User"))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(g.srv.Close)
	return g
}

type nopCloser struct{ *bytes.Reader }

func (nopCloser) Close() error { return nil }

func (g *notesGateway) reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v) //nolint:errcheck
}

func (g *notesGateway) find(id string) *audit.SiteNote {
	for i := range g.notes {
		if g.notes[i].NoteID == id {
			return &g.notes[i]
		}
	}
	return nil
}

func (g *notesGateway) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SeriesID, Text, AppliesTo, Source, RunID, ValidUntil, ReviewBy string
	}
	var raw map[string]string
	json.NewDecoder(r.Body).Decode(&raw) //nolint:errcheck
	req.SeriesID, req.Text, req.AppliesTo, req.Source = raw["series_id"], raw["text"], raw["applies_to"], raw["source"]
	req.RunID, req.ValidUntil, req.ReviewBy = raw["run_id"], raw["valid_until"], raw["review_by"]
	status := audit.NoteProposed
	user := r.Header.Get("X-User")
	if req.Source == audit.NotePreRegistered && g.leads[user] {
		status = audit.NoteConfirmed
	}
	n := audit.SiteNote{
		NoteID: fmt.Sprintf("note_%04d", len(g.notes)+1), SeriesID: req.SeriesID, Text: req.Text, AppliesTo: req.AppliesTo,
		Status: status, Source: req.Source, RunID: req.RunID, CreatedBy: user,
		CreatedAt: time.Date(2026, 12, 3, 9, 0, len(g.notes), 0, time.UTC),
	}
	if status == audit.NoteConfirmed {
		n.ConfirmedBy, n.ConfirmedAt = user, n.CreatedAt
	}
	if req.ValidUntil != "" {
		n.ValidUntil, _ = time.Parse("2006-01-02", req.ValidUntil)
	}
	if req.ReviewBy != "" {
		n.ReviewBy, _ = time.Parse("2006-01-02", req.ReviewBy)
	}
	g.notes = append(g.notes, n)
	g.reply(w, http.StatusCreated, struct {
		audit.SiteNote
		Warnings []string `json:"warnings,omitempty"`
	}{n, g.createWarnings})
}

func (g *notesGateway) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	out := []audit.SiteNote{}
	for _, n := range g.notes {
		if s := q.Get("series_id"); s != "" && n.SeriesID != s {
			continue
		}
		if s := q.Get("status"); s != "" && n.Status != s {
			continue
		}
		out = append(out, n)
	}
	g.reply(w, http.StatusOK, out)
}

func (g *notesGateway) get(w http.ResponseWriter, r *http.Request) {
	n := g.find(r.PathValue("id"))
	switch {
	case n == nil:
		http.Error(w, "site note not found", http.StatusNotFound)
	case g.detailBad:
		http.Error(w, "boom", http.StatusInternalServerError)
	default:
		uses := g.uses[n.NoteID]
		if uses == nil {
			uses = []audit.SiteNoteUse{}
		}
		g.reply(w, http.StatusOK, noteDetail{SiteNote: *n, Uses: uses})
	}
}

func (g *notesGateway) confirm(w http.ResponseWriter, r *http.Request) {
	n := g.find(r.PathValue("id"))
	switch {
	case !g.leads[r.Header.Get("X-User")]:
		http.Error(w, "confirming a site note takes the dba_lead role", http.StatusForbidden)
	case n == nil:
		http.Error(w, "site note not found", http.StatusNotFound)
	case n.Status != audit.NoteProposed:
		http.Error(w, "site note: transition not allowed from its current status", http.StatusConflict)
	default:
		n.Status, n.ConfirmedBy, n.ConfirmedAt = audit.NoteConfirmed, r.Header.Get("X-User"), time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
		g.reply(w, http.StatusOK, n)
	}
}

func (g *notesGateway) retire(w http.ResponseWriter, r *http.Request) {
	n := g.find(r.PathValue("id"))
	var body struct{ Reason string }
	json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
	switch {
	case !g.leads[r.Header.Get("X-User")]:
		http.Error(w, "retiring a site note takes the dba_lead role", http.StatusForbidden)
	case n == nil:
		http.Error(w, "site note not found", http.StatusNotFound)
	default:
		n.Status, n.RetiredBy, n.RetiredReason, n.RetiredAt = audit.NoteRetired, r.Header.Get("X-User"), body.Reason, time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		g.reply(w, http.StatusOK, n)
	}
}

func (g *notesGateway) redact(w http.ResponseWriter, r *http.Request) {
	n := g.find(r.PathValue("id"))
	var body struct{ Reason string }
	json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
	switch {
	case r.Header.Get("X-User") != "root@example.com":
		http.Error(w, "redacting a site note takes the admin role", http.StatusForbidden)
	case n == nil:
		http.Error(w, "site note not found", http.StatusNotFound)
	default:
		at := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
		if n.Status != audit.NoteRetired { // as the real one: redacting retires a live note, and says why
			n.RetiredBy, n.RetiredReason, n.RetiredAt = r.Header.Get("X-User"), "text redacted: "+body.Reason, at
		}
		n.Text, n.AppliesTo, n.Status = "[redacted]", "", audit.NoteRetired
		n.RedactedBy, n.RedactedReason, n.RedactedAt = r.Header.Get("X-User"), body.Reason, at
		g.reply(w, http.StatusOK, n)
	}
}

// run is runNoteCommand against the fake, as operator.
func (g *notesGateway) run(operator, sub string, args ...string) (string, error) {
	g.t.Helper()
	all := append([]string{"--gateway", g.srv.URL}, args...)
	if operator != "" {
		all = append(all, "--operator", operator)
	}
	var out bytes.Buffer
	err := runNoteCommand(&out, sub, all, time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	return out.String(), err
}

// must is run for setup: a command that has to work for the test to mean anything.
func (g *notesGateway) must(operator, sub string, args ...string) string {
	g.t.Helper()
	out, err := g.run(operator, sub, args...)
	if err != nil {
		g.t.Fatalf("setup `vault note %s %v` as %q: %v", sub, args, operator, err)
	}
	return out
}

func (g *notesGateway) sent() int { return len(g.requests) }

const (
	lead  = "alice@example.com"
	other = "oncall@example.com"
)

func TestNoteAdd_BornConfirmedForADBALead(t *testing.T) {
	g := newNotesGateway(t)
	out, err := g.run(lead, "add", "pbs_connection_remediate", "ldgr_sync is the nightly ledger loader; never terminate its sessions",
		"--applies-to", "ledger-db, nightly 01:00-03:00", "--valid-until", "2027-01-31", "--review-by", "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Recorded note_0001 for pbs_connection_remediate (confirmed)", "Confirmed by alice@example.com", "Valid until 2027-01-31"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(g.bodies[0]), &sent); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"series_id": "pbs_connection_remediate", "text": "ldgr_sync is the nightly ledger loader; never terminate its sessions",
		"applies_to": "ledger-db, nightly 01:00-03:00", "source": "pre-registered", "valid_until": "2027-01-31", "review_by": "2026-12-31",
	}
	for k, v := range want {
		if sent[k] != v {
			t.Errorf("sent %s = %q, want %q", k, sent[k], v)
		}
	}
	if g.users[0] != lead {
		t.Errorf("X-User = %q, want the operator", g.users[0])
	}
}

// What the service says about a note besides recording it reaches the person, and the note is
// recorded all the same.
func TestNoteAddAndFlag_PrintTheServicesWarnings(t *testing.T) {
	g := newNotesGateway(t)
	g.createWarnings = []string{`no playbook series "pbs_connection_remediat" exists, so this note reaches nothing until one does. Did you mean pbs_connection_remediate?`}
	g.runs["plr_abc"] = "pbs_connection_remediat"

	out := g.must(lead, "add", "pbs_connection_remediat", "a thing")
	for _, want := range []string{"Recorded note_0001", `Warning: no playbook series "pbs_connection_remediat" exists`, "Did you mean pbs_connection_remediate?"} {
		if !strings.Contains(out, want) {
			t.Errorf("add output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "?.") {
		t.Errorf("a warning ending in ? gained a full stop:\n%s", out)
	}
	out = g.must(other, "flag", "plr_abc", "a flagged thing")
	if !strings.Contains(out, "Warning: no playbook series") {
		t.Errorf("flag output has no warning:\n%s", out)
	}

	// With nothing to say, nothing is printed.
	g.createWarnings = nil
	if out = g.must(lead, "add", "pbs_x", "fine"); strings.Contains(out, "Warning") {
		t.Errorf("a warning was printed for a clean add:\n%s", out)
	}
}

func TestNoteAdd_ProposedForAnyoneElseAndSaysWhatNext(t *testing.T) {
	g := newNotesGateway(t)
	out, err := g.run(other, "add", "pbs_x", "a thing")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"(proposed)", "nothing changes until someone with the dba_lead role confirms it", "faulttest vault note confirm note_0001"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Confirmed by") {
		t.Errorf("a proposed note was described as confirmed:\n%s", out)
	}
}

// What the command can refuse without asking the gateway, it refuses first.
func TestNoteWrites_RefusedBeforeAnythingIsSent(t *testing.T) {
	cases := []struct {
		name, operator, sub string
		args                []string
		want                string
	}{
		{"add without an operator", "", "add", []string{"pbs_x", "text"}, "--operator"},
		{"add a playbook id", lead, "add", []string{"pb_1234", "text"}, "playbook ID"},
		{"add without text", lead, "add", []string{"pbs_x"}, "text of the note"},
		{"flag without an operator", "", "flag", []string{"plr_1", "text"}, "--operator"},
		{"flag something that is not a run", lead, "flag", []string{"pbs_x", "text"}, "run ID"},
		{"confirm without an operator", "", "confirm", []string{"note_1"}, "--operator"},
		{"retire without a reason", lead, "retire", []string{"note_1"}, "--reason"},
		{"retire without an operator", "", "retire", []string{"note_1", "--reason", "x"}, "--operator"},
		{"redact without a reason", "root@example.com", "redact", []string{"note_1"}, "--reason"},
		{"redact without an operator", "", "redact", []string{"note_1", "--reason", "x"}, "--operator"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := newNotesGateway(t)
			_, err := g.run(c.operator, c.sub, c.args...)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %v, want one containing %q", err, c.want)
			}
			if g.sent() != 0 {
				t.Errorf("%d request(s) sent, want 0: %v", g.sent(), g.requests)
			}
		})
	}
}

// The text is one quoted argument. Joining several once let a stray word into a durable note: a
// command typed with a space inside an address (`--operator alice@ example.com`) left "example.com"
// at the end of the note's text and nothing said so. Now it is refused, and nothing is sent.
func TestNoteAdd_RefusesStrayWordsInsteadOfJoiningThem(t *testing.T) {
	for _, sub := range []string{"add", "flag"} {
		g := newNotesGateway(t)
		first := "pbs_x"
		if sub == "flag" {
			first = "plr_abc"
		}
		_, err := g.run(lead, sub, first, "never terminate ldgr_sync", "example.com")
		if err == nil || !strings.Contains(err.Error(), "must be one quoted argument") || !strings.Contains(err.Error(), "example.com") {
			t.Errorf("%s with a stray word = %v, want a refusal that shows the stray word", sub, err)
		}
		if g.sent() != 0 || len(g.notes) != 0 {
			t.Errorf("%s: %d request(s) sent, %d note(s) stored: a refused command must change nothing", sub, g.sent(), len(g.notes))
		}
	}
	// Words that are quoted together are one argument and are kept whole.
	g := newNotesGateway(t)
	if _, err := g.run(lead, "add", "pbs_x", "never terminate ldgr_sync"); err != nil || g.notes[0].Text != "never terminate ldgr_sync" {
		t.Errorf("a quoted sentence: err %v, notes %+v", err, g.notes)
	}
	// Blank text is not text.
	if _, err := g.run(lead, "add", "pbs_x", "   "); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("blank text = %v, want a refusal", err)
	}
}

// An operator that is plainly not a whole identity is refused before anything is sent: an address
// cut after the @ matches no user, so the service would fall back to its own account and the note
// would be written by nobody.
func TestNoteWrites_RefuseAnOperatorThatIsNotAWholeIdentity(t *testing.T) {
	for _, op := range []string{"alice@", "alice @example.com", "alice@ example.com"} {
		g := newNotesGateway(t)
		var out bytes.Buffer
		err := runNoteCommand(&out, "add", []string{"--gateway", g.srv.URL, "--operator", op, "pbs_x", "a thing"}, time.Now())
		if err == nil || !strings.Contains(err.Error(), "does not look like a whole identity") {
			t.Errorf("operator %q: %v, want a refusal saying it does not look like a whole identity", op, err)
		}
		if g.sent() != 0 {
			t.Errorf("operator %q: %d request(s) sent, want none", op, g.sent())
		}
	}
	// A whole identity that is not an address (a JWT subject, a service-style name) is fine.
	g := newNotesGateway(t)
	if _, err := g.run("auth0|1234", "add", "pbs_x", "a thing"); err != nil {
		t.Errorf("a non-address identity was refused: %v", err)
	}
}

func TestNoteFlag_TakesTheRunsSeriesAndIsAlwaysAProposal(t *testing.T) {
	g := newNotesGateway(t)
	g.runs["plr_abc"] = "pbs_connection_remediate"
	out, err := g.run(lead, "flag", "plr_abc", "this was the ETL, don't kill it")
	if err != nil {
		t.Fatal(err)
	}
	n := g.notes[0]
	if n.SeriesID != "pbs_connection_remediate" || n.Source != audit.NoteGateFlag || n.RunID != "plr_abc" || n.Status != audit.NoteProposed {
		t.Errorf("note = %+v, want a proposed gate flag on plr_abc in the run's series", n)
	}
	for _, want := range []string{"Flagged note_0001 for pbs_connection_remediate, linked to run plr_abc (proposed)", "dba_lead", "--series"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestNoteFlag_SeriesOverrideAndUnreadableRun(t *testing.T) {
	g := newNotesGateway(t)
	if _, err := g.run(other, "flag", "plr_abc", "text", "--series", "pbs_other"); err != nil {
		t.Fatal(err)
	}
	if g.notes[0].SeriesID != "pbs_other" {
		t.Errorf("series = %q, want the override", g.notes[0].SeriesID)
	}
	for _, r := range g.requests {
		if strings.Contains(r, "playbook-runs") {
			t.Errorf("the run was read although --series was given: %v", g.requests)
		}
	}
	if _, err := g.run(other, "flag", "plr_missing", "text"); err == nil || !strings.Contains(err.Error(), "reading run plr_missing") {
		t.Errorf("flag on an unknown run = %v, want it to say the run could not be read", err)
	}
}

func TestNoteConfirm_RoleAndStates(t *testing.T) {
	g := newNotesGateway(t)
	g.must(other, "add", "pbs_x", "a thing")

	if _, err := g.run(other, "confirm", "note_0001"); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "dba_lead") {
		t.Errorf("confirm by an on-call = %v, want the gateway's 403 naming dba_lead", err)
	}
	out, err := g.run(lead, "confirm", "note_0001")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Confirmed note_0001 for pbs_x (written by oncall@example.com, confirmed by alice@example.com)") {
		t.Errorf("output: %s", out)
	}
	if _, err := g.run(lead, "confirm", "note_0001"); err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("confirming twice = %v, want a 409", err)
	}
	if _, err := g.run(lead, "confirm", "note_9999"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("confirming a missing note = %v, want a 404", err)
	}
}

func TestNoteRetire_SaysWhatItDoesNotUndo(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_x", "a thing")
	g.uses["note_0001"] = []audit.SiteNoteUse{{NoteID: "note_0001", PlaybookID: "pb_one"}}

	if _, err := g.run(other, "retire", "note_0001", "--reason", "x"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Errorf("retire by an on-call = %v, want a 403", err)
	}
	out, err := g.run(lead, "retire", "note_0001", "--reason", "loader decommissioned")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Retired note_0001 (loader decommissioned)", "keep its rule until a new version replaces them"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestNoteRedact_AdminOnlyAndSaysWhatItLeavesBehind(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_x", "connect with postgres://svc:hunter2@ledger-db")
	g.uses["note_0001"] = []audit.SiteNoteUse{{NoteID: "note_0001", PlaybookID: "pb_one"}}

	if _, err := g.run(lead, "redact", "note_0001", "--reason", "a password was pasted"); err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "admin") {
		t.Errorf("redact by a dba_lead = %v, want the gateway's 403 naming the admin role", err)
	}
	out, err := g.run("root@example.com", "redact", "note_0001", "--reason", "a password was pasted")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Redacted note_0001: its text is gone, and the note is retired", "digest of the content that was removed", "still carries the rule"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "hunter2") {
		t.Errorf("the redacted text was echoed:\n%s", out)
	}

	shown, err := g.run("", "show", "note_0001")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(shown, "text redacted, and the note retired, by root@example.com on 2026-12-11: a password was pasted") || strings.Contains(shown, "hunter2") {
		t.Errorf("show of a redacted note:\n%s", shown)
	}
	// One line says both: the reason is not given twice.
	if strings.Count(shown, "a password was pasted") != 1 {
		t.Errorf("the redaction reason appears %d times, want once:\n%s", strings.Count(shown, "a password was pasted"), shown)
	}
}

// A note that was retired first and redacted later keeps both facts, each with its own words.
func TestNoteShow_RetiredThenRedactedKeepsBothFacts(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_x", "a thing")
	g.must(lead, "retire", "note_0001", "--reason", "loader decommissioned")
	g.must("root@example.com", "redact", "note_0001", "--reason", "named a person")
	shown := g.must("", "show", "note_0001")
	for _, want := range []string{"retired by alice@example.com on 2026-12-10: loader decommissioned", "text redacted by root@example.com on 2026-12-11: named a person"} {
		if !strings.Contains(shown, want) {
			t.Errorf("output missing %q:\n%s", want, shown)
		}
	}
}

// A redacted note is also retired, so the footer shows it as part of that count and the
// numbers still add up; with none redacted nothing is added.
func TestNoteList_FooterCountsRedactedAsPartOfRetired(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_x", "kept")
	g.must(lead, "add", "pbs_x", "retired normally")
	g.must(lead, "retire", "note_0002", "--reason", "gone")
	if out := g.must("", "list"); !strings.Contains(out, "2 note(s): 0 proposed (need a dba_lead), 1 confirmed, 1 retired.") {
		t.Errorf("footer with nothing redacted:\n%s", out)
	}
	g.must(lead, "add", "pbs_x", "has a password in it")
	g.must("root@example.com", "redact", "note_0003", "--reason", "a password was pasted")
	if out := g.must("", "list"); !strings.Contains(out, "3 note(s): 0 proposed (need a dba_lead), 1 confirmed, 2 retired (1 redacted).") {
		t.Errorf("footer with one redacted:\n%s", out)
	}
}

// What `list` shows: proposals first, the versions each note is built into, and the stale
// debt (a note that is gone but whose rule an active version still carries).
func TestNoteList_ProposalsFirstAndStaleDebtVisible(t *testing.T) {
	g := newNotesGateway(t)
	g.versions["pbs_connection_remediate"] = []playbookRef{
		{PlaybookID: "pb_17", SeriesID: "pbs_connection_remediate", Version: "1.7"},
		{PlaybookID: "pb_18", SeriesID: "pbs_connection_remediate", Version: "1.8", IsActive: true},
	}
	// note_0001 confirmed, note_0002 confirmed and past review, note_0003 proposed, note_0004 retired.
	g.must(lead, "add", "pbs_connection_remediate", "ldgr_sync is the loader")
	g.must(lead, "add", "pbs_connection_remediate", "old rule", "--review-by", "2026-12-01")
	g.must(other, "add", "pbs_connection_remediate", "needs a person")
	g.must(lead, "add", "pbs_connection_remediate", "gone rule")
	g.must(lead, "retire", "note_0004", "--reason", "loader decommissioned")
	g.uses["note_0001"] = []audit.SiteNoteUse{{NoteID: "note_0001", PlaybookID: "pb_18"}}
	g.uses["note_0004"] = []audit.SiteNoteUse{{NoteID: "note_0004", PlaybookID: "pb_17"}, {NoteID: "note_0004", PlaybookID: "pb_18"}}

	out, err := g.run("", "list")
	if err != nil {
		t.Fatal(err)
	}
	pos := func(s string) int { return strings.Index(out, s) }
	if !(pos("note_0003") < pos("note_0001") && pos("note_0001") < pos("note_0004")) {
		t.Errorf("order: want the proposal, then confirmed, then retired:\n%s", out)
	}
	for _, want := range []string{
		"built into: pbs_connection_remediate 1.8 (active)",
		"built into: pbs_connection_remediate 1.7, pbs_connection_remediate 1.8 (active)",
		"STALE: retired, but its rule is still in pbs_connection_remediate 1.8, the active version",
		"REVIEW DUE since 2026-12-01",
		"needs a dba_lead: faulttest vault note confirm note_0003",
		"4 note(s): 1 proposed (need a dba_lead), 2 confirmed, 1 retired.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestNoteList_ExpiredNoteStillInAnActiveVersion(t *testing.T) {
	g := newNotesGateway(t)
	g.versions["pbs_x"] = []playbookRef{{PlaybookID: "pb_1", SeriesID: "pbs_x", Version: "2.0", IsActive: true}}
	g.must(lead, "add", "pbs_x", "a window", "--valid-until", "2026-12-04") // ended before "now" (12-05)
	g.uses["note_0001"] = []audit.SiteNoteUse{{NoteID: "note_0001", PlaybookID: "pb_1"}}
	out, err := g.run("", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "EXPIRED 2026-12-04: left out of new versions, but its rule is still in pbs_x 2.0, the active version") {
		t.Errorf("an expired note whose rule is still live was not called out:\n%s", out)
	}
}

// A note whose series has no playbook version reaches nothing, and `list` says so. A series
// whose versions could not be read is not accused of having none, and a retired note is not
// called a problem.
func TestNoteList_FlagsANoteOnASeriesWithNoVersions(t *testing.T) {
	g := newNotesGateway(t)
	g.versions["pbs_real"] = []playbookRef{{PlaybookID: "pb_1", SeriesID: "pbs_real", Version: "1.0", IsActive: true}}
	g.must(lead, "add", "pbs_real", "on a real series")
	g.must(lead, "add", "pbs_typo", "on a series that is not there")
	g.must(lead, "add", "pbs_gone", "retired before it mattered")
	g.must(lead, "retire", "note_0003", "--reason", "wrong series")

	out := g.must("", "list")
	if got := strings.Count(out, "NO SUCH SERIES"); got != 1 {
		t.Errorf("%d NO SUCH SERIES line(s), want 1 (only the live note on the missing series):\n%s", got, out)
	}
	if !strings.Contains(out, "NO SUCH SERIES: no playbook version belongs to pbs_typo, so this note reaches nothing") {
		t.Errorf("the line does not name the series:\n%s", out)
	}

	g.versionsBad = true
	out = g.must("", "list")
	if strings.Contains(out, "NO SUCH SERIES") {
		t.Errorf("a series whose versions could not be read was reported as missing:\n%s", out)
	}
}

func TestNoteList_FiltersAndRefusesAnUnknownStatus(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_a", "one")
	g.must(other, "add", "pbs_b", "two")
	g.requests = nil

	out, err := g.run("", "list", "--series", "pbs_b", "--status", "proposed")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(g.requests[0], "series_id=pbs_b") || !strings.Contains(g.requests[0], "status=proposed") {
		t.Errorf("request = %q, want both filters sent", g.requests[0])
	}
	if strings.Contains(out, "note_0001") || !strings.Contains(out, "note_0002") {
		t.Errorf("filtered output:\n%s", out)
	}
	if _, err := g.run("", "list", "--status", "bogus"); err == nil || !strings.Contains(err.Error(), "proposed, confirmed, retired") {
		t.Errorf("list --status bogus = %v, want the accepted values", err)
	}
	g.requests = nil
	if _, err := g.run("", "list", "--status", "all"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(g.requests[0], "status=") {
		t.Errorf("--status all sent a status filter: %q", g.requests[0])
	}
}

func TestNoteList_EmptyAndUnreadableUses(t *testing.T) {
	g := newNotesGateway(t)
	out, err := g.run("", "list")
	if err != nil || !strings.Contains(out, "No site notes.") || !strings.Contains(out, "vault note add") {
		t.Errorf("empty list = %q, err %v, want the empty message pointing at add", out, err)
	}
	g.must(lead, "add", "pbs_x", "a thing")
	g.detailBad = true
	out, err = g.run("", "list")
	if err != nil {
		t.Fatalf("a note whose uses cannot be read must not fail the list: %v", err)
	}
	if !strings.Contains(out, "a thing") || !strings.Contains(out, "could not read which versions embed this note") {
		t.Errorf("degraded list:\n%s", out)
	}
}

func TestNoteShow_ConfirmedAndNotBuiltIntoAnything(t *testing.T) {
	g := newNotesGateway(t)
	g.must(lead, "add", "pbs_x", "a thing", "--applies-to", "ledger-db")
	out, err := g.run("", "show", "note_0001")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"note_0001  confirmed  pbs_x  by alice@example.com", "applies to: ledger-db", "confirmed by alice@example.com", "not built into any version yet"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	if _, err := g.run("", "show", "note_missing"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("show of a missing note = %v, want a 404", err)
	}
}

// When the gateway cannot be reached, or answers with something that is not what the command
// asked for, the command says so. It must not print "No site notes." for a list it could not read.
func TestNoteCommands_GatewayProblemsAreErrorsNotEmptyAnswers(t *testing.T) {
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := gone.URL
	gone.Close()
	run := func(base string, sub string, args ...string) (string, error) {
		var out bytes.Buffer
		err := runNoteCommand(&out, sub, append([]string{"--gateway", base, "--operator", lead}, args...), time.Now())
		return out.String(), err
	}
	for _, c := range []struct {
		sub  string
		args []string
	}{{"list", nil}, {"show", []string{"note_1"}}, {"add", []string{"pbs_x", "text"}}, {"confirm", []string{"note_1"}}} {
		out, err := run(url, c.sub, c.args...)
		if err == nil {
			t.Errorf("%s against an unreachable gateway gave no error", c.sub)
		}
		if strings.Contains(out, "No site notes") {
			t.Errorf("%s printed an empty answer for a gateway it could not reach:\n%s", c.sub, out)
		}
	}

	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("not json")) })) //nolint:errcheck
	defer garbage.Close()
	if _, err := run(garbage.URL, "list"); err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Errorf("list against a gateway that answers garbage = %v, want a decoding error", err)
	}
	if _, err := run(garbage.URL, "add", "pbs_x", "text"); err == nil || !strings.Contains(err.Error(), "decoding") {
		t.Errorf("add against a gateway that answers garbage = %v, want a decoding error", err)
	}
}

func TestNoteCommand_UnknownSubcommandAndMissingArguments(t *testing.T) {
	g := newNotesGateway(t)
	if _, err := g.run(lead, "frobnicate"); err == nil || !strings.Contains(err.Error(), "unknown note subcommand") {
		t.Errorf("unknown subcommand = %v", err)
	}
	for _, sub := range []string{"show", "confirm"} {
		if _, err := g.run(lead, sub); err == nil || !strings.Contains(err.Error(), "needs a note ID") {
			t.Errorf("%s without an ID = %v", sub, err)
		}
	}
	if _, err := g.run(lead, "flag", "plr_1"); err == nil || !strings.Contains(err.Error(), "text of the note") {
		t.Errorf("flag without text = %v", err)
	}
}

func TestNoteWarnings_Rules(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	active := []embeddedVersion{{SeriesID: "pbs_x", Version: "1.8", Active: true}}
	old := []embeddedVersion{{SeriesID: "pbs_x", Version: "1.7"}}
	past, future := now.Add(-time.Hour), now.Add(time.Hour)
	cases := []struct {
		name string
		row  noteRow
		want []string // substrings, one per warning, in order
	}{
		{"healthy", noteRow{Note: audit.SiteNote{Status: audit.NoteConfirmed, ValidUntil: future, ReviewBy: future}, Versions: active}, nil},
		{"retired and gone from every active version is not a warning", noteRow{Note: audit.SiteNote{Status: audit.NoteRetired}, Versions: old}, nil},
		{"retired but live", noteRow{Note: audit.SiteNote{Status: audit.NoteRetired}, Versions: active}, []string{"STALE: retired"}},
		{"expired, not embedded", noteRow{Note: audit.SiteNote{Status: audit.NoteConfirmed, ValidUntil: past}}, []string{"EXPIRED"}},
		{"expired and live", noteRow{Note: audit.SiteNote{Status: audit.NoteConfirmed, ValidUntil: past}, Versions: active}, []string{"still in pbs_x 1.8"}},
		{"past review", noteRow{Note: audit.SiteNote{Status: audit.NoteConfirmed, ReviewBy: past}}, []string{"REVIEW DUE"}},
		{"a retired note is not due for review", noteRow{Note: audit.SiteNote{Status: audit.NoteRetired, ReviewBy: past}}, nil},
		{"uses unreadable", noteRow{Note: audit.SiteNote{Status: audit.NoteConfirmed}, UsesErr: true}, []string{"could not read"}},
		{"series missing", noteRow{Note: audit.SiteNote{Status: audit.NoteProposed, SeriesID: "pbs_typo"}, NoSeries: true}, []string{"NO SUCH SERIES"}},
		{"series missing but the note is retired", noteRow{Note: audit.SiteNote{Status: audit.NoteRetired, SeriesID: "pbs_typo"}, NoSeries: true}, nil},
	}
	for _, c := range cases {
		got := noteWarnings(c.row, now)
		if len(got) != len(c.want) {
			t.Errorf("%s: warnings = %q, want %d containing %q", c.name, got, len(c.want), c.want)
			continue
		}
		for i := range got {
			if !strings.Contains(got[i], c.want[i]) {
				t.Errorf("%s: warning %d = %q, want it to contain %q", c.name, i, got[i], c.want[i])
			}
		}
	}
}
