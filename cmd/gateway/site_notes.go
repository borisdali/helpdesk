package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// SiteNoteRef is a site note as from-trace reports having used it: enough to read the
// answer without a second call, never more than the note's own words.
type SiteNoteRef struct {
	NoteID      string `json:"note_id"`
	Text        string `json:"text"`
	AppliesTo   string `json:"applies_to,omitempty"`
	ConfirmedBy string `json:"confirmed_by,omitempty"`
}

// fetchEligibleSiteNotes reads the confirmed, unexpired notes of a series from auditd: what a
// new version of the series may be synthesized with.
func (g *Gateway) fetchEligibleSiteNotes(ctx context.Context, seriesID string) ([]audit.SiteNote, error) {
	if g.auditURL == "" {
		return nil, fmt.Errorf("auditd not configured")
	}
	u := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/site-notes?eligible=true&series_id=" + neturl.QueryEscape(seriesID)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var notes []audit.SiteNote
	if err := json.Unmarshal(body, &notes); err != nil {
		return nil, fmt.Errorf("decoding site notes: %w", err)
	}
	return notes, nil
}

// recordSiteNoteUses tells auditd which notes a draft was synthesized with, so the link is
// kept and a site_note "used" event is written for each. user is the person who asked for the
// draft. It returns the first failure after trying every note, so one failure does not hide
// the others.
func (g *Gateway) recordSiteNoteUses(ctx context.Context, notes []audit.SiteNote, playbookID, user string) error {
	var first error
	for _, n := range notes {
		body, _ := json.Marshal(map[string]string{"playbook_id": playbookID})
		u := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/site-notes/" + neturl.PathEscape(n.NoteID) + "/uses"
		reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, u, bytes.NewReader(body))
		if err != nil {
			cancel()
			if first == nil {
				first = err
			}
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		if g.auditAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
		}
		if user != "" {
			req.Header.Set("X-User", user)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			io.Copy(io.Discard, resp.Body) //nolint:errcheck
			resp.Body.Close()
			if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("auditd returned %d recording the use of %s", resp.StatusCode, n.NoteID)
			}
		}
		cancel()
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}

func siteNoteRefs(notes []audit.SiteNote) []SiteNoteRef {
	var out []SiteNoteRef
	for _, n := range notes {
		out = append(out, SiteNoteRef{NoteID: n.NoteID, Text: n.Text, AppliesTo: n.AppliesTo, ConfirmedBy: n.ConfirmedBy})
	}
	return out
}

// siteNotesPromptBlock is what the update prompt says about the notes. The notes are the one
// source of knowledge the active playbook and the trace cannot give, and the rules say how
// far to take them: every note becomes a rule, none is widened, and nothing else is added.
//
// The last rule matters for what a note forbids. "Never terminate ldgr_sync's sessions" must
// not turn into "escalate every connection overload": the right rule is to do the job on
// everything else and spare what the note names, escalating only when the job cannot be done
// without touching it.
func siteNotesPromptBlock(notes []audit.SiteNote) string {
	var b strings.Builder
	b.WriteString("SITE NOTES (what named people know about the system this database serves. Neither the active playbook nor the trace can tell you this):\n")
	for i, n := range notes {
		fmt.Fprintf(&b, "%d. [%s, confirmed by %s] %s\n", i+1, n.NoteID, orUnknown(n.ConfirmedBy), n.Text)
		if n.AppliesTo != "" {
			fmt.Fprintf(&b, "   applies to: %s\n", n.AppliesTo)
		}
	}
	b.WriteString(`
How to use the site notes: follow these exactly.
A. Treat every note as authoritative. Do not weaken, contradict or reinterpret one.
B. Put a rule for each note into the guidance, at the step where the action it constrains is taken, written as an instruction to the agent that names the specifics (application names, hosts, schedules) exactly as the note does. End each such rule with "(site note <note_id>)".
C. Keep each note's scope exactly: its words, and its "applies to" when it has one, are the whole of it. Carry them as written. Do not widen the rule to cases the note does not mention, and do not narrow it: a note that says "never" is not a rule for some hours or some hosts because its "applies to" names a schedule or a server. Add no detail the note does not give: no time zone, unit, hour, host, threshold or condition. A note with no "applies to" holds everywhere this playbook is used and at every hour, so write its rule without a condition.
D. Do not add any rule, threshold or claim that comes from no note and from neither the existing guidance nor the trace. The notes are the only new knowledge you are given.
E. Where a note forbids acting on something, still do the job on everything else the guidance covers and spare only what the note names, using the tool's own means to exclude it when the tool has one. Do not write an escalation or deferral criterion whose effect is to stop the whole job whenever the protected thing is present, unless the note itself says to escalate. Escalate only when the job cannot be done without touching what the note protects.
F. Write each rule so that it can be followed with only what the agent's tools show and accept. If a note names something the tools do not show (an application, a host), do not tell the agent to look it up or cross-reference it: tell it to pass the name to the tool argument that spares or targets it.`)
	return b.String()
}

func orUnknown(s string) string {
	if s == "" {
		return "an unnamed person"
	}
	return s
}

// updatePromptTrailer is the last instruction of the update prompt. The notes go before it:
// a block after "Respond with YAML only" would read as an afterthought to it.
const updatePromptTrailer = "Respond with YAML only"

// withSiteNotes inserts the notes block into an update prompt, before its closing
// instruction. With no notes the prompt is returned untouched, byte for byte.
func withSiteNotes(prompt string, notes []audit.SiteNote) string {
	if len(notes) == 0 {
		return prompt
	}
	block := siteNotesPromptBlock(notes)
	if i := strings.LastIndex(prompt, updatePromptTrailer); i >= 0 {
		return prompt[:i] + block + "\n\n" + prompt[i:]
	}
	return prompt + "\n\n" + block
}
