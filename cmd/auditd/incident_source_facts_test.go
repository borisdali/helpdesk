package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

func patchIncident(t *testing.T, srv *incidentServer, id string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPatch, "/v1/incidents/"+id, bytes.NewReader(b))
	req.SetPathValue("incidentID", id)
	rec := httptest.NewRecorder()
	srv.handleUpdate(rec, req)
	return rec
}

func getIncident(t *testing.T, srv *incidentServer, id string) audit.Incident {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/incidents/"+id, nil)
	req.SetPathValue("incidentID", id)
	rec := httptest.NewRecorder()
	srv.handleGet(rec, req)
	var inc audit.Incident
	if err := json.NewDecoder(rec.Body).Decode(&inc); err != nil {
		t.Fatalf("decode: %v (%s)", err, rec.Body.String())
	}
	return inc
}

func TestIncidentHandlers_SourceFacts_AreStoredReturnedAndKeptByOtherPatches(t *testing.T) {
	srv := newIncidentServer(t)
	inc := &audit.Incident{TraceID: "tr_sf", EntryRunID: "plr_sf"}
	if err := srv.store.Create(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	facts := map[string]any{"server_version": "16.14", "server_major": 16, "database_bytes": 31457280,
		"settings": map[string]string{"max_connections": "100"}, "extensions": []string{"plpgsql"}}
	if rec := patchIncident(t, srv, inc.IncidentID, map[string]any{"source_facts": facts}); rec.Code != http.StatusNoContent {
		t.Fatalf("PATCH = %d: %s", rec.Code, rec.Body.String())
	}
	got := getIncident(t, srv, inc.IncidentID)
	if got.SourceFacts == nil || got.SourceFacts.ServerMajor != 16 || got.SourceFacts.Settings["max_connections"] != "100" {
		t.Fatalf("facts = %+v", got.SourceFacts)
	}
	if rec := patchIncident(t, srv, inc.IncidentID, map[string]any{"status": "resolved"}); rec.Code != http.StatusNoContent {
		t.Fatal(rec.Body.String())
	}
	if again := getIncident(t, srv, inc.IncidentID); again.SourceFacts == nil || again.Status != "resolved" {
		t.Errorf("a patch of the status lost the facts: %+v", again)
	}
}

func TestIncidentHandlers_SourceFacts_AreRefusedWith400NotStoredWhenTheyAreNotFacts(t *testing.T) {
	srv := newIncidentServer(t)
	inc := &audit.Incident{TraceID: "tr_sf2", EntryRunID: "plr_sf2"}
	if err := srv.store.Create(t.Context(), inc); err != nil {
		t.Fatal(err)
	}
	for name, facts := range map[string]map[string]any{
		"a credential in a setting": {"server_version": "16.14", "server_major": 16, "settings": map[string]string{"shared_buffers": "postgres://u:hunter2@h/d"}},
		"a setting off the list":    {"server_version": "16.14", "server_major": 16, "settings": map[string]string{"password_encryption": "scram-sha-256"}},
		"no version":                {"database_bytes": 1},
	} {
		rec := patchIncident(t, srv, inc.IncidentID, map[string]any{"source_facts": facts})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid source_facts") {
			t.Errorf("%s: %d %q, want 400 and the reason", name, rec.Code, rec.Body.String())
		}
	}
	if got := getIncident(t, srv, inc.IncidentID); got.SourceFacts != nil {
		t.Errorf("a refused facts body was stored: %+v", got.SourceFacts)
	}
}
