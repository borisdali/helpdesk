package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

var (
	t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t1 = t0.Add(48 * time.Hour)
	t2 = t0.Add(96 * time.Hour)
)

func stubSources() changeSources {
	versions := []playbookRef{
		{PlaybookID: "pb_v1", SeriesID: "pbs_x", Version: "1.0", Source: "system", CreatedAt: t0},
		{PlaybookID: "pb_v2", SeriesID: "pbs_x", Version: "1.1", Source: "system", CreatedAt: t1, JudgeVerdict: "APPROVE", JudgeModel: "judge-m"},
		{PlaybookID: "pb_v3", SeriesID: "pbs_x", Version: "1.2", Source: "manual", CreatedAt: t2},
	}
	texts := map[string]*diffPlaybook{
		"pb_v1": {Guidance: "a\nb", ExecutionMode: "agent"},
		"pb_v2": {Guidance: "a\nb\nc", ExecutionMode: "agent"},
		"pb_v3": {Guidance: "a\nb\nc\nd", ExecutionMode: "agent"},
	}
	return changeSources{
		Versions: func(string) ([]playbookRef, error) { return versions, nil },
		Playbook: func(id string) (*diffPlaybook, error) { return texts[id], nil },
		NotesUsedBy: func(id string) ([]audit.SiteNote, error) {
			if id == "pb_v3" {
				return []audit.SiteNote{{NoteID: "note_1", Text: "never kill ldgr_sync", Status: audit.NoteConfirmed, ConfirmedAt: t2}}, nil
			}
			return nil, nil
		},
		SeriesNotes: func(string) ([]audit.SiteNote, error) { return nil, nil },
	}
}

func loopBetween(from, to string) playbookLoop {
	return playbookLoop{SeriesID: "pbs_x", Baseline: &versionStats{Version: from}, Latest: &versionStats{Version: to}}
}

func TestPlaybookChanges_ListsEachVersionAfterTheBaselineWithItsNotes(t *testing.T) {
	cs := playbookChanges(loopBetween("1.0", "1.2"), stubSources())
	if cs.Scope != "pbs_x, 1.0 → 1.2" {
		t.Errorf("scope = %q", cs.Scope)
	}
	refs := cs.Refs()
	for _, want := range []string{"pb_v2", "pb_v3", "note_1"} {
		if !refs[want] {
			t.Errorf("refs %v lack %s", refs, want)
		}
	}
	if refs["pb_v1"] {
		t.Error("the baseline itself is not a change")
	}
	text := formatChangeSet(cs)
	for _, want := range []string{"guidance: +1 −0 lines", "judge APPROVE by judge-m", "built with site note note_1", "never kill ldgr_sync", "None is shown to be", notRecordedModel} {
		if !strings.Contains(text, want) {
			t.Errorf("section lacks %q:\n%s", want, text)
		}
	}
}

func TestPlaybookChanges_ReadFailuresAreSaidNotHidden(t *testing.T) {
	src := stubSources()
	src.Playbook = func(string) (*diffPlaybook, error) { return nil, errors.New("gateway returned 500") }
	src.NotesUsedBy = func(string) ([]audit.SiteNote, error) { return nil, errors.New("notes down") }
	cs := playbookChanges(loopBetween("1.0", "1.1"), src)
	text := formatChangeSet(cs)
	if !strings.Contains(text, "could not be compared") || !strings.Contains(text, "notes down") {
		t.Errorf("failures not reported:\n%s", text)
	}

	src.Versions = func(string) ([]playbookRef, error) { return nil, errors.New("no versions") }
	cs = playbookChanges(loopBetween("1.0", "1.1"), src)
	if len(cs.Items) != 0 || !strings.Contains(formatChangeSet(cs), "no versions") {
		t.Errorf("version failure: %+v", cs)
	}
}

func TestPlaybookChanges_NoBaselineIsAnEmptySet(t *testing.T) {
	cs := playbookChanges(playbookLoop{SeriesID: "pbs_x"}, stubSources())
	if len(cs.Items) != 0 {
		t.Errorf("items without a comparison: %+v", cs.Items)
	}
}

func group(series ...string) recurrenceGroup {
	return recurrenceGroup{Attribution: "bloat", Occurrences: []occurrence{
		{RunID: "plr_a", At: t0, Series: series},
		{RunID: "plr_b", At: t1, Series: series},
		{RunID: "plr_c", At: t2, Series: series},
	}}
}

func TestRecurrenceChanges_OnlyWhatFallsInTheWindow(t *testing.T) {
	src := stubSources()
	src.Versions = func(string) ([]playbookRef, error) {
		return []playbookRef{
			{PlaybookID: "pb_old", Version: "1.0", CreatedAt: t0.Add(-24 * time.Hour)}, // before
			{PlaybookID: "pb_in", Version: "1.1", CreatedAt: t1},                       // inside
			{PlaybookID: "pb_late", Version: "1.2", CreatedAt: t2.Add(24 * time.Hour)}, // after
		}, nil
	}
	src.SeriesNotes = func(string) ([]audit.SiteNote, error) {
		return []audit.SiteNote{
			{NoteID: "note_in", Text: "x", ConfirmedAt: t1},
			{NoteID: "note_out", Text: "y", ConfirmedAt: t2.Add(72 * time.Hour)},
			{NoteID: "note_red", Text: "[redacted]", ConfirmedAt: t0.Add(-time.Hour), RedactedAt: t1.Add(time.Hour)},
		}, nil
	}
	cs := recurrenceChanges(group("pbs_x"), src)
	refs := cs.Refs()
	for _, want := range []string{"pb_in", "note_in", "note_red"} {
		if !refs[want] {
			t.Errorf("window lacks %s: %v", want, refs)
		}
	}
	for _, not := range []string{"pb_old", "pb_late", "note_out"} {
		if refs[not] {
			t.Errorf("window wrongly has %s", not)
		}
	}
	text := formatChangeSet(cs)
	if !strings.Contains(text, notRecordedVersion) || !strings.Contains(text, "[text removed]") {
		t.Errorf("section lacks the version gap or the redaction mask:\n%s", text)
	}
}

func TestRecurrenceChanges_NothingOnRecordIsStatedAsSuch(t *testing.T) {
	src := stubSources()
	src.Versions = func(string) ([]playbookRef, error) { return nil, nil }
	cs := recurrenceChanges(group("pbs_x"), src)
	text := formatChangeSet(cs)
	if !strings.Contains(text, "No change on record in this window.") || !strings.Contains(text, "Not on record, so not listed") {
		t.Errorf("an empty window must say none recorded and what is unrecorded:\n%s", text)
	}
}

func TestRecurrenceChanges_UsesOnlyTheSeriesTheRunsUsed(t *testing.T) {
	var asked []string
	src := stubSources()
	src.Versions = func(s string) ([]playbookRef, error) { asked = append(asked, s); return nil, nil }
	src.SeriesNotes = func(s string) ([]audit.SiteNote, error) { return nil, nil }
	recurrenceChanges(group("pbs_b", "pbs_a", "pbs_a"), src)
	if strings.Join(asked, ",") != "pbs_a,pbs_b" {
		t.Errorf("series asked = %v, want each once, sorted", asked)
	}
}

// ── hypotheses ──────────────────────────────────────────────────────────────

var allowedIDs = map[string]bool{"pb_v2": true, "note_1": true, "plr_a": true}

func TestParseHypotheses_KeepsOnlyThoseThatCiteSomethingReal(t *testing.T) {
	raw := "Here you go:\n```json\n" + `{"hypotheses":[
	  {"claim":"the new rule may make the agent more cautious","cites":["note_1","pb_v2"],"test":"certify 1.1 against 1.2"},
	  {"claim":"no citation at all","cites":[],"test":"t"},
	  {"claim":"cites an id that does not exist","cites":["pb_invented"],"test":"t"},
	  {"claim":"one real, one invented","cites":["note_1","pb_invented"],"test":"t"},
	  {"claim":"no test","cites":["note_1"],"test":"  "}
	]}` + "\n```"
	kept, dropped, err := parseHypotheses(raw, allowedIDs)
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 || kept[0].Claim != "the new rule may make the agent more cautious" {
		t.Errorf("kept = %+v", kept)
	}
	if dropped != 4 {
		t.Errorf("dropped = %d, want 4", dropped)
	}
}

func TestParseHypotheses_CapsAtThree(t *testing.T) {
	h := `{"claim":"c","cites":["note_1"],"test":"t"}`
	kept, dropped, err := parseHypotheses(`{"hypotheses":[`+strings.Join([]string{h, h, h, h, h}, ",")+`]}`, allowedIDs)
	if err != nil || len(kept) != maxHypotheses || dropped != 2 {
		t.Errorf("kept %d dropped %d err %v, want %d kept, 2 dropped", len(kept), dropped, err, maxHypotheses)
	}
}

func TestParseHypotheses_GarbageIsAnErrorAndEmptyIsFine(t *testing.T) {
	if _, _, err := parseHypotheses("I think it was the model.", allowedIDs); err == nil {
		t.Error("prose with no JSON must be an error")
	}
	kept, dropped, err := parseHypotheses(`{"hypotheses":[]}`, allowedIDs)
	if err != nil || len(kept) != 0 || dropped != 0 {
		t.Errorf("empty list: %v %d %v", kept, dropped, err)
	}
}

func TestHypothesize_OffWithoutAModelAndLabelledWhenOn(t *testing.T) {
	cs := changeSet{Scope: "s", Items: []changeItem{{Ref: "note_1", What: "w"}}}
	if got := hypothesize(context.Background(), nil, "", "subj", "loop", cs, nil); got != "" {
		t.Errorf("no completer must print nothing, got %q", got)
	}

	ok := func(context.Context, string) (string, error) {
		return `{"hypotheses":[{"claim":"may be the note","cites":["note_1"],"test":"certify"}]}`, nil
	}
	got := hypothesize(context.Background(), ok, "m1", "subj", "loop", cs, nil)
	for _, want := range []string{hypothesisLabel, "Model: m1", "may be the note", "Rests on: note_1", "To test:  certify"} {
		if !strings.Contains(got, want) {
			t.Errorf("section lacks %q:\n%s", want, got)
		}
	}

	failing := func(context.Context, string) (string, error) { return "", errors.New("quota") }
	got = hypothesize(context.Background(), failing, "m1", "subj", "loop", cs, nil)
	if !strings.Contains(got, hypothesisLabel) || !strings.Contains(got, "quota") {
		t.Errorf("a failed call must still print the label and the reason:\n%s", got)
	}

	none := func(context.Context, string) (string, error) {
		return `{"hypotheses":[{"claim":"c","cites":["pb_invented"],"test":"t"}]}`, nil
	}
	got = hypothesize(context.Background(), none, "m1", "subj", "loop", cs, nil)
	if !strings.Contains(got, "no hypothesis that cites a recorded change") || !strings.Contains(got, "1 proposed hypothesis(es) were discarded") {
		t.Errorf("a discarded hypothesis must be reported:\n%s", got)
	}
}

func TestHypothesisPrompt_GivesOnlyTheRecordAndTheIdsItMayCite(t *testing.T) {
	cs := changeSet{Scope: "s", Items: []changeItem{{Ref: "note_1", At: t1, What: "a note was confirmed"}}, NotRecorded: []string{notRecordedModel}}
	p := buildHypothesisPrompt("recurrence of bloat", "FIRST 51s LATER 1m16s", cs, []string{"plr_a"})
	for _, want := range []string{"[note_1]", "a note was confirmed", "FIRST 51s", "plr_a", notRecordedModel, "A hypothesis with no citation will be discarded", "never as a cause"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}
