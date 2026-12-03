package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func TestSuggestUpdateBody_SendsNoNotesOnlyWhenAsked(t *testing.T) {
	b := suggestUpdateBody("tr_1", "resolved", "pbs_x", "1.7", false)
	if _, ok := b["no_notes"]; ok {
		t.Errorf("no_notes sent without --no-notes: %v", b)
	}
	for k, want := range map[string]any{"trace_id": "tr_1", "outcome": "resolved", "series_id": "pbs_x", "version": "1.7"} {
		if b[k] != want {
			t.Errorf("body[%s] = %v, want %v", k, b[k], want)
		}
	}
	if b = suggestUpdateBody("tr_1", "resolved", "pbs_x", "1.7", true); b["no_notes"] != true {
		t.Errorf("--no-notes was not sent: %v", b)
	}
}

func TestFormatNotesSection_ThreeWaysADraftCanBeBuilt(t *testing.T) {
	used := []usedNote{{NoteID: "note_ab12", Text: "never terminate ldgr_sync", AppliesTo: "ledger-db", ConfirmedBy: "alice@example.com"}}

	got := formatNotesSection("pbs_x", used, nil, false)
	for _, want := range []string{"--- SITE NOTES ---", "built with 1 confirmed note(s) of pbs_x", "note_ab12  never terminate ldgr_sync  (applies to: ledger-db)", "vault diff <active> <draft> --judge"} {
		if !strings.Contains(got, want) {
			t.Errorf("with notes: missing %q:\n%s", want, got)
		}
	}

	got = formatNotesSection("pbs_x", nil, nil, false)
	if !strings.Contains(got, "No confirmed site notes for pbs_x: the draft was built from the trace and the active version alone") ||
		!strings.Contains(got, "faulttest vault note add pbs_x") {
		t.Errorf("with none: %s", got)
	}

	// --no-notes says it was asked for, and does not claim there are none.
	got = formatNotesSection("pbs_x", nil, nil, true)
	if !strings.Contains(got, "Left out (--no-notes)") || strings.Contains(got, "No confirmed site notes") {
		t.Errorf("with --no-notes: %s", got)
	}
}

// "Built WITHOUT them" is the line that must not be missed: it is printed with the notes, ahead of
// the protocol warnings, and not as one of them.
func TestFormatNotesSection_WarningsAreAboutTheNotes(t *testing.T) {
	got := formatNotesSection("pbs_x", nil, []string{"site notes for pbs_x could not be read (auditd returned 500): this draft was built WITHOUT them"}, false)
	if !strings.Contains(got, "About the notes, read before activating") || !strings.Contains(got, "built WITHOUT them") {
		t.Errorf("warning not shown with the notes:\n%s", got)
	}
	if strings.Contains(got, "Protocol warnings") {
		t.Errorf("a notes warning was shown as a protocol warning:\n%s", got)
	}
}

func TestFormatDiffNotes(t *testing.T) {
	live := audit.SiteNote{NoteID: "note_a", Text: "one", AppliesTo: "ledger-db", Status: audit.NoteConfirmed}
	gone := audit.SiteNote{NoteID: "note_b", Text: "two", Status: audit.NoteRetired}
	if formatDiffNotes("1.7", nil) != "" {
		t.Error("a version built with no notes printed something")
	}
	got := formatDiffNotes("1.7", []audit.SiteNote{live, gone})
	for _, want := range []string{"Built with 2 site note(s):", "note_a  one  (applies to: ledger-db)\n", "note_b  two  [now retired]", "1 of these no longer confirmed: version 1.7 keeps the rule until a new version replaces it"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(formatDiffNotes("1.7", []audit.SiteNote{live}), "no longer confirmed") {
		t.Error("a version built with only live notes was told some are gone")
	}
}

// A redacted note has no words left, so there is nothing to judge a version against.
func TestJudgeNotes_LeavesOutARedactedNote(t *testing.T) {
	redacted := audit.SiteNote{NoteID: "note_r", Text: "[redacted]", RedactedAt: time.Now()}
	live := audit.SiteNote{NoteID: "note_l", Text: "never terminate ldgr_sync", AppliesTo: "ledger-db"}
	got := judgeNotes([]audit.SiteNote{redacted, live})
	if len(got) != 1 || got[0].NoteID != "note_l" || got[0].Text != live.Text || got[0].AppliesTo != "ledger-db" {
		t.Errorf("judgeNotes = %+v, want only the live note", got)
	}
	if judgeNotes(nil) != nil {
		t.Error("no notes must give the judge none")
	}
}

func TestFetchNotesUsedBy_AsksForTheVersionAndReadsTheNotes(t *testing.T) {
	var gotPath, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery = r.URL.Path, r.URL.RawQuery
		json.NewEncoder(w).Encode([]audit.SiteNote{{NoteID: "note_a", Text: "one", Status: audit.NoteRetired}}) //nolint:errcheck
	}))
	defer srv.Close()

	notes, err := fetchNotesUsedBy(srv.URL, "", "pb_draft 1")
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/v1/fleet/site-notes" || gotQuery != "used_by=pb_draft+1" {
		t.Errorf("asked %s?%s, want the used_by filter, escaped", gotPath, gotQuery)
	}
	if len(notes) != 1 || notes[0].Status != audit.NoteRetired {
		t.Errorf("notes = %+v, want the note with its status now", notes)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer bad.Close()
	if _, err := fetchNotesUsedBy(bad.URL, "", "pb_x"); err == nil || !strings.Contains(err.Error(), "500") {
		t.Errorf("a failing gateway = %v, want an error naming the status", err)
	}
}
