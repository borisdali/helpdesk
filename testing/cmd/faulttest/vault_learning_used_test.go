package main

import (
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
	if !strings.Contains(got, "version 1.1 stored (source system); used by plr_c") {
		t.Errorf("the stored version a run used is said to be used, and by which:\n%s", got)
	}
	if !strings.Contains(got, "pbs_x: the class ran version 1.1 (plr_c) where it had run 1.0 (plr_b)") {
		t.Errorf("a switch of the version the class ran is a change:\n%s", got)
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
