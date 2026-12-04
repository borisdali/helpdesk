package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"helpdesk/internal/audit"
)

// notesAuditd stands in for auditd for a pinned from-trace call: the trace events, an active
// playbook for the series, the series' eligible site notes, the route that records a use, and
// the route that saves the draft. It records what the gateway asked it.
type notesAuditd struct {
	srv *httptest.Server

	mu          sync.Mutex
	notes       []audit.SiteNote
	notesStatus int // when non-zero, the notes route answers this instead
	usesStatus  int // when non-zero, the uses route answers this instead
	noteReads   int
	uses        []usedRecord
}

type usedRecord struct{ noteID, playbookID, user string }

func newNotesAuditd(t *testing.T) *notesAuditd {
	t.Helper()
	a := &notesAuditd{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		path := r.URL.Path
		switch {
		case r.Method == http.MethodGet && path == "/v1/fleet/site-notes":
			a.noteReads++
			if a.notesStatus != 0 {
				http.Error(w, "boom", a.notesStatus)
				return
			}
			if r.URL.Query().Get("eligible") != "true" || r.URL.Query().Get("series_id") == "" {
				http.Error(w, "the gateway must ask for the eligible notes of a series", http.StatusBadRequest)
				return
			}
			json.NewEncoder(w).Encode(a.notes) //nolint:errcheck
		case r.Method == http.MethodPost && strings.HasPrefix(path, "/v1/fleet/site-notes/") && strings.HasSuffix(path, "/uses"):
			var body struct {
				PlaybookID string `json:"playbook_id"`
			}
			json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
			a.uses = append(a.uses, usedRecord{noteID: strings.TrimSuffix(strings.TrimPrefix(path, "/v1/fleet/site-notes/"), "/uses"), playbookID: body.PlaybookID, user: r.Header.Get("X-User")})
			if a.usesStatus != 0 {
				http.Error(w, "boom", a.usesStatus)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && strings.Contains(path, "/v1/incidents/by-trace/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && path == "/v1/fleet/playbooks":
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []audit.Playbook{{
				PlaybookID: "pb_active", SeriesID: "pbs_connection_remediate", Version: "1.6", Name: "Connection Overload",
				Description: "Terminate idle sessions", Guidance: "Step 1: call terminate_idle_connections with idle_minutes=5.",
			}}}) //nolint:errcheck
		case r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(fakeTraceEvents)) //nolint:errcheck
		case r.Method == http.MethodPost && path == "/v1/fleet/playbooks":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(audit.Playbook{PlaybookID: "pb_draft_9"}) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}

func note(id, text, appliesTo, by string) audit.SiteNote {
	return audit.SiteNote{NoteID: id, SeriesID: "pbs_connection_remediate", Text: text, AppliesTo: appliesTo,
		Status: audit.NoteConfirmed, Source: audit.NotePreRegistered, CreatedBy: by, ConfirmedBy: by}
}

var loaderNote = note("note_ab12cd34", "ldgr_sync is the nightly ledger loader; never terminate its sessions", "ledger-db, nightly 01:00-03:00", "alice@example.com")

// fromTrace runs a pinned from-trace call and returns the prompt the planner saw and the response.
func fromTrace(t *testing.T, a *notesAuditd, extra map[string]any) (string, PlaybookFromTraceResponse, *httptest.ResponseRecorder) {
	t.Helper()
	var prompt string
	g := newFromTraceGateway(func(_ context.Context, p string) (string, error) {
		prompt = p
		return "name: Connection Overload\ndescription: d\nguidance: g\n", nil
	}, a.srv.URL, "")
	body := map[string]any{"trace_id": "tr_notes", "outcome": "resolved", "series_id": "pbs_connection_remediate", "version": "1.7"}
	for k, v := range extra {
		body[k] = v
	}
	w := doFromTraceRequestAs(t, g, body, "alice@example.com")
	var resp PlaybookFromTraceResponse
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decode: %v: %s", err, w.Body)
		}
	}
	return prompt, resp, w
}

func doFromTraceRequestAs(t *testing.T, g *Gateway, body any, user string) *httptest.ResponseRecorder {
	t.Helper()
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/playbooks/from-trace", strings.NewReader(string(data)))
	req.Header.Set("X-User", user)
	w := httptest.NewRecorder()
	g.handlePlaybookFromTrace(w, req)
	return w
}

// The confirmed notes of the series reach the prompt, before its closing instruction, with
// the rules for using them, and the draft says which notes it was built with.
func TestFromTrace_BuildsTheDraftWithTheSeriesNotes(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = []audit.SiteNote{loaderNote}
	prompt, resp, w := fromTrace(t, a, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}

	for _, want := range []string{
		"SITE NOTES",
		"[note_ab12cd34, confirmed by alice@example.com] ldgr_sync is the nightly ledger loader; never terminate its sessions",
		"applies to: ledger-db, nightly 01:00-03:00",
		`End each such rule with "(site note <note_id>)"`,
		"Do not add any rule, threshold or claim that comes from no note",
		"still do the job on everything else", // a prohibition must not become a blanket escalation
		// Each of these answers something a draft did with a note (scenario A, attempt 1): it turned
		// an unconditional "never" into "01:00-03:00 on ledger-db", wrote "UTC" the note never said,
		// added an escalation that stops the whole job, and told the agent to cross-reference an
		// application name its tools do not show.
		`a note that says "never" is not a rule for some hours or some hosts`,
		"no time zone, unit, hour, host, threshold or condition",
		"A note with no \"applies to\" holds everywhere this playbook is used and at every hour",
		"Do not write an escalation or deferral criterion whose effect is to stop the whole job",
		"do not tell the agent to look it up or cross-reference it: tell it to pass the name to the tool argument",
		"EXISTING PLAYBOOK", // the update prompt is intact
		"Step 1: call terminate_idle_connections",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt does not contain %q", want)
		}
	}
	if notes, trailer := strings.Index(prompt, "SITE NOTES"), strings.LastIndex(prompt, "Respond with YAML only"); notes < 0 || trailer < 0 || notes > trailer {
		t.Errorf("the notes (at %d) must come before the closing instruction (at %d)", notes, trailer)
	}

	if len(resp.NotesUsed) != 1 || resp.NotesUsed[0].NoteID != "note_ab12cd34" || resp.NotesUsed[0].Text != loaderNote.Text || resp.NotesUsed[0].ConfirmedBy != "alice@example.com" {
		t.Errorf("notes_used = %+v, want the loader note", resp.NotesUsed)
	}
	if resp.PlaybookID != "pb_draft_9" {
		t.Fatalf("playbook_id = %q", resp.PlaybookID)
	}
	// The link is recorded against the saved draft, as the person who asked for it.
	if len(a.uses) != 1 || a.uses[0] != (usedRecord{"note_ab12cd34", "pb_draft_9", "alice@example.com"}) {
		t.Errorf("uses recorded = %+v, want the loader note against pb_draft_9 by alice", a.uses)
	}
}

// notes_checked is how a caller tells a series with no notes from a gateway that predates them:
// it is present, true, whenever the gateway looked for the series' notes, whether or not it
// found any, and false when it was told not to.
func TestFromTrace_ReportsWhetherItLookedForNotes(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = nil
	_, resp, _ := fromTrace(t, a, nil)
	if resp.NotesChecked == nil || !*resp.NotesChecked {
		t.Errorf("notes_checked = %v for a series with no notes: it looked, so it must say true (absent would read as an older gateway)", resp.NotesChecked)
	}
	b := newNotesAuditd(t)
	b.notes = []audit.SiteNote{loaderNote}
	_, resp, _ = fromTrace(t, b, map[string]any{"no_notes": true})
	if resp.NotesChecked == nil || *resp.NotesChecked {
		t.Errorf("notes_checked = %v with no_notes: want present and false", resp.NotesChecked)
	}
	// And it is in the JSON itself, not only in the Go struct: an older gateway is told by its absence.
	c := newNotesAuditd(t)
	var raw string
	g := newFromTraceGateway(func(_ context.Context, p string) (string, error) { return "name: N\ndescription: d\n", nil }, c.srv.URL, "")
	raw = doFromTraceRequestAs(t, g, map[string]any{"trace_id": "tr_notes", "outcome": "resolved", "series_id": "pbs_connection_remediate"}, "alice@example.com").Body.String()
	if !strings.Contains(raw, `"notes_checked":true`) {
		t.Errorf("the response has no notes_checked: %s", raw)
	}
}

// With nothing to add, the prompt is what it always was, byte for byte: a series with no notes
// must not change how its drafts are made.
func TestFromTrace_NoNotesLeavesThePromptUntouched(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = nil
	withNone, resp, _ := fromTrace(t, a, nil)
	if strings.Contains(withNone, "SITE NOTES") || len(resp.NotesUsed) != 0 {
		t.Errorf("a series with no notes got a notes block or a notes_used: %+v", resp.NotesUsed)
	}
	if len(a.uses) != 0 {
		t.Errorf("uses recorded for a draft built with no notes: %+v", a.uses)
	}

	b := newNotesAuditd(t)
	b.notes = []audit.SiteNote{loaderNote}
	skipped, resp2, _ := fromTrace(t, b, map[string]any{"no_notes": true})
	if skipped != withNone {
		t.Error("--no-notes must give the same prompt as a series that has none")
	}
	if b.noteReads != 0 {
		t.Errorf("auditd was asked for notes %d time(s) although they were switched off", b.noteReads)
	}
	if len(resp2.NotesUsed) != 0 || len(b.uses) != 0 {
		t.Errorf("no_notes still reported or recorded uses: %+v %+v", resp2.NotesUsed, b.uses)
	}
}

// The notes are an addition to a pinned draft: a call that pins no series reads none.
func TestFromTrace_WithoutASeriesReadsNoNotes(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = []audit.SiteNote{loaderNote}
	var prompt string
	g := newFromTraceGateway(func(_ context.Context, p string) (string, error) {
		prompt = p
		return "name: N\ndescription: d\n", nil
	}, a.srv.URL, "")
	w := doFromTraceRequestAs(t, g, map[string]any{"trace_id": "tr_notes", "outcome": "resolved"}, "alice@example.com")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	if a.noteReads != 0 || strings.Contains(prompt, "SITE NOTES") {
		t.Errorf("an unpinned draft read notes (%d reads) or carried them", a.noteReads)
	}
}

// A person who has confirmed a note must not assume a draft carries it when it does not.
func TestFromTrace_UnreadableNotesAreSaidNotHidden(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = []audit.SiteNote{loaderNote}
	a.notesStatus = http.StatusInternalServerError
	prompt, resp, w := fromTrace(t, a, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("the draft must still be produced: %d %s", w.Code, w.Body)
	}
	if strings.Contains(prompt, "SITE NOTES") || len(resp.NotesUsed) != 0 {
		t.Error("a draft claims notes it could not read")
	}
	if len(resp.NotesWarnings) != 1 || !strings.Contains(resp.NotesWarnings[0], "WITHOUT them") {
		t.Errorf("notes_warnings = %q, want one saying the draft was built WITHOUT the notes", resp.NotesWarnings)
	}
	if len(resp.Warnings) != 0 {
		t.Errorf("warnings = %q: the notes problem belongs in notes_warnings, which is about the notes and not the draft's protocol", resp.Warnings)
	}
	if len(a.uses) != 0 {
		t.Errorf("uses recorded for a draft built without notes: %+v", a.uses)
	}
}

// The draft stands when the link cannot be recorded, and the response says what was lost.
func TestFromTrace_FailureToRecordTheLinkIsSaid(t *testing.T) {
	a := newNotesAuditd(t)
	a.notes = []audit.SiteNote{loaderNote, note("note_ee55ff66", "second thing", "", "bob@example.com")}
	a.usesStatus = http.StatusInternalServerError
	_, resp, w := fromTrace(t, a, nil)
	if w.Code != http.StatusOK || resp.PlaybookID != "pb_draft_9" {
		t.Fatalf("the draft must stand: %d %s", w.Code, w.Body)
	}
	if len(resp.NotesUsed) != 2 {
		t.Errorf("notes_used = %d, want both: the draft was built with them whether or not the link was recorded", len(resp.NotesUsed))
	}
	if len(a.uses) != 2 {
		t.Errorf("tried to record %d use(s), want 2: one failure must not hide the other", len(a.uses))
	}
	if len(resp.NotesWarnings) != 1 || !strings.Contains(resp.NotesWarnings[0], "recording which could not be completed") {
		t.Errorf("notes_warnings = %q, want one saying the link was not recorded", resp.NotesWarnings)
	}
}

// What the gateway does when auditd's answer is not what it asked for. Each of these must be an
// error the caller can report, never a silently empty list of notes: an empty list would read
// as "this series has no notes".
func TestFetchEligibleSiteNotes_ErrorsAreErrorsNotEmptyLists(t *testing.T) {
	g := &Gateway{}
	if _, err := g.fetchEligibleSiteNotes(context.Background(), "pbs_x"); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Errorf("with no auditd URL = %v, want a 'not configured' error", err)
	}

	garbage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("<html>not json</html>")) })) //nolint:errcheck
	defer garbage.Close()
	g = &Gateway{auditURL: garbage.URL}
	if notes, err := g.fetchEligibleSiteNotes(context.Background(), "pbs_x"); err == nil || notes != nil {
		t.Errorf("a body that is not JSON = %v, %v, want an error and no notes", notes, err)
	}

	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := gone.URL
	gone.Close() // nothing is listening
	g = &Gateway{auditURL: url}
	if _, err := g.fetchEligibleSiteNotes(context.Background(), "pbs_x"); err == nil {
		t.Error("an unreachable auditd gave no error")
	}
}

// The series name is data: one with characters that mean something in a URL must reach auditd
// as the series it is, not as extra parameters.
func TestFetchEligibleSiteNotes_EscapesTheSeries(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query().Get("series_id")
		w.Write([]byte("[]")) //nolint:errcheck
	}))
	defer srv.Close()
	g := &Gateway{auditURL: srv.URL}
	if _, err := g.fetchEligibleSiteNotes(context.Background(), "pbs_x&eligible=false&series_id=other"); err != nil {
		t.Fatal(err)
	}
	if got != "pbs_x&eligible=false&series_id=other" {
		t.Errorf("series_id reaching auditd = %q, want the whole name as one value", got)
	}
}

func TestRecordSiteNoteUses_AnUnreachableAuditdIsAnError(t *testing.T) {
	gone := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := gone.URL
	gone.Close()
	g := &Gateway{auditURL: url}
	if err := g.recordSiteNoteUses(context.Background(), []audit.SiteNote{loaderNote}, "pb_1", "alice@example.com"); err == nil {
		t.Error("recording a use against an unreachable auditd gave no error")
	}
	if err := g.recordSiteNoteUses(context.Background(), nil, "pb_1", ""); err != nil {
		t.Errorf("no notes to record = %v, want nil", err)
	}
}

func TestSiteNotesPromptBlock_NamesTheConfirmerAndTheScope(t *testing.T) {
	block := siteNotesPromptBlock([]audit.SiteNote{
		loaderNote,
		{NoteID: "note_nobody", Text: "an old note with no confirmer recorded"},
	})
	for _, want := range []string{
		"1. [note_ab12cd34, confirmed by alice@example.com] ldgr_sync is the nightly ledger loader",
		"   applies to: ledger-db, nightly 01:00-03:00",
		"2. [note_nobody, confirmed by an unnamed person] an old note with no confirmer recorded",
	} {
		if !strings.Contains(block, want) {
			t.Errorf("block does not contain %q:\n%s", want, block)
		}
	}
	if strings.Count(block, "applies to:") != 1 {
		t.Errorf("a note with no scope got an 'applies to' line:\n%s", block)
	}
}

func TestWithSiteNotes_PlacementAndIdentity(t *testing.T) {
	const prompt = "intro\n\nRespond with YAML only — a single document."
	if got := withSiteNotes(prompt, nil); got != prompt {
		t.Errorf("no notes changed the prompt: %q", got)
	}
	got := withSiteNotes(prompt, []audit.SiteNote{loaderNote})
	if !strings.HasPrefix(got, "intro\n\nSITE NOTES") || !strings.HasSuffix(got, "Respond with YAML only — a single document.") {
		t.Errorf("notes not placed before the closing instruction:\n%s", got)
	}
	// A prompt with no closing instruction still gets them.
	if got := withSiteNotes("just a prompt", []audit.SiteNote{loaderNote}); !strings.HasPrefix(got, "just a prompt\n\nSITE NOTES") {
		t.Errorf("notes not appended to a prompt with no trailer:\n%s", got)
	}
}
