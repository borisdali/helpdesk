package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"helpdesk/internal/audit"
	"helpdesk/internal/infra"
	"helpdesk/testing/faultlib"
	"helpdesk/testing/testutil"
)

// errGateDenied is returned by runGateLoop when the operator explicitly denies
// remediation at the gate. HandlePendingGate treats it as a clean skip — not
// an error — and omits verify_sql polling.
var errGateDenied = errors.New("operator denied remediation at gate")

// RemediationResult holds the outcome of a remediation attempt.
type RemediationResult struct {
	Passed           bool
	RecoveryTimeSecs float64
	Err              error
	Score            float64
	Method           string
	// RunID is the remediation playbook run_id (plr_*). Empty when unavailable
	// (e.g. agent_prompt remediation, or auditd not configured).
	RunID string
	// Playbook/Outcome are that run's series and outcome, when known.
	Playbook, Outcome string
}

// Remediator wraps faultlib.Remediator, adding interactive approval prompts
// and infrastructure alias resolution for the CLI context.
type Remediator struct {
	inner *faultlib.Remediator
	cfg   *HarnessConfig
	// faultStart is when this fault's injection began (SetFaultStart); the
	// recovery time is measured from it.
	faultStart time.Time
}

// SetFaultStart records when the current fault's injection began, so the
// recovery time covers the whole incident (diagnosis, gates, remediation)
// rather than only the final verify_sql poll. Measured from the poll alone it
// read 0.1s after a 140s restore chain: the poll starts once the chain has
// already finished.
func (r *Remediator) SetFaultStart(t time.Time) {
	r.faultStart = t
	r.inner.SetFaultStart(t)
}

// SetFault names the current fault so gate approvals use its resolved agent
// connection string; see faultlib.Remediator.SetFault.
func (r *Remediator) SetFault(f Failure) {
	r.inner.SetFault(f)
}

// SetPITR gives the current fault's recovery target (from its inject output) to
// the Remediator that approves its gate; see faultlib.Remediator.SetPITR.
func (r *Remediator) SetPITR(f Failure, injectOutput string) error {
	return r.inner.SetPITR(f, injectOutput)
}

// NewRemediator creates a Remediator backed by cfg.
func NewRemediator(cfg *HarnessConfig) *Remediator {
	return &Remediator{
		inner: faultlib.NewRemediator(toLFConfig(cfg)),
		cfg:   cfg,
	}
}

// HandlePendingGate handles a pending_gate response from the triage playbook.
// It runs the gate loop (interactive TTY or emit-and-wait), after which the
// gateway's proceed-escalation has already started the remediation playbook.
// Recovery is polled independently until the fault clears.
func (r *Remediator) HandlePendingGate(ctx context.Context, f Failure, resp testutil.AgentResponse) RemediationResult {
	gate := faultlib.ApproveRunResponse{
		RunID:                 resp.RunID,
		Status:                resp.Status,
		TransitionTarget:      resp.TransitionTarget,
		EscalationTarget:      resp.EscalationTarget,
		EscalationFindings:    resp.EscalationFindings,
		ConfidenceWarning:     resp.ConfidenceWarning,
		SuggestedApprovalMode: resp.SuggestedMode,
		RemediationPreview:    resp.RemediationPreview,
		DiagnosticReport:      resp.DiagnosticReport,
		GateReason:            resp.GateReason,
		EvidenceWarnings:      resp.EvidenceWarnings,
	}
	slog.Info("gate pending: operator review required",
		"failure", f.ID,
		"run_id", gate.RunID,
		"escalation_target", gate.EscalationTarget,
	)
	if err := r.runGateLoop(ctx, gate); err != nil {
		if errors.Is(err, errGateDenied) {
			fmt.Println("  Remediation skipped (denied).")
			return RemediationResult{Passed: false, Method: "playbook"}
		}
		return RemediationResult{Err: fmt.Errorf("gate: %w", err), Method: "playbook"}
	}

	// Wait for the escalation chain (e.g. inspect → restart action) to complete
	// before polling recovery. The chain runs asynchronously after gate approval,
	// so without waiting here pollRecovery would start while the container is still
	// down. waitForChildRunComplete waits for the immediate child run, which gives
	// downstream transitions (e.g. pbs_sysadmin_host_triage → pbs_db_restart_action)
	// time to run and restart the service before we check connectivity.
	remRunID := r.waitForChildRunComplete(ctx, gate.RunID, 5*time.Minute)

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
	recoverySecs, err := r.pollRecovery(ctx, verifySQL, spec.VerifyExec, timeout)
	if err != nil {
		return RemediationResult{Err: fmt.Errorf("recovery verification: %w", err), Method: "playbook"}
	}
	if err := r.checkPreserved(ctx, spec); err != nil {
		return RemediationResult{Err: err, Method: "playbook", Score: 0.0, RunID: remRunID}
	}
	score := faultlib.RemediationSpeedScore(f, recoverySecs)
	if feedbackIsAutomatic(r.cfg.ApprovalMode) {
		// Under --approval-mode force nobody is at the keyboard: main submits the
		// triage verdict itself (tagged auto_judge), so there is no feedback to
		// wait for or to ask for. Waiting here held every gated run for the
		// 10-minute timeout and left the next run of a loop idle.
	} else if r.cfg.EmitAndWait {
		if resolveURL, err := r.inner.RequestFeedback(ctx, gate.RunID); err != nil {
			slog.Warn("faulttest: failed to request feedback via hub", "run_id", gate.RunID, "err", err)
		} else if resolveURL != "" {
			// If the gateway returned a relative path (HELPDESK_BASE_URL not set),
			// prefix with the gateway URL so the operator has a curl-able address.
			if strings.HasPrefix(resolveURL, "/") && r.cfg.GatewayURL != "" {
				resolveURL = strings.TrimSuffix(r.cfg.GatewayURL, "/") + resolveURL
			}
			fmt.Printf("\n  Feedback pending — resolve at:\n")
			fmt.Printf("  POST %s\n", resolveURL)
			fmt.Printf("  Body fields:\n")
			fmt.Printf("    resolution  : \"approved\" (diagnosis correct) | \"denied\" (diagnosis wrong)\n")
			fmt.Printf("    resolved_by : your email or user ID\n")
			fmt.Printf("    reason      : actual root cause (required when resolution=\"denied\")\n\n")
			r.waitForFeedback(ctx, gate.RunID)
		}
	} else {
		r.submitFeedback(ctx, gate.RunID, remRunID, gate.DiagnosticReport)
	}
	remSeries, remOutcome := r.fetchRunSeriesOutcome(ctx, remRunID)
	return RemediationResult{
		Passed:           true,
		RecoveryTimeSecs: recoverySecs,
		Score:            score,
		Method:           "playbook",
		RunID:            remRunID,
		Playbook:         remSeries,
		Outcome:          remOutcome,
	}
}

// feedbackIsAutomatic reports whether a run's feedback is submitted by the harness
// itself instead of asked of an operator: --approval-mode force is the unattended
// mode, and main posts the triage verdict (auto_judge) after the run.
func feedbackIsAutomatic(approvalMode string) bool {
	return approvalMode == "force"
}

// fixtureCheckRunner asks a fault that declares preserve_sql whether the thing
// it protects exists before the agent is asked anything. A check that is false
// before anyone acts fails every run for a reason that has nothing to do with
// the agent, the mirror of a recovery check that is true before anyone acts, so
// the run is reported as an invalid fixture rather than as an agent failure.
type fixtureCheckRunner struct {
	faultlib.FaultRunner
	check func(ctx context.Context, f Failure) error
}

func (r fixtureCheckRunner) Run(ctx context.Context, f Failure) testutil.AgentResponse {
	if err := r.check(ctx, f); err != nil {
		return testutil.AgentResponse{Error: fmt.Errorf("fixture invalid: %w", err)}
	}
	return r.FaultRunner.Run(ctx, f)
}

// fixtureCheckTimeout bounds the wait for the protected state to appear after
// injection: the session is started in the background, so it can lag a moment.
var fixtureCheckTimeout = 15 * time.Second

// checkFixture verifies, right after injection and before the agent runs, that
// the state a fault's preserve_sql protects is there. It applies only to a fault
// that declares preserve_sql.
func (r *Remediator) checkFixture(ctx context.Context, f Failure) error {
	if f.Remediation.PreserveSQL == "" {
		return nil
	}
	if _, err := faultlib.PollRecovery(ctx, r.resolvedConnStr(), f.Remediation.PreserveSQL, fixtureCheckTimeout); err != nil {
		return fmt.Errorf("the protected state is absent right after injection, before the agent acted (preserve_sql is false), so no result from this run would mean anything")
	}
	return nil
}

// chainStateTimeout bounds the recovery poll after an auto-chained run, which
// has already finished by the time the check is made.
var chainStateTimeout = 30 * time.Second

// checkChainState checks the database after the gateway has auto-chained a
// whole run (--repeat with --approval-mode force), where this harness never
// runs its own remediation phase. It applies only to a fault that declares
// preserve_sql: the fix must have worked (verify_sql) and the protected state
// must have survived it. nil means the check passed or does not apply.
func (r *Remediator) checkChainState(ctx context.Context, f Failure) error {
	spec := f.Remediation
	if spec.PreserveSQL == "" {
		return nil
	}
	verifySQL := spec.VerifySQL
	if verifySQL == "" {
		verifySQL = "SELECT 1"
	}
	if _, err := r.pollRecovery(ctx, verifySQL, spec.VerifyExec, chainStateTimeout); err != nil {
		return fmt.Errorf("recovery verification: %w", err)
	}
	return r.checkPreserved(ctx, spec)
}

// applyStateCheckToHop checks the end state of a run whose chain the gateway ran to the end,
// and when it does not hold fails the remediation hop that run added to acc. hopsBefore is
// len(acc[series]) taken before the run's hops were accumulated, so that only this run's hop
// can be failed. It returns the line to print, or "" when there is nothing to say: the fault
// declares no preserve_sql, or the state holds.
func (r *Remediator) applyStateCheckToHop(ctx context.Context, f Failure, acc map[string][]EvalResult, hopsBefore int) string {
	if f.Remediation.PreserveSQL == "" {
		return ""
	}
	stateErr := r.checkChainState(ctx, f)
	if stateErr == nil {
		return ""
	}
	series := f.Remediation.PlaybookID
	if failNewHop(acc, series, hopsBefore) {
		return fmt.Sprintf("  ⚠  STATE CHECK: %v — remediation hop %s counted as failed", stateErr, series)
	}
	return fmt.Sprintf("  ⚠  STATE CHECK: %v — but this run's chain never reached %s, so no hop to fail", stateErr, series)
}

// checkPreserved runs the fault's preserve_sql once recovery has been verified
// (see faultlib.CheckPreserved).
func (r *Remediator) checkPreserved(ctx context.Context, spec faultlib.RemediationSpec) error {
	return faultlib.CheckPreserved(ctx, r.resolvedConnStr(), spec)
}

// Remediate triggers remediation for the failure and polls for recovery.
func (r *Remediator) Remediate(ctx context.Context, f Failure, priorRunID string) RemediationResult {
	spec := f.Remediation

	slog.Info("starting remediation", "failure", f.ID,
		"playbook", spec.PlaybookID, "agent_prompt", spec.AgentPrompt != "",
		"prior_run_id", priorRunID)

	var method string
	var remRunID string
	var triggerErr error
	if spec.PlaybookID != "" {
		method = "playbook"
		remRunID, triggerErr = r.triggerPlaybook(ctx, spec.PlaybookID, priorRunID, spec.Namespace)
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

	recoverySecs, err := r.pollRecovery(ctx, verifySQL, spec.VerifyExec, timeout)
	if err != nil {
		return RemediationResult{Err: fmt.Errorf("recovery verification: %w", err), Method: method, Score: 0.0}
	}

	if err := r.checkPreserved(ctx, spec); err != nil {
		return RemediationResult{Err: err, Method: method, Score: 0.0, RunID: remRunID}
	}

	score := faultlib.RemediationSpeedScore(f, recoverySecs)
	return RemediationResult{
		Passed:           true,
		RecoveryTimeSecs: recoverySecs,
		Score:            score,
		Method:           method,
		RunID:            remRunID,
	}
}

// triggerPlaybook calls RunPlaybook via faultlib and drives an interactive
// approval loop when the run returns pending_approval. Returns the remediation
// run_id so the caller can fetch steps for the remediation judge.
// remedTraceSuffix is added to a fault's trace ID for the remediation hop's own
// trace. Whatever the remediation agent files under its request trace (the
// recovery_decision execution stage, its tool calls) is under this ID, not the
// fault's.
const remedTraceSuffix = "-remed"

func (r *Remediator) triggerPlaybook(ctx context.Context, seriesID, priorRunID, namespace string) (string, error) {
	// Give the remediation run a distinct faulttest-* trace so it stays
	// recognisable as injected (not a real tr_* incident) while remaining a
	// separate journey from the triage trace (WHY vs WHAT).
	if id, _ := ctx.Value(ctxKeyFaultTraceID{}).(string); id != "" {
		ctx = faultlib.WithFaultTraceID(ctx, id+remedTraceSuffix)
	}
	runResp, err := r.inner.RunPlaybook(ctx, seriesID, priorRunID, namespace)
	if err != nil {
		return "", err
	}

	for _, w := range runResp.Warnings {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w)
	}

	if runResp.Status == "pending_approval" {
		return runResp.RunID, r.runApprovalLoop(ctx, *runResp)
	}

	if runResp.Status == "pending_gate" {
		return runResp.RunID, r.runGateLoop(ctx, *runResp)
	}

	slog.Info("playbook triggered", "series_id", seriesID, "status", runResp.Status)
	return runResp.RunID, nil
}

// findChildRunID queries auditd (or the gateway when auditd URL is absent) for
// the run that was started by a proceed-escalation call on the given triage run.
// Returns "" when the run cannot be found.
func (r *Remediator) findChildRunID(ctx context.Context, priorRunID string) string {
	if priorRunID == "" {
		return ""
	}
	// Prefer auditd for direct access; fall back to gateway proxy which forwards
	// the full query string (including ?prior_run_id=) to auditd.
	base := r.cfg.AuditURL
	path := "/v1/fleet/playbook-runs"
	if base == "" {
		if r.cfg.GatewayURL == "" {
			return ""
		}
		base = r.cfg.GatewayURL
		path = "/api/v1/fleet/playbook-runs"
	}
	url := strings.TrimSuffix(base, "/") + path + "?prior_run_id=" + priorRunID + "&limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return ""
	}
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return ""
	}
	defer resp.Body.Close()
	var result struct {
		Runs []struct {
			RunID string `json:"run_id"`
		} `json:"runs"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil || len(result.Runs) == 0 {
		return ""
	}
	return result.Runs[0].RunID
}

// fetchRunOutcome fetches the current outcome of a playbook run from auditd (or
// the gateway when auditd URL is absent). Returns "" if the run is still active
// or cannot be fetched.
func (r *Remediator) fetchRunOutcome(ctx context.Context, runID string) string {
	_, outcome := r.fetchRunSeriesOutcome(ctx, runID)
	return outcome
}

// fetchRunSeriesOutcome is fetchRunOutcome plus the run's playbook series.
func (r *Remediator) fetchRunSeriesOutcome(ctx context.Context, runID string) (seriesID, outcome string) {
	if runID == "" {
		return "", ""
	}
	base := r.cfg.AuditURL
	path := "/v1/fleet/playbook-runs/" + runID
	if base == "" {
		if r.cfg.GatewayURL == "" {
			return "", ""
		}
		base = r.cfg.GatewayURL
		path = "/api/v1/fleet/playbook-runs/" + runID
	}
	url := strings.TrimSuffix(base, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", ""
	}
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		if resp != nil {
			resp.Body.Close()
		}
		return "", ""
	}
	defer resp.Body.Close()
	var result struct {
		SeriesID    string    `json:"series_id"`
		Outcome     string    `json:"outcome"`
		CompletedAt time.Time `json:"completed_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", ""
	}
	// A run is recorded as "unknown" when it starts, and the gateway writes
	// the real outcome from a goroutine after the hop's response has already
	// returned. Without completed_at, that placeholder reads as terminal.
	// Found live 2026-10-17 (db-pgdata-corrupted-vm, plr_c1901d11): the
	// health-triage hop was read as "complete, outcome=unknown" 0.1s before
	// its gate_pending landed, so its gate was never approved and the restore
	// never ran. "unknown" with completed_at set is still a real, final outcome.
	if result.Outcome == audit.OutcomeUnknown && result.CompletedAt.IsZero() {
		return result.SeriesID, ""
	}
	return result.SeriesID, result.Outcome
}

// waitForChildRunComplete waits for the escalation chain triggered by parentRunID
// to finish. It first polls findChildRunID until the child run appears (the gateway
// starts it asynchronously after gate approval), then polls fetchRunOutcome until
// the run reaches a terminal state. When the immediate child transitions to another
// run (outcome="transitioned"), it follows the chain recursively so that the caller
// doesn't start pollRecovery until the full chain (e.g. inspect → restart_action)
// has completed. Returns the deepest child run ID reached (may be "" on timeout).
// Requires either AuditURL or GatewayURL to be set; returns "" without either.
func (r *Remediator) waitForChildRunComplete(ctx context.Context, parentRunID string, timeout time.Duration) string {
	if r.cfg.AuditURL == "" && r.cfg.GatewayURL == "" {
		return ""
	}
	deadline := time.Now().Add(timeout)

	// Phase 1: wait for the child run to appear (gateway starts it async after gate approval).
	var childRunID string
	for time.Now().Before(deadline) {
		childRunID = r.findChildRunID(ctx, parentRunID)
		if childRunID != "" {
			break
		}
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(3 * time.Second):
		}
	}
	if childRunID == "" {
		slog.Warn("waitForChildRunComplete: no child run appeared within timeout", "parent", parentRunID)
		return ""
	}

	// Phase 2: poll until the child run reaches a terminal outcome.
	slog.Info("waitForChildRunComplete: watching child run", "child", childRunID)
	for time.Now().Before(deadline) {
		outcome := r.fetchRunOutcome(ctx, childRunID)
		switch outcome {
		case "":
			// still running — keep polling
		case "transitioned":
			// This run handed off to another playbook (e.g. inspect → restart_action).
			// Follow the chain: wait for the grandchild to complete.
			remaining := time.Until(deadline)
			slog.Info("waitForChildRunComplete: child transitioned, following chain", "child", childRunID, "remaining", remaining)
			grandchild := r.waitForChildRunComplete(ctx, childRunID, remaining)
			if grandchild != "" {
				return grandchild
			}
			return childRunID
		case "gate_pending":
			// Found live (2026-10-11): a SECOND objective-evidence gate can fire
			// deeper in the chain than the one HandlePendingGate already
			// force-approved (e.g. triage's own gate approved fine, but the
			// pgbackrest health-triage hop it led to hit its own gate on
			// backup_stale=true). Before this case existed, gate_pending fell
			// into default below and was logged as "complete" — the real
			// remediation playbook (restore_from_backup/restart_service) was
			// never dispatched, and the 2-minute recovery-check loop ran the
			// whole time against a database that nothing had ever tried to fix.
			// Only auto-approve under force mode — any other mode means a
			// human genuinely needs to see and resolve this gate themselves,
			// same as the top-level one; silently approving a second
			// destructive gate on their behalf outside force mode would be
			// wrong, not just inconsistent.
			if r.cfg.ApprovalMode != "force" {
				slog.Info("waitForChildRunComplete: child run hit a second gate — not auto-approving outside force mode", "child", childRunID)
				return childRunID
			}
			slog.Info("waitForChildRunComplete: child run hit a second gate mid-chain, force-approving", "child", childRunID)
			if _, err := r.inner.ProceedEscalation(ctx, childRunID, faultlib.ProceedEscalationRequest{
				Resolution:   "approved",
				ResolvedBy:   r.cfg.OperatorID,
				ApprovalMode: "auto",
				Purpose:      "remediation",
			}); err != nil {
				slog.Warn("waitForChildRunComplete: force-approving second gate failed", "child", childRunID, "err", err)
				return childRunID
			}
			remaining := time.Until(deadline)
			grandchild := r.waitForChildRunComplete(ctx, childRunID, remaining)
			if grandchild != "" {
				return grandchild
			}
			return childRunID
		default:
			slog.Info("waitForChildRunComplete: child run complete", "child", childRunID, "outcome", outcome)
			return childRunID
		}
		select {
		case <-ctx.Done():
			return childRunID
		case <-time.After(5 * time.Second):
		}
	}
	slog.Warn("waitForChildRunComplete: timed out waiting for child run", "child", childRunID)
	return childRunID
}

// printGatePreviewAndReport prints the remediation plan preview and structured
// diagnostic hypotheses (if present) to stdout as part of the gate display.
func printGatePreviewAndReport(preview map[string]any, report map[string]any) {
	if preview != nil {
		name, _ := preview["name"].(string)
		mode, _ := preview["approval_mode"].(string)
		desc, _ := preview["description"].(string)
		if name != "" {
			line := "  Remediation plan  : " + name
			if mode != "" {
				line += " (" + mode + " approval)"
			}
			fmt.Println(line)
			if desc != "" {
				// desc is a playbook's own YAML `description: |` block —
				// its embedded newlines are block-literal line breaks from
				// the source file, not paragraph breaks meant for this
				// fixed-width display, so a plain %s left every line after
				// the first unindented at the terminal's margin. wordWrap
				// already collapses embedded whitespace (including
				// newlines, via strings.Fields) and re-wraps at 70 cols
				// with this label's own width as the continuation indent —
				// same convention already used for Findings/Plan elsewhere
				// in this package.
				fmt.Printf("                      %s\n", wordWrap(desc, 70, "                      "))
			}
		}
	}
	if report != nil {
		hyps, _ := report["hypotheses"].([]any)
		if len(hyps) > 0 {
			fmt.Println("  Hypotheses        :")
			for _, h := range hyps {
				hm, _ := h.(map[string]any)
				text, _ := hm["text"].(string)
				conf, _ := hm["confidence"].(float64)
				isPrimary, _ := hm["is_primary"].(bool)
				rejected, _ := hm["rejected_reason"].(string)

				pct := int(conf * 100)
				var label string
				switch {
				case isPrimary:
					label = fmt.Sprintf("[PRIMARY %d%%]", pct)
				case rejected != "":
					label = fmt.Sprintf("[REJECTED %d%%]", pct)
				default:
					label = fmt.Sprintf("[%d%%]", pct)
				}
				if rejected != "" {
					fmt.Printf("    %s %s — %s\n", label, text, rejected)
				} else {
					fmt.Printf("    %s %s\n", label, text)
				}
			}
		}
	}
}

// runGateLoop handles an informed gate interactively: shows the triage findings
// and confidence warning, prompts the operator to approve or deny, and if approved
// asks which approval mode to use for the remediation playbook.
func (r *Remediator) runGateLoop(ctx context.Context, gate faultlib.ApproveRunResponse) error {
	// Bridge the faulttest trace ID into faultlib's slot with a -remed suffix so
	// the gateway-triggered remediation run gets a faulttest-*-remed trace rather
	// than a gateway-generated tr_* one.
	if id, _ := ctx.Value(ctxKeyFaultTraceID{}).(string); id != "" {
		ctx = faultlib.WithFaultTraceID(ctx, id+remedTraceSuffix)
	}

	const width = 64
	sep := strings.Repeat("═", width)

	fmt.Printf("\n%s\n", sep)
	if gate.GateReason == "low_confidence" {
		fmt.Println("  INFORMED GATE — LOW CONFIDENCE DIAGNOSIS")
	} else {
		fmt.Println("  INFORMED GATE — review before remediation")
	}
	fmt.Printf("%s\n\n", sep)

	gateTarget := gate.TransitionTarget
	if gateTarget == "" {
		gateTarget = gate.EscalationTarget
	}
	if gateTarget != "" {
		fmt.Printf("  Next playbook     : %s\n", gateTarget)
	}
	if gate.EscalationFindings != "" {
		fmt.Printf("  Findings          : %s\n", gate.EscalationFindings)
	}
	printGatePreviewAndReport(gate.RemediationPreview, gate.DiagnosticReport)

	if gate.ConfidenceWarning != "" {
		warnSep := strings.Repeat("─", width)
		fmt.Printf("\n%s\n", warnSep)
		fmt.Printf("  ⚠  CONFIDENCE WARNING: %s\n", gate.ConfidenceWarning)
		fmt.Printf("%s\n", warnSep)
	}
	for _, w := range gate.EvidenceWarnings {
		warnSep := strings.Repeat("─", width)
		fmt.Printf("\n%s\n", warnSep)
		fmt.Printf("  ⚠  EVIDENCE WARNING: %s\n", w)
		fmt.Printf("%s\n", warnSep)
	}
	fmt.Println()

	// emit-and-wait: poll until operator resolves via the Decision Hub.
	// Checked before TTY so this path works on a developer laptop too.
	if r.cfg.EmitAndWait {
		return r.waitForGateEmitAndWait(ctx, gate)
	}

	// --approval-mode force: skip the gate entirely, auto-approve and proceed.
	if r.cfg.ApprovalMode == "force" {
		slog.Info("force-approving gate", "run_id", gate.RunID)
		_, err := r.inner.ProceedEscalation(ctx, gate.RunID, faultlib.ProceedEscalationRequest{
			Resolution:   "approved",
			ResolvedBy:   r.cfg.OperatorID,
			ApprovalMode: "auto",
			Purpose:      "remediation",
		})
		return err
	}

	tty, err := os.Open("/dev/tty")
	if err != nil {
		// Non-interactive without emit-and-wait: auto-approve with the configured mode.
		return r.inner.RunGateLoop(ctx, &gate)
	}
	defer tty.Close()
	reader := bufio.NewReader(tty)

	fmt.Print("  Approve remediation? [y/N]: ")
	answer, _ := reader.ReadString('\n')
	answer = strings.TrimSpace(strings.ToLower(answer))
	if answer != "y" && answer != "yes" {
		fmt.Println("  Denied.")
		fmt.Println()
		fmt.Println("  Feedback (optional — recorded even though remediation was denied):")
		var denyVerdictCorrect *bool
		var denyVerdictNotes string
		fmt.Print("    Was the triage diagnosis correct? [y/n/skip]: ")
		diagAnswer, _ := reader.ReadString('\n')
		diagAnswer = strings.TrimSpace(strings.ToLower(diagAnswer))
		switch diagAnswer {
		case "y", "yes":
			v := true
			denyVerdictCorrect = &v
		case "n", "no":
			v := false
			denyVerdictCorrect = &v
		}
		if denyVerdictCorrect != nil {
			defaultCause := primaryHypothesisText(gate.DiagnosticReport)
			prompt := "    Root cause"
			if defaultCause != "" {
				prompt += fmt.Sprintf(" (Enter to confirm: %q)", defaultCause)
			}
			fmt.Print(prompt + ": ")
			causeInput, _ := reader.ReadString('\n')
			causeInput = strings.TrimSpace(causeInput)
			if causeInput == "" {
				causeInput = defaultCause
			}
			denyVerdictNotes = causeInput
		}
		var denyRemVerdictCorrect *bool
		var denyRemVerdictNotes string
		fmt.Print("    Was the proposed remediation appropriate? [y/n/skip]: ")
		remAnswer, _ := reader.ReadString('\n')
		remAnswer = strings.TrimSpace(strings.ToLower(remAnswer))
		switch remAnswer {
		case "y", "yes":
			v := true
			denyRemVerdictCorrect = &v
		case "n", "no":
			v := false
			denyRemVerdictCorrect = &v
			fmt.Print("    Notes on remediation plan (optional): ")
			remNotes, _ := reader.ReadString('\n')
			denyRemVerdictNotes = strings.TrimSpace(remNotes)
		}
		r.inner.ProceedEscalation(ctx, gate.RunID, faultlib.ProceedEscalationRequest{ //nolint:errcheck
			Resolution:     "denied",
			ResolvedBy:     r.cfg.OperatorID,
			VerdictCorrect: denyVerdictCorrect,
			VerdictNotes:   denyVerdictNotes,
		})
		if denyRemVerdictCorrect != nil {
			r.postFeedback(ctx, gate.RunID, "remediation", "at_gate", denyRemVerdictCorrect, denyRemVerdictNotes, "")
		}
		return errGateDenied
	}

	suggested := gate.SuggestedApprovalMode
	if suggested == "" {
		suggested = "review"
	}
	validModes := map[string]bool{"manual": true, "review": true, "auto": true}
	var modeInput string
	for {
		fmt.Printf("  Approval remediation mode [manual/review/auto] (default: %s): ", suggested)
		modeInput, _ = reader.ReadString('\n')
		modeInput = strings.TrimSpace(strings.ToLower(modeInput))
		if modeInput == "" {
			modeInput = suggested
			break
		}
		if validModes[modeInput] {
			break
		}
		fmt.Printf("  Invalid mode %q — enter manual, review, or auto (or press Enter for %s).\n", modeInput, suggested)
	}

	fmt.Print("  Approval note — reason for approving remediation (optional): ")
	reasonInput, _ := reader.ReadString('\n')
	reasonInput = strings.TrimSpace(reasonInput)

	// At-gate feedback — captured before remediation runs so the signal is
	// independent of whether the fix worked.
	fmt.Println()
	fmt.Println("  Feedback (optional, but recommended — recorded before remediation runs):")
	var verdictCorrect *bool
	var verdictNotes string
	fmt.Print("    Was the triage diagnosis correct? [y/n/skip]: ")
	diagAnswer, _ := reader.ReadString('\n')
	diagAnswer = strings.TrimSpace(strings.ToLower(diagAnswer))
	switch diagAnswer {
	case "y", "yes":
		v := true
		verdictCorrect = &v
	case "n", "no":
		v := false
		verdictCorrect = &v
	}
	if verdictCorrect != nil {
		defaultCause := primaryHypothesisText(gate.DiagnosticReport)
		prompt := "    Root cause"
		if defaultCause != "" {
			prompt += fmt.Sprintf(" (Enter to confirm: %q)", defaultCause)
		}
		fmt.Print(prompt + ": ")
		causeInput, _ := reader.ReadString('\n')
		causeInput = strings.TrimSpace(causeInput)
		if causeInput == "" {
			causeInput = defaultCause
		}
		verdictNotes = causeInput
	}

	// Remediation approach verdict — asked at the same gate, before remediation
	// runs, so the signal is free of outcome bias (same reason as triage/at_gate).
	var remVerdictCorrect *bool
	var remVerdictNotes string
	fmt.Print("    Was the proposed remediation appropriate? [y/n/skip]: ")
	remAnswer, _ := reader.ReadString('\n')
	remAnswer = strings.TrimSpace(strings.ToLower(remAnswer))
	switch remAnswer {
	case "y", "yes":
		v := true
		remVerdictCorrect = &v
	case "n", "no":
		v := false
		remVerdictCorrect = &v
		fmt.Print("    Notes on remediation plan (optional): ")
		remNotes, _ := reader.ReadString('\n')
		remVerdictNotes = strings.TrimSpace(remNotes)
	}

	connStr := r.inner.AgentConnStr()
	resp, err := r.inner.ProceedEscalation(ctx, gate.RunID, faultlib.ProceedEscalationRequest{
		Resolution:       "approved",
		ResolvedBy:       r.cfg.OperatorID,
		ApprovalMode:     modeInput,
		ConnectionString: connStr,
		Purpose:          "remediation",
		Reason:           reasonInput,
		VerdictCorrect:   verdictCorrect,
		VerdictNotes:     verdictNotes,
	})
	if err != nil {
		return fmt.Errorf("proceed-escalation: %w", err)
	}
	if remVerdictCorrect != nil {
		r.postFeedback(ctx, gate.RunID, "remediation", "at_gate", remVerdictCorrect, remVerdictNotes, "")
	}
	if resp.Status == "pending_approval" {
		return r.runApprovalLoop(ctx, *resp)
	}
	fmt.Printf("\n  Remediation complete: %s\n\n", resp.Summary)
	return nil
}

// waitForGateEmitAndWait prints the gate summary and either auto-approves it
// (when --approval-mode force) or polls until the operator resolves it externally
// via the Decision Hub or proceed-escalation endpoint.
//
// With --approval-mode force the gate is approved immediately via
// proceed-escalation using the configured approval mode, ensuring downstream
// playbooks (e.g. pbs_db_restart_action, which has approval_mode=manual) are
// still allowed to auto-chain. Without force the function behaves as before:
// print the gate URL and block until an external actor resolves it.
func (r *Remediator) waitForGateEmitAndWait(ctx context.Context, gate faultlib.ApproveRunResponse) error {
	resolveURL := r.cfg.GatewayURL + "/api/v1/decisions/gate:" + gate.RunID + "/resolve"
	fmt.Printf("\nGate pending — run_id=%s\n", gate.RunID)
	fmt.Printf("  Resolve at        : POST %s\n", resolveURL)
	fmt.Printf("  Body fields:\n")
	fmt.Printf("    resolution        : \"approved\" | \"denied\"\n")
	fmt.Printf("    resolved_by       : your email or user ID\n")
	fmt.Printf("    approval_mode     : \"force\" | \"auto\" | \"review\" | \"manual\" — use \"force\" to allow the full remediation chain to auto-run\n")
	fmt.Printf("    reason            : optional — free-text operator comment\n")
	fmt.Printf("    verdict_correct : true | false  (triage/at_gate feedback, before remediation runs)\n")
	fmt.Printf("    verdict_notes   : string        (required when verdict_correct=false)\n")
	feedbackURL := r.cfg.GatewayURL + "/api/v1/fleet/playbook-runs/" + gate.RunID + "/feedback"
	fmt.Printf("\n  Remediation feedback (separate call, same gate window):\n")
	fmt.Printf("    POST %s\n", feedbackURL)
	fmt.Printf("    {\"feedback_type\":\"remediation\",\"feedback_time\":\"at_gate\",\"verdict_correct\":true,\"verdict_notes\":\"...\"}\n\n")

	// When --approval-mode force: auto-approve immediately so that downstream
	// playbooks with approval_mode=manual (e.g. pbs_db_restart_action) are
	// still allowed to auto-chain within the same proceed-escalation call.
	// Without force the gate must be resolved externally.
	//
	// --operator is required for auto-approval: it becomes the resolved_by
	// identity on the audit record. Without it the gate would be recorded as
	// approved by the anonymous sentinel "operator", producing an audit trail
	// with no accountable identity.
	if r.cfg.ApprovalMode == "force" {
		if r.cfg.OperatorID == "" {
			return fmt.Errorf("--approval-mode force requires --operator <id> when using --emit-and-wait: " +
				"the gate approval is recorded in the audit log and must carry an accountable identity")
		}
		if err := validateOperatorInUsersFile(r.cfg.UsersFile, r.cfg.OperatorID); err != nil {
			return err
		}
		connStr := r.inner.AgentConnStr()
		slog.Info("emit-and-wait: auto-approving gate with force mode", "run_id", gate.RunID, "operator", r.cfg.OperatorID)
		resp, err := r.inner.ProceedEscalation(ctx, gate.RunID, faultlib.ProceedEscalationRequest{
			Resolution:       "approved",
			ResolvedBy:       r.cfg.OperatorID,
			ApprovalMode:     "force",
			ConnectionString: connStr,
			Purpose:          "remediation",
		})
		if err != nil {
			return fmt.Errorf("proceed-escalation: %w", err)
		}
		if resp.Status == "pending_approval" {
			return r.runApprovalLoop(ctx, *resp)
		}
		slog.Info("gate auto-approved", "run_id", gate.RunID, "status", resp.Status)
		if resp.Status == "denied" {
			return errGateDenied
		}
		return nil
	}

	resp, err := r.inner.WaitForGateResolution(ctx, gate.RunID)
	if err != nil {
		return fmt.Errorf("waiting for gate resolution: %w", err)
	}
	if resp.Status == "pending_approval" {
		return r.runApprovalLoop(ctx, *resp)
	}
	slog.Info("gate resolved externally", "status", resp.Status)
	if resp.Status == "denied" {
		return errGateDenied
	}
	return nil
}

// resolveApprovalMode picks the approval mode runApprovalLoop actually
// drives on. effectiveMode (from the gateway's own ApproveRunResponse.
// EffectiveApprovalMode) is authoritative whenever it's set — its own doc
// comment says "use instead of requested mode" — since it reflects
// enforceApprovalOverride clamping the CLI's requested mode down when the
// caller lacks a required approval_override_roles role
// (cmd/gateway/playbooks.go). Only falls back to the CLI's own
// --approval-mode flag when the gateway didn't report one at all (older
// gateway, or a response path that doesn't set it); falls back to "manual"
// — never silent auto-approval — if neither is set, so an unknown mode
// can't accidentally skip prompting.
//
// A pure function, deliberately: the bug this fixes was purely in mode
// selection, not in the prompting/waiting machinery downstream of it, so
// testing it here — no I/O, no /dev/tty — is both more precise and immune
// to a class of flakiness a full runApprovalLoop test can't avoid (see
// TestResolveApprovalMode's own doc comment for what that flakiness looked
// like in practice).
//
// Previously this only special-cased an *upgrade* to "force" and fell back
// to the CLI flag otherwise, which meant a *downgrade* (CLI asked for
// "force", server clamped it to "manual") left mode == "force" for the rest
// of the loop: needsPrompt and the EmitAndWait wait-for-external-approval
// case are both gated on mode == "manual"/"review", so neither ever fired,
// and every step — including destructive ones — fell through to the silent
// default: branch and got auto-approved locally despite the server's
// explicit clamp. Found live 2026-09-22 running `--approval-mode force`
// against a database with approval_override_roles set:
// terminate_idle_connections (a destructive tool) executed for real with no
// prompt and no wait.
func resolveApprovalMode(effectiveMode, cliRequestedMode string) string {
	mode := effectiveMode
	if mode == "" {
		mode = cliRequestedMode
	}
	if mode == "" {
		mode = "manual"
	}
	return mode
}

// runApprovalLoop drives the agent_approve step-by-step loop interactively.
// --approval-mode force:  auto-approves every step — but only when the
//
//	gateway actually grants force; a caller lacking a required
//	approval_override_roles role gets clamped to the playbook's own
//	default instead (see resolveApprovalMode), same as any other mode.
//
// --approval-mode review: auto-approves read-only steps, prompts for write/destructive.
// --approval-mode manual: prompts for every step.
func (r *Remediator) runApprovalLoop(ctx context.Context, initial faultlib.ApproveRunResponse) error {
	for _, w := range initial.Warnings {
		fmt.Fprintf(os.Stderr, "WARNING: %s\n", w)
	}

	current := initial
	const maxSteps = 100
	mode := resolveApprovalMode(initial.EffectiveApprovalMode, r.cfg.ApprovalMode)

	for i := 0; i < maxSteps && current.Status == "pending_approval"; i++ {
		if current.Step == nil {
			return fmt.Errorf("approval loop: pending_approval response has no step")
		}

		needsPrompt := mode == "manual" ||
			(mode == "review" && current.Step.ActionClass != "read")

		resolution := "approved"
		switch {
		case r.cfg.EmitAndWait && current.ApprovalID != "" &&
			current.Step.ActionClass != "read" &&
			(mode == "manual" || mode == "review"):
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
				resolution, err = r.inner.WaitForStepApprovalViaHub(ctx, current.ApprovalID)
				if err != nil {
					return fmt.Errorf("waiting for step approval via hub (id=%s): %w", current.ApprovalID, err)
				}
			}
			slog.Info("agent_approve: step approval resolved",
				"approval_id", current.ApprovalID,
				"resolution", resolution,
			)
			if resolution != "approved" {
				fmt.Printf("  Step %d %s by operator.\n", current.Step.Index, resolution)
				resolution = "denied"
			}
		case needsPrompt:
			approved, err := r.promptStepApproval(current.Step)
			if err != nil {
				return fmt.Errorf("prompt: %w", err)
			}
			if !approved {
				resolution = "denied"
				fmt.Println("  Denied. Sending denial to gateway...")
			}
		default:
			slog.Info("agent_approve: pending step",
				"step_index", current.Step.Index,
				"tool", current.Step.Tool,
				"action_class", current.Step.ActionClass,
				"reason", current.Step.Reason,
				"approval_id", current.ApprovalID,
			)
		}

		next, err := r.inner.ProceedStep(ctx, current.RunID, current.Step.Index, resolution)
		if err != nil {
			return fmt.Errorf("proceed step %d: %w", current.Step.Index, err)
		}
		current = *next
	}

	if current.Status == "complete" {
		if mode == "manual" || mode == "review" {
			fmt.Printf("\n  Remediation complete: %s\n\n", current.Summary)
		} else {
			slog.Info("agent_approve: remediation complete", "summary", current.Summary)
		}
		return nil
	}
	if current.Status == "denied" {
		return fmt.Errorf("step denied by operator")
	}
	return fmt.Errorf("approval loop ended with unexpected status: %s", current.Status)
}

// promptStepApproval prints a proposed step to stdout and reads y/n from the
// controlling terminal (/dev/tty). Using /dev/tty rather than os.Stdin avoids
// reading a stale EOF left on fd 0 by background bash processes spawned during
// injection.
func (r *Remediator) promptStepApproval(step *faultlib.ApproveRunStep) (bool, error) {
	const width = 64
	sep := strings.Repeat("─", width)

	fmt.Printf("\n%s\n", sep)
	fmt.Printf("  Step %d — %s\n", step.Index, step.Tool)

	if display := logicalArgs(step.Args); len(display) > 0 {
		fmt.Println()
		keys := make([]string, 0, len(display))
		for k := range display {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Printf("  %-10s %v\n", k+":", display[k])
		}
	}

	if step.Reason != "" {
		fmt.Println()
		for _, line := range wrapText(step.Reason, width-4) {
			fmt.Printf("  %s\n", line)
		}
	}
	fmt.Printf("%s\n", sep)
	fmt.Print("  Approve? [y/n]: ")

	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0)
	if err != nil {
		tty = os.Stdin
	} else {
		defer tty.Close()
	}
	reader := bufio.NewReader(tty)
	answer, err := reader.ReadString('\n')
	if err != nil {
		return false, err
	}
	answer = strings.TrimSpace(strings.ToLower(answer))
	return answer == "y" || answer == "yes", nil
}

// triggerAgent calls POST /api/v1/query on the gateway.
func (r *Remediator) triggerAgent(ctx context.Context, agentName, prompt string) error {
	if r.cfg.GatewayURL == "" {
		return fmt.Errorf("gateway URL is required for agent remediation (--gateway)")
	}

	body, _ := json.Marshal(map[string]string{"agent": agentName, "message": prompt})
	reqURL := r.cfg.GatewayURL + "/api/v1/query"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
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
	if id, _ := ctx.Value(ctxKeyFaultTraceID{}).(string); id != "" {
		req.Header.Set("X-Trace-ID", id)
	}

	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", reqURL, err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	if resp.StatusCode >= 300 {
		return fmt.Errorf("agent query returned %d: %s", resp.StatusCode, string(respBody))
	}

	slog.Info("agent remediation triggered", "agent", agentName, "status", resp.StatusCode)
	return nil
}

// pollRecovery uses the resolved connection string (infra alias expansion) and
// delegates to faultlib.PollRecovery.
func (r *Remediator) pollRecovery(ctx context.Context, verifySQL, verifyExec string, timeout time.Duration) (float64, error) {
	var secs float64
	var err error
	if verifyExec != "" {
		secs, err = faultlib.PollRecoveryExec(ctx, verifyExec, r.cfg.KubeContext, timeout)
	} else {
		secs, err = faultlib.PollRecovery(ctx, r.resolvedConnStr(), verifySQL, timeout)
	}
	if err == nil {
		secs = faultlib.RecoveryTime(r.faultStart, secs, time.Now())
	}
	return secs, err
}

// resolvedConnStr resolves cfg.ConnStr through the infrastructure config so
// that named aliases — or a raw DSN matching an entry's connection_string —
// are expanded to a real DSN (with password_env applied) before being passed
// to psql. Uses FindDBByConnStr rather than a literal map-key lookup because
// --conn is documented as the literal injection DSN, not necessarily an infra
// config key (see Injector.resolvedConnEnv in testing/faultlib/injector.go).
func (r *Remediator) resolvedConnStr() string {
	if r.cfg.InfraConfigPath != "" {
		if cfg, err := infra.Load(r.cfg.InfraConfigPath); err == nil {
			if db, _, ok := cfg.FindDBByConnStr(r.cfg.ConnStr); ok {
				return db.ResolvedConnectionString()
			}
		}
	}
	return r.cfg.ConnStr
}

// logicalArgs returns a copy of args with connection plumbing keys removed.
func logicalArgs(args map[string]any) map[string]any {
	skip := map[string]bool{
		"connection_string": true,
		"host":              true, "port": true, "dbname": true,
		"user": true, "password": true,
		"reason": true,
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if !skip[k] {
			out[k] = v
		}
	}
	return out
}

// waitForFeedback polls GET /api/v1/decisions/feedback:{runID} until the
// operator submits feedback via the Decision Hub or a 10-minute timeout expires.
func (r *Remediator) waitForFeedback(ctx context.Context, runID string) {
	if r.cfg.GatewayURL == "" || runID == "" {
		return
	}
	pollInterval := 15 * time.Second
	deadline := time.Now().Add(10 * time.Minute)
	fmt.Printf("  Waiting for feedback (10m timeout, Ctrl+C to skip)...\n")
	decisionURL := strings.TrimSuffix(r.cfg.GatewayURL, "/") + "/api/v1/decisions/feedback:" + runID
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
		if time.Now().After(deadline) {
			fmt.Printf("  Feedback timeout — continuing without feedback.\n\n")
			return
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, decisionURL, nil)
		if err != nil {
			return
		}
		if r.cfg.GatewayAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			slog.Warn("faulttest: feedback poll failed, retrying", "run_id", runID, "err", err)
			continue
		}
		var d struct {
			Status string `json:"status"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&d)
		resp.Body.Close()
		if d.Status != "" && d.Status != "pending" {
			fmt.Printf("  Feedback received — thank you.\n\n")
			return
		}
	}
}

// submitFeedback prompts the operator for diagnosis and (optionally) remediation
// quality feedback and POSTs to the gateway. Silent no-op when non-interactive
// or gateway not configured. triageRunID anchors both feedback records so they
// are joinable with run_evaluation without a cross-table join. remRunID is only
// used for logging; pass "" when remediation did not run.
func (r *Remediator) submitFeedback(ctx context.Context, triageRunID, remRunID string, diagReport map[string]any) {
	if r.cfg.GatewayURL == "" || triageRunID == "" {
		return
	}
	tty, err := os.Open("/dev/tty")
	if err != nil {
		return
	}
	defer tty.Close()
	reader := bufio.NewReader(tty)

	fmt.Println()
	fmt.Println("  Post-incident feedback (optional, but recommended):")
	fmt.Print("    Was the triage diagnosis correct? [y/n/skip]: ")
	answer, _ := reader.ReadString('\n')
	answer = strings.TrimSpace(strings.ToLower(answer))
	if answer == "" || answer == "skip" || answer == "s" {
		return
	}
	var diagCorrect *bool
	switch answer {
	case "y", "yes":
		v := true
		diagCorrect = &v
	case "n", "no":
		v := false
		diagCorrect = &v
	default:
		return
	}

	// Suggest the primary hypothesis text as the default root cause.
	defaultRootCause := primaryHypothesisText(diagReport)

	prompt := "    Root cause"
	if defaultRootCause != "" {
		prompt += fmt.Sprintf(" (Enter to confirm: %q)", defaultRootCause)
	}
	fmt.Print(prompt + ": ")
	causeInput, _ := reader.ReadString('\n')
	causeInput = strings.TrimSpace(causeInput)
	if causeInput == "" {
		causeInput = defaultRootCause
	}

	r.postFeedback(ctx, triageRunID, "triage", "post_incident", diagCorrect, causeInput, "")

	// Remediation approach feedback — only when remediation ran.
	if remRunID != "" {
		fmt.Print("    Was the remediation approach appropriate? [y/n/skip]: ")
		remAnswer, _ := reader.ReadString('\n')
		remAnswer = strings.TrimSpace(strings.ToLower(remAnswer))
		switch remAnswer {
		case "y", "yes":
			v := true
			fmt.Print("    Remediation approach notes (optional): ")
			remNotes, _ := reader.ReadString('\n')
			notes := strings.TrimSpace(remNotes)
			r.postFeedback(ctx, triageRunID, "remediation", "post_incident", &v, notes, "")
			if remRunID != "" {
				r.postFeedback(ctx, remRunID, "remediation", "post_incident", &v, notes, "")
			}
		case "n", "no":
			v := false
			fmt.Print("    Notes on remediation approach (optional): ")
			notesInput, _ := reader.ReadString('\n')
			notes := strings.TrimSpace(notesInput)
			r.postFeedback(ctx, triageRunID, "remediation", "post_incident", &v, notes, "")
			if remRunID != "" {
				r.postFeedback(ctx, remRunID, "remediation", "post_incident", &v, notes, "")
			}
		}
	}
}

// postFeedback POSTs a single feedback record to the gateway. source is
// "auto_judge" for machine-inferred verdicts (force mode) or "" / "human" for
// operator-provided verdicts; the gateway stores it in feedback_source.
func (r *Remediator) postFeedback(ctx context.Context, runID, feedbackType, feedbackTime string, verdictCorrect *bool, notes, source string) {
	fb := map[string]any{
		"run_id":          runID,
		"verdict_correct": verdictCorrect,
		"feedback_type":   feedbackType,
		"feedback_time":   feedbackTime,
	}
	if notes != "" {
		fb["verdict_notes"] = notes
	}
	if source != "" {
		fb["feedback_source"] = source
	}
	if r.cfg.OperatorID != "" {
		fb["operator"] = r.cfg.OperatorID
	}
	body, _ := json.Marshal(fb)
	url := strings.TrimSuffix(r.cfg.GatewayURL, "/") + "/api/v1/fleet/playbook-runs/" + runID + "/feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if r.cfg.GatewayAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+r.cfg.GatewayAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("faulttest: failed to submit feedback", "run_id", runID, "feedback_type", feedbackType, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		fmt.Printf("  Feedback submitted (%s/%s run_id=%s)\n", feedbackType, feedbackTime, runID)
	}
}

// primaryHypothesisText extracts the primary hypothesis text from a raw diagnostic
// report map (as received from the gateway JSON response).
func primaryHypothesisText(diagReport map[string]any) string {
	if diagReport == nil {
		return ""
	}
	hyps, _ := diagReport["hypotheses"].([]any)
	for _, h := range hyps {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		if isPrimary, _ := hm["is_primary"].(bool); isPrimary {
			text, _ := hm["text"].(string)
			return text
		}
	}
	return ""
}

// printIncidentSummary prints a compact incident narrative link after a
// successful gate+recovery: recoverySecs is from injection to verify_sql
// passing, remPlaybook/remOutcome the last hop that ran (the remediation),
// when known. It used to print the first hop's target as "Remediation"
// (pbs_sysadmin_host_triage on a 4-hop restore chain) and "resolved in 0.1s"
// (the verify_sql poll alone).
func printIncidentSummary(resp testutil.AgentResponse, recoverySecs float64, remPlaybook, remOutcome, gatewayURL string) {
	if resp.RunID == "" {
		return
	}
	fmt.Printf("Incident %s — recovered %.1fs after the fault was injected\n", resp.RunID, recoverySecs)
	if diag := primaryHypothesisText(resp.DiagnosticReport); diag != "" {
		fmt.Printf("  Diagnosis  : %s\n", diag)
	}
	if remPlaybook == "" {
		remPlaybook = resp.TransitionTarget
		if remPlaybook == "" {
			remPlaybook = resp.EscalationTarget
		}
		if remPlaybook != "" {
			remPlaybook += " (next hop; the chain's last hop is unknown)"
		}
	}
	if remPlaybook != "" {
		if remOutcome != "" {
			remPlaybook += " (" + remOutcome + ")"
		}
		fmt.Printf("  Remediation: %s\n", remPlaybook)
	}
	if gatewayURL != "" {
		base := strings.TrimSuffix(gatewayURL, "/")
		fmt.Printf("  Narrative  : GET %s/api/v1/incidents/%s\n", base, resp.RunID)
	}
}

// validateOperatorInUsersFile checks that operatorID exists as a human user
// in the users.yaml file at path. Returns nil when path is empty (no check) or
// when the operator is found. The check guards force-mode auto-approval so that
// only real, recognised identities appear as resolved_by in the audit log.
func validateOperatorInUsersFile(path, operatorID string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("--users-file %q: %w", path, err)
	}
	var cfg struct {
		Users []struct {
			ID string `yaml:"id"`
		} `yaml:"users"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("--users-file %q: parse error: %w", path, err)
	}
	for _, u := range cfg.Users {
		if u.ID == operatorID {
			return nil
		}
	}
	return fmt.Errorf("--operator %q is not a recognised human user in %s — add them to users.yaml or use a valid user ID", operatorID, path)
}

// wrapText breaks s into lines of at most width runes, splitting on spaces.
func wrapText(s string, width int) []string {
	var lines []string
	for len(s) > width {
		cut := strings.LastIndex(s[:width], " ")
		if cut <= 0 {
			cut = width
		}
		lines = append(lines, s[:cut])
		s = strings.TrimLeft(s[cut:], " ")
	}
	if s != "" {
		lines = append(lines, s)
	}
	return lines
}
