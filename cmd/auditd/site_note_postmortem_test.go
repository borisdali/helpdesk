package main

import (
	"net/http"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// A follow-up filed from a postmortem is a proposal whoever files it, even a person who could
// confirm it, and it carries the name of the person who filed it, never a machine's.
func TestSiteNoteHandlers_PostmortemNoteIsAlwaysProposedAndLinkedToItsRun(t *testing.T) {
	s := noteServer(t, true)
	body := `{"series_id":"pbs_x","text":"On run plr_abc, recovery of prod took 4h 00m of incident time against an rto of 1h 00m.","source":"postmortem","run_id":"plr_abc"}`

	for _, caller := range []struct {
		name string
		who  string
	}{{"a dba_lead", "alice@example.com"}, {"an on-call", "oncall@example.com"}} {
		p := alice
		if caller.who == "oncall@example.com" {
			p = oncall
		}
		w := noteCall(t, s.handleCreate, "POST", "/x", body, p)
		if w.Code != http.StatusCreated {
			t.Fatalf("%s filing a postmortem note: %d %s", caller.name, w.Code, w.Body)
		}
		n := decodeNote(t, w)
		if n.Status != audit.NoteProposed || n.Source != audit.NotePostmortem || n.RunID != "plr_abc" || n.CreatedBy != caller.who || n.ConfirmedBy != "" {
			t.Errorf("%s's postmortem note = %+v, want proposed, unconfirmed, linked to plr_abc, written by them", caller.name, n)
		}
	}

	// It is not usable by a playbook until a person confirms it.
	list := noteCall(t, s.handleList, "GET", "/x?series_id=pbs_x&eligible=true", "", alice)
	if list.Code != http.StatusOK || strings.Contains(list.Body.String(), "plr_abc") {
		t.Errorf("a proposed postmortem note is eligible for synthesis: %d %s", list.Code, list.Body)
	}
}

func TestSiteNoteHandlers_PostmortemNoteNeedsItsRunAndAnAuthor(t *testing.T) {
	s := noteServer(t, true)
	w := noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_x","text":"t","source":"postmortem"}`, alice)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "run_id") {
		t.Errorf("a postmortem note without a run: %d %q, want 400 naming run_id", w.Code, w.Body)
	}
	// A source that is none of the known ones is refused, and the answer names the new one.
	w = noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_x","text":"t","source":"hearsay","run_id":"plr_abc"}`, alice)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "postmortem") {
		t.Errorf("an unknown source: %d %q, want 400 listing postmortem among the known ones", w.Code, w.Body)
	}
	// Nobody to name, nothing filed: a service account acting for nobody it knows is refused.
	w = noteCall(t, s.handleCreate, "POST", "/x", `{"series_id":"pbs_x","text":"t","source":"postmortem","run_id":"plr_abc"}`, who(""))
	if w.Code != http.StatusBadRequest {
		t.Errorf("a postmortem note with no named person: %d %q, want 400", w.Code, w.Body)
	}
}
