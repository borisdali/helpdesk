package main

import (
	"fmt"
	neturl "net/url"
	"strings"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// usedNote is a site note as from-trace reports having used it.
type usedNote struct {
	NoteID      string `json:"note_id"`
	Text        string `json:"text"`
	AppliesTo   string `json:"applies_to"`
	ConfirmedBy string `json:"confirmed_by"`
}

func (n usedNote) line() string {
	s := fmt.Sprintf("  %s  %s", n.NoteID, n.Text)
	if n.AppliesTo != "" {
		s += "  (applies to: " + n.AppliesTo + ")"
	}
	return s
}

// suggestUpdateBody is the from-trace request of `vault suggest-update`. no_notes is sent only
// when asked for, so a gateway that does not know the field is not handed it.
func suggestUpdateBody(traceID, outcome, seriesID, version string, noNotes bool) map[string]any {
	body := map[string]any{"trace_id": traceID, "outcome": outcome, "series_id": seriesID, "version": version}
	if noNotes {
		body["no_notes"] = true
	}
	return body
}

// formatNotesSection says what the draft was told by people, so the one reading it can tell a
// draft built with the series' notes from one built from the trace alone. It is printed before
// the warnings so that "built WITHOUT them" is not missed under the draft.
//
// checked is the gateway's notes_checked: nil when the response has none, which is a gateway
// that predates site notes. That is not the same as a series with no notes, and the section
// must not say it is: an older gateway builds the draft without notes that exist, and says
// nothing.
func formatNotesSection(seriesID string, used []usedNote, warnings []string, noNotes bool, checked *bool) string {
	var b strings.Builder
	b.WriteString("--- SITE NOTES ---\n")
	switch {
	case noNotes:
		b.WriteString("Left out (--no-notes): the draft was built from the trace and the active version alone.\n")
	case checked == nil:
		fmt.Fprintf(&b, "This gateway did not say whether it looked for site notes: it predates them (restart or upgrade it).\n")
		fmt.Fprintf(&b, "The draft may have been built WITHOUT notes that exist. See them: faulttest vault note list --series %s\n", seriesID)
	case !*checked:
		b.WriteString("Site notes were not consulted for this draft.\n")
	case len(used) > 0:
		fmt.Fprintf(&b, "The draft was built with %d confirmed note(s) of %s:\n", len(used), seriesID)
		for _, n := range used {
			b.WriteString(n.line() + "\n")
		}
		b.WriteString("Read the draft for a rule for each one before activating. `faulttest vault playbook diff <active> <draft> --judge` checks that for you.\n")
	default:
		fmt.Fprintf(&b, "No confirmed site notes for %s: the draft was built from the trace and the active version alone.\n", seriesID)
		fmt.Fprintf(&b, "  Only a confirmed note is used. A proposed one waits for a dba_lead: faulttest vault note list --series %s\n", seriesID)
		fmt.Fprintf(&b, "  Record what you know about this system with: faulttest vault note add %s \"...\" --operator <you>\n", seriesID)
	}
	if len(warnings) > 0 {
		b.WriteString("\n⚠  About the notes, read before activating:\n")
		for _, w := range warnings {
			fmt.Fprintf(&b, "   • %s\n", w)
		}
	}
	return b.String()
}

// fetchNotesUsedBy reads the notes a playbook version was synthesized with, whatever their
// status is now: a retired note is still what the version was told.
func fetchNotesUsedBy(gatewayURL, apiKey, playbookID string) ([]audit.SiteNote, error) {
	var notes []audit.SiteNote
	if err := getJSON(gatewayURL, apiKey, "/api/v1/fleet/site-notes?used_by="+neturl.QueryEscape(playbookID), &notes); err != nil {
		return nil, err
	}
	return notes, nil
}

// formatDiffNotes lists the notes a version was built with, for `vault diff`: what a person
// reading the diff needs to tell the part that came from a note from the part that did not.
func formatDiffNotes(version string, notes []audit.SiteNote) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Built with %d site note(s):\n", len(notes))
	for _, n := range notes {
		line := fmt.Sprintf("  %s  %s", n.NoteID, n.Text)
		if n.AppliesTo != "" {
			line += "  (applies to: " + n.AppliesTo + ")"
		}
		if n.Status != audit.NoteConfirmed {
			line += "  [now " + n.Status + "]"
		}
		b.WriteString(line + "\n")
	}
	if retiredNow := countStatus(notes, audit.NoteRetired); retiredNow > 0 {
		fmt.Fprintf(&b, "  %d of these no longer confirmed: version %s keeps the rule until a new version replaces it.\n", retiredNow, version)
	}
	return b.String()
}

func countStatus(notes []audit.SiteNote, status string) int {
	n := 0
	for _, note := range notes {
		if note.Status == status {
			n++
		}
	}
	return n
}

// judgeNotes converts site notes to what the judge is given. A redacted note has no words
// left to judge against, so it is left out.
func judgeNotes(notes []audit.SiteNote) []faultlib.PlaybookJudgeNote {
	var out []faultlib.PlaybookJudgeNote
	for _, n := range notes {
		if n.Redacted() {
			continue
		}
		out = append(out, faultlib.PlaybookJudgeNote{NoteID: n.NoteID, Text: n.Text, AppliesTo: n.AppliesTo})
	}
	return out
}
