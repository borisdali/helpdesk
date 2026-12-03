package faultlib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/testutil"
)

// RemediationResult holds the outcome of a remediation attempt.
type RemediationResult struct {
	Passed           bool
	RecoveryTimeSecs float64
	Err              error
	// Score is 0.0-1.0: see RemediationSpeedScore; 0.0 if verify_sql timed
	// out or remediation wasn't attempted.
	Score float64
	// Method records how remediation was triggered: "playbook", "agent_prompt", or "none".
	Method string
}

// ApproveRunResponse mirrors the gateway's ApproveRunResponse for agent_approve playbooks,
// and also carries informed-gate fields when Status=="pending_gate".
type ApproveRunResponse struct {
	RunID                 string          `json:"run_id"`
	Status                string          `json:"status"` // "pending_approval" | "complete" | "denied" | "pending_gate"
	Step                  *ApproveRunStep `json:"step,omitempty"`
	ApprovalID            string          `json:"approval_id,omitempty"`
	Summary               string          `json:"summary,omitempty"`
	Warnings              []string        `json:"warnings,omitempty"`
	EffectiveApprovalMode string          `json:"effective_approval_mode,omitempty"`

	// Informed gate fields — populated when Status=="pending_gate".
	// GateType is "transition" (same-domain triage→remediation) or "escalation" (cross-domain).
	GateType              string         `json:"gate_type,omitempty"`
	TransitionTarget      string         `json:"transition_target,omitempty"`
	EscalationTarget      string         `json:"escalation_target,omitempty"`
	EscalationFindings    string         `json:"escalation_findings,omitempty"`
	ConfidenceWarning     string         `json:"confidence_warning,omitempty"`
	SuggestedApprovalMode string         `json:"suggested_approval_mode,omitempty"`
	RemediationPreview    map[string]any `json:"remediation_preview,omitempty"`
	DiagnosticReport      map[string]any `json:"diagnostic_report,omitempty"`
	// GateReason is "low_confidence" when the gate was forced by the gateway
	// because the primary hypothesis confidence was below 50%, or
	// "objective_evidence:<signal>" when forced by deterministic tool evidence.
	// Empty otherwise.
	GateReason string `json:"gate_reason,omitempty"`
	// EvidenceWarnings lists hops with real objective tool evidence (e.g. a pod
	// restart/OOM kill) that did not escalate or transition on their own —
	// see testutil.AgentResponse.EvidenceWarnings for the full explanation.
	EvidenceWarnings []string `json:"evidence_warnings,omitempty"`
}

// ProceedEscalationRequest is the request body for
// POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation.
type ProceedEscalationRequest struct {
	Resolution       string `json:"resolution"` // "approved" | "denied"
	ResolvedBy       string `json:"resolved_by,omitempty"`
	ApprovalMode     string `json:"approval_mode,omitempty"` // "manual"|"review"|"auto"|"session"|"force"
	ApprovalSession  string `json:"approval_session,omitempty"`
	ConnectionString string `json:"connection_string,omitempty"`
	// Purpose, forwarded to the remediation playbook (cmd/gateway/playbooks.go's
	// own ProceedEscalationRequest.Purpose) — found live, 2026-10-01: this
	// struct never had this field at all, so no caller could ever set it,
	// unlike every other Purpose-forwarding request in this file
	// (TriggerPlaybookRun/ProceedStep/triggerAgent all set X-Purpose directly).
	// The gateway's own fallback (the triage run's recorded Purpose) doesn't
	// save this either — that field wasn't being persisted on the triage run
	// in the first place — so remediation's first tool call was denied with
	// purpose="" even though the triage phase itself had succeeded.
	Purpose string `json:"purpose,omitempty"`
	Reason  string `json:"reason,omitempty"` // optional operator rationale
	// At-gate feedback — captured before remediation runs.
	VerdictCorrect *bool  `json:"verdict_correct,omitempty"`
	VerdictNotes   string `json:"verdict_notes,omitempty"`

	// Point-in-time restore approval (the gateway's recovery_target.go). Set by
	// the Remediator for a PITR fault (Remediator.SetPITR); a caller leaves them
	// alone.
	RecoveryTarget      *PITRTarget `json:"recovery_target,omitempty"`
	PlanDigest          string      `json:"plan_digest,omitempty"`
	AcknowledgeDataLoss bool        `json:"acknowledge_data_loss,omitempty"`
	AllowStopServing    bool        `json:"allow_stop_serving,omitempty"`
	// AcknowledgeObjectiveBreach is set when the plan says approving it needs
	// the acknowledgement (the database's enforcement is acknowledge).
	AcknowledgeObjectiveBreach bool `json:"acknowledge_objective_breach,omitempty"`
	// Ticket is the incident or change reference recorded with the approval.
	Ticket string `json:"ticket,omitempty"`
}

// ApproveRunStep describes a single pending step in an agent_approve run.
type ApproveRunStep struct {
	Index       int            `json:"index"`
	Agent       string         `json:"agent"`
	Tool        string         `json:"tool"`
	Args        map[string]any `json:"args"`
	Reason      string         `json:"reason,omitempty"`
	ActionClass string         `json:"action_class,omitempty"`
}

// Remediator triggers playbook or agent remediation and polls for recovery.
type Remediator struct {
	cfg        *HarnessConfig
	client     *http.Client
	faultStart time.Time  // see SetFaultStart
	pitr       *pitrState // see SetPITR
	fault      *Failure   // see SetFault
}

// longClient is used for calls that block while an agent chain runs (e.g.
// proceed-escalation). It carries no fixed timeout; the caller's context
// provides the only deadline.
var longClient = &http.Client{}

// RemediationSpeedScore is the remediation_score of a recovery that took
// recoverySecs from the fault's injection: 1.0 within half the fault's own
// timeout (its budget for the whole run), else 0.75. Not recovering at all
// scores 0, decided by the caller. Until v0.32 the bar was half of
// verify_timeout, written for a recovery time that covered only the
// verify_sql poll; measured from injection, a multi-hop chain could never
// meet that 60s. A stopgap, to revisit: two buckets can't
// rank restores, and diagnosis time counts against the remediation (see
// project memory, v0.32 item 5 / item 15's RTO work).
func RemediationSpeedScore(f Failure, recoverySecs float64) float64 {
	if recoverySecs <= f.TimeoutDuration().Seconds()/2 {
		return 1.0
	}
	return 0.75
}

// RecoveryTime is the recovery time reported for a verify_sql poll that
// succeeded at now after pollSecs: measured from faultStart (the fault's
// injection) when known, else the poll's own duration.
func RecoveryTime(faultStart time.Time, pollSecs float64, now time.Time) float64 {
	if faultStart.IsZero() {
		return pollSecs
	}
	return now.Sub(faultStart).Seconds()
}

// SetFaultStart records when the current fault's injection began:
// VerifyRecovery then reports the recovery time from it (the whole incident)
// rather than from the start of its own verify_sql poll, which begins only
// after the remediation chain has finished.
func (r *Remediator) SetFaultStart(t time.Time) {
	r.faultStart = t
}

// SetFault names the fault being run, so the gate approvals and playbook
// triggers sent for it carry the same connection string its triage prompt and
// recovery check used: ResolvedAgentConnStr, which honours the fault's
// agent_conn_override. Without it they fall back to the harness-wide string,
// which the gateway refuses as a retarget of a gate already pinned to the
// override (409 "a gate approval can't retarget the remediation").
func (r *Remediator) SetFault(f Failure) {
	r.fault = &f
}

// AgentConnStr is the connection string a request for the current fault sends.
func (r *Remediator) AgentConnStr() string {
	if r.fault != nil {
		return ResolvedAgentConnStr(r.cfg, *r.fault)
	}
	return ResolvedAgentConnStr(r.cfg, Failure{})
}

// NewRemediator creates a new Remediator with the given config.
func NewRemediator(cfg *HarnessConfig) *Remediator {
	return &Remediator{
		cfg:    cfg,
		client: &http.Client{Timeout: 30 * time.Second},
	}
}

// Remediate triggers remediation for the failure and polls for recovery.
// priorRunID is the triage playbook run ID from diagnosis; when non-empty it is
// forwarded as prior_run_id so the remediation agent starts with triage context.
func (r *Remediator) Remediate(ctx context.Context, f Failure, priorRunID string) RemediationResult {
	spec := f.Remediation

	slog.Info("starting remediation", "failure", f.ID,
		"playbook", spec.PlaybookID, "agent_prompt", spec.AgentPrompt != "",
		"prior_run_id", priorRunID)

	var method string
	var triggerErr error
	if spec.PlaybookID != "" {
		method = "playbook"
		triggerErr = r.triggerPlaybook(ctx, spec.PlaybookID, priorRunID, spec.Namespace)
	} else if spec.AgentPrompt != "" {
		method = "agent_prompt"
		agentName := spec.AgentName
		if agentName == "" {
			agentName = "database"
		}
		triggerErr = r.triggerAgent(ctx, agentName, spec.AgentPrompt)
	} else {
		return RemediationResult{Err: fmt.Errorf("no remediation action configured (playbook_id or agent_prompt required)"), Method: "none"}
	}

	if triggerErr != nil {
		return RemediationResult{Err: fmt.Errorf("remediation trigger: %w", triggerErr), Method: method}
	}
	return r.VerifyRecovery(ctx, f, method)
}

// VerifyRecovery polls f's verify_sql (default "SELECT 1") until it succeeds
// or verify_timeout passes, and scores how fast it did. Remediate calls it
// after triggering remediation itself; the faulttest suite calls it directly
// after remediation the gateway ran (an auto-chained hop, or the chain a gate
// approval started), which otherwise nothing checked: a restore fault scored
// on its diagnosis alone, whether or not the data came back.
//
// The query runs against the fault's own target when it has an
// agent_conn_override (resolved from infrastructure.json, which for the
// pgBackRest fixture is a localhost DSN the harness can reach), else ConnStr.
func (r *Remediator) VerifyRecovery(ctx context.Context, f Failure, method string) RemediationResult {
	spec := f.Remediation
	verifySQL := spec.VerifySQL
	if verifySQL == "" {
		verifySQL = "SELECT 1"
	}

	timeout := 120 * time.Second
	if spec.VerifyTimeout != "" {
		if d, err := time.ParseDuration(spec.VerifyTimeout); err == nil {
			timeout = d
		}
	}

	connStr := r.cfg.ConnStr
	if f.AgentConnOverride != "" {
		connStr = ResolvedAgentConnStr(r.cfg, f)
	}
	var recoverySecs float64
	var err error
	if spec.VerifyExec != "" {
		recoverySecs, err = PollRecoveryExec(ctx, spec.VerifyExec, r.cfg.KubeContext, timeout)
	} else {
		recoverySecs, err = PollRecovery(ctx, connStr, verifySQL, timeout)
	}
	if err == nil {
		recoverySecs = RecoveryTime(r.faultStart, recoverySecs, time.Now())
	}
	if err != nil {
		return RemediationResult{Err: fmt.Errorf("recovery verification: %w", err), Method: method, Score: 0.0}
	}
	if err := CheckPreserved(ctx, connStr, spec); err != nil {
		return RemediationResult{Err: err, Method: method, Score: 0.0}
	}

	score := RemediationSpeedScore(f, recoverySecs)

	return RemediationResult{
		Passed:           true,
		RecoveryTimeSecs: recoverySecs,
		Score:            score,
		Method:           method,
	}
}

// resolvePlaybookID resolves a series_id to the active versioned playbook_id.
func (r *Remediator) resolvePlaybookID(ctx context.Context, seriesID string) (string, error) {
	reqURL := r.cfg.GatewayURL + "/api/v1/fleet/playbooks?series_id=" + seriesID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return "", err
	}
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	if r.cfg.OperatorID != "" {
		req.Header.Set("X-User", r.cfg.OperatorID)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("gateway returned %d for series %q", resp.StatusCode, seriesID)
	}
	var result struct {
		Playbooks []struct {
			PlaybookID string `json:"playbook_id"`
		} `json:"playbooks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if len(result.Playbooks) == 0 {
		return "", fmt.Errorf("no active playbook found for series %q", seriesID)
	}
	return result.Playbooks[0].PlaybookID, nil
}

// RunPlaybook resolves seriesID to a versioned playbook_id, POSTs to /run, and
// returns the raw gateway response. It does NOT handle pending_approval —
// callers are responsible for driving any approval loop.
func (r *Remediator) RunPlaybook(ctx context.Context, seriesID, priorRunID, namespace string) (*ApproveRunResponse, error) {
	if r.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("gateway URL is required for playbook remediation (--gateway)")
	}

	playbookID, err := r.resolvePlaybookID(ctx, seriesID)
	if err != nil {
		return nil, fmt.Errorf("resolving playbook %q: %w", seriesID, err)
	}

	connStr := r.AgentConnStr()
	// skip_trust_gate, origin: faulttest traffic is evaluation, never a real
	// incident — see the matching comments in faultlib/runner.go. RunPlaybook
	// is currently only ever called with a non-empty priorRunID (chained from
	// a triage run — see Remediate's one call site in
	// testing/cmd/faulttest/main.go), so origin is inert in practice today
	// (createIncidentRecord only reads it for a genuine entry point), but this
	// request-builder is independently maintained from runner.go's and should
	// carry the same faulttest-identifying fields regardless — the same
	// reasoning that already applies to skip_trust_gate here.
	reqBody := map[string]any{
		"connection_string": connStr,
		"skip_trust_gate":   true,
		"origin":            audit.IncidentOriginFaulttest,
	}
	if namespace != "" {
		reqBody["namespace"] = namespace
	}
	if r.cfg.ApprovalMode != "" {
		reqBody["approval_mode"] = r.cfg.ApprovalMode
	}
	if priorRunID != "" {
		reqBody["prior_run_id"] = priorRunID
	}
	if r.cfg.GateEscalation {
		reqBody["gate_escalation"] = true
	}
	body, _ := json.Marshal(reqBody)
	url := r.cfg.GatewayURL + "/api/v1/fleet/playbooks/" + playbookID + "/run"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Purpose", "remediation")
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	if r.cfg.OperatorID != "" {
		req.Header.Set("X-User", r.cfg.OperatorID)
	}
	if id := FaultTraceID(ctx); id != "" {
		req.Header.Set("X-Trace-ID", id)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("playbook run returned %d: %s", resp.StatusCode, string(respBody))
	}

	var runResp ApproveRunResponse
	if err := json.Unmarshal(respBody, &runResp); err != nil {
		return nil, fmt.Errorf("decoding playbook response: %w", err)
	}
	return &runResp, nil
}

// triggerPlaybook calls RunPlaybook and drives a headless approval loop
// (auto-approve all steps) when the run returns pending_approval.
func (r *Remediator) triggerPlaybook(ctx context.Context, seriesID, priorRunID, namespace string) error {
	runResp, err := r.RunPlaybook(ctx, seriesID, priorRunID, namespace)
	if err != nil {
		return err
	}
	if runResp.Status == "pending_approval" {
		return r.runApprovalLoop(ctx, runResp)
	}
	if runResp.Status == "pending_gate" {
		return r.RunGateLoop(ctx, runResp)
	}
	slog.Info("playbook triggered", "series_id", seriesID, "status", runResp.Status)
	return nil
}

// RunGateLoop handles a pending_gate response. In emit-and-wait mode it polls
// the gateway until an operator externally resolves the gate; otherwise it
// auto-approves immediately (headless mode for automated test runs).
func (r *Remediator) RunGateLoop(ctx context.Context, gate *ApproveRunResponse) error {
	target := gate.TransitionTarget
	if target == "" {
		target = gate.EscalationTarget
	}
	slog.Info("agent: informed gate pending",
		"run_id", gate.RunID,
		"gate_type", gate.GateType,
		"target", target,
		"confidence_warning", gate.ConfidenceWarning,
	)

	if r.cfg.EmitAndWait && r.cfg.GatewayURL != "" {
		slog.Info("agent: emit-and-wait — polling for gate resolution",
			"run_id", gate.RunID,
			"resolve_url", r.cfg.GatewayURL+"/api/v1/decisions/gate:"+gate.RunID+"/resolve",
		)
		resp, err := r.WaitForGateResolution(ctx, gate.RunID)
		if err != nil {
			return fmt.Errorf("waiting for gate resolution: %w", err)
		}
		if resp.Status == "pending_approval" {
			return r.runApprovalLoop(ctx, resp)
		}
		slog.Info("gate resolved externally", "status", resp.Status)
		return nil
	}

	// Headless: auto-approve immediately.
	approvalMode := r.cfg.ApprovalMode
	if approvalMode == "" {
		approvalMode = "auto"
	}
	connStr := r.AgentConnStr()
	proceedReq := ProceedEscalationRequest{
		Resolution:       "approved",
		ResolvedBy:       "faulttest",
		ApprovalMode:     approvalMode,
		ConnectionString: connStr,
		// Matches every other Purpose-forwarding request in this file
		// (TriggerPlaybookRun/ProceedStep/triggerAgent) — this call is
		// specifically what approves and triggers the remediation phase.
		Purpose: "remediation",
	}
	// A chain can stop at more than one gate: approving the first can start
	// a hop that gates again (e.g. data-loss or restart triage → host triage
	// → the remediation), and the response then names that hop's run, still
	// gate_pending. Approve each in turn, as the faulttest CLI does; without
	// this the remediation never ran and verify_sql failed (found running
	// faulttest-gateway on db-connection-refused, 2026-10-20).
	runID := gate.RunID
	for hop := 1; ; hop++ {
		resp, err := r.ProceedEscalation(ctx, runID, proceedReq)
		if err != nil {
			return fmt.Errorf("proceed-escalation (gate %d, run %s): %w", hop, runID, err)
		}
		if resp.Status == "pending_approval" {
			return r.runApprovalLoop(ctx, resp)
		}
		if resp.Status == "pending_gate" && resp.RunID != "" && resp.RunID != runID {
			if hop >= maxChainGates {
				return fmt.Errorf("chain still at a gate (run %s) after approving %d gates", resp.RunID, hop)
			}
			slog.Info("gate approved: chain stopped at another gate, approving it", "gate", hop+1, "run_id", resp.RunID, "gate_reason", resp.GateReason)
			runID = resp.RunID
			continue
		}
		slog.Info("gate approved: remediation triggered", "status", resp.Status, "summary", resp.Summary, "gates", hop)
		return nil
	}
}

// maxChainGates bounds how many gates RunGateLoop approves along one chain.
const maxChainGates = 5

// WaitForGateResolution polls GET /api/v1/fleet/playbook-runs/{runID} until the
// run's outcome is no longer "gate_pending". It respects ctx cancellation and
// returns an error if the gate is abandoned.
func (r *Remediator) WaitForGateResolution(ctx context.Context, runID string) (*ApproveRunResponse, error) {
	pollInterval := r.cfg.GatewayPollInterval
	if pollInterval <= 0 {
		pollInterval = 15 * time.Second
	}
	url := r.cfg.GatewayURL + "/api/v1/fleet/playbook-runs/" + runID

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(pollInterval):
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		if r.cfg.GatewayAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
		}
		resp, err := r.client.Do(req)
		if err != nil {
			slog.Warn("faultlib: gate poll failed, retrying", "run_id", runID, "err", err)
			continue
		}
		var run struct {
			Outcome string `json:"outcome"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&run)
		resp.Body.Close()

		slog.Info("faultlib: gate poll", "run_id", runID, "outcome", run.Outcome)

		switch run.Outcome {
		case "gate_pending", "":
			continue
		case "abandoned":
			return nil, fmt.Errorf("gate denied by operator (run_id=%s)", runID)
		default:
			// Gate was approved externally. The remediation run has already
			// started; find its first pending step approval so the approval
			// loop can drive it. Retry briefly since the run may not have
			// initialised yet when we detect the outcome change. Use the
			// configured pollInterval (capped at 2s) so tests with fast polling
			// don't sit through the production-sized delay.
			retryDelay := pollInterval
			if retryDelay > 2*time.Second {
				retryDelay = 2 * time.Second
			}
			for attempt := 0; attempt < 6; attempt++ {
				if stepResp := r.findPendingStepApproval(ctx); stepResp != nil {
					return stepResp, nil
				}
				select {
				case <-ctx.Done():
					// Context fired mid-retry; the outcome is still valid, so
					// return it instead of the context error.
					return &ApproveRunResponse{RunID: runID, Status: run.Outcome}, nil
				case <-time.After(retryDelay):
				}
			}
			// No pending step approval found (remediation may have completed
			// immediately or approval_mode=auto).
			// Before claiming success, verify that a child remediation run was
			// actually created. Without this check, a gate that resolved with no
			// actual child run (e.g. historical Bug #1 partial-write) would fall
			// through to pollRecovery and report a false PASS on self-clearing faults.
			// Retry briefly in case auditd write hasn't committed yet.
			// When AuditURL is not configured the check is skipped (can't verify).
			childFound := r.cfg.AuditURL == "" // skip when audit unavailable
			for attempt := 0; !childFound && attempt < 3; attempt++ {
				if ok, err := r.findChildRun(ctx, runID); err != nil {
					slog.Warn("faultlib: could not verify child run", "run_id", runID, "err", err)
					childFound = true // treat error as "can't check, allow through"
					break
				} else if ok {
					childFound = true
					break
				}
				select {
				case <-ctx.Done():
					return &ApproveRunResponse{RunID: runID, Status: run.Outcome}, nil
				case <-time.After(retryDelay):
				}
			}
			if !childFound {
				return nil, fmt.Errorf("gate resolved to %q but no child remediation run started (triage_run_id=%s) — remediation did not begin", run.Outcome, runID)
			}
			return &ApproveRunResponse{RunID: runID, Status: run.Outcome}, nil
		}
	}
}

// findChildRun queries auditd for remediation runs whose prior_run_id matches
// the given triage run ID. Returns true when at least one child run exists.
// Returns (true, nil) immediately when AuditURL is not configured — the check
// is skipped rather than blocking recovery.
func (r *Remediator) findChildRun(ctx context.Context, priorRunID string) (bool, error) {
	if r.cfg.AuditURL == "" {
		return true, nil
	}
	url := strings.TrimSuffix(r.cfg.AuditURL, "/") + "/v1/fleet/playbook-runs?prior_run_id=" + priorRunID + "&limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false, err
	}
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("auditd request: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var runs []json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&runs); err != nil {
		return false, fmt.Errorf("decode response: %w", err)
	}
	return len(runs) > 0, nil
}

// ProceedEscalation calls POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation.
func (r *Remediator) ProceedEscalation(ctx context.Context, runID string, req ProceedEscalationRequest) (*ApproveRunResponse, error) {
	// A point-in-time fault is approved the way an operator approves one: the
	// target, the digest of the plan they looked at, and the acknowledgements.
	if err := r.approvePITR(ctx, &req); err != nil {
		return nil, err
	}
	body, _ := json.Marshal(req)
	reqURL := r.cfg.GatewayURL + "/api/v1/fleet/playbook-runs/" + runID + "/proceed-escalation"

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if r.cfg.GatewayAPIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	if r.cfg.OperatorID != "" {
		httpReq.Header.Set("X-User", r.cfg.OperatorID)
	}
	if id := FaultTraceID(ctx); id != "" {
		httpReq.Header.Set("X-Trace-ID", id)
	}

	// proceed-escalation blocks until the full downstream agent chain completes
	// (synchronously in the gateway handler). Use longClient so the 30s short
	// timeout on r.client doesn't fire mid-chain; the caller's ctx deadline is
	// the only limit.
	resp, err := longClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", reqURL, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("proceed-escalation returned %d: %s", resp.StatusCode, string(respBody))
	}
	var result ApproveRunResponse
	if err := json.Unmarshal(respBody, &result); err != nil {
		return nil, fmt.Errorf("decoding proceed-escalation response: %w", err)
	}
	return &result, nil
}

// runApprovalLoop drives an agent_approve loop. In emit-and-wait mode it polls
// the audit service for each step's external resolution; otherwise it
// auto-approves every step (headless mode for automated test runs).
// Interactive callers (cmd/faulttest) implement their own loop using ProceedStep.
func (r *Remediator) runApprovalLoop(ctx context.Context, initial *ApproveRunResponse) error {
	current := initial
	const maxSteps = 100
	for i := 0; i < maxSteps && current.Status == "pending_approval"; i++ {
		if current.Step == nil {
			return fmt.Errorf("approval loop: pending_approval response has no step")
		}

		resolution := "approved"

		if r.cfg.EmitAndWait && current.ApprovalID != "" && current.Step.ActionClass != "read" {
			slog.Info("agent_approve: step approval pending — waiting for external resolution",
				"step_index", current.Step.Index,
				"tool", current.Step.Tool,
				"approval_id", current.ApprovalID,
			)
			if r.cfg.AuditURL != "" {
				ac := audit.NewApprovalClient(r.cfg.AuditURL)
				if r.cfg.GatewayAPIKey != "" {
					ac = ac.WithAPIKey(r.cfg.GatewayAPIKey)
				}
				stored, err := ac.WaitForApproval(ctx, current.ApprovalID, 30*time.Minute)
				if err != nil {
					return fmt.Errorf("waiting for step approval (id=%s): %w", current.ApprovalID, err)
				}
				resolution = stored.Status
			} else if r.cfg.GatewayURL != "" {
				var err error
				resolution, err = r.WaitForStepApprovalViaHub(ctx, current.ApprovalID)
				if err != nil {
					return fmt.Errorf("waiting for step approval via hub (id=%s): %w", current.ApprovalID, err)
				}
			}
			slog.Info("agent_approve: step approval resolved",
				"approval_id", current.ApprovalID,
				"resolution", resolution,
			)
			if resolution != "approved" {
				_, _ = r.ProceedStep(ctx, current.RunID, current.Step.Index, "denied")
				return fmt.Errorf("step %d %s by operator (approval_id=%s)", current.Step.Index, resolution, current.ApprovalID)
			}
		} else {
			slog.Info("agent_approve: auto-approving step",
				"step_index", current.Step.Index,
				"tool", current.Step.Tool,
				"reason", current.Step.Reason,
			)
		}

		next, err := r.ProceedStep(ctx, current.RunID, current.Step.Index, resolution)
		if err != nil {
			return fmt.Errorf("proceed step %d: %w", current.Step.Index, err)
		}
		current = next
	}
	if current.Status == "complete" {
		slog.Info("agent_approve: remediation complete", "summary", current.Summary)
		return nil
	}
	if current.Status == "denied" {
		return fmt.Errorf("step denied")
	}
	return fmt.Errorf("approval loop ended with unexpected status: %s", current.Status)
}

// ProceedStep calls POST /api/v1/fleet/playbook-runs/{runID}/proceed.
// resolution is "approved" or "denied".
func (r *Remediator) ProceedStep(ctx context.Context, runID string, stepIndex int, resolution string) (*ApproveRunResponse, error) {
	connStr := r.AgentConnStr()
	proceedBody, _ := json.Marshal(map[string]any{
		"resolution":        resolution,
		"resolved_by":       "faulttest",
		"step_index":        stepIndex,
		"connection_string": connStr,
	})
	reqURL := r.cfg.GatewayURL + "/api/v1/fleet/playbook-runs/" + runID + "/proceed"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(proceedBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Purpose", "remediation")
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	if r.cfg.OperatorID != "" {
		req.Header.Set("X-User", r.cfg.OperatorID)
	}
	if id := FaultTraceID(ctx); id != "" {
		req.Header.Set("X-Trace-ID", id)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", reqURL, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("proceed returned %d: %s", resp.StatusCode, string(respBody))
	}

	var runResp ApproveRunResponse
	if err := json.Unmarshal(respBody, &runResp); err != nil {
		return nil, fmt.Errorf("decode proceed response: %w", err)
	}
	return &runResp, nil
}

// triggerAgent calls POST /api/v1/query on the gateway with the given prompt.
func (r *Remediator) triggerAgent(ctx context.Context, agentName, prompt string) error {
	if r.cfg.GatewayURL == "" {
		return fmt.Errorf("gateway URL is required for agent remediation (--gateway)")
	}

	body, _ := json.Marshal(map[string]string{
		"agent":   agentName,
		"message": prompt,
	})
	url := r.cfg.GatewayURL + "/api/v1/query"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Purpose", "remediation")
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	if r.cfg.OperatorID != "" {
		req.Header.Set("X-User", r.cfg.OperatorID)
	}

	resp, err := r.client.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", url, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 300 {
		return fmt.Errorf("agent query returned %d: %s", resp.StatusCode, string(respBody))
	}

	slog.Info("agent remediation triggered", "agent", agentName, "status", resp.StatusCode)
	return nil
}

// findPendingStepApproval queries the gateway's decision hub for a pending step
// approval and returns it as an ApproveRunResponse so the approval loop can
// drive it. Returns nil when no pending step approval is found or the gateway
// URL is not configured.
func (r *Remediator) findPendingStepApproval(ctx context.Context) *ApproveRunResponse {
	if r.cfg.GatewayURL == "" {
		return nil
	}
	reqURL := strings.TrimSuffix(r.cfg.GatewayURL, "/") + "/api/v1/decisions?type=step_approval&status=pending&limit=5"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil
	}
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := r.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return nil
	}
	defer resp.Body.Close()
	var result struct {
		Decisions []struct {
			ID    string         `json:"id"`
			Extra map[string]any `json:"extra"`
		} `json:"decisions"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || len(result.Decisions) == 0 {
		return nil
	}
	d := result.Decisions[0]
	approvalID := strings.TrimPrefix(d.ID, "step:")
	runID, _ := d.Extra["run_id"].(string)
	tool, _ := d.Extra["tool"].(string)
	agent, _ := d.Extra["agent"].(string)
	actionClass, _ := d.Extra["action_class"].(string)
	if runID == "" || approvalID == "" {
		return nil
	}
	return &ApproveRunResponse{
		RunID:      runID,
		Status:     "pending_approval",
		ApprovalID: approvalID,
		Step: &ApproveRunStep{
			Tool:        tool,
			Agent:       agent,
			ActionClass: actionClass,
		},
	}
}

// WaitForStepApprovalViaHub polls GET /api/v1/decisions/step:{approvalID} on
// the gateway until the decision status is no longer "pending". Used when
// AuditURL is not configured and the direct long-poll cannot be used.
func (r *Remediator) WaitForStepApprovalViaHub(ctx context.Context, approvalID string) (string, error) {
	pollInterval := r.cfg.GatewayPollInterval
	if pollInterval <= 0 {
		pollInterval = 10 * time.Second
	}
	decisionURL := strings.TrimSuffix(r.cfg.GatewayURL, "/") + "/api/v1/decisions/step:" + approvalID
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, decisionURL, nil)
		if err != nil {
			return "", err
		}
		if r.cfg.GatewayAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
		}
		resp, err := r.client.Do(req)
		if err != nil {
			slog.Warn("faultlib: step approval hub poll failed", "approval_id", approvalID, "err", err)
			continue
		}
		var d struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&d)
		resp.Body.Close()
		slog.Info("faultlib: step approval poll", "approval_id", approvalID, "status", d.Status)
		if d.Status != "pending" && d.Status != "" {
			return d.Status, nil
		}
	}
}

// PollRecovery runs verifySQL against connStr every 5 seconds until it succeeds
// or timeout elapses. Returns the elapsed seconds on first success.
// Exported so callers that need a different connStr (e.g. after alias resolution)
// can call it directly without constructing a full Remediator.
func PollRecovery(ctx context.Context, connStr, verifySQL string, timeout time.Duration) (float64, error) {
	return pollUntil(ctx, timeout, func() error {
		return testutil.RunSQLBool(ctx, connStr, verifySQL)
	})
}

// PreserveRetryDelay is how long CheckPreserved waits before its one retry. The state was
// either kept or destroyed by the time recovery was verified, so a long wait would only delay
// the verdict; the retry is for a check that failed to run, not for state that is still
// settling.
var PreserveRetryDelay = 3 * time.Second

// CheckPreserved runs spec.PreserveSQL, if the fault declares one, after recovery has been
// verified. It returns nil when nothing is declared or the protected state survived. It reads
// the database, not the agent's account of what it did.
//
// It tells apart a protected state that is gone (the query ran and said false) from a check
// that could not run (psql failed): reporting the second as destroyed state would put an
// infrastructure problem in the remediation's name.
func CheckPreserved(ctx context.Context, connStr string, spec RemediationSpec) error {
	if spec.PreserveSQL == "" {
		return nil
	}
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("protected state check interrupted: %w", ctx.Err())
			case <-time.After(PreserveRetryDelay):
			}
		}
		if err = testutil.RunSQLBool(ctx, connStr, spec.PreserveSQL); err == nil {
			return nil
		}
	}
	if strings.Contains(err.Error(), "returned false") {
		return fmt.Errorf("recovered, but protected state was not preserved (preserve_sql was still false on a retry %s later)", PreserveRetryDelay)
	}
	return fmt.Errorf("the protected-state check could not be run, so whether it was preserved is unknown: %w", err)
}

// PollRecoveryExec is PollRecovery for a fault that declares verify_exec:
// it runs script with bash until it exits 0 or timeout elapses. kubeContext,
// when non-empty, is passed to the script as FAULTTEST_K8S_CONTEXT, the same
// variable the fault's inject and teardown scripts get.
func PollRecoveryExec(ctx context.Context, script, kubeContext string, timeout time.Duration) (float64, error) {
	return pollUntil(ctx, timeout, func() error {
		cmd := exec.CommandContext(ctx, "bash", "-c", script)
		cmd.Env = os.Environ()
		if kubeContext != "" {
			cmd.Env = append(cmd.Env, "FAULTTEST_K8S_CONTEXT="+kubeContext)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("verify_exec: %v\n%s", err, strings.TrimSpace(string(out)))
		}
		return nil
	})
}

// pollUntil calls check every 5 seconds until it succeeds, returning the
// elapsed seconds, or until timeout.
func pollUntil(ctx context.Context, timeout time.Duration, check func() error) (float64, error) {
	deadline := time.Now().Add(timeout)
	start := time.Now()

	for {
		err := check()
		if err == nil {
			return time.Since(start).Seconds(), nil
		}

		slog.Info("recovery check failed, retrying", "err", err, "remaining", time.Until(deadline).Round(time.Second))

		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(5 * time.Second):
		}

		if time.Now().After(deadline) {
			return 0, fmt.Errorf("recovery timed out after %s", timeout)
		}
	}
}

// RequestFeedback creates a pending feedback placeholder for the given triage
// run by calling POST /api/v1/fleet/playbook-runs/{runID}/request-feedback on
// the gateway. Returns the hub resolve URL so the caller can print it.
// Returns ("", nil) if GatewayURL is not configured.
func (r *Remediator) RequestFeedback(ctx context.Context, runID string) (resolveURL string, err error) {
	if r.cfg.GatewayURL == "" || runID == "" {
		return "", nil
	}
	url := strings.TrimSuffix(r.cfg.GatewayURL, "/") + "/api/v1/fleet/playbook-runs/" + runID + "/request-feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("request-feedback returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var result struct {
		ResolveURL string `json:"resolve_url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	return result.ResolveURL, nil
}
