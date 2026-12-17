package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// Each run records the version of its series it started with. So a version stored in a class's
// window is not offered as a possible cause unless a run of the class used it: on the real
// postmortem of plr_9acc1696 a triage version was stored in the window and listed as a change,
// and a model wrote causes around it, though both runs of the class had used another version.

func usedGroup(base time.Time, used ...map[string]string) recurrenceGroup {
	g := recurrenceGroup{Attribution: "pitr-plan-feasible"}
	for i, u := range used {
		g.Occurrences = append(g.Occurrences, occurrence{
			RunID: "plr_" + string(rune('a'+i)), At: base.Add(time.Duration(i) * 24 * time.Hour),
			Series: []string{"pbs_x"}, Used: u,
		})
	}
	return g
}

func versionsSource(vs ...playbookRef) changeSources {
	return changeSources{
		Versions:    func(string) ([]playbookRef, error) { return vs, nil },
		SeriesNotes: func(string) ([]audit.SiteNote, error) { return nil, nil },
	}
}

func changeTexts(cs changeSet) string {
	var all []string
	for _, it := range cs.Items {
		all = append(all, it.What)
	}
	return strings.Join(all, "\n")
}

func TestRecurrenceChanges_AVersionNoRunUsedIsSaidToBeUnused(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	g := usedGroup(base, map[string]string{"pbs_x": "pb_used"}, map[string]string{"pbs_x": "pb_used"})
	cs := recurrenceChanges(g, versionsSource(
		playbookRef{PlaybookID: "pb_used", Version: "1.0", CreatedAt: base.Add(-time.Hour)},
		playbookRef{PlaybookID: "pb_other", Version: "", Source: "generated", CreatedAt: base.Add(time.Hour)}, // stored in the window
	))
	got := changeTexts(cs)
	if !strings.Contains(got, "version pb_other stored (source generated); no run of this class used it") {
		t.Errorf("a version no run used should say so:\n%s", got)
	}
	if strings.Contains(got, "the class ran version") {
		t.Errorf("both occurrences ran one version: nothing switched:\n%s", got)
	}
	for _, nr := range cs.NotRecorded {
		if strings.Contains(nr, "which version") {
			t.Errorf("every run recorded its version, so that is not a gap: %q", nr)
		}
	}
}

func TestRecurrenceChanges_AVersionARunUsedIsSaidToBeUsedAndASwitchIsListed(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	g := usedGroup(base,
		map[string]string{"pbs_x": "pb_old"}, map[string]string{"pbs_x": "pb_old"}, map[string]string{"pbs_x": "pb_new"})
	cs := recurrenceChanges(g, versionsSource(
		playbookRef{PlaybookID: "pb_old", Version: "1.0", CreatedAt: base.Add(-time.Hour)},
		playbookRef{PlaybookID: "pb_new", Version: "1.1", Source: "system", CreatedAt: base.Add(30 * time.Hour)},
	))
	got := changeTexts(cs)
	if !strings.Contains(got, "version 1.1 (pb_new) stored (source system); used by plr_c") {
		t.Errorf("the stored version a run used is said to be used, and by which:\n%s", got)
	}
	if !strings.Contains(got, "pbs_x: the class ran version 1.1 (pb_new) in plr_c where it had run 1.0 (pb_old) in plr_b") {
		t.Errorf("a switch of the version the class ran is a change:\n%s", got)
	}
}

// The real postmortem of plr_ad4c7712: two drafts of a series were both labelled 1.2, one used by a run
// and one used by none. Their lines differed only by "used" and the time, and the switch line named no id.
func TestRecurrenceChanges_TwoVersionsWithOneLabelCanBeToldApart(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	g := usedGroup(base, map[string]string{"pbs_x": "pb_one"}, map[string]string{"pbs_x": "pb_two"})
	cs := recurrenceChanges(g, versionsSource(
		playbookRef{PlaybookID: "pb_one", Version: "1.1", CreatedAt: base.Add(-time.Hour)},
		playbookRef{PlaybookID: "pb_unused", Version: "1.2", Source: "generated", CreatedAt: base.Add(time.Hour)},
		playbookRef{PlaybookID: "pb_two", Version: "1.2", Source: "generated", CreatedAt: base.Add(2 * time.Hour)},
	))
	got := changeTexts(cs)
	for _, want := range []string{
		"version 1.2 (pb_unused) stored (source generated); no run of this class used it",
		"version 1.2 (pb_two) stored (source generated); used by plr_b",
		"the class ran version 1.2 (pb_two) in plr_b where it had run 1.1 (pb_one) in plr_a",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
}

// The version is said to be built with the note, not only used and not only a note confirmed.
func TestRecurrenceChanges_AVersionIsSaidToBeBuiltWithItsNotes(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	g := usedGroup(base, map[string]string{"pbs_x": "pb_old"}, map[string]string{"pbs_x": "pb_new"})
	src := versionsSource(
		playbookRef{PlaybookID: "pb_old", Version: "1.1", CreatedAt: base.Add(-time.Hour)},
		playbookRef{PlaybookID: "pb_new", Version: "1.2", Source: "generated", CreatedAt: base.Add(time.Hour)},
	)
	src.NotesUsedBy = func(id string) ([]audit.SiteNote, error) {
		if id != "pb_new" {
			return nil, nil
		}
		return []audit.SiteNote{
			{NoteID: "note_pm", Source: audit.NotePostmortem, RunID: "plr_old", Text: "took 2m against 1s"},
			{NoteID: "note_gone", Source: audit.NoteGateFlag, RunID: "plr_g", Text: "secret", Status: audit.NoteRetired, RedactedAt: base},
		}, nil
	}
	got := changeTexts(recurrenceChanges(g, src))
	for _, want := range []string{
		`pbs_x: version 1.2 (pb_new) was built with site note note_pm (from the postmortem of run plr_old): "took 2m against 1s"`,
		`was built with site note note_gone`,
		`"[text removed]"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "secret") {
		t.Errorf("a redacted note's words must not appear:\n%s", got)
	}
	if strings.Contains(got, "pb_old) was built with") {
		t.Errorf("a version with no notes has no built-with line:\n%s", got)
	}

	// A read that fails is a gap named as one, not a version with no notes.
	src.NotesUsedBy = func(string) ([]audit.SiteNote, error) { return nil, fmt.Errorf("auditd is down") }
	cs := recurrenceChanges(g, src)
	var gap bool
	for _, nr := range cs.NotRecorded {
		if strings.Contains(nr, "could not be read") && strings.Contains(nr, "auditd is down") {
			gap = true
		}
	}
	if !gap {
		t.Errorf("a failed read of the notes should be a stated gap: %v", cs.NotRecorded)
	}
}

// On the real runs 2 and 3 of a new version the "what changed" section said "No change on record in this
// window" (nothing had changed since run 1) and nothing in the report said which version ran. The timeline
// now says it, every time, from what the runs recorded.
func TestPostmortemHead_TheTimelineSaysWhichVersionEachHopRan(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	got := postmortemHead(postmortemInput{N: n, Ran: map[string]string{
		"pbs_restore": "1.2 (pb_859ecf2b)", "pbs_triage": "1.5 (pb_29681f0f)",
	}})
	for _, want := range []string{
		"- Triage: pbs_triage version 1.5 (pb_29681f0f) (run plr_b3)",
		"- Remediation: pbs_restore version 1.2 (pb_859ecf2b) (run plr_b3r), resolved",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("timeline lacks %q:\n%s", want, got)
		}
	}
	// Nothing recorded: the line is as it was, and does not invent a version.
	bare := postmortemHead(postmortemInput{N: n})
	if strings.Contains(bare, " version ") && strings.Contains(bare, "- Remediation: pbs_restore version") {
		t.Errorf("no version was recorded, none may be shown:\n%s", bare)
	}
	if !strings.Contains(bare, "- Remediation: pbs_restore (run plr_b3r)") {
		t.Errorf("the timeline line should be unchanged when no version is known:\n%s", bare)
	}
}

func TestRanVersions_NamesTheVersionEachSeriesRanWith(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	o := occurrence{RunID: "plr_a", At: base, Series: []string{"pbs_x", "pbs_y"}, Used: map[string]string{"pbs_x": "pb_two", "pbs_y": "pb_unknown"}}
	got := ranVersions(o, versionsSource(
		playbookRef{PlaybookID: "pb_one", Version: "1.1"},
		playbookRef{PlaybookID: "pb_two", Version: "1.2"},
	))
	if got["pbs_x"] != "1.2 (pb_two)" {
		t.Errorf("pbs_x = %q, want the label with the id", got["pbs_x"])
	}
	// A version the vault cannot name is still named by its id: it ran, whatever its label.
	if got["pbs_y"] != "pb_unknown" {
		t.Errorf("pbs_y = %q, want the id alone", got["pbs_y"])
	}
	if got := ranVersions(occurrence{RunID: "plr_b"}, versionsSource()); len(got) != 0 {
		t.Errorf("an occurrence whose runs recorded no version has none to show: %v", got)
	}
}

func TestRecurrenceChanges_RunsThatRecordedNoVersionAreAGapNotAnAbsence(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	vs := versionsSource(playbookRef{PlaybookID: "pb_x1", Version: "1.1", CreatedAt: base.Add(time.Hour)})

	// None recorded: the original gap, and a stored version is not called unused (it is not known).
	none := recurrenceChanges(usedGroup(base, nil, nil), vs)
	if got := changeTexts(none); strings.Contains(got, "no run of this class used it") || strings.Contains(got, "used by") {
		t.Errorf("with no version recorded nothing can be said about use:\n%s", got)
	}
	if !slicesContains(none.NotRecorded, notRecordedVersion) {
		t.Errorf("not recorded = %v, want the version gap", none.NotRecorded)
	}

	// Some recorded: the gap says how many.
	some := recurrenceChanges(usedGroup(base, map[string]string{"pbs_x": "pb_x1"}, nil), vs)
	var found bool
	for _, nr := range some.NotRecorded {
		if strings.Contains(nr, "which version 1 of 2 run(s) of this class used") {
			found = true
		}
	}
	if !found {
		t.Errorf("not recorded = %v, want a line saying 1 of 2 runs recorded no version", some.NotRecorded)
	}
}

func slicesContains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func TestOccurrences_CarryTheVersionEachSeriesRanWith(t *testing.T) {
	base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	inc := resolvedIncident("a", "x", base, 100, false)
	inc.Runs = []audit.RunSpan{
		{RunID: "plr_t", SeriesID: "pbs_t", PlaybookID: "pb_t1", StartedAt: base, CompletedAt: base.Add(time.Minute)},
		{RunID: "plr_r1", SeriesID: "pbs_r", PlaybookID: "pb_r1", StartedAt: base.Add(2 * time.Minute), CompletedAt: base.Add(3 * time.Minute)},
		{RunID: "plr_r2", SeriesID: "pbs_r", PlaybookID: "pb_r2", StartedAt: base.Add(4 * time.Minute), CompletedAt: base.Add(5 * time.Minute)},
		{RunID: "plr_n", SeriesID: "pbs_n", StartedAt: base.Add(6 * time.Minute), CompletedAt: base.Add(7 * time.Minute)}, // recorded none
	}
	g, _ := recurrenceGroups(&audit.IncidentListing{Incidents: []audit.IncidentWithSeries{inc}})
	if len(g) == 0 || len(g[0].Occurrences) == 0 {
		t.Skip("one occurrence is not grouped by this fixture")
	}
	used := g[0].Occurrences[0].Used
	if used["pbs_t"] != "pb_t1" || used["pbs_r"] != "pb_r1" {
		t.Errorf("used = %v, want the first run of each series to give its version", used)
	}
	if _, ok := used["pbs_n"]; ok {
		t.Errorf("a run with no version recorded leaves its series out: %v", used)
	}
}
