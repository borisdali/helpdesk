package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/testing/faultlib"
)

// newTestRemediator returns a Remediator pointed at the given server URL.
func newTestRemediator(t *testing.T, serverURL string) *Remediator {
	t.Helper()
	return NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{
		GatewayURL:    serverURL,
		GatewayAPIKey: "test-key",
		ConnStr:       "host=localhost port=5432 dbname=testdb user=postgres",
	}})
}

// resolveHandler returns an http.HandlerFunc that handles the GET resolve step
// (returning series_id as the playbook_id) then delegates POST calls to post.
func resolveHandler(post http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			seriesID := r.URL.Query().Get("series_id")
			json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
				"playbooks": []map[string]interface{}{{"playbook_id": seriesID}},
			})
			return
		}
		post(w, r)
	}
}

func TestTriggerPlaybook_Success(t *testing.T) {
	var gotPath, gotAuth, gotPurpose string
	srv := httptest.NewServer(resolveHandler(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotPurpose = r.Header.Get("X-Purpose")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if _, err := r.triggerPlaybook(context.Background(), "pbs_restart", "", ""); err != nil {
		t.Fatalf("triggerPlaybook: %v", err)
	}

	if gotPath != "/api/v1/fleet/playbooks/pbs_restart/run" {
		t.Errorf("path = %q, want /api/v1/fleet/playbooks/pbs_restart/run", gotPath)
	}
	if gotAuth != "Bearer test-key" {
		t.Errorf("Authorization = %q, want Bearer test-key", gotAuth)
	}
	if gotPurpose != "remediation" {
		t.Errorf("X-Purpose = %q, want remediation", gotPurpose)
	}
}

func TestTriggerPlaybook_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte("internal error")) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if _, err := r.triggerPlaybook(context.Background(), "pbs_restart", "", ""); err == nil {
		t.Error("expected error for 500 response, got nil")
	}
}

func TestTriggerPlaybook_NoGateway(t *testing.T) {
	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: "", ConnStr: "host=localhost"}})
	if _, err := r.triggerPlaybook(context.Background(), "pbs_restart", "", ""); err == nil {
		t.Error("expected error when GatewayURL is empty, got nil")
	}
}

func TestTriggerAgent_Success(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if err := r.triggerAgent(context.Background(), "database", "restart the database"); err != nil {
		t.Fatalf("triggerAgent: %v", err)
	}
	if gotPath != "/api/v1/query" {
		t.Errorf("path = %q, want /api/v1/query", gotPath)
	}
}

func TestTriggerAgent_NoGateway(t *testing.T) {
	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: "", ConnStr: "host=localhost"}})
	if err := r.triggerAgent(context.Background(), "database", "restart"); err == nil {
		t.Error("expected error when GatewayURL is empty, got nil")
	}
}

func TestRemediate_NoAction(t *testing.T) {
	r := newTestRemediator(t, "http://localhost:9999")
	result := r.Remediate(context.Background(), Failure{
		ID:          "no-action",
		Remediation: RemediationSpec{},
	}, "")
	if result.Err == nil {
		t.Error("expected error when no remediation action is configured")
	}
}

// ── runApprovalLoop / ProceedStep ─────────────────────────────────────────────

// newApprovalResponse builds a pending_approval response for tests that
// exercise the proceed/multi-step/denial mechanics of the approval loop,
// not approval-mode resolution itself (that's what
// TestRunApprovalLoop_EffectiveApprovalModeOverride and its sibling clamp
// test build by hand). EffectiveApprovalMode is set to "force" so these
// tests auto-approve without hitting the prompt/EOF path — leaving it unset
// used to silently fall through to auto-approval too (the bug fixed
// 2026-09-22), which is no longer true now that an unset mode safely
// defaults to "manual".
func newApprovalResponse(runID string, stepIndex int, tool string) faultlib.ApproveRunResponse {
	return faultlib.ApproveRunResponse{
		RunID:                 runID,
		Status:                "pending_approval",
		ApprovalID:            "apr_test",
		EffectiveApprovalMode: "force",
		Step: &faultlib.ApproveRunStep{
			Index:  stepIndex,
			Agent:  "database",
			Tool:   tool,
			Args:   map[string]any{"pid": 1234},
			Reason: "Terminate root blocker",
		},
	}
}

func TestRunApprovalLoop_SingleStepComplete(t *testing.T) {
	proceedCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		proceedCalled = true
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{ //nolint:errcheck
			RunID: "plr_loop01", Status: "complete", Summary: "Root blocker terminated; locks cleared.",
		})
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	initial := newApprovalResponse("plr_loop01", 1, "terminate_connection")
	if err := r.runApprovalLoop(context.Background(), initial); err != nil {
		t.Fatalf("runApprovalLoop: %v", err)
	}
	if !proceedCalled {
		t.Error("proceed endpoint was not called")
	}
}

func TestRunApprovalLoop_MultiStep(t *testing.T) {
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		callCount++
		if callCount == 1 {
			json.NewEncoder(w).Encode(newApprovalResponse("plr_multi01", 2, "get_blocking_queries")) //nolint:errcheck
			return
		}
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{RunID: "plr_multi01", Status: "complete", Summary: "done"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	initial := newApprovalResponse("plr_multi01", 1, "terminate_connection")
	if err := r.runApprovalLoop(context.Background(), initial); err != nil {
		t.Fatalf("runApprovalLoop: %v", err)
	}
	if callCount != 2 {
		t.Errorf("proceed called %d times, want 2", callCount)
	}
}

func TestRunApprovalLoop_Denial(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{RunID: "plr_deny01", Status: "denied"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	initial := newApprovalResponse("plr_deny01", 1, "terminate_connection")
	err := r.runApprovalLoop(context.Background(), initial)
	if err == nil {
		t.Fatal("expected error when step is denied, got nil")
	}
	if !strings.Contains(err.Error(), "denied") {
		t.Errorf("error = %q, want it to mention \"denied\" (a different error, e.g. a prompt/EOF failure, would also make this test pass without actually exercising denial)", err.Error())
	}
}

func TestRunApprovalLoop_PendingWithNoStep(t *testing.T) {
	r := newTestRemediator(t, "http://localhost:19999")
	initial := faultlib.ApproveRunResponse{RunID: "plr_noStep", Status: "pending_approval", Step: nil}
	if err := r.runApprovalLoop(context.Background(), initial); err == nil {
		t.Error("expected error when pending_approval response has no step")
	}
}

func TestRunApprovalLoop_EffectiveApprovalModeOverride(t *testing.T) {
	// cfg.ApprovalMode is "manual" (would normally prompt via TTY), but the
	// gateway returns effective_approval_mode="force" due to approval_override_roles
	// clamping. The loop must use the effective mode and auto-approve without
	// calling promptStepApproval. If the override is ignored, promptStepApproval
	// opens /dev/tty, falls back to os.Stdin, reads EOF, and returns an error —
	// so a passing test proves the override is honoured.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{ //nolint:errcheck
			RunID: "plr_eff01", Status: "complete", Summary: "done",
		})
	}))
	defer srv.Close()

	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{
		GatewayURL:    srv.URL,
		GatewayAPIKey: "test-key",
		ConnStr:       "host=localhost",
		ApprovalMode:  "manual",
	}})
	initial := faultlib.ApproveRunResponse{
		RunID:                 "plr_eff01",
		Status:                "pending_approval",
		ApprovalID:            "apr_eff",
		EffectiveApprovalMode: "force", // gateway clamped "manual" → "force"
		Step: &faultlib.ApproveRunStep{
			Index: 1, Agent: "database", Tool: "terminate_connection",
			Args: map[string]any{"pid": 1234}, Reason: "Terminate root blocker",
		},
	}
	if err := r.runApprovalLoop(context.Background(), initial); err != nil {
		t.Fatalf("runApprovalLoop: %v (EffectiveApprovalMode override not honoured?)", err)
	}
}

// TestResolveApprovalMode covers the actual bug (mode selection) directly,
// as a pure function — no I/O, no /dev/tty. An earlier version of this
// coverage drove the real bug through runApprovalLoop end-to-end, asserting
// on whether the mock proceed endpoint got hit; that shape has two real
// problems, both found live via `make cover` on 2026-09-22: (1) reaching a
// "should prompt" case necessarily calls promptStepApproval, which opens
// /dev/tty — when go test runs attached to a real interactive terminal
// (unlike most detached CI runners), /dev/tty succeeds and the test blocks
// on real keyboard input for however long it takes something to arrive,
// rather than hitting the EOF-fallback fast-fail a detached run gets; (2)
// even once something arrives, "proceedCalled" alone can't tell a correct
// prompt-then-deny flow (which still calls proceed, with resolution=denied)
// apart from the bug (silent resolution=approved) — both reach the mock
// server. Testing resolveApprovalMode directly sidesteps both: deterministic,
// no I/O, and it's the only place the bug actually lived.
func TestResolveApprovalMode(t *testing.T) {
	tests := []struct {
		name          string
		effectiveMode string
		cliMode       string
		want          string
	}{
		{"effective force wins over cli manual", "force", "manual", "force"},
		{"effective manual wins over cli force — the real bug: a clamp must not be ignored", "manual", "force", "manual"},
		{"effective review wins over cli force", "review", "force", "review"},
		{"cli mode used when effective is empty", "", "force", "force"},
		{"manual default when neither is set", "", "", "manual"},
		{"effective empty, cli manual", "", "manual", "manual"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveApprovalMode(tt.effectiveMode, tt.cliMode)
			if got != tt.want {
				t.Errorf("resolveApprovalMode(%q, %q) = %q, want %q", tt.effectiveMode, tt.cliMode, got, tt.want)
			}
		})
	}
}

func TestTriggerPlaybook_AgentApprove_FullLoop(t *testing.T) {
	proceedCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
				"playbooks": []map[string]interface{}{{"playbook_id": "pb_approve_test"}},
			})
		case r.URL.Path == "/api/v1/fleet/playbooks/pb_approve_test/run":
			json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{ //nolint:errcheck
				RunID:                 "plr_approve01",
				Status:                "pending_approval",
				ApprovalID:            "apr_001",
				EffectiveApprovalMode: "force",
				Step: &faultlib.ApproveRunStep{
					Index:  1,
					Agent:  "database",
					Tool:   "terminate_connection",
					Args:   map[string]any{"pid": 5555},
					Reason: "Terminate root blocker",
				},
			})
		case r.URL.Path == "/api/v1/fleet/playbook-runs/plr_approve01/proceed":
			proceedCount++
			json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{ //nolint:errcheck
				RunID: "plr_approve01", Status: "complete", Summary: "Blocker terminated.",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if _, err := r.triggerPlaybook(context.Background(), "pbs_lock_chain_remediate", "", ""); err != nil {
		t.Fatalf("triggerPlaybook: %v", err)
	}
	if proceedCount != 1 {
		t.Errorf("proceed called %d times, want 1", proceedCount)
	}
}

func TestProceedStep_SendsCorrectPayload(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewDecoder(r.Body).Decode(&gotBody)                                   //nolint:errcheck
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	resp, err := r.inner.ProceedStep(context.Background(), "plr_payload01", 3, "approved")
	if err != nil {
		t.Fatalf("ProceedStep: %v", err)
	}
	if resp.Status != "complete" {
		t.Errorf("status = %q, want complete", resp.Status)
	}
	if gotBody["resolution"] != "approved" {
		t.Errorf("resolution = %v, want approved", gotBody["resolution"])
	}
	if gotBody["resolved_by"] != "faulttest" {
		t.Errorf("resolved_by = %v, want faulttest", gotBody["resolved_by"])
	}
	if step, _ := gotBody["step_index"].(float64); int(step) != 3 {
		t.Errorf("step_index = %v, want 3", gotBody["step_index"])
	}
}

// ── X-Trace-ID bridge ─────────────────────────────────────────────────────────

func TestTriggerPlaybook_BridgesTraceID(t *testing.T) {
	// Verifies that a trace ID stored under the local ctxKeyFaultTraceID{} key
	// is bridged into faultlib's context slot so RunPlaybook sets X-Trace-ID.
	var gotTraceID string
	srv := httptest.NewServer(resolveHandler(func(w http.ResponseWriter, r *http.Request) {
		gotTraceID = r.Header.Get("X-Trace-ID")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	ctx := context.WithValue(context.Background(), ctxKeyFaultTraceID{}, "trace-rem-bridge")
	if _, err := r.triggerPlaybook(ctx, "pbs_test", "", ""); err != nil {
		t.Fatalf("triggerPlaybook: %v", err)
	}
	// triggerPlaybook appends -remed so the gateway run lands under the remediation trace.
	if gotTraceID != "trace-rem-bridge-remed" {
		t.Errorf("X-Trace-ID = %q, want trace-rem-bridge-remed", gotTraceID)
	}
}

// ── prior_run_id threading ────────────────────────────────────────────────────

func TestTriggerPlaybook_SendsPriorRunID(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(resolveHandler(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)                                   //nolint:errcheck
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if _, err := r.triggerPlaybook(context.Background(), "pbs_test", "plr_triage01", ""); err != nil {
		t.Fatalf("triggerPlaybook: %v", err)
	}
	if gotBody["prior_run_id"] != "plr_triage01" {
		t.Errorf("prior_run_id = %v, want plr_triage01", gotBody["prior_run_id"])
	}
}

func TestTriggerPlaybook_OmitsPriorRunIDWhenEmpty(t *testing.T) {
	var gotBody map[string]interface{}
	srv := httptest.NewServer(resolveHandler(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody)                                   //nolint:errcheck
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	if _, err := r.triggerPlaybook(context.Background(), "pbs_test", "", ""); err != nil {
		t.Fatalf("triggerPlaybook: %v", err)
	}
	if _, present := gotBody["prior_run_id"]; present {
		t.Error("prior_run_id should not be present in request body when empty")
	}
}

func TestRemediate_PlaybookThenRecovery(t *testing.T) {
	playbookCalled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("series_id") == "pbs_test":
			json.NewEncoder(w).Encode(map[string]interface{}{ //nolint:errcheck
				"playbooks": []map[string]interface{}{{"playbook_id": "pb_resolved_test"}},
			})
		case r.URL.Path == "/api/v1/fleet/playbooks/pb_resolved_test/run":
			playbookCalled = true
			json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{
		GatewayURL:    srv.URL,
		GatewayAPIKey: "key",
		ConnStr:       "host=localhost port=5432 dbname=testdb user=postgres password=testpass",
	}})

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	result := r.Remediate(ctx, Failure{
		ID: "test-fault",
		Remediation: RemediationSpec{
			PlaybookID:    "pbs_test",
			VerifySQL:     "SELECT 1",
			VerifyTimeout: "1s",
		},
	}, "")

	if !playbookCalled {
		t.Error("playbook endpoint was not called")
	}
	_ = result // pollRecovery will fail without a real DB — that's expected
}

// ── postFeedback remediation/at_gate tests ────────────────────────────────

func TestPostFeedback_RemediationAtGate_Approved(t *testing.T) {
	var gotBody map[string]any
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	v := true
	r.postFeedback(context.Background(), "plr_abc123", "remediation", "at_gate", &v, "", "")

	wantPath := "/api/v1/fleet/playbook-runs/plr_abc123/feedback"
	if gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
	if gotBody["feedback_type"] != "remediation" {
		t.Errorf("feedback_type = %v, want remediation", gotBody["feedback_type"])
	}
	if gotBody["feedback_time"] != "at_gate" {
		t.Errorf("feedback_time = %v, want at_gate", gotBody["feedback_time"])
	}
	if gotBody["verdict_correct"] != true {
		t.Errorf("verdict_correct = %v, want true", gotBody["verdict_correct"])
	}
}

func TestPostFeedback_RemediationAtGate_Denied_WithNotes(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := newTestRemediator(t, srv.URL)
	v := false
	r.postFeedback(context.Background(), "plr_abc123", "remediation", "at_gate", &v, "plan would terminate active sessions", "")

	if gotBody["verdict_correct"] != false {
		t.Errorf("verdict_correct = %v, want false", gotBody["verdict_correct"])
	}
	if gotBody["verdict_notes"] != "plan would terminate active sessions" {
		t.Errorf("verdict_notes = %v, want notes string", gotBody["verdict_notes"])
	}
	if gotBody["feedback_time"] != "at_gate" {
		t.Errorf("feedback_time = %v, want at_gate", gotBody["feedback_time"])
	}
}

func TestPostFeedback_RemediationAtGate_NoGateway(t *testing.T) {
	// With no gateway configured, postFeedback must be a silent no-op (no panic).
	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: "", ConnStr: "host=localhost"}})
	v := true
	r.postFeedback(context.Background(), "plr_abc123", "remediation", "at_gate", &v, "", "")
}

// ── fetchRunOutcome ──────────────────────────────────────────────────────────

func TestFetchRunOutcome_ReturnsOutcome(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/fleet/playbook-runs/plr_abc123" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"outcome": "transitioned"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL, GatewayAPIKey: "key"}}}
	outcome := r.fetchRunOutcome(context.Background(), "plr_abc123")
	if outcome != "transitioned" {
		t.Errorf("outcome = %q, want transitioned", outcome)
	}
}

func TestFetchRunOutcome_ReturnsEmptyOnNonOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL}}}
	outcome := r.fetchRunOutcome(context.Background(), "plr_missing")
	if outcome != "" {
		t.Errorf("outcome = %q, want empty for 404", outcome)
	}
}

func TestFetchRunOutcome_ReturnsEmptyWhenNoAuditURL(t *testing.T) {
	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: ""}}}
	outcome := r.fetchRunOutcome(context.Background(), "plr_abc123")
	if outcome != "" {
		t.Errorf("outcome = %q, want empty when AuditURL unset", outcome)
	}
}

// ── waitForChildRunComplete ──────────────────────────────────────────────────

// auditMux builds a minimal auditd mock that serves:
//   - GET /v1/fleet/playbook-runs?prior_run_id=<parent> → child run list
//   - GET /v1/fleet/playbook-runs/<child_id>            → run with given outcome
func auditMux(parentID, childID, childOutcome string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/fleet/playbook-runs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("prior_run_id") == parentID {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"runs": []map[string]any{{"run_id": childID}},
			})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{}}) //nolint:errcheck
	})
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"outcome": childOutcome}) //nolint:errcheck
	})
	return mux
}

func TestWaitForChildRunComplete_HappyPath(t *testing.T) {
	srv := httptest.NewServer(auditMux("plr_parent", "plr_child", "transitioned"))
	defer srv.Close()

	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL, GatewayAPIKey: "key"}}}
	got := r.waitForChildRunComplete(context.Background(), "plr_parent", 5*time.Second)
	if got != "plr_child" {
		t.Errorf("childRunID = %q, want plr_child", got)
	}
}

func TestWaitForChildRunComplete_NoAuditURL_FallsBackToFindChild(t *testing.T) {
	// When AuditURL is empty, falls back to findChildRunID which also returns ""
	// because there is no server to query.
	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: ""}}}
	got := r.waitForChildRunComplete(context.Background(), "plr_parent", 100*time.Millisecond)
	if got != "" {
		t.Errorf("expected empty when AuditURL unset, got %q", got)
	}
}

func TestWaitForChildRunComplete_EmptyOutcomeEventuallyTerminal(t *testing.T) {
	// First outcome call returns "" (still running), second returns "resolved".
	callCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("prior_run_id") != "" {
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{{"run_id": "plr_child2"}}}) //nolint:errcheck
			return
		}
		callCount++
		outcome := ""
		if callCount >= 2 {
			outcome = "resolved"
		}
		json.NewEncoder(w).Encode(map[string]any{"outcome": outcome}) //nolint:errcheck
	}))
	defer srv.Close()

	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL}}}
	got := r.waitForChildRunComplete(context.Background(), "plr_parent", 10*time.Second)
	if got != "plr_child2" {
		t.Errorf("childRunID = %q, want plr_child2", got)
	}
}

// TestWaitForChildRunComplete_GatePending_ForceApproves is a regression test
// for a real bug found live (2026-10-11): a second objective-evidence gate
// firing deeper in a chain (e.g. the triage hop's own gate gets force-
// approved fine, but the pgbackrest health-triage hop it leads to hits its
// own gate on backup_stale=true) used to fall into the generic default case
// here and get logged as "child run complete" — gate_pending is NOT
// terminal, and the real remediation playbook (restore_from_backup/
// restart_service) was never dispatched as a result. A live db-pgdata-
// corrupted-vm run spent its full 2-minute recovery-check window polling a
// database that nothing had ever actually tried to restore.
func TestWaitForChildRunComplete_GatePending_ForceApproves(t *testing.T) {
	var proceedCalls []string
	outcomeCallCount := 0

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/fleet/playbook-runs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("prior_run_id") == "plr_parent" {
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{{"run_id": "plr_gated_child"}}}) //nolint:errcheck
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{}}) //nolint:errcheck
	})
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		outcomeCallCount++
		outcome := "gate_pending"
		if outcomeCallCount >= 2 {
			outcome = "resolved"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"outcome": outcome}) //nolint:errcheck
	})
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation", func(w http.ResponseWriter, r *http.Request) {
		proceedCalls = append(proceedCalls, r.PathValue("runID"))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "approved"}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	r := &Remediator{
		inner: faultlib.NewRemediator(&faultlib.HarnessConfig{GatewayURL: srv.URL}),
		cfg:   &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL, ApprovalMode: "force"}},
	}
	got := r.waitForChildRunComplete(context.Background(), "plr_parent", 5*time.Second)

	if len(proceedCalls) != 1 || proceedCalls[0] != "plr_gated_child" {
		t.Errorf("proceed-escalation calls = %v, want exactly one for plr_gated_child — the second gate was never force-approved", proceedCalls)
	}
	if got != "plr_gated_child" {
		t.Errorf("childRunID = %q, want plr_gated_child", got)
	}
}

// TestWaitForChildRunComplete_UnknownWhileRunning_WaitsForGate is a
// regression test for a race found live (2026-10-17, db-pgdata-corrupted-vm,
// plr_c1901d11): a run reads "unknown" from its start until the gateway's
// async completion write lands. Reading that as terminal skipped the hop's
// gate_pending, so the restore never ran. Only "unknown" WITH completed_at
// set is final.
func TestWaitForChildRunComplete_UnknownWhileRunning_WaitsForGate(t *testing.T) {
	var proceedCalls []string
	outcomeCalls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/fleet/playbook-runs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("prior_run_id") == "plr_parent" {
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{{"run_id": "plr_child"}}}) //nolint:errcheck
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{}}) //nolint:errcheck
	})
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		outcomeCalls++
		run := map[string]any{"outcome": "unknown", "completed_at": "0001-01-01T00:00:00Z"}
		switch {
		case outcomeCalls == 2:
			run = map[string]any{"outcome": "gate_pending", "completed_at": "2026-10-18T03:17:12Z"}
		case outcomeCalls > 2:
			run = map[string]any{"outcome": "resolved", "completed_at": "2026-10-18T03:18:00Z"}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(run) //nolint:errcheck
	})
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation", func(w http.ResponseWriter, r *http.Request) {
		proceedCalls = append(proceedCalls, r.PathValue("runID"))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "approved"}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	r := &Remediator{
		inner: faultlib.NewRemediator(&faultlib.HarnessConfig{GatewayURL: srv.URL}),
		cfg:   &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL, ApprovalMode: "force"}},
	}
	r.waitForChildRunComplete(context.Background(), "plr_parent", 15*time.Second)
	if len(proceedCalls) != 1 || proceedCalls[0] != "plr_child" {
		t.Errorf("proceed-escalation calls = %v, want one for plr_child — the in-flight \"unknown\" was read as terminal", proceedCalls)
	}
}

func TestFetchRunOutcome_UnknownCompletedIsFinal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"outcome": "unknown", "completed_at": "2026-10-18T03:17:12Z"}) //nolint:errcheck
	}))
	defer srv.Close()
	r := &Remediator{cfg: &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL}}}
	if got := r.fetchRunOutcome(context.Background(), "plr_x"); got != "unknown" {
		t.Errorf("outcome = %q, want unknown (a finished run with no parsed outcome)", got)
	}
}

// TestWaitForChildRunComplete_GatePending_NotForceMode_DoesNotApprove proves
// the fix above is scoped to force mode only — any other approval mode means
// a human genuinely needs to see and resolve the second gate themselves,
// same as the top-level one, so it must not be silently auto-approved.
func TestWaitForChildRunComplete_GatePending_NotForceMode_DoesNotApprove(t *testing.T) {
	var proceedCalls []string

	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/fleet/playbook-runs", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("prior_run_id") == "plr_parent" {
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{{"run_id": "plr_gated_child"}}}) //nolint:errcheck
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{}}) //nolint:errcheck
	})
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"outcome": "gate_pending"}) //nolint:errcheck
	})
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation", func(w http.ResponseWriter, r *http.Request) {
		proceedCalls = append(proceedCalls, r.PathValue("runID"))
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "approved"}) //nolint:errcheck
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	r := &Remediator{
		inner: faultlib.NewRemediator(&faultlib.HarnessConfig{GatewayURL: srv.URL}),
		cfg:   &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: srv.URL, ApprovalMode: "manual"}},
	}
	got := r.waitForChildRunComplete(context.Background(), "plr_parent", 2*time.Second)

	if len(proceedCalls) != 0 {
		t.Errorf("proceed-escalation calls = %v, want none — a second gate must not be auto-approved outside force mode", proceedCalls)
	}
	if got != "plr_gated_child" {
		t.Errorf("childRunID = %q, want plr_gated_child returned as-is for the operator to resolve", got)
	}
}

// TestRunGateLoop_ForceMode_SendsRemediationPurpose is a regression test for
// a real bug found live (2026-10-01): none of this file's three "approved"
// ProceedEscalationRequest call sites (force-mode, interactive TTY,
// emit-and-wait force-mode) set Purpose — unlike every other
// Purpose-forwarding request in testing/faultlib/remediation.go
// (TriggerPlaybookRun/ProceedStep/triggerAgent all set X-Purpose directly).
// The gateway's own ProceedEscalationRequest has carried a Purpose field
// (with a documented fallback to the triage run's own recorded purpose) the
// whole time, but this CLI-side mirror of that struct never had the field
// populated on any approval path, so the remediation phase's first tool
// call was denied by policy with purpose="" — confirmed live against a real
// gateway/agent stack: diagnosis succeeded, remediation's own first read
// was denied, "Purpose \"\" is not in the allowed list [...]". Also found,
// separately: the triage run's own recorded Purpose was empty too, so the
// gateway's fallback couldn't have saved this either — the fix has to be
// sending Purpose explicitly on the approval request itself.
func TestRunGateLoop_ForceMode_SendsRemediationPurpose(t *testing.T) {
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(faultlib.ApproveRunResponse{Status: "complete"}) //nolint:errcheck
	}))
	defer srv.Close()

	r := &Remediator{
		inner: faultlib.NewRemediator(&faultlib.HarnessConfig{GatewayURL: srv.URL, GatewayAPIKey: "test-key"}),
		cfg:   &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{ApprovalMode: "force"}},
	}
	if err := r.runGateLoop(context.Background(), faultlib.ApproveRunResponse{RunID: "plr_gate01"}); err != nil {
		t.Fatalf("runGateLoop: %v", err)
	}
	if gotBody["purpose"] != "remediation" {
		t.Errorf("proceed-escalation body purpose = %v, want \"remediation\" — remediation's first tool call will be denied by policy otherwise", gotBody["purpose"])
	}
}

// TestPrintGatePreviewAndReport_MultilineDescriptionIndentedThroughout is a
// regression test for a real display bug: a playbook's own YAML
// `description: |` block carries embedded newlines from the source file
// (block-literal line breaks, not paragraph breaks meant for this
// fixed-width gate display) — printing it with a single %s left every line
// after the first flush against the terminal's left margin instead of
// aligned under "Remediation plan  : ". Fixed by reflowing through the
// existing wordWrap helper (used elsewhere in this package for
// Findings/Plan sections), which already collapses embedded whitespace,
// including newlines, before re-wrapping.
func TestPrintGatePreviewAndReport_MultilineDescriptionIndentedThroughout(t *testing.T) {
	desc := "Restore a single PostgreSQL instance from its most recent pgBackRest\n" +
		"backup after data-directory loss or corruption, then bring it back up.\n" +
		"Restore-to-latest only — no point-in-time target, no replica rebuild.\n" +
		"Runs only when pbs_db_data_loss_triage's own triage has already confirmed a\n" +
		"healthy, non-stale backup exists on an intact repo and this is a single\n" +
		"instance with no replica topology to consider; every other corruption\n" +
		"scenario (no backup, broken repo, replica involved, ambiguous scope)\n" +
		"stays with that playbook's human-escalation default."

	out := captureStdout(func() {
		printGatePreviewAndReport(map[string]any{
			"name":          "pgBackRest — Restore From Latest Backup",
			"approval_mode": "manual",
			"description":   desc,
		}, nil)
	})

	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected at least 2 output lines, got %d: %q", len(lines), out)
	}
	for i, line := range lines[1:] {
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "                      ") {
			t.Errorf("continuation line %d not indented under the label, got: %q", i+2, line)
		}
	}
}

// verify_exec: the harness polls the fault's script instead of connecting with
// psql, for a target (a Kubernetes pod behind a ClusterIP Service) it has no
// route to. newTestRemediator's ConnStr is a localhost DSN nothing listens on,
// so a pass here can only have come from the script.
func TestPollRecovery_VerifyExecBypassesSQL(t *testing.T) {
	r := newTestRemediator(t, "")
	secs, err := r.pollRecovery(context.Background(), "SELECT 1", "exit 0", 10*time.Second)
	if err != nil {
		t.Fatalf("pollRecovery with a passing verify_exec: %v", err)
	}
	if secs < 0 || secs > 5 {
		t.Errorf("recovery poll took %.1fs, want an immediate pass", secs)
	}
}

func TestPollRecovery_VerifyExecFailureIsNotRecovery(t *testing.T) {
	r := newTestRemediator(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := r.pollRecovery(ctx, "SELECT 1", "exit 1", time.Minute); err == nil {
		t.Error("a verify_exec that never passes must not report recovery")
	}
}

// The --context given to faulttest reaches verify_exec, as it does the
// inject and teardown scripts.
func TestPollRecovery_VerifyExecSeesTheKubeContext(t *testing.T) {
	r := NewRemediator(&HarnessConfig{HarnessConfig: faultlib.HarnessConfig{KubeContext: "minikube"}})
	if _, err := r.pollRecovery(context.Background(), "", `[ "$FAULTTEST_K8S_CONTEXT" = minikube ]`, 10*time.Second); err != nil {
		t.Errorf("verify_exec did not see FAULTTEST_K8S_CONTEXT: %v", err)
	}
}

// Under force nobody answers a feedback request: the harness posts the verdict
// itself, so a gated run must not wait for one. In every other mode an operator is
// expected to give it.
func TestFeedbackIsAutomatic(t *testing.T) {
	for mode, want := range map[string]bool{
		"force": true, "": false, "manual": false, "review": false, "auto": false, "session": false,
	} {
		if got := feedbackIsAutomatic(mode); got != want {
			t.Errorf("feedbackIsAutomatic(%q) = %v, want %v", mode, got, want)
		}
	}
}
