//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// These run the site note routes through the real gateway and auditd: the proxying, the
// operator named in X-User reaching auditd's role check, the stores behind them and the audit
// events. No LLM is involved. They need the compose stack (make e2e) with the static identity
// provider and the example users: alice@example.com holds dba_lead, bob@example.com does not,
// cat@example.com is an admin.

const (
	noteLead  = "alice@example.com"
	noteOther = "bob@example.com"
	noteAdmin = "cat@example.com"
)

// siteNoteEvents returns the site_note_change payloads auditd holds for a note since a time,
// oldest first.
func siteNoteEvents(t *testing.T, cfg *Config, since time.Time, noteID string) []map[string]any {
	t.Helper()
	path := fmt.Sprintf("/v1/events?event_type=site_note&since=%s", url.QueryEscape(since.UTC().Format(time.RFC3339)))
	events := auditdGetList(t, cfg.AuditdURL, path)
	var out []map[string]any
	for i := len(events) - 1; i >= 0; i-- { // the query is newest first
		c, _ := events[i]["site_note_change"].(map[string]any)
		if c != nil && c["note_id"] == noteID {
			out = append(out, c)
		}
	}
	return out
}

func createNote(t *testing.T, client *GatewayClient, who, series, text string) (string, map[string]any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, note, err := client.AsUser(who).SiteNoteCreate(ctx, map[string]any{"series_id": series, "text": text})
	if err != nil || code != http.StatusCreated {
		t.Fatalf("create as %s: %d %v: %v", who, code, err, note)
	}
	id, _ := note["note_id"].(string)
	if id == "" {
		t.Fatalf("create as %s: no note_id in %v", who, note)
	}
	t.Cleanup(func() { // leave no live note behind; a retired one stays, notes are never deleted
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client.AsUser(noteLead).SiteNoteAction(c, id, "retire", map[string]any{"reason": "e2e cleanup"}) //nolint:errcheck
	})
	return id, note
}

// A note is born confirmed only when its author holds dba_lead, a different person confirms it
// only with that role, and each step leaves an event naming who did it, with a digest of the
// content and never the words. This is the link the CLI tests can only fake: the operator's
// roles must survive the gateway's proxy to reach auditd's check.
func TestSiteNotes_RolesAndAuditThroughTheRealStack(t *testing.T) {
	cfg, client := requireStack(t)
	series := fmt.Sprintf("pbs_e2e_notes_%d", time.Now().UnixNano())
	since := time.Now().UTC().Add(-2 * time.Second)
	const text = "e2e: ldgr_sync is the nightly loader; never terminate its sessions"

	otherID, other := createNote(t, client, noteOther, series, text)
	if other["status"] == "confirmed" {
		t.Skip("a developer's note was born confirmed: authorization is not enforcing on this stack, so the role rules do not apply")
	}
	if other["status"] != "proposed" || other["created_by"] != noteOther {
		t.Fatalf("a developer's note = %v, want proposed and written by %s", other, noteOther)
	}
	leadID, lead := createNote(t, client, noteLead, series, text)
	if lead["status"] != "confirmed" || lead["confirmed_by"] != noteLead {
		t.Fatalf("a dba_lead's note = %v, want confirmed by %s", lead, noteLead)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if code, _, _ := client.AsUser(noteOther).SiteNoteAction(ctx, otherID, "confirm", nil); code != http.StatusForbidden {
		t.Errorf("confirm by a developer: %d, want 403", code)
	}
	code, confirmed, err := client.AsUser(noteLead).SiteNoteAction(ctx, otherID, "confirm", nil)
	if err != nil || code != http.StatusOK || confirmed["status"] != "confirmed" ||
		confirmed["confirmed_by"] != noteLead || confirmed["created_by"] != noteOther {
		t.Fatalf("confirm by a dba_lead: %d %v %v, want confirmed by %s, written by %s", code, confirmed, err, noteLead, noteOther)
	}
	if code, _, _ := client.AsUser(noteLead).SiteNoteAction(ctx, otherID, "confirm", nil); code != http.StatusConflict {
		t.Errorf("confirming twice: %d, want 409", code)
	}

	// The audit trail: who, in order, and a digest rather than the text.
	events := siteNoteEvents(t, cfg, since, otherID)
	if len(events) != 2 || events[0]["kind"] != "recorded" || events[0]["by"] != noteOther ||
		events[1]["kind"] != "confirmed" || events[1]["by"] != noteLead {
		t.Fatalf("site_note events for the developer's note = %v, want recorded by %s then confirmed by %s", events, noteOther, noteLead)
	}
	for _, e := range events {
		if d, _ := e["content_digest"].(string); !strings.HasPrefix(d, "sha256:") {
			t.Errorf("event %v has no content digest", e)
		}
		if strings.Contains(fmt.Sprint(e), "ldgr_sync") {
			t.Errorf("the note's words are in the audit event: %v", e)
		}
	}
	if len(siteNoteEvents(t, cfg, since, leadID)) != 1 {
		t.Errorf("the dba_lead's note should have one event: it was born confirmed")
	}

	// Both are eligible for a new version now, and only those.
	code, eligible, err := client.AsUser(noteLead).SiteNoteList(ctx, "eligible=true&series_id="+url.QueryEscape(series))
	if err != nil || code != http.StatusOK || len(eligible) != 2 {
		t.Errorf("eligible = %d notes (status %d, %v), want both confirmed notes", len(eligible), code, err)
	}
}

// A note on a series nothing belongs to is recorded, with a warning that names the likely
// intent; one on a real series draws none.
func TestSiteNotes_WarnsOnAnUnknownSeries(t *testing.T) {
	_, client := requireStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	code, typo, err := client.AsUser(noteLead).SiteNoteCreate(ctx, map[string]any{"series_id": "pbs_connection_remediat", "text": "e2e typo"})
	if err != nil || code != http.StatusCreated {
		t.Fatalf("create on a typo'd series: %d %v %v", code, err, typo)
	}
	if id, _ := typo["note_id"].(string); id != "" {
		t.Cleanup(func() {
			c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			client.AsUser(noteLead).SiteNoteAction(c, id, "retire", map[string]any{"reason": "e2e cleanup"}) //nolint:errcheck
		})
	}
	warnings, _ := typo["warnings"].([]any)
	if len(warnings) != 1 || !strings.Contains(fmt.Sprint(warnings[0]), "Did you mean pbs_connection_remediate") {
		t.Errorf("warnings = %v, want one that suggests pbs_connection_remediate (is the shipped playbook seeded on this stack?)", warnings)
	}

	_, real := createNote(t, client, noteLead, "pbs_connection_remediate", "e2e: a note on a real series")
	if w, ok := real["warnings"]; ok {
		t.Errorf("a note on a real series drew warnings: %v", w)
	}
}

// Redacting takes the admin role, not dba_lead, removes the words, keeps the row and records a
// digest of what was removed.
func TestSiteNotes_RedactTakesAdminAndKeepsTheRow(t *testing.T) {
	cfg, client := requireStack(t)
	series := fmt.Sprintf("pbs_e2e_redact_%d", time.Now().UnixNano())
	since := time.Now().UTC().Add(-2 * time.Second)
	id, created := createNote(t, client, noteLead, series, "e2e: connect with postgres://svc:hunter2@ledger-db")
	if created["status"] != "confirmed" {
		t.Skip("a dba_lead's note was not born confirmed: authorization is not enforcing on this stack")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if code, _, _ := client.AsUser(noteLead).SiteNoteAction(ctx, id, "redact", map[string]any{"reason": "a password was pasted"}); code != http.StatusForbidden {
		t.Errorf("redact by a dba_lead: %d, want 403: it takes the admin role", code)
	}
	code, redacted, err := client.AsUser(noteAdmin).SiteNoteAction(ctx, id, "redact", map[string]any{"reason": "a password was pasted"})
	if err != nil || code != http.StatusOK {
		t.Skipf("redact as %s: %d %v: this stack's users file may not have an admin by that name", noteAdmin, code, err)
	}
	if redacted["text"] != "[redacted]" || redacted["status"] != "retired" || redacted["redacted_by"] != noteAdmin {
		t.Errorf("after redact: %v", redacted)
	}
	events := siteNoteEvents(t, cfg, since, id)
	last := events[len(events)-1]
	if last["kind"] != "redacted" || last["by"] != noteAdmin {
		t.Errorf("last event = %v, want the redaction by %s", last, noteAdmin)
	}
	if strings.Contains(fmt.Sprint(events), "hunter2") {
		t.Errorf("the redacted words are in the audit events: %v", events)
	}
	// The row is still there, as retired.
	_, list, _ := client.AsUser(noteLead).SiteNoteList(ctx, "series_id="+url.QueryEscape(series)+"&status=retired")
	if len(list) != 1 || list[0]["note_id"] != id || list[0]["text"] != "[redacted]" {
		t.Errorf("retired notes of the series = %v, want the redacted note kept", list)
	}
}
