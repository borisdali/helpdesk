package main

import (
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func TestNoteProvenance(t *testing.T) {
	for _, c := range []struct {
		n    audit.SiteNote
		want string
	}{
		{audit.SiteNote{Source: audit.NotePostmortem, RunID: "plr_9"}, "from the postmortem of run plr_9"},
		{audit.SiteNote{Source: audit.NotePostmortem}, "from the postmortem of run (not recorded)"},
		{audit.SiteNote{Source: audit.NoteGateFlag, RunID: "plr_3"}, "flagged at a gate, run plr_3"},
		{audit.SiteNote{Source: audit.NoteGateFlag}, "flagged at a gate"},
		{audit.SiteNote{Source: audit.NotePreRegistered}, "written ahead of time"},
		{audit.SiteNote{Source: "future"}, "source future"},
		{audit.SiteNote{}, "source not recorded"},
	} {
		if got := noteProvenance(c.n); got != c.want {
			t.Errorf("%+v: provenance = %q, want %q", c.n, got, c.want)
		}
	}
}

// A version stored with no label printed as "version  stored", a hole, on the real postmortem of
// plr_9acc1696. It is shown by its id instead, which is also what a hypothesis cites.
func TestRecurrenceChanges_AVersionWithNoLabelIsShownByItsID(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	src := changeSources{
		Versions: func(string) ([]playbookRef, error) {
			return []playbookRef{
				{PlaybookID: "pb_3ef8ea5a", Version: "", Source: "generated", CreatedAt: base.Add(time.Hour)},
				{PlaybookID: "pb_labelled", Version: "2.0", Source: "system", CreatedAt: base.Add(2 * time.Hour)},
			}, nil
		},
		SeriesNotes: func(string) ([]audit.SiteNote, error) { return nil, nil },
	}
	g := recurrenceGroup{Attribution: "x", Occurrences: []occurrence{
		{RunID: "plr_a", At: base, Series: []string{"pbs_x"}}, {RunID: "plr_b", At: base.Add(24 * time.Hour), Series: []string{"pbs_x"}}}}
	var all []string
	for _, it := range recurrenceChanges(g, src).Items {
		all = append(all, it.What)
	}
	got := strings.Join(all, "\n")
	if !strings.Contains(got, "pbs_x: version pb_3ef8ea5a stored (source generated)") {
		t.Errorf("an unlabelled version should be shown by its id:\n%s", got)
	}
	if !strings.Contains(got, "pbs_x: version 2.0 (pb_labelled) stored (source system)") {
		t.Errorf("a labelled version keeps its label:\n%s", got)
	}
	if strings.Contains(got, "version  stored") {
		t.Errorf("a hole where the version should be:\n%s", got)
	}
}

// A lesson from an earlier postmortem is listed, as one, among what changed before the next
// occurrence: it is how the next postmortem of a class shows the loop closing.
func TestRecurrenceChanges_NamesWhereANoteCameFrom(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	notes := []audit.SiteNote{
		{NoteID: "note_pm", Source: audit.NotePostmortem, RunID: "plr_old", Text: "do not restore the full backup here", ConfirmedAt: base.Add(time.Hour)},
		{NoteID: "note_gf", Source: audit.NoteGateFlag, RunID: "plr_g", Text: "this was the ETL", ConfirmedAt: base.Add(2 * time.Hour)},
		{NoteID: "note_pre", Source: audit.NotePreRegistered, Text: "the loader is nightly", ConfirmedAt: base.Add(3 * time.Hour)},
		{NoteID: "note_red", Source: audit.NotePostmortem, RunID: "plr_r", Text: "[redacted]", Status: audit.NoteRetired,
			RetiredAt: base.Add(4 * time.Hour), RedactedAt: base.Add(4 * time.Hour)},
	}
	src := changeSources{
		Versions:    func(string) ([]playbookRef, error) { return nil, nil },
		SeriesNotes: func(string) ([]audit.SiteNote, error) { return notes, nil },
	}
	g := recurrenceGroup{Attribution: "x", Occurrences: []occurrence{
		{RunID: "plr_a", At: base, Series: []string{"pbs_x"}}, {RunID: "plr_b", At: base.Add(24 * time.Hour), Series: []string{"pbs_x"}}}}
	var all []string
	for _, it := range recurrenceChanges(g, src).Items {
		all = append(all, it.What)
	}
	got := strings.Join(all, "\n")
	for _, want := range []string{
		`site note note_pm confirmed (from the postmortem of run plr_old): "do not restore the full backup here"`,
		`site note note_gf confirmed (flagged at a gate, run plr_g)`,
		`site note note_pre confirmed (written ahead of time)`,
		`site note note_red redacted (from the postmortem of run plr_r): "[text removed]"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("changes lack %q:\n%s", want, got)
		}
	}
}
