package main

import (
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// originFixture has one note a person wrote ahead of time, one flagged on a real incident, one
// flagged on a fault-injected incident and one flagged on a run whose incident cannot be read.
func originFixture(t *testing.T) *notesGateway {
	t.Helper()
	g := newNotesGateway(t)
	g.runs["plr_real"], g.runs["plr_lab"], g.runs["plr_gone"] = "pbs_x", "pbs_x", "pbs_x"
	g.origins["plr_real"] = audit.IncidentOriginReal
	g.origins["plr_lab"] = audit.IncidentOriginFaulttest
	// plr_gone has no incident: the lookup answers 404.
	g.must(lead, "add", "pbs_x", "written by a person")
	g.must(other, "flag", "plr_real", "flagged on a real incident")
	g.must(other, "flag", "plr_lab", "flagged on a lab incident")
	g.must(other, "flag", "plr_gone", "flagged on an incident that cannot be read")
	return g
}

func TestNoteList_LeavesOutLabNotesByDefaultAndSaysHowMany(t *testing.T) {
	g := originFixture(t)
	out := g.must("", "list")
	for _, want := range []string{"written by a person", "flagged on a real incident", "flagged on an incident that cannot be read",
		"3 note(s):", "1 note(s) raised on fault-injected incidents not shown (--origin all)."} {
		if !strings.Contains(out, want) {
			t.Errorf("default list lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "flagged on a lab incident") {
		t.Errorf("a note raised on a fault-injected incident is not listed by default:\n%s", out)
	}
}

func TestNoteList_AFailedLookupNeverHidesANote(t *testing.T) {
	g := originFixture(t)
	if out := g.must("", "list", "--origin", "real"); !strings.Contains(out, "flagged on an incident that cannot be read") {
		t.Errorf("a note whose incident cannot be read is shown:\n%s", out)
	}
	// And it is not shown as a lab note either, since nothing says it is one.
	if out := g.must("", "list", "--origin", "faulttest"); strings.Contains(out, "cannot be read") {
		t.Errorf("--origin faulttest lists only what is known to be a lab note:\n%s", out)
	}
}

func TestNoteList_OriginAllAndFaulttest(t *testing.T) {
	g := originFixture(t)
	all := g.must("", "list", "--origin", "all")
	for _, want := range []string{"flagged on a lab incident", "written by a person", "4 note(s):"} {
		if !strings.Contains(all, want) {
			t.Errorf("--origin all lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "not shown") {
		t.Errorf("nothing is left out of --origin all, so nothing is said to be:\n%s", all)
	}
	lab := g.must("", "list", "--origin", "faulttest")
	if !strings.Contains(lab, "flagged on a lab incident") || strings.Contains(lab, "written by a person") ||
		!strings.Contains(lab, "3 note(s) not raised on a fault-injected incident not shown (--origin all).") {
		t.Errorf("--origin faulttest lists only the lab note and says what it left out:\n%s", lab)
	}
}

func TestNoteList_OnlyLabNotesSaysSoInsteadOfNoNotes(t *testing.T) {
	g := newNotesGateway(t)
	g.runs["plr_lab"] = "pbs_x"
	g.origins["plr_lab"] = audit.IncidentOriginFaulttest
	g.must(other, "flag", "plr_lab", "only on a lab incident")
	out := g.must("", "list")
	if !strings.Contains(out, "No site notes of this origin.") || !strings.Contains(out, "1 note(s) raised on fault-injected incidents not shown") {
		t.Errorf("a list emptied by the filter says why, not that nothing exists:\n%s", out)
	}
	if strings.Contains(out, "Record one with") {
		t.Errorf("there is a note, so no hint to record one:\n%s", out)
	}
}

func TestNoteList_RefusesAnUnknownOriginBeforeAskingAnything(t *testing.T) {
	g := originFixture(t)
	before := g.sent()
	_, err := g.run("", "list", "--origin", "lab")
	if err == nil || !strings.Contains(err.Error(), "want real, faulttest or all") {
		t.Errorf("err = %v", err)
	}
	if g.sent() != before {
		t.Errorf("a refused flag sent %d request(s)", g.sent()-before)
	}
}

func TestNoteList_LooksUpEachRunOnce(t *testing.T) {
	g := newNotesGateway(t)
	g.runs["plr_lab"] = "pbs_x"
	g.origins["plr_lab"] = audit.IncidentOriginFaulttest
	g.must(other, "flag", "plr_lab", "first")
	g.must(other, "flag", "plr_lab", "second")
	g.must(other, "flag", "plr_lab", "third")
	n := len(g.requests)
	g.must("", "list", "--origin", "all")
	lookups := 0
	for _, r := range g.requests[n:] {
		if strings.HasPrefix(r, "GET /api/v1/incidents/plr_lab") {
			lookups++
		}
	}
	if lookups != 1 {
		t.Errorf("the incident of one run was read %d times for three notes, want 1", lookups)
	}
}

func TestNoteShowAndConfirm_SayWhenANoteCameFromALabIncident(t *testing.T) {
	g := originFixture(t)
	if out := g.must("", "show", "note_0003"); !strings.Contains(out, "Raised on a fault-injected incident (run plr_lab)") {
		t.Errorf("show:\n%s", out)
	}
	if out := g.must("", "show", "note_0002"); strings.Contains(out, "fault-injected") {
		t.Errorf("a note from a real incident says nothing of the kind:\n%s", out)
	}
	out := g.must(lead, "confirm", "note_0003")
	if !strings.Contains(out, "raised on a fault-injected incident") || !strings.Contains(out, "will reach real playbook versions") {
		t.Errorf("confirming a lab-derived note is a decision, and says what it does:\n%s", out)
	}
	if out := g.must(lead, "confirm", "note_0002"); strings.Contains(out, "fault-injected") {
		t.Errorf("confirming a real note says nothing about lab incidents:\n%s", out)
	}
}
