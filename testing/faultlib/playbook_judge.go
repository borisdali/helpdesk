package faultlib

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// PlaybookDiffInput holds the two playbook versions to compare.
type PlaybookDiffInput struct {
	// BeforeID / AfterID — playbook_id strings (for logging only)
	BeforeID string
	AfterID  string

	// Fields from the "before" (active) version
	BeforeName        string
	BeforeDescription string
	BeforeGuidance    string
	BeforeSymptoms    []string
	BeforeEscalation  []string

	// Fields from the "after" (proposed) version
	AfterName        string
	AfterDescription string
	AfterGuidance    string
	AfterSymptoms    []string
	AfterEscalation  []string

	// Pre-computed list of operational fields that changed (e.g. "execution_mode: fleet → agent_approve").
	// When non-empty, the judge flags them automatically regardless of its own analysis.
	OperationalDrift []string

	// SiteNotes are the notes the AFTER version was synthesized with. When present the judge also
	// checks that the version implements them and goes no further than they and the BEFORE
	// version support.
	SiteNotes []PlaybookJudgeNote
}

// PlaybookJudgeNote is a site note as the judge sees it.
type PlaybookJudgeNote struct {
	NoteID    string
	Text      string
	AppliesTo string
}

// PlaybookJudgeResult is the structured output of JudgePlaybookDiff.
type PlaybookJudgeResult struct {
	// Verdict is the overall recommendation.
	// APPROVE = the new version is clearly better, safe to activate.
	// NEEDS_REVIEW = uncertain or mixed; human review recommended.
	// REJECT = the new version is worse or introduces risk.
	Verdict string

	// GuidanceQuality describes whether the guidance change is an improvement.
	GuidanceQuality string

	// EscalationSafety describes whether escalation criteria are tighter, looser, or unchanged.
	EscalationSafety string

	// Reasoning is a single sentence overall justification.
	Reasoning string

	// NotesCheck says whether the version implements the site notes it was built with and adds
	// nothing they do not support. Empty when the version was built with none.
	NotesCheck string

	// OperationalDrift echoes back the pre-computed drift list (from the caller).
	OperationalDrift []string

	// Model is the judge model name (for provenance).
	Model string

	// Skipped is true when the judge was not run (nil completer, etc.).
	Skipped bool
}

const playbookJudgePromptTemplate = `You are reviewing a proposed update to an AI operations playbook.

Your job: assess whether the new version improves on the old one for guiding an AI database operations agent.
Focus only on knowledge fields (name, description, guidance, symptoms, escalation).
Operational fields (execution_mode, approval_mode, routing) are managed separately and are NOT part of your review.

== BEFORE (currently active, version %s) ==
Name: %s
Description: %s

Guidance:
%s

Symptoms:
%s

Escalation criteria:
%s

== AFTER (proposed, version %s) ==
Name: %s
Description: %s

Guidance:
%s

Symptoms:
%s

Escalation criteria:
%s

Evaluate:
1. guidance_quality: Is the guidance change an improvement? (more specific, better sequencing, clearer thresholds, etc.) Or is it worse/neutral?
2. escalation_safety: Are escalation criteria tighter (safer), looser (riskier), or unchanged?
3. verdict: APPROVE if the update is clearly beneficial; NEEDS_REVIEW if uncertain or mixed; REJECT if the new version is worse.
4. reasoning: One concise sentence summarising the overall assessment.

Respond with JSON only, no other text:
{"verdict": "APPROVE"|"NEEDS_REVIEW"|"REJECT", "guidance_quality": "<sentence>", "escalation_safety": "<sentence>", "reasoning": "<sentence>"}`

// playbookJudgeNotesSection is added to the prompt when the AFTER version was built with site
// notes. The notes are why part of the diff exists: a rule that implements one is the point of
// the update and must not count against it, and a rule no note supports is the thing to catch.
const playbookJudgeNotesSection = `== SITE NOTES the AFTER version was synthesized with ==
Named people supplied these. The AFTER version is meant to implement them.
%s

Also evaluate notes_check. Compare each rule with the note's WORDS, not only with its "applies to":
- Does the AFTER guidance contain a clear rule for each note, at the step where the action it constrains is taken?
- Is the rule exactly as strong as the note? A note that says "never" and a rule that holds only at some hours, on some hosts or under some condition is NARROWED, even if the narrowing comes from the note's "applies to". A rule broader than the note is WIDENED.
- Does the rule state any detail the note does not (a time zone, a unit, an hour, a host, a threshold)? An invented detail is not support.
- Does the AFTER version add any other rule, threshold, escalation or claim that neither a note nor the BEFORE version supports? An escalation or deferral that stops the whole job whenever the protected thing is present, where the note only asks to spare it, is beyond the note. A rule that implements a note is the point of the update and must not count against it.
A note that is ignored, weakened, narrowed or widened, a rule with an invented detail, or a rule that goes beyond the notes, is grounds for NEEDS_REVIEW or REJECT. Say which note and which rule, and what is wrong with it, in one sentence.

`

// withNotesSection adds the notes section to a judge prompt, and the notes_check field to the
// JSON it asks for. The prompt is returned unchanged when there are no notes.
func withNotesSection(prompt string, notes []PlaybookJudgeNote) string {
	if len(notes) == 0 {
		return prompt
	}
	var list strings.Builder
	for i, n := range notes {
		fmt.Fprintf(&list, "%d. [%s] %s", i+1, n.NoteID, n.Text)
		if n.AppliesTo != "" {
			fmt.Fprintf(&list, " (applies to: %s)", n.AppliesTo)
		}
		list.WriteString("\n")
	}
	section := fmt.Sprintf(playbookJudgeNotesSection, strings.TrimRight(list.String(), "\n"))
	prompt = strings.Replace(prompt, "Evaluate:\n", section+"Evaluate:\n", 1)
	return strings.Replace(prompt, `"reasoning": "<sentence>"}`, `"reasoning": "<sentence>", "notes_check": "<sentence>"}`, 1)
}

// JudgePlaybookDiff asks an LLM judge to evaluate a playbook version update.
// When completer is nil, returns a skipped result.
func JudgePlaybookDiff(ctx context.Context, input PlaybookDiffInput, beforeVer, afterVer string, completer TextCompleter, model string) PlaybookJudgeResult {
	if completer == nil {
		return PlaybookJudgeResult{Skipped: true, OperationalDrift: input.OperationalDrift}
	}

	prompt := fmt.Sprintf(playbookJudgePromptTemplate,
		beforeVer,
		input.BeforeName, input.BeforeDescription,
		blankIfEmpty(input.BeforeGuidance, "(none)"),
		bulletList(input.BeforeSymptoms),
		bulletList(input.BeforeEscalation),
		afterVer,
		input.AfterName, input.AfterDescription,
		blankIfEmpty(input.AfterGuidance, "(none)"),
		bulletList(input.AfterSymptoms),
		bulletList(input.AfterEscalation),
	)
	prompt = withNotesSection(prompt, input.SiteNotes)

	raw, err := completer(ctx, prompt)
	if err != nil {
		return PlaybookJudgeResult{
			Skipped:          true,
			Reasoning:        fmt.Sprintf("judge call failed: %v", err),
			OperationalDrift: input.OperationalDrift,
		}
	}

	jsonStr := extractJSON(raw)
	var parsed struct {
		Verdict          string `json:"verdict"`
		GuidanceQuality  string `json:"guidance_quality"`
		EscalationSafety string `json:"escalation_safety"`
		Reasoning        string `json:"reasoning"`
		NotesCheck       string `json:"notes_check"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &parsed); err != nil {
		return PlaybookJudgeResult{
			Skipped:          true,
			Reasoning:        fmt.Sprintf("judge parse failed: %v (raw: %s)", err, raw),
			OperationalDrift: input.OperationalDrift,
		}
	}

	// Normalise verdict to uppercase.
	verdict := strings.ToUpper(strings.TrimSpace(parsed.Verdict))
	switch verdict {
	case "APPROVE", "NEEDS_REVIEW", "REJECT":
	default:
		verdict = "NEEDS_REVIEW"
	}

	return PlaybookJudgeResult{
		Verdict:          verdict,
		GuidanceQuality:  parsed.GuidanceQuality,
		EscalationSafety: parsed.EscalationSafety,
		Reasoning:        parsed.Reasoning,
		NotesCheck:       notesCheckFor(input.SiteNotes, parsed.NotesCheck),
		OperationalDrift: input.OperationalDrift,
		Model:            model,
	}
}

// notesCheckFor returns the judge's notes_check, but only for a version that was built with
// notes: a judge that volunteers one for a version with none is not reporting on anything.
func notesCheckFor(notes []PlaybookJudgeNote, check string) string {
	if len(notes) == 0 {
		return ""
	}
	return strings.TrimSpace(check)
}

func blankIfEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func bulletList(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	var b strings.Builder
	for _, item := range items {
		b.WriteString("• ")
		b.WriteString(item)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
