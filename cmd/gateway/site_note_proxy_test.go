package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The site note routes are proxies to auditd, which owns the rules (who may confirm, when a
// note is born confirmed). What matters here is what reaches it (path, body, query, the
// caller's X-User, since the role check is made against that person) and that its answer,
// refusals included, comes back unchanged.
func TestProxy_SiteNotesForwardPathBodyQueryAndCaller(t *testing.T) {
	cases := []struct {
		name, method, path, body, wantPath, wantQuery string
	}{
		{"create", "POST", "/api/v1/fleet/site-notes", `{"series_id":"s","text":"t"}`, "/v1/fleet/site-notes", ""},
		{"list", "GET", "/api/v1/fleet/site-notes?series_id=pbs_x&eligible=true", "", "/v1/fleet/site-notes", "series_id=pbs_x&eligible=true"},
		{"get", "GET", "/api/v1/fleet/site-notes/note_ab12", "", "/v1/fleet/site-notes/note_ab12", ""},
		{"confirm", "POST", "/api/v1/fleet/site-notes/note_ab12/confirm", "", "/v1/fleet/site-notes/note_ab12/confirm", ""},
		{"retire", "POST", "/api/v1/fleet/site-notes/note_ab12/retire", `{"reason":"gone"}`, "/v1/fleet/site-notes/note_ab12/retire", ""},
		{"redact", "POST", "/api/v1/fleet/site-notes/note_ab12/redact", `{"reason":"a password was pasted"}`, "/v1/fleet/site-notes/note_ab12/redact", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux, seen := proxyHarness(t, http.StatusOK, `{"note_id":"note_ab12"}`)
			req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
			req.Header.Set("X-User", "alice@example.com")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("got %d: %s", rec.Code, rec.Body)
			}
			if seen.method != c.method || seen.path != c.wantPath || seen.query != c.wantQuery {
				t.Errorf("auditd saw %s %s?%s, want %s %s?%s", seen.method, seen.path, seen.query, c.method, c.wantPath, c.wantQuery)
			}
			if seen.body != c.body {
				t.Errorf("body reaching auditd = %q, want %q", seen.body, c.body)
			}
			if seen.user != "alice@example.com" {
				t.Errorf("X-User reaching auditd = %q: the role check and the note's author would be wrong", seen.user)
			}
		})
	}
}

// auditd's refusal is the product's answer, whatever the status.
func TestProxy_SiteNotesPassRefusalsThrough(t *testing.T) {
	cases := []struct {
		name, method, path string
		status             int
		reply              string
	}{
		{"not the confirming role", "POST", "/api/v1/fleet/site-notes/note_1/confirm", http.StatusForbidden, "confirming a site note takes the dba_lead role"},
		{"not the admin role", "POST", "/api/v1/fleet/site-notes/note_1/redact", http.StatusForbidden, "redacting a site note takes the admin role"},
		{"already confirmed", "POST", "/api/v1/fleet/site-notes/note_1/confirm", http.StatusConflict, "site note: transition not allowed from its current status"},
		{"no such note", "GET", "/api/v1/fleet/site-notes/note_nope", http.StatusNotFound, "site note not found"},
		{"invalid", "POST", "/api/v1/fleet/site-notes", http.StatusBadRequest, "site note: text is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux, _ := proxyHarness(t, c.status, c.reply)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(c.method, c.path, strings.NewReader(`{}`)))
			if rec.Code != c.status || !strings.Contains(rec.Body.String(), c.reply) {
				t.Errorf("got %d %q, want auditd's %d %q", rec.Code, rec.Body, c.status, c.reply)
			}
		})
	}
}
