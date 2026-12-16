//go:build integration

// Package governance contains integration tests for the AI Governance subsystem.
// They start a real auditd process (built on the fly) and exercise its full
// HTTP API end-to-end: audit events, hash-chain integrity, approval workflow,
// and governance info/policy endpoints.
//
// Run with:
//
//	go test -tags integration -timeout 120s ./testing/integration/governance/...
//
// No external Docker or database is required; auditd stores events in SQLite.
package governance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/a2a"

	"helpdesk/internal/audit"
)

const (
	auditdAddr  = "http://localhost:19901"
	auditdAddr2 = "http://localhost:19902" // for policy-enabled instance (HELPDESK_POLICY_ENABLED=true)
	auditdAddr3 = "http://localhost:19903" // for default-config instance (HELPDESK_POLICY_FILE set, HELPDESK_POLICY_ENABLED absent)
	gatewayAddr = "http://localhost:19910" // real gateway pointed at the primary auditd instance
)

// auditdBin is the path to the compiled auditd binary, set in TestMain.
var (
	auditdBin  string
	auditorBin string
	secbotBin  string
	gatewayBin string
	// faulttestBin is the real command-line client, run against the real gateway and auditd.
	faulttestBin string
)

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "auditd-integration-*")
	if err != nil {
		skipPackage("failed to create temp dir: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Build all governance binaries once; all tests share them.
	bins := map[string]*string{
		"helpdesk/cmd/auditd":            &auditdBin,
		"helpdesk/cmd/auditor":           &auditorBin,
		"helpdesk/cmd/secbot":            &secbotBin,
		"helpdesk/cmd/gateway":           &gatewayBin,
		"helpdesk/testing/cmd/faulttest": &faulttestBin,
	}
	for pkg, dest := range bins {
		bin := filepath.Join(tmpDir, filepath.Base(pkg))
		if out, err := exec.Command("go", "build", "-o", bin, pkg).CombinedOutput(); err != nil {
			skipPackage("failed to build %s: %v\n%s", pkg, err, out)
		}
		*dest = bin
	}
	auditdBin = filepath.Join(tmpDir, "auditd")

	// Start the primary auditd instance (no policy loaded).
	dbPath := filepath.Join(tmpDir, "audit.db")
	socketPath := filepath.Join(tmpDir, "audit.sock")
	proc := exec.Command(auditdBin,
		"-listen", ":19901",
		"-db", dbPath,
		"-socket", socketPath,
	)
	proc.Stderr = os.Stderr
	if err := proc.Start(); err != nil {
		skipPackage("failed to start auditd: %v", err)
	}

	if !waitForReady(auditdAddr+"/health", 10*time.Second) {
		proc.Process.Kill()
		skipPackage("auditd did not become ready within 10s")
	}

	// Start a real gateway pointed at the primary auditd instance, so
	// incident-narrative tests exercise the actual HTTP → gateway → auditd
	// path instead of a mocked auditd. Gateway requires HELPDESK_AGENT_URLS
	// to resolve at startup (agent discovery) even though these tests never
	// call any agent-backed endpoint, so it's pointed at a throwaway stub
	// that satisfies discovery.Discover's two probes and is closed as soon
	// as discovery succeeds.
	stubAgent := newStubAgentServer()
	gwProc := exec.Command(gatewayBin)
	// TestIntegration_GatewayQuery_UnmatchedQuery_FallsThroughToLLMRouting
	// depends on this gateway process having NO LLM configured, so that
	// routeWithLLM fails immediately with 503 rather than actually routing.
	// Appending os.Environ() inherits the parent shell's full environment —
	// if the developer running `go test`/`make integration` happens to have
	// HELPDESK_MODEL_VENDOR/HELPDESK_API_KEY exported (common while
	// dogfooding this same product live), the LLM would be unexpectedly
	// configured and the test's distinguishing signal breaks. Strip the LLM
	// config vars explicitly rather than relying on their ambient absence —
	// appending "KEY=" overrides after os.Environ() is not a safe substitute,
	// since exec.Cmd does not guarantee "last duplicate wins" behavior.
	// The identity settings are stripped for the same reason: a shell that runs a
	// live stack with HELPDESK_IDENTITY_PROVIDER=static and no users file made this
	// gateway die reading /etc/helpdesk/users.yaml, and the whole package skipped.
	gwProc.Env = append(envWithout(os.Environ(), "HELPDESK_MODEL_VENDOR", "HELPDESK_MODEL_NAME", "HELPDESK_API_KEY",
		"HELPDESK_IDENTITY_PROVIDER", "HELPDESK_USERS_FILE", "HELPDESK_JWT_JWKS_URL", "HELPDESK_JWT_ISSUER",
		"HELPDESK_JWT_AUDIENCE", "HELPDESK_JWT_ROLES_CLAIM", "HELPDESK_JWT_CACHE_TTL"),
		"HELPDESK_GATEWAY_ADDR=localhost:19910",
		"HELPDESK_AGENT_URLS="+stubAgent.URL,
		"HELPDESK_DISCOVERY_TIMEOUT=5s",
		"HELPDESK_AUDIT_URL="+auditdAddr,
	)
	gwProc.Stderr = os.Stderr
	if err := gwProc.Start(); err != nil {
		proc.Process.Kill()
		skipPackage("failed to start gateway: %v", err)
	}
	gwReady := waitForReady(gatewayAddr+"/health", 15*time.Second)
	stubAgent.Close() // discovery only happens once, at gateway startup
	if !gwReady {
		gwProc.Process.Kill()
		proc.Process.Kill()
		skipPackage("gateway did not become ready within 15s")
	}

	code := m.Run()
	gwProc.Process.Kill()
	gwProc.Wait()
	proc.Process.Kill()
	proc.Wait()
	os.Exit(code)
}

// newStubAgentServer returns a minimal HTTP server satisfying
// discovery.Discover's two probes (agent-card + schemas), just enough for
// gateway's startup discovery to succeed immediately. The gateway process
// only needs this once, at startup; it is not used by any test in this
// package since none of them exercise agent-backed tool endpoints.
func newStubAgentServer() *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/agent-card.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a2a.AgentCard{ //nolint:errcheck
			Name:        "stub-agent",
			Description: "stub agent for gateway discovery in integration tests",
			URL:         "http://should-be-overridden/invoke",
			Skills: []a2a.AgentSkill{
				{ID: "stub-skill", Name: "stub", Description: "stub skill"},
			},
		})
	})
	mux.HandleFunc("/schemas", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("{}")) //nolint:errcheck
	})
	return httptest.NewServer(mux)
}

// startAuditdWithPolicy starts a second auditd on auditdAddr2 with the given
// policy file. It registers a cleanup that kills the process when t ends.
func startAuditdWithPolicy(t *testing.T, policyPath string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "audit.db")
	// Unix socket paths are limited to ~104 chars on macOS; use /tmp directly.
	socketPath := fmt.Sprintf("/tmp/atest-%d.sock", time.Now().UnixNano()%1e9)

	cmd := exec.Command(auditdBin,
		"-listen", ":19902",
		"-db", dbPath,
		"-socket", socketPath,
	)
	cmd.Env = append(os.Environ(),
		"HELPDESK_POLICY_ENABLED=true",
		"HELPDESK_POLICY_FILE="+policyPath,
	)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start policy auditd: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	if !waitForReady(auditdAddr2+"/health", 10*time.Second) {
		t.Fatal("policy auditd did not become ready within 10s")
	}
}

// envWithout returns env with any entries for the given keys removed —
// used to guarantee a subprocess does NOT inherit specific ambient
// environment variables from the parent shell, regardless of what else is
// appended afterward.
// skipPackage ends the run when the shared setup cannot be made. Under `make
// integration` (HELPDESK_REQUIRE_INFRA set) that is a failure: a package that
// skipped every test must not look like a pass. A bare `go test` skips.
func skipPackage(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
		fmt.Fprintln(os.Stderr, "FAIL: "+msg+" (HELPDESK_REQUIRE_INFRA is set)")
		os.Exit(1)
	}
	fmt.Fprintln(os.Stderr, "SKIP: "+msg)
	os.Exit(0)
}

func envWithout(env []string, keys ...string) []string {
	strip := make(map[string]bool, len(keys))
	for _, k := range keys {
		strip[k] = true
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !strip[name] {
			out = append(out, kv)
		}
	}
	return out
}

// waitForReady polls url until it returns 200 or timeout elapses.
func waitForReady(url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint:noctx
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// post sends a JSON POST to base+path and decodes the JSON response.
// It fails the test if the response status is >= 400.
func post(t *testing.T, base, path string, body any) map[string]any {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request body: %v", err)
	}
	resp, err := http.Post(base+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		t.Fatalf("POST %s → %d: %s", path, resp.StatusCode, raw)
	}
	var result map[string]any
	json.Unmarshal(raw, &result)
	return result
}

// postStatus is like post but returns the status code and body without failing.
func postStatus(t *testing.T, base, path string, body any) (int, string) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	resp, err := http.Post(base+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// get fetches base+path and decodes the JSON response.
func get(t *testing.T, base, path string) map[string]any {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		t.Fatalf("GET %s → %d: %s", path, resp.StatusCode, raw)
	}
	var result map[string]any
	json.Unmarshal(raw, &result)
	return result
}

// getList fetches base+path and decodes a JSON array response.
func getList(t *testing.T, base, path string) []map[string]any {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		t.Fatalf("GET %s → %d: %s", path, resp.StatusCode, raw)
	}
	var result []map[string]any
	json.Unmarshal(raw, &result)
	return result
}

// newEvent returns a minimal valid audit event body with a unique ID.
func newEvent(sessionID, eventType string) map[string]any {
	return map[string]any{
		"event_id":   fmt.Sprintf("evt-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": eventType,
		"session":    map[string]any{"id": sessionID},
		"input":      map[string]any{"user_query": "integration test"},
	}
}

// --- Health ---

func TestHealth(t *testing.T) {
	result := get(t, auditdAddr, "/health")
	if result["status"] != "ok" {
		t.Errorf("status = %q, want ok", result["status"])
	}
}

// =============================================================================
// Audit subsystem
// =============================================================================

func TestAudit_RecordEvent_ReturnsHashes(t *testing.T) {
	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	result := post(t, auditdAddr, "/v1/events", newEvent(sessionID, "delegation_decision"))

	if result["event_id"] == "" {
		t.Error("expected non-empty event_id in response")
	}
	if result["event_hash"] == "" {
		t.Error("expected non-empty event_hash in response")
	}
}

func TestAudit_RecordedEventIsQueryable(t *testing.T) {
	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	result := post(t, auditdAddr, "/v1/events", newEvent(sessionID, "delegation_decision"))
	eventID := result["event_id"].(string)

	events := getList(t, auditdAddr, "/v1/events?session_id="+sessionID)
	if len(events) == 0 {
		t.Fatal("expected at least one event for the session")
	}
	found := false
	for _, e := range events {
		if e["event_id"] == eventID {
			found = true
		}
	}
	if !found {
		t.Errorf("event %s not found in query results", eventID)
	}
}

func TestAudit_FilterByEventType(t *testing.T) {
	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	post(t, auditdAddr, "/v1/events", newEvent(sessionID, "delegation_decision"))
	post(t, auditdAddr, "/v1/events", newEvent(sessionID, "tool_execution"))

	events := getList(t, auditdAddr,
		"/v1/events?session_id="+sessionID+"&event_type=delegation_decision")

	if len(events) == 0 {
		t.Fatal("expected at least one delegation_decision event")
	}
	for _, e := range events {
		if e["event_type"] != "delegation_decision" {
			t.Errorf("event_type = %q, want delegation_decision only", e["event_type"])
		}
	}
}

func TestAudit_RecordOutcome(t *testing.T) {
	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	ev := newEvent(sessionID, "delegation_decision")
	result := post(t, auditdAddr, "/v1/events", ev)
	eventID := result["event_id"].(string)

	b, _ := json.Marshal(map[string]any{"status": "success", "duration_ms": 1500})
	resp, err := http.Post(
		auditdAddr+"/v1/events/"+eventID+"/outcome",
		"application/json",
		bytes.NewReader(b),
	)
	if err != nil {
		t.Fatalf("POST outcome: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("outcome status = %d, want 200", resp.StatusCode)
	}
}

func TestAudit_HashChainIsValid(t *testing.T) {
	traceID := fmt.Sprintf("trace-%d", time.Now().UnixNano())

	// Record several sequential events and verify each carries a hash.
	for i := 0; i < 4; i++ {
		ev := newEvent("chain-session-"+traceID, "tool_execution")
		ev["trace_id"] = traceID
		result := post(t, auditdAddr, "/v1/events", ev)
		if hash, _ := result["event_hash"].(string); hash == "" {
			t.Fatalf("event %d: missing event_hash in response", i)
		}
	}

	// The /v1/verify endpoint checks the full chain across all events.
	result := get(t, auditdAddr, "/v1/verify")
	if valid, _ := result["valid"].(bool); !valid {
		t.Errorf("chain integrity check failed: %v", result)
	}
}

func TestAudit_VerifyCountIncrements(t *testing.T) {
	before := get(t, auditdAddr, "/v1/verify")
	beforeTotal, _ := before["total_events"].(float64)

	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	post(t, auditdAddr, "/v1/events", newEvent(sessionID, "delegation_decision"))

	after := get(t, auditdAddr, "/v1/verify")
	afterTotal, _ := after["total_events"].(float64)

	if afterTotal <= beforeTotal {
		t.Errorf("total_events did not increase: before=%.0f after=%.0f", beforeTotal, afterTotal)
	}
	if valid, _ := after["valid"].(bool); !valid {
		t.Error("chain should remain valid after inserting events")
	}
}

// =============================================================================
// Approval subsystem
// =============================================================================

func newApproval(actionClass, tool, agent, requestedBy string) map[string]any {
	return map[string]any{
		"action_class": actionClass,
		"tool_name":    tool,
		"agent_name":   agent,
		"requested_by": requestedBy,
	}
}

func TestApprovals_CreateAndGet(t *testing.T) {
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("write", "run_vacuum", "database-agent", "alice"))

	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id in response")
	}
	if result["status"] != "pending" {
		t.Errorf("status = %q, want pending", result["status"])
	}

	got := get(t, auditdAddr, "/v1/approvals/"+approvalID)
	if got["approval_id"] != approvalID {
		t.Errorf("approval_id = %q, want %q", got["approval_id"], approvalID)
	}
	if got["status"] != "pending" {
		t.Errorf("fetched status = %q, want pending", got["status"])
	}
}

func TestApprovals_ListPending(t *testing.T) {
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("destructive", "drop_table", "database-agent", "bob"))
	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id")
	}

	pending := getList(t, auditdAddr, "/v1/approvals/pending")
	found := false
	for _, a := range pending {
		if a["approval_id"] == approvalID {
			found = true
		}
	}
	if !found {
		t.Errorf("approval %s not found in /v1/approvals/pending", approvalID)
	}
}

func TestApprovals_Approve(t *testing.T) {
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("write", "update_config", "k8s-agent", "carol"))
	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id")
	}

	updated := post(t, auditdAddr, "/v1/approvals/"+approvalID+"/approve",
		map[string]any{"approved_by": "manager", "reason": "looks good"})

	if updated["status"] != "approved" {
		t.Errorf("status after approve = %q, want approved", updated["status"])
	}
	if updated["resolved_by"] != "manager" {
		t.Errorf("resolved_by = %q, want manager", updated["resolved_by"])
	}

	// Should no longer appear in the pending list.
	pending := getList(t, auditdAddr, "/v1/approvals/pending")
	for _, a := range pending {
		if a["approval_id"] == approvalID {
			t.Error("approved request should not be in pending list")
		}
	}
}

func TestApprovals_Deny(t *testing.T) {
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("destructive", "delete_namespace", "k8s-agent", "dave"))
	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id")
	}

	updated := post(t, auditdAddr, "/v1/approvals/"+approvalID+"/deny",
		map[string]any{"denied_by": "admin", "reason": "too risky"})

	if updated["status"] != "denied" {
		t.Errorf("status after deny = %q, want denied", updated["status"])
	}
	if updated["resolved_by"] != "admin" {
		t.Errorf("resolved_by = %q, want admin", updated["resolved_by"])
	}
}

func TestApprovals_Cancel(t *testing.T) {
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("write", "scale_deployment", "k8s-agent", "eve"))
	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id")
	}

	b, _ := json.Marshal(map[string]any{"cancelled_by": "eve", "reason": "changed mind"})
	resp, err := http.Post(
		auditdAddr+"/v1/approvals/"+approvalID+"/cancel",
		"application/json",
		bytes.NewReader(b),
	)
	if err != nil {
		t.Fatalf("POST cancel: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("cancel status = %d, want 200", resp.StatusCode)
	}

	got := get(t, auditdAddr, "/v1/approvals/"+approvalID)
	if got["status"] != "cancelled" {
		t.Errorf("status after cancel = %q, want cancelled", got["status"])
	}
}

func TestApprovals_FilterByStatus(t *testing.T) {
	// Create and approve a request so there is at least one "approved" record.
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("write", "patch_service", "k8s-agent", "frank"))
	approvalID, _ := result["approval_id"].(string)
	post(t, auditdAddr, "/v1/approvals/"+approvalID+"/approve",
		map[string]any{"approved_by": "lead"})

	approvals := getList(t, auditdAddr, "/v1/approvals?status=approved")
	found := false
	for _, a := range approvals {
		if s, _ := a["status"].(string); s != "approved" {
			t.Errorf("expected status=approved, got %q", s)
		}
		if a["approval_id"] == approvalID {
			found = true
		}
	}
	if !found {
		t.Errorf("approved request %s not found in filtered list", approvalID)
	}
}

func TestApprovals_MissingActionClass(t *testing.T) {
	code, body := postStatus(t, auditdAddr, "/v1/approvals",
		map[string]any{"requested_by": "alice"})
	if code != http.StatusBadRequest {
		t.Errorf("missing action_class: status = %d, want 400", code)
	}
	if !strings.Contains(body, "action_class") {
		t.Errorf("error body should mention action_class, got: %s", body)
	}
}

func TestApprovals_MissingRequestedBy(t *testing.T) {
	code, body := postStatus(t, auditdAddr, "/v1/approvals",
		map[string]any{"action_class": "write"})
	if code != http.StatusBadRequest {
		t.Errorf("missing requested_by: status = %d, want 400", code)
	}
	if !strings.Contains(body, "requested_by") {
		t.Errorf("error body should mention requested_by, got: %s", body)
	}
}

func TestApprovals_GetNonExistent(t *testing.T) {
	resp, err := http.Get(auditdAddr + "/v1/approvals/apr_nonexistent")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", resp.StatusCode)
	}
}

// =============================================================================
// Governance endpoints
// =============================================================================

func TestGovernance_HealthAndInfo(t *testing.T) {
	result := get(t, auditdAddr, "/v1/governance/info")

	// Audit subsystem: always enabled while auditd is running.
	audit, _ := result["audit"].(map[string]any)
	if audit == nil {
		t.Fatal("expected audit field in governance info")
	}
	if enabled, _ := audit["enabled"].(bool); !enabled {
		t.Error("audit.enabled should be true")
	}

	// Policy: not configured for the primary instance.
	policy, _ := result["policy"].(map[string]any)
	if policy == nil {
		t.Fatal("expected policy field in governance info")
	}
	if enabled, _ := policy["enabled"].(bool); enabled {
		t.Error("policy.enabled should be false when started without HELPDESK_POLICY_FILE")
	}

	// Timestamp is present.
	if ts, _ := result["timestamp"].(string); ts == "" {
		t.Error("expected non-empty timestamp")
	}
}

func TestGovernance_AuditCountReflectsRecordedEvents(t *testing.T) {
	before := get(t, auditdAddr, "/v1/governance/info")
	beforeTotal, _ := before["audit"].(map[string]any)["events_total"].(float64)

	sessionID := fmt.Sprintf("session-%d", time.Now().UnixNano())
	post(t, auditdAddr, "/v1/events", newEvent(sessionID, "delegation_decision"))

	after := get(t, auditdAddr, "/v1/governance/info")
	afterTotal, _ := after["audit"].(map[string]any)["events_total"].(float64)

	if afterTotal <= beforeTotal {
		t.Errorf("events_total did not increase: before=%.0f after=%.0f", beforeTotal, afterTotal)
	}
}

func TestGovernance_PoliciesWithoutEngine(t *testing.T) {
	result := get(t, auditdAddr, "/v1/governance/policies")
	if enabled, _ := result["enabled"].(bool); enabled {
		t.Error("enabled should be false when no policy file configured")
	}
	if msg, _ := result["message"].(string); msg == "" {
		t.Error("expected a message explaining how to enable policy enforcement")
	}
}

const minimalPolicyYAML = `
version: "1"
policies:
  - name: db-policy
    description: Integration test policy
    resources:
      - type: database
    rules:
      - action: read
        effect: allow
      - action: write
        effect: deny
        message: "writes require approval"
`

func TestGovernance_InfoWithPolicyEnabled(t *testing.T) {
	// Write a policy file and start a fresh auditd that loads it.
	policyPath := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(policyPath, []byte(minimalPolicyYAML), 0644); err != nil {
		t.Fatalf("write policy file: %v", err)
	}

	startAuditdWithPolicy(t, policyPath)

	result := get(t, auditdAddr2, "/v1/governance/info")
	policy, _ := result["policy"].(map[string]any)
	if policy == nil {
		t.Fatal("expected policy field")
	}
	if enabled, _ := policy["enabled"].(bool); !enabled {
		t.Error("policy.enabled should be true when HELPDESK_POLICY_ENABLED=true and file is valid")
	}
	if count, _ := policy["policies_count"].(float64); count != 1 {
		t.Errorf("policies_count = %.0f, want 1", count)
	}
	if count, _ := policy["rules_count"].(float64); count != 2 {
		t.Errorf("rules_count = %.0f, want 2", count)
	}
}

// =============================================================================
// Agent-reasoning audit layer
// =============================================================================

// TestIntegration_AgentReasoningRoundTrip verifies that an agent_reasoning event
// posted to the live auditd HTTP API (as NewReasoningCallback emits it) survives
// the full HTTP → SQLite → HTTP round-trip with all AgentReasoning fields intact,
// and that the ?event_type filter correctly surfaces it.
func TestIntegration_AgentReasoningRoundTrip(t *testing.T) {
	eventID := fmt.Sprintf("rsn-integ-%d", time.Now().UnixNano())

	payload := map[string]any{
		"event_id":   eventID,
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "agent_reasoning",
		"trace_id":   "integ-trace-rsn",
		"session":    map[string]any{"id": "integ-rsn-session"},
		"agent_reasoning": map[string]any{
			"reasoning":  "The user wants active connections. I will call get_active_connections first.",
			"tool_calls": []string{"get_active_connections", "get_connection_stats"},
		},
	}
	created := post(t, auditdAddr, "/v1/events", payload)
	if created["event_id"] == nil {
		t.Fatalf("POST /v1/events: event_id missing from response: %v", created)
	}

	// Retrieve by event ID.
	result := get(t, auditdAddr, "/v1/events/"+eventID)
	if result["event_id"] != eventID {
		t.Errorf("event_id = %v, want %s", result["event_id"], eventID)
	}
	if result["event_type"] != "agent_reasoning" {
		t.Errorf("event_type = %v, want agent_reasoning", result["event_type"])
	}
	if result["trace_id"] != "integ-trace-rsn" {
		t.Errorf("trace_id = %v, want integ-trace-rsn", result["trace_id"])
	}
	ar, _ := result["agent_reasoning"].(map[string]any)
	if ar == nil {
		t.Fatal("agent_reasoning field missing from retrieved event")
	}
	if reasoning, _ := ar["reasoning"].(string); reasoning == "" {
		t.Error("agent_reasoning.reasoning empty after store round-trip")
	}
	toolCalls, _ := ar["tool_calls"].([]any)
	if len(toolCalls) != 2 {
		t.Errorf("agent_reasoning.tool_calls = %v, want 2 entries", toolCalls)
	}
	if toolCalls[0] != "get_active_connections" {
		t.Errorf("tool_calls[0] = %v, want get_active_connections", toolCalls[0])
	}

	// Verify the ?event_type=agent_reasoning filter surfaces it.
	sessionEvents := getList(t, auditdAddr, "/v1/events?event_type=agent_reasoning&session_id=integ-rsn-session")
	found := false
	for _, e := range sessionEvents {
		if e["event_id"] == eventID {
			found = true
			if e["event_type"] != "agent_reasoning" {
				t.Errorf("filtered result has event_type = %v, want agent_reasoning", e["event_type"])
			}
		}
	}
	if !found {
		t.Errorf("event %s not found when filtering by event_type=agent_reasoning", eventID)
	}
}

// TestIntegration_ToolAuditor_RecordToolCall_ConfirmedByDelegationVerification
// closes a real coverage gap found while fixing a live bug this session: three
// tools (agents/sysadmin's five diagnostic tools, agents/database's
// get_saved_snapshots/read_uploaded_file) genuinely executed but never called
// audit.ToolAuditor.RecordToolCall at all, so audit.BuildDelegationVerification
// flagged them as "narrated but unconfirmed" and fired false FABRICATION RISK
// alerts. The fix (calling RecordToolCall in each) was unit-tested by reading
// straight back from the audit.Store (agents/sysadmin, agents/database
// *_test.go), and BuildDelegationVerification's read side was separately unit-
// tested against synthetic httptest fixtures (internal/audit/delegate_tool_test.go)
// — but nothing had ever exercised the two halves together through a real
// HTTP write (ToolAuditor -> RemoteStore -> auditd -> SQLite) followed by a
// real HTTP read (BuildDelegationVerification's own query), which is the exact
// production wiring an agent process uses. This is the one round trip that
// actually would have caught the missing RecordToolCall calls, had it existed
// before this session's live testing surfaced them.
func TestIntegration_ToolAuditor_RecordToolCall_ConfirmedByDelegationVerification(t *testing.T) {
	traceID := fmt.Sprintf("tr-recordcall-%d", time.Now().UnixNano())
	since := time.Now().Add(-time.Minute)

	store := audit.NewRemoteStore(auditdAddr)
	ta := audit.NewToolAuditor(store, "sysadmin_agent", "sess_recordcall", traceID)
	ta.RecordToolCall(context.Background(), audit.ToolCall{
		Name:       "check_host",
		Parameters: map[string]any{"target": "prod_db"},
	}, audit.ToolResult{
		Output: "running (exitcode=0)",
	}, 15*time.Millisecond)

	verif := audit.BuildDelegationVerification(auditdAddr, "", traceID, since, audit.ActionRead, "", "sysadmin_agent", "")
	if len(verif.ToolsConfirmed) != 1 || verif.ToolsConfirmed[0] != "check_host" {
		t.Fatalf("ToolsConfirmed = %v, want [check_host] — RecordToolCall's write did not round-trip through a real HTTP write+read", verif.ToolsConfirmed)
	}
	if verif.Mismatch {
		t.Error("Mismatch = true, want false: check_host is a confirmed read tool")
	}
}

// TestIntegration_BuildDelegationVerification_PolicyDeniedWrite_RoundTrips is
// the integration-level round trip for hasActionClassDenial (internal/audit/
// delegate_tool.go): closes a gap found while adding coverage for that fix —
// existing coverage for policy_decision events only ever validated them via
// GET /v1/events/{eventID} (single-event lookup); the actual query
// BuildDelegationVerification issues, GET /v1/events?event_type=
// policy_decision&trace_id=X, had never round-tripped a real Action/Effect
// pair through a real auditd process.
func TestIntegration_BuildDelegationVerification_PolicyDeniedWrite_RoundTrips(t *testing.T) {
	traceID := fmt.Sprintf("tr-policydenied-%d", time.Now().UnixNano())
	since := time.Now().Add(-time.Minute)

	store := audit.NewRemoteStore(auditdAddr)
	err := store.Record(context.Background(), &audit.Event{
		EventID:   fmt.Sprintf("pol-%d", time.Now().UnixNano()),
		Timestamp: time.Now().UTC(),
		EventType: audit.EventTypePolicyDecision,
		TraceID:   traceID,
		Session:   audit.Session{ID: "sess_policydenied"},
		PolicyDecision: &audit.PolicyDecision{
			ResourceType: "host",
			ResourceName: "faulttest-db-local",
			Action:       "destructive",
			Effect:       "deny",
			PolicyName:   "diagnostic-readonly-enforcement",
			Message:      "purpose \"diagnostic\" is in the blocked list",
		},
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	// No tool_execution events at all — this is the "write attempted, denied,
	// nothing executed" shape.
	verif := audit.BuildDelegationVerification(auditdAddr, "", traceID, since, audit.ActionDestructive, "", "sysadmin_agent", "")
	if verif.Mismatch {
		t.Errorf("Mismatch = true, want false: a real policy_decision deny event for a destructive action, round-tripped through a real HTTP write+read, should corroborate the write-absence")
	}
	if verif.MismatchReason == "" {
		t.Error("MismatchReason = \"\", want a non-empty explanation for the downgrade")
	}
}

// TestIntegration_PolicyDecision_ToolNameRoundTripsThroughRealHTTP closes the
// same class of gap TestIntegration_BuildDelegationVerification_PolicyDeniedWrite_RoundTrips
// closed for Action/Effect: PolicyDecision.ToolName is a new field (added to
// thread tool attribution into tool_invoked/policy_decision audit events),
// and every test covering it elsewhere (agentutil, agents/k8s) writes and
// reads through the same in-process audit.Store, which never actually
// serializes the field over HTTP. This test records a policy_decision event
// with ToolName set via a real RemoteStore -> auditd HTTP write, then queries
// it back with the ToolName filter -> auditd HTTP read, proving both the JSON
// wire round trip and RemoteStore.Query's ToolName forwarding (previously
// silently dropped — see internal/audit/remote_store_test.go) work end to end
// against a real running auditd process, not a mock.
func TestIntegration_PolicyDecision_ToolNameRoundTripsThroughRealHTTP(t *testing.T) {
	traceID := fmt.Sprintf("tr-toolname-%d", time.Now().UnixNano())

	store := audit.NewRemoteStore(auditdAddr)
	err := store.Record(context.Background(), &audit.Event{
		EventID:   fmt.Sprintf("pd-toolname-%d", time.Now().UnixNano()),
		Timestamp: time.Now().UTC(),
		EventType: audit.EventTypePolicyDecision,
		TraceID:   traceID,
		Session:   audit.Session{ID: "sess_toolname_it"},
		PolicyDecision: &audit.PolicyDecision{
			ToolName:     "terminate_idle_connections",
			ResourceType: "database",
			ResourceName: "prod-db",
			Action:       "destructive",
			Effect:       "deny",
			PolicyName:   "blast-radius-policy",
			Message:      "Operation affects 500 rows, limit is 100",
		},
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	events, err := store.Query(context.Background(), audit.QueryOptions{
		ToolName:  "terminate_idle_connections",
		EventType: audit.EventTypePolicyDecision,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	var found *audit.Event
	for i := range events {
		if events[i].TraceID == traceID {
			found = &events[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("policy_decision event with trace_id=%s not found among %d events returned by ToolName=terminate_idle_connections filter — RemoteStore.Query's ToolName forwarding or auditd's tool_name column may be broken", traceID, len(events))
	}
	if found.PolicyDecision == nil || found.PolicyDecision.ToolName != "terminate_idle_connections" {
		t.Errorf("PolicyDecision.ToolName = %+v, want terminate_idle_connections", found.PolicyDecision)
	}
}

func TestGovernance_PoliciesSummaryWithEngine(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(policyPath, []byte(minimalPolicyYAML), 0644); err != nil {
		t.Fatalf("write policy file: %v", err)
	}

	startAuditdWithPolicy(t, policyPath)

	result := get(t, auditdAddr2, "/v1/governance/policies")
	if enabled, _ := result["enabled"].(bool); !enabled {
		t.Error("enabled should be true with policy engine loaded")
	}

	policies, _ := result["policies"].([]any)
	if len(policies) != 1 {
		t.Fatalf("policies count = %d, want 1", len(policies))
	}
	pol := policies[0].(map[string]any)
	if pol["name"] != "db-policy" {
		t.Errorf("policy name = %q, want db-policy", pol["name"])
	}
	rules, _ := pol["rules"].([]any)
	if len(rules) != 2 {
		t.Errorf("rules count = %d, want 2", len(rules))
	}
}

// =============================================================================
// Default-config govexplain regression
// =============================================================================

// stripEnv returns os.Environ() with all entries for the given keys removed.
// Used to prevent test-runner env vars from leaking into subprocess invocations.
func stripEnv(keys ...string) []string {
	skip := make(map[string]bool, len(keys))
	for _, k := range keys {
		skip[k] = true
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, e := range env {
		key, _, _ := strings.Cut(e, "=")
		if !skip[key] {
			out = append(out, e)
		}
	}
	return out
}

// startAuditdFileOnly starts auditd on auditdAddr3 with HELPDESK_POLICY_FILE set
// but HELPDESK_POLICY_ENABLED absent — replicating the docker-compose default
// after the fix (empty default for HELPDESK_POLICY_ENABLED in the auditd service).
// It strips HELPDESK_POLICY_ENABLED from the test runner's environment so the
// "absent" condition is not accidentally overridden.
func startAuditdFileOnly(t *testing.T, policyPath string) {
	t.Helper()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "audit.db")
	socketPath := fmt.Sprintf("/tmp/atest3-%d.sock", time.Now().UnixNano()%1e9)

	cmd := exec.Command(auditdBin,
		"-listen", ":19903",
		"-db", dbPath,
		"-socket", socketPath,
	)
	cmd.Env = append(stripEnv("HELPDESK_POLICY_ENABLED"),
		"HELPDESK_POLICY_FILE="+policyPath,
	)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start file-only auditd: %v", err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
	})

	if !waitForReady(auditdAddr3+"/health", 10*time.Second) {
		t.Fatal("file-only auditd did not become ready within 10s")
	}
}

// TestGovernance_Explain_DefaultConfig is a regression test for the deployment
// bug where HELPDESK_POLICY_ENABLED defaulted to "false" in docker-compose,
// preventing auditd from loading the policy engine even when a policy file was
// mounted. With the fix (empty default), setting only HELPDESK_POLICY_FILE
// should be sufficient for auditd to load the policy and serve real decisions
// from /v1/governance/explain — not the stub {"enabled":false} response.
func TestGovernance_Explain_DefaultConfig(t *testing.T) {
	policyPath := filepath.Join(t.TempDir(), "policies.yaml")
	if err := os.WriteFile(policyPath, []byte(minimalPolicyYAML), 0644); err != nil {
		t.Fatalf("write policy file: %v", err)
	}

	startAuditdFileOnly(t, policyPath)

	// Governance info must show the policy engine is loaded.
	info := get(t, auditdAddr3, "/v1/governance/info")
	policyInfo, _ := info["policy"].(map[string]any)
	if policyInfo == nil {
		t.Fatal("expected policy field in governance info")
	}
	if enabled, _ := policyInfo["enabled"].(bool); !enabled {
		t.Error("policy.enabled should be true when HELPDESK_POLICY_FILE is set and HELPDESK_POLICY_ENABLED is absent")
	}

	// Explain: read on a database resource should be allowed.
	readResp := get(t, auditdAddr3,
		"/v1/governance/explain?resource_type=database&resource_name=prod-db&action=read")
	readDecision, _ := readResp["decision"].(map[string]any)
	if readDecision == nil {
		// Engine was not loaded — we got the stub {"enabled":false} response instead.
		t.Fatalf("explain response missing 'decision' field (got %v); policy engine may not have loaded", readResp)
	}
	if effect, _ := readDecision["effect"].(string); effect != "allow" {
		t.Errorf("explain effect for read = %q, want allow", effect)
	}

	// Explain: write on a database resource should be denied.
	writeResp := get(t, auditdAddr3,
		"/v1/governance/explain?resource_type=database&resource_name=prod-db&action=write")
	writeDecision, _ := writeResp["decision"].(map[string]any)
	if writeDecision == nil {
		t.Fatalf("explain response missing 'decision' field (got %v); policy engine may not have loaded", writeResp)
	}
	if effect, _ := writeDecision["effect"].(string); effect != "deny" {
		t.Errorf("explain effect for write = %q, want deny", effect)
	}
}

// =============================================================================
// Write/Destructive tool audit event tests
// =============================================================================

// newToolEvent returns an audit event body that simulates a tool_execution event
// with the given tool name and action class (write or destructive).
func newToolEvent(sessionID, toolName, actionClass string) map[string]any {
	return map[string]any{
		"event_id":   fmt.Sprintf("evt-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "tool_execution",
		"session":    map[string]any{"id": sessionID},
		"input":      map[string]any{"user_query": "integration test"},
		"tool_execution": map[string]any{
			"tool_name":    toolName,
			"action_class": actionClass,
		},
	}
}

func TestAudit_WriteToolEvent_RecordedAndQueryable(t *testing.T) {
	sessionID := fmt.Sprintf("write-tool-session-%d", time.Now().UnixNano())

	// Record a cancel_query event (ActionWrite)
	result := post(t, auditdAddr, "/v1/events", newToolEvent(sessionID, "cancel_query", "write"))
	eventID, _ := result["event_id"].(string)
	if eventID == "" {
		t.Fatal("expected event_id in response")
	}
	if result["event_hash"] == "" {
		t.Error("expected event_hash in response for write tool event")
	}

	// Should be queryable by session
	events := getList(t, auditdAddr, "/v1/events?session_id="+sessionID)
	if len(events) == 0 {
		t.Fatal("expected at least one event for session")
	}
	found := false
	for _, e := range events {
		if e["event_id"] == eventID {
			found = true
		}
	}
	if !found {
		t.Errorf("write tool event %s not found in session query results", eventID)
	}
}

func TestAudit_DestructiveToolEvent_RecordedAndQueryable(t *testing.T) {
	sessionID := fmt.Sprintf("destructive-tool-session-%d", time.Now().UnixNano())

	// Record terminate_connection (ActionDestructive)
	result := post(t, auditdAddr, "/v1/events", newToolEvent(sessionID, "terminate_connection", "destructive"))
	eventID, _ := result["event_id"].(string)
	if eventID == "" {
		t.Fatal("expected event_id in response for destructive tool event")
	}

	// Retrieve by event ID
	event := get(t, auditdAddr, "/v1/events/"+eventID)
	if event["event_id"] != eventID {
		t.Errorf("event_id = %v, want %s", event["event_id"], eventID)
	}
	if event["event_type"] != "tool_execution" {
		t.Errorf("event_type = %v, want tool_execution", event["event_type"])
	}
}

func TestAudit_MultipleToolEvents_HashChainValid(t *testing.T) {
	traceID := fmt.Sprintf("tool-trace-%d", time.Now().UnixNano())
	sessionID := "tool-chain-" + traceID

	// Simulate a typical session: read → write → destructive
	toolSequence := []struct {
		tool        string
		actionClass string
	}{
		{"get_active_connections", "read"},
		{"cancel_query", "write"},
		{"terminate_connection", "destructive"},
		{"terminate_idle_connections", "destructive"},
	}

	for _, step := range toolSequence {
		ev := newToolEvent(sessionID, step.tool, step.actionClass)
		ev["trace_id"] = traceID
		result := post(t, auditdAddr, "/v1/events", ev)
		if hash, _ := result["event_hash"].(string); hash == "" {
			t.Fatalf("tool event for %s (%s): missing event_hash", step.tool, step.actionClass)
		}
	}

	// Hash chain must remain valid after mixed-class tool events.
	result := get(t, auditdAddr, "/v1/verify")
	if valid, _ := result["valid"].(bool); !valid {
		t.Errorf("hash chain integrity check failed after write/destructive events: %v", result)
	}
}

func TestAudit_WriteApprovalWorkflow_ForNewTools(t *testing.T) {
	// Cancel query requires approval → create, approve, verify removed from pending.
	result := post(t, auditdAddr, "/v1/approvals",
		newApproval("write", "cancel_query", "postgres-agent", "operator"))
	approvalID, _ := result["approval_id"].(string)
	if approvalID == "" {
		t.Fatal("expected approval_id for cancel_query approval request")
	}
	if result["status"] != "pending" {
		t.Errorf("initial status = %q, want pending", result["status"])
	}

	// Approve it.
	updated := post(t, auditdAddr, "/v1/approvals/"+approvalID+"/approve",
		map[string]any{"approved_by": "senior-dba", "reason": "low-impact cancellation"})
	if updated["status"] != "approved" {
		t.Errorf("status after approve = %q, want approved", updated["status"])
	}

	// Should no longer appear in pending list.
	pending := getList(t, auditdAddr, "/v1/approvals/pending")
	for _, a := range pending {
		if a["approval_id"] == approvalID {
			t.Error("approved cancel_query request should not be in pending list")
		}
	}
}

func TestAudit_DestructiveApprovalWorkflow_ForNewTools(t *testing.T) {
	// terminate_connection and terminate_idle_connections require human approval.
	for _, toolName := range []string{"terminate_connection", "terminate_idle_connections", "delete_pod", "restart_deployment", "scale_deployment"} {
		t.Run(toolName, func(t *testing.T) {
			result := post(t, auditdAddr, "/v1/approvals",
				newApproval("destructive", toolName, "test-agent", "sre-oncall"))
			approvalID, _ := result["approval_id"].(string)
			if approvalID == "" {
				t.Fatalf("%s: expected approval_id", toolName)
			}
			if result["status"] != "pending" {
				t.Errorf("%s: initial status = %q, want pending", toolName, result["status"])
			}

			// Deny the destructive operation.
			updated := post(t, auditdAddr, "/v1/approvals/"+approvalID+"/deny",
				map[string]any{"denied_by": "change-manager", "reason": "not in maintenance window"})
			if updated["status"] != "denied" {
				t.Errorf("%s: status after deny = %q, want denied", toolName, updated["status"])
			}
		})
	}
}

// =============================================================================
// Delegation verification audit layer
// =============================================================================

// newDelegationVerificationEvent returns an audit event body for a
// delegation_verification event with the given trace ID and mismatch flag.
func newDelegationVerificationEvent(sessionID, traceID, delegationEventID string, mismatch bool) map[string]any {
	toolsConfirmed := []string{"get_session_info"}
	destructiveConfirmed := []string{}
	if !mismatch {
		toolsConfirmed = []string{"terminate_connection"}
		destructiveConfirmed = []string{"terminate_connection"}
	}
	return map[string]any{
		"event_id":   fmt.Sprintf("dv-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "delegation_verification",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"input":      map[string]any{"user_query": "terminate the slow connection"},
		"delegation_verification": map[string]any{
			"delegation_event_id":   delegationEventID,
			"agent":                 "postgres_database_agent",
			"tools_confirmed":       toolsConfirmed,
			"destructive_confirmed": destructiveConfirmed,
			"mismatch":              mismatch,
		},
	}
}

// TestIntegration_DelegationVerification_MismatchSurfacesInJourneys verifies
// that a delegation_verification event with Mismatch=true elevates the journey
// outcome to "unverified_claim" and is queryable via ?outcome=unverified_claim.
// It also confirms the event does not pollute tools_used or event_count.
func TestIntegration_DelegationVerification_MismatchSurfacesInJourneys(t *testing.T) {
	traceID := fmt.Sprintf("dv-mismatch-%d", time.Now().UnixNano())
	sessionID := "dv-session-" + traceID

	// Record the delegation_decision anchor so QueryJourneys can find this trace.
	anchor := newEvent(sessionID, "delegation_decision")
	anchor["trace_id"] = traceID
	anchorResult := post(t, auditdAddr, "/v1/events", anchor)
	anchorID, _ := anchorResult["event_id"].(string)

	// Record a delegation_verification with Mismatch=true.
	post(t, auditdAddr, "/v1/events", newDelegationVerificationEvent(sessionID, traceID, anchorID, true))

	// Query journeys filtered by outcome=unverified_claim and find our trace.
	journeys := getList(t, auditdAddr, "/v1/journeys?outcome=unverified_claim")
	found := false
	for _, j := range journeys {
		if j["trace_id"] != traceID {
			continue
		}
		found = true
		if j["outcome"] != "unverified_claim" {
			t.Errorf("journey outcome = %q, want unverified_claim", j["outcome"])
		}
		// delegation_verification must NOT appear in tools_used.
		if tools, ok := j["tools_used"].([]any); ok {
			for _, tool := range tools {
				if tool == "delegation_verification" {
					t.Error("delegation_verification should not appear in tools_used")
				}
			}
		}
		// event_count should be 1: the delegation_decision only; delegation_verification is excluded.
		if count, ok := j["event_count"].(float64); ok && count != 1 {
			t.Errorf("event_count = %.0f, want 1 (delegation_verification excluded from count)", count)
		}
		// has_mismatch must be true when at least one verification event has mismatch=true.
		if hasMismatch, _ := j["has_mismatch"].(bool); !hasMismatch {
			t.Error("journey has_mismatch = false, want true for mismatch delegation_verification")
		}
	}
	if !found {
		t.Errorf("journey with trace_id=%s not found in outcome=unverified_claim results", traceID)
	}
}

// TestIntegration_TargetDrift_SurfacesInJourneys verifies, against a real auditd
// binary, that a delegation_verification event with TargetDrift populated (not
// Mismatch — a real tool call happened, just against the wrong target) elevates
// the journey outcome to "target_drift_detected" and is independently queryable
// via ?outcome=target_drift_detected, with has_target_drift=true and
// has_mismatch=false distinguishing it from the fabrication case.
func TestIntegration_TargetDrift_SurfacesInJourneys(t *testing.T) {
	traceID := fmt.Sprintf("dv-drift-%d", time.Now().UnixNano())
	sessionID := "dv-session-" + traceID

	anchor := newEvent(sessionID, "delegation_decision")
	anchor["trace_id"] = traceID
	anchorResult := post(t, auditdAddr, "/v1/events", anchor)
	anchorID, _ := anchorResult["event_id"].(string)

	driftEvent := map[string]any{
		"event_id":   fmt.Sprintf("dv-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "delegation_verification",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"delegation_verification": map[string]any{
			"delegation_event_id": anchorID,
			"agent":               "postgres_database_agent",
			"action_class":        "read",
			"tools_confirmed":     []string{"check_connection"},
			"mismatch":            false,
			"target_drift":        []string{"host=localhost port=15432 dbname=testdb"},
			"target_drift_detail": []map[string]any{
				{"tool": "get_session_info", "connection_string": "host=localhost port=15432 dbname=testdb"},
			},
		},
	}
	post(t, auditdAddr, "/v1/events", driftEvent)

	// TargetDriftDetail is additive on DelegationVerification, not carried by
	// the summarized journey (journeySummary only has the boolean
	// has_target_drift) — round-trip it through the raw event, mirroring
	// TestIntegration_ObjectiveEvidence_RoundTrips's shape below, since only a
	// real auditd binary (not the gateway-package mocks) can catch a
	// marshal/unmarshal or SQL storage bug in this new field.
	rawEvents := getList(t, auditdAddr, "/v1/events?event_type=delegation_verification&trace_id="+traceID)
	foundDetail := false
	for _, e := range rawEvents {
		dv, _ := e["delegation_verification"].(map[string]any)
		if dv == nil {
			continue
		}
		detail, _ := dv["target_drift_detail"].([]any)
		if len(detail) != 1 {
			continue
		}
		entry, _ := detail[0].(map[string]any)
		if entry["tool"] == "get_session_info" && entry["connection_string"] == "host=localhost port=15432 dbname=testdb" {
			foundDetail = true
		}
	}
	if !foundDetail {
		t.Errorf("raw delegation_verification event missing round-tripped target_drift_detail, got events: %v", rawEvents)
	}

	journeys := getList(t, auditdAddr, "/v1/journeys?outcome=target_drift_detected")
	found := false
	for _, j := range journeys {
		if j["trace_id"] != traceID {
			continue
		}
		found = true
		if j["outcome"] != "target_drift_detected" {
			t.Errorf("journey outcome = %q, want target_drift_detected", j["outcome"])
		}
		if hasDrift, _ := j["has_target_drift"].(bool); !hasDrift {
			t.Error("journey has_target_drift = false, want true")
		}
		if hasMismatch, _ := j["has_mismatch"].(bool); hasMismatch {
			t.Error("journey has_mismatch = true, want false — this is drift (real tool call, wrong target), not fabrication")
		}
	}
	if !found {
		t.Errorf("journey with trace_id=%s not found in outcome=target_drift_detected results", traceID)
	}
}

// TestIntegration_GovernanceEventsProxy_DelegationVerification_ByTraceAndType
// proves the gateway's generic /api/v1/governance/events proxy
// (proxyGovernanceRequest, called with path="/v1/events") correctly forwards
// a query-by-trace_id-and-event_type request through to a real auditd and
// back — the exact call `faulttest vault journey <trace_id>`'s
// fetchDelegationVerificationEvents makes to show tool/value warning detail
// (see MUTATION_TOOLS.md's target-scope-drift and policy-denial sections).
// The e2e suite (testing/e2e/governance_test.go's
// TestGovernance_GetEvent_DelegationVerification) already proves the sibling
// by-ID form (/api/v1/governance/events/{eventID}) round-trips through a real
// gateway, but that is a different query shape hitting the same generic
// passthrough function — this test is the one that actually exercises the
// query-string list form the CLI depends on, through a real gateway process
// (not just a mocked one, unlike every cmd/gateway-package test of
// fetchDelegationVerificationEvents-equivalent logic).
func TestIntegration_GovernanceEventsProxy_DelegationVerification_ByTraceAndType(t *testing.T) {
	traceID := fmt.Sprintf("dv-gwproxy-%d", time.Now().UnixNano())
	sessionID := "dv-session-" + traceID

	anchor := newEvent(sessionID, "delegation_decision")
	anchor["trace_id"] = traceID
	post(t, auditdAddr, "/v1/events", anchor)

	dvEvent := map[string]any{
		"event_id":   fmt.Sprintf("dv-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "delegation_verification",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"delegation_verification": map[string]any{
			"agent":               "postgres_database_agent",
			"action_class":        "read",
			"mismatch":            false,
			"target_drift":        []string{"host=localhost port=15432 dbname=testdb"},
			"target_drift_detail": []map[string]any{{"tool": "get_session_info", "connection_string": "host=localhost port=15432 dbname=testdb"}},
		},
	}
	post(t, auditdAddr, "/v1/events", dvEvent)

	// Same query shape fetchDelegationVerificationEvents (testing/cmd/faulttest/vault.go)
	// sends, but through the real gateway's proxy rather than direct to auditd.
	events := getList(t, gatewayAddr, "/api/v1/governance/events?trace_id="+traceID+"&event_type=delegation_verification")
	found := false
	for _, e := range events {
		if e["trace_id"] != traceID {
			continue
		}
		dv, _ := e["delegation_verification"].(map[string]any)
		if dv == nil {
			t.Fatalf("event for trace_id=%s missing delegation_verification field: %v", traceID, e)
		}
		if dv["agent"] != "postgres_database_agent" {
			t.Errorf("delegation_verification.agent = %v, want postgres_database_agent", dv["agent"])
		}
		detail, _ := dv["target_drift_detail"].([]any)
		if len(detail) != 1 {
			t.Errorf("delegation_verification.target_drift_detail = %v, want 1 entry — proxy must forward the full event body, not a truncated projection", dv["target_drift_detail"])
		}
		found = true
	}
	if !found {
		t.Fatalf("event with trace_id=%s not found via gateway governance/events proxy — got %d events: %v", traceID, len(events), events)
	}
}

// TestIntegration_ProtocolViolation_SurfacesInJourneys mirrors
// TestIntegration_TargetDrift_SurfacesInJourneys exactly, for the new
// ProtocolViolation signal (a triage-typed playbook's hop that resolved
// without emitting TRANSITION_TO/ESCALATE_TO at all) — confirms the real,
// SQLite-backed round-trip through a real auditd binary: event write →
// outcomeStatus switch → QueryJourneys → HasProtocolViolation/Outcome. The
// gateway-package tests (cmd/gateway) mock auditd's HTTP responses entirely,
// so they cannot catch a real storage/query bug in this path — only a real
// binary can.
func TestIntegration_ProtocolViolation_SurfacesInJourneys(t *testing.T) {
	traceID := fmt.Sprintf("dv-protoviol-%d", time.Now().UnixNano())
	sessionID := "dv-session-" + traceID

	anchor := newEvent(sessionID, "delegation_decision")
	anchor["trace_id"] = traceID
	post(t, auditdAddr, "/v1/events", anchor)

	violationEvent := map[string]any{
		"event_id":   fmt.Sprintf("dv-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "delegation_verification",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"delegation_verification": map[string]any{
			"agent":              "postgres_database_agent",
			"action_class":       "read",
			"mismatch":           false,
			"protocol_violation": true,
		},
	}
	post(t, auditdAddr, "/v1/events", violationEvent)

	journeys := getList(t, auditdAddr, "/v1/journeys?outcome=protocol_violation")
	found := false
	for _, j := range journeys {
		if j["trace_id"] != traceID {
			continue
		}
		found = true
		if j["outcome"] != "protocol_violation" {
			t.Errorf("journey outcome = %q, want protocol_violation", j["outcome"])
		}
		if hasViol, _ := j["has_protocol_violation"].(bool); !hasViol {
			t.Error("journey has_protocol_violation = false, want true")
		}
		if hasDrift, _ := j["has_target_drift"].(bool); hasDrift {
			t.Error("journey has_target_drift = true, want false — protocol violation is an independent signal")
		}
		if hasMismatch, _ := j["has_mismatch"].(bool); hasMismatch {
			t.Error("journey has_mismatch = true, want false — protocol violation is an independent signal")
		}
	}
	if !found {
		t.Errorf("journey with trace_id=%s not found in outcome=protocol_violation results", traceID)
	}
}

// TestIntegration_ObjectiveEvidence_RoundTrips confirms the new
// objective_evidence event type actually round-trips through a real auditd —
// unlike the target_drift test above, this exercises genuinely new
// serialization code (ObjectiveEvidence struct + EventTypeObjectiveEvidence),
// not just a new value on an existing event shape. The gateway-package tests
// (cmd/gateway) mock auditd's HTTP responses entirely, so they cannot catch a
// real marshal/unmarshal or SQL storage bug in this new path — only a real
// binary can. Mirrors the FetchObjectiveEvidenceEvents query contract
// (cmd/gateway/playbooks.go's objectiveEvidenceForceGate) that the gateway
// actually relies on: GET /v1/events?event_type=objective_evidence&trace_id=...
func TestIntegration_ObjectiveEvidence_RoundTrips(t *testing.T) {
	traceID := fmt.Sprintf("oev-%d", time.Now().UnixNano())
	sessionID := "oev-session-" + traceID

	evidenceEvent := map[string]any{
		"event_id":   fmt.Sprintf("oev-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "objective_evidence",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"objective_evidence": map[string]any{
			"agent":    "k8s_agent",
			"tool":     "get_pods",
			"resource": "pg-cluster-minkube-1",
			"signal":   "pod_restarted",
			"detail":   "pod pg-cluster-minkube-1 restarted 2 time(s)",
		},
	}
	post(t, auditdAddr, "/v1/events", evidenceEvent)

	events := getList(t, auditdAddr, "/v1/events?event_type=objective_evidence&trace_id="+traceID)
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event for trace_id=%s, got %d", traceID, len(events))
	}
	ev, ok := events[0]["objective_evidence"].(map[string]any)
	if !ok {
		t.Fatalf("objective_evidence field missing or wrong shape: %v", events[0])
	}
	if ev["signal"] != "pod_restarted" {
		t.Errorf("signal = %v, want pod_restarted", ev["signal"])
	}
	if ev["resource"] != "pg-cluster-minkube-1" {
		t.Errorf("resource = %v, want pg-cluster-minkube-1", ev["resource"])
	}
	if ev["tool"] != "get_pods" {
		t.Errorf("tool = %v, want get_pods", ev["tool"])
	}

	// A different event_type filter must not see this event (confirms the
	// query is actually filtering by event_type, not just returning everything
	// for the trace_id).
	filtered := getList(t, auditdAddr, "/v1/events?event_type=agent_reasoning&trace_id="+traceID)
	if len(filtered) != 0 {
		t.Errorf("expected 0 agent_reasoning events for a trace that only has an objective_evidence event, got %d", len(filtered))
	}
}

// TestIntegration_FaultStabilityCert_CleanFields_RoundTrip confirms the new
// CLEAN-axis columns (warning_count, is_clean) on fault_stability_cert
// actually round-trip through a real auditd — new SQL columns added via the
// idempotent migrate() pattern are exactly the kind of thing a mocked
// gateway-package test can't catch (it never touches real SQL storage).
// Also confirms GET .../fault-stability's series_id+model query filter
// (used by the gateway's trustNotYetEarnedForceGate) actually works against
// a real store, not just the in-memory scanCert path.
func TestIntegration_FaultStabilityCert_CleanFields_RoundTrip(t *testing.T) {
	faultID := fmt.Sprintf("fs-clean-%d", time.Now().UnixNano())
	seriesID := "pbs_fs_clean_test_triage"
	model := "claude-sonnet-4-6"

	cert := map[string]any{
		"fault_id":           faultID,
		"fault_name":         "Clean Fields Round-Trip Test",
		"playbook_series_id": seriesID,
		"diagnosis_model":    model,
		"n_runs":             5,
		"pass_rate":          1.0,
		"is_stable":          true,
		"warning_count":      2,
		"is_clean":           false,
	}
	post(t, auditdAddr, "/v1/fleet/fault-stability", cert)

	got := get(t, auditdAddr, "/v1/fleet/fault-stability/"+faultID)
	if wc, _ := got["warning_count"].(float64); wc != 2 {
		t.Errorf("warning_count = %v, want 2", got["warning_count"])
	}
	if isClean, _ := got["is_clean"].(bool); isClean {
		t.Error("is_clean = true, want false")
	}

	// series_id + model query filter — the exact contract
	// trustNotYetEarnedForceGate depends on. handleList wraps results in
	// {"certs": [...]}, unlike the bare-array shape getList expects (that's
	// the vault.go fetch convention for this endpoint), so decode via get()
	// and unwrap manually.
	filteredResp := get(t, auditdAddr, "/v1/fleet/fault-stability?series_id="+seriesID+"&model="+model)
	filteredCerts, _ := filteredResp["certs"].([]any)
	found := false
	for _, raw := range filteredCerts {
		c, _ := raw.(map[string]any)
		if c["fault_id"] == faultID {
			found = true
			if wc, _ := c["warning_count"].(float64); wc != 2 {
				t.Errorf("filtered result warning_count = %v, want 2", c["warning_count"])
			}
		}
	}
	if !found {
		t.Errorf("cert for fault_id=%s not found in series_id+model filtered list (got %d certs)", faultID, len(filteredCerts))
	}

	// A different model must not see this cert — confirms the filter is
	// actually scoping by model, not just series_id.
	otherModelResp := get(t, auditdAddr, "/v1/fleet/fault-stability?series_id="+seriesID+"&model=claude-opus-4-8")
	otherModelCerts, _ := otherModelResp["certs"].([]any)
	for _, raw := range otherModelCerts {
		c, _ := raw.(map[string]any)
		if c["fault_id"] == faultID {
			t.Error("cert unexpectedly returned for a different model — series_id+model filter is not scoping by model")
		}
	}
}

// TestIntegration_FaultStabilityCert_WarningDistribution_RoundTrip confirms
// the warning_distribution/confirmed_distribution JSON-blob columns actually
// round-trip through a real auditd, not just the scalar warning_count/is_clean
// fields TestIntegration_FaultStabilityCert_CleanFields_RoundTrip above
// covers. These are stored as TEXT columns (JSON-marshaled on write,
// unmarshaled on read) added via the same idempotent ALTER TABLE migration
// pattern as warning_count/is_clean — exactly the kind of thing a mocked
// gateway-package test can't catch, and this specific field had never been
// integration-tested at all (only its two scalar siblings were), despite
// being in production use since v0.24.0. Includes the two v0.28.0
// evidence-coverage-gap/evidence-unconfirmed keys specifically, since those
// are the newest values ever written into this column.
func TestIntegration_FaultStabilityCert_WarningDistribution_RoundTrip(t *testing.T) {
	faultID := fmt.Sprintf("fs-dist-%d", time.Now().UnixNano())

	cert := map[string]any{
		"fault_id":           faultID,
		"fault_name":         "Warning Distribution Round-Trip Test",
		"playbook_series_id": "pbs_fs_dist_test_triage",
		"diagnosis_model":    "claude-sonnet-4-6",
		"n_runs":             5,
		"pass_rate":          0.6,
		"is_stable":          false,
		"warning_count":      3,
		"is_clean":           false,
		"warning_distribution": map[string]any{
			"protocol_violation":            1,
			"evidence_coverage_gap":         1,
			"evidence_unconfirmed":          1,
			"objective_evidence:oom_killed": 1,
		},
		"confirmed_distribution": map[string]any{
			"objective_evidence:replica_disconnected": 2,
		},
	}
	post(t, auditdAddr, "/v1/fleet/fault-stability", cert)

	got := get(t, auditdAddr, "/v1/fleet/fault-stability/"+faultID)

	wd, ok := got["warning_distribution"].(map[string]any)
	if !ok {
		t.Fatalf("warning_distribution missing or wrong type in response: %v (%T)", got["warning_distribution"], got["warning_distribution"])
	}
	for key, want := range map[string]float64{
		"protocol_violation":            1,
		"evidence_coverage_gap":         1,
		"evidence_unconfirmed":          1,
		"objective_evidence:oom_killed": 1,
	} {
		if got, _ := wd[key].(float64); got != want {
			t.Errorf("warning_distribution[%q] = %v, want %v (full map: %v)", key, wd[key], want, wd)
		}
	}

	cd, ok := got["confirmed_distribution"].(map[string]any)
	if !ok {
		t.Fatalf("confirmed_distribution missing or wrong type in response: %v (%T)", got["confirmed_distribution"], got["confirmed_distribution"])
	}
	if v, _ := cd["objective_evidence:replica_disconnected"].(float64); v != 2 {
		t.Errorf("confirmed_distribution[objective_evidence:replica_disconnected] = %v, want 2 (full map: %v)", cd["objective_evidence:replica_disconnected"], cd)
	}
}

// TestIntegration_FaultStabilityCert_HopCert_MultipleFaultsSameSeries_RoundTrip
// is v0.26 item 6's one genuinely new real-stack risk: the underlying
// "multiple fault_id rows share one playbook_series_id, GetBySeriesAndModel
// returns all of them" mechanism is already covered twice at the unit level
// (internal/audit's TestGetBySeriesAndModel_MultipleFaultsSameSeries at the
// SQL-store layer, cmd/gateway's TestTrustNotYetEarnedForceGate_* at the gate
// logic layer) — both using ordinary fault_ids. What's never been exercised
// anywhere, at any level, is postHopCerts's actual synthetic fault_id format
// (`<entry-point-fault-id>::hop:<series-id>`) round-tripping through a real
// HTTP request + real SQLite INSERT/SELECT, not a mocked httptest response.
func TestIntegration_FaultStabilityCert_HopCert_MultipleFaultsSameSeries_RoundTrip(t *testing.T) {
	seriesID := fmt.Sprintf("pbs_hopcert_shared_%d", time.Now().UnixNano())
	model := "claude-sonnet-4-6"
	entryFaultID := "db-wal-disk-full-k8s"
	hopFaultID := entryFaultID + "::hop:" + seriesID

	post(t, auditdAddr, "/v1/fleet/fault-stability", map[string]any{
		"fault_id":           entryFaultID,
		"fault_name":         "WAL disk full",
		"playbook_series_id": seriesID,
		"diagnosis_model":    model,
		"n_runs":             5,
		"pass_rate":          1.0,
		"is_stable":          true,
		"is_clean":           true,
	})
	post(t, auditdAddr, "/v1/fleet/fault-stability", map[string]any{
		"fault_id":           hopFaultID,
		"fault_name":         "WAL disk full (hop: " + seriesID + ")",
		"playbook_series_id": seriesID,
		"diagnosis_model":    model,
		"n_runs":             3,
		"pass_rate":          1.0,
		"is_stable":          true,
		"is_clean":           true,
	})

	resp := get(t, auditdAddr, "/v1/fleet/fault-stability?series_id="+seriesID+"&model="+model)
	certs, _ := resp["certs"].([]any)
	if len(certs) != 2 {
		t.Fatalf("expected 2 certs sharing series %s, got %d: %v", seriesID, len(certs), certs)
	}
	byFaultID := map[string]map[string]any{}
	for _, raw := range certs {
		c, _ := raw.(map[string]any)
		byFaultID[fmt.Sprint(c["fault_id"])] = c
	}
	if byFaultID[entryFaultID] == nil {
		t.Errorf("entry-point cert %q missing from series+model query", entryFaultID)
	}
	hopCert := byFaultID[hopFaultID]
	if hopCert == nil {
		t.Fatalf("hop cert %q missing from series+model query — the synthetic fault_id (with :: separators) did not round-trip", hopFaultID)
	}
	if hopCert["playbook_series_id"] != seriesID {
		t.Errorf("hop cert playbook_series_id = %v, want %v", hopCert["playbook_series_id"], seriesID)
	}

	// The synthetic ID must also survive a direct fault_id path lookup
	// unmangled (not silently truncated at the first ':', not requiring
	// manual URL-escaping by the caller).
	direct := get(t, auditdAddr, "/v1/fleet/fault-stability/"+hopFaultID)
	if direct["fault_id"] != hopFaultID {
		t.Errorf("direct lookup fault_id = %v, want %v", direct["fault_id"], hopFaultID)
	}
}

// TestIntegration_ObjectiveEvidence_GetEventsSignal_RoundTrips mirrors
// TestIntegration_ObjectiveEvidence_RoundTrips but with a get_events-sourced
// signal (v0.25.0's recordEventDistressEvidence, agents/k8s/tools.go) rather
// than get_pods'. objective_evidence's Signal column has no server-side
// allowlist — this confirms a brand-new signal string round-trips through
// the real store exactly like the original pod_restarted/oom_killed ones,
// not just in the mocked gateway-package tests.
func TestIntegration_ObjectiveEvidence_GetEventsSignal_RoundTrips(t *testing.T) {
	traceID := fmt.Sprintf("oev-evt-%d", time.Now().UnixNano())
	sessionID := "oev-evt-session-" + traceID

	evidenceEvent := map[string]any{
		"event_id":   fmt.Sprintf("oev-evt-%d", time.Now().UnixNano()),
		"timestamp":  time.Now().UTC().Format(time.RFC3339Nano),
		"event_type": "objective_evidence",
		"trace_id":   traceID,
		"session":    map[string]any{"id": sessionID},
		"objective_evidence": map[string]any{
			"agent":    "k8s_agent",
			"tool":     "get_events",
			"resource": "Pod/postgres-0",
			"signal":   "failed_scheduling",
			"detail":   "0/1 nodes are available: 1 Insufficient memory.",
		},
	}
	post(t, auditdAddr, "/v1/events", evidenceEvent)

	events := getList(t, auditdAddr, "/v1/events?event_type=objective_evidence&trace_id="+traceID)
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event for trace_id=%s, got %d", traceID, len(events))
	}
	ev, ok := events[0]["objective_evidence"].(map[string]any)
	if !ok {
		t.Fatalf("objective_evidence field missing or wrong shape: %v", events[0])
	}
	if ev["signal"] != "failed_scheduling" {
		t.Errorf("signal = %v, want failed_scheduling", ev["signal"])
	}
	if ev["tool"] != "get_events" {
		t.Errorf("tool = %v, want get_events", ev["tool"])
	}
	if ev["resource"] != "Pod/postgres-0" {
		t.Errorf("resource = %v, want Pod/postgres-0", ev["resource"])
	}
}

// TestIntegration_FaultStabilityCert_VersioningHistoryRegression_RoundTrip
// confirms the v0.25.0 additions through a real auditd binary and real
// SQL storage — new columns and a new table added via the idempotent
// migrate() pattern are exactly what TestIntegration_FaultStabilityCert_CleanFields_RoundTrip's
// doc comment already identifies this layer as being for: the kind of bug a
// mocked gateway-package test structurally cannot catch.
func TestIntegration_FaultStabilityCert_VersioningHistoryRegression_RoundTrip(t *testing.T) {
	faultID := fmt.Sprintf("fs-versioning-%d", time.Now().UnixNano())
	model := "claude-sonnet-4-6"

	earning := map[string]any{
		"fault_id": faultID, "fault_name": "Versioning Round-Trip Test",
		"diagnosis_model": model, "n_runs": 5, "pass_rate": 1.0, "is_stable": true,
		"is_clean": true, "attribution_consistent": true,
		"playbook_version": "3.0", "playbook_updated_at": "2026-08-01T00:00:00Z",
		"playbook_id": "pb_integration_test",
	}
	resp1 := post(t, auditdAddr, "/v1/fleet/fault-stability", earning)
	if regressed, _ := resp1["regressed"].(bool); regressed {
		t.Error("regressed on first-ever cert: want false")
	}

	got := get(t, auditdAddr, "/v1/fleet/fault-stability/"+faultID)
	if pv, _ := got["playbook_version"].(string); pv != "3.0" {
		t.Errorf("playbook_version = %v, want 3.0", got["playbook_version"])
	}
	if pu, _ := got["playbook_updated_at"].(string); pu == "" {
		t.Error("playbook_updated_at: got empty, want a timestamp")
	}
	if pid, _ := got["playbook_id"].(string); pid != "pb_integration_test" {
		t.Errorf("playbook_id = %v, want pb_integration_test", got["playbook_id"])
	}

	noLongerEarning := map[string]any{
		"fault_id": faultID, "diagnosis_model": model, "n_runs": 5,
		"is_stable": true, "is_clean": false, "warning_count": 3, "attribution_consistent": true,
	}
	resp2 := post(t, auditdAddr, "/v1/fleet/fault-stability", noLongerEarning)
	if regressed, _ := resp2["regressed"].(bool); !regressed {
		t.Errorf("regressed on CLEAN=false upsert: got %v, want true", resp2["regressed"])
	}

	historyResp := get(t, auditdAddr, "/v1/fleet/fault-stability/"+faultID+"/history?diagnosis_model="+model+"&limit=10")
	history, _ := historyResp["history"].([]any)
	if len(history) != 2 {
		t.Fatalf("history entries: got %d, want 2 (one per upsert)", len(history))
	}
	first, _ := history[0].(map[string]any)
	if clean, _ := first["is_clean"].(bool); clean {
		t.Error("most recent history entry: want is_clean=false")
	}
}

// TestIntegration_VerifyTrace_QueryContract validates the server-side contract
// that client.VerifyTrace depends on: tool_execution events must be queryable
// by trace_id + since, with action_class at the top level and tool.name nested.
//
// If this contract drifts (e.g. action_class moves inside the tool object, or
// the since filter stops working), VerifyTrace will silently return empty
// results instead of the confirmed tools — which is exactly the fabrication
// gap we are trying to close.
func TestIntegration_VerifyTrace_QueryContract(t *testing.T) {
	sessionID := fmt.Sprintf("vt-%d", time.Now().UnixNano())
	traceID := "tr_vt_" + sessionID
	since := time.Now().UTC()

	// Post two tool_execution events for our trace: one write, one read.
	writeEvt := newEvent(sessionID, "tool_execution")
	writeEvt["trace_id"] = traceID
	writeEvt["action_class"] = "write"
	writeEvt["tool"] = map[string]any{"name": "cancel_query", "agent": "postgres_database_agent"}
	post(t, auditdAddr, "/v1/events", writeEvt)

	readEvt := newEvent(sessionID, "tool_execution")
	readEvt["trace_id"] = traceID
	readEvt["action_class"] = "read"
	readEvt["tool"] = map[string]any{"name": "get_session_info", "agent": "postgres_database_agent"}
	post(t, auditdAddr, "/v1/events", readEvt)

	// Post an event for a different trace — must NOT appear in results.
	other := newEvent(sessionID, "tool_execution")
	other["trace_id"] = "tr_other_" + sessionID
	other["action_class"] = "destructive"
	other["tool"] = map[string]any{"name": "terminate_connection"}
	post(t, auditdAddr, "/v1/events", other)

	// Query exactly as client.VerifyTrace does.
	url := fmt.Sprintf("/v1/events?event_type=tool_execution&trace_id=%s&since=%s",
		traceID, since.Format(time.RFC3339))
	events := getList(t, auditdAddr, url)

	if len(events) != 2 {
		t.Fatalf("expected 2 events for trace %s, got %d", traceID, len(events))
	}

	// Verify the shape VerifyTrace parses: top-level action_class + nested tool.name.
	byTool := make(map[string]string) // tool name → action_class
	for _, ev := range events {
		ac, _ := ev["action_class"].(string)
		toolObj, _ := ev["tool"].(map[string]any)
		if toolObj == nil {
			t.Errorf("event missing top-level 'tool' object: %v", ev)
			continue
		}
		name, _ := toolObj["name"].(string)
		if name == "" {
			t.Errorf("event tool.name is empty: %v", ev)
			continue
		}
		if ac == "" {
			t.Errorf("event action_class is empty (must be top-level, not nested): %v", ev)
		}
		byTool[name] = ac
	}

	if got := byTool["cancel_query"]; got != "write" {
		t.Errorf("cancel_query action_class = %q, want write", got)
	}
	if got := byTool["get_session_info"]; got != "read" {
		t.Errorf("get_session_info action_class = %q, want read", got)
	}
	// terminate_connection belongs to a different trace — must be absent.
	if _, present := byTool["terminate_connection"]; present {
		t.Error("terminate_connection from a different trace must not appear in results")
	}
}

// TestIntegration_VerifyTrace_SinceFilter verifies that the since parameter
// excludes events that were recorded before the query window. VerifyTrace
// passes stepStart as the lower bound so that prior steps in the same job
// do not contaminate the current step's verification.
func TestIntegration_VerifyTrace_SinceFilter(t *testing.T) {
	sessionID := fmt.Sprintf("vtsince-%d", time.Now().UnixNano())
	traceID := "tr_vtsince_" + sessionID

	// Post an event before the since boundary — should be excluded.
	before := newEvent(sessionID, "tool_execution")
	before["trace_id"] = traceID
	before["action_class"] = "read"
	before["tool"] = map[string]any{"name": "check_connection"}
	post(t, auditdAddr, "/v1/events", before)

	since := time.Now().UTC()

	// Post an event after the since boundary — should be included.
	after := newEvent(sessionID, "tool_execution")
	after["trace_id"] = traceID
	after["action_class"] = "write"
	after["tool"] = map[string]any{"name": "cancel_query"}
	post(t, auditdAddr, "/v1/events", after)

	url := fmt.Sprintf("/v1/events?event_type=tool_execution&trace_id=%s&since=%s",
		traceID, since.Format(time.RFC3339Nano))
	events := getList(t, auditdAddr, url)

	if len(events) != 1 {
		t.Fatalf("since filter: expected 1 event after boundary, got %d", len(events))
	}
	toolObj, _ := events[0]["tool"].(map[string]any)
	if name, _ := toolObj["name"].(string); name != "cancel_query" {
		t.Errorf("expected cancel_query after since boundary, got %q", name)
	}
}

// =============================================================================
// playbook_run_steps endpoints
// =============================================================================

// patchJSON sends an HTTP PATCH with a JSON body and returns the status code + body.
func patchJSON(t *testing.T, base, path string, body any) (int, string) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal PATCH body: %v", err)
	}
	req, err := http.NewRequest(http.MethodPatch, base+path, bytes.NewReader(b))
	if err != nil {
		t.Fatalf("build PATCH request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PATCH %s: %v", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

// TestPlaybookRunSteps_CRUD exercises the four playbook_run_steps HTTP endpoints
// against a real running auditd: create, update, list, and get-pending.
func TestPlaybookRunSteps_CRUD(t *testing.T) {
	runID := fmt.Sprintf("plr-integ-%d", time.Now().UnixNano())

	// ── create a proposed step ─────────────────────────────────────────────
	step := post(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps", map[string]any{
		"agent":  "database",
		"tool":   "terminate_connection",
		"args":   map[string]any{"pid": 1234},
		"reason": "Terminate idle-in-transaction root blocker",
	})

	stepIndex, _ := step["step_index"].(float64)
	if stepIndex == 0 {
		t.Fatalf("step_index = %.0f, want non-zero (auto-assigned)", stepIndex)
	}
	if step["status"] != "proposed" {
		t.Errorf("status = %q, want proposed", step["status"])
	}
	if step["tool"] != "terminate_connection" {
		t.Errorf("tool = %q, want terminate_connection", step["tool"])
	}
	t.Logf("created step: step_index=%.0f status=%v", stepIndex, step["status"])

	// ── get pending step ───────────────────────────────────────────────────
	pending := get(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/pending-step")
	if pending["tool"] != "terminate_connection" {
		t.Errorf("pending step tool = %q, want terminate_connection", pending["tool"])
	}
	if pending["status"] != "proposed" {
		t.Errorf("pending step status = %q, want proposed", pending["status"])
	}
	t.Logf("pending step: tool=%v status=%v", pending["tool"], pending["status"])

	// ── list steps ─────────────────────────────────────────────────────────
	listResp := get(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps")
	count, _ := listResp["count"].(float64)
	if count != 1 {
		t.Errorf("count = %.0f, want 1", count)
	}
	steps, _ := listResp["steps"].([]any)
	if len(steps) != 1 {
		t.Fatalf("steps len = %d, want 1", len(steps))
	}
	firstStep, _ := steps[0].(map[string]any)
	if firstStep["tool"] != "terminate_connection" {
		t.Errorf("listed step tool = %q, want terminate_connection", firstStep["tool"])
	}

	// ── update step to succeeded ───────────────────────────────────────────
	idxStr := fmt.Sprintf("%.0f", stepIndex)
	patchCode, patchBody := patchJSON(t, auditdAddr,
		"/v1/fleet/playbook-runs/"+runID+"/steps/"+idxStr,
		map[string]any{
			"status":      "succeeded",
			"approval_id": "apr_integ_test",
			"result":      "terminated 1 connection",
		},
	)
	if patchCode != http.StatusNoContent {
		t.Errorf("PATCH status = %d, want 204; body: %s", patchCode, patchBody)
	}

	// ── verify no more pending steps after update ──────────────────────────
	resp, err := http.Get(auditdAddr + "/v1/fleet/playbook-runs/" + runID + "/pending-step")
	if err != nil {
		t.Fatalf("GET pending-step after update: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("pending-step after succeeded update: status = %d, want 404", resp.StatusCode)
	}
	t.Logf("playbook_run_steps CRUD OK: run_id=%s", runID)
}

// TestPlaybookRunSteps_AutoIndexIncrement verifies that multiple steps in the
// same run are assigned sequential indices automatically.
func TestPlaybookRunSteps_AutoIndexIncrement(t *testing.T) {
	runID := fmt.Sprintf("plr-idx-%d", time.Now().UnixNano())

	tools := []string{"get_blocking_queries", "get_session_info", "terminate_connection"}
	for _, tool := range tools {
		step := post(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps", map[string]any{
			"agent": "database",
			"tool":  tool,
		})
		if step["tool"] != tool {
			t.Errorf("created step tool = %v, want %s", step["tool"], tool)
		}
	}

	listResp := get(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps")
	steps, _ := listResp["steps"].([]any)
	if len(steps) != 3 {
		t.Fatalf("len(steps) = %d, want 3", len(steps))
	}
	for i, s := range steps {
		sm, _ := s.(map[string]any)
		idx, _ := sm["step_index"].(float64)
		if int(idx) != i+1 {
			t.Errorf("steps[%d].step_index = %.0f, want %d", i, idx, i+1)
		}
	}
	t.Logf("auto-index OK: 3 steps with indices 1,2,3")
}

// TestPlaybookRunSteps_MissingFields verifies that the endpoint rejects steps
// with missing required fields.
func TestPlaybookRunSteps_MissingFields(t *testing.T) {
	runID := fmt.Sprintf("plr-bad-%d", time.Now().UnixNano())

	// Missing agent.
	code, _ := postStatus(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps",
		map[string]any{"tool": "terminate_connection"})
	if code != http.StatusBadRequest {
		t.Errorf("missing agent: status = %d, want 400", code)
	}

	// Missing tool.
	code, _ = postStatus(t, auditdAddr, "/v1/fleet/playbook-runs/"+runID+"/steps",
		map[string]any{"agent": "database"})
	if code != http.StatusBadRequest {
		t.Errorf("missing tool: status = %d, want 400", code)
	}
}

// TestIntegration_DelegationVerification_CleanVerification verifies that a
// delegation_verification event with Mismatch=false records outcome "verified"
// and does NOT elevate the journey to "unverified_claim".
func TestIntegration_DelegationVerification_CleanVerification(t *testing.T) {
	traceID := fmt.Sprintf("dv-clean-%d", time.Now().UnixNano())
	sessionID := "dv-clean-" + traceID

	// Anchor event.
	anchor := newEvent(sessionID, "delegation_decision")
	anchor["trace_id"] = traceID
	anchorResult := post(t, auditdAddr, "/v1/events", anchor)
	anchorID, _ := anchorResult["event_id"].(string)

	// Clean delegation_verification (Mismatch=false).
	post(t, auditdAddr, "/v1/events", newDelegationVerificationEvent(sessionID, traceID, anchorID, false))

	// The journey must exist but must NOT have outcome=unverified_claim.
	journeys := getList(t, auditdAddr, "/v1/journeys")
	found := false
	for _, j := range journeys {
		if j["trace_id"] == traceID {
			found = true
			if j["outcome"] == "unverified_claim" {
				t.Error("clean verification should not result in unverified_claim outcome")
			}
			// has_mismatch must be absent / false for a clean verification.
			if hasMismatch, _ := j["has_mismatch"].(bool); hasMismatch {
				t.Error("clean verification should not set has_mismatch=true")
			}
		}
	}
	if !found {
		t.Errorf("journey with trace_id=%s not found in journeys", traceID)
	}
}
