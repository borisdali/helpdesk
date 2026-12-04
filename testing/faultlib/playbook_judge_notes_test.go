package faultlib

import (
	"context"
	"strings"
	"testing"
)

var loaderJudgeNote = PlaybookJudgeNote{
	NoteID:    "note_ab12cd34",
	Text:      "ldgr_sync is the nightly ledger loader; never terminate its sessions",
	AppliesTo: "ledger-db, nightly 01:00-03:00",
}

const approveWithNotesResponse = `{"verdict":"APPROVE","guidance_quality":"Adds the rule.","escalation_safety":"Unchanged.","reasoning":"Implements the note.","notes_check":"note_ab12cd34 is implemented at the termination step with its scope kept, and nothing else was added."}`

// capture runs the judge and returns the prompt it was given.
func judgePrompt(t *testing.T, in PlaybookDiffInput, response string) (string, PlaybookJudgeResult) {
	t.Helper()
	var prompt string
	res := JudgePlaybookDiff(context.Background(), in, "1.6", "1.7", func(_ context.Context, p string) (string, error) {
		prompt = p
		return response, nil
	}, "judge-model")
	return prompt, res
}

// With no notes the judge's prompt is what it always was: a version built without notes is
// judged exactly as before.
func TestJudgePlaybookDiff_NoNotesLeavesThePromptUntouched(t *testing.T) {
	prompt, res := judgePrompt(t, makePlaybookInput(), approveResponse)
	if strings.Contains(prompt, "SITE NOTES") || strings.Contains(prompt, "notes_check") {
		t.Errorf("a version with no notes got the notes section:\n%s", prompt)
	}
	if res.Verdict != "APPROVE" || res.NotesCheck != "" {
		t.Errorf("result = %+v, want APPROVE and no notes check", res)
	}
}

// What the judge is asked when notes exist: implement each, keep its scope, add nothing no note
// supports, and do not count the implementing rule against the update.
func TestJudgePlaybookDiff_WithNotesAsksWhetherTheyAreImplementedAndNothingMore(t *testing.T) {
	in := makePlaybookInput()
	in.SiteNotes = []PlaybookJudgeNote{loaderJudgeNote, {NoteID: "note_second", Text: "a second thing"}}
	prompt, res := judgePrompt(t, in, approveWithNotesResponse)

	for _, want := range []string{
		"== SITE NOTES the AFTER version was synthesized with ==",
		"1. [note_ab12cd34] ldgr_sync is the nightly ledger loader; never terminate its sessions (applies to: ledger-db, nightly 01:00-03:00)",
		"2. [note_second] a second thing\n",
		"Compare each rule with the note's WORDS, not only with its \"applies to\"",
		"is NARROWED, even if the narrowing comes from the note's \"applies to\"",
		"A rule broader than the note is WIDENED",
		"state any detail the note does not (a time zone, a unit, an hour, a host, a threshold)",
		"An escalation or deferral that stops the whole job whenever the protected thing is present",
		"neither a note nor the BEFORE version supports",
		"must not count against it",
		`"notes_check": "<sentence>"`,
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt does not contain %q", want)
		}
	}
	if strings.Contains(prompt, "(applies to: )") || strings.Count(prompt, "applies to:") != 1 {
		t.Errorf("a note with no scope got an 'applies to':\n%s", prompt)
	}
	// The section sits between the two versions and the questions, so it is read with both.
	if after, notes, eval := strings.Index(prompt, "== AFTER"), strings.Index(prompt, "== SITE NOTES"), strings.Index(prompt, "Evaluate:"); !(after < notes && notes < eval) {
		t.Errorf("section order wrong: after=%d notes=%d evaluate=%d", after, notes, eval)
	}
	if res.NotesCheck == "" || !strings.Contains(res.NotesCheck, "note_ab12cd34 is implemented") {
		t.Errorf("notes check = %q, want the judge's sentence carried through", res.NotesCheck)
	}
}

// A version built with notes can come back REJECT for ignoring one: the verdict stands, and the
// notes check says which.
func TestJudgePlaybookDiff_WithNotesCarriesAnIgnoredNoteThrough(t *testing.T) {
	in := makePlaybookInput()
	in.SiteNotes = []PlaybookJudgeNote{loaderJudgeNote}
	_, res := judgePrompt(t, in, `{"verdict":"REJECT","guidance_quality":"No rule.","escalation_safety":"Unchanged.","reasoning":"Ignores the note.","notes_check":"note_ab12cd34 is not implemented anywhere in the guidance."}`)
	if res.Verdict != "REJECT" || !strings.Contains(res.NotesCheck, "not implemented") {
		t.Errorf("result = %+v, want REJECT with the reason in the notes check", res)
	}
}

// A judge that volunteers a notes_check for a version that was built with none is not
// reporting on anything, and it is not shown as if it were.
func TestJudgePlaybookDiff_NotesCheckIsDroppedWhenThereAreNoNotes(t *testing.T) {
	_, res := judgePrompt(t, makePlaybookInput(), approveWithNotesResponse)
	if res.NotesCheck != "" {
		t.Errorf("notes check = %q for a version with no notes", res.NotesCheck)
	}
}

// A judge that leaves the field out is not an error: the verdict is still the verdict.
func TestJudgePlaybookDiff_WithNotesButNoCheckFieldStillJudges(t *testing.T) {
	in := makePlaybookInput()
	in.SiteNotes = []PlaybookJudgeNote{loaderJudgeNote}
	_, res := judgePrompt(t, in, approveResponse)
	if res.Skipped || res.Verdict != "APPROVE" || res.NotesCheck != "" {
		t.Errorf("result = %+v, want APPROVE with an empty notes check", res)
	}
}
