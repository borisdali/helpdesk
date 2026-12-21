package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// ── passRateOf ────────────────────────────────────────────────────────────

func TestPassRateOf(t *testing.T) {
	tests := []struct {
		name    string
		results []bool
		want    float64
	}{
		{"all pass", []bool{true, true, true}, 1.0},
		{"all fail", []bool{false, false}, 0.0},
		{"half", []bool{true, false, true, false}, 0.5},
		{"one of three", []bool{true, false, false}, 1.0 / 3.0},
		{"empty", []bool{}, 0.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := passRateOf(tt.results)
			if got < tt.want-0.001 || got > tt.want+0.001 {
				t.Errorf("passRateOf(%v) = %.4f, want %.4f", tt.results, got, tt.want)
			}
		})
	}
}

// ── history round-trip ─────────────────────────────────────────────────────

func TestLoadHistory_NotExist(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	runs, err := loadHistory()
	if err != nil {
		t.Fatalf("loadHistory on missing file: %v", err)
	}
	if runs != nil {
		t.Errorf("expected nil runs for missing file, got %v", runs)
	}
}

func TestAppendLoadHistory_RoundTrip(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	report := Report{
		ID:        "run-001",
		Timestamp: "2026-04-16T10:00:00Z",
		Summary:   Summary{Total: 3, Passed: 2, Failed: 1},
		Results: []EvalResult{
			{FailureID: "db-max-connections", FailureName: "Max connections", Passed: true, Score: 0.87, RemediationScore: 1.0},
			{FailureID: "db-lock-contention", FailureName: "Lock contention", Passed: false, Score: 0.43},
		},
	}

	if err := appendHistory(report, "alloydb-on-vm"); err != nil {
		t.Fatalf("appendHistory: %v", err)
	}

	runs, err := loadHistory()
	if err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(runs))
	}

	r := runs[0]
	if r.RunID != "run-001" {
		t.Errorf("RunID = %q, want run-001", r.RunID)
	}
	if r.Target != "alloydb-on-vm" {
		t.Errorf("Target = %q, want alloydb-on-vm", r.Target)
	}
	if r.Total != 3 || r.Passed != 2 {
		t.Errorf("Total=%d, Passed=%d, want 3/2", r.Total, r.Passed)
	}
	if len(r.Results) != 2 {
		t.Fatalf("expected 2 fault results, got %d", len(r.Results))
	}
	if r.Results[0].FailureID != "db-max-connections" || !r.Results[0].Passed {
		t.Errorf("unexpected first result: %+v", r.Results[0])
	}
	if r.Results[0].RemediationScore != 1.0 {
		t.Errorf("RemediationScore = %.2f, want 1.0", r.Results[0].RemediationScore)
	}
}

func TestAppendLoadHistory_Accumulates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	for i, runID := range []string{"run-001", "run-002", "run-003"} {
		report := Report{
			ID:        runID,
			Timestamp: "2026-04-16T10:00:00Z",
			Summary:   Summary{Total: 1, Passed: i % 2},
			Results: []EvalResult{
				{FailureID: "db-test", Passed: i%2 == 0},
			},
		}
		if err := appendHistory(report, "staging-db"); err != nil {
			t.Fatalf("appendHistory run %d: %v", i, err)
		}
	}

	runs, err := loadHistory()
	if err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(runs) != 3 {
		t.Errorf("expected 3 runs, got %d", len(runs))
	}
}

func TestAppendLoadHistory_TargetPersistedAndDistinct(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	targets := []string{"staging-db", "canary-db", "staging-db"}
	for i, target := range targets {
		report := Report{
			ID:        fmt.Sprintf("run-%03d", i),
			Timestamp: "2026-04-16T10:00:00Z",
			Summary:   Summary{Total: 1, Passed: 1},
			Results:   []EvalResult{{FailureID: "db-test", Passed: true}},
		}
		if err := appendHistory(report, target); err != nil {
			t.Fatalf("appendHistory: %v", err)
		}
	}

	runs, err := loadHistory()
	if err != nil {
		t.Fatalf("loadHistory: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("expected 3 runs, got %d", len(runs))
	}

	stagingCount, canaryCount := 0, 0
	for _, r := range runs {
		switch r.Target {
		case "staging-db":
			stagingCount++
		case "canary-db":
			canaryCount++
		}
	}
	if stagingCount != 2 {
		t.Errorf("staging-db runs = %d, want 2", stagingCount)
	}
	if canaryCount != 1 {
		t.Errorf("canary-db runs = %d, want 1", canaryCount)
	}
}

func TestLoadHistory_InvalidJSON(t *testing.T) {
	tmpDir := t.TempDir()
	t.Setenv("HOME", tmpDir)

	// Write invalid JSON to the history file location.
	path := historyFilePath()
	if err := os.MkdirAll(tmpDir+"/.faulttest", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not valid json"), 0644); err != nil {
		t.Fatal(err)
	}

	_, err := loadHistory()
	if err == nil {
		t.Error("expected error for invalid JSON history file, got nil")
	}
}

// ── validatePlaybookExists ─────────────────────────────────────────────────

func TestValidatePlaybookExists_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("series_id") != "pbs_db_conn_pooling" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"playbooks": []map[string]interface{}{
				{"playbook_id": "pb-001", "series_id": "pbs_db_conn_pooling"},
			},
		})
	}))
	defer srv.Close()

	if !validatePlaybookExists(srv.URL, "", "pbs_db_conn_pooling") {
		t.Error("expected true for existing playbook, got false")
	}
}

func TestValidatePlaybookExists_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if validatePlaybookExists(srv.URL, "", "pbs_missing") {
		t.Error("expected false for 404, got true")
	}
}

func TestValidatePlaybookExists_EmptyList(t *testing.T) {
	// Gateway returns 200 with empty playbooks array — playbook is not registered yet.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"playbooks":[]}`))
	}))
	defer srv.Close()

	if validatePlaybookExists(srv.URL, "", "pbs_not_registered") {
		t.Error("expected false for empty list response, got true")
	}
}

func TestValidatePlaybookExists_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	if validatePlaybookExists(srv.URL, "", "pbs_test") {
		t.Error("expected false for 500, got true")
	}
}

func TestValidatePlaybookExists_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"playbooks": []map[string]interface{}{{"playbook_id": "pb-1"}},
		})
	}))
	defer srv.Close()

	validatePlaybookExists(srv.URL, "my-api-key", "pbs_test")
	if gotAuth != "Bearer my-api-key" {
		t.Errorf("Authorization = %q, want Bearer my-api-key", gotAuth)
	}
}

func TestValidatePlaybookExists_NetworkError(t *testing.T) {
	// Point at a port where nothing is listening.
	if validatePlaybookExists("http://127.0.0.1:19999", "", "pbs_test") {
		t.Error("expected false for unreachable server, got true")
	}
}

// ── fetchActivePlaybook ───────────────────────────────────────────────────

func TestFetchActivePlaybook_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("series_id") != "pbs_db_conn_pooling" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"playbooks": []map[string]interface{}{
				{
					"playbook_id": "pb_001",
					"name":        "Connection Pooling",
					"description": "Add PgBouncer",
					"guidance":    "Check max_connections first",
				},
			},
		})
	}))
	defer srv.Close()

	pb, err := fetchActivePlaybook(srv.URL, "", "pbs_db_conn_pooling")
	if err != nil {
		t.Fatalf("fetchActivePlaybook: %v", err)
	}
	if pb.PlaybookID != "pb_001" {
		t.Errorf("playbook_id = %q, want pb_001", pb.PlaybookID)
	}
	if pb.Name != "Connection Pooling" {
		t.Errorf("name = %q, want Connection Pooling", pb.Name)
	}
	if pb.Guidance != "Check max_connections first" {
		t.Errorf("guidance = %q, want Check max_connections first", pb.Guidance)
	}
}

func TestFetchActivePlaybook_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"playbooks": []interface{}{}}) //nolint:errcheck
	}))
	defer srv.Close()

	_, err := fetchActivePlaybook(srv.URL, "", "pbs_missing")
	if err == nil {
		t.Error("expected error for empty playbooks list, got nil")
	}
}

func TestFetchActivePlaybook_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchActivePlaybook(srv.URL, "", "pbs_test")
	if err == nil {
		t.Error("expected error for 500 status, got nil")
	}
}

func TestFetchActivePlaybook_NetworkError(t *testing.T) {
	_, err := fetchActivePlaybook("http://127.0.0.1:19999", "", "pbs_test")
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

func TestFetchActivePlaybook_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
			"playbooks": []map[string]interface{}{{"playbook_id": "pb_x"}},
		})
	}))
	defer srv.Close()

	fetchActivePlaybook(srv.URL, "my-secret", "pbs_test") //nolint:errcheck
	if gotAuth != "Bearer my-secret" {
		t.Errorf("Authorization = %q, want Bearer my-secret", gotAuth)
	}
}

func TestFetchActivePlaybook_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	_, err := fetchActivePlaybook(srv.URL, "", "pbs_test")
	if err == nil {
		t.Error("expected error for invalid JSON, got nil")
	}
}

// ── fetchPlaybookInfo ─────────────────────────────────────────────────────

func TestFetchPlaybookVersion_SelectsActiveVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Two versions on record — only the active one should be selected,
		// not array order (the inactive one is listed first deliberately).
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"playbooks": []map[string]any{
				{"playbook_id": "pb_old0000", "version": "1.2", "is_active": false, "updated_at": "2026-01-01T00:00:00Z"},
				{"playbook_id": "pb_31575294", "version": "1.3", "is_active": true, "updated_at": "2026-08-01T12:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	version, updatedAt, playbookID := fetchPlaybookVersion(srv.URL, "", "pbs_connection_triage")
	if version != "1.3" {
		t.Errorf("version = %q, want 1.3 (the active one, not array[0])", version)
	}
	if updatedAt != "2026-08-01T12:00:00Z" {
		t.Errorf("updatedAt = %q, want 2026-08-01T12:00:00Z", updatedAt)
	}
	if playbookID != "pb_31575294" {
		t.Errorf("playbookID = %q, want pb_31575294 (the active one, not array[0])", playbookID)
	}
}

func TestFetchPlaybookVersion_NoActiveVersion_ReturnsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"playbooks": []map[string]any{{"version": "1.2", "is_active": false}},
		})
	}))
	defer srv.Close()

	version, updatedAt, playbookID := fetchPlaybookVersion(srv.URL, "", "pbs_connection_triage")
	if version != "" || updatedAt != "" || playbookID != "" {
		t.Errorf("got (%q, %q, %q), want (\"\", \"\", \"\") when no active version exists", version, updatedAt, playbookID)
	}
}

func TestFetchPlaybookVersion_EmptyGatewayURLOrSeriesID_NoRequest(t *testing.T) {
	if v, u, id := fetchPlaybookVersion("", "key", "pbs_x"); v != "" || u != "" || id != "" {
		t.Errorf("empty gatewayURL: got (%q, %q, %q), want empty", v, u, id)
	}
	if v, u, id := fetchPlaybookVersion("http://example.invalid", "key", ""); v != "" || u != "" || id != "" {
		t.Errorf("empty seriesID: got (%q, %q, %q), want empty", v, u, id)
	}
}

func TestFetchPlaybookVersion_ServerError_ReturnsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	version, updatedAt, playbookID := fetchPlaybookVersion(srv.URL, "", "pbs_x")
	if version != "" || updatedAt != "" || playbookID != "" {
		t.Errorf("got (%q, %q, %q), want empty on server error", version, updatedAt, playbookID)
	}
}

func TestFetchCertHistory_DecodesEntries(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path + "?" + r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"history": []map[string]any{
				{"n_runs": 5, "is_stable": true, "is_clean": true, "attribution_consistent": true, "tested_at": "2026-08-01T00:00:00Z"},
				{"n_runs": 5, "is_stable": true, "is_clean": false, "attribution_consistent": true, "tested_at": "2026-07-01T00:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	history := fetchCertHistory(srv.URL, "", "k8s-oomkilled", "claude-sonnet-4-6", 10)
	if len(history) != 2 {
		t.Fatalf("got %d entries, want 2", len(history))
	}
	if !history[0].IsClean || history[1].IsClean {
		t.Errorf("expected [clean, dirty] order matching server response, got IsClean=[%v, %v]", history[0].IsClean, history[1].IsClean)
	}
	if !strings.Contains(gotPath, "/fault-stability/k8s-oomkilled/history") {
		t.Errorf("request path = %q, want it to contain /fault-stability/k8s-oomkilled/history", gotPath)
	}
	if !strings.Contains(gotPath, "diagnosis_model=claude-sonnet-4-6") {
		t.Errorf("request path = %q, want diagnosis_model query param", gotPath)
	}
	if !strings.Contains(gotPath, "limit=10") {
		t.Errorf("request path = %q, want limit query param", gotPath)
	}
}

func TestFetchCertHistory_MissingRequiredArgs_NoRequest(t *testing.T) {
	if h := fetchCertHistory("", "key", "k8s-oomkilled", "claude-sonnet-4-6", 10); h != nil {
		t.Errorf("empty gatewayURL: got %v, want nil", h)
	}
	if h := fetchCertHistory("http://example.invalid", "key", "", "claude-sonnet-4-6", 10); h != nil {
		t.Errorf("empty faultID: got %v, want nil", h)
	}
	if h := fetchCertHistory("http://example.invalid", "key", "k8s-oomkilled", "", 10); h != nil {
		t.Errorf("empty model: got %v, want nil", h)
	}
}

// ── diffCertHistoryEntries / diffCountMap ───────────────────────────────────

func TestDiffCertHistoryEntries_NoChanges_ReturnsEmpty(t *testing.T) {
	c := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true, PlaybookVersion: "1.0", TaxonomyVersion: "2.0"}
	if got := diffCertHistoryEntries(c, c); len(got) != 0 {
		t.Errorf("identical certs: got %v, want no changes", got)
	}
}

func TestDiffCertHistoryEntries_TrustRegressed(t *testing.T) {
	older := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true}
	newer := audit.FaultStabilityCert{IsStable: true, IsClean: false, AttributionConsistent: true}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "trust regressed") {
		t.Errorf("got %v, want a \"trust regressed\" entry", got)
	}
	if !containsSubstring(got, "clean: CLEAN→DIRTY") {
		t.Errorf("got %v, want a clean:CLEAN→DIRTY entry", got)
	}
}

func TestDiffCertHistoryEntries_TrustEarned(t *testing.T) {
	older := audit.FaultStabilityCert{IsStable: true, IsClean: false, AttributionConsistent: true}
	newer := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "trust earned") {
		t.Errorf("got %v, want a \"trust earned\" entry", got)
	}
}

func TestDiffCertHistoryEntries_StabilityAndAttributionFlip(t *testing.T) {
	older := audit.FaultStabilityCert{IsStable: false, IsClean: true, AttributionConsistent: false}
	newer := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "stability: UNSTABLE→STABLE") {
		t.Errorf("got %v, want stability: UNSTABLE→STABLE", got)
	}
	if !containsSubstring(got, "attribution: split→consistent") {
		t.Errorf("got %v, want attribution: split→consistent", got)
	}
}

func TestDiffCertHistoryEntries_WarningDistributionDelta(t *testing.T) {
	older := audit.FaultStabilityCert{IsStable: true, IsClean: false, AttributionConsistent: true, WarningDistribution: map[string]int{"target_drift": 5, "mismatch": 0}}
	newer := audit.FaultStabilityCert{IsStable: true, IsClean: false, AttributionConsistent: true, WarningDistribution: map[string]int{"target_drift": 5, "mismatch": 3}}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "warning_distribution: mismatch 0→3") {
		t.Errorf("got %v, want warning_distribution: mismatch 0→3 (target_drift unchanged, shouldn't appear)", got)
	}
	for _, c := range got {
		if strings.Contains(c, "target_drift") {
			t.Errorf("got %v, unchanged key target_drift should not appear in diff", got)
		}
	}
}

func TestDiffCertHistoryEntries_ConfirmedDistributionDelta(t *testing.T) {
	older := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true, ConfirmedDistribution: map[string]int{"objective_evidence:oom_killed": 5, "objective_evidence:pod_restarted": 2}}
	newer := audit.FaultStabilityCert{IsStable: true, IsClean: true, AttributionConsistent: true, ConfirmedDistribution: map[string]int{"objective_evidence:oom_killed": 5, "objective_evidence:pod_restarted": 4}}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "confirmed_distribution: objective_evidence:pod_restarted 2→4") {
		t.Errorf("got %v, want confirmed_distribution: objective_evidence:pod_restarted 2→4 (oom_killed unchanged, shouldn't appear)", got)
	}
	for _, c := range got {
		if strings.Contains(c, "oom_killed") {
			t.Errorf("got %v, unchanged key oom_killed should not appear in diff", got)
		}
	}
}

// TestDiffCertHistoryEntries_WarningAndConfirmedDistribution_BothReported
// verifies the two distributions are independent diff lines — a change in
// one must not suppress or merge with a change in the other.
func TestDiffCertHistoryEntries_WarningAndConfirmedDistribution_BothReported(t *testing.T) {
	older := audit.FaultStabilityCert{
		WarningDistribution:   map[string]int{"mismatch": 0},
		ConfirmedDistribution: map[string]int{"objective_evidence:oom_killed": 1},
	}
	newer := audit.FaultStabilityCert{
		WarningDistribution:   map[string]int{"mismatch": 2},
		ConfirmedDistribution: map[string]int{"objective_evidence:oom_killed": 5},
	}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "warning_distribution: mismatch 0→2") {
		t.Errorf("got %v, want warning_distribution: mismatch 0→2", got)
	}
	if !containsSubstring(got, "confirmed_distribution: objective_evidence:oom_killed 1→5") {
		t.Errorf("got %v, want confirmed_distribution: objective_evidence:oom_killed 1→5", got)
	}
}

func TestDiffCertHistoryEntries_TaxonomyVersionChange_OnlyWhenBothNonEmpty(t *testing.T) {
	// Both non-empty and differ: reported.
	older := audit.FaultStabilityCert{TaxonomyVersion: "2.0"}
	newer := audit.FaultStabilityCert{TaxonomyVersion: "2.1"}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "taxonomy_version: 2.0→2.1") {
		t.Errorf("got %v, want taxonomy_version: 2.0→2.1", got)
	}

	// Older is empty: not reported — nothing to compare against.
	older2 := audit.FaultStabilityCert{TaxonomyVersion: ""}
	newer2 := audit.FaultStabilityCert{TaxonomyVersion: "2.1"}
	got2 := diffCertHistoryEntries(newer2, older2)
	if containsSubstring(got2, "taxonomy_version") {
		t.Errorf("got %v, want no taxonomy_version entry when older is unknown", got2)
	}
}

func TestDiffCertHistoryEntries_PlaybookVersionChange_OnlyWhenBothNonEmpty(t *testing.T) {
	// Both non-empty and differ: reported.
	older := audit.FaultStabilityCert{PlaybookVersion: "1.3"}
	newer := audit.FaultStabilityCert{PlaybookVersion: "1.4"}
	got := diffCertHistoryEntries(newer, older)
	if !containsSubstring(got, "playbook_version: 1.3→1.4") {
		t.Errorf("got %v, want playbook_version: 1.3→1.4", got)
	}

	// Older is empty (pre-version-tracking cert): not reported — nothing to compare against.
	older2 := audit.FaultStabilityCert{PlaybookVersion: ""}
	newer2 := audit.FaultStabilityCert{PlaybookVersion: "1.4"}
	got2 := diffCertHistoryEntries(newer2, older2)
	if containsSubstring(got2, "playbook_version") {
		t.Errorf("got %v, want no playbook_version entry when older version is unknown", got2)
	}
}

func TestDiffCountMap(t *testing.T) {
	tests := []struct {
		name         string
		older, newer map[string]int
		want         string
	}{
		{"both empty", nil, nil, ""},
		{"identical", map[string]int{"a": 1}, map[string]int{"a": 1}, ""},
		{"value changed", map[string]int{"a": 1}, map[string]int{"a": 2}, "a 1→2"},
		{"key added", map[string]int{}, map[string]int{"b": 3}, "b 0→3"},
		{"key removed", map[string]int{"c": 2}, map[string]int{}, "c 2→0"},
		{"multiple, sorted", map[string]int{"z": 1, "a": 1}, map[string]int{"z": 2, "a": 2}, "a 1→2, z 1→2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := diffCountMap(tt.older, tt.newer); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func containsSubstring(entries []string, substr string) bool {
	for _, e := range entries {
		if strings.Contains(e, substr) {
			return true
		}
	}
	return false
}

func TestPrintCertHistory_ShowsDiffLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"history": []map[string]any{
				{"n_runs": 5, "is_stable": true, "is_clean": false, "attribution_consistent": true, "tested_at": "2026-08-19T00:15:00Z", "warning_distribution": map[string]int{"mismatch": 5}},
				{"n_runs": 5, "is_stable": true, "is_clean": true, "attribution_consistent": true, "tested_at": "2026-08-14T19:14:00Z", "warning_distribution": map[string]int{"mismatch": 0}},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printCertHistory(srv.URL, "", "custom-target-drift-nudge", "claude-haiku-4-5-20251001")
	})
	if !strings.Contains(out, "Cert history (last 2)") {
		t.Errorf("output missing history header, got:\n%s", out)
	}
	if !strings.Contains(out, "trust regressed") {
		t.Errorf("output missing trust-regressed diff line, got:\n%s", out)
	}
	if !strings.Contains(out, "mismatch 0→5") {
		t.Errorf("output missing warning_distribution delta, got:\n%s", out)
	}
}

func TestPrintCertHistory_NoDiffLine_WhenNothingChanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"history": []map[string]any{
				{"n_runs": 5, "is_stable": true, "is_clean": true, "attribution_consistent": true, "tested_at": "2026-08-19T00:15:00Z"},
				{"n_runs": 5, "is_stable": true, "is_clean": true, "attribution_consistent": true, "tested_at": "2026-08-14T19:14:00Z"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printCertHistory(srv.URL, "", "db-lock-contention", "claude-haiku-4-5-20251001")
	})
	if strings.Contains(out, "↳") {
		t.Errorf("output should have no diff line when nothing changed, got:\n%s", out)
	}
}

func TestPostCertRegressionAlert_PostsCorrectPayload(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	f := Failure{ID: "k8s-oomkilled", Name: "OOMKilled"}
	sr := StabilityReport{FailureID: "k8s-oomkilled", FailureName: "OOMKilled", N: 5, PassCount: 5}
	cr := CleanReport{N: 5, WarningCount: 1}
	attr := &attributionSummary{AttributionConsistent: false}

	postCertRegressionAlert(srv.URL, "claude-sonnet-4-6", f, sr, cr, attr)

	if gotBody["event"] != "cert_regression" {
		t.Errorf("event = %v, want cert_regression", gotBody["event"])
	}
	if gotBody["fault_id"] != "k8s-oomkilled" {
		t.Errorf("fault_id = %v, want k8s-oomkilled", gotBody["fault_id"])
	}
	if gotBody["diagnosis_model"] != "claude-sonnet-4-6" {
		t.Errorf("diagnosis_model = %v, want claude-sonnet-4-6", gotBody["diagnosis_model"])
	}
	if gotBody["attribution_consistent"] != false {
		t.Errorf("attribution_consistent = %v, want false", gotBody["attribution_consistent"])
	}
	if gotBody["is_clean"] != false {
		t.Errorf("is_clean = %v, want false (WarningCount=1)", gotBody["is_clean"])
	}
}

func TestPostStabilityCert_Regressed_FiresNotifyWebhook(t *testing.T) {
	var notifyReceived bool
	notifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notifyReceived = true
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		if body["event"] != "cert_regression" {
			t.Errorf("notify payload event = %v, want cert_regression", body["event"])
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer notifySrv.Close()

	gatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"playbooks":[]}`)) //nolint:errcheck
		case http.MethodPost:
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]bool{"regressed": true}) //nolint:errcheck
		}
	}))
	defer gatewaySrv.Close()

	cfg := &HarnessConfig{
		HarnessConfig:  faultlib.HarnessConfig{GatewayURL: gatewaySrv.URL, NotifyURL: notifySrv.URL},
		DiagnosisModel: "claude-sonnet-4-6",
	}
	f := Failure{ID: "k8s-oomkilled", Name: "OOMKilled"}
	sr := StabilityReport{FailureID: "k8s-oomkilled", FailureName: "OOMKilled", N: 5, PassCount: 5}

	postStabilityCert(context.Background(), cfg, f, sr, CleanReport{}, nil)

	if !notifyReceived {
		t.Error("expected the regression notify webhook to fire when auditd reports regressed=true")
	}
}

func TestPostStabilityCert_NotRegressed_NoNotifyWebhook(t *testing.T) {
	var notifyReceived bool
	notifySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notifyReceived = true
		w.WriteHeader(http.StatusOK)
	}))
	defer notifySrv.Close()

	gatewaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			w.Write([]byte(`{"playbooks":[]}`)) //nolint:errcheck
		case http.MethodPost:
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]bool{"regressed": false}) //nolint:errcheck
		}
	}))
	defer gatewaySrv.Close()

	cfg := &HarnessConfig{
		HarnessConfig:  faultlib.HarnessConfig{GatewayURL: gatewaySrv.URL, NotifyURL: notifySrv.URL},
		DiagnosisModel: "claude-sonnet-4-6",
	}
	f := Failure{ID: "k8s-oomkilled", Name: "OOMKilled"}
	sr := StabilityReport{FailureID: "k8s-oomkilled", FailureName: "OOMKilled", N: 5, PassCount: 5}

	postStabilityCert(context.Background(), cfg, f, sr, CleanReport{}, nil)

	if notifyReceived {
		t.Error("expected no notify webhook call when auditd reports regressed=false")
	}
}

func TestFetchPlaybookInfo_DecodesBreakdown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"playbooks": []map[string]any{
				{
					"source": "system",
					"stats": map[string]any{
						"total_runs":                  10,
						"feedback_count":              6,
						"correct_count":               5,
						"accuracy_rate":               5.0 / 6.0,
						"at_gate_count":               4,
						"at_gate_correct":             4,
						"at_gate_accuracy_rate":       1.0,
						"post_incident_count":         2,
						"post_incident_correct":       1,
						"post_incident_accuracy_rate": 0.5,
						// Remediation fields.
						"remediation_feedback_count":        3,
						"remediation_correct_count":         2,
						"remediation_accuracy_rate":         2.0 / 3.0,
						"remediation_at_gate_count":         1,
						"remediation_at_gate_correct":       1,
						"remediation_post_incident_count":   2,
						"remediation_post_incident_correct": 1,
					},
				},
			},
		})
	}))
	defer srv.Close()

	info := fetchPlaybookInfo(srv.URL, "", "pbs_test")
	if info.check != playbookFound {
		t.Fatalf("check = %v, want playbookFound", info.check)
	}
	if info.feedbackCount != 6 {
		t.Errorf("feedbackCount = %d, want 6", info.feedbackCount)
	}
	if info.atGateCount != 4 || info.atGateCorrect != 4 {
		t.Errorf("atGate = %d/%d, want 4/4", info.atGateCorrect, info.atGateCount)
	}
	if info.atGateAccuracyRate != 1.0 {
		t.Errorf("atGateAccuracyRate = %f, want 1.0", info.atGateAccuracyRate)
	}
	if info.postIncidentCount != 2 || info.postIncidentCorrect != 1 {
		t.Errorf("postIncident = %d/%d, want 1/2", info.postIncidentCorrect, info.postIncidentCount)
	}
	if info.postIncidentAccuracyRate != 0.5 {
		t.Errorf("postIncidentAccuracyRate = %f, want 0.5", info.postIncidentAccuracyRate)
	}
	// Remediation fields.
	if info.remediationFeedbackCount != 3 {
		t.Errorf("remediationFeedbackCount = %d, want 3", info.remediationFeedbackCount)
	}
	if info.remediationCorrectCount != 2 {
		t.Errorf("remediationCorrectCount = %d, want 2", info.remediationCorrectCount)
	}
	if info.remediationAtGateCount != 1 || info.remediationAtGateCorrect != 1 {
		t.Errorf("remediationAtGate = %d/%d, want 1/1", info.remediationAtGateCorrect, info.remediationAtGateCount)
	}
	if info.remediationPostIncidentCount != 2 || info.remediationPostIncidentCorrect != 1 {
		t.Errorf("remediationPostIncident = %d/%d, want 1/2", info.remediationPostIncidentCorrect, info.remediationPostIncidentCount)
	}
}

// ── RemediationScore buckets ───────────────────────────────────────────────

// ── postEvaluations ───────────────────────────────────────────────────────

func TestPostEvaluations_PostsForEachResultWithRunID(t *testing.T) {
	var received []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
		received = append(received, body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	results := []EvalResult{
		{FailureID: "f1", RunID: "plr_a", KeywordScore: 1.0, ToolScore: 0.8, OverallScore: 0.85, Passed: true},
		{FailureID: "f2", RunID: "plr_b", KeywordScore: 0.5, OverallScore: 0.5, Passed: false},
		{FailureID: "f3", RunID: "", OverallScore: 0.9}, // no RunID — should be skipped
	}
	postEvaluations(srv.URL, "", results)

	if len(received) != 2 {
		t.Fatalf("POSTs received = %d, want 2 (result without RunID must be skipped)", len(received))
	}
}

func TestPostEvaluations_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	results := []EvalResult{{FailureID: "f1", RunID: "plr_x", OverallScore: 1.0}}
	postEvaluations(srv.URL, "secret-key", results)

	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want Bearer secret-key", gotAuth)
	}
}

func TestPostEvaluations_NonFatalOnServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// Must not panic or call t.Fatal.
	results := []EvalResult{{FailureID: "f1", RunID: "plr_x", OverallScore: 0.5}}
	postEvaluations(srv.URL, "", results)
}

func TestPostEvaluations_NonFatalOnNetworkError(t *testing.T) {
	results := []EvalResult{{FailureID: "f1", RunID: "plr_x", OverallScore: 0.5}}
	postEvaluations("http://127.0.0.1:19997", "", results) // nothing listening
}

func TestPostEvaluations_BodyContainsScores(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	results := []EvalResult{{
		FailureID:      "db-tx-lock",
		FailureName:    "Lock chain",
		RunID:          "plr_scores",
		KeywordScore:   1.0,
		ToolScore:      0.75,
		DiagnosisScore: 0.9,
		OverallScore:   0.85,
		Passed:         true,
	}}
	postEvaluations(srv.URL, "", results)

	if gotBody["failure_id"] != "db-tx-lock" {
		t.Errorf("failure_id = %v", gotBody["failure_id"])
	}
	if gotBody["keyword_score"] != 1.0 {
		t.Errorf("keyword_score = %v, want 1.0", gotBody["keyword_score"])
	}
	if gotBody["overall_score"] != 0.85 {
		t.Errorf("overall_score = %v, want 0.85", gotBody["overall_score"])
	}
	if gotBody["passed"] != true {
		t.Errorf("passed = %v, want true", gotBody["passed"])
	}
}

func TestPostEvaluations_IncludesRemediationJudgeFields(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	results := []EvalResult{{
		RunID:                     "plr_rj01",
		RemediationJudgeScore:     0.67,
		RemediationJudgeReasoning: "correct approach, one extra step",
	}}
	postEvaluations(srv.URL, "", results)

	if gotBody["remediation_judge_score"] != 0.67 {
		t.Errorf("remediation_judge_score = %v, want 0.67", gotBody["remediation_judge_score"])
	}
	if gotBody["remediation_judge_reasoning"] != "correct approach, one extra step" {
		t.Errorf("remediation_judge_reasoning = %v", gotBody["remediation_judge_reasoning"])
	}
}

// ── fetchEvaluation ───────────────────────────────────────────────────────

func TestFetchEvaluation_Found(t *testing.T) {
	payload := map[string]any{
		"run_id":        "plr_ev01",
		"failure_id":    "db-oom",
		"overall_score": 0.9,
		"passed":        true,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(payload) //nolint:errcheck
	}))
	defer srv.Close()

	ev := fetchEvaluation(srv.URL, "", "plr_ev01")
	if ev == nil {
		t.Fatal("expected non-nil evaluation")
	}
	if ev.RunID != "plr_ev01" {
		t.Errorf("RunID = %q", ev.RunID)
	}
	if ev.OverallScore != 0.9 {
		t.Errorf("OverallScore = %v, want 0.9", ev.OverallScore)
	}
}

func TestFetchEvaluation_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	ev := fetchEvaluation(srv.URL, "", "plr_ghost")
	if ev != nil {
		t.Errorf("expected nil for 404, got %+v", ev)
	}
}

func TestFetchEvaluation_NetworkError(t *testing.T) {
	ev := fetchEvaluation("http://127.0.0.1:19996", "", "plr_x")
	if ev != nil {
		t.Errorf("expected nil on network error")
	}
}

func TestFetchEvaluation_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(map[string]any{"run_id": "plr_x"}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchEvaluation(srv.URL, "tok-abc", "plr_x")
	if gotAuth != "Bearer tok-abc" {
		t.Errorf("Authorization = %q, want Bearer tok-abc", gotAuth)
	}
}

// ── fetchVersionStats ─────────────────────────────────────────────────────

func TestFetchVersionStats_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"series_id": "pbs_test",
			"versions": []map[string]any{
				{"version": "1.0", "is_active": false, "total_runs": 3, "resolved": 2,
					"resolution_rate": 0.67, "avg_step_count": 4.0, "avg_recovery_secs": 42.0,
					"avg_diagnosis_score": 0.72, "diag_eval_count": 2,
					"avg_remediation_score": 0.0, "remed_eval_count": 0,
					"rem_feedback_count": 2, "rem_feedback_rate": 0.5},
				{"version": "1.1", "is_active": true, "total_runs": 2, "resolved": 2,
					"resolution_rate": 1.0, "avg_step_count": 3.0, "avg_recovery_secs": 8.0,
					"avg_diagnosis_score": 0.91, "diag_eval_count": 2,
					"avg_remediation_score": 0.85, "remed_eval_count": 1,
					"rem_feedback_count": 2, "rem_feedback_rate": 1.0},
			},
		})
	}))
	defer srv.Close()

	versions, err := fetchVersionStats(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(versions) != 2 {
		t.Fatalf("want 2 versions, got %d", len(versions))
	}
	if versions[0].Version != "1.0" || versions[0].IsActive {
		t.Errorf("v1.0: Version=%q IsActive=%v", versions[0].Version, versions[0].IsActive)
	}
	if versions[1].Version != "1.1" || !versions[1].IsActive {
		t.Errorf("v1.1: Version=%q IsActive=%v", versions[1].Version, versions[1].IsActive)
	}
	if versions[1].AvgDiagnosisScore != 0.91 {
		t.Errorf("v1.1 AvgDiagnosisScore = %v, want 0.91", versions[1].AvgDiagnosisScore)
	}
	if versions[1].RemedEvalCount != 1 || versions[1].AvgRemediationScore != 0.85 {
		t.Errorf("v1.1 remed: count=%d score=%v, want count=1 score=0.85",
			versions[1].RemedEvalCount, versions[1].AvgRemediationScore)
	}
	if versions[0].RemedEvalCount != 0 {
		t.Errorf("v1.0 RemedEvalCount = %d, want 0", versions[0].RemedEvalCount)
	}
	if versions[0].RemFeedbackCount != 2 || versions[0].RemFeedbackRate != 0.5 {
		t.Errorf("v1.0 rem feedback: count=%d rate=%v, want count=2 rate=0.5",
			versions[0].RemFeedbackCount, versions[0].RemFeedbackRate)
	}
	if versions[1].RemFeedbackCount != 2 || versions[1].RemFeedbackRate != 1.0 {
		t.Errorf("v1.1 rem feedback: count=%d rate=%v, want count=2 rate=1.0",
			versions[1].RemFeedbackCount, versions[1].RemFeedbackRate)
	}
}

func TestFetchVersionStats_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"series_id": "pbs_none", "versions": []any{}}) //nolint:errcheck
	}))
	defer srv.Close()

	versions, err := fetchVersionStats(srv.URL, "", "pbs_none")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(versions) != 0 {
		t.Errorf("want 0 versions, got %d", len(versions))
	}
}

func TestFetchVersionStats_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchVersionStats(srv.URL, "", "pbs_test")
	if err == nil {
		t.Error("expected error for 500 response")
	}
}

func TestFetchVersionStats_NetworkError(t *testing.T) {
	_, err := fetchVersionStats("http://127.0.0.1:19997", "", "pbs_test")
	if err == nil {
		t.Error("expected error on network failure")
	}
}

func TestFetchVersionStats_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(map[string]any{"series_id": "pbs_test", "versions": []any{}}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchVersionStats(srv.URL, "tok-xyz", "pbs_test") //nolint:errcheck
	if gotAuth != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want Bearer tok-xyz", gotAuth)
	}
}

// ── formatDuration ────────────────────────────────────────────────────────

func TestFormatDuration(t *testing.T) {
	tests := []struct {
		secs float64
		want string
	}{
		{0, "–"},
		{-5, "–"},
		{42, "42s"},
		{60, "1m0s"},
		{83, "1m23s"},
		{3600, "1h0m"},
		{3661, "1h1m"},
		{7322, "2h2m"},
	}
	for _, tt := range tests {
		got := formatDuration(tt.secs)
		if got != tt.want {
			t.Errorf("formatDuration(%.0f) = %q, want %q", tt.secs, got, tt.want)
		}
	}
}

// ── fetchCalibration ──────────────────────────────────────────────────────

func TestFetchCalibration_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/calibration" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"series_id":  "",
			"total_runs": 9,
			"bands": []map[string]any{
				{"band": "90-100%", "runs": 5, "correct": 4, "actual_accuracy": 0.80, "calibration": "OVERCONFIDENT"},
				{"band": "70-89%", "runs": 4, "correct": 3, "actual_accuracy": 0.75, "calibration": "WELL_CALIBRATED"},
				{"band": "<70%", "runs": 0, "correct": 0, "actual_accuracy": 0.0, "calibration": "INSUFFICIENT_DATA"},
			},
		})
	}))
	defer srv.Close()

	report, err := fetchCalibration(srv.URL, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if report.TotalRuns != 9 {
		t.Errorf("TotalRuns = %d, want 9", report.TotalRuns)
	}
	if len(report.Bands) != 3 {
		t.Fatalf("want 3 bands, got %d", len(report.Bands))
	}
	if report.Bands[0].Band != "90-100%" || report.Bands[0].Calibration != "OVERCONFIDENT" {
		t.Errorf("Bands[0]: Band=%q Calibration=%q", report.Bands[0].Band, report.Bands[0].Calibration)
	}
	if report.Bands[1].Calibration != "WELL_CALIBRATED" {
		t.Errorf("Bands[1].Calibration = %q, want WELL_CALIBRATED", report.Bands[1].Calibration)
	}
}

func TestFetchCalibration_WithSeriesID(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.RequestURI()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"series_id": "pbs_test", "total_runs": 0, "bands": []any{},
		})
	}))
	defer srv.Close()

	_, err := fetchCalibration(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if gotPath != "/api/v1/fleet/calibration?series_id=pbs_test" {
		t.Errorf("path = %q, want /api/v1/fleet/calibration?series_id=pbs_test", gotPath)
	}
}

func TestFetchCalibration_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchCalibration(srv.URL, "", "")
	if err == nil {
		t.Fatal("expected error for 500 response")
	}
}

func TestFetchCalibration_NetworkError(t *testing.T) {
	_, err := fetchCalibration("http://127.0.0.1:0", "", "")
	if err == nil {
		t.Fatal("expected error for unreachable server")
	}
}

func TestFetchCalibration_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"total_runs": 0, "bands": []any{}}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchCalibration(srv.URL, "tok-xyz", "") //nolint:errcheck
	if gotAuth != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want Bearer tok-xyz", gotAuth)
	}
}

func TestFetchCalibration_DecodesRemediationBands(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"total_runs":       5,
			"remediation_runs": 3,
			"bands": []map[string]any{
				{"band": "90-100%", "runs": 5, "correct": 4, "actual_accuracy": 0.80, "calibration": "OVERCONFIDENT"},
			},
			"remediation_bands": []map[string]any{
				{"band": "90-100%", "runs": 2, "correct": 2, "actual_accuracy": 1.0, "calibration": "UNDERCONFIDENT"},
				{"band": "70-89%", "runs": 1, "correct": 1, "actual_accuracy": 1.0, "calibration": "UNDERCONFIDENT"},
				{"band": "<70%", "runs": 0, "correct": 0, "actual_accuracy": 0.0, "calibration": "INSUFFICIENT_DATA"},
			},
		})
	}))
	defer srv.Close()

	report, err := fetchCalibration(srv.URL, "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if report.RemediationRuns != 3 {
		t.Errorf("RemediationRuns = %d, want 3", report.RemediationRuns)
	}
	if len(report.RemediationBands) != 3 {
		t.Fatalf("RemediationBands len = %d, want 3", len(report.RemediationBands))
	}
	if report.RemediationBands[0].Band != "90-100%" {
		t.Errorf("RemediationBands[0].Band = %q", report.RemediationBands[0].Band)
	}
	if report.RemediationBands[0].Runs != 2 || report.RemediationBands[0].Correct != 2 {
		t.Errorf("RemediationBands[0]: Runs=%d Correct=%d, want 2/2", report.RemediationBands[0].Runs, report.RemediationBands[0].Correct)
	}
	if report.RemediationBands[0].Calibration != "UNDERCONFIDENT" {
		t.Errorf("RemediationBands[0].Calibration = %q, want UNDERCONFIDENT", report.RemediationBands[0].Calibration)
	}
}

// ── fetchRemediationSteps ─────────────────────────────────────────────────

func TestFetchRemediationSteps_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/playbook-runs/plr_steps01/steps" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{"tool": "terminate_idle_connections", "args": map[string]any{"idle_threshold": "5m"}, "status": "succeeded", "result": "20 terminated"},
			{"tool": "get_active_connections", "args": map[string]any{}, "status": "succeeded", "result": "count=3"},
		})
	}))
	defer srv.Close()

	steps := fetchRemediationSteps(context.Background(), srv.URL, "", "plr_steps01")
	if len(steps) != 2 {
		t.Fatalf("got %d steps, want 2", len(steps))
	}
	if steps[0].Tool != "terminate_idle_connections" {
		t.Errorf("steps[0].Tool = %q, want terminate_idle_connections", steps[0].Tool)
	}
	if steps[0].Status != "succeeded" {
		t.Errorf("steps[0].Status = %q, want succeeded", steps[0].Status)
	}
	if steps[0].Result != "20 terminated" {
		t.Errorf("steps[0].Result = %q", steps[0].Result)
	}
	if steps[1].Tool != "get_active_connections" {
		t.Errorf("steps[1].Tool = %q", steps[1].Tool)
	}
}

func TestFetchRemediationSteps_EmptyRunID(t *testing.T) {
	// runID="" → returns nil without making any HTTP request.
	steps := fetchRemediationSteps(context.Background(), "http://localhost:9999", "", "")
	if steps != nil {
		t.Errorf("expected nil for empty runID, got %v", steps)
	}
}

func TestFetchRemediationSteps_EmptyGatewayURL(t *testing.T) {
	steps := fetchRemediationSteps(context.Background(), "", "", "plr_steps01")
	if steps != nil {
		t.Errorf("expected nil for empty gatewayURL, got %v", steps)
	}
}

func TestFetchRemediationSteps_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	steps := fetchRemediationSteps(context.Background(), srv.URL, "", "plr_steps01")
	if steps != nil {
		t.Errorf("expected nil on server error, got %v", steps)
	}
}

func TestFetchRemediationSteps_NetworkError(t *testing.T) {
	steps := fetchRemediationSteps(context.Background(), "http://127.0.0.1:0", "", "plr_steps01")
	if steps != nil {
		t.Errorf("expected nil on network error, got %v", steps)
	}
}

func TestFetchRemediationSteps_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchRemediationSteps(context.Background(), srv.URL, "sk-auth", "plr_steps01")
	if gotAuth != "Bearer sk-auth" {
		t.Errorf("Authorization = %q, want Bearer sk-auth", gotAuth)
	}
}

func TestFetchRemediationSteps_EmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{}) //nolint:errcheck
	}))
	defer srv.Close()

	steps := fetchRemediationSteps(context.Background(), srv.URL, "", "plr_steps01")
	if len(steps) != 0 {
		t.Errorf("expected 0 steps for empty response, got %d", len(steps))
	}
}

func TestRemediationScoreBuckets(t *testing.T) {
	// Documents the scoring thresholds from Remediator.Remediate:
	// 1.0 if recoverySecs ≤ timeout/2, 0.75 if ≤ timeout, 0.0 on timeout error.
	tests := []struct {
		name         string
		recoverySecs float64
		timeout      float64
		wantScore    float64
	}{
		{"fast: within half timeout", 30, 120, 1.0},
		{"fast: exactly half timeout", 60, 120, 1.0},
		{"slow: just over half", 61, 120, 0.75},
		{"slow: at full timeout", 119, 120, 0.75},
		{"short timeout, fast", 5, 30, 1.0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Mirror the scoring formula from remediation.go.
			score := 0.75
			if tt.recoverySecs <= tt.timeout/2 {
				score = 1.0
			}
			if score != tt.wantScore {
				t.Errorf("recoverySecs=%.0f, timeout=%.0f: score=%.2f, want=%.2f",
					tt.recoverySecs, tt.timeout, score, tt.wantScore)
			}
		})
	}
}

// ── fetchFaultRunHistory ───────────────────────────────────────────────────

func TestFetchFaultRunHistory_Success(t *testing.T) {
	now := "2026-01-15T12:00:00Z"
	past := "2026-01-01T12:00:00Z"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since_days") == "" {
			t.Error("since_days param missing")
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"entries": []map[string]any{
				{"run_id": "plr_a", "failure_id": "db-lock-contention", "timestamp": now, "passed": true},
				{"run_id": "plr_b", "failure_id": "db-lock-contention", "timestamp": past, "passed": false},
				{"run_id": "plr_c", "failure_id": "k8s-crashloop", "timestamp": now, "passed": true},
			},
		})
	}))
	defer srv.Close()

	cutoff, _ := time.Parse(time.RFC3339, "2025-12-01T00:00:00Z")
	midPoint, _ := time.Parse(time.RFC3339, "2026-01-08T00:00:00Z")

	result, err := fetchFaultRunHistory(srv.URL, "", 90, "", cutoff, midPoint)
	if err != nil {
		t.Fatalf("fetchFaultRunHistory: %v", err)
	}
	// Both db-lock-contention entries should appear (past is firstHalf, now is secondHalf).
	dbStats, ok := result["db-lock-contention"]
	if !ok {
		t.Fatal("db-lock-contention not in result")
	}
	if len(dbStats.firstHalf) != 1 || len(dbStats.secondHalf) != 1 {
		t.Errorf("db-lock-contention halves: first=%d second=%d, want 1/1",
			len(dbStats.firstHalf), len(dbStats.secondHalf))
	}
	if _, ok := result["k8s-crashloop"]; !ok {
		t.Error("k8s-crashloop not in result")
	}
}

func TestFetchFaultRunHistory_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"entries": []any{}}) //nolint:errcheck
	}))
	defer srv.Close()

	cutoff := time.Now().Add(-90 * 24 * time.Hour)
	mid := time.Now().Add(-45 * 24 * time.Hour)
	fetchFaultRunHistory(srv.URL, "my-key", 90, "", cutoff, mid) //nolint:errcheck
	if gotAuth != "Bearer my-key" {
		t.Errorf("Authorization = %q, want Bearer my-key", gotAuth)
	}
}

func TestFetchFaultRunHistory_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	cutoff := time.Now().Add(-90 * 24 * time.Hour)
	mid := time.Now().Add(-45 * 24 * time.Hour)
	_, err := fetchFaultRunHistory(srv.URL, "", 90, "", cutoff, mid)
	if err == nil {
		t.Error("expected error for 500 response, got nil")
	}
}

func TestFetchFaultRunHistory_NetworkError(t *testing.T) {
	cutoff := time.Now().Add(-90 * 24 * time.Hour)
	mid := time.Now().Add(-45 * 24 * time.Hour)
	_, err := fetchFaultRunHistory("http://127.0.0.1:19998", "", 90, "", cutoff, mid)
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

// ── extractPrimaryConfidence ───────────────────────────────────────────────

func TestExtractPrimaryConfidence(t *testing.T) {
	tests := []struct {
		name string
		text string
		want float64
	}{
		{
			"standard format",
			"HYPOTHESIS_1: Lock contention | CONFIDENCE: 0.92 | EVIDENCE: pg_locks shows waiting",
			0.92,
		},
		{
			"markdown bold prefix only",
			"**HYPOTHESIS_1: High connection count near pg_max_connections | CONFIDENCE: 0.75",
			0.75,
		},
		{
			"markdown bold around hypothesis text",
			"**HYPOTHESIS_1: High connection count near pg_max_connections** | CONFIDENCE: 0.75 | EVIDENCE: pg_stat_activity shows 95/100",
			0.75,
		},
		{
			"multi-line response",
			"Some preamble.\nHYPOTHESIS_1: WAL stale slot | CONFIDENCE: 0.85 | EVIDENCE: inactive slot\nHYPOTHESIS_2: Archive failure | CONFIDENCE: 0.20",
			0.85,
		},
		{
			"no HYPOTHESIS_1",
			"The agent found a lock. CONFIDENCE: 0.80",
			0.0,
		},
		{
			"HYPOTHESIS_1 but no CONFIDENCE field",
			"HYPOTHESIS_1: Lock contention | EVIDENCE: pg_locks shows waiting",
			0.0,
		},
		{
			"HYPOTHESIS_2 should not match",
			"HYPOTHESIS_2: High connections | CONFIDENCE: 0.60",
			0.0,
		},
		{
			"empty text",
			"",
			0.0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractPrimaryConfidence(tt.text)
			if got < tt.want-0.001 || got > tt.want+0.001 {
				t.Errorf("extractPrimaryConfidence() = %v, want %v", got, tt.want)
			}
		})
	}
}

// ── fetchFeedback (array decode) ──────────────────────────────────────────

func TestFetchFeedback_DecodesArray_AtGatePreferred(t *testing.T) {
	tr := true
	fa := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"feedback": []map[string]any{
				{"run_id": "plr_x", "feedback_type": "triage", "feedback_time": "post_incident", "verdict_correct": &fa},
				{"run_id": "plr_x", "feedback_type": "triage", "feedback_time": "at_gate", "verdict_correct": &tr},
				{"run_id": "plr_x", "feedback_type": "remediation", "feedback_time": "at_gate", "verdict_correct": &fa},
			},
		})
	}))
	defer srv.Close()

	fb := fetchFeedback(srv.URL, "", "plr_x")
	if fb == nil {
		t.Fatal("expected non-nil feedback")
	}
	if fb.VerdictCorrect == nil || !*fb.VerdictCorrect {
		t.Errorf("VerdictCorrect = %v, want true (at_gate preferred over post_incident)", fb.VerdictCorrect)
	}
}

func TestFetchFeedback_FallsBackToPostIncident(t *testing.T) {
	tr := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"feedback": []map[string]any{
				{"run_id": "plr_y", "feedback_type": "triage", "feedback_time": "post_incident", "verdict_correct": &tr},
			},
		})
	}))
	defer srv.Close()

	fb := fetchFeedback(srv.URL, "", "plr_y")
	if fb == nil {
		t.Fatal("expected non-nil feedback")
	}
	if fb.VerdictCorrect == nil || !*fb.VerdictCorrect {
		t.Errorf("VerdictCorrect = %v, want true (post_incident fallback)", fb.VerdictCorrect)
	}
}

func TestFetchFeedback_ReturnsNilWhenNoTriage(t *testing.T) {
	fa := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"feedback": []map[string]any{
				{"run_id": "plr_z", "feedback_type": "remediation", "feedback_time": "at_gate", "verdict_correct": &fa},
			},
		})
	}))
	defer srv.Close()

	fb := fetchFeedback(srv.URL, "", "plr_z")
	if fb != nil {
		t.Errorf("expected nil when no triage feedback, got %+v", fb)
	}
}

func TestFetchFeedback_NetworkError(t *testing.T) {
	fb := fetchFeedback("http://127.0.0.1:19994", "", "plr_x")
	if fb != nil {
		t.Errorf("expected nil on network error, got %+v", fb)
	}
}

// ── fetchIncidentNarrative ────────────────────────────────────────────────

func TestFetchIncidentNarrative_Success(t *testing.T) {
	now := time.Now().UTC()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents/plr_narr01" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_narr01",
			"started_at":  now.Format(time.RFC3339),
			"operator":    "alice",
			"triage": map[string]any{
				"run_id":   "plr_narr01",
				"playbook": "pbs_db_lock",
				"findings": "Lock chain detected",
			},
			"feedback": []map[string]any{
				{"run_id": "plr_narr01", "feedback_type": "triage", "feedback_time": "at_gate", "verdict_correct": true},
			},
			"evaluation": map[string]any{
				"diagnosis_score":    0.91,
				"primary_confidence": 0.88,
				"judge_used":         true,
			},
		})
	}))
	defer srv.Close()

	n, err := fetchIncidentNarrative(srv.URL, "", "plr_narr01")
	if err != nil {
		t.Fatalf("fetchIncidentNarrative: %v", err)
	}
	if n.IncidentID != "plr_narr01" {
		t.Errorf("IncidentID = %q, want plr_narr01", n.IncidentID)
	}
	if n.Operator != "alice" {
		t.Errorf("Operator = %q, want alice", n.Operator)
	}
	if n.Triage.Findings != "Lock chain detected" {
		t.Errorf("Triage.Findings = %q, want Lock chain detected", n.Triage.Findings)
	}
	if len(n.Feedback) != 1 {
		t.Fatalf("Feedback len = %d, want 1", len(n.Feedback))
	}
	if n.Feedback[0].FeedbackType != "triage" {
		t.Errorf("Feedback[0].FeedbackType = %q, want triage", n.Feedback[0].FeedbackType)
	}
	if n.Evaluation == nil {
		t.Fatal("Evaluation is nil, want non-nil")
	}
	if n.Evaluation.DiagnosisScore != 0.91 {
		t.Errorf("Evaluation.DiagnosisScore = %v, want 0.91", n.Evaluation.DiagnosisScore)
	}
	if n.Evaluation.PrimaryConfidence != 0.88 {
		t.Errorf("Evaluation.PrimaryConfidence = %v, want 0.88", n.Evaluation.PrimaryConfidence)
	}
}

func TestFetchIncidentNarrative_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	_, err := fetchIncidentNarrative(srv.URL, "", "plr_ghost")
	if err == nil {
		t.Error("expected error for 404, got nil")
	}
}

func TestFetchIncidentNarrative_NetworkError(t *testing.T) {
	_, err := fetchIncidentNarrative("http://127.0.0.1:19993", "", "plr_x")
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

func TestFetchIncidentNarrative_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_x",
			"triage":      map[string]any{"run_id": "plr_x", "playbook": "test"},
		})
	}))
	defer srv.Close()

	fetchIncidentNarrative(srv.URL, "tok-xyz", "plr_x") //nolint:errcheck
	if gotAuth != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want Bearer tok-xyz", gotAuth)
	}
}

// ── fetchNextHop / walkToRemediation ─────────────────────────────────────

// mockPriorRunIDServer serves GET .../playbook-runs?prior_run_id=<id>&limit=1
// from a map, mirroring auditd's raw {"runs":[...]} response shape. Missing
// keys return an empty runs array (no successor for that hop). No
// playbook_type data — any series_id looked up by isRemediationPlaybook
// fails open to "not remediation".
func mockPriorRunIDServer(t *testing.T, next map[string]incidentRun) *httptest.Server {
	return mockPriorRunIDServerWithTypes(t, next, nil)
}

// mockPriorRunIDServerWithTypes is mockPriorRunIDServer plus a series_id ->
// playbook_type map, serving GET .../fleet/playbooks?series_id=<id> so
// walkToRemediation's isRemediationPlaybook lookup resolves to real values
// instead of always failing open. Missing keys 404, same fail-open behavior
// as mockPriorRunIDServer.
func mockPriorRunIDServerWithTypes(t *testing.T, next map[string]incidentRun, playbookTypes map[string]string) *httptest.Server {
	t.Helper()
	// playbookTypeCache is a package-level cache (see its own doc comment) —
	// reset it so a series_id reused by an earlier test in this same binary
	// can't leak a stale playbook_type into this one.
	playbookTypeCache = map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/fleet/playbooks") && r.URL.Query().Get("series_id") != "" {
			seriesID := r.URL.Query().Get("series_id")
			pbType, ok := playbookTypes[seriesID]
			if !ok {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"playbooks": []map[string]any{{"series_id": seriesID, "playbook_type": pbType}},
			})
			return
		}
		priorID := r.URL.Query().Get("prior_run_id")
		runs := []incidentRun{}
		if hop, ok := next[priorID]; ok {
			runs = []incidentRun{hop}
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": runs}) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFetchNextHop_Success(t *testing.T) {
	srv := mockPriorRunIDServer(t, map[string]incidentRun{
		"plr_t1": {RunID: "plr_e1", SeriesID: "pbs_sysadmin_host_triage"},
	})
	hop := fetchNextHop(srv.URL, "", "plr_t1")
	if hop == nil || hop.RunID != "plr_e1" {
		t.Fatalf("fetchNextHop = %+v, want run_id=plr_e1", hop)
	}
}

func TestFetchNextHop_NoSuccessor(t *testing.T) {
	srv := mockPriorRunIDServer(t, map[string]incidentRun{})
	hop := fetchNextHop(srv.URL, "", "plr_t1")
	if hop != nil {
		t.Errorf("fetchNextHop = %+v, want nil (no successor)", hop)
	}
}

// TestWalkToRemediation_TwoHopTransition verifies the simple case: triage's
// only successor was reached via TRANSITION_TO, so it is the remediation run.
func TestWalkToRemediation_TwoHopTransition(t *testing.T) {
	triage := &incidentRun{RunID: "plr_t1", TransitionedTo: "pbs_lock_remediate"}
	srv := mockPriorRunIDServerWithTypes(t, map[string]incidentRun{
		"plr_t1": {RunID: "plr_r1", SeriesID: "pbs_lock_remediate", Outcome: "resolved"},
	}, map[string]string{"pbs_lock_remediate": "remediation"})
	rem := walkToRemediation(srv.URL, "", triage)
	if rem == nil || rem.RunID != "plr_r1" {
		t.Fatalf("walkToRemediation = %+v, want run_id=plr_r1", rem)
	}
}

// TestWalkToRemediation_EscalationOnly verifies that a successor reached via
// ESCALATE_TO (not TRANSITION_TO) is not treated as remediation — the same
// misclassification this whole fix closes, exercised against the
// independently-implemented table-view walker.
func TestWalkToRemediation_EscalationOnly(t *testing.T) {
	triage := &incidentRun{RunID: "plr_t1", EscalatedTo: "pbs_sysadmin_host_triage"}
	srv := mockPriorRunIDServer(t, map[string]incidentRun{
		"plr_t1": {RunID: "plr_e1", SeriesID: "pbs_sysadmin_host_triage", Outcome: "escalated"},
	})
	rem := walkToRemediation(srv.URL, "", triage)
	if rem != nil {
		t.Errorf("walkToRemediation = %+v, want nil (successor was ESCALATE_TO, not TRANSITION_TO)", rem)
	}
}

// TestWalkToRemediation_ThreeHopChain verifies the walk continues past an
// escalation hop to find the true, terminal remediation hop — not the
// middle one.
func TestWalkToRemediation_ThreeHopChain(t *testing.T) {
	triage := &incidentRun{RunID: "plr_t1", EscalatedTo: "pbs_sysadmin_host_triage"}
	srv := mockPriorRunIDServerWithTypes(t, map[string]incidentRun{
		"plr_t1": {RunID: "plr_e1", SeriesID: "pbs_sysadmin_host_triage", Outcome: "transitioned", TransitionedTo: "pbs_k8s_pod_crash_remediate"},
		"plr_e1": {RunID: "plr_r1", SeriesID: "pbs_k8s_pod_crash_remediate", Outcome: "resolved"},
	}, map[string]string{"pbs_k8s_pod_crash_remediate": "remediation"})
	rem := walkToRemediation(srv.URL, "", triage)
	if rem == nil || rem.RunID != "plr_r1" {
		t.Fatalf("walkToRemediation = %+v, want run_id=plr_r1 (the terminal hop, not plr_e1)", rem)
	}
}

// TestWalkToRemediation_TransitionToTriageHop_NotMisclassified is a
// regression test for the real bug found live 2026-10-07 on the
// db-pgdata-corrupted fault's actual 4-hop chain, mirroring
// cmd/gateway/incident_narrative_test.go's identically-named/-purposed test:
// a hop reached via TRANSITION_TO whose own playbook is still
// playbook_type=triage (pbs_pgbackrest_health_triage, a same-domain hand-off
// target of pbs_sysadmin_host_triage) must not be treated as remediation —
// the walk must continue past it to the real remediation hop.
func TestWalkToRemediation_TransitionToTriageHop_NotMisclassified(t *testing.T) {
	triage := &incidentRun{RunID: "plr_t1", EscalatedTo: "pbs_sysadmin_host_triage"}
	srv := mockPriorRunIDServerWithTypes(t, map[string]incidentRun{
		"plr_t1": {RunID: "plr_e1", SeriesID: "pbs_sysadmin_host_triage", Outcome: "transitioned", TransitionedTo: "pbs_pgbackrest_health_triage"},
		"plr_e1": {RunID: "plr_e2", SeriesID: "pbs_pgbackrest_health_triage", Outcome: "transitioned", TransitionedTo: "pbs_pgbackrest_restore_remediate"},
		"plr_e2": {RunID: "plr_r1", SeriesID: "pbs_pgbackrest_restore_remediate", Outcome: "resolved"},
	}, map[string]string{
		"pbs_sysadmin_host_triage":         "triage",
		"pbs_pgbackrest_health_triage":     "triage",
		"pbs_pgbackrest_restore_remediate": "remediation",
	})
	rem := walkToRemediation(srv.URL, "", triage)
	if rem == nil || rem.RunID != "plr_r1" {
		t.Fatalf("walkToRemediation = %+v, want run_id=plr_r1 (the true remediation hop, not plr_e2's still-triage-type hop)", rem)
	}
}

// TestWalkToRemediation_CycleGuard verifies a cyclic prior_run_id chain
// doesn't hang the table view's walker.
func TestWalkToRemediation_CycleGuard(t *testing.T) {
	triage := &incidentRun{RunID: "plr_a", EscalatedTo: "pbs_b"}
	srv := mockPriorRunIDServer(t, map[string]incidentRun{
		"plr_a": {RunID: "plr_b", SeriesID: "pbs_b", EscalatedTo: "pbs_a"},
		"plr_b": {RunID: "plr_a", SeriesID: "pbs_a"}, // cycle back to the start
	})

	done := make(chan *incidentRun, 1)
	go func() { done <- walkToRemediation(srv.URL, "", triage) }()

	select {
	case rem := <-done:
		if rem != nil {
			t.Errorf("walkToRemediation = %+v, want nil (cyclic chain never transitions)", rem)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("walkToRemediation did not return — cycle guard failed to stop the walk")
	}
}

// TestWalkToRemediation_MaxHopsBound verifies the walker gives up after
// maxEscalationHops on a long, strictly acyclic chain that never transitions,
// rather than walking forever.
func TestWalkToRemediation_MaxHopsBound(t *testing.T) {
	const chainLen = maxEscalationHops + 5
	next := map[string]incidentRun{}
	for i := 0; i < chainLen; i++ {
		runID := fmt.Sprintf("plr_long%d", i+1)
		priorID := fmt.Sprintf("plr_long%d", i)
		if i == 0 {
			priorID = "plr_long0"
		}
		next[priorID] = incidentRun{RunID: runID, SeriesID: fmt.Sprintf("pbs_long%d", i+1), EscalatedTo: fmt.Sprintf("pbs_long%d", i+2)}
	}
	srv := mockPriorRunIDServer(t, next)
	triage := &incidentRun{RunID: "plr_long0", EscalatedTo: "pbs_long1"}

	done := make(chan *incidentRun, 1)
	go func() { done <- walkToRemediation(srv.URL, "", triage) }()

	select {
	case rem := <-done:
		if rem != nil {
			t.Errorf("walkToRemediation = %+v, want nil (chain never reaches a TRANSITION_TO within the bound)", rem)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("walkToRemediation did not return — max-hops bound failed to stop the walk")
	}
}

// TestFetchIncidentNarrative_DecodesEscalations verifies that the
// escalations[] array from a multi-hop incident narrative decodes correctly
// into narrativeEscalationHop, and that the terminal remediation hop (which
// carried the actual fix) is distinguished from the intermediate hop.
func TestFetchIncidentNarrative_DecodesEscalations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_t1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"operator":    "alice",
			"triage": map[string]any{
				"run_id":   "plr_t1",
				"playbook": "pbs_connection_triage",
			},
			"escalations": []map[string]any{
				{
					"run_id":       "plr_e1",
					"playbook":     "pbs_sysadmin_host_triage",
					"outcome":      "transitioned",
					"escalated_to": "",
					"findings":     "dmesg shows OOM-killer event",
				},
			},
			"remediation": map[string]any{
				"run_id":   "plr_r1",
				"playbook": "pbs_k8s_pod_crash_remediate",
				"outcome":  "resolved",
				"findings": "noisy-neighbor pod identified and rescheduled",
			},
			"journeys": []map[string]any{
				{"phase": "triage", "trace_id": "trace-t1"},
				{"phase": "escalation:1", "trace_id": "trace-e1"},
				{"phase": "remediation", "trace_id": "trace-r1"},
			},
		})
	}))
	defer srv.Close()

	n, err := fetchIncidentNarrative(srv.URL, "", "plr_t1")
	if err != nil {
		t.Fatalf("fetchIncidentNarrative: %v", err)
	}
	if len(n.Escalations) != 1 {
		t.Fatalf("Escalations len = %d, want 1", len(n.Escalations))
	}
	if n.Escalations[0].RunID != "plr_e1" || n.Escalations[0].Playbook != "pbs_sysadmin_host_triage" {
		t.Errorf("Escalations[0] = %+v, want run_id=plr_e1 playbook=pbs_sysadmin_host_triage", n.Escalations[0])
	}
	if n.Escalations[0].Findings != "dmesg shows OOM-killer event" {
		t.Errorf("Escalations[0].Findings = %q", n.Escalations[0].Findings)
	}
	if n.Remediation == nil {
		t.Fatal("Remediation is nil, want non-nil")
	}
	if n.Remediation.RunID != "plr_r1" {
		t.Errorf("Remediation.RunID = %q, want plr_r1 (the terminal hop, not the escalation)", n.Remediation.RunID)
	}
	if len(n.Journeys) != 3 || n.Journeys[1].Phase != "escalation:1" {
		t.Errorf("Journeys = %+v, want 3 entries with Journeys[1].Phase = escalation:1", n.Journeys)
	}
}

// TestPrintIncidentJourney_Escalations verifies that printIncidentJourney
// renders a distinct ESCALATION section for intermediate hops, separate from
// the terminal REMEDIATION section.
func TestPrintIncidentJourney_Escalations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_t1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_t1",
				"playbook": "pbs_connection_triage",
			},
			"escalations": []map[string]any{
				{
					"run_id":   "plr_e1",
					"playbook": "pbs_sysadmin_host_triage",
					"outcome":  "transitioned",
					"findings": "dmesg shows OOM-killer event",
				},
			},
			"remediation": map[string]any{
				"run_id":   "plr_r1",
				"playbook": "pbs_k8s_pod_crash_remediate",
				"outcome":  "resolved",
			},
			"journeys": []map[string]any{
				{"phase": "triage", "trace_id": "trace-t1"},
				{"phase": "escalation:1", "trace_id": "trace-e1"},
				{"phase": "remediation", "trace_id": "trace-r1"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_t1", false)
	})

	if !strings.Contains(out, "ESCALATION 1/1") {
		t.Errorf("output missing ESCALATION section header, got:\n%s", out)
	}
	if !strings.Contains(out, "pbs_sysadmin_host_triage") {
		t.Errorf("output missing escalation hop's playbook, got:\n%s", out)
	}
	if !strings.Contains(out, "dmesg shows OOM-killer event") {
		t.Errorf("output missing escalation hop's findings, got:\n%s", out)
	}
	if !strings.Contains(out, "REMEDIATION") || !strings.Contains(out, "pbs_k8s_pod_crash_remediate") {
		t.Errorf("output missing REMEDIATION section for the terminal hop, got:\n%s", out)
	}
	if !strings.Contains(out, "terminal escalation hop — handed off to remediation") {
		t.Errorf("output missing escalation:1 phase description in JOURNEYS section for outcome=transitioned, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_Summary_OneLinePerHop proves the --summary mode:
// one line per hop (triage, each escalation, remediation) instead of the
// full Findings/Hypotheses/flags breakdown — asked for live (2026-10-11)
// after a real 4-hop chain's default output ran to several screens, making
// "what actually happened, hop by hop" hard to see at a glance.
func TestPrintIncidentJourney_Summary_OneLinePerHop(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id":  "plr_t1",
			"started_at":   time.Now().UTC().Format(time.RFC3339),
			"duration_sec": 145.0,
			"incident_record": map[string]any{
				"incident_id": "plr_t1",
				"status":      "resolved",
			},
			"triage": map[string]any{
				"run_id":   "plr_t1",
				"playbook": "pbs_connection_triage",
				"findings": "database unreachable, escalating for host-level inspection",
			},
			"escalations": []map[string]any{
				{
					"run_id":   "plr_e1",
					"playbook": "pbs_sysadmin_host_triage",
					"outcome":  "transitioned",
					"findings": "dmesg shows OOM-killer event",
				},
			},
			"remediation": map[string]any{
				"run_id":   "plr_r1",
				"playbook": "pbs_k8s_pod_crash_remediate",
				"outcome":  "resolved",
				"findings": "pod restarted with a higher memory limit",
			},
			"evaluation": map[string]any{
				"diagnosis_score":   0.5,
				"remediation_score": 1.0,
				"overall_score":     0.91,
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_t1", true)
	})

	for _, want := range []string{
		"pbs_connection_triage", "pbs_sysadmin_host_triage", "pbs_k8s_pod_crash_remediate",
		"dmesg shows OOM-killer event", "pod restarted with a higher memory limit",
		"resolved in 145s", "Overall: 91%",
		// Regression (2026-10-11): each later hop's own run ID — otherwise
		// only ever visible in the original faulttest run's live log output
		// or a raw auditd query — must be surfaced here so it's directly
		// reachable as `vault incidents <that-hop's-run-id>` from this view.
		"[plr_e1]", "[plr_r1]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("summary output missing %q, got:\n%s", want, out)
		}
	}
	// The TRIAGE chapter's own run ID (plr_t1) is already the INCIDENT
	// header's own ID — repeating it inline would be redundant noise.
	if strings.Contains(out, "[plr_t1]") {
		t.Errorf("summary output should not repeat the TRIAGE run ID (already shown in the INCIDENT header), got:\n%s", out)
	}
	// The whole point is brevity — the full mode's own section headers and
	// hypothesis machinery must not appear.
	for _, absent := range []string{"Hypotheses:", "═══"} {
		if strings.Contains(out, absent) {
			t.Errorf("summary output should not contain full-mode content %q, got:\n%s", absent, out)
		}
	}
}

// TestPrintIncidentJourney_Gate_ShowsGateReason is a regression test for a
// real gap found live 2026-10-08: the GATE section showed who approved a
// gate and when, but never WHY it fired — gate_reason (e.g.
// "objective_evidence:pgbackrest_backup_unhealthy") was already computed and
// stored server-side but never surfaced to a human reader. Proves it's now
// rendered as its own "Reason:" line.
func TestPrintIncidentJourney_Gate_ShowsGateReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_gate1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_gate1",
				"playbook": "pbs_db_data_loss_triage",
			},
			"gate": map[string]any{
				"resolution":      "approved",
				"approved_by":     "operator",
				"acknowledged_at": time.Now().UTC().Format(time.RFC3339),
				"gate_reason":     "objective_evidence:pgbackrest_backup_unhealthy",
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_gate1", false)
	})

	if !strings.Contains(out, "Reason:    objective_evidence:pgbackrest_backup_unhealthy") {
		t.Errorf("output missing gate_reason line, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_IncidentRecord_ShowsOriginStatusBundleDraft closes
// the gap found during v0.29 doc review: the gateway's incident-narrative
// response now includes an incident_record object (origin/status/
// attribution/bundle_path/draft_playbook_id from the incidents table), but
// this CLI's client-side decode struct had no field for it, so the data was
// fetched and silently dropped — list mode already showed this, the deep-dive
// view didn't. Proves it's now rendered.
func TestPrintIncidentJourney_IncidentRecord_ShowsOriginStatusBundleDraft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_rec1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_rec1",
				"playbook": "pbs_lock_chain_triage",
			},
			"incident_record": map[string]any{
				"incident_id":       "inc_abc123",
				"entry_run_id":      "plr_rec1",
				"origin":            "faulttest",
				"status":            "resolved",
				"attribution":       "lock_contention",
				"bundle_path":       "/incidents/a3f9b2c1.tar.gz",
				"draft_playbook_id": "pb_generated_001",
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_rec1", false)
	})

	if !strings.Contains(out, "Origin: faulttest") {
		t.Errorf("output missing Origin: faulttest, got:\n%s", out)
	}
	if !strings.Contains(out, "Status: resolved") {
		t.Errorf("output missing Status: resolved, got:\n%s", out)
	}
	if !strings.Contains(out, "Attribution: lock_contention") {
		t.Errorf("output missing Attribution: lock_contention, got:\n%s", out)
	}
	if !strings.Contains(out, "Bundle: /incidents/a3f9b2c1.tar.gz") {
		t.Errorf("output missing Bundle: path, got:\n%s", out)
	}
	if !strings.Contains(out, "Draft playbook: pb_generated_001") {
		t.Errorf("output missing Draft playbook: id, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_IncidentRecord_DefaultsWhenOriginStatusEmpty
// proves the deep-dive view mirrors list mode's own defaulting convention:
// an empty Origin displays as "real" (untagged == not faulttest-injected)
// and an empty Status displays as "open" — not a blank or missing line.
func TestPrintIncidentJourney_IncidentRecord_DefaultsWhenOriginStatusEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_rec2",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_rec2",
				"playbook": "pbs_lock_chain_triage",
			},
			"incident_record": map[string]any{
				"incident_id":  "inc_def456",
				"entry_run_id": "plr_rec2",
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_rec2", false)
	})

	if !strings.Contains(out, "Origin: real") {
		t.Errorf("output missing Origin: real default, got:\n%s", out)
	}
	if !strings.Contains(out, "Status: open") {
		t.Errorf("output missing Status: open default, got:\n%s", out)
	}
	if strings.Contains(out, "Attribution:") {
		t.Errorf("output should not show an Attribution: line when empty, got:\n%s", out)
	}
	if strings.Contains(out, "Bundle:") {
		t.Errorf("output should not show a Bundle: line when empty, got:\n%s", out)
	}
	if strings.Contains(out, "Draft playbook:") {
		t.Errorf("output should not show a Draft playbook: line when empty, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_IncidentRecord_AbsentWhenNoTableRow proves a run
// with no incidents-table row (pre-v0.29, or never tracked) shows no
// Origin/Status/Attribution/Bundle/Draft lines at all — fail-open, not a
// false "Origin: real" claim about data that was never actually looked up.
func TestPrintIncidentJourney_IncidentRecord_AbsentWhenNoTableRow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_rec3",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_rec3",
				"playbook": "pbs_lock_chain_triage",
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_rec3", false)
	})

	for _, want := range []string{"Origin:", "Status:", "Attribution:", "Bundle:", "Draft playbook:"} {
		if strings.Contains(out, want) {
			t.Errorf("output should not show %q when incident_record is absent, got:\n%s", want, out)
		}
	}
}

// TestPrintIncidentJourney_VerificationFlags_InlineWarnings verifies that
// has_mismatch/has_target_drift surface inline right under each chapter's
// Findings — previously invisible in this exact CLI output, requiring a
// separate `vault journey <trace_id>` lookup the user might not know to run.
func TestPrintIncidentJourney_VerificationFlags_InlineWarnings(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_flags1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":           "plr_flags1",
				"playbook":         "pbs_db_restart_triage",
				"findings":         "connection refused",
				"has_mismatch":     true,
				"has_target_drift": false,
			},
			"escalations": []map[string]any{
				{
					"run_id":           "plr_flags2",
					"playbook":         "pbs_sysadmin_host_triage",
					"outcome":          "resolved",
					"findings":         "container healthy",
					"has_mismatch":     false,
					"has_target_drift": true,
				},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_flags1", false)
	})

	if !strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] unverified") {
		t.Errorf("output missing inline unverified warning for triage's has_mismatch=true, got:\n%s", out)
	}
	if !strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] target drift") {
		t.Errorf("output missing inline target drift warning for escalation's has_target_drift=true, got:\n%s", out)
	}
	// The two warnings must appear on the *correct* chapter, not both on
	// every chapter — count occurrences precisely rather than just presence.
	if got := strings.Count(out, "⚠ ["+audit.LayerDelegationVerification+"] unverified"); got != 1 {
		t.Errorf("⚠ unverified appeared %d times, want exactly 1 (triage only)", got)
	}
	if got := strings.Count(out, "⚠ ["+audit.LayerDelegationVerification+"] target drift"); got != 1 {
		t.Errorf("⚠ target drift appeared %d times, want exactly 1 (escalation only)", got)
	}
}

// TestPrintIncidentJourney_UnverifiedEvidence_PrimaryVsSecondary verifies
// printUnverifiedEvidence prints the actual quote text (not just a count or a
// generic line) and correctly labels primary vs. secondary — found live
// 2026-09-07: a plain boolean-derived "⚠ unverified evidence" line with no
// content meant tracking down what was actually fabricated required querying
// the raw audit trail by hand.
func TestPrintIncidentJourney_UnverifiedEvidence_PrimaryVsSecondary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_unvevid1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":                        "plr_unvevid1",
				"playbook":                      "pbs_replication_lag",
				"findings":                      "replica disconnected",
				"has_unverified_evidence":       true,
				"unverified_evidence":           []string{"replica disconnected — totally invented log line"},
				"unverified_evidence_secondary": []string{"walreceiver timeout — terminating walreceiver due to timeout"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_unvevid1", false)
	})

	if !strings.Contains(out, "⚠ ["+audit.LayerContentProvenance+"] unverified evidence (non-blocking) — replica disconnected — totally invented log line") {
		t.Errorf("output missing the actual primary quote text, got:\n%s", out)
	}
	if !strings.Contains(out, "⚠ ["+audit.LayerContentProvenance+"] unverified evidence (secondary, non-blocking) — walreceiver timeout — terminating walreceiver due to timeout") {
		t.Errorf("output missing the actual secondary quote text, labeled non-blocking, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_VerificationFlags_RemediationChapter verifies the
// Remediation chapter's inline warning specifically — the third of three
// printFlags call sites in printIncidentJourney, previously untested (the
// other two, Triage and an Escalation hop, are covered by
// TestPrintIncidentJourney_VerificationFlags_InlineWarnings above).
func TestPrintIncidentJourney_VerificationFlags_RemediationChapter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_remflag1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_remflag1",
				"playbook": "pbs_db_restart_triage",
			},
			"remediation": map[string]any{
				"run_id":           "plr_remflag2",
				"playbook":         "pbs_db_restart_action",
				"outcome":          "resolved",
				"findings":         "container restarted",
				"has_mismatch":     true,
				"has_target_drift": false,
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_remflag1", false)
	})

	if !strings.Contains(out, "REMEDIATION") {
		t.Fatalf("output missing REMEDIATION section, got:\n%s", out)
	}
	if !strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] unverified") {
		t.Errorf("output missing inline unverified warning for remediation's has_mismatch=true, got:\n%s", out)
	}
	if strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] target drift") {
		t.Errorf("output should not show target drift warning, has_target_drift is false, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_ObjectiveEvidence_InlineOnAllChapters verifies
// printObjectiveEvidence's three call sites (Triage, Escalation, Remediation
// — mirroring printFlags' own three sites tested separately above) each
// surface the correct glyph on the correct chapter: ⚠ for unconfirmed
// evidence, ✓ for confirmed, and never both glyphs bleeding onto the wrong
// chapter.
func TestPrintIncidentJourney_ObjectiveEvidence_InlineOnAllChapters(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_oevprint1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":                         "plr_oevprint1",
				"playbook":                       "pbs_replication_lag",
				"findings":                       "replica disconnected",
				"objective_evidence_unconfirmed": []string{"replica_disconnected"},
			},
			"escalations": []map[string]any{
				{
					"run_id":                       "plr_oevprint2",
					"playbook":                     "pbs_sysadmin_replica_connectivity_triage",
					"outcome":                      "resolved",
					"findings":                     "container healthy, primary rejected",
					"objective_evidence_confirmed": []string{"replica_disconnected"},
				},
			},
			"remediation": map[string]any{
				"run_id":                       "plr_oevprint3",
				"playbook":                     "pbs_replica_restart_action",
				"outcome":                      "resolved",
				"findings":                     "restarted",
				"objective_evidence_confirmed": []string{"replica_disconnected"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_oevprint1", false)
	})

	if !strings.Contains(out, "⚠ ["+audit.LayerObjectiveEvidence+"] unconfirmed evidence — replica_disconnected") {
		t.Errorf("output missing unconfirmed evidence line for triage, got:\n%s", out)
	}
	if got := strings.Count(out, "✓ ["+audit.LayerObjectiveEvidence+"] confirmed evidence — replica_disconnected"); got != 2 {
		t.Errorf("✓ confirmed evidence appeared %d times, want exactly 2 (escalation + remediation), got:\n%s", got, out)
	}
	if got := strings.Count(out, "⚠ ["+audit.LayerObjectiveEvidence+"] unconfirmed evidence"); got != 1 {
		t.Errorf("⚠ unconfirmed evidence appeared %d times, want exactly 1 (triage only), got:\n%s", got, out)
	}
}

// TestPrintIncidentJourney_VerificationFlags_ProtocolViolation verifies the
// third inline warning marker (added alongside HasMismatch/HasTargetDrift)
// appears on the correct chapter and is distinct from the other two.
func TestPrintIncidentJourney_VerificationFlags_ProtocolViolation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_pvflag1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":                 "plr_pvflag1",
				"playbook":               "pbs_db_restart_triage",
				"findings":               "could not connect; cause unclear",
				"has_mismatch":           false,
				"has_target_drift":       false,
				"has_protocol_violation": true,
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_pvflag1", false)
	})

	if !strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] protocol violation") {
		t.Errorf("output missing inline protocol violation warning, got:\n%s", out)
	}
	if strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] unverified") || strings.Contains(out, "⚠ ["+audit.LayerDelegationVerification+"] target drift") {
		t.Errorf("output should not show the other two warnings, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_VerificationFlags_AbsentWhenClean verifies no
// warning lines print when both flags are false/absent — the fail-open case
// must not produce spurious output.
func TestPrintIncidentJourney_VerificationFlags_AbsentWhenClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_clean1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_clean1",
				"playbook": "pbs_db_restart_triage",
				"findings": "resolved cleanly",
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_clean1", false)
	})

	if strings.Contains(out, "⚠") {
		t.Errorf("output should contain no warning markers for a clean incident, got:\n%s", out)
	}
}

// TestPrintIncidentJourney_TwoEscalations_DistinctDescriptions guards against
// the bug where every "escalation:N" phase got the same static "not yet
// resolved" label regardless of that hop's actual outcome — including the
// terminal hop of the chain, contradicting its own "Outcome: resolved" line
// printed just above it. Modeled on a real 3-hop run (DB → sysadmin → K8s)
// where escalation:1 truly is intermediate (escalated again) and
// escalation:2 is the terminal hop (resolved, no further hand-off).
func TestPrintIncidentJourney_TwoEscalations_DistinctDescriptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_t1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{
				"run_id":   "plr_t1",
				"playbook": "pbs_db_restart_triage",
			},
			"escalations": []map[string]any{
				{
					"run_id":       "plr_e1",
					"playbook":     "pbs_sysadmin_host_triage",
					"outcome":      "escalated",
					"escalated_to": "pbs_k8s_pod_crash_triage",
					"findings":     "runtime=kubectl detected",
				},
				{
					"run_id":   "plr_e2",
					"playbook": "pbs_k8s_pod_crash_triage",
					"outcome":  "resolved",
					"findings": "no port-forward configured",
				},
			},
			"journeys": []map[string]any{
				{"phase": "triage", "trace_id": "trace-t1"},
				{"phase": "escalation:1", "trace_id": "trace-e1"},
				{"phase": "escalation:2", "trace_id": "trace-e2"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printIncidentJourney(srv.URL, "", "plr_t1", false)
	})

	if !strings.Contains(out, "intermediate hop — escalated further to pbs_k8s_pod_crash_triage") {
		t.Errorf("output missing escalation:1's intermediate-hop description, got:\n%s", out)
	}
	if !strings.Contains(out, "terminal escalation hop — investigation concluded here") {
		t.Errorf("output missing escalation:2's terminal-hop description, got:\n%s", out)
	}
	// The bug this test guards against: both hops printed as the same
	// generic "not yet resolved" text.
	if strings.Count(out, "not yet resolved") != 0 {
		t.Errorf("escalation:2 (terminal, resolved) incorrectly still labeled as 'not yet resolved', got:\n%s", out)
	}
}

// ── printJourneyDetail: HasTargetDrift / HasMismatch rendering ────────────

// TestPrintJourneyDetail_TargetDriftWarning guards against the gap found
// during a coverage review: journeySummary (formerly this package's own
// hand-rolled mirror of audit.JourneySummary, now an alias for it — Part E,
// v0.26) didn't know about has_target_drift at all, so a journey with real
// target-scope drift rendered as fully clean in this exact CLI — the same
// tool used throughout this session to inspect journeys.
func TestPrintJourneyDetail_TargetDriftWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{
				"trace_id":         "tr_drift1",
				"started_at":       time.Now().UTC().Format(time.RFC3339),
				"outcome":          "target_drift_detected",
				"has_mismatch":     false,
				"has_target_drift": true,
				"tools_used":       []string{"check_connection"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_drift1", false)
	})

	if !strings.Contains(out, "TARGET DRIFT WARNING") {
		t.Errorf("output missing TARGET DRIFT WARNING section for has_target_drift=true, got:\n%s", out)
	}
	if strings.Contains(out, "FABRICATION WARNING") {
		t.Errorf("output should not show FABRICATION WARNING when has_mismatch=false, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_VerifiedWarningOutcome_ShowsLayer1Verification proves
// the new Layer 1 backfill line renders next to Retries: when the journey's
// outcome is one of the post-mutation re-verification failure states, and
// that it carries the [Layer 1] label from internal/audit.LayerIntraAgentVerification.
func TestPrintJourneyDetail_VerifiedWarningOutcome_ShowsLayer1Verification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{
				"trace_id":    "tr_verifywarn1",
				"started_at":  time.Now().UTC().Format(time.RFC3339),
				"outcome":     "verified_warning",
				"retry_count": 1,
				"tools_used":  []string{"restart_service"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_verifywarn1", false)
	})

	if !strings.Contains(out, "[Layer 1]") {
		t.Errorf("output missing [Layer 1] verification warning for outcome=verified_warning, got:\n%s", out)
	}
	if !strings.Contains(out, "post-action re-verification did not confirm the change stuck") {
		t.Errorf("output missing Layer 1 warning text, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_ResolvedOutcome_NoLayer1Verification is the inverse
// case — a clean "resolved" outcome must not show the Layer 1 warning line.
func TestPrintJourneyDetail_ResolvedOutcome_NoLayer1Verification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{
				"trace_id":   "tr_resolved1",
				"started_at": time.Now().UTC().Format(time.RFC3339),
				"outcome":    "resolved",
				"tools_used": []string{"restart_service"},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_resolved1", false)
	})

	if strings.Contains(out, "[Layer 1]") {
		t.Errorf("output should not show [Layer 1] verification warning for outcome=resolved, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_MismatchWarning_NoDriftWarning is the inverse case —
// confirms the two warning sections are independently gated, not accidentally
// coupled by the fix above.
func TestPrintJourneyDetail_MismatchWarning_NoDriftWarning(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{
				"trace_id":         "tr_mismatch1",
				"started_at":       time.Now().UTC().Format(time.RFC3339),
				"outcome":          "unverified_claim",
				"has_mismatch":     true,
				"has_target_drift": false,
				"tools_used":       []string{},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_mismatch1", false)
	})

	if !strings.Contains(out, "FABRICATION WARNING") {
		t.Errorf("output missing FABRICATION WARNING section for has_mismatch=true, got:\n%s", out)
	}
	if strings.Contains(out, "TARGET DRIFT WARNING") {
		t.Errorf("output should not show TARGET DRIFT WARNING when has_target_drift=false, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_TargetDriftWarning_ShowsDetail proves the TARGET
// DRIFT WARNING section shows the offending tool/connection-string pairs from
// the raw delegation_verification event, not just the generic boilerplate —
// closing the gap where vault journey had no way to show which tool actually
// drifted without a separate manual curl to auditd.
func TestPrintJourneyDetail_TargetDriftWarning_ShowsDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/journeys"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"trace_id":         "tr_driftdetail1",
					"started_at":       time.Now().UTC().Format(time.RFC3339),
					"outcome":          "target_drift_detected",
					"has_mismatch":     false,
					"has_target_drift": true,
					"tools_used":       []string{"get_pods"},
				},
			})
		case strings.Contains(r.URL.Path, "/events"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"event_type": "delegation_verification",
					"delegation_verification": map[string]any{
						"agent":        "k8s_agent",
						"target_drift": []string{"pg-cluster-minikube"},
						"target_drift_detail": []map[string]any{
							{"tool": "get_pods", "connection_string": "pg-cluster-minikube"},
						},
					},
				},
			})
		default:
			w.Write([]byte("[]")) //nolint:errcheck
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_driftdetail1", false)
	})

	if !strings.Contains(out, "TARGET DRIFT WARNING") {
		t.Fatalf("output missing TARGET DRIFT WARNING section, got:\n%s", out)
	}
	if !strings.Contains(out, "get_pods → pg-cluster-minikube") {
		t.Errorf("output missing tool-attributed drift detail, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_MismatchWarning_ShowsNarratedTools proves the
// FABRICATION WARNING section shows which narrated tool(s) were never
// confirmed, from the raw delegation_verification event.
func TestPrintJourneyDetail_MismatchWarning_ShowsNarratedTools(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/journeys"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"trace_id":     "tr_mismatchdetail1",
					"started_at":   time.Now().UTC().Format(time.RFC3339),
					"outcome":      "unverified_claim",
					"has_mismatch": true,
					"tools_used":   []string{},
				},
			})
		case strings.Contains(r.URL.Path, "/events"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"event_type": "delegation_verification",
					"delegation_verification": map[string]any{
						"agent":                  "db_agent",
						"narrated_not_confirmed": []string{"cancel_query"},
					},
				},
			})
		default:
			w.Write([]byte("[]")) //nolint:errcheck
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_mismatchdetail1", false)
	})

	if !strings.Contains(out, "FABRICATION WARNING") {
		t.Fatalf("output missing FABRICATION WARNING section, got:\n%s", out)
	}
	if !strings.Contains(out, "Narrated but unconfirmed: cancel_query") {
		t.Errorf("output missing narrated-not-confirmed detail, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_TargetDriftWarning_FallsBackToPlainValues proves the
// TARGET DRIFT WARNING section still shows the plain drifted values when
// TargetDriftDetail is empty (e.g. events recorded before target_drift_detail
// shipped) instead of silently showing nothing extra.
func TestPrintJourneyDetail_TargetDriftWarning_FallsBackToPlainValues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/journeys"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"trace_id":         "tr_driftfallback1",
					"started_at":       time.Now().UTC().Format(time.RFC3339),
					"outcome":          "target_drift_detected",
					"has_target_drift": true,
					"tools_used":       []string{"get_pods"},
				},
			})
		case strings.Contains(r.URL.Path, "/events"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"event_type": "delegation_verification",
					"delegation_verification": map[string]any{
						"agent":        "k8s_agent",
						"target_drift": []string{"pg-cluster-minikube"},
					},
				},
			})
		default:
			w.Write([]byte("[]")) //nolint:errcheck
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_driftfallback1", false)
	})

	if !strings.Contains(out, "Drifted to: pg-cluster-minikube") {
		t.Errorf("output missing plain-value fallback, got:\n%s", out)
	}
}

// TestPrintJourneyDetail_ProtocolViolationWarning_ShowsAgent proves the
// PROTOCOL VIOLATION WARNING section shows which agent's hop violated the
// protocol, from the raw delegation_verification event — the third of the
// three warning sections wired to fetchDelegationVerificationEvents, closing
// out the last untested case (FABRICATION and TARGET DRIFT are covered by
// the tests above).
func TestPrintJourneyDetail_ProtocolViolationWarning_ShowsAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/journeys"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"trace_id":               "tr_pvdetail1",
					"started_at":             time.Now().UTC().Format(time.RFC3339),
					"outcome":                "protocol_violation",
					"has_protocol_violation": true,
					"tools_used":             []string{},
				},
			})
		case strings.Contains(r.URL.Path, "/events"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"event_type": "delegation_verification",
					"delegation_verification": map[string]any{
						"agent":              "sysadmin_agent",
						"protocol_violation": true,
					},
				},
			})
		default:
			w.Write([]byte("[]")) //nolint:errcheck
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_pvdetail1", false)
	})

	if !strings.Contains(out, "PROTOCOL VIOLATION WARNING") {
		t.Fatalf("output missing PROTOCOL VIOLATION WARNING section, got:\n%s", out)
	}
	if !strings.Contains(out, "Agent(s): sysadmin_agent") {
		t.Errorf("output missing agent detail, got:\n%s", out)
	}
}

// ── printToolCallIntegrity / buildToolCallTurns ──────────────────────────

// TestBuildToolCallTurns_NamesTheDroppedTool is the deterministic regression
// test for the exact real-world failure this feature exists for
// (get_config_parameter, found live 2026-09-19/20 — see
// project_fabrication_detection_followups.md): a turn declares 2 tools, only
// 1 actually reaches tool_execution. Unlike the live incident, this is fully
// reproducible — no dependency on the model's own non-determinism.
func TestBuildToolCallTurns_NamesTheDroppedTool(t *testing.T) {
	events := []journeyEvent{
		{EventType: "agent_reasoning", AgentReasoning: &journeyReasoning{ToolCalls: []string{"check_connection"}}},
		{EventType: "tool_invoked", PolicyDecision: &journeyPolicyDecision{ToolName: "check_connection"}},
		{EventType: "policy_decision", PolicyDecision: &journeyPolicyDecision{ToolName: "check_connection"}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "check_connection"}},

		{EventType: "agent_reasoning", AgentReasoning: &journeyReasoning{ToolCalls: []string{"get_config_parameter", "get_session_info"}}},
		{EventType: "tool_invoked", PolicyDecision: &journeyPolicyDecision{ToolName: "get_session_info"}},
		{EventType: "policy_decision", PolicyDecision: &journeyPolicyDecision{ToolName: "get_session_info"}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
		// get_config_parameter never reaches any downstream event.
	}

	turns := buildToolCallTurns(events)
	if len(turns) != 2 {
		t.Fatalf("len(turns) = %d, want 2", len(turns))
	}

	clean := turns[0]
	if len(clean.Missing) != 0 {
		t.Errorf("turn 1 Missing = %v, want none (fully confirmed)", clean.Missing)
	}
	if clean.InvokedCount != 1 || clean.PolicyCount != 1 || clean.ExecutedCount != 1 {
		t.Errorf("turn 1 counts = invoked=%d policy=%d executed=%d, want 1/1/1", clean.InvokedCount, clean.PolicyCount, clean.ExecutedCount)
	}

	dropped := turns[1]
	if len(dropped.Missing) != 1 || dropped.Missing[0] != "get_config_parameter" {
		t.Fatalf("turn 2 Missing = %v, want [get_config_parameter]", dropped.Missing)
	}
	if dropped.InvokedCount != 1 || dropped.PolicyCount != 1 || dropped.ExecutedCount != 1 {
		t.Errorf("turn 2 counts = invoked=%d policy=%d executed=%d, want 1/1/1 (only get_session_info reached each stage)", dropped.InvokedCount, dropped.PolicyCount, dropped.ExecutedCount)
	}
}

// TestBuildToolCallTurns_DuplicateDeclaredTool_NotFalselyMissing proves the
// multiset-diff correctly handles a tool declared and executed more than
// once in the same turn (a real pattern seen live: 3 identical parallel
// get_session_info calls) — a naive set-membership diff would have nothing
// to say about count, but would at least still be correct; this guards
// against a cruder implementation (e.g. "declared name not present anywhere
// in executed names") that would work by accident for singletons but not for
// this case, since a set-based check can't tell "3 declared, 2 executed"
// from "3 declared, 3 executed".
func TestBuildToolCallTurns_DuplicateDeclaredTool_NotFalselyMissing(t *testing.T) {
	events := []journeyEvent{
		{EventType: "agent_reasoning", AgentReasoning: &journeyReasoning{ToolCalls: []string{"get_session_info", "get_session_info", "get_session_info"}}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
	}

	turns := buildToolCallTurns(events)
	if len(turns) != 1 {
		t.Fatalf("len(turns) = %d, want 1", len(turns))
	}
	if len(turns[0].Missing) != 0 {
		t.Errorf("Missing = %v, want none (all 3 declared calls were confirmed executed)", turns[0].Missing)
	}
	if turns[0].ExecutedCount != 3 {
		t.Errorf("ExecutedCount = %d, want 3", turns[0].ExecutedCount)
	}
}

// TestBuildToolCallTurns_DuplicateDeclaredTool_PartialDropDetected is the
// asymmetric case the previous test's naive-set-check concern actually
// guards against: 3 declared, only 2 executed — must report exactly 1
// missing, not 0 (set membership would say "present, therefore not
// missing") and not 3 (that would be wrong the other way).
func TestBuildToolCallTurns_DuplicateDeclaredTool_PartialDropDetected(t *testing.T) {
	events := []journeyEvent{
		{EventType: "agent_reasoning", AgentReasoning: &journeyReasoning{ToolCalls: []string{"get_session_info", "get_session_info", "get_session_info"}}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
		{EventType: "tool_execution", ToolExecution: &journeyToolExec{Name: "get_session_info"}},
	}

	turns := buildToolCallTurns(events)
	if len(turns) != 1 {
		t.Fatalf("len(turns) = %d, want 1", len(turns))
	}
	if len(turns[0].Missing) != 1 {
		t.Fatalf("Missing = %v, want exactly 1 entry (3 declared, 2 executed)", turns[0].Missing)
	}
}

// TestPrintJourneyDetail_ToolCallIntegrity_DetailGatesSection proves the new
// section only appears with --detail (matching EXECUTION TRACE's own gating,
// since both are driven by the same fetchRunEvents call), and that the
// rendered table names the dropped tool and labels it Layer 2.
func TestPrintJourneyDetail_ToolCallIntegrity_DetailGatesSection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/journeys"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"trace_id":        "tr_integrity1",
					"started_at":      time.Now().UTC().Format(time.RFC3339),
					"incident_run_id": "plr_integrity1",
					"outcome":         "success",
					"tools_used":      []string{"get_session_info"},
				},
			})
		case strings.Contains(r.URL.Path, "/events"):
			json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
				{
					"event_type":      "agent_reasoning",
					"agent_reasoning": map[string]any{"reasoning": "checking config and session", "tool_calls": []string{"get_config_parameter", "get_session_info"}},
				},
				{
					"event_type":      "tool_invoked",
					"policy_decision": map[string]any{"tool_name": "get_session_info"},
				},
				{
					"event_type": "tool_execution",
					"tool":       map[string]any{"name": "get_session_info"},
				},
			})
		default:
			w.Write([]byte("{}")) //nolint:errcheck
		}
	}))
	defer srv.Close()

	withoutDetail := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_integrity1", false)
	})
	if strings.Contains(withoutDetail, "TOOL CALL INTEGRITY") {
		t.Errorf("TOOL CALL INTEGRITY should not appear without --detail, got:\n%s", withoutDetail)
	}

	withDetail := captureStdout(func() {
		printJourneyDetail(srv.URL, "", "tr_integrity1", true)
	})
	if !strings.Contains(withDetail, "TOOL CALL INTEGRITY") {
		t.Fatalf("TOOL CALL INTEGRITY missing with --detail, got:\n%s", withDetail)
	}
	if !strings.Contains(withDetail, "["+audit.LayerDelegationVerification+"]") {
		t.Errorf("output missing Layer 2 label, got:\n%s", withDetail)
	}
	if !strings.Contains(withDetail, "get_config_parameter") {
		t.Errorf("output missing the dropped tool's name, got:\n%s", withDetail)
	}
}

// ── escalationHopDesc ─────────────────────────────────────────────────────

func TestEscalationHopDesc(t *testing.T) {
	escalations := []narrativeEscalationHop{
		{Outcome: "escalated", EscalatedTo: "pbs_k8s_pod_crash_triage"},
		{Outcome: "escalated", EscalatedTo: ""},
		{Outcome: "transitioned"},
		{Outcome: "resolved"},
		{Outcome: "some_future_outcome"},
		{Outcome: "transitioned", TransitionedTo: "pbs_pgbackrest_health_triage"},
	}

	tests := []struct {
		name  string
		phase string
		want  string
	}{
		{"escalated with target", "escalation:1", "intermediate hop — escalated further to pbs_k8s_pod_crash_triage"},
		{"escalated without target falls back", "escalation:2", "intermediate escalation hop — further diagnosis, not yet resolved"},
		{"transitioned is terminal, handed to remediation", "escalation:3", "terminal escalation hop — handed off to remediation"},
		{"resolved is terminal, investigation concluded", "escalation:4", "terminal escalation hop — investigation concluded here"},
		{"unknown outcome falls back", "escalation:5", "intermediate escalation hop — further diagnosis, not yet resolved"},
		{"index out of range falls back", "escalation:7", "intermediate escalation hop — further diagnosis, not yet resolved"},
		{"unparsable index falls back", "escalation:abc", "intermediate escalation hop — further diagnosis, not yet resolved"},
		{"merged phase suffix still resolves index 1", "escalation:1+remediation", "intermediate hop — escalated further to pbs_k8s_pod_crash_triage"},
		{"transitioned with explicit target names it, not generic 'remediation'", "escalation:6", "intermediate hop — transitioned to pbs_pgbackrest_health_triage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := escalationHopDesc(tt.phase, escalations)
			if got != tt.want {
				t.Errorf("escalationHopDesc(%q) = %q, want %q", tt.phase, got, tt.want)
			}
		})
	}
}

// ── postEvaluations primary_confidence ───────────────────────────────────

// ── wordWrap ──────────────────────────────────────────────────────────────

func TestWordWrap(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		maxWidth int
		indent   string
		want     string
	}{
		{
			"short text fits on one line",
			"hello world",
			20,
			"  ",
			"hello world",
		},
		{
			"exact fit",
			"hello world",
			11,
			"  ",
			"hello world",
		},
		{
			"wraps at word boundary",
			"one two three four five",
			13,
			"   ",
			"one two three\n   four five",
		},
		{
			"continuation indent applied",
			"alpha beta gamma delta epsilon",
			15,
			">>",
			"alpha beta\n>>gamma delta\n>>epsilon",
		},
		{
			"empty text",
			"",
			10,
			"  ",
			"",
		},
		{
			"single long word is not split",
			"superlongwordthatexceedswidth",
			10,
			"  ",
			"superlongwordthatexceedswidth",
		},
		{
			"irregular whitespace within maxWidth is normalized",
			"safe to      restart",
			70,
			"  ",
			"safe to restart",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wordWrap(tt.text, tt.maxWidth, tt.indent)
			if got != tt.want {
				t.Errorf("wordWrap(%q, %d, %q) =\n  %q\nwant\n  %q",
					tt.text, tt.maxWidth, tt.indent, got, tt.want)
			}
		})
	}
}

// ── fetchJourneys ─────────────────────────────────────────────────────────

func TestFetchJourneys_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/governance/journeys" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]journeySummary{ //nolint:errcheck
			{TraceID: "tr_abc123", Outcome: "resolved", IncidentRunID: "plr_001"},
			{TraceID: "tr_def456", Outcome: "abandoned"},
		})
	}))
	defer srv.Close()

	got, err := fetchJourneys(srv.URL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].TraceID != "tr_abc123" {
		t.Errorf("TraceID = %q, want tr_abc123", got[0].TraceID)
	}
	if got[0].IncidentRunID != "plr_001" {
		t.Errorf("IncidentRunID = %q, want plr_001", got[0].IncidentRunID)
	}
	if got[1].Outcome != "abandoned" {
		t.Errorf("Outcome = %q, want abandoned", got[1].Outcome)
	}
}

// TestFetchJourneys_DecodesPurposeFields locks in journeySummary's fix from
// a hand-rolled mirror to a direct audit.JourneySummary alias (Part E,
// v0.26): the old mirror never had Purpose/PurposeNote at all, so a gateway
// response carrying them would have silently dropped both on decode.
func TestFetchJourneys_DecodesPurposeFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]journeySummary{ //nolint:errcheck
			{TraceID: "tr_purpose1", Purpose: "incident_response", PurposeNote: "on-call escalation"},
		})
	}))
	defer srv.Close()

	got, err := fetchJourneys(srv.URL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	if got[0].Purpose != "incident_response" {
		t.Errorf("Purpose = %q, want incident_response", got[0].Purpose)
	}
	if got[0].PurposeNote != "on-call escalation" {
		t.Errorf("PurposeNote = %q, want %q", got[0].PurposeNote, "on-call escalation")
	}
}

func TestFetchJourneys_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	got, err := fetchJourneys(srv.URL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
}

func TestFetchJourneys_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchJourneys(srv.URL, "", nil)
	if err == nil {
		t.Fatal("expected error for 500, got nil")
	}
}

func TestFetchJourneys_NetworkError(t *testing.T) {
	_, err := fetchJourneys("http://127.0.0.1:19998", "", nil)
	if err == nil {
		t.Fatal("expected error for unreachable server, got nil")
	}
}

func TestFetchJourneys_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	fetchJourneys(srv.URL, "tok-xyz", nil) //nolint:errcheck
	if gotAuth != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want Bearer tok-xyz", gotAuth)
	}
}

func TestFetchJourneys_PassesQueryParams(t *testing.T) {
	var gotQuery map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = map[string]string{
			"limit":    r.URL.Query().Get("limit"),
			"since":    r.URL.Query().Get("since"),
			"category": r.URL.Query().Get("category"),
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	params := map[string]string{
		"limit":    "5",
		"since":    "48h",
		"category": "database",
	}
	fetchJourneys(srv.URL, "", params) //nolint:errcheck
	for k, want := range params {
		if gotQuery[k] != want {
			t.Errorf("query param %s = %q, want %q", k, gotQuery[k], want)
		}
	}
}

func TestFetchDelegationVerificationEvents_Found(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/governance/events" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]map[string]any{ //nolint:errcheck
			{
				"event_type": "delegation_verification",
				"delegation_verification": map[string]any{
					"agent":                  "k8s_agent",
					"target_drift":           []string{"pg-cluster-minikube"},
					"target_drift_detail":    []map[string]any{{"tool": "get_pods", "connection_string": "pg-cluster-minikube"}},
					"narrated_not_confirmed": []string{"restart_deployment"},
					"protocol_violation":     true,
				},
			},
			// Non-delegation_verification events in the same trace should be
			// filtered out (DelegationVerification field absent/null).
			{"event_type": "tool_execution"},
		})
	}))
	defer srv.Close()

	got, err := fetchDelegationVerificationEvents(srv.URL, "", "tr_abc123")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1 (non-delegation_verification event filtered out)", len(got))
	}
	if got[0].Agent != "k8s_agent" {
		t.Errorf("Agent = %q, want k8s_agent", got[0].Agent)
	}
	if len(got[0].TargetDriftDetail) != 1 || got[0].TargetDriftDetail[0].Tool != "get_pods" {
		t.Errorf("TargetDriftDetail = %+v, want [{get_pods pg-cluster-minikube}]", got[0].TargetDriftDetail)
	}
	if !got[0].ProtocolViolation {
		t.Error("ProtocolViolation = false, want true")
	}
	if gotQuery.Get("trace_id") != "tr_abc123" || gotQuery.Get("event_type") != "delegation_verification" {
		t.Errorf("query = %v, want trace_id=tr_abc123 event_type=delegation_verification", gotQuery)
	}
}

func TestFetchDelegationVerificationEvents_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	got, err := fetchDelegationVerificationEvents(srv.URL, "", "tr_none")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
}

func TestFetchDelegationVerificationEvents_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchDelegationVerificationEvents(srv.URL, "", "tr_abc123")
	if err == nil {
		t.Fatal("expected error for 500, got nil")
	}
}

func TestFetchJourneys_WithDelegations(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]journeySummary{ //nolint:errcheck
			{
				TraceID: "tr_deleg01",
				Delegations: []delegationSummary{
					{Intent: "diagnose slow query", Tools: []string{"get_db_info", "cancel_query"}},
				},
				ToolsUsed:   []string{"get_db_info", "cancel_query"},
				HasMismatch: true,
			},
		})
	}))
	defer srv.Close()

	got, err := fetchJourneys(srv.URL, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	if !got[0].HasMismatch {
		t.Error("HasMismatch = false, want true")
	}
	if len(got[0].Delegations) != 1 {
		t.Fatalf("Delegations len = %d, want 1", len(got[0].Delegations))
	}
	if got[0].Delegations[0].Intent != "diagnose slow query" {
		t.Errorf("Intent = %q, want diagnose slow query", got[0].Delegations[0].Intent)
	}
}

// ── fetchIncidentsList / vaultIncidentsRecent ─────────────────────────────

func TestFetchIncidentsList_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"count": 2,
			"incidents": []audit.Incident{
				{IncidentID: "inc_aaa111", EntryRunID: "plr_aaa111", SeriesID: "pbs_db_triage", Origin: "real", Status: "resolved"},
				{IncidentID: "inc_bbb222", EntryRunID: "plr_bbb222", SeriesID: "pbs_k8s_triage", Origin: "faulttest", Status: "escalated"},
			},
		})
	}))
	defer srv.Close()

	got, err := fetchIncidentsList(srv.URL, "", 10, "", "", "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].IncidentID != "inc_aaa111" {
		t.Errorf("IncidentID = %q, want inc_aaa111", got[0].IncidentID)
	}
	if got[1].Origin != "faulttest" {
		t.Errorf("Origin = %q, want faulttest", got[1].Origin)
	}
}

func TestFetchIncidentsList_PassesLimit(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchIncidentsList(srv.URL, "", 7, "", "", "") //nolint:errcheck
	if gotQuery.Get("limit") != "7" {
		t.Errorf("limit = %q, want 7", gotQuery.Get("limit"))
	}
}

// TestFetchIncidentsList_PassesOriginStatusAttribution proves the three new
// filter params reach the outgoing query string, closing the gap where
// `vault incidents` could visually show ORIGIN/STATUS/ATTRIBUTION columns
// but had no way to narrow the query itself before them.
func TestFetchIncidentsList_PassesOriginStatusAttribution(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchIncidentsList(srv.URL, "", 10, "real", "resolved", "connection_pool_saturation") //nolint:errcheck

	cases := map[string]string{
		"origin":      "real",
		"status":      "resolved",
		"attribution": "connection_pool_saturation",
	}
	for key, want := range cases {
		if got := gotQuery.Get(key); got != want {
			t.Errorf("query param %q = %q, want %q", key, got, want)
		}
	}
}

// TestFetchIncidentsList_OmitsFiltersWhenEmpty proves an empty origin/
// status/attribution sends no corresponding query param at all — not an
// empty-string param that could be misread server-side as "filter to the
// empty string" rather than "no filter."
func TestFetchIncidentsList_OmitsFiltersWhenEmpty(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchIncidentsList(srv.URL, "", 10, "", "", "") //nolint:errcheck

	for _, key := range []string{"origin", "status", "attribution"} {
		if gotQuery.Has(key) {
			t.Errorf("query param %q present = %q, want omitted when empty", key, gotQuery.Get(key))
		}
	}
}

func TestFetchIncidentsList_OmitsLimitWhenZero(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchIncidentsList(srv.URL, "", 0, "", "", "") //nolint:errcheck
	if gotQuery.Has("limit") {
		t.Errorf("limit param present = %q, want omitted when limit<=0", gotQuery.Get("limit"))
	}
}

func TestFetchIncidentsList_SendsAuth(t *testing.T) {
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchIncidentsList(srv.URL, "tok-xyz", 10, "", "", "") //nolint:errcheck
	if gotHeader != "Bearer tok-xyz" {
		t.Errorf("Authorization = %q, want Bearer tok-xyz", gotHeader)
	}
}

func TestFetchIncidentsList_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchIncidentsList(srv.URL, "", 10, "", "", "")
	if err == nil {
		t.Error("expected error for 500 response, got nil")
	}
}

func TestFetchIncidentsList_NetworkError(t *testing.T) {
	_, err := fetchIncidentsList("http://127.0.0.1:19997", "", 10, "", "", "")
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

// TestVaultIncidentsRecent_ShowsOriginStatusBundleDraft is the real-caller-
// level test proving vaultIncidentsRecent surfaces the incidents table's own
// fields (origin/status/bundle_path/draft_playbook_id) directly — not a
// trace_id-prefix guess (the pre-v0.29 heuristic this replaced).
func TestVaultIncidentsRecent_ShowsOriginStatusBundleDraft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"count": 2,
			"incidents": []audit.Incident{
				{
					IncidentID: "inc_real01", EntryRunID: "plr_real01", SeriesID: "pbs_replication_lag",
					Origin: "real", Status: "escalated", Attribution: "replica-disconnected",
					BundlePath: "/data/incidents/x.tar.gz", DraftPlaybookID: "pb_draft01",
					DetectedAt: time.Now().UTC(),
				},
				{
					IncidentID: "inc_fault01", EntryRunID: "plr_fault01", SeriesID: "pbs_db_max_connections",
					Origin: "faulttest", Status: "open",
					DetectedAt: time.Now().UTC(),
				},
			},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultIncidentsRecent(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}, 20, false, "", "", "")
	})

	for _, want := range []string{
		"inc_real01", "real", "escalated", "replica-disconnected", "yes", // bundle+draft both yes
		"inc_fault01", "faulttest", "open",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q, got:\n%s", want, out)
		}
	}
}

// TestVaultIncidents_CLIFlags_ForwardOriginStatusAttribution is the
// end-to-end proof (flag parsing -> vaultIncidentsRecent -> fetchIncidentsList
// -> HTTP query) that `vault incidents --origin --status --attribution`
// actually narrows the query, not just that the lower-level functions do in
// isolation (TestFetchIncidentsList_PassesOriginStatusAttribution above).
func TestVaultIncidents_CLIFlags_ForwardOriginStatusAttribution(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	captureStdout(func() {
		vaultIncidents([]string{
			"--gateway", srv.URL,
			"--origin", "real",
			"--status", "open",
			"--attribution", "lock_contention",
		})
	})

	cases := map[string]string{
		"origin":      "real",
		"status":      "open",
		"attribution": "lock_contention",
	}
	for key, want := range cases {
		if got := gotQuery.Get(key); got != want {
			t.Errorf("query param %q = %q, want %q", key, got, want)
		}
	}
}

// TestVaultIncidents_SeriesDrilldown_MergesOriginBundleDraft proves the
// series/fault drilldown (`vault incidents <series-or-fault-id>`) merges in
// the incidents table's origin/bundle_path/draft_playbook_id fields
// alongside its existing per-run DIAG/REMEDIATION/FEEDBACK/SCORE/FINDINGS
// columns, via one extra GET /api/v1/incidents call (not one per run).
func TestVaultIncidents_SeriesDrilldown_MergesOriginBundleDraft(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/fleet/playbook-runs" && r.URL.Query().Get("series_id") == "pbs_k8s_pod_crash_triage":
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"runs": []incidentRun{
					{RunID: "plr_test1", SeriesID: "pbs_k8s_pod_crash_triage", Outcome: "transitioned", StartedAt: time.Now().UTC().Format(time.RFC3339)},
				},
			})
		case r.URL.Path == "/api/v1/incidents":
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"count": 1,
				"incidents": []audit.Incident{
					{IncidentID: "inc_test1", EntryRunID: "plr_test1", SeriesID: "pbs_k8s_pod_crash_triage",
						Origin: "faulttest", BundlePath: "/data/incidents/x.tar.gz", DraftPlaybookID: "pb_test1"},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultIncidents([]string{"--gateway", srv.URL, "pbs_k8s_pod_crash_triage"})
	})

	for _, want := range []string{"plr_test1", "faulttest", "yes"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q, got:\n%s", want, out)
		}
	}
}

func TestVaultIncidentsRecent_NoIncidents_PrintsHint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"incidents": []audit.Incident{}, "count": 0}) //nolint:errcheck
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultIncidentsRecent(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}, 20, false, "", "", "")
	})

	if !strings.Contains(out, "No recent incidents found.") {
		t.Errorf("output missing no-incidents message, got:\n%s", out)
	}
}

// ── postEvaluations primary_confidence ───────────────────────────────────

func TestPostEvaluations_IncludesPrimaryConfidence(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	results := []EvalResult{{
		RunID:             "plr_pc01",
		PrimaryConfidence: 0.88,
		OverallScore:      0.85,
	}}
	postEvaluations(srv.URL, "", results)

	if v, ok := gotBody["primary_confidence"]; !ok || v != 0.88 {
		t.Errorf("primary_confidence = %v (ok=%v), want 0.88", gotBody["primary_confidence"], ok)
	}
}

// ── purgeOrphanDrafts ─────────────────────────────────────────────────────

type testDraft = struct {
	PlaybookID string `json:"playbook_id"`
	SeriesID   string `json:"series_id"`
	Version    string `json:"version"`
	Name       string `json:"name"`
	Source     string `json:"source"`
	CreatedAt  string `json:"created_at"`
}

func TestPurgeOrphanDrafts_DeletesOnlyOrphans(t *testing.T) {
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		// URL: /api/v1/fleet/playbooks/{id}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		deleted = append(deleted, id)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	drafts := []testDraft{
		{PlaybookID: "pb_orphan1", SeriesID: "pbs_generated_abc123", Name: "Orphan 1"},
		{PlaybookID: "pb_pinned1", SeriesID: "pbs_connection_remediate", Name: "Pinned"},
		{PlaybookID: "pb_orphan2", SeriesID: "pbs_generated_def456", Name: "Orphan 2"},
	}

	n := purgeOrphanDrafts(srv.URL, "", drafts)
	if n != 2 {
		t.Errorf("purged %d, want 2", n)
	}
	if len(deleted) != 2 {
		t.Errorf("DELETE called %d times, want 2; deleted: %v", len(deleted), deleted)
	}
	for _, id := range deleted {
		if id == "pb_pinned1" {
			t.Error("pb_pinned1 (non-orphan) must not be deleted")
		}
	}
}

func TestPurgeOrphanDrafts_NoneWhenAllPinned(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	drafts := []testDraft{
		{PlaybookID: "pb_pinned1", SeriesID: "pbs_connection_remediate"},
		{PlaybookID: "pb_pinned2", SeriesID: "pbs_wal_stale_slot"},
	}
	n := purgeOrphanDrafts(srv.URL, "", drafts)
	if n != 0 {
		t.Errorf("purged %d, want 0", n)
	}
	if called {
		t.Error("DELETE must not be called when no orphans exist")
	}
}

func TestPurgeOrphanDrafts_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	drafts := []testDraft{
		{PlaybookID: "pb_orphan1", SeriesID: "pbs_generated_abc"},
	}
	purgeOrphanDrafts(srv.URL, "my-key", drafts)
	if gotAuth != "Bearer my-key" {
		t.Errorf("Authorization = %q, want Bearer my-key", gotAuth)
	}
}

func TestPurgeOrphanDrafts_SkipsOnServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	drafts := []testDraft{
		{PlaybookID: "pb_orphan1", SeriesID: "pbs_generated_abc"},
	}
	n := purgeOrphanDrafts(srv.URL, "", drafts)
	if n != 0 {
		t.Errorf("purged %d, want 0 (server error should skip, not count)", n)
	}
}

// ── fetchPlaybookByID ─────────────────────────────────────────────────────

func TestFetchPlaybookByID_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/playbooks/pb_abc" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"playbook_id": "pb_abc",
			"series_id":   "pbs_test",
			"version":     "1.3",
			"name":        "Test Playbook",
			"guidance":    "Check connections first.",
			"is_active":   true,
		})
	}))
	defer srv.Close()

	pb, err := fetchPlaybookByID(srv.URL, "", "pb_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pb.PlaybookID != "pb_abc" {
		t.Errorf("playbook_id = %q, want pb_abc", pb.PlaybookID)
	}
	if pb.Version != "1.3" {
		t.Errorf("version = %q, want 1.3", pb.Version)
	}
	if pb.Guidance != "Check connections first." {
		t.Errorf("guidance = %q, want 'Check connections first.'", pb.Guidance)
	}
	if !pb.IsActive {
		t.Error("is_active should be true")
	}
}

func TestFetchPlaybookByID_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchPlaybookByID(srv.URL, "", "pb_x")
	if err == nil {
		t.Error("expected error for 500 status, got nil")
	}
}

func TestFetchPlaybookByID_NetworkError(t *testing.T) {
	_, err := fetchPlaybookByID("http://127.0.0.1:19999", "", "pb_x")
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

func TestFetchPlaybookByID_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"playbook_id": "pb_x"}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchPlaybookByID(srv.URL, "my-key", "pb_x") //nolint:errcheck
	if gotAuth != "Bearer my-key" {
		t.Errorf("Authorization = %q, want Bearer my-key", gotAuth)
	}
}

func TestFetchPlaybookByID_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	_, err := fetchPlaybookByID(srv.URL, "", "pb_x")
	if err == nil {
		t.Error("expected error for invalid JSON response, got nil")
	}
}

// ── nextVersion ───────────────────────────────────────────────────────────

func TestNextVersion(t *testing.T) {
	cases := []struct {
		input string
		want  string
	}{
		{"", "1.0"},
		{"1.3", "1.4"},
		{"1.0", "1.1"},
		{"2", "3"},
		{"1.3.0", "1.3.1"},
		{"2.10", "2.11"},
		{"1.abc", "1.abc.1"}, // non-numeric last segment → append .1
	}
	for _, tc := range cases {
		got := nextVersion(tc.input)
		if got != tc.want {
			t.Errorf("nextVersion(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// ── pickBestRunForSuggest ─────────────────────────────────────────────────

func makeRunsServer(t *testing.T, runs []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"runs": runs}) //nolint:errcheck
	}))
}

// The run a suggestion is made from is named, with its outcome and start time in UTC,
// so it can be looked up with `vault incidents` without working back from the trace.
func TestPickRunForSuggest_NamesTheRun(t *testing.T) {
	srv := makeRunsServer(t, []map[string]any{
		{"run_id": "plr_trans1", "outcome": "transitioned", "started_at": "2026-12-01T12:00:00Z"},
		{"run_id": "plr_res1", "outcome": "resolved", "started_at": "2026-12-01T12:16:43-05:00"},
	})
	defer srv.Close()

	_, run, err := pickRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := selectedRunLine(run), "Selected run: plr_res1 (resolved, 2026-12-01 17:16 UTC)"; got != want {
		t.Errorf("selectedRunLine = %q, want %q", got, want)
	}
	if got := selectedRunLine(incidentRun{RunID: "plr_x", Outcome: "resolved", StartedAt: "not a time"}); got != "Selected run: plr_x (resolved, not a time)" {
		t.Errorf("an unparseable time is shown as given, got %q", got)
	}
}

func TestPickBestRunForSuggest_PrefersResolved(t *testing.T) {
	srv := makeRunsServer(t, []map[string]any{
		{"run_id": "plr_trans1", "outcome": "transitioned"},
		{"run_id": "plr_trans2", "outcome": "transitioned"},
		{"run_id": "plr_res1", "outcome": "resolved"},
		{"run_id": "plr_trans3", "outcome": "transitioned"},
	})
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "plr_res1" {
		t.Errorf("got %q, want plr_res1 (resolved should be preferred over transitioned)", got)
	}
}

func TestPickBestRunForSuggest_FallsBackToTransitioned(t *testing.T) {
	srv := makeRunsServer(t, []map[string]any{
		{"run_id": "plr_trans1", "outcome": "transitioned"},
		{"run_id": "plr_trans2", "outcome": "transitioned"},
	})
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "plr_trans1" {
		t.Errorf("got %q, want plr_trans1 (first transitioned when no resolved exists)", got)
	}
}

func TestPickBestRunForSuggest_ErrorWhenNoUsableRuns(t *testing.T) {
	srv := makeRunsServer(t, []map[string]any{
		{"run_id": "plr_esc1", "outcome": "escalated"},
		{"run_id": "plr_fail1", "outcome": "failed"},
	})
	defer srv.Close()

	_, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err == nil {
		t.Error("expected error when no resolved or transitioned runs exist, got nil")
	}
}

func TestPickBestRunForSuggest_NetworkError(t *testing.T) {
	_, err := pickBestRunForSuggest("http://127.0.0.1:19999", "", "pbs_test")
	if err == nil {
		t.Error("expected error for unreachable server, got nil")
	}
}

// makeRunsAndIncidentServer serves runs on /api/v1/fleet/playbook-runs and
// an incident response on /api/v1/incidents/{id}. The incident response may
// include journeys so tests can verify trace-ID resolution.
func makeRunsAndIncidentServer(t *testing.T, runs []map[string]any, incidentByID map[string]map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/api/v1/incidents/") {
			id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			if incident, ok := incidentByID[id]; ok {
				json.NewEncoder(w).Encode(incident) //nolint:errcheck
				return
			}
			w.WriteHeader(http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": runs}) //nolint:errcheck
	}))
}

func TestPickBestRunForSuggest_ResolvesTriageJourneyTrace(t *testing.T) {
	// When the incident has a triage journey, pickBestRunForSuggest should
	// return the journey trace_id instead of the plr_* run ID so that
	// from-trace can find audit_events (which are keyed to the journey trace).
	runs := []map[string]any{
		{"run_id": "plr_abc123", "outcome": "resolved"},
	}
	incidents := map[string]map[string]any{
		"plr_abc123": {
			"incident_id": "plr_abc123",
			"journeys": []map[string]any{
				{"phase": "triage", "trace_id": "faulttest-abc123-db-max-connections"},
				{"phase": "remediation", "trace_id": "faulttest-abc123-db-max-connections-remed"},
			},
		},
	}
	srv := makeRunsAndIncidentServer(t, runs, incidents)
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "faulttest-abc123-db-max-connections" {
		t.Errorf("got %q, want faulttest-abc123-db-max-connections (triage journey trace)", got)
	}
}

func TestPickBestRunForSuggest_FallsBackToPLRWhenNoJourneys(t *testing.T) {
	// When the incident has no journeys (e.g. older run), return the PLR ID.
	runs := []map[string]any{
		{"run_id": "plr_nojourneys", "outcome": "resolved"},
	}
	incidents := map[string]map[string]any{
		"plr_nojourneys": {
			"incident_id": "plr_nojourneys",
			"journeys":    []map[string]any{},
		},
	}
	srv := makeRunsAndIncidentServer(t, runs, incidents)
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "plr_nojourneys" {
		t.Errorf("got %q, want plr_nojourneys (PLR fallback when no triage journey)", got)
	}
}

func TestPickBestRunForSuggest_FallsBackToPLRWhenIncidentFetchFails(t *testing.T) {
	// When the incident endpoint returns 404, return the PLR ID rather than erroring.
	runs := []map[string]any{
		{"run_id": "plr_old", "outcome": "resolved"},
	}
	srv := makeRunsAndIncidentServer(t, runs, map[string]map[string]any{}) // no incident entries → 404
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "plr_old" {
		t.Errorf("got %q, want plr_old (PLR fallback when incident returns 404)", got)
	}
}

func TestPickBestRunForSuggest_IgnoresRemediationJourney(t *testing.T) {
	// When the incident has only a remediation journey (no triage), fall back to PLR.
	runs := []map[string]any{
		{"run_id": "plr_remonly", "outcome": "resolved"},
	}
	incidents := map[string]map[string]any{
		"plr_remonly": {
			"incident_id": "plr_remonly",
			"journeys": []map[string]any{
				{"phase": "remediation", "trace_id": "faulttest-remonly-remed"},
			},
		},
	}
	srv := makeRunsAndIncidentServer(t, runs, incidents)
	defer srv.Close()

	got, err := pickBestRunForSuggest(srv.URL, "", "pbs_test")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "plr_remonly" {
		t.Errorf("got %q, want plr_remonly (no triage journey → PLR fallback)", got)
	}
}

// ── compareVersions ────────────────────────────────────────────────────────

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int // sign only: <0, 0, >0
	}{
		{"1.3", "1.4", -1},
		{"1.4", "1.3", 1},
		{"1.3", "1.3", 0},
		{"2", "1.9", 1},
		{"1.10", "1.9", 1},
		{"", "1.0", -1},
		{"1.0", "", 1},
		{"", "", 0},
	}
	sign := func(n int) int {
		if n < 0 {
			return -1
		}
		if n > 0 {
			return 1
		}
		return 0
	}
	for _, tc := range cases {
		got := sign(compareVersions(tc.a, tc.b))
		if got != tc.want {
			t.Errorf("compareVersions(%q, %q) sign = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

// ── vault diff two-ID mode ─────────────────────────────────────────────────

func makeDiffPlaybookServer(t *testing.T, playbooks map[string]*diffPlaybook) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// GET /api/v1/fleet/playbooks/{id}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if len(parts) < 5 || parts[4] == "" {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		id := parts[4]
		pb, ok := playbooks[id]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pb)
	}))
}

func TestCompareVersions_TwoIDOrdering(t *testing.T) {
	// Verify that in two-ID mode the lower version is treated as "before".
	// We just test compareVersions ordering; the full CLI wiring is covered by
	// TestCompareVersions above and integration tests.
	if compareVersions("1.3", "1.4") >= 0 {
		t.Error("1.3 should be less than 1.4")
	}
	if compareVersions("1.4", "1.3") <= 0 {
		t.Error("1.4 should be greater than 1.3")
	}
	if compareVersions("1.3", "1.3") != 0 {
		t.Error("equal versions should compare as 0")
	}
}

func TestFetchPlaybookByID_ReturnsCorrectPlaybook(t *testing.T) {
	want := &diffPlaybook{
		PlaybookID:  "pb_v13",
		SeriesID:    "pbs_conn",
		Version:     "1.3",
		Name:        "Conn Remediate",
		Description: "old description",
		Guidance:    "old guidance",
		IsActive:    false,
	}
	srv := makeDiffPlaybookServer(t, map[string]*diffPlaybook{"pb_v13": want})
	defer srv.Close()

	got, err := fetchPlaybookByID(srv.URL, "test-key", "pb_v13")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.PlaybookID != want.PlaybookID || got.Version != want.Version {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestFetchPlaybookByID_Returns404AsError(t *testing.T) {
	srv := makeDiffPlaybookServer(t, map[string]*diffPlaybook{})
	defer srv.Close()

	_, err := fetchPlaybookByID(srv.URL, "", "pb_missing")
	if err == nil {
		t.Error("expected error for 404, got nil")
	}
}

// ── printVersionTable / SUCCESS% ──────────────────────────────────────────

func TestPrintVersionTable_SuccessRateCombinesResolvedAndTransitioned(t *testing.T) {
	// Capture stdout.
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	printVersionTable("TRIAGE  pbs_test", []versionStats{
		{Version: "1.0", IsActive: false, TotalRuns: 10, Resolved: 3, ResolutionRate: 0.3, Transitioned: 5, TransitionRate: 0.5},
		{Version: "1.1", IsActive: true, TotalRuns: 4, Resolved: 2, ResolutionRate: 0.5, Transitioned: 1, TransitionRate: 0.25},
	})

	w.Close()
	os.Stdout = old
	var buf strings.Builder
	io.Copy(&buf, r) //nolint:errcheck
	out := buf.String()

	// v1.0: resolved(30%) + transitioned(50%) = 80%
	if !strings.Contains(out, "80%") {
		t.Errorf("expected 80%% success rate for v1.0, output:\n%s", out)
	}
	// v1.1: resolved(50%) + transitioned(25%) = 75%
	if !strings.Contains(out, "75%") {
		t.Errorf("expected 75%% success rate for v1.1, output:\n%s", out)
	}
	// Column header renamed from TRANSITIONED to SUCCESS%
	if !strings.Contains(out, "SUCCESS%") {
		t.Errorf("expected SUCCESS%% column header, output:\n%s", out)
	}
	if strings.Contains(out, "TRANSITIONED") {
		t.Errorf("old TRANSITIONED column header should not appear, output:\n%s", out)
	}
}

func TestPrintVersionTable_ZeroRunsShowsDash(t *testing.T) {
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	printVersionTable("", []versionStats{
		{Version: "1.0", IsActive: true, TotalRuns: 0},
	})

	w.Close()
	os.Stdout = old
	var buf strings.Builder
	io.Copy(&buf, r) //nolint:errcheck
	out := buf.String()

	if !strings.Contains(out, "–") {
		t.Errorf("expected dash for zero-run version, got:\n%s", out)
	}
}

func TestPrintVersionTable_ActiveVersionMarked(t *testing.T) {
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w

	printVersionTable("", []versionStats{
		{Version: "1.3", IsActive: false, TotalRuns: 9, Resolved: 3, ResolutionRate: 0.33},
		{Version: "1.4", IsActive: true, TotalRuns: 1, Resolved: 1, ResolutionRate: 1.0},
	})

	w.Close()
	os.Stdout = old
	var buf strings.Builder
	io.Copy(&buf, r) //nolint:errcheck
	out := buf.String()

	if !strings.Contains(out, "1.4 *") {
		t.Errorf("expected active version marked with *, got:\n%s", out)
	}
	if strings.Contains(out, "1.3 *") {
		t.Errorf("inactive version 1.3 should not be marked *, got:\n%s", out)
	}
}

// ── vault history ─────────────────────────────────────────────────────────

// makeHistoryServer returns a test server that responds to the playbooks list
// endpoint with a fixed set of playbooks for the given series.
func makeHistoryServer(t *testing.T, seriesID string, pbs []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("series_id") != seriesID {
			http.Error(w, "wrong series", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"playbooks": pbs})
	}))
}

func TestVaultHistory_ShowsAllVersions(t *testing.T) {
	srv := makeHistoryServer(t, "pbs_conn", []map[string]any{
		{
			"playbook_id": "pb_v13", "version": "1.3",
			"is_active": true, "source": "system",
			"created_at": "2026-01-01T00:00:00Z", "name": "Conn Remediate",
		},
		{
			"playbook_id": "pb_v14", "version": "1.4",
			"is_active": false, "source": "generated",
			"origin_trace": "plr_abc123",
			"created_at":   "2026-06-01T00:00:00Z", "name": "Conn Remediate",
		},
	})
	defer srv.Close()

	// We test the HTTP fetch path indirectly by calling the same endpoint
	// the command uses and verifying the response decodes correctly.
	resp, err := http.Get(srv.URL + "?series_id=pbs_conn&active_only=false&include_system=true")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	var result struct {
		Playbooks []struct {
			PlaybookID  string `json:"playbook_id"`
			Version     string `json:"version"`
			IsActive    bool   `json:"is_active"`
			Source      string `json:"source"`
			OriginTrace string `json:"origin_trace"`
		} `json:"playbooks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result.Playbooks) != 2 {
		t.Fatalf("want 2 playbooks, got %d", len(result.Playbooks))
	}
	if result.Playbooks[0].PlaybookID != "pb_v13" {
		t.Errorf("want pb_v13 first, got %s", result.Playbooks[0].PlaybookID)
	}
	if !result.Playbooks[0].IsActive {
		t.Error("want first entry active (system v1.3)")
	}
	if result.Playbooks[1].Source != "generated" {
		t.Errorf("want second entry source=generated, got %q", result.Playbooks[1].Source)
	}
	if result.Playbooks[1].OriginTrace != "plr_abc123" {
		t.Errorf("want origin_trace=plr_abc123, got %q", result.Playbooks[1].OriginTrace)
	}
}

func TestVaultHistory_EmptySeries(t *testing.T) {
	srv := makeHistoryServer(t, "pbs_empty", []map[string]any{})
	defer srv.Close()

	resp, err := http.Get(srv.URL + "?series_id=pbs_empty&active_only=false&include_system=true")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()

	var result struct {
		Playbooks []map[string]any `json:"playbooks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(result.Playbooks) != 0 {
		t.Errorf("want empty list, got %d entries", len(result.Playbooks))
	}
}

func TestVaultHistory_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"playbooks": []any{}})
	}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodGet,
		srv.URL+"/api/v1/fleet/playbooks?series_id=pbs_x&active_only=false&include_system=true", nil)
	req.Header.Set("Authorization", "Bearer test-key")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()

	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q, want Bearer test-key", gotAuth)
	}
}

// ── pct ───────────────────────────────────────────────────────────────────────

func TestPct(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{0.0, "0%"},
		{1.0, "100%"},
		{0.5, "50%"},
		{0.876, "88%"},
		{0.995, "100%"},
		{0.004, "0%"},
	}
	for _, tt := range tests {
		if got := pct(tt.in); got != tt.want {
			t.Errorf("pct(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// ── max ───────────────────────────────────────────────────────────────────────

func TestMax(t *testing.T) {
	if got := max(3, 7); got != 7 {
		t.Errorf("max(3,7) = %d, want 7", got)
	}
	if got := max(9, 2); got != 9 {
		t.Errorf("max(9,2) = %d, want 9", got)
	}
	if got := max(5, 5); got != 5 {
		t.Errorf("max(5,5) = %d, want 5", got)
	}
}

// ── faultFromTraceID ──────────────────────────────────────────────────────────

func TestFaultFromTraceID(t *testing.T) {
	tests := []struct {
		name    string
		traceID string
		want    string
	}{
		{
			"standard faulttest trace with run counter",
			"faulttest-a1b2c3d4-db-max-connections-r1",
			"db-max-connections",
		},
		{
			"no run counter suffix",
			"faulttest-a1b2c3d4-pbs-vacuum-bloat",
			"pbs-vacuum-bloat",
		},
		{
			"missing faulttest prefix returns empty",
			"tr_abc123def",
			"",
		},
		{
			"empty string returns empty",
			"",
			"",
		},
		{
			"bare prefix with no rest returns empty",
			"faulttest-",
			"",
		},
		{
			"multi-segment fault id preserved",
			"faulttest-deadbeef-k8s-pod-crash-loop-r3",
			"k8s-pod-crash-loop",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := faultFromTraceID(tt.traceID); got != tt.want {
				t.Errorf("faultFromTraceID(%q) = %q, want %q", tt.traceID, got, tt.want)
			}
		})
	}
}

// ── formatRemediationOutcome ──────────────────────────────────────────────────

func TestFormatRemediationOutcome(t *testing.T) {
	t.Run("nil run returns dash", func(t *testing.T) {
		if got := formatRemediationOutcome(nil); got != "–" {
			t.Errorf("got %q, want –", got)
		}
	})

	t.Run("outcome with duration under 60s", func(t *testing.T) {
		r := &incidentRun{
			Outcome:     "resolved",
			StartedAt:   "2026-06-01T10:00:00Z",
			CompletedAt: "2026-06-01T10:00:08Z",
		}
		got := formatRemediationOutcome(r)
		if got != "resolved 8.0s" {
			t.Errorf("got %q, want 'resolved 8.0s'", got)
		}
	})

	t.Run("outcome with duration over 60s shows minutes", func(t *testing.T) {
		r := &incidentRun{
			Outcome:     "resolved",
			StartedAt:   "2026-06-01T10:00:00Z",
			CompletedAt: "2026-06-01T10:02:00Z",
		}
		got := formatRemediationOutcome(r)
		if got != "resolved 2m" {
			t.Errorf("got %q, want 'resolved 2m'", got)
		}
	})

	t.Run("empty outcome falls back to unknown", func(t *testing.T) {
		r := &incidentRun{Outcome: ""}
		if got := formatRemediationOutcome(r); got != "unknown" {
			t.Errorf("got %q, want unknown", got)
		}
	})

	t.Run("missing timestamps returns outcome only", func(t *testing.T) {
		r := &incidentRun{Outcome: "abandoned"}
		if got := formatRemediationOutcome(r); got != "abandoned" {
			t.Errorf("got %q, want abandoned", got)
		}
	})

	t.Run("invalid timestamps returns outcome only", func(t *testing.T) {
		r := &incidentRun{
			Outcome:     "escalated",
			StartedAt:   "not-a-date",
			CompletedAt: "also-not-a-date",
		}
		if got := formatRemediationOutcome(r); got != "escalated" {
			t.Errorf("got %q, want escalated", got)
		}
	})
}

// ── scanFlag ──────────────────────────────────────────────────────────────────

func TestScanFlag(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		flag       string
		defaultVal string
		want       string
	}{
		{
			"equals form",
			[]string{"--gateway=http://localhost:8080", "--other=x"},
			"gateway", "", "http://localhost:8080",
		},
		{
			"space form",
			[]string{"--gateway", "http://localhost:9090"},
			"gateway", "", "http://localhost:9090",
		},
		{
			"single dash space form",
			[]string{"-gateway", "http://localhost:7070"},
			"gateway", "", "http://localhost:7070",
		},
		{
			"not present returns default",
			[]string{"--other=foo"},
			"gateway", "http://default:8080", "http://default:8080",
		},
		{
			"empty args returns default",
			nil,
			"gateway", "fallback", "fallback",
		},
		{
			"flag at end with no value returns default",
			[]string{"--gateway"},
			"gateway", "def", "def",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := scanFlag(tt.args, tt.flag, tt.defaultVal)
			if got != tt.want {
				t.Errorf("scanFlag(%v, %q, %q) = %q, want %q", tt.args, tt.flag, tt.defaultVal, got, tt.want)
			}
		})
	}
}

// ── fetchStabilityCert ────────────────────────────────────────────────────────

func TestFetchStabilityCert_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/fault-stability/db-max-connections" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"fault_id":   "db-max-connections",
			"fault_name": "DB Max Connections",
			"n_runs":     5,
			"pass_rate":  0.8,
			"is_stable":  true,
		})
	}))
	defer srv.Close()

	got := fetchStabilityCert(srv.URL, "", "db-max-connections")
	if got == nil {
		t.Fatal("expected cert, got nil")
	}
	if got.FaultID != "db-max-connections" {
		t.Errorf("FaultID = %q, want db-max-connections", got.FaultID)
	}
	if !got.IsStable {
		t.Error("IsStable = false, want true")
	}
	if got.NRuns != 5 {
		t.Errorf("NRuns = %d, want 5", got.NRuns)
	}
}

func TestFetchStabilityCert_CleanFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"fault_id":             "k8s-oomkilled",
			"n_runs":               5,
			"is_stable":            true,
			"warning_count":        2,
			"is_clean":             false,
			"warning_distribution": map[string]int{"objective_evidence": 1, "protocol_violation": 1},
		})
	}))
	defer srv.Close()

	got := fetchStabilityCert(srv.URL, "", "k8s-oomkilled")
	if got == nil {
		t.Fatal("expected cert, got nil")
	}
	if got.WarningCount != 2 {
		t.Errorf("WarningCount = %d, want 2", got.WarningCount)
	}
	if got.IsClean {
		t.Error("IsClean = true, want false")
	}
	if got.WarningDistribution["objective_evidence"] != 1 || got.WarningDistribution["protocol_violation"] != 1 {
		t.Errorf("WarningDistribution = %v, want objective_evidence=1, protocol_violation=1", got.WarningDistribution)
	}
}

func TestFetchStabilityCert_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	if got := fetchStabilityCert(srv.URL, "", "unknown-fault"); got != nil {
		t.Errorf("expected nil for 404, got %+v", got)
	}
}

func TestFetchStabilityCert_NetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	url := srv.URL
	srv.Close() // closed immediately; dial will be refused
	if got := fetchStabilityCert(url, "", "any"); got != nil {
		t.Errorf("expected nil for network error, got %+v", got)
	}
}

func TestFetchStabilityCert_EmptyGatewayURL(t *testing.T) {
	if got := fetchStabilityCert("", "", "any"); got != nil {
		t.Errorf("expected nil for empty URL, got %+v", got)
	}
}

func TestFetchStabilityCert_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"fault_id": "x"}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchStabilityCert(srv.URL, "tok-cert", "x")
	if gotAuth != "Bearer tok-cert" {
		t.Errorf("Authorization = %q, want Bearer tok-cert", gotAuth)
	}
}

// ── postStabilityCert ─────────────────────────────────────────────────────────

func TestPostStabilityCert_PostsCorrectPayload(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// postStabilityCert also does a GET .../playbooks?series_id=... to
		// stamp the cert with the playbook's current version — respond with
		// "no version found" so that lookup fails gracefully, same as it
		// would against a real gateway when the series has no active
		// version on record, and only the POST below is captured/asserted.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"playbooks":[]}`)) //nolint:errcheck
			return
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{
		HarnessConfig:  faultlib.HarnessConfig{GatewayURL: srv.URL, JudgeModel: "claude-opus-4-8"},
		DiagnosisModel: "claude-sonnet-4-6",
	}
	f := Failure{
		ID:                        "db-max-connections",
		Name:                      "DB Max Connections",
		DiagnosisPlaybookSeriesID: "pbs_db_triage",
	}
	sr := StabilityReport{
		FailureID:   "db-max-connections",
		FailureName: "DB Max Connections",
		N:           5,
		PassCount:   4,
	}
	postStabilityCert(context.Background(), cfg, f, sr, CleanReport{}, nil)

	if gotBody["fault_id"] != "db-max-connections" {
		t.Errorf("fault_id = %v, want db-max-connections", gotBody["fault_id"])
	}
	if gotBody["playbook_series_id"] != "pbs_db_triage" {
		t.Errorf("playbook_series_id = %v, want pbs_db_triage", gotBody["playbook_series_id"])
	}
	if gotBody["diagnosis_model"] != "claude-sonnet-4-6" {
		t.Errorf("diagnosis_model = %v, want claude-sonnet-4-6", gotBody["diagnosis_model"])
	}
	if gotBody["judge_model"] != "claude-opus-4-8" {
		t.Errorf("judge_model = %v, want claude-opus-4-8", gotBody["judge_model"])
	}
	if gotBody["n_runs"] != float64(5) {
		t.Errorf("n_runs = %v, want 5", gotBody["n_runs"])
	}
}

// TestPostStabilityCert_StampsPlaybookVersion_OnSuccessfulLookup is the
// integration gap TestPostStabilityCert_PostsCorrectPayload deliberately
// sidesteps (that test makes the version lookup fail on purpose, to isolate
// the cert payload assertions from the extra GET). This one proves the
// actual wiring: when fetchPlaybookVersion finds an active version, it
// reaches the POST payload as playbook_version/playbook_updated_at.
func TestPostStabilityCert_StampsPlaybookVersion_OnSuccessfulLookup(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"playbooks":[{"playbook_id":"pb_31575294","version":"2.3","is_active":true,"updated_at":"2026-08-01T00:00:00Z"}]}`)
		case http.MethodPost:
			json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}, DiagnosisModel: "claude-sonnet-4-6"}
	f := Failure{ID: "k8s-oomkilled", Name: "OOMKilled", DiagnosisPlaybookSeriesID: "pbs_k8s_pod_crash_triage"}
	sr := StabilityReport{FailureID: "k8s-oomkilled", FailureName: "OOMKilled", N: 5, PassCount: 5}

	postStabilityCert(context.Background(), cfg, f, sr, CleanReport{}, nil)

	if gotBody["playbook_version"] != "2.3" {
		t.Errorf("playbook_version = %v, want 2.3", gotBody["playbook_version"])
	}
	if gotBody["playbook_updated_at"] != "2026-08-01T00:00:00Z" {
		t.Errorf("playbook_updated_at = %v, want 2026-08-01T00:00:00Z", gotBody["playbook_updated_at"])
	}
	if gotBody["playbook_id"] != "pb_31575294" {
		t.Errorf("playbook_id = %v, want pb_31575294", gotBody["playbook_id"])
	}
}

// TestPostStabilityCert_NoPlaybookVersionFields_WhenLookupFails proves the
// negative case symmetrically: when the lookup can't find an active
// version, the payload simply omits both fields rather than sending empty
// strings — auditd's Upsert then correctly treats this cert as
// "unknown version" (see FaultStabilityCert.PlaybookVersion's doc comment)
// rather than persisting a fabricated empty value indistinguishable from a
// real one.
func TestPostStabilityCert_NoPlaybookVersionFields_WhenLookupFails(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			fmt.Fprint(w, `{"playbooks":[]}`)
		case http.MethodPost:
			json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}, DiagnosisModel: "claude-sonnet-4-6"}
	f := Failure{ID: "k8s-oomkilled", Name: "OOMKilled", DiagnosisPlaybookSeriesID: "pbs_k8s_pod_crash_triage"}
	sr := StabilityReport{FailureID: "k8s-oomkilled", FailureName: "OOMKilled", N: 5, PassCount: 5}

	postStabilityCert(context.Background(), cfg, f, sr, CleanReport{}, nil)

	if _, ok := gotBody["playbook_version"]; ok {
		t.Errorf("playbook_version present in payload = %v, want field omitted entirely", gotBody["playbook_version"])
	}
	if _, ok := gotBody["playbook_updated_at"]; ok {
		t.Errorf("playbook_updated_at present in payload = %v, want field omitted entirely", gotBody["playbook_updated_at"])
	}
	if _, ok := gotBody["playbook_id"]; ok {
		t.Errorf("playbook_id present in payload = %v, want field omitted entirely", gotBody["playbook_id"])
	}
}

func TestPostStabilityCert_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL, GatewayAPIKey: "tok-stability"}}
	postStabilityCert(context.Background(), cfg, Failure{}, StabilityReport{}, CleanReport{}, nil)
	if gotAuth != "Bearer tok-stability" {
		t.Errorf("Authorization = %q, want Bearer tok-stability", gotAuth)
	}
}

func TestPostStabilityCert_NoopWhenEmptyGateway(t *testing.T) {
	// Should not panic or dial anything when GatewayURL is empty.
	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: ""}}
	postStabilityCert(context.Background(), cfg, Failure{}, StabilityReport{}, CleanReport{}, nil)
}

func TestPostStabilityCert_ToleratesServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	// Should log a warning but not panic.
	postStabilityCert(context.Background(), cfg, Failure{ID: "x"}, StabilityReport{N: 1}, CleanReport{}, nil)
}

// ── wrapLines ────────────────────────────────────────────────────────────────

func TestWrapLines(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		maxWidth int
		want     []string
	}{
		{
			"short text fits one line",
			"hello world",
			20,
			[]string{"hello world"},
		},
		{
			"wraps at word boundary",
			"one two three four five",
			13,
			[]string{"one two three", "four five"},
		},
		{
			"empty string returns single empty element",
			"",
			10,
			[]string{""},
		},
		{
			"newline in source creates new paragraph",
			"first sentence.\nsecond sentence.",
			40,
			[]string{"first sentence.", "second sentence."},
		},
		{
			"blank line between paragraphs is skipped",
			"para one.\n\npara two.",
			40,
			[]string{"para one.", "para two."},
		},
		{
			"long word is not split",
			"superlongwordthatexceedswidth",
			10,
			[]string{"superlongwordthatexceedswidth"},
		},
		{
			"multi-line wrapping across paragraph",
			"I need to check the connection before proceeding with the query.",
			30,
			[]string{
				"I need to check the connection",
				"before proceeding with the",
				"query.",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := wrapLines(tt.text, tt.maxWidth)
			if len(got) != len(tt.want) {
				t.Fatalf("wrapLines(%q, %d) = %v (len %d), want %v (len %d)",
					tt.text, tt.maxWidth, got, len(got), tt.want, len(tt.want))
			}
			for i, line := range tt.want {
				if got[i] != line {
					t.Errorf("line[%d] = %q, want %q", i, got[i], line)
				}
			}
		})
	}
}

// ── fetchRunEvents ────────────────────────────────────────────────────────────

func twoEvents() []journeyEvent {
	return []journeyEvent{
		{
			EventID:   "rsn_001",
			EventType: "agent_reasoning",
			AgentReasoning: &journeyReasoning{
				Reasoning: "I will check the connection first.",
				ToolCalls: []string{"check_connection"},
			},
		},
		{
			EventID:       "evt_001",
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "check_connection"},
		},
	}
}

func TestFetchRunEvents_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/v1/fleet/playbook-runs/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(twoEvents()) //nolint:errcheck
	}))
	defer srv.Close()

	got, err := fetchRunEvents(srv.URL, "", "plr_abc")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
	if got[0].EventType != "agent_reasoning" {
		t.Errorf("event[0].EventType = %q, want agent_reasoning", got[0].EventType)
	}
	if got[1].EventType != "tool_execution" {
		t.Errorf("event[1].EventType = %q, want tool_execution", got[1].EventType)
	}
}

func TestFetchRunEvents_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	got, err := fetchRunEvents(srv.URL, "", "plr_empty")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("len = %d, want 0", len(got))
	}
}

func TestFetchRunEvents_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchRunEvents(srv.URL, "", "plr_x")
	if err == nil {
		t.Fatal("expected error for 500, got nil")
	}
}

func TestFetchRunEvents_NetworkError(t *testing.T) {
	_, err := fetchRunEvents("http://127.0.0.1:19997", "", "plr_x")
	if err == nil {
		t.Fatal("expected error for unreachable server, got nil")
	}
}

func TestFetchRunEvents_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	fetchRunEvents(srv.URL, "tok-abc", "plr_x") //nolint:errcheck
	if gotAuth != "Bearer tok-abc" {
		t.Errorf("Authorization = %q, want Bearer tok-abc", gotAuth)
	}
}

func TestFetchRunEvents_RequestsCorrectEventTypes(t *testing.T) {
	var gotQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	fetchRunEvents(srv.URL, "", "plr_x") //nolint:errcheck
	types := gotQuery.Get("types")
	if !strings.Contains(types, "agent_reasoning") {
		t.Errorf("types = %q, want to contain agent_reasoning", types)
	}
	if !strings.Contains(types, "tool_execution") {
		t.Errorf("types = %q, want to contain tool_execution", types)
	}
}

func TestFetchRunEvents_UsesRunIDInPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`[]`)) //nolint:errcheck
	}))
	defer srv.Close()

	fetchRunEvents(srv.URL, "", "plr_xyz999") //nolint:errcheck
	if !strings.Contains(gotPath, "plr_xyz999") {
		t.Errorf("path = %q, want plr_xyz999 in path", gotPath)
	}
}

// ── printReasoningTrace ───────────────────────────────────────────────────────

func TestPrintReasoningTrace_Empty(t *testing.T) {
	out := captureStdout(func() { printReasoningTrace(nil) })
	if !strings.Contains(out, "no events found") {
		t.Errorf("empty events: got %q, want 'no events found'", out)
	}
}

func TestPrintReasoningTrace_ReasoningBeforeTool(t *testing.T) {
	events := []journeyEvent{
		{
			EventType: "agent_reasoning",
			AgentReasoning: &journeyReasoning{
				Reasoning: "I will check the connection first.",
				ToolCalls: []string{"check_connection"},
			},
		},
		{
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "check_connection"},
		},
	}
	out := captureStdout(func() { printReasoningTrace(events) })
	if !strings.Contains(out, "I will check the connection first.") {
		t.Errorf("reasoning text missing from output: %q", out)
	}
	if !strings.Contains(out, "check_connection") {
		t.Errorf("tool name missing from output: %q", out)
	}
	if !strings.Contains(out, "[ok]") {
		t.Errorf("status [ok] missing: %q", out)
	}
	if strings.Contains(out, "no preceding reasoning") {
		t.Errorf("unexpected orphan annotation for covered tool: %q", out)
	}
}

func TestPrintReasoningTrace_OrphanTool(t *testing.T) {
	events := []journeyEvent{
		{
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "vacuum_table"},
		},
	}
	out := captureStdout(func() { printReasoningTrace(events) })
	if !strings.Contains(out, "vacuum_table") {
		t.Errorf("tool name missing: %q", out)
	}
	if !strings.Contains(out, "no preceding reasoning") {
		t.Errorf("orphan annotation missing for uncovered tool: %q", out)
	}
}

func TestPrintReasoningTrace_ToolError(t *testing.T) {
	events := []journeyEvent{
		{
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "cancel_query", Error: "connection refused"},
		},
	}
	out := captureStdout(func() { printReasoningTrace(events) })
	if !strings.Contains(out, "[error]") {
		t.Errorf("error status missing: %q", out)
	}
}

func TestPrintReasoningTrace_MultipleToolsOneSummary(t *testing.T) {
	events := []journeyEvent{
		{
			EventType: "agent_reasoning",
			AgentReasoning: &journeyReasoning{
				Reasoning: "Checking both stats and connection.",
				ToolCalls: []string{"check_connection", "get_table_stats"},
			},
		},
		{
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "check_connection"},
		},
		{
			EventType:     "tool_execution",
			ToolExecution: &journeyToolExec{Name: "get_table_stats"},
		},
	}
	out := captureStdout(func() { printReasoningTrace(events) })
	if strings.Contains(out, "no preceding reasoning") {
		t.Errorf("unexpected orphan annotation: both tools were in reasoning.ToolCalls: %q", out)
	}
	if !strings.Contains(out, "check_connection") || !strings.Contains(out, "get_table_stats") {
		t.Errorf("one or both tool names missing: %q", out)
	}
}

// ── vault cert-compare ────────────────────────────────────────────────────

func stableEntry() *certCompareEntry {
	return &certCompareEntry{isStable: true, passRate: 1.0, nRuns: 3}
}
func unstableEntry() *certCompareEntry {
	return &certCompareEntry{isStable: false, passRate: 0.3, nRuns: 3}
}

func TestChangeLabel(t *testing.T) {
	tests := []struct {
		name string
		row  certCompareRow
		want string
	}{
		{"regression", certCompareRow{oldCert: stableEntry(), newCert: unstableEntry()}, "⚠ REGRESSION"},
		{"improvement", certCompareRow{oldCert: unstableEntry(), newCert: stableEntry()}, "✓ IMPROVEMENT"},
		{"unchanged stable", certCompareRow{oldCert: stableEntry(), newCert: stableEntry()}, "—"},
		{"unchanged unstable", certCompareRow{oldCert: unstableEntry(), newCert: unstableEntry()}, "—"},
		{"old missing", certCompareRow{oldCert: nil, newCert: stableEntry()}, "? NOT RUN YET"},
		{"new missing", certCompareRow{oldCert: stableEntry(), newCert: nil}, "? NOT RUN YET"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := changeLabel(tt.row); got != tt.want {
				t.Errorf("changeLabel = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestChangeOrder(t *testing.T) {
	regression := certCompareRow{oldCert: stableEntry(), newCert: unstableEntry()}
	improvement := certCompareRow{oldCert: unstableEntry(), newCert: stableEntry()}
	stableStable := certCompareRow{oldCert: stableEntry(), newCert: stableEntry()}
	unstableUnstable := certCompareRow{oldCert: unstableEntry(), newCert: unstableEntry()}
	missing := certCompareRow{oldCert: stableEntry(), newCert: nil}

	if changeOrder(regression) >= changeOrder(improvement) {
		t.Error("regression should sort before improvement")
	}
	if changeOrder(improvement) >= changeOrder(stableStable) {
		t.Error("improvement should sort before stable-stable")
	}
	if changeOrder(stableStable) >= changeOrder(unstableUnstable) {
		t.Error("stable-stable should sort before unstable-unstable")
	}
	if changeOrder(unstableUnstable) >= changeOrder(missing) {
		t.Error("unstable-unstable should sort before missing")
	}
}

func TestCertStatusStr(t *testing.T) {
	if got := certStatusStr(nil); got != "(no data)" {
		t.Errorf("nil → %q, want \"(no data)\"", got)
	}
	if got := certStatusStr(stableEntry()); got != "STABLE" {
		t.Errorf("stable → %q, want \"STABLE\"", got)
	}
	if got := certStatusStr(unstableEntry()); got != "UNSTABLE" {
		t.Errorf("unstable → %q, want \"UNSTABLE\"", got)
	}
}

func TestShortModelName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"claude-sonnet-4-5", "sonnet-4-5"},
		{"claude-opus-4-8", "opus-4-8"},
		{"sonnet-4-5", "sonnet-4-5"}, // already short — returned as-is
		{"claude", "claude"},         // single token
	}
	for _, tt := range tests {
		if got := shortModelName(tt.in); got != tt.want {
			t.Errorf("shortModelName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("hello", 10); got != "hello" {
		t.Errorf("within limit: got %q", got)
	}
	if got := truncate("hello", 5); got != "hello" {
		t.Errorf("at limit: got %q", got)
	}
	if got := truncate("hello world", 8); len([]rune(got)) != 8 {
		t.Errorf("truncated length = %d, want 8: %q", len(got), got)
	}
	if !strings.HasSuffix(truncate("hello world", 8), "…") {
		t.Errorf("truncated string should end with ellipsis")
	}
}

func TestFetchAllStabilityCerts_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/fault-stability" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"certs":[
			{"fault_id":"db-oom","fault_name":"DB OOM","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true},
			{"fault_id":"db-oom","fault_name":"DB OOM","diagnosis_model":"claude-sonnet-4-6","n_runs":3,"pass_rate":0.33,"is_stable":false},
			{"fault_id":"k8s-crash","fault_name":"K8s Crash","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":0.66,"is_stable":false}
		]}`)
	}))
	defer srv.Close()

	certs, err := fetchAllStabilityCerts(srv.URL, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(certs) != 3 {
		t.Fatalf("len(certs) = %d, want 3", len(certs))
	}
	// Verify first cert fields.
	if certs[0].FaultID != "db-oom" || certs[0].DiagnosisModel != "claude-sonnet-4-5" || !certs[0].IsStable {
		t.Errorf("unexpected first cert: %+v", certs[0])
	}
}

func TestFetchAllStabilityCerts_Empty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"certs":[]}`)
	}))
	defer srv.Close()

	certs, err := fetchAllStabilityCerts(srv.URL, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(certs) != 0 {
		t.Errorf("expected empty slice, got %d certs", len(certs))
	}
}

func TestFetchAllStabilityCerts_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := fetchAllStabilityCerts(srv.URL, "")
	if err == nil {
		t.Error("expected error on 500 response")
	}
}

func TestFetchAllStabilityCerts_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, `{"certs":[]}`)
	}))
	defer srv.Close()

	fetchAllStabilityCerts(srv.URL, "secret-key") //nolint:errcheck
	if gotAuth != "Bearer secret-key" {
		t.Errorf("Authorization = %q, want \"Bearer secret-key\"", gotAuth)
	}
}

// ── vaultCertCompare end-to-end ───────────────────────────────────────────

// newCertCompareServer returns an httptest.Server that serves a realistic
// multi-model cert dataset for cert-compare tests.
//
// Dataset:
//
//	db-lock-contention  sonnet-4-5=STABLE  sonnet-4-6=UNSTABLE  → REGRESSION
//	db-max-connections  sonnet-4-5=UNSTABLE sonnet-4-6=STABLE   → IMPROVEMENT
//	db-vacuum-needed    sonnet-4-5=STABLE  sonnet-4-6=STABLE    → unchanged
//	db-wal-disk-full    sonnet-4-5=STABLE  (no sonnet-4-6 cert) → NOT RUN YET
func newCertCompareServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/fleet/fault-stability":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"certs":[
				{"fault_id":"db-lock-contention","fault_name":"Lock Contention","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true},
				{"fault_id":"db-lock-contention","fault_name":"Lock Contention","diagnosis_model":"claude-sonnet-4-6","n_runs":3,"pass_rate":0.33,"is_stable":false},
				{"fault_id":"db-max-connections","fault_name":"Max Connections","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":0.33,"is_stable":false},
				{"fault_id":"db-max-connections","fault_name":"Max Connections","diagnosis_model":"claude-sonnet-4-6","n_runs":3,"pass_rate":1.0,"is_stable":true},
				{"fault_id":"db-vacuum-needed","fault_name":"Vacuum Needed","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true},
				{"fault_id":"db-vacuum-needed","fault_name":"Vacuum Needed","diagnosis_model":"claude-sonnet-4-6","n_runs":3,"pass_rate":1.0,"is_stable":true},
				{"fault_id":"db-wal-disk-full","fault_name":"WAL Disk Full","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestVaultCertCompare_RegressionFirst(t *testing.T) {
	srv := newCertCompareServer(t)
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	// Regression must appear.
	if !strings.Contains(out, "REGRESSION") {
		t.Errorf("expected REGRESSION in output:\n%s", out)
	}
	// Improvement must appear.
	if !strings.Contains(out, "IMPROVEMENT") {
		t.Errorf("expected IMPROVEMENT in output:\n%s", out)
	}
	// NOT RUN YET must appear for the missing cert.
	if !strings.Contains(out, "NOT RUN YET") {
		t.Errorf("expected NOT RUN YET in output:\n%s", out)
	}
	// Regression row includes pass-rate delta.
	if !strings.Contains(out, "33%") {
		t.Errorf("expected pass-rate delta (33%%) in output:\n%s", out)
	}
	// Summary line warns about regression.
	if !strings.Contains(out, "regression") {
		t.Errorf("expected summary line mentioning regression:\n%s", out)
	}
}

func TestVaultCertCompare_RegressionSortedFirst(t *testing.T) {
	srv := newCertCompareServer(t)
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	// Verify regressions appear before improvements in the output.
	rIdx := strings.Index(out, "REGRESSION")
	iIdx := strings.Index(out, "IMPROVEMENT")
	if rIdx == -1 || iIdx == -1 {
		t.Fatalf("missing REGRESSION or IMPROVEMENT in output:\n%s", out)
	}
	if rIdx > iIdx {
		t.Errorf("REGRESSION (pos %d) should appear before IMPROVEMENT (pos %d)", rIdx, iIdx)
	}
}

func TestVaultCertCompare_NoRegressions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"certs":[
			{"fault_id":"db-vacuum-needed","fault_name":"Vacuum Needed","diagnosis_model":"claude-sonnet-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true},
			{"fault_id":"db-vacuum-needed","fault_name":"Vacuum Needed","diagnosis_model":"claude-sonnet-4-6","n_runs":3,"pass_rate":1.0,"is_stable":true}
		]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	if strings.Contains(out, "REGRESSION") {
		t.Errorf("unexpected REGRESSION in no-regression output:\n%s", out)
	}
	if !strings.Contains(out, "cert-equivalent") {
		t.Errorf("expected cert-equivalent summary:\n%s", out)
	}
}

func TestVaultCertCompare_NoCertsForEitherModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		// Return certs for a completely different model — neither requested model matches.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"certs":[
			{"fault_id":"db-vacuum-needed","diagnosis_model":"claude-haiku-4-5","n_runs":3,"pass_rate":1.0,"is_stable":true}
		]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	if !strings.Contains(out, "No stability certs found") {
		t.Errorf("expected no-certs message:\n%s", out)
	}
}

// ── v0.21.0: attribution payload in postStabilityCert ─────────────────────────

func TestPostStabilityCert_AttributionPayload(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	attr := &attributionSummary{
		PrimaryAttribution:      "connection-pool-saturation",
		AttributionConsistent:   true,
		AttributionDistribution: map[string]int{"connection-pool-saturation": 3},
		JudgeSpread:             0.08,
		TaxonomyVersion:         "1.0",
	}
	postStabilityCert(context.Background(), cfg, Failure{ID: "db-max-connections"}, StabilityReport{N: 3, PassCount: 3}, CleanReport{}, attr)

	if gotBody["primary_attribution"] != "connection-pool-saturation" {
		t.Errorf("primary_attribution = %v", gotBody["primary_attribution"])
	}
	if gotBody["attribution_consistent"] != true {
		t.Errorf("attribution_consistent = %v, want true", gotBody["attribution_consistent"])
	}
	if gotBody["taxonomy_version"] != "1.0" {
		t.Errorf("taxonomy_version = %v, want 1.0", gotBody["taxonomy_version"])
	}
	// judge_spread and attribution_distribution are always included when attr != nil.
	if gotBody["judge_spread"] == nil {
		t.Error("judge_spread missing from payload")
	}
	if gotBody["attribution_distribution"] == nil {
		t.Error("attribution_distribution missing from payload")
	}
}

func TestPostStabilityCert_CleanPayload(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	// Non-zero-value CleanReport — the existing payload tests all pass
	// CleanReport{} (the Go zero value), which would still "pass" even if
	// the warning_count/is_clean wiring in postStabilityCert were silently
	// broken. Use a report with a real warning to actually exercise it.
	cr := buildCleanReport(Failure{ID: "k8s-oomkilled"}, []EvalResult{
		{Passed: true},
		{Passed: true, ProtocolViolation: true},
		{Passed: true},
	})
	postStabilityCert(context.Background(), cfg, Failure{ID: "k8s-oomkilled"}, StabilityReport{N: 3, PassCount: 3}, cr, nil)

	if gotBody["warning_count"] != float64(1) {
		t.Errorf("warning_count = %v, want 1", gotBody["warning_count"])
	}
	if gotBody["is_clean"] != false {
		t.Errorf("is_clean = %v, want false", gotBody["is_clean"])
	}
	dist, ok := gotBody["warning_distribution"].(map[string]any)
	if !ok {
		t.Fatalf("warning_distribution missing or wrong shape: %v", gotBody["warning_distribution"])
	}
	if dist["protocol_violation"] != float64(1) {
		t.Errorf("warning_distribution[protocol_violation] = %v, want 1", dist["protocol_violation"])
	}
}

func TestPostStabilityCert_CleanPayload_AllClean(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	cr := buildCleanReport(Failure{ID: "db-lock-contention"}, []EvalResult{
		{Passed: true}, {Passed: true}, {Passed: true},
	})
	postStabilityCert(context.Background(), cfg, Failure{ID: "db-lock-contention"}, StabilityReport{N: 3, PassCount: 3}, cr, nil)

	if gotBody["warning_count"] != float64(0) {
		t.Errorf("warning_count = %v, want 0", gotBody["warning_count"])
	}
	if gotBody["is_clean"] != true {
		t.Errorf("is_clean = %v, want true — must be the real boolean true, not just absent/zero-value", gotBody["is_clean"])
	}
	if _, ok := gotBody["warning_distribution"]; ok {
		t.Errorf("warning_distribution should be omitted entirely when there are no warnings, got %v", gotBody["warning_distribution"])
	}
}

func TestPostStabilityCert_ConfirmedDistributionPayload(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	cr := buildCleanReport(Failure{ID: "db-replica-disconnected"}, []EvalResult{
		{Passed: true, ObjectiveEvidenceConfirmed: []string{"replica_disconnected"}},
		{Passed: true, ObjectiveEvidenceConfirmed: []string{"replica_disconnected"}},
		{Passed: true},
	})
	postStabilityCert(context.Background(), cfg, Failure{ID: "db-replica-disconnected"}, StabilityReport{N: 3, PassCount: 3}, cr, nil)

	// Confirmed evidence is not a warning — is_clean must stay true.
	if gotBody["is_clean"] != true {
		t.Errorf("is_clean = %v, want true — confirmed evidence is not a warning", gotBody["is_clean"])
	}
	if _, ok := gotBody["warning_distribution"]; ok {
		t.Errorf("warning_distribution should be omitted — nothing was unconfirmed, got %v", gotBody["warning_distribution"])
	}
	dist, ok := gotBody["confirmed_distribution"].(map[string]any)
	if !ok {
		t.Fatalf("confirmed_distribution missing or wrong shape: %v", gotBody["confirmed_distribution"])
	}
	if dist["objective_evidence:replica_disconnected"] != float64(2) {
		t.Errorf("confirmed_distribution[objective_evidence:replica_disconnected] = %v, want 2", dist["objective_evidence:replica_disconnected"])
	}
}

func TestPostStabilityCert_ConfirmedDistributionPayload_OmittedWhenNeverConfirmed(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	cr := buildCleanReport(Failure{ID: "db-lock-contention"}, []EvalResult{
		{Passed: true}, {Passed: true}, {Passed: true},
	})
	postStabilityCert(context.Background(), cfg, Failure{ID: "db-lock-contention"}, StabilityReport{N: 3, PassCount: 3}, cr, nil)

	if _, ok := gotBody["confirmed_distribution"]; ok {
		t.Errorf("confirmed_distribution should be omitted entirely when objective evidence never fired, got %v", gotBody["confirmed_distribution"])
	}
}

func TestPostStabilityCert_NilAttribution_NoExtraFields(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL}}
	postStabilityCert(context.Background(), cfg, Failure{ID: "db-lock-contention"}, StabilityReport{N: 3}, CleanReport{}, nil)

	if _, ok := gotBody["primary_attribution"]; ok {
		t.Error("primary_attribution should not be in payload when attr=nil")
	}
	if _, ok := gotBody["taxonomy_version"]; ok {
		t.Error("taxonomy_version should not be in payload when attr=nil")
	}
}

// ── v0.21.0: cert-compare taxonomy major warning ─────────────────────────────

func newCertCompareTaxonomyServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Two certs for the same fault — old model uses taxonomy 1.0, new model uses 2.0.
		fmt.Fprint(w, `{"certs":[
			{"fault_id":"db-max-connections","fault_name":"Max Connections",
			 "diagnosis_model":"old-model","n_runs":3,"pass_rate":1.0,"is_stable":true,
			 "primary_attribution":"connection-pool-saturation","attribution_consistent":true,"taxonomy_version":"1.0"},
			{"fault_id":"db-max-connections","fault_name":"Max Connections",
			 "diagnosis_model":"new-model","n_runs":3,"pass_rate":1.0,"is_stable":true,
			 "primary_attribution":"connection-pool-saturation","attribution_consistent":true,"taxonomy_version":"2.0"}
		]}`)
	}))
}

func TestVaultCertCompare_TaxonomyMajor(t *testing.T) {
	srv := newCertCompareTaxonomyServer(t)
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{"old-model", "new-model", "--gateway", srv.URL})
	})

	if !strings.Contains(out, "TAXONOMY MAJOR") {
		t.Errorf("expected TAXONOMY MAJOR warning in output:\n%s", out)
	}
	if !strings.Contains(out, "1.0") || !strings.Contains(out, "2.0") {
		t.Errorf("expected taxonomy versions in output:\n%s", out)
	}
}

func TestVaultCertCompare_AttributionDiverged(t *testing.T) {
	// Two certs for the same fault, same taxonomy major, but different primary_attribution.
	// cert-compare should print an attribution line showing the divergence.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"certs":[
			{"fault_id":"db-max-connections","fault_name":"Max Connections",
			 "diagnosis_model":"model-a","n_runs":3,"pass_rate":1.0,"is_stable":true,
			 "primary_attribution":"connection-pool-saturation","attribution_consistent":true,"taxonomy_version":"1.0"},
			{"fault_id":"db-max-connections","fault_name":"Max Connections",
			 "diagnosis_model":"model-b","n_runs":3,"pass_rate":1.0,"is_stable":true,
			 "primary_attribution":"connection-pool-leak","attribution_consistent":true,"taxonomy_version":"1.1"}
		]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{"model-a", "model-b", "--gateway", srv.URL})
	})

	// attribution line must show both class names.
	if !strings.Contains(out, "connection-pool-saturation") {
		t.Errorf("old attribution missing from output:\n%s", out)
	}
	if !strings.Contains(out, "connection-pool-leak") {
		t.Errorf("new attribution missing from output:\n%s", out)
	}
	// Same major version (1) → no TAXONOMY MAJOR warning.
	if strings.Contains(out, "TAXONOMY MAJOR") {
		t.Errorf("unexpected TAXONOMY MAJOR warning for same major version:\n%s", out)
	}
}

// ── v0.21.0: fetchRunFindings ─────────────────────────────────────────────────

func TestFetchRunFindings_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/fleet/playbook-runs/plr_findings01" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"run_id":           "plr_findings01",
			"findings_summary": "Lock chain detected: backend 42 blocks 17 others via row-level lock.",
		})
	}))
	defer srv.Close()

	got := fetchRunFindings(srv.URL, "", "plr_findings01")
	want := "Lock chain detected: backend 42 blocks 17 others via row-level lock."
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestFetchRunFindings_EmptyRunID(t *testing.T) {
	got := fetchRunFindings("http://localhost:9999", "", "")
	if got != "" {
		t.Errorf("expected empty string for empty runID, got %q", got)
	}
}

func TestFetchRunFindings_EmptyGatewayURL(t *testing.T) {
	got := fetchRunFindings("", "", "plr_findings01")
	if got != "" {
		t.Errorf("expected empty string for empty gatewayURL, got %q", got)
	}
}

func TestFetchRunFindings_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	got := fetchRunFindings(srv.URL, "", "plr_ghost")
	if got != "" {
		t.Errorf("expected empty string for 404, got %q", got)
	}
}

func TestFetchRunFindings_EmptyFindingsSummary(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"run_id":           "plr_empty",
			"findings_summary": "",
		})
	}))
	defer srv.Close()

	got := fetchRunFindings(srv.URL, "", "plr_empty")
	if got != "" {
		t.Errorf("expected empty string when findings_summary is empty, got %q", got)
	}
}

func TestFetchRunFindings_NetworkError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	url := srv.URL
	srv.Close()

	got := fetchRunFindings(url, "", "plr_x")
	if got != "" {
		t.Errorf("expected empty string for network error, got %q", got)
	}
}

func TestFetchRunFindings_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"findings_summary": "ok"}) //nolint:errcheck
	}))
	defer srv.Close()

	fetchRunFindings(srv.URL, "tok-findings", "plr_x")
	if gotAuth != "Bearer tok-findings" {
		t.Errorf("Authorization = %q, want Bearer tok-findings", gotAuth)
	}
}

// ── v0.21.0: fetchRootCauseClasses tests ─────────────────────────────────

func TestFetchRootCauseClasses_Found(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"playbooks":[{"root_cause_classes":{"version":"1.0","classes":["connection-pool-saturation","connection-pool-leak"]}}]}`)
	}))
	defer srv.Close()

	classes, version := fetchRootCauseClasses(srv.URL, "", "pbs_connection_triage")
	if len(classes) != 2 {
		t.Errorf("classes: got %d, want 2", len(classes))
	}
	if version != "1.0" {
		t.Errorf("version: got %q, want 1.0", version)
	}
	if len(classes) > 0 && classes[0] != "connection-pool-saturation" {
		t.Errorf("classes[0]: got %q, want connection-pool-saturation", classes[0])
	}
}

func TestFetchRootCauseClasses_NilClasses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"playbooks":[{"root_cause_classes":null}]}`)
	}))
	defer srv.Close()

	classes, version := fetchRootCauseClasses(srv.URL, "", "pbs_connection_triage")
	if classes != nil {
		t.Errorf("classes: want nil, got %v", classes)
	}
	if version != "" {
		t.Errorf("version: want empty, got %q", version)
	}
}

func TestFetchRootCauseClasses_EmptyPlaybooks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"playbooks":[]}`)
	}))
	defer srv.Close()

	classes, version := fetchRootCauseClasses(srv.URL, "", "pbs_connection_triage")
	if classes != nil {
		t.Errorf("classes: want nil, got %v", classes)
	}
	if version != "" {
		t.Errorf("version: want empty, got %q", version)
	}
}

func TestFetchRootCauseClasses_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	classes, version := fetchRootCauseClasses(srv.URL, "", "pbs_connection_triage")
	if classes != nil {
		t.Errorf("classes: want nil on server error, got %v", classes)
	}
	if version != "" {
		t.Errorf("version: want empty on server error, got %q", version)
	}
}

func TestFetchRootCauseClasses_EmptyGatewayURL(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	classes, version := fetchRootCauseClasses("", "", "pbs_connection_triage")
	if called {
		t.Error("server should not be called when gatewayURL is empty")
	}
	if classes != nil || version != "" {
		t.Errorf("expected nil/empty, got classes=%v version=%q", classes, version)
	}
}

func TestFetchRootCauseClasses_SendsAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if gotAuth != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"playbooks":[{"root_cause_classes":{"version":"1.0","classes":["pool-saturation"]}}]}`)
	}))
	defer srv.Close()

	classes, _ := fetchRootCauseClasses(srv.URL, "test-key", "pbs_connection_triage")
	if len(classes) == 0 {
		t.Errorf("expected classes to be returned when auth header is correct")
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization: got %q, want Bearer test-key", gotAuth)
	}
}

// ── v0.21.0: vault list attribution display tests ────────────────────────

// newVaultListAttributionServer returns a mock gateway that:
//   - Handles probeGateway (GET /api/v1/fleet/playbooks?limit=1 → empty list)
//   - Handles fetchStabilityCerts (GET /api/v1/fleet/fault-stability → cert with attribution)
//   - Returns empty playbook list for any other /playbooks request (fetchPlaybookInfo → not found)
func newVaultListAttributionServer(t *testing.T, certFaultID, primaryAttribution string, consistent bool) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/fleet/fault-stability") && r.URL.Path == "/api/v1/fleet/fault-stability":
			attrJSON, _ := json.Marshal(map[string]any{
				"certs": []map[string]any{
					{
						"fault_id":               certFaultID,
						"n_runs":                 3,
						"is_stable":              true,
						"primary_attribution":    primaryAttribution,
						"attribution_consistent": consistent,
					},
				},
			})
			w.Write(attrJSON) //nolint:errcheck
		default:
			// Handle probeGateway and fetchPlaybookInfo with empty playbook list.
			fmt.Fprint(w, `{"playbooks":[]}`)
		}
	}))
}

func TestVaultList_AttributionShown(t *testing.T) {
	srv := newVaultListAttributionServer(t, "db-max-connections", "connection-pool-saturation", true)
	defer srv.Close()

	out := captureStdout(func() {
		vaultList([]string{"--gateway", srv.URL})
	})

	if !strings.Contains(out, "attr=connection-pool-saturation") {
		t.Errorf("expected attr=connection-pool-saturation in vault list output:\n%s", out)
	}
}

func TestVaultList_SplitAttributionShown(t *testing.T) {
	srv := newVaultListAttributionServer(t, "db-max-connections", "connection-pool-saturation", false)
	defer srv.Close()

	out := captureStdout(func() {
		vaultList([]string{"--gateway", srv.URL})
	})

	if !strings.Contains(out, "attr=connection-pool-saturation(split)") {
		t.Errorf("expected attr=....(split) in vault list output:\n%s", out)
	}
}

func TestVaultList_NoAttributionWhenEmpty(t *testing.T) {
	// Cert with empty primary_attribution — no attr= label should appear.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/fleet/fault-stability" {
			fmt.Fprint(w, `{"certs":[{"fault_id":"db-max-connections","n_runs":3,"is_stable":true,"primary_attribution":"","attribution_consistent":false}]}`)
			return
		}
		fmt.Fprint(w, `{"playbooks":[]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultList([]string{"--gateway", srv.URL})
	})

	if strings.Contains(out, "attr=") {
		t.Errorf("expected no attr= in output when primary_attribution is empty:\n%s", out)
	}
}

// ── v0.24.0: vault list CLEAN axis display tests ──────────────────────────

func TestVaultList_CleanWarningShown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/fleet/fault-stability" {
			fmt.Fprint(w, `{"certs":[{"fault_id":"db-max-connections","n_runs":5,"is_stable":true,"warning_count":2,"is_clean":false}]}`)
			return
		}
		fmt.Fprint(w, `{"playbooks":[]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultList([]string{"--gateway", srv.URL})
	})

	if !strings.Contains(out, "⚠2/5 warnings") {
		t.Errorf("expected ⚠2/5 warnings in vault list output:\n%s", out)
	}
}

func TestVaultList_NoCleanWarningWhenClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/fleet/fault-stability" {
			fmt.Fprint(w, `{"certs":[{"fault_id":"db-lock-contention","n_runs":5,"is_stable":true,"warning_count":0,"is_clean":true}]}`)
			return
		}
		fmt.Fprint(w, `{"playbooks":[]}`)
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultList([]string{"--gateway", srv.URL})
	})

	if strings.Contains(out, "warnings") {
		t.Errorf("expected no warnings suffix in output when cert is clean:\n%s", out)
	}
}

// ── v0.24.0: printFaultStabilityCert CLEAN line tests ─────────────────────

func TestPrintFaultStabilityCert_ShowsCleanLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"fault_id":      "k8s-oomkilled",
			"fault_name":    "OOMKilled",
			"n_runs":        5,
			"is_stable":     true,
			"warning_count": 2,
			"is_clean":      false,
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "Clean         : no  (2/5 run(s) tripped a verified warning signal)") {
		t.Errorf("expected dirty Clean line in output:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_ShowsCleanLine_WhenClean(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"fault_id":      "db-lock-contention",
			"n_runs":        5,
			"is_stable":     true,
			"warning_count": 0,
			"is_clean":      true,
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "db-lock-contention", "")
	})

	if !strings.Contains(out, "Clean         : yes") {
		t.Errorf("expected clean Clean line in output:\n%s", out)
	}
	if strings.Contains(out, "Signal types") {
		t.Errorf("Signal types line should not appear when there's no distribution to show:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_ShowsWarningTypesLine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"fault_id":             "k8s-crashloop",
			"fault_name":           "CrashLoopBackOff",
			"n_runs":               5,
			"is_stable":            true,
			"warning_count":        2,
			"is_clean":             false,
			"warning_distribution": map[string]int{"objective_evidence": 1, "protocol_violation": 1},
		})
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-crashloop", "")
	})

	if !strings.Contains(out, "Signal types  : objective_evidence=1(varies), protocol_violation=1(varies)") {
		t.Errorf("expected Signal types line in output:\n%s", out)
	}
}

// ── v0.25.0: playbook-version staleness + cert history display ────────────

func TestPrintFaultStabilityCert_ShowsStalenessWarning_WhenVersionDiffers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/playbooks"):
			fmt.Fprint(w, `{"playbooks":[{"version":"1.4","is_active":true,"updated_at":"2026-08-01T00:00:00Z"}]}`)
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage", "playbook_version": "1.2",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "cert was earned against playbook version 1.2, current version is 1.4") {
		t.Errorf("expected staleness warning in output:\n%s", out)
	}
}

// TestPrintFaultStabilityCert_ShowsVaultDiffHint_WhenBothPlaybookIDsKnown
// verifies item 10.4c: when the cert's stored playbook_id and the currently
// active playbook_id are both known and differ, the staleness warning is
// followed by a ready-to-run `vault diff <id-then> <id-now>` line instead of
// leaving "the playbook changed" as an unactionable assertion.
func TestPrintFaultStabilityCert_ShowsVaultDiffHint_WhenBothPlaybookIDsKnown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/playbooks"):
			fmt.Fprint(w, `{"playbooks":[{"playbook_id":"pb_31575294","version":"1.4","is_active":true,"updated_at":"2026-08-01T00:00:00Z"}]}`)
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage", "playbook_version": "1.2",
				"playbook_id": "pb_be8b5667",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "faulttest vault playbook diff pb_be8b5667 pb_31575294") {
		t.Errorf("expected vault diff hint in output:\n%s", out)
	}
}

// TestPrintFaultStabilityCert_NoVaultDiffHint_WhenPlaybookIDUnknown verifies
// the negative case: a cert that predates playbook-ID tracking (no
// playbook_id stored, even though playbook_version is) still shows the plain
// staleness warning but not a diff hint pointing at an unknown ID.
func TestPrintFaultStabilityCert_NoVaultDiffHint_WhenPlaybookIDUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/playbooks"):
			fmt.Fprint(w, `{"playbooks":[{"playbook_id":"pb_31575294","version":"1.4","is_active":true,"updated_at":"2026-08-01T00:00:00Z"}]}`)
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			// No playbook_id in the stored cert — a pre-item-10.4c cert.
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage", "playbook_version": "1.2",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "cert was earned against playbook version 1.2, current version is 1.4") {
		t.Errorf("expected the plain staleness warning to still show:\n%s", out)
	}
	if strings.Contains(out, "vault playbook diff") {
		t.Errorf("expected no vault diff hint when the cert has no stored playbook_id:\n%s", out)
	}
}

// TestPrintFaultStabilityCert_NoVaultDiffHint_WhenCurrentPlaybookIDUnknown
// covers the reverse asymmetry: the cert DOES have a stored playbook_id, but
// the live lookup's active playbook entry has none (e.g. a gateway/auditd
// version skew, or a malformed response) — the hint must still stay
// suppressed rather than printing a diff against an empty ID.
func TestPrintFaultStabilityCert_NoVaultDiffHint_WhenCurrentPlaybookIDUnknown(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/playbooks"):
			// Active version has no playbook_id in this response.
			fmt.Fprint(w, `{"playbooks":[{"version":"1.4","is_active":true,"updated_at":"2026-08-01T00:00:00Z"}]}`)
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage", "playbook_version": "1.2",
				"playbook_id": "pb_be8b5667",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "cert was earned against playbook version 1.2, current version is 1.4") {
		t.Errorf("expected the plain staleness warning to still show:\n%s", out)
	}
	if strings.Contains(out, "vault playbook diff") {
		t.Errorf("expected no vault diff hint when the current playbook_id is unknown:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_NoStalenessWarning_WhenVersionMatches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/playbooks"):
			fmt.Fprint(w, `{"playbooks":[{"version":"1.2","is_active":true}]}`)
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage", "playbook_version": "1.2",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if strings.Contains(out, "cert was earned against playbook version") {
		t.Errorf("expected no staleness warning when versions match:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_ShowsUnknownVersionWarning_WhenNeverStamped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[]}`)
		default:
			// No playbook_version field at all — a pre-v0.25.0 cert.
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true,
				"playbook_series_id": "pbs_k8s_pod_crash_triage",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "playbook version unknown") {
		t.Errorf("expected 'version unknown' warning for a pre-v0.25.0 cert:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_ShowsHistorySection_WhenMultipleEntries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[
				{"n_runs":5,"is_stable":true,"is_clean":true,"attribution_consistent":true,"tested_at":"2026-08-01T00:00:00Z"},
				{"n_runs":5,"is_stable":true,"is_clean":false,"attribution_consistent":true,"tested_at":"2026-07-01T00:00:00Z"}
			]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true, "diagnosis_model": "claude-sonnet-4-6",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if !strings.Contains(out, "Cert history (last 2)") {
		t.Errorf("expected a Cert history section:\n%s", out)
	}
	if !strings.Contains(out, "STABLE") || !strings.Contains(out, "CLEAN") || !strings.Contains(out, "DIRTY") {
		t.Errorf("expected both a CLEAN and a DIRTY entry in the history section:\n%s", out)
	}
}

func TestPrintFaultStabilityCert_NoHistorySection_WhenOnlyOneEntry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/history"):
			fmt.Fprint(w, `{"history":[{"n_runs":5,"is_stable":true,"tested_at":"2026-08-01T00:00:00Z"}]}`)
		default:
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"fault_id": "k8s-oomkilled", "n_runs": 5, "is_stable": true, "diagnosis_model": "claude-sonnet-4-6",
			})
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		printFaultStabilityCert(srv.URL, "", "k8s-oomkilled", "")
	})

	if strings.Contains(out, "Cert history") {
		t.Errorf("expected no Cert history section when there's only one entry so far:\n%s", out)
	}
}

// ── v0.24.0: vaultCertCompare CLEAN regression tests ───────────────────────

func TestVaultCertCompare_CleanRegression(t *testing.T) {
	// Dedicated fixture, not the shared newCertCompareServer dataset — avoids
	// any risk of changing which fault_id triggers which existing
	// REGRESSION/IMPROVEMENT/unchanged category in the other cert-compare
	// tests. Both models STABLE (no pass-rate regression), but the model
	// went from clean to dirty — the CLEAN axis must catch this on its own.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/fleet/fault-stability":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"certs":[
				{"fault_id":"k8s-oomkilled","fault_name":"OOMKilled","diagnosis_model":"claude-sonnet-4-5","n_runs":5,"pass_rate":1.0,"is_stable":true,"is_clean":true,"warning_count":0},
				{"fault_id":"k8s-oomkilled","fault_name":"OOMKilled","diagnosis_model":"claude-sonnet-4-6","n_runs":5,"pass_rate":1.0,"is_stable":true,"is_clean":false,"warning_count":2}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	if !strings.Contains(out, "⚠ clean: clean → dirty(2/5)") {
		t.Errorf("expected CLEAN regression line in output:\n%s", out)
	}
}

func TestVaultCertCompare_CleanImprovement(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/health":
			w.WriteHeader(http.StatusOK)
		case "/api/v1/fleet/fault-stability":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"certs":[
				{"fault_id":"k8s-oomkilled","fault_name":"OOMKilled","diagnosis_model":"claude-sonnet-4-5","n_runs":5,"pass_rate":1.0,"is_stable":true,"is_clean":false,"warning_count":3},
				{"fault_id":"k8s-oomkilled","fault_name":"OOMKilled","diagnosis_model":"claude-sonnet-4-6","n_runs":5,"pass_rate":1.0,"is_stable":true,"is_clean":true,"warning_count":0}
			]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	out := captureStdout(func() {
		vaultCertCompare([]string{
			"claude-sonnet-4-5", "claude-sonnet-4-6",
			"--gateway", srv.URL,
		})
	})

	if !strings.Contains(out, "✓ clean: dirty(3/5) → clean") {
		t.Errorf("expected CLEAN improvement line in output:\n%s", out)
	}
}

// The summary view shows the incident's root-cause class, which the gateway
// classifies from the chain's diagnostic hops. Before, only the full view
// printed it, so a chain read as having no root cause.
func TestPrintIncidentJourney_Summary_ShowsTheRootCauseClass(t *testing.T) {
	serve := func(attribution string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			record := map[string]any{"incident_id": "plr_t1", "status": "resolved"}
			if attribution != "" {
				record["attribution"] = attribution
			}
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"incident_id":     "plr_t1",
				"started_at":      time.Now().UTC().Format(time.RFC3339),
				"duration_sec":    10.0,
				"incident_record": record,
				"triage":          map[string]any{"run_id": "plr_t1", "playbook": "pbs_db_data_loss_triage", "findings": "single_instance=true"},
			})
		}))
	}
	for attribution, want := range map[string]string{
		"missing-data-directory": "Root cause: missing-data-directory",
		"UNKNOWN":                "Root cause: UNKNOWN", // shown as it is, not hidden
	} {
		srv := serve(attribution)
		out := captureStdout(func() { printIncidentJourney(srv.URL, "", "plr_t1", true) })
		srv.Close()
		if !strings.Contains(out, want) {
			t.Errorf("attribution %q: summary missing %q, got:\n%s", attribution, want, out)
		}
	}
	srv := serve("")
	defer srv.Close()
	if out := captureStdout(func() { printIncidentJourney(srv.URL, "", "plr_t1", true) }); strings.Contains(out, "Root cause") {
		t.Errorf("an incident with no attribution recorded must not print a root-cause line, got:\n%s", out)
	}
}
