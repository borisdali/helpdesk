package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"helpdesk/agentutil"
	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
	"helpdesk/internal/decisions"
	"helpdesk/internal/evidence"
	"helpdesk/internal/identity"
	"helpdesk/internal/infra"
)

// proxyToAuditd forwards the request to the auditd service at the given path
// and copies the response back to w. The request body is forwarded as-is.
func (g *Gateway) proxyToAuditd(w http.ResponseWriter, r *http.Request, auditPath string) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "auditd URL not configured")
		return
	}
	// The path is built from values in the URL, decoded: an id of "..%2F..%2Fv1%2Fevents" arrives as "../../v1/events", and the
	// request would reach another audit route carrying the gateway's own credential. No route has a dot segment in its id.
	for _, seg := range strings.Split(auditPath, "/") {
		if seg == ".." || seg == "." {
			writeError(w, http.StatusBadRequest, "invalid path: an id cannot contain a dot segment")
			return
		}
	}
	url := strings.TrimSuffix(g.auditURL, "/") + auditPath
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}

	// Build forwarded request.
	var body io.Reader
	if r.Body != nil {
		body = r.Body
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build proxy request: "+err.Error())
		return
	}
	req.Header.Set("Content-Type", "application/json")
	// Authenticate to auditd using the gateway's own service account key.
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	// Forward the originating user identity so auditd can record who made the change.
	if user := r.Header.Get("X-User"); user != "" {
		req.Header.Set("X-User", user)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "auditd request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "failed to read auditd response: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	w.Write(respBody) //nolint:errcheck
}

// handlePlaybookCreate proxies POST /api/v1/fleet/playbooks → auditd.
func (g *Gateway) handlePlaybookCreate(w http.ResponseWriter, r *http.Request) {
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks")
}

// handlePlaybookList proxies GET /api/v1/fleet/playbooks → auditd, forwarding
// query parameters (active_only, include_system, series_id).
func (g *Gateway) handlePlaybookList(w http.ResponseWriter, r *http.Request) {
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks")
}

// handlePlaybookGet proxies GET /api/v1/fleet/playbooks/{id} → auditd.
func (g *Gateway) handlePlaybookGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id)
}

// handlePlaybookUpdate proxies PUT /api/v1/fleet/playbooks/{id} → auditd.
func (g *Gateway) handlePlaybookUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id)
}

// handlePlaybookDelete proxies DELETE /api/v1/fleet/playbooks/{id} → auditd.
func (g *Gateway) handlePlaybookDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id)
}

// handlePlaybookActivate proxies POST /api/v1/fleet/playbooks/{id}/activate → auditd.
func (g *Gateway) handlePlaybookActivate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id+"/activate")
}

// handlePlaybookRollback proxies POST /api/v1/fleet/playbooks/{id}/rollback → auditd.
// Puts an earlier version of a series (a system version included) back as the active
// one; the body is {"reason": "..."} and the reason is required.
func (g *Gateway) handlePlaybookRollback(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id+"/rollback")
}

// handlePlaybookSetJudgeVerdict handles POST /api/v1/fleet/playbooks/{id}/judge-verdict.
// Records the LLM judge's verdict on a draft so vault versions can later correlate
// whether the judge's prediction matched the actual improvement after activation.
func (g *Gateway) handlePlaybookSetJudgeVerdict(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		writeError(w, http.StatusBadRequest, "playbookID is required")
		return
	}
	// Buffer the body so we can validate it AND forward it intact to auditd.
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	var body struct {
		Verdict    string `json:"verdict"`     // "APPROVE" | "NEEDS_REVIEW" | "REJECT"
		JudgeModel string `json:"judge_model"` // model that issued the verdict
	}
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	if body.Verdict == "" {
		writeError(w, http.StatusBadRequest, "verdict is required")
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id+"/judge-verdict")
}

// ctxKeyApprovalSession is the context key for the approval session ID.
type ctxKeyApprovalSessionType struct{}

var ctxKeyApprovalSession = ctxKeyApprovalSessionType{}

// terminalEscalations maps sentinel series IDs that signal a human gate is
// needed. They are not chainable playbooks — the gateway stops the chain and
// surfaces an operator-approval requirement to the caller instead of looking
// up a follow-on playbook. Also used to suppress spurious audit delegation
// events for these non-agent targets.
var terminalEscalations = map[string]string{
	"requires_operator_approval": "This action requires explicit operator approval before it can proceed.",
}

// directiveTransition / directiveEscalate identify which allow-list to consult
// when validating an emitted next-playbook target.
const (
	directiveTransition = "TRANSITION_TO"
	directiveEscalate   = "ESCALATE_TO"
)

// isAllowedNextPlaybook returns true when the emitted target is a legitimate
// follow-on for the given triage playbook under the given directive type.
// Used to detect LLM hallucination of non-existent series_ids.
//
// Routing:
//   - TRANSITION_TO is validated against pb.TransitionsTo (same-domain follow-ons)
//   - ESCALATE_TO   is validated against pb.EscalatesTo   (cross-domain handoffs)
//
// Rules:
//   - Terminal tokens (requires_operator_approval) are always allowed.
//   - "none" / "" — caller handles separately; treated as allowed here.
//   - If the relevant allow-list is empty, accept anything for backward
//     compatibility — older playbooks predate the per-directive split.
//   - Otherwise the emitted value must match a series_id in the relevant list.
func isAllowedNextPlaybook(pb *audit.Playbook, emitted, directive string) bool {
	if emitted == "" || emitted == "none" {
		return true
	}
	if _, isTerminal := terminalEscalations[emitted]; isTerminal {
		return true
	}
	if pb == nil {
		return true
	}
	var allowed []string
	switch directive {
	case directiveTransition:
		allowed = pb.TransitionsTo
	case directiveEscalate:
		allowed = pb.EscalatesTo
	default:
		// Defensive: unknown directive treated as no allow-list.
		return true
	}
	if len(allowed) == 0 {
		return true
	}
	for _, s := range allowed {
		if s == emitted {
			return true
		}
	}
	return false
}

// approvalModeRank defines permissiveness order for approval modes (higher = less restrictive).
var approvalModeRank = map[string]int{
	"":        0,
	"manual":  0,
	"review":  1,
	"session": 2,
	"auto":    3,
	"force":   4,
}

// enforceApprovalOverride clamps *requestedMode back to playbookMode when the target
// database restricts approval overrides and the caller lacks a required role.
// Appends a warning to *warnings when clamping occurs; otherwise is a no-op.
func (g *Gateway) enforceApprovalOverride(
	principal identity.ResolvedPrincipal,
	requestedMode *string,
	playbookMode string,
	connStr string,
	warnings *[]string,
) {
	if g.infra == nil || approvalModeRank[*requestedMode] <= approvalModeRank[playbookMode] {
		return
	}
	db, _, ok := g.infra.FindDBByConnStr(connStr)
	if !ok || len(db.ApprovalOverrideRoles) == 0 {
		return
	}
	for _, role := range db.ApprovalOverrideRoles {
		if principal.HasRole(role) {
			return
		}
	}
	*warnings = append(*warnings, fmt.Sprintf(
		"approval_mode clamped to %q: override to %q requires one of roles %v (caller: %s)",
		playbookMode, *requestedMode, db.ApprovalOverrideRoles, principal.EffectiveID(),
	))
	*requestedMode = playbookMode
}

// approvalContext carries approval mode + session ID through the request context.
type approvalContext struct {
	mode      string // "auto" | "session" | "manual" | "force"
	sessionID string
}

// PlaybookRunRequest is the optional request body for POST /api/v1/fleet/playbooks/{id}/run.
// For fleet-mode playbooks the body is ignored; the planner uses the playbook's own
// description, target_hints, and guidance. For agent-mode playbooks, connection_string
// and context are injected into the triage prompt.
type PlaybookRunRequest struct {
	ConnectionString string `json:"connection_string,omitempty"`
	// Namespace is the target Kubernetes namespace for k8s-agent playbooks —
	// analogous to ConnectionString for database playbooks. Forcibly injected
	// into every proposed tool call's args in agent_approve mode (see
	// handlePlaybookRunApprove/handlePlaybookRunProceed) rather than trusted
	// from free-text FINDINGS parsing, which is not reliable enough for a
	// value load-bearing for correctness (a wrong namespace either finds
	// nothing or, worse, acts on the wrong workload).
	Namespace      string `json:"namespace,omitempty"`
	Context        string `json:"context,omitempty"`         // operator-supplied context (server name, symptoms, etc.)
	TriggerContext string `json:"trigger_context,omitempty"` // original alert text / monitoring signal that initiated the run; persisted on PlaybookRun
	ContextID      string `json:"context_id,omitempty"`      // A2A session ID for multi-turn continuity
	PriorRunID     string `json:"prior_run_id,omitempty"`    // run_id of prior investigation for continuity threading
	PriorFindings  string `json:"-"`                         // populated at runtime from prior run; not from body
	// IsTransition distinguishes a same-domain TRANSITION_TO continuation
	// (this run's own prior playbook, e.g. triage→remediate by the same
	// agent) from a cross-domain ESCALATE_TO continuation (a different
	// agent picking up where another left off). Populated at runtime from
	// the prior run's own signal; not from the request body. Determines how
	// assembleTriagePrompt frames PriorFindings: a transition should treat
	// the prior diagnosis as settled and proceed to confirm/remediate; an
	// escalation should treat it as a starting point for this agent's own,
	// domain-specific investigation.
	IsTransition bool `json:"-"`

	// ApprovalMode controls when approval is required for write/destructive operations
	// and which playbooks are eligible for auto-chaining.
	//   "auto"    — no gate on tools; chains through session/auto-gated playbooks.
	//   "session" — gated by session token; chains through session/auto-gated playbooks.
	//   "manual"  — agent-mode runs are read-only (no write/destructive proxied); no chaining.
	//   "force"   — like "auto" for tools, but also chains through manual-gated playbooks.
	//              Use when deliberately authorising the full diagnosis-to-remediation path.
	ApprovalMode string `json:"approval_mode,omitempty"`
	// ApprovalSession is the session ID for "session" mode. Required when ApprovalMode="session".
	ApprovalSession string `json:"approval_session,omitempty"`

	// GateEscalation, when true, intercepts any ESCALATE_TO signal at the end of
	// an agent-mode triage run: instead of auto-chaining or returning suggested_next,
	// the gateway pauses at the phase boundary and returns status="pending_gate".
	// The operator then reviews the findings and calls proceed-escalation to chain
	// to the remediation playbook with their chosen approval mode.
	// Takes precedence over approval_mode=auto/force.
	GateEscalation bool `json:"gate_escalation,omitempty"`

	// RemediationSeriesID, when non-empty and GateEscalation=true, forces a
	// pending_gate at the triage→remediation boundary even when the triage agent
	// did not emit a TRANSITION_TO signal. This ensures the operator always reviews
	// triage findings before remediation runs, regardless of agent behaviour.
	// Ignored when GateEscalation=false.
	RemediationSeriesID string `json:"remediation_series_id,omitempty"`

	// Purpose and PurposeNote are forwarded as X-Purpose / X-Purpose-Note headers
	// so that tool dispatch policy checks see the operator's declared intent.
	// Use "diagnostic", "remediation", "maintenance", etc.
	Purpose     string `json:"purpose,omitempty"`
	PurposeNote string `json:"purpose_note,omitempty"`

	// SkipTrustGate bypasses trustNotYetEarnedForceGate — the check that
	// otherwise forces a gate on any playbook that hasn't earned a stable+clean
	// fault-stability cert for the gateway's configured diagnosis model. Exists
	// specifically so faulttest's own --repeat calibration runs (which are
	// trying to *establish* that cert in the first place) aren't gated waiting
	// on a cert that can't exist yet — a real production incident should never
	// set this. Not exposed as a general escape hatch: it does not affect
	// lowConfidenceForceGate or objectiveEvidenceForceGate, only the trust gate.
	SkipTrustGate bool `json:"skip_trust_gate,omitempty"`

	// Origin declares who's driving this run, for the incidents table's
	// origin column (v0.29 incident-entity design, Phase 4 — see
	// docs/INCIDENTS.md). Self-reported, same trust model as SkipTrustGate
	// above (no distinctive faulttest service identity exists to infer this
	// from instead — every faulttest deployment reuses an ordinary gateway
	// API key). Validated against a closed allow-list (audit.IncidentOriginReal
	// is the harmless zero-value default); an unrecognized value doesn't
	// error, it's just treated as unset. faulttest sets this to "faulttest"
	// unconditionally on every run it triggers (testing/faultlib/runner.go),
	// the same way it already always sets skip_trust_gate.
	Origin string `json:"origin,omitempty"`

	// RecoveryTarget is the point-in-time recovery target a human supplies
	// (see recovery_target.go). The run plans it; restoring to it needs a
	// gate approval that restates it with the plan digest. Immutable once set.
	RecoveryTarget *RecoveryTargetSpec `json:"recovery_target,omitempty"`
	// recoveryApproval is what the agents are given for this hop. Built by the
	// gateway (the target alone for a run, the full approval at a gate); never
	// read from a request body.
	recoveryApproval *audit.RecoveryApproval
}

// handlePlaybookRun handles POST /api/v1/fleet/playbooks/{id}/run.
// Routes to the fleet planner (execution_mode="fleet") or the database agent
// (execution_mode="agent") based on the playbook's execution_mode field.
func (g *Gateway) handlePlaybookRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("playbookID")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing playbook ID")
		return
	}
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "auditd URL not configured")
		return
	}

	// Parse optional request body (ignore errors — body is optional for fleet mode).
	var req PlaybookRunRequest
	if r.Body != nil {
		body, _ := io.ReadAll(r.Body)
		if len(body) > 0 {
			if err := json.Unmarshal(body, &req); err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
				return
			}
		}
	}

	// Bridge purpose fields into headers so proxyToAgentWithTool has one place
	// to read them (same pattern as handleQuery).
	if req.Purpose != "" && r.Header.Get("X-Purpose") == "" {
		r.Header.Set("X-Purpose", req.Purpose)
	}
	if req.PurposeNote != "" && r.Header.Get("X-Purpose-Note") == "" {
		r.Header.Set("X-Purpose-Note", req.PurposeNote)
	}

	// Fetch the playbook from auditd.
	pb, err := g.fetchPlaybook(r.Context(), id)
	if err != nil {
		slog.Error("handlePlaybookRun: failed to fetch playbook", "id", id, "err", err)
		writeError(w, http.StatusNotFound, fmt.Sprintf("playbook %q not found: %v", id, err))
		return
	}

	// A recovery target is validated before anything is recorded, and the
	// playbook that restores to one is never started directly: a restore
	// needs a human's gate approval of the target and the plan, which only
	// handleProceedEscalation produces.
	if req.RecoveryTarget != nil {
		if err := req.RecoveryTarget.Validate(); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		req.recoveryApproval = req.RecoveryTarget.planOnly()
	}
	if needsRecoveryApproval(pb.SeriesID) {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s restores to a recovery target and can only be reached through a gate a human approved with the target, the plan digest and acknowledge_data_loss: start the triage playbook with a recovery_target and approve its gate", pb.SeriesID))
		return
	}

	// Resolve effective approval mode: per-run request overrides playbook default.
	var warnings []string
	if req.ApprovalMode == "" {
		req.ApprovalMode = pb.ApprovalMode
	}
	principal := authz.PrincipalFromContext(r.Context())
	g.enforceApprovalOverride(principal, &req.ApprovalMode, pb.ApprovalMode, req.ConnectionString, &warnings)

	// Warn when an agent-mode playbook has no connection_string — the agent
	// will have no target and will likely ask the operator for one.
	if pb.ExecutionMode == "agent" && req.ConnectionString == "" {
		slog.Warn("handlePlaybookRun: agent-mode run has no connection_string", "playbook", pb.SeriesID)
		warnings = append(warnings, "no connection_string specified — agent will need to ask which database to investigate")
	}

	// Item 5: soft-warn when required evidence patterns are absent from the
	// operator-supplied context. Execution is not blocked.
	warnings = append(warnings, checkRequiresEvidence(pb.RequiresEvidence, req.Context)...)

	// Item 6: soft-warn when the operator context is inconsistent with the
	// server's known hosting type (e.g. K8s terms for a Docker-hosted server).
	warnings = append(warnings, checkContextConsistency(g.infra, req.ConnectionString, req.Context)...)

	// Item 4: continuity threading — fetch prior run's findings to seed the prompt.
	if req.PriorRunID != "" {
		if prior, err := g.fetchPlaybookRun(r.Context(), req.PriorRunID); err == nil {
			req.PriorFindings = prior.FindingsSummary
			req.IsTransition = prior.TransitionedTo == pb.SeriesID
		} else {
			slog.Warn("handlePlaybookRun: could not fetch prior run for continuity", "prior_run_id", req.PriorRunID, "err", err)
		}
	}

	// Record the run start. Best-effort: failure does not block execution.
	// For agent_approve runs, generate a run-level trace ID when the caller doesn't
	// supply one — tool execution events are emitted under this ID and must be
	// discoverable via GET /playbook-runs/{id}/events.
	operator := r.Header.Get("X-User")
	startTraceID := r.Header.Get("X-Trace-ID")
	if startTraceID == "" && pb.ExecutionMode == "agent_approve" {
		startTraceID = audit.NewTraceID()
	}
	runID := g.recordPlaybookRunStartRT(r.Context(), pb, req.ContextID, req.ConnectionString, req.Namespace, req.Purpose, startTraceID, req.PriorRunID, req.TriggerContext, operator, req.Origin, req.RecoveryTarget.stored())

	if pb.ExecutionMode == "agent" {
		g.handlePlaybookRunAsAgent(w, r, pb, req, runID, warnings)
		return
	}

	if pb.ExecutionMode == "agent_approve" {
		// Emit a gateway_request anchor event so this run appears as a Journey.
		// The db-agent is never called as an LLM session here (each /proceed call
		// invokes a single tool directly), so no anchor event is emitted by the
		// agent middleware. We emit it here under startTraceID so QueryJourneys Q1
		// can discover the trace. All /proceed tool events share this same trace.
		if startTraceID != "" {
			userQuery := req.TriggerContext
			if userQuery == "" {
				userQuery = pb.Name
			}
			g.recordAudit(r.Context(), &audit.GatewayRequest{
				RequestID: "pbr_" + runID,
				TraceID:   startTraceID,
				Endpoint:  r.URL.Path,
				Method:    r.Method,
				Agent:     pb.AgentName,
				ToolName:  "",
				Message:   userQuery,
				StartTime: time.Now(),
				Status:    "ok",
				Principal: operator,
				Purpose:   pb.PlaybookType,
			})
		}
		g.handlePlaybookRunApprove(w, r, pb, req, runID, warnings)
		return
	}

	// Fleet path: build a synthetic FleetPlanRequest and delegate to handleFleetPlan.
	if g.plannerLLM == nil {
		writeError(w, http.StatusServiceUnavailable, "fleet planner LLM not configured")
		return
	}
	planReqBody, err := json.Marshal(FleetPlanRequest{
		Description: pb.Description,
		TargetHints: pb.TargetHints,
		Guidance:    pb.Guidance,
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build plan request: "+err.Error())
		return
	}
	planReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, r.URL.Path, strings.NewReader(string(planReqBody)))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build plan request: "+err.Error())
		return
	}
	for _, h := range []string{"X-User", "X-API-Key", "Authorization"} {
		if v := r.Header.Get(h); v != "" {
			planReq.Header.Set(h, v)
		}
	}

	// Capture the fleet plan response so we can inject warnings if needed.
	capture := newResponseCapture()
	g.handleFleetPlan(capture, planReq)

	extra := map[string]any{}
	if len(warnings) > 0 {
		extra["warnings"] = warnings
	}
	injectFields(w, capture, extra)

	// Fleet runs complete synchronously; outcome is unknown until operator
	// reviews and approves the plan. Record completion best-effort.
	if runID != "" {
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, "unknown", "", "", "", "", "", nil, false, "")
	}
}

// agentRunResult holds the parsed output of a single agent-mode playbook run.
type agentRunResult struct {
	capture          *responseCapture
	traceID          string
	runStart         time.Time
	outcome          string
	escalatedTo      string // set when agent emits ESCALATE_TO (true out-of-scope escalation)
	transitionTo     string // set when agent emits TRANSITION_TO (same-domain triage→remediation)
	sawSignalLine    bool   // true iff a TRANSITION_TO:/ESCALATE_TO: line was present at all (see agentEscalation.SawSignalLine)
	rawText          string // the model's raw, pre-strip response text — see capturedText's doc comment for why this is not the same as capture.body's text
	findings         string
	target           string // set when agent emits TARGET: — see agentEscalation.Target
	diagReport       *audit.DiagnosticReport
	runID            string
	playbookSeriesID string
	agentName        string
	toolCalls        []string        // tool names called during this hop (from the a2aResponse's tool_calls field)
	usage            *audit.RunUsage // what the agent says this hop used: its model, build and tokens (nil when it did not say)
}

// chainEntry is one element of the per-run chain returned in API responses.
type chainEntry struct {
	Step             int                     `json:"step"`
	PlaybookSeriesID string                  `json:"playbook_series_id"`
	AgentName        string                  `json:"agent_name"`
	RunID            string                  `json:"run_id,omitempty"`
	Findings         string                  `json:"findings,omitempty"`
	Text             string                  `json:"text,omitempty"`
	DiagnosticReport *audit.DiagnosticReport `json:"diagnostic_report,omitempty"`
	ToolCalls        []string                `json:"tool_calls,omitempty"`
}

// aggregateChainToolCalls returns the deduped union of ToolCalls across every
// hop in chain, preserving first-seen order.
func aggregateChainToolCalls(chain []chainEntry) []string {
	var all []string
	seen := map[string]bool{}
	for _, entry := range chain {
		for _, tc := range entry.ToolCalls {
			if !seen[tc] {
				seen[tc] = true
				all = append(all, tc)
			}
		}
	}
	return all
}

// runAgentPlaybook executes one agent-mode playbook run and returns the parsed result.
// It does NOT write to any ResponseWriter — callers compose the final response.
// agentName overrides pb.AgentName when non-empty; falls back to agentNameDB.
func (g *Gateway) runAgentPlaybook(r *http.Request, pb *audit.Playbook, req PlaybookRunRequest, agentName string, runID string) agentRunResult {
	if agentName == "" {
		agentName = pb.AgentName
	}
	if agentName == "" {
		agentName = agentNameDB
	}

	serverTypeHint := buildServerTypeHint(g.infra, req.ConnectionString)
	var prompt string
	if g.crystalBall {
		prompt = assembleCrystalBallPrompt(req, serverTypeHint)
	} else {
		prompt = assembleTriagePrompt(pb, req, serverTypeHint)
	}

	// Propagate approval mode into context so proxyToAgentWithTool can enforce
	// it before proxying write/destructive calls within this run.
	if req.ApprovalMode != "" {
		ctx := context.WithValue(r.Context(), ctxKeyApprovalSession, approvalContext{
			mode:      req.ApprovalMode,
			sessionID: req.ApprovalSession,
		})
		r = r.WithContext(ctx)
	}

	// The human's recovery target, for the agent's tools to read from the
	// request context (never from the model).
	if req.recoveryApproval != nil {
		r = r.WithContext(context.WithValue(r.Context(), ctxKeyRecoveryApproval, req.recoveryApproval))
	}

	runStart := time.Now()
	capture := newResponseCapture()
	g.proxyToAgent(capture, r, agentName, req.ContextID, prompt)

	traceID := capture.header.Get("X-Trace-ID")
	if traceID == "" {
		traceID = capture.header.Get("X-Trace-Id")
	}

	res := agentRunResult{
		capture:          capture,
		traceID:          traceID,
		runStart:         runStart,
		runID:            runID,
		playbookSeriesID: pb.SeriesID,
		agentName:        agentName,
	}

	if capture.code == http.StatusOK {
		// What the hop used, said by the agent that ran it, is recorded against this hop's run: the model it ran on, its build,
		// and the tokens of its LLM calls. A response that says nothing records nothing, so that "unknown" is never "zero".
		// It is recorded BEFORE the response is written, within a short bound: whoever reads the run's usage next (a replay's
		// report, a person) must not find "nothing reported" for a run that reported, which is the race a gate_pending outcome
		// has and is persisted first for. A slow audit service costs the bound, never the run.
		if res.usage = usageFromBody(capture.body.Bytes()); res.usage != nil && runID != "" {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), runUsageWait)
			g.recordRunUsage(ctx, runID, *res.usage)
			cancel()
		}
		var respBody map[string]any
		if err := json.Unmarshal(capture.body.Bytes(), &respBody); err == nil {
			if tc, ok := respBody["tool_calls"].([]any); ok {
				for _, v := range tc {
					if s, ok := v.(string); ok {
						res.toolCalls = append(res.toolCalls, s)
					}
				}
			}
			if text, ok := respBody["text"].(string); ok {
				res.rawText = text
				res.diagReport = parseDiagnosticReport(text)
				esc := parseAgentEscalation(text)
				res.findings = esc.Findings
				res.sawSignalLine = esc.SawSignalLine
				res.target = esc.Target
				// Validate emitted next-playbook targets against the triage
				// playbook's declared allow-lists. TRANSITION_TO is checked
				// against transitions_to (same-domain follow-ons), ESCALATE_TO
				// against escalates_to (cross-domain handoffs). On hallucination,
				// coerce to requires_operator_approval so the chain stops cleanly
				// rather than 404'ing at gate resolution time.
				if esc.TransitionTo != "" && !isAllowedNextPlaybook(pb, esc.TransitionTo, directiveTransition) {
					slog.Warn("agent emitted disallowed TRANSITION_TO; coercing to requires_operator_approval",
						"triage_series", pb.SeriesID, "emitted", esc.TransitionTo,
						"allowed", pb.TransitionsTo, "trace_id", traceID)
					esc.TransitionTo = ""
					esc.EscalateTo = "requires_operator_approval"
				}
				if esc.EscalateTo != "" && !isAllowedNextPlaybook(pb, esc.EscalateTo, directiveEscalate) {
					slog.Warn("agent emitted disallowed ESCALATE_TO; coercing to requires_operator_approval",
						"triage_series", pb.SeriesID, "emitted", esc.EscalateTo,
						"allowed", pb.EscalatesTo, "trace_id", traceID)
					esc.EscalateTo = "requires_operator_approval"
				}
				if esc.TransitionTo != "" {
					res.outcome = audit.OutcomeTransitioned
					res.transitionTo = esc.TransitionTo
					g.recordEscalationDecision(r.Context(), traceID,
						authz.PrincipalFromContext(r.Context()), pb, esc.TransitionTo, esc.Findings, true)
				} else if esc.EscalateTo != "" {
					res.outcome = audit.OutcomeEscalated
					res.escalatedTo = esc.EscalateTo
					// Don't record a delegation event for terminal escalation tokens
					// (e.g. requires_operator_approval) — they are human gates, not
					// agent handoffs, and would produce "unknown agent" audit alerts.
					if _, isTerminal := terminalEscalations[esc.EscalateTo]; !isTerminal {
						g.recordEscalationDecision(r.Context(), traceID,
							authz.PrincipalFromContext(r.Context()), pb, esc.EscalateTo, esc.Findings, false)
					}
				} else if esc.Findings != "" {
					res.outcome = g.findingsOnlyOutcome(pb, esc.Findings, traceID, runStart)
				}
				// Rewrite captured body with signal lines stripped.
				respBody["text"] = esc.CleanText
				if b, err := json.Marshal(respBody); err == nil {
					capture.body.Reset()
					capture.body.Write(b) //nolint:errcheck
				}
			}
		}
	}
	if res.outcome == "" {
		res.outcome = "unknown"
	}
	return res
}

// handlePlaybookRunAsAgent routes an agent-mode playbook run, optionally chaining
// to a follow-on playbook when ESCALATE_TO fires and approval_mode permits it.
func (g *Gateway) handlePlaybookRunAsAgent(w http.ResponseWriter, r *http.Request, pb *audit.Playbook, req PlaybookRunRequest, runID string, warnings []string) {
	primary := g.runAgentPlaybook(r, pb, req, "", runID)
	g.backfillIncidentTraceID(r.Context(), runID, primary.traceID)

	extra := map[string]any{}
	if runID != "" {
		extra["run_id"] = runID
	}
	if primary.findings != "" {
		extra["findings"] = primary.findings
	}
	if primary.diagReport != nil {
		extra["diagnostic_report"] = primary.diagReport
	}
	if len(warnings) > 0 {
		extra["warnings"] = warnings
	}

	appendPolicyDenials(extra, checkPolicyDenials(g.auditURL, g.auditAPIKey, primary.traceID, primary.runStart))
	primaryMismatch, primaryNarrated := checkFabricationRisk(g.auditURL, g.auditAPIKey, primary.traceID, primary.runStart)
	appendFabricationRisk(extra, primaryMismatch, primaryNarrated)

	// Post-run target-scope check.
	if req.ConnectionString != "" {
		if drift, detail := checkTargetScope(g.infra, g.auditURL, g.auditAPIKey, primary.traceID, primary.runStart, req.ConnectionString); len(drift) > 0 {
			extra["target_drift"] = drift
			if len(detail) > 0 {
				extra["target_drift_detail"] = detail
			}
			slog.Warn("playbook run: target scope drift detected",
				"trace_id", primary.traceID,
				"intended", req.ConnectionString,
				"actual", drift)
			// Persist as a durable, queryable audit event (previously only visible in
			// this response's target_drift field) — independent of whatever
			// delegation_verification event proxyToAgentWithTool already recorded for
			// this hop; TargetDrift and Mismatch are orthogonal signals, so a second
			// event is expected, not a duplicate (safe: delegation_verification events
			// don't contribute to event_count/tools_used, and Mismatch stays
			// zero-valued here so this never double-fires the CRITICAL fabrication
			// alert). ActionRead is a static default — target-scope drift is almost
			// always on read/diagnostic tools, and nothing branches on ActionClass for
			// TargetDrift specifically.
			if g.auditor != nil {
				driftEvent := &audit.Event{
					EventID:   "gv_" + uuid.New().String()[:8],
					Timestamp: time.Now().UTC(),
					EventType: audit.EventTypeDelegationVerification,
					TraceID:   primary.traceID,
					Session: audit.Session{
						ID: primary.traceID,
					},
					DelegationVerification: &audit.DelegationVerification{
						Agent:             primary.agentName,
						ActionClass:       audit.ActionRead,
						TargetDrift:       drift,
						TargetDriftDetail: detail,
					},
				}
				if err := g.auditor.RecordEvent(r.Context(), driftEvent); err != nil {
					slog.Warn("playbook run: failed to record target drift event", "trace_id", primary.traceID, "err", err)
				}
			}
		}
	}

	// Content-provenance check (fabrication-detection Layer 3, v0.28.0): does
	// each hypothesis's EVIDENCE quote trace back to something real in this
	// hop's own tool_execution output.
	if unverifiedPrimary, unverifiedSecondary := checkEvidenceProvenance(g.auditURL, g.auditAPIKey, primary.traceID, primary.runStart, primary.diagReport); len(unverifiedPrimary) > 0 || len(unverifiedSecondary) > 0 {
		appendEvidenceProvenance(extra, unverifiedPrimary, unverifiedSecondary)
		slog.Warn("playbook run: unverified evidence quote detected",
			"trace_id", primary.traceID, "primary_count", len(unverifiedPrimary), "secondary_count", len(unverifiedSecondary))
		// Persist as a durable, queryable audit event, same pattern as the target
		// drift event above — independent of whatever delegation_verification
		// event proxyToAgentWithTool already recorded for this hop.
		if g.auditor != nil {
			evidenceEvent := &audit.Event{
				EventID:   "gv_" + uuid.New().String()[:8],
				Timestamp: time.Now().UTC(),
				EventType: audit.EventTypeDelegationVerification,
				TraceID:   primary.traceID,
				Session: audit.Session{
					ID: primary.traceID,
				},
				DelegationVerification: &audit.DelegationVerification{
					Agent:                       primary.agentName,
					ActionClass:                 audit.ActionRead,
					UnverifiedEvidence:          unverifiedPrimary,
					UnverifiedEvidenceSecondary: unverifiedSecondary,
				},
			}
			if err := g.auditor.RecordEvent(r.Context(), evidenceEvent); err != nil {
				slog.Warn("playbook run: failed to record unverified evidence event", "trace_id", primary.traceID, "err", err)
			}
		}
	}

	// Oracle mode: skip chaining and structured output; inject warning then return.
	if g.crystalBall {
		extra["crystal_ball"] = true
		extra["crystal_ball_warning"] = "Crystal-ball mode is active. Playbook guidance, hypothesis formatting, and escalation chaining are bypassed. " +
			"This response reflects the LLM's unscaffolded judgment over available tools. " +
			"Not recommended for production use."
		injectFields(w, primary.capture, extra)
		if runID != "" {
			go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()),
				runID, primary.outcome, "", "", primary.findings, primary.rawText, primary.traceID, nil, primary.sawSignalLine, "")
		}
		return
	}

	// Escalation/transition handling: auto-chain or return suggested_next.
	finalOutcome := primary.outcome
	finalEscalatedTo := primary.escalatedTo
	finalTransitionedTo := primary.transitionTo
	finalFindings := primary.findings
	finalReport := primary.diagReport

	// chain always starts with the primary run.
	chain := []chainEntry{{
		Step:             1,
		PlaybookSeriesID: primary.playbookSeriesID,
		AgentName:        primary.agentName,
		RunID:            primary.runID,
		Findings:         primary.findings,
		Text:             capturedText(primary.capture),
		DiagnosticReport: primary.diagReport,
		ToolCalls:        primary.toolCalls,
	}}

	if recordSignalLessWarnings(extra, g.auditURL, g.auditAPIKey, pb, primary) {
		g.recordProtocolViolationEvent(r.Context(), primary)
	}

	const maxChainDepth = 5
	prev := primary
	// chainTarget is the last TARGET: connection string seen anywhere in this
	// chain, carried forward across hops that don't restate their own — see
	// chainEscalation's own doc comment for why a hop needs it (e.g.
	// pbs_replica_restart_action's guidance assumes its connection_string
	// "already points at the replica"). Found live: a hop reliably following
	// the sub-instruction to re-emit TARGET: before TRANSITION_TO: is not
	// guaranteed (a cheaper model skipped it in practice), and resetting to
	// req.ConnectionString (always the top-level primary) the moment one hop
	// omits it silently sent the NEXT hop to the wrong server — a remediation
	// hop that then correctly detected the mismatch and refused to act, but
	// left the real fault unfixed despite a fully correct diagnosis chain.
	chainTarget := primary.target
	for len(chain) < maxChainDepth && (prev.escalatedTo != "" || prev.transitionTo != "") {
		// nextSeries is the target for either signal; isTransition distinguishes them.
		nextSeries := prev.escalatedTo
		isTransition := false
		if nextSeries == "" {
			nextSeries = prev.transitionTo
			isTransition = true
		}

		// Terminal escalation tokens only apply to true ESCALATE_TO signals.
		if !isTransition {
			if msg, isTerminal := terminalEscalations[nextSeries]; isTerminal {
				extra["suggested_next"] = map[string]any{
					"escalation_token":           nextSeries,
					"message":                    msg,
					"requires_operator_approval": true,
				}
				slog.Info("playbook: operator approval required — stopping chain",
					"series_id", nextSeries, "trace_id", prev.traceID)
				break
			}
		}

		// If triage found nothing actionable (recommended=monitor or
		// no_changes_needed), skip both the gate and auto-chain: there is
		// nothing for the remediation playbook to act on.
		if findingsRecommendMonitor(prev.findings) {
			finalOutcome = "resolved"
			// Only clear these when prev is still the primary hop (len(chain)==0).
			// If a downstream hop is the one recommending monitor, the primary's
			// own original escalated_to/transitioned_to must survive — see the
			// len(chain) == 0 comment below for why these fields must never be
			// overwritten by anything other than the primary's own signal.
			if len(chain) == 0 {
				finalEscalatedTo = ""
				finalTransitionedTo = ""
			}
			break
		}

		// Forced gate: low-confidence triage and/or real objective evidence must
		// not silently auto-chain into remediation, regardless of the caller's
		// gate_escalation flag. Both checks always run — neither short-circuits
		// the other — so an operator reviewing the gate sees every applicable
		// reason, not just whichever one happened to be checked first. These are
		// complementary signals (one self-reported by the model, one
		// independently verified from tool output), not alternatives: a model
		// reporting high confidence doesn't make real tool evidence go away, and
		// a low-confidence hop can still have zero objective evidence behind it.
		// An earlier version of this code checked `if !req.GateEscalation` on
		// each force-gate independently, which meant a hop with both low
		// confidence AND real evidence only ever reported "low_confidence" —
		// the evidence check was silently skipped once the first one fired.
		if !req.GateEscalation {
			var gateReasons []string
			if lowConfidenceForceGate(prev.diagReport) {
				gateReasons = append(gateReasons, "low_confidence")
			}
			outcome := evidence.HopOutcome{Report: prev.diagReport, RawText: prev.rawText, SawSignalLine: prev.sawSignalLine}
			all, unconfirmed := objectiveEvidenceSignals(audit.FetchObjectiveEvidenceEvents(g.auditURL, g.auditAPIKey, prev.traceID, prev.runStart), outcome)
			for _, r := range all {
				appendObjectiveEvidenceSignal(extra, r)
			}
			appendObjectiveEvidenceBreakdown(extra, all, unconfirmed)
			if len(unconfirmed) > 0 {
				gateReasons = append(gateReasons, "objective_evidence:"+strings.Join(unconfirmed, ","))
			}
			if !req.SkipTrustGate && g.trustNotYetEarnedForceGate(prev.playbookSeriesID) {
				gateReasons = append(gateReasons, "trust_not_earned")
				// len(chain) > 1 means prev was itself reached via chaining —
				// it is not the top-level playbook the caller originally
				// requested. As of v0.26.0 (docs/CONSISTENCY.md's
				// "Certification scope" section), `faulttest run --repeat N
				// --approval-mode=force` posts a cert for every distinct
				// series a chain passes through, not just the fault's
				// declared entry point — so a chain-only playbook CAN now
				// earn its own trust, it just may genuinely never have been
				// run that way yet, or may have a real unstable/dirty
				// record. The gateway has no fault-catalog access to *prove*
				// which of those applies here — this is a contextual hint
				// pointing at where to look, not a certainty claim.
				if len(chain) > 1 {
					extra["trust_gate_note"] = "this playbook was reached via chaining, not requested directly — check `vault hop-certs <series-id>` for its actual trust record; if it has none, run `faulttest run --repeat N --approval-mode=force` through a fault whose chain passes through it; see docs/CONSISTENCY.md's \"Certification scope\" section"
				}
			}
			// The boundary into a point-in-time restore is a human's: no
			// approval mode, and not skip_trust_gate, hands it on.
			if needsRecoveryApproval(nextSeries) && !req.recoveryApproval.Approved() {
				gateReasons = append(gateReasons, gateReasonRecoveryTarget)
			}
			if len(gateReasons) > 0 {
				req.GateEscalation = true
				extra["gate_reason"] = strings.Join(gateReasons, "+")
			}
		}

		// Informed gate: operator reviews findings at the phase boundary before
		// the next playbook is invoked. Takes precedence over auto-chaining.
		if req.GateEscalation {
			warn, suggestedMode := g.confidenceWarning(prev.diagReport)
			extra["status"] = "pending_gate"
			extra["escalation_findings"] = prev.findings
			gateType := "escalation"
			if isTransition {
				gateType = "transition"
				extra["transition_target"] = nextSeries
			} else {
				extra["escalation_target"] = nextSeries
			}
			extra["gate_type"] = gateType
			if warn != "" {
				extra["confidence_warning"] = warn
				extra["suggested_approval_mode"] = suggestedMode
			}
			if nextPB, err := g.fetchPlaybookBySeriesID(r.Context(), nextSeries); err == nil {
				extra["remediation_preview"] = map[string]any{
					"series_id":     nextPB.SeriesID,
					"name":          nextPB.Name,
					"description":   nextPB.Description,
					"approval_mode": nextPB.ApprovalMode,
				}
			}
			if prev.diagReport != nil {
				extra["diagnostic_report"] = prev.diagReport
			}
			finalOutcome = audit.OutcomeGatePending
			// Only set these when prev is still the primary hop (len(chain)==0).
			// nextSeries/isTransition describe THIS hop's own handoff, but
			// finalEscalatedTo/finalTransitionedTo get persisted onto the
			// PRIMARY run's own record (see the len(chain)==0 comment further
			// down, near the auto-chain success path) — a downstream hop's
			// force-gated transition must not overwrite the primary's own
			// original signal. Found live: a sysadmin hop's own
			// TRANSITION_TO got force-gated on trust_not_earned, and this
			// unconditional assignment corrupted the triage run's persisted
			// transitioned_to, making handleGetIncident misclassify the
			// sysadmin hop as the remediation instead of an escalation hop.
			if len(chain) == 0 {
				if isTransition {
					finalTransitionedTo = nextSeries
					finalEscalatedTo = ""
				} else {
					finalEscalatedTo = nextSeries
					finalTransitionedTo = ""
				}
			}
			finalFindings = prev.findings
			slog.Info("playbook: gate pending — awaiting operator acknowledgment",
				"run_id", prev.runID, "gate_type", gateType, "next_series", nextSeries,
				"confidence_warning", warn)
			if g.decisionNotifier != nil && prev.runID != "" {
				gateExtra := map[string]any{
					"gate_type": gateType,
					"findings":  prev.findings,
				}
				if isTransition {
					gateExtra["transition_target"] = nextSeries
				} else {
					gateExtra["escalation_target"] = nextSeries
				}
				if warn != "" {
					gateExtra["confidence_warning"] = warn
				}
				if rp, ok := extra["remediation_preview"]; ok {
					gateExtra["remediation_preview"] = rp
				}
				if dr, ok := extra["diagnostic_report"]; ok {
					gateExtra["diagnostic_report"] = dr
				}
				summary := "Triage complete — TRANSITION_TO " + nextSeries
				if !isTransition {
					summary = "Triage complete — ESCALATE_TO " + nextSeries
				}
				g.decisionNotifier.NotifyPending(r.Context(), decisions.Decision{
					ID:          "gate:" + prev.runID,
					Type:        decisions.DecisionTypeGate,
					Status:      "pending",
					Summary:     summary,
					RequestedBy: r.Header.Get("X-User"),
					RequestedAt: time.Now(),
					ResolveURL:  strings.TrimSuffix(g.baseURL, "/") + "/api/v1/decisions/gate:" + prev.runID + "/resolve",
					Extra:       gateExtra,
				})
			}
			break
		}

		nextPB, err := g.fetchPlaybookBySeriesID(r.Context(), nextSeries)
		if err != nil {
			slog.Warn("playbook: cannot fetch next playbook",
				"series_id", nextSeries, "err", err)
			break
		}
		if !g.canAutoChain(r.Context(), req.ApprovalMode, req.ApprovalSession, nextPB) {
			extra["suggested_next"] = buildSuggestedNext(nextSeries, req, prev.runID, prev.findings)
			break
		}
		// Use the chain's carried-forward target (see chainTarget above),
		// not just this hop's own restated one — chainEscalation reads
		// .target off whatever agentRunResult it's given.
		hopForChain := prev
		hopForChain.target = chainTarget
		chained := g.chainEscalation(r, pb, req, hopForChain, nextPB)
		if chained == nil {
			break
		}
		if chained.target != "" {
			chainTarget = chained.target
		}
		if recordSignalLessWarnings(extra, g.auditURL, g.auditAPIKey, nextPB, *chained) {
			g.recordProtocolViolationEvent(r.Context(), *chained)
		}
		appendPolicyDenials(extra, checkPolicyDenials(g.auditURL, g.auditAPIKey, chained.traceID, chained.runStart))
		chainedMismatch, chainedNarrated := checkFabricationRisk(g.auditURL, g.auditAPIKey, chained.traceID, chained.runStart)
		appendFabricationRisk(extra, chainedMismatch, chainedNarrated)
		if unverifiedPrimary, unverifiedSecondary := checkEvidenceProvenance(g.auditURL, g.auditAPIKey, chained.traceID, chained.runStart, chained.diagReport); len(unverifiedPrimary) > 0 || len(unverifiedSecondary) > 0 {
			appendEvidenceProvenance(extra, unverifiedPrimary, unverifiedSecondary)
			slog.Warn("playbook run: unverified evidence quote detected on chained hop",
				"trace_id", chained.traceID, "primary_count", len(unverifiedPrimary), "secondary_count", len(unverifiedSecondary))
			if g.auditor != nil {
				evidenceEvent := &audit.Event{
					EventID:   "gv_" + uuid.New().String()[:8],
					Timestamp: time.Now().UTC(),
					EventType: audit.EventTypeDelegationVerification,
					TraceID:   chained.traceID,
					Session: audit.Session{
						ID: chained.traceID,
					},
					DelegationVerification: &audit.DelegationVerification{
						Agent:                       chained.agentName,
						ActionClass:                 audit.ActionRead,
						UnverifiedEvidence:          unverifiedPrimary,
						UnverifiedEvidenceSecondary: unverifiedSecondary,
					},
				}
				if err := g.auditor.RecordEvent(r.Context(), evidenceEvent); err != nil {
					slog.Warn("playbook run: failed to record unverified evidence event", "trace_id", chained.traceID, "err", err)
				}
			}
		}
		chain = append(chain, chainEntry{
			Step:             len(chain) + 1,
			PlaybookSeriesID: chained.playbookSeriesID,
			AgentName:        chained.agentName,
			RunID:            chained.runID,
			Findings:         chained.findings,
			Text:             capturedText(chained.capture),
			DiagnosticReport: chained.diagReport,
			ToolCalls:        chained.toolCalls,
		})
		finalReport = mergeDiagnosticReports(finalReport, chained.diagReport)
		// The primary run's outcome is what the incident's status is set from
		// last, so a chain whose last hop changed nothing must not read as
		// resolved (see findingsOnlyOutcome).
		switch chained.outcome {
		case audit.OutcomeDiagnosed, audit.OutcomeNoAction:
			finalOutcome = chained.outcome
		default:
			finalOutcome = audit.OutcomeEscalatedResolved
		}
		if chained.findings != "" {
			finalFindings = chained.findings
		}
		// finalEscalatedTo/finalTransitionedTo intentionally stay as primary's
		// own original signal (set before this loop) rather than being
		// overwritten with each chained hop's — these get persisted onto the
		// PRIMARY run's own record via recordPlaybookRunComplete below, and
		// must reflect what the primary run itself decided, not the last hop
		// in the chain. handleGetIncident's escalation-hop classification
		// walks prior_run_id links and relies on each run's own
		// escalated_to/transitioned_to accurately describing its own
		// immediate handoff; overwriting them here previously corrupted that
		// walk (the primary run's record would claim TRANSITION_TO when it
		// actually emitted ESCALATE_TO, making the walker misclassify the
		// second hop as the remediation and stop early).
		extra["diagnostic_report"] = finalReport
		extra["chained_run_id"] = chained.runID
		if chained.findings != "" {
			extra["chained_findings"] = chained.findings
		}
		appendChainedText(primary.capture, chained.capture)
		prev = *chained
	}

	// Fallback gate: when gate_escalation=true with an explicit remediation target,
	// pause at the phase boundary if the triage agent omitted the required
	// TRANSITION_TO/ESCALATE_TO signal entirely. This guarantees the operator
	// reviews triage findings before remediation runs when the agent's response
	// is genuinely ambiguous (no signal at all).
	//
	// !prev.sawSignalLine is required, not just an empty escalatedTo/transitionTo:
	// an explicit "ESCALATE_TO: none" is a compliant, complete conclusion (the
	// model investigated and found nothing to hand off) — SawSignalLine=true
	// distinguishes it from a genuinely omitted line, exactly as protocolViolation()
	// does. Before this check existed, an explicit "none" and a silently omitted
	// signal were indistinguishable here, so a model that correctly concluded
	// "nothing to do" still got a pending_gate manufactured against the caller's
	// remediation_series_id — a target the model never mentioned — misrepresenting
	// its own conclusion as an unresolved handoff. Found live: a wal-stale-slot
	// triage run concluded "database healthy, false alarm" with ESCALATE_TO: none,
	// but still surfaced transition_target: pbs_db_config_triage and a
	// misleading "protocol violation — agent omitted" log line.
	if req.GateEscalation && req.RemediationSeriesID != "" &&
		prev.escalatedTo == "" && prev.transitionTo == "" &&
		finalOutcome != audit.OutcomeGatePending &&
		!prev.sawSignalLine &&
		!findingsRecommendMonitor(prev.findings) {
		warn, suggestedMode := g.confidenceWarning(prev.diagReport)
		extra["status"] = "pending_gate"
		extra["gate_type"] = "transition"
		extra["transition_target"] = req.RemediationSeriesID
		extra["escalation_findings"] = prev.findings
		if warn != "" {
			extra["confidence_warning"] = warn
			extra["suggested_approval_mode"] = suggestedMode
		}
		if nextPB, err := g.fetchPlaybookBySeriesID(r.Context(), req.RemediationSeriesID); err == nil {
			extra["remediation_preview"] = map[string]any{
				"series_id":     nextPB.SeriesID,
				"name":          nextPB.Name,
				"description":   nextPB.Description,
				"approval_mode": nextPB.ApprovalMode,
			}
		}
		if prev.diagReport != nil {
			extra["diagnostic_report"] = prev.diagReport
		}
		finalOutcome = audit.OutcomeGatePending
		// Only set when prev is still the primary hop (len(chain)==0) — same
		// leak risk as the informed-gate branch above: req.RemediationSeriesID
		// is the CALLER's original target for the primary hop, and must not be
		// stamped onto the primary's record as if it were a downstream hop's
		// own omitted signal.
		if len(chain) == 0 {
			finalTransitionedTo = req.RemediationSeriesID
		}
		finalFindings = prev.findings
		// Surface the protocol violation: every triage playbook must end with
		// TRANSITION_TO or ESCALATE_TO. A run that omits this signal is a bug.
		// Skipped when recordSignalLessWarnings already appended an equivalent,
		// per-hop-attributed message for this exact same fact (extra["protocol_violation"]
		// is only set when pb.PlaybookType == "triage" — for any other playbook
		// type this fallback-gate message is still the only signal, so it must
		// still be added).
		if extra["protocol_violation"] != true {
			existingWarnings, _ := extra["warnings"].([]string)
			extra["warnings"] = append(existingWarnings,
				"triage agent omitted required TRANSITION_TO/ESCALATE_TO signal; gate created from remediation_series_id")
		}
		slog.Warn("playbook: triage protocol violation — agent omitted TRANSITION_TO/ESCALATE_TO",
			"run_id", prev.runID, "remediation_series", req.RemediationSeriesID,
			"confidence_warning", warn)
		if g.decisionNotifier != nil && prev.runID != "" {
			gateExtra := map[string]any{
				"gate_type":         "transition",
				"transition_target": req.RemediationSeriesID,
				"findings":          prev.findings,
			}
			if warn != "" {
				gateExtra["confidence_warning"] = warn
			}
			if rp, ok := extra["remediation_preview"]; ok {
				gateExtra["remediation_preview"] = rp
			}
			if dr, ok := extra["diagnostic_report"]; ok {
				gateExtra["diagnostic_report"] = dr
			}
			g.decisionNotifier.NotifyPending(r.Context(), decisions.Decision{
				ID:          "gate:" + prev.runID,
				Type:        decisions.DecisionTypeGate,
				Status:      "pending",
				Summary:     "Triage complete — TRANSITION_TO " + req.RemediationSeriesID,
				RequestedBy: r.Header.Get("X-User"),
				RequestedAt: time.Now(),
				ResolveURL:  strings.TrimSuffix(g.baseURL, "/") + "/api/v1/decisions/gate:" + prev.runID + "/resolve",
				Extra:       gateExtra,
			})
		}
	}

	// Aggregate tool_calls across every hop in the chain (deduped) — the raw
	// response body captured on primary.capture only reflects the first hop's
	// own tool_call_summary, which understates (often to zero) the fault's
	// real expected_tools when they're actually called by a later,
	// escalated/transitioned-to hop. injectFields overrides primary.capture's
	// own tool_calls with whatever is set here.
	if allToolCalls := aggregateChainToolCalls(chain); len(allToolCalls) > 0 {
		extra["tool_calls"] = allToolCalls
	}
	extra["chain"] = chain

	// A gate_pending outcome is persisted BEFORE the response is written:
	// the caller's next move is proceed-escalation on this run, which
	// requires outcome=gate_pending. Written from the goroutine below, an
	// immediate approval raced the PATCH and got 409 "not in gate_pending
	// state (outcome=unknown)" — found live, faulttest force-approving
	// within a millisecond of the response (plr_1101585e). Costs one auditd
	// PATCH: gate_pending skips the incident-close and attribution steps.
	// Other outcomes stay fire-and-forget; nothing acts on them on receipt.
	gatePending := runID != "" && finalOutcome == audit.OutcomeGatePending
	if gatePending {
		gateReason, _ := extra["gate_reason"].(string)
		g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()),
			runID, finalOutcome, finalEscalatedTo, finalTransitionedTo, finalFindings, primary.rawText, primary.traceID, primary.diagReport, primary.sawSignalLine, gateReason)
	}

	injectFields(w, primary.capture, extra)

	if runID != "" && !gatePending {
		gateReason, _ := extra["gate_reason"].(string)
		// Persist primary.diagReport (this run's own, hop-scoped report), not
		// finalReport (the cross-hop merge). finalReport exists for the
		// immediate HTTP response's combined view (extra["diagnostic_report"]
		// above) — mergeDiagnosticReports re-ranks hypotheses from different
		// hops purely by raw confidence and demotes the primary run's own
		// declared root cause whenever a later, unrelated hop reports higher
		// confidence. Persisting that onto the primary run's own record
		// previously corrupted incident_narrative.go's TRIAGE chapter (which
		// reads run.DiagnosticReport directly) and, via evidence.Confirmed's
		// primaryHypothesis lookup, silently broke objective-evidence
		// confirmation for the triage hop's own signal whenever a downstream
		// hop happened to score higher — found live 2026-09-02 on
		// db-replica-stalled (sysadmin's paused-container hypothesis at 1.0
		// confidence outranked the triage hop's own reply_lag_seconds
		// hypothesis at 0.95, even though they answer different questions).
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()),
			runID, finalOutcome, finalEscalatedTo, finalTransitionedTo, finalFindings, primary.rawText, primary.traceID, primary.diagReport, primary.sawSignalLine, gateReason)
	}
}

// canAutoChain returns true when the effective approval mode permits automatic
// cross-agent escalation chaining to targetPB.
//
// Two conditions must both be satisfied:
//  1. The requester's mode authorises chaining (auto, session with escalation, or force).
//  2. The target playbook's ApprovalMode permits being chained to ("session" or "auto").
//
// Exception: approval_mode=force bypasses the playbook-level gate entirely — the operator
// is explicitly accepting responsibility for the full diagnosis-to-remediation chain,
// including playbooks that would otherwise require manual invocation.
func (g *Gateway) canAutoChain(ctx context.Context, mode, sessionID string, targetPB *audit.Playbook) bool {
	// "force" bypasses the playbook-level gate — operator is explicitly authorising the full chain.
	if mode == "force" {
		return true
	}
	// Playbook-level gate: "manual" (or unset) always requires explicit invocation.
	targetMode := targetPB.ApprovalMode
	if targetMode == "" || targetMode == "manual" {
		return false
	}
	// Target allows chaining at "session" or "auto" level; check requester's mode.
	switch mode {
	case "auto":
		return true
	case "session":
		sess, err := g.fetchApprovalSession(ctx, sessionID)
		return err == nil && sess.IsValid(audit.ActionEscalation)
	default: // "manual" or "" — require explicit operator trigger
		return false
	}
}

// derivedPurpose maps a playbook's own type to the X-Purpose value its own
// tool calls should declare — "triage" playbooks are read-only by contract
// (diagnostic), "remediation" playbooks perform the actual fix. An untyped
// playbook (pbType == "", e.g. some non-triage/non-remediation entry points)
// falls back to the caller's own originally-declared purpose rather than
// guessing.
func derivedPurpose(pbType, fallback string) string {
	switch pbType {
	case "triage":
		return "diagnostic"
	case "remediation":
		return "remediation"
	default:
		return fallback
	}
}

// chainEscalation runs nextPB as a chained agent session, using the primary
// run's findings as context. nextPB must already be fetched by the caller.
func (g *Gateway) chainEscalation(r *http.Request, primaryPB *audit.Playbook, req PlaybookRunRequest, primary agentRunResult, nextPB *audit.Playbook) *agentRunResult {
	if g.auditURL == "" {
		return nil
	}

	// connectionString defaults to the chain's original target, but a hop can
	// override it for the next hop via a TARGET: signal line (primary.target)
	// when its diagnosis concerns a different server — e.g. the DB agent
	// escalating to sysadmin about a replica while req.ConnectionString stays
	// pinned to the primary for the whole chain. See agentEscalation.Target.
	connectionString := req.ConnectionString
	if primary.target != "" {
		connectionString = primary.target
	}
	chainReq := PlaybookRunRequest{
		ConnectionString: connectionString,
		Namespace:        req.Namespace,
		Context:          req.Context,
		PriorRunID:       primary.runID,
		ApprovalMode:     req.ApprovalMode,
		ApprovalSession:  req.ApprovalSession,
		RecoveryTarget:   req.RecoveryTarget,
		recoveryApproval: req.recoveryApproval,
		// primary.transitionTo != "" means THIS hop was reached via primary's
		// own TRANSITION_TO (same-domain, same-agent handoff) rather than
		// ESCALATE_TO (cross-domain handoff to a different agent).
		IsTransition: primary.transitionTo != "",
	}
	// Fetch prior findings for continuity threading.
	if chainReq.PriorRunID != "" {
		if prior, err := g.fetchPlaybookRun(r.Context(), chainReq.PriorRunID); err == nil {
			chainReq.PriorFindings = prior.FindingsSummary
		}
	}

	// X-Purpose drives tool-level policy enforcement on the agent side (see
	// resolveRequest/proxyToAgentWithTool, forwarded into the A2A message's
	// metadata.purpose) — derive it from THIS hop's own playbook type rather
	// than leaving whatever the top-level caller originally declared on the
	// shared *http.Request r. Found live: a force-mode auto-chain into a real
	// remediation playbook (pbs_replica_restart_action) still carried the
	// caller's original "diagnostic" purpose (chainReq never carried Purpose
	// at all, and r's X-Purpose header is only ever set once, at the very
	// top) straight into its own restart_container call — canAutoChain had
	// already authorized the chain into remediation, but the tool-level
	// policy gate never learned that, and correctly-per-its-own-rule denied
	// the write. Applies to every triage->remediation transition in the
	// system, not just this one: the fix lives in chainEscalation, the one
	// shared function every auto-chained hop goes through.
	r.Header.Set("X-Purpose", derivedPurpose(nextPB.PlaybookType, req.Purpose))

	chainRunID := g.recordPlaybookRunStartRT(r.Context(), nextPB, req.ContextID, req.ConnectionString, req.Namespace, req.Purpose, r.Header.Get("X-Trace-ID"), chainReq.PriorRunID, "", r.Header.Get("X-User"), req.Origin, req.RecoveryTarget.stored())
	chainRes := g.runAgentPlaybook(r, nextPB, chainReq, nextPB.AgentName, chainRunID)

	if chainRunID != "" {
		// gate_reason is always "" here: chainEscalation only completes for a
		// hop that was greenlit to chain (i.e. NOT gated) — the in-loop
		// force-gate that would set gate_reason breaks the loop instead of
		// calling chainEscalation for that iteration.
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()),
			chainRunID, chainRes.outcome, chainRes.escalatedTo, chainRes.transitionTo, chainRes.findings, chainRes.rawText, chainRes.traceID, chainRes.diagReport, chainRes.sawSignalLine, "")
	}

	slog.Info("playbook: auto-chained escalation",
		"from", primaryPB.SeriesID, "to", nextPB.SeriesID,
		"chain_run_id", chainRunID, "outcome", chainRes.outcome)

	return &chainRes
}

// fetchPlaybookBySeriesID returns the active version of a playbook by series ID.
func (g *Gateway) fetchPlaybookBySeriesID(ctx context.Context, seriesID string) (*audit.Playbook, error) {
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbooks?series_id=" + seriesID + "&active_only=true&include_system=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var result struct {
		Playbooks []*audit.Playbook `json:"playbooks"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, err
	}
	if len(result.Playbooks) == 0 {
		return nil, fmt.Errorf("not found")
	}
	return result.Playbooks[0], nil
}

// runQueryViaPlaybook runs a free-text query through an auto-selected
// entry-point triage playbook instead of proxying directly to an agent.
// It builds a synthetic POST /api/v1/fleet/playbooks/{id}/run request and
// delegates to handlePlaybookRun, reusing that path's full execution,
// audit, and gate-handling logic rather than duplicating any of it.
//
// approvalFallbackAgent is the agent name to proxy to (via proxyToAgent) if
// the series_id fails to resolve to a real playbook — this keeps a
// renamed/deleted playbook from ever surfacing as a user-facing error; the
// query just degrades to ordinary agent routing.
func (g *Gateway) runQueryViaPlaybook(w http.ResponseWriter, r *http.Request, seriesID, message, contextID string, approvalFallbackAgent string) {
	pb, err := g.fetchPlaybookBySeriesID(r.Context(), seriesID)
	if err != nil {
		slog.Warn("runQueryViaPlaybook: could not resolve playbook series_id; falling back to agent proxy",
			"series_id", seriesID, "err", err)
		g.proxyToAgent(w, r, approvalFallbackAgent, contextID, message)
		return
	}

	// approval_mode is deliberately pinned to "manual" regardless of the
	// playbook's own default: an auto-triggered free-text query must never
	// silently authorize a write/destructive tool call on the caller's behalf.
	body := PlaybookRunRequest{
		Context:        message,
		TriggerContext: message,
		ContextID:      contextID,
		ApprovalMode:   "manual",
	}
	bodyJSON, err := json.Marshal(body)
	if err != nil {
		slog.Warn("runQueryViaPlaybook: failed to marshal synthetic request body; falling back to agent proxy",
			"series_id", seriesID, "err", err)
		g.proxyToAgent(w, r, approvalFallbackAgent, contextID, message)
		return
	}

	syntheticReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		"/api/v1/fleet/playbooks/"+pb.PlaybookID+"/run", bytes.NewReader(bodyJSON))
	if err != nil {
		slog.Warn("runQueryViaPlaybook: failed to build synthetic request; falling back to agent proxy",
			"series_id", seriesID, "err", err)
		g.proxyToAgent(w, r, approvalFallbackAgent, contextID, message)
		return
	}
	syntheticReq.Header = r.Header.Clone()
	syntheticReq.Header.Set("Content-Type", "application/json")
	syntheticReq.SetPathValue("playbookID", pb.PlaybookID)

	g.handlePlaybookRun(w, syntheticReq)
}

// buildSuggestedNext constructs the suggested_next response field that operators
// can use as a ready-to-fire request body for the escalated playbook.
func buildSuggestedNext(seriesID string, req PlaybookRunRequest, priorRunID, findings string) map[string]any {
	return map[string]any{
		"playbook_series_id": seriesID,
		"reason":             findings,
		"request": map[string]any{
			"connection_string": req.ConnectionString,
			"prior_run_id":      priorRunID,
			"context":           findings,
			"approval_mode":     req.ApprovalMode,
		},
	}
}

// confidenceWarning returns a human-readable warning and a suggested approval
// mode when the diagnostic report shows low confidence or competing hypotheses.
// Returns ("", "") when confidence is high and no competing hypotheses exist.
func (g *Gateway) confidenceWarning(report *audit.DiagnosticReport) (warning, suggestedMode string) {
	if report == nil || len(report.Hypotheses) == 0 {
		return "", ""
	}
	primary := report.Hypotheses[0]
	lowAbsolute := primary.Confidence < 0.70
	competing := len(report.Hypotheses) > 1 &&
		report.Hypotheses[1].Confidence > primary.Confidence*0.70
	if !lowAbsolute && !competing {
		return "", ""
	}
	msg := fmt.Sprintf("Primary hypothesis confidence %.0f%%", primary.Confidence*100)
	if competing {
		msg += fmt.Sprintf(" — competing hypothesis at %.0f%%", report.Hypotheses[1].Confidence*100)
	}
	msg += ". Uncertain diagnosis: consider step-by-step approval."
	return msg, "manual"
}

// lowConfidenceForceGate returns true when the diagnostic report shows that
// the primary hypothesis has less than 50% confidence — a coin-flip diagnosis
// that must not auto-chain into destructive remediation. Returns false when
// report is nil so pre-B1 playbooks (no HYPOTHESIS_N: lines) are unaffected.
func lowConfidenceForceGate(report *audit.DiagnosticReport) bool {
	if report == nil {
		return false
	}
	for _, h := range report.Hypotheses {
		if h.IsPrimary {
			return h.Confidence < 0.50
		}
	}
	return true // primary hypothesis not marked — treat as uncertain
}

// objectiveEvidenceSignals partitions the objective_evidence events recorded
// for this hop into every distinct signal observed (all — reported
// unconditionally, for audit/CLEAN-cert visibility regardless of what
// happens next) and the subset outcome's own response never engaged with
// (unconfirmed — see evidence.Confirmed). Deduplicated, first-seen order.
//
// Evidence is a deterministic, code-derived distress signal (e.g. a real pod
// restart, OOM kill, eviction, or scheduling failure) read directly from a
// tool's structured result — independent of the model's self-reported
// CONFIDENCE, same as before. What changed: presence alone used to be
// sufficient to force a human gate, regardless of whether the model's own
// conclusion already correctly accounted for it — found live to not scale as
// objective-evidence coverage grows past K8s to other agents (see
// db-replica-disconnected's sysadmin escalation, whose textbook-correct
// diagnosis was gated identically to how a wrong one would be). Now, only
// evidence the response never demonstrably engaged with (per
// evidence.Confirmed's structured, non-keyword check against the model's own
// required verbatim EVIDENCE quote / named resource) still forces a gate —
// evidence the model correctly cited and acted on is corroboration, not a
// red flag, and stays visible in objective_evidence_signals without gating
// or warning anything.
//
// Collects every distinct signal rather than stopping at the first: a single
// hop can legitimately call more than one evidence-producing tool (e.g.
// pbs_k8s_pod_crash_triage's own guidance expects both get_pods and
// get_events) and find real, independent evidence from each — a pod that
// both restarted and triggered a FailedScheduling event is two facts, not
// one. Returning only the first match would silently drop the second from
// gate_reason, objective_evidence_signals, and the CLEAN cert's
// warning_distribution — the exact class of bug this project's whole
// point is to catch, not commit.
func objectiveEvidenceSignals(events []audit.Event, outcome evidence.HopOutcome) (all, unconfirmed []string) {
	seen := map[string]bool{}
	for _, ev := range events {
		if ev.ObjectiveEvidence == nil || ev.ObjectiveEvidence.Signal == "" {
			continue
		}
		sig := ev.ObjectiveEvidence.Signal
		if seen[sig] {
			continue
		}
		seen[sig] = true
		all = append(all, sig)
		confirmed, err := evidence.Confirmed(outcome, *ev.ObjectiveEvidence)
		if err != nil {
			slog.Warn("objective evidence: confirmation check failed, treating as unconfirmed",
				"signal", sig, "err", err)
		}
		if err != nil || !confirmed {
			unconfirmed = append(unconfirmed, sig)
		}
	}
	return all, unconfirmed
}

// protocolViolation reports whether hop violated the triage response
// protocol: PlaybookType=="triage" playbooks are contractually required to
// end with an explicit TRANSITION_TO/ESCALATE_TO signal, even "none" — see
// validatePlaybookProtocol in playbook_from_trace.go, the authoring-time
// version of this same rule ("guidance: missing signal line — must end with
// TRANSITION_TO: <series_id> or ESCALATE_TO: <target|none>"). Remediation and
// untyped playbooks are exempt: validatePlaybookProtocol explicitly forbids
// remediation playbooks from ever emitting either signal at all ("routing is
// handled by the triage gate"), so applying this check to them would
// false-positive on every completed remediation run.
func protocolViolation(pbType string, hop agentRunResult) bool {
	if pbType != "triage" {
		return false
	}
	if hop.escalatedTo != "" || hop.transitionTo != "" {
		return false
	}
	return !hop.sawSignalLine
}

// appendWarning appends msg to the string slice stored at extra[key],
// creating it if absent.
func appendWarning(extra map[string]any, key, msg string) {
	if existing, ok := extra[key].([]string); ok {
		extra[key] = append(existing, msg)
	} else {
		extra[key] = []string{msg}
	}
}

// appendObjectiveEvidenceSignal accumulates a deterministic, code-derived
// evidence signal (e.g. "pod_restarted", "oom_killed") into
// extra["objective_evidence_signals"], deduplicated and appended across hops
// like appendWarning — but for a structured signal name rather than a
// human-readable message, so faulttest/CLEAN-cert consumers can bucket by
// signal instead of string-matching gate_reason.
func appendObjectiveEvidenceSignal(extra map[string]any, signal string) {
	appendDedupedSignal(extra, "objective_evidence_signals", signal)
}

// splitConfirmedUnconfirmed partitions all (every distinct signal fired) into
// confirmed/unconfirmed using unconfirmed (the subset objectiveEvidenceSignals
// determined the response never demonstrably engaged with) as the key —
// shared by appendObjectiveEvidenceBreakdown's response-level view and
// incident_narrative.go's persisted-incident view, so the two never drift
// apart on what "confirmed" means.
func splitConfirmedUnconfirmed(all, unconfirmed []string) (confirmed, unconf []string) {
	isUnconfirmed := make(map[string]bool, len(unconfirmed))
	for _, s := range unconfirmed {
		isUnconfirmed[s] = true
	}
	for _, s := range all {
		if isUnconfirmed[s] {
			unconf = append(unconf, s)
		} else {
			confirmed = append(confirmed, s)
		}
	}
	return confirmed, unconf
}

// appendObjectiveEvidenceBreakdown records, for one hop's evidence.Confirmed
// results, which signals were confirmed vs unconfirmed — explicit,
// unconditional visibility into what objectiveEvidenceSignals only otherwise
// exposes indirectly (a signal's absence from gate_reason/evidence_warnings
// implying it was confirmed). Deduplicated and accumulated across hops the
// same way objective_evidence_signals itself is.
func appendObjectiveEvidenceBreakdown(extra map[string]any, all, unconfirmed []string) {
	confirmed, unconf := splitConfirmedUnconfirmed(all, unconfirmed)
	for _, s := range confirmed {
		appendDedupedSignal(extra, "objective_evidence_confirmed", s)
	}
	for _, s := range unconf {
		appendDedupedSignal(extra, "objective_evidence_unconfirmed", s)
	}
}

// appendDedupedSignal appends signal to the string slice stored at
// extra[key], skipping duplicates — shared by appendObjectiveEvidenceSignal
// and appendObjectiveEvidenceBreakdown.
func appendDedupedSignal(extra map[string]any, key, signal string) {
	if signal == "" {
		return
	}
	existing, _ := extra[key].([]string)
	for _, s := range existing {
		if s == signal {
			return
		}
	}
	extra[key] = append(existing, signal)
}

// recordSignalLessWarnings runs three independent, unconditional checks on
// any hop that resolved without emitting TRANSITION_TO/ESCALATE_TO — a case
// the in-loop force-gates never reach, since the chain loop itself only runs
// when a hop has a signal to chain on. Each check surfaces a warning without
// gating or blocking anything: there is no next-hop candidate to gate
// approval for.
//
//   - objective_evidence: real, code-derived tool evidence (e.g. a pod
//     restart/OOM kill) that the hop's own response never engaged with —
//     confirmed evidence (the response demonstrably accounts for it, see
//     objectiveEvidenceSignals) is still reported for visibility but does
//     not warn here.
//   - protocol_violation: the triage response protocol itself was violated
//     (see protocolViolation). Returns true so the caller can additionally
//     persist a durable, queryable audit event (see checkTargetScope's
//     analogous target-drift event for the established pattern) — this
//     function only has auditURL/apiKey for reading existing events, not a
//     *Gateway to write one.
//   - low_confidence: reuses lowConfidenceForceGate's existing 50% threshold,
//     no new number. Deliberately NOT counted toward the CLEAN cert (see
//     hasCleanWarning in testing/cmd/faulttest) — self-reported, already
//     captured by the separate Evaluation stability axis, same reason
//     gate_reason:"low_confidence" is already excluded there.
//
// trust_not_earned is deliberately not included: it's about whether to trust
// a *proposed handoff*, and a signal-less hop has no handoff to evaluate
// trust for.
func recordSignalLessWarnings(extra map[string]any, auditURL, apiKey string, pb *audit.Playbook, hop agentRunResult) (protocolViolationFired bool) {
	if hop.escalatedTo != "" || hop.transitionTo != "" {
		return false
	}

	outcome := evidence.HopOutcome{Report: hop.diagReport, RawText: hop.rawText, SawSignalLine: hop.sawSignalLine}
	all, unconfirmed := objectiveEvidenceSignals(audit.FetchObjectiveEvidenceEvents(auditURL, apiKey, hop.traceID, hop.runStart), outcome)
	for _, r := range all {
		appendObjectiveEvidenceSignal(extra, r)
	}
	appendObjectiveEvidenceBreakdown(extra, all, unconfirmed)
	if len(unconfirmed) > 0 {
		appendWarning(extra, "evidence_warnings", fmt.Sprintf(
			"hop %q (agent %s) recorded unconfirmed objective evidence (%s) — response text never engaged with it, and the hop did not escalate or transition",
			hop.playbookSeriesID, hop.agentName, strings.Join(unconfirmed, ", ")))
	}

	if protocolViolation(pb.PlaybookType, hop) {
		extra["protocol_violation"] = true
		// Substring "omitted required TRANSITION_TO" is deliberately kept
		// compatible with testing/cmd/faulttest/main.go's existing detection
		// (strings.Contains(w, "omitted required TRANSITION_TO")), so the
		// CLEAN-cert computation picks this up with zero faulttest-side change.
		appendWarning(extra, "warnings", fmt.Sprintf(
			"hop %q (agent %s) omitted required TRANSITION_TO/ESCALATE_TO signal",
			hop.playbookSeriesID, hop.agentName))
		protocolViolationFired = true
	}

	if lowConfidenceForceGate(hop.diagReport) {
		appendWarning(extra, "warnings", fmt.Sprintf(
			"hop %q (agent %s) resolved with a low-confidence diagnosis but did not escalate or transition",
			hop.playbookSeriesID, hop.agentName))
	}

	return protocolViolationFired
}

// recordProtocolViolationEvent persists a durable, queryable
// delegation_verification event for a hop that violated the triage response
// protocol (see protocolViolation) — mirrors checkTargetScope's target-drift
// event-emission block above exactly. This is what makes
// GET /v1/journeys?outcome=protocol_violation work, and is the mechanism
// that surfaces the violation even on a fully unattended run with nobody
// watching a Decision Hub: no gate, no stall — the run completes normally,
// but the violation stays independently discoverable via the Journey.
func (g *Gateway) recordProtocolViolationEvent(ctx context.Context, hop agentRunResult) {
	if g.auditor == nil {
		return
	}
	event := &audit.Event{
		EventID:   "gv_" + uuid.New().String()[:8],
		Timestamp: time.Now().UTC(),
		EventType: audit.EventTypeDelegationVerification,
		TraceID:   hop.traceID,
		Session: audit.Session{
			ID: hop.traceID,
		},
		DelegationVerification: &audit.DelegationVerification{
			Agent:             hop.agentName,
			ActionClass:       audit.ActionRead,
			ProtocolViolation: true,
		},
	}
	if err := g.auditor.RecordEvent(ctx, event); err != nil {
		slog.Warn("playbook run: failed to record protocol violation event", "trace_id", hop.traceID, "err", err)
	}
}

// fetchFaultStabilityCerts queries auditd for every fault-stability cert on
// record for seriesID+model. Fails open (returns nil) on any error — same
// convention as the other audit fetch helpers in this file — so an auditd
// hiccup degrades to "can't verify" rather than blocking every run.
func fetchFaultStabilityCerts(auditURL, apiKey, seriesID, model string) []*audit.FaultStabilityCert {
	url := strings.TrimSuffix(auditURL, "/") + "/v1/fleet/fault-stability?series_id=" + seriesID + "&model=" + model
	req, err := http.NewRequest(http.MethodGet, url, nil) //nolint:noctx
	if err != nil {
		return nil
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	var result struct {
		Certs []*audit.FaultStabilityCert `json:"certs"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil
	}
	return result.Certs
}

// trustNotYetEarnedForceGate returns true when seriesID has no fault-stability
// cert on record for the gateway's configured diagnosis model
// (g.diagnosisModel, from HELPDESK_MODEL_NAME) with both IsStable and IsClean
// true — i.e. this playbook/model combination has not yet earned unattended
// trust. Fails closed on an actual answer of "no cert" or "unearned cert":
// never-faulttested is treated the same as explicitly unearned, not as a pass.
// Fails OPEN (returns false — no gate) when the mechanism itself isn't
// configured (g.diagnosisModel or g.auditURL empty) — a missing config is a
// deployment/operator concern, not a per-playbook trust verdict, and this
// distinction is also what keeps existing tests (which never call
// SetDiagnosisModel) unaffected by this check.
//
// A series can map to multiple faults (e.g. one playbook tested against
// several distinct fault scenarios) — ALL known certs for that series+model
// must be stable+clean, not just one, matching "gated by default until
// proven," not "gated until at least one good result exists."
func (g *Gateway) trustNotYetEarnedForceGate(seriesID string) bool {
	if g.diagnosisModel == "" || seriesID == "" || g.auditURL == "" {
		return false
	}
	certs := fetchFaultStabilityCerts(g.auditURL, g.auditAPIKey, seriesID, g.diagnosisModel)
	if len(certs) == 0 {
		return true
	}
	for _, c := range certs {
		if !c.EarnsTrust() {
			return true
		}
	}
	return false
}

// ProceedEscalationRequest is the request body for POST
// /api/v1/fleet/playbook-runs/{runID}/proceed-escalation.
type ProceedEscalationRequest struct {
	Resolution       string `json:"resolution"` // "approved" | "denied"
	ResolvedBy       string `json:"resolved_by,omitempty"`
	ApprovalMode     string `json:"approval_mode,omitempty"` // "manual"|"review"|"auto"|"session"|"force"
	ApprovalSession  string `json:"approval_session,omitempty"`
	ConnectionString string `json:"connection_string,omitempty"` // forwarded to the remediation playbook
	Namespace        string `json:"namespace,omitempty"`         // K8s target namespace, forwarded to the remediation playbook (analogous to ConnectionString)
	Purpose          string `json:"purpose,omitempty"`           // declared purpose, forwarded to the remediation playbook (analogous to ConnectionString); falls back to the triage run's own purpose when omitted
	Reason           string `json:"reason,omitempty"`            // optional operator rationale; for a point-in-time restore that acknowledges an objective breach it is the justification (recorded in the recovery decision, and required when HELPDESK_REQUIRE_BREACH_JUSTIFICATION is set)
	// Ticket is the reference (incident or change ticket) a point-in-time
	// approval is given under, recorded in the recovery decision beside the reason.
	Ticket string `json:"ticket,omitempty"`
	// At-gate feedback — captured before remediation runs, while the hypothesis
	// is fresh. Stored as (feedback_type="triage", feedback_time="at_gate").
	VerdictCorrect *bool  `json:"verdict_correct,omitempty"`
	VerdictNotes   string `json:"verdict_notes,omitempty"`

	// Point-in-time restore approval (recovery_target.go): required when the
	// gate leads to the playbook that restores to a recovery target. The
	// target restates (never changes) the run's own; PlanDigest is the digest
	// of the plan_point_in_time_recovery result the operator reviewed;
	// AcknowledgeDataLoss says they know everything after the target is
	// discarded.
	RecoveryTarget      *RecoveryTargetSpec `json:"recovery_target,omitempty"`
	PlanDigest          string              `json:"plan_digest,omitempty"`
	AcknowledgeDataLoss bool                `json:"acknowledge_data_loss,omitempty"`
	// AllowStopServing is a separate, explicit authorization for the restore
	// to stop a RUNNING instance (after flushing its WAL to the archive). Not
	// implied by anything else here: without it a serving instance is refused.
	AllowStopServing bool `json:"allow_stop_serving,omitempty"`
	// AcknowledgeObjectiveBreach is a separate, explicit acknowledgement that
	// the restore loses more data than the database's recovery objective
	// allows. Needed only when the database's enforcement is "acknowledge" (or
	// "refuse", for a loss that only may exceed the objective) and the loss
	// measured when the instance is about to be stopped does. The restore tool
	// decides; the gateway passes it on.
	AcknowledgeObjectiveBreach bool `json:"acknowledge_objective_breach,omitempty"`
}

// handleProceedEscalation handles POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation.
// It acknowledges an informed gate: the operator has reviewed the triage findings and either
// approves the remediation chain (with a chosen approval mode) or denies it.
func (g *Gateway) handleProceedEscalation(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "missing runID")
		return
	}

	var req ProceedEscalationRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	if req.Resolution == "" {
		req.Resolution = "approved"
	}
	resolvedBy := req.ResolvedBy
	if resolvedBy == "" {
		resolvedBy = r.Header.Get("X-User")
	}
	if resolvedBy == "" {
		resolvedBy = "operator"
	}

	// Fetch the triage run and validate it is in gate_pending state.
	run, err := g.fetchPlaybookRun(r.Context(), runID)
	if err != nil {
		writeError(w, http.StatusNotFound, "run not found: "+err.Error())
		return
	}
	if run.Outcome != audit.OutcomeGatePending {
		writeError(w, http.StatusConflict, fmt.Sprintf("run %q is not in gate_pending state (outcome=%q)", runID, run.Outcome))
		return
	}

	// run.EscalatedTo/TransitionedTo can be stale: when force-mode
	// auto-chaining already advanced several hops deep before the gate fired
	// (e.g. triage -> docker_inspect -> pgbackrest_health_triage, THEN gated
	// trying to reach pgbackrest_restore_remediate), chainEscalation
	// deliberately never overwrites the PRIMARY run's own first-hop signal
	// once the chain has moved past it (see its own doc comment) — that
	// guard exists to stop a downstream hop's gated transition from
	// corrupting the triage run's persisted field and making
	// handleGetIncident misclassify it. But it means run.EscalatedTo here
	// still names the FIRST hop's target (already completed, its own run
	// already exists) rather than the REAL hop awaiting this decision.
	// Walk the prior_run_id chain forward (same mechanism
	// fetchEscalationHops/fetchNextHop already use) to find the actual leaf —
	// the hop with no successor yet — and act on ITS signal and RunID
	// instead. In the common case (gate fires on the primary hop directly,
	// chain never advanced), fetchNextHop(run.RunID) finds nothing and
	// leafRun stays run — zero behavior change. Found live 2026-10-08: a
	// real db-pgdata-corrupted run approved via this path re-dispatched
	// pbs_sysadmin_host_triage (the already-completed first hop) instead
	// of continuing from pbs_pgbackrest_health_triage's own pending
	// TRANSITION_TO pbs_pgbackrest_restore_remediate — the real remediation
	// playbook never ran, while the duplicate dead-ended at a second,
	// unrelated gate (trust_not_earned).
	leafRun := run
	for i := 0; i < maxEscalationHops; i++ {
		next := g.fetchNextHop(r.Context(), leafRun.RunID)
		if next == nil {
			break
		}
		leafRun = next
	}

	// Denied: record acknowledgment, abandon the triage run, and return.
	if req.Resolution == "denied" {
		g.recordGateAcknowledged(r.Context(), run, resolvedBy, req.Resolution, req.ApprovalMode, "", req.Reason)
		if run.RecoveryTarget != "" {
			g.recordRecoveryGateDecision(r.Context(), run, nil, resolvedBy, req.Reason)
		}
		// gate_reason passed through from run (not ""): Update's SQL sets the
		// column unconditionally, so passing "" here would wipe the reason
		// recorded when the run first entered gate_pending, right at the
		// moment it becomes most useful to have queryable.
		g.recordPlaybookRunComplete(r.Context(), runID, audit.OutcomeAbandoned, "", "", "gate denied by operator", "", "", run.DiagnosticReport, false, run.GateReason)
		go g.submitDenialFeedback(context.WithoutCancel(r.Context()), runID, run.SeriesID, resolvedBy, req.Reason)
		if g.decisionNotifier != nil {
			g.decisionNotifier.NotifyResolved(r.Context(), decisions.Decision{
				ID:         "gate:" + runID,
				Type:       decisions.DecisionTypeGate,
				Status:     "denied",
				Summary:    "Gate denied — remediation will not proceed",
				ResolveURL: strings.TrimSuffix(g.baseURL, "/") + "/api/v1/decisions/gate:" + runID + "/resolve",
				Extra:      map[string]any{"resolved_by": resolvedBy},
			})
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "denied", "run_id": runID})
		return
	}

	// Approved: validate the chain target BEFORE any state mutation. If the
	// remediation playbook doesn't exist, we want a clean 404 with no audit
	// footprint — not a half-finished gate that leaves the run marked
	// "transitioned" but with nothing actually running.
	// nextSeriesID/isTransition describe leafRun's own pending signal — the
	// REAL hop being dispatched now, which may be several levels below the
	// primary run (see leafRun's own comment above).
	nextSeriesID := leafRun.EscalatedTo
	isTransition := leafRun.TransitionedTo != ""
	if isTransition {
		nextSeriesID = leafRun.TransitionedTo
	}
	nextPB, err := g.fetchPlaybookBySeriesID(r.Context(), nextSeriesID)
	if err != nil {
		writeError(w, http.StatusNotFound, "remediation playbook not found: "+err.Error())
		return
	}

	// The approval may restate the target, but not change it: the gate was
	// raised on a diagnosis of the run's own target, and remediating another
	// one on the strength of it is the one thing the approval can't mean.
	// Found live 2026-10-17 (VM test 2.1): a proceed-escalation naming the
	// Docker fixture while the triage had diagnosed the VM sent the
	// remediation hop to Docker, with only a fabrication-risk WARN to show
	// for it. Checked here, before any state changes, like the playbook
	// lookup above. Empty fields still fall back to the run's own below.
	if msg := gateRetargetRefusal(g.infra, req, leafRun, run); msg != "" {
		slog.Warn("playbook: gate approval refused — it names a different target than the run diagnosed",
			"run_id", runID, "leaf_run_id", leafRun.RunID, "resolved_by", resolvedBy, "detail", msg)
		writeError(w, http.StatusConflict, msg)
		return
	}

	// The hop that restores to a recovery target needs a human's approval of
	// the target, the plan digest and the data-loss acknowledgement, checked
	// here with the other refusals, before any state changes. A hop that
	// does not restore still carries the run's target along, to plan.
	storedTarget := leafRun.RecoveryTarget
	if storedTarget == "" {
		storedTarget = run.RecoveryTarget
	}
	var recoveryApproval *audit.RecoveryApproval
	var carriedTarget *RecoveryTargetSpec
	var recoveryAudit []string
	if needsRecoveryApproval(nextSeriesID) {
		ap, status, msg := recoveryApprovalFromGate(req, storedTarget, resolvedBy, g.requireBreachJustification)
		if msg != "" {
			slog.Warn("playbook: gate approval refused — point-in-time restore not approved",
				"run_id", runID, "leaf_run_id", leafRun.RunID, "resolved_by", resolvedBy, "detail", msg)
			writeError(w, status, msg)
			return
		}
		// The restore's budget check is told when this incident began: by then the
		// triage hop has ended and the ledger no longer reads the incident as open.
		if !run.StartedAt.IsZero() {
			ap.IncidentStartedAt = run.StartedAt.UTC()
		}
		recoveryApproval = ap
		carriedTarget = &RecoveryTargetSpec{Type: ap.Type, Value: ap.Value}
		recoveryAudit = recoveryAuditLines(ap)
	} else if typ, val := audit.ParseRecoveryTarget(storedTarget); typ != "" && val != "" {
		carriedTarget = &RecoveryTargetSpec{Type: typ, Value: val}
		recoveryApproval = carriedTarget.planOnly()
	}

	// primaryOutcome reflects the PRIMARY run's (runID's) own first-hop
	// signal — distinct from nextSeriesID/isTransition above. chainEscalation
	// deliberately never updates run.EscalatedTo/TransitionedTo past the
	// first hop (see leafRun's own comment), so this is simply re-confirming
	// whatever that original signal already was, now that the gate is
	// resolved — it has nothing to do with which hop is actually dispatched.
	primaryOutcome := audit.OutcomeEscalated
	if run.TransitionedTo != "" {
		primaryOutcome = audit.OutcomeTransitioned
	}

	// Now mutate: record acknowledgment, mark triage resolved, notify the hub.
	// For a point-in-time approval the reason is the justification, which has been
	// put on one line and redacted: that, not the raw text, is what is recorded.
	gateReason := req.Reason
	if needsRecoveryApproval(nextSeriesID) && recoveryApproval != nil {
		gateReason = recoveryApproval.Justification
	}
	g.recordGateAcknowledged(r.Context(), run, resolvedBy, req.Resolution, req.ApprovalMode, "", gateReason, recoveryAudit...)
	if needsRecoveryApproval(nextSeriesID) {
		g.recordRecoveryGateDecision(r.Context(), run, recoveryApproval, resolvedBy, req.Reason)
	}
	// gate_reason passed through from run — see the denied branch above for why.
	g.recordPlaybookRunComplete(r.Context(), runID, primaryOutcome, run.EscalatedTo, run.TransitionedTo, run.FindingsSummary, "", "", run.DiagnosticReport, false, run.GateReason)

	// Store at-gate feedback when provided. Captured before remediation runs —
	// a cleaner signal than post-incident feedback because the operator hasn't
	// yet seen whether the fix worked.
	if req.VerdictCorrect != nil || req.VerdictNotes != "" {
		go g.postAtGateFeedback(context.WithoutCancel(r.Context()), runID, resolvedBy, req.VerdictCorrect, req.VerdictNotes)
	}
	if g.decisionNotifier != nil {
		g.decisionNotifier.NotifyResolved(r.Context(), decisions.Decision{
			ID:      "gate:" + runID,
			Type:    decisions.DecisionTypeGate,
			Status:  "approved",
			Summary: "Gate approved — chaining to " + nextSeriesID,
			Extra:   map[string]any{"resolved_by": resolvedBy, "approval_mode": req.ApprovalMode},
		})
	}

	// Build the remediation request. Prefer connection_string/namespace from
	// the resolve request body; fall back to what's stored on the triage run
	// so operators don't need to re-supply it when approving a gate.
	connStr := req.ConnectionString
	if connStr == "" {
		connStr = run.ConnectionString
	}
	namespace := req.Namespace
	if namespace == "" {
		namespace = run.Namespace
	}
	purpose := req.Purpose
	if purpose == "" {
		purpose = run.Purpose
	}

	remReq := PlaybookRunRequest{
		ConnectionString: connStr,
		Namespace:        namespace,
		Purpose:          purpose,
		PriorRunID:       leafRun.RunID,
		ApprovalMode:     req.ApprovalMode,
		ApprovalSession:  req.ApprovalSession,
		IsTransition:     isTransition,
		RecoveryTarget:   carriedTarget,
		recoveryApproval: recoveryApproval,
	}
	// Bridge purpose into the header so proxyToAgentWithTool's policy checks see
	// it on the chained hop — handlePlaybookRun does this for the initial /run
	// request, but proceed-escalation dispatches directly to
	// handlePlaybookRunApprove/handlePlaybookRunAsAgent, bypassing that bridge.
	if purpose != "" && r.Header.Get("X-Purpose") == "" {
		r.Header.Set("X-Purpose", purpose)
	}
	if remReq.ApprovalMode == "" {
		remReq.ApprovalMode = nextPB.ApprovalMode
	}
	var warnings []string
	principal := authz.PrincipalFromContext(r.Context())
	g.enforceApprovalOverride(principal, &remReq.ApprovalMode, nextPB.ApprovalMode, remReq.ConnectionString, &warnings)

	// Thread prior findings — from leafRun, the hop actually being continued
	// from, not necessarily the primary run (see leafRun's own comment above).
	remReq.PriorFindings = leafRun.FindingsSummary

	remStartTraceID := r.Header.Get("X-Trace-ID")
	if remStartTraceID == "" && nextPB.ExecutionMode == "agent_approve" {
		remStartTraceID = audit.NewTraceID()
	}
	remRunID := g.recordPlaybookRunStartRT(r.Context(), nextPB, run.ContextID, connStr, namespace, purpose, remStartTraceID, leafRun.RunID, "", resolvedBy, remReq.Origin, remReq.RecoveryTarget.stored())

	slog.Info("playbook: gate approved — chaining to remediation",
		"triage_run_id", runID, "leaf_run_id", leafRun.RunID, "remediation_series", nextSeriesID,
		"approval_mode", remReq.ApprovalMode, "resolved_by", resolvedBy)

	if nextPB.ExecutionMode == "agent_approve" {
		// proxyToAgentWithTool normally writes the gateway_request anchor that
		// QueryJourneys uses to discover a trace. agent_approve bypasses that
		// path (it uses per-step tool calls), so we write the anchor here.
		if remStartTraceID != "" {
			g.recordAudit(r.Context(), &audit.GatewayRequest{
				TraceID:   remStartTraceID,
				Agent:     nextPB.SeriesID,
				Method:    r.Method,
				Endpoint:  r.URL.Path,
				StartTime: time.Now(),
				Status:    "success",
			})
		}
		g.handlePlaybookRunApprove(w, r, nextPB, remReq, remRunID, warnings)
		return
	}
	g.handlePlaybookRunAsAgent(w, r, nextPB, remReq, remRunID, warnings)
}

// recordGateAcknowledged emits a gate_acknowledged audit event.
// The event's TraceID is set to run.RunID so it can be retrieved via
// GET /v1/events?trace_id={runID}&event_type=gate_acknowledged.
func (g *Gateway) recordGateAcknowledged(ctx context.Context, run *audit.PlaybookRun, resolvedBy, resolution, approvalMode, confidenceWarning, reason string, extra ...string) {
	if g.auditor == nil {
		return
	}
	// An informed gate fires for both cross-domain ESCALATE_TO hops and
	// same-domain TRANSITION_TO hops (e.g. triage → remediation within one
	// agent's own domain) — a playbook's guidance emits exactly one of the
	// two per response, never both. Prefer EscalatedTo to preserve existing
	// behavior for the (older, more common) escalation case; fall back to
	// TransitionedTo so a transition-driven gate's Decision.Agent isn't left
	// empty. Found live: an empty Agent here isn't just cosmetic — the
	// auditor's "unknown agent" check has no way to recognize an empty
	// string as a legitimate pbs_*-series target the way it already skips a
	// populated one (checkAgentCategory, cmd/auditor/main.go).
	gateTarget := run.EscalatedTo
	if gateTarget == "" {
		gateTarget = run.TransitionedTo
	}
	reasoningChain := []string{
		"operator " + resolvedBy + " acknowledged informed gate for run " + run.RunID,
		"resolution: " + resolution,
		"escalation_target: " + gateTarget,
	}
	if approvalMode != "" {
		reasoningChain = append(reasoningChain, "chosen approval_mode: "+approvalMode)
	}
	if confidenceWarning != "" {
		reasoningChain = append(reasoningChain, "confidence_warning: "+confidenceWarning)
	}
	if reason != "" {
		reasoningChain = append(reasoningChain, "operator_reason: "+reason)
	}
	reasoningChain = append(reasoningChain, extra...)
	event := &audit.Event{
		EventID:   "ga_" + uuid.New().String()[:8],
		Timestamp: time.Now().UTC(),
		EventType: audit.EventTypeGateAcknowledged,
		TraceID:   run.RunID, // correlate back to the playbook run
		Input: audit.Input{
			UserQuery: "gate acknowledged for triage run " + run.RunID,
		},
		Decision: &audit.Decision{
			Agent:           gateTarget,
			RequestCategory: audit.CategoryIncident,
			Confidence:      1.0,
			UserIntent:      resolution + " gate for escalation to " + gateTarget,
			ReasoningChain:  reasoningChain,
		},
		Output:  &audit.Output{Response: reason},
		Outcome: &audit.Outcome{Status: "success"},
	}
	if err := g.auditor.RecordEvent(ctx, event); err != nil {
		slog.Warn("playbook: failed to record gate_acknowledged event", "run_id", run.RunID, "err", err)
	}
}

// recordRecoveryGateDecision records the gate stage of a recovery decision:
// who approved or denied the restore, and what they acknowledged. ap is the
// approval the gate built (nil for a denial). Like gate_acknowledged, the event
// is correlated by the run's ID, not a request trace, so it does not become
// part of the triage journey's own timeline.
func (g *Gateway) recordRecoveryGateDecision(ctx context.Context, run *audit.PlaybookRun, ap *audit.RecoveryApproval, resolvedBy, reason string) {
	if g.auditor == nil {
		return
	}
	d := audit.RecoveryDecision{
		Stage: audit.RecoveryStageGate, DecidedBy: resolvedBy, RunID: run.RunID, Target: run.ConnectionString,
		RecoveryTarget: run.RecoveryTarget,
	}
	if ap == nil {
		d.Decision, d.Reason = audit.RecoveryDecisionDenied, reason
	} else {
		d.Decision = audit.RecoveryDecisionApproved
		d.RecoveryTarget = audit.FormatRecoveryTarget(ap.Type, ap.Value)
		d.PlanDigest = ap.PlanDigest
		d.Approval = &audit.ApprovalFacts{
			ApprovedBy: ap.ApprovedBy, AcknowledgedDataLoss: ap.Acknowledged,
			AllowedStopServing: ap.StopServing, AcknowledgedBreach: ap.BreachAcknowledged,
			Justification: ap.Justification, Ticket: ap.Ticket,
		}
	}
	if err := g.auditor.RecordEvent(ctx, audit.NewRecoveryDecisionEvent(run.RunID, "", d)); err != nil {
		// The approval itself is not held for its record, but a gate decision that is
		// not in the audit trail must be impossible to miss in the logs.
		slog.Error("recovery decision (gate) NOT recorded in the audit trail", "run_id", run.RunID, "decision", d.Decision, "decided_by", resolvedBy, "err", err)
	}
}

// recordRecoveryOutcome records the outcome stage of a recovery decision when
// the run that finished is the hop that carries out a point-in-time restore:
// how it ended and how long it took. It is keyed to the incident's entry run,
// like the gate stage, so the incident narrative finds it. A run of any other
// playbook records nothing.
func (g *Gateway) recordRecoveryOutcome(ctx context.Context, runID, outcome string) {
	if g.auditor == nil {
		return
	}
	run, err := g.fetchPlaybookRun(ctx, runID)
	if err != nil || run == nil || !needsRecoveryApproval(run.SeriesID) {
		return
	}
	completed := run.CompletedAt
	if completed.IsZero() {
		completed = time.Now().UTC()
	}
	d := audit.RecoveryDecision{
		Stage: audit.RecoveryStageOutcome, Decision: outcome, RunID: run.RunID,
		Target: run.ConnectionString, RecoveryTarget: run.RecoveryTarget,
	}
	if !run.StartedAt.IsZero() && !completed.Before(run.StartedAt) {
		secs := int64(completed.Sub(run.StartedAt).Round(time.Second) / time.Second)
		d.DurationSeconds = &secs
	}
	entry := run.EntryRunID
	if entry == "" {
		entry = run.RunID
	}
	// How long the incident has run: from the start of its entry run, which is
	// what the availability ledger charges for it, so a plan's budget check can be
	// set against what the incident came to.
	entryStart := run.StartedAt
	if entry != run.RunID {
		if er, err := g.fetchPlaybookRun(ctx, entry); err == nil && er != nil {
			entryStart = er.StartedAt
		} else {
			entryStart = time.Time{}
		}
	}
	if !entryStart.IsZero() && !completed.Before(entryStart) {
		secs := int64(completed.Sub(entryStart).Round(time.Second) / time.Second)
		d.IncidentSeconds = &secs
	}
	if err := g.auditor.RecordEvent(ctx, audit.NewRecoveryDecisionEvent(entry, "", d)); err != nil {
		slog.Error("recovery outcome NOT recorded in the audit trail", "run_id", run.RunID, "outcome", outcome, "err", err)
	}
}

// mergeDiagnosticReports combines hypotheses from two runs into one report.
// Secondary (chained) hypotheses take precedence — they have more evidence.
// The highest-confidence secondary hypothesis becomes IsPrimary; the primary
// run's former primary hypothesis is demoted. All hypotheses are re-ranked by
// confidence descending.
func mergeDiagnosticReports(primary, secondary *audit.DiagnosticReport) *audit.DiagnosticReport {
	if primary == nil {
		return secondary
	}
	if secondary == nil {
		return primary
	}

	merged := &audit.DiagnosticReport{}

	// Collect all hypotheses; mark secondary ones as non-primary first.
	var all []audit.DiagnosticHypothesis
	for _, h := range primary.Hypotheses {
		h.IsPrimary = false
		all = append(all, h)
	}
	all = append(all, secondary.Hypotheses...)

	// Sort by confidence descending.
	sort.Slice(all, func(i, j int) bool {
		return all[i].Confidence > all[j].Confidence
	})

	// Re-rank and mark top as primary.
	for i := range all {
		all[i].Rank = i + 1
		all[i].IsPrimary = i == 0
	}
	merged.Hypotheses = all

	// Secondary root cause takes precedence if present.
	if secondary.RootCause != "" {
		merged.RootCause = secondary.RootCause
	} else {
		merged.RootCause = primary.RootCause
	}
	if secondary.ActionTaken != "" {
		merged.ActionTaken = secondary.ActionTaken
	} else {
		merged.ActionTaken = primary.ActionTaken
	}
	return merged
}

// appendChainedText appends a separator and the chained run's text to the
// primary capture body so the operator sees both agents' findings in one response.
// capturedText extracts the "text" field from a captured agent response body.
func capturedText(c *responseCapture) string {
	if c == nil || c.code != http.StatusOK {
		return ""
	}
	var body map[string]any
	if err := json.Unmarshal(c.body.Bytes(), &body); err != nil {
		return ""
	}
	t, _ := body["text"].(string)
	return t
}

func appendChainedText(primary, chained *responseCapture) {
	if chained == nil || chained.code != http.StatusOK {
		return
	}
	var primaryBody, chainedBody map[string]any
	if err := json.Unmarshal(primary.body.Bytes(), &primaryBody); err != nil {
		return
	}
	if err := json.Unmarshal(chained.body.Bytes(), &chainedBody); err != nil {
		return
	}
	primaryText, _ := primaryBody["text"].(string)
	chainedText, _ := chainedBody["text"].(string)
	if chainedText == "" {
		return
	}
	primaryBody["text"] = primaryText + "\n\n---\n\n" + chainedText
	if b, err := json.Marshal(primaryBody); err == nil {
		primary.body.Reset()
		primary.body.Write(b) //nolint:errcheck
	}
}

// recordEscalationDecision emits a delegation_decision audit event when an
// agent-mode playbook run signals TRANSITION_TO or ESCALATE_TO to a follow-on
// playbook. This closes the audit gap between "playbook ran" and "next playbook
// triggered", making the full chain visible in QueryJourneys.
// isTransition=true for same-domain TRANSITION_TO handoffs; false for true
// cross-domain ESCALATE_TO escalations.
func (g *Gateway) recordEscalationDecision(ctx context.Context, traceID string, principal identity.ResolvedPrincipal, pb *audit.Playbook, nextSeriesID, findings string, isTransition bool) {
	if g.auditor == nil {
		return
	}
	if traceID == "" {
		traceID = audit.NewTraceID()
	}

	signal := "ESCALATE_TO"
	verb := "escalating"
	label := "playbook escalation from " + pb.SeriesID
	intent := "escalate from playbook " + pb.SeriesID + " to " + nextSeriesID
	if isTransition {
		signal = "TRANSITION_TO"
		verb = "transitioning"
		label = "playbook transition from " + pb.SeriesID
		intent = "transition from playbook " + pb.SeriesID + " to " + nextSeriesID
	}

	reasoningChain := []string{
		"agent signalled " + signal + " during playbook run: " + pb.SeriesID,
		verb + " to next playbook: " + nextSeriesID,
	}
	if findings != "" {
		reasoningChain = append(reasoningChain, "findings: "+findings)
	}

	var p *identity.ResolvedPrincipal
	if principal.EffectiveID() != "" {
		p = &principal
	}

	event := &audit.Event{
		EventID:   "ps_" + uuid.New().String()[:8],
		Timestamp: time.Now().UTC(),
		EventType: audit.EventTypeDelegation,
		TraceID:   traceID,
		Principal: p,
		Session:   audit.Session{ID: traceID},
		Input: audit.Input{
			UserQuery: label,
		},
		Decision: &audit.Decision{
			Agent:           nextSeriesID,
			RequestCategory: audit.CategoryIncident,
			Confidence:      1.0,
			UserIntent:      intent,
			ReasoningChain:  reasoningChain,
		},
		Outcome: &audit.Outcome{Status: "success"},
	}

	if err := g.auditor.RecordEvent(ctx, event); err != nil {
		slog.Warn("playbook: failed to record escalation decision", "trace_id", traceID, "err", err)
	}
}

// assembleTriagePrompt builds the LLM prompt for an agent-mode playbook run.
// serverTypeHint, if non-empty, is appended to the mandatory scope constraint so the agent
// knows the server's hosting type and does not apply K8s tooling to non-K8s servers.
func assembleTriagePrompt(pb *audit.Playbook, req PlaybookRunRequest, serverTypeHint string) string {
	var b strings.Builder

	// Open with an unambiguous action command when a target is specified.
	// A direct tool-invocation instruction as the very first line prevents the model
	// from falling back to its default clarification behavior before reading context.
	// Sysadmin-agent playbooks use check_host (not check_connection, which is a
	// DB-agent tool that does not exist in the sysadmin tool set).
	if req.ConnectionString != "" {
		if pb.AgentName == agentNameSysadmin {
			// Only pbs_db_restart_action actually calls restart_container — the
			// other two sysadmin playbooks (pbs_sysadmin_host_triage,
			// pbs_wal_disk_full) explicitly forbid it in their own guidance and
			// hand off to this playbook for the actual restart. Naming it here
			// unconditionally for every sysadmin playbook was misleading (told the
			// model it could use a tool its own playbook guidance forbade) and,
			// found live, the direct cause of a real bug: ClassifyDelegation scans
			// only this first line for action-class keywords, so "restart"
			// appearing here classified every sysadmin delegation as write —
			// including pure-diagnosis hops that never attempt one — which in turn
			// made a genuine, corroborated decline on those hops indistinguishable
			// from a real write-absence mismatch.
			//
			// pbs_pgbackrest_health_triage/pbs_pgbackrest_backup_remediate get
			// their own hints for the same reason: found tracing the live
			// faulttest call path for v0.30 Part C — every OTHER sysadmin
			// playbook fell into the "check_host" default, which would have
			// actively steered the model toward the wrong tool (check_host
			// doesn't exist for pgBackRest's own condition) on the very first
			// line, ahead of the correct guidance in the playbook body.
			toolHint := "check_host"
			switch pb.SeriesID {
			case "pbs_db_restart_action":
				toolHint = "check_host and restart_container"
			case "pbs_pgbackrest_health_triage":
				toolHint = "get_pgbackrest_status"
			case "pbs_pgbackrest_backup_remediate":
				toolHint = "get_pgbackrest_status and run_pgbackrest_backup"
			}
			fmt.Fprintf(&b, "Your target is connection_string=%q. Follow the Expert Guidance below — use %s as instructed. Do not call check_connection (that is a DB-agent tool, not available here).\n", req.ConnectionString, toolHint)
		} else {
			fmt.Fprintf(&b, "Call check_connection with connection_string=%q and begin diagnosing why it is unavailable. Do not ask which database — the target is %q.\n", req.ConnectionString, req.ConnectionString)
		}
		if serverTypeHint != "" {
			fmt.Fprintf(&b, "%s\n", serverTypeHint)
		}
		b.WriteString("\n")
	} else {
		b.WriteString("Read the 'Additional context' section at the bottom of this prompt first.\n")
		b.WriteString("It identifies the specific namespace, pod, or service to investigate.\n")
		b.WriteString("Use exactly what the context specifies — do not substitute or expand to other systems listed in your infrastructure configuration.\n")
		b.WriteString("Then follow the playbook guidance below.\n\n")
	}

	// Response protocol — repeated at closing for Gemini's benefit.
	b.WriteString("## Response Protocol\n")
	b.WriteString("Do NOT write a CONCLUSION section or end with '---'. Close your response with this exact block (plain text, no markdown, no bold, no backticks):\n\n")
	b.WriteString("HYPOTHESIS_1: <primary hypothesis> | CONFIDENCE: <0.0–1.0> | EVIDENCE: \"<verbatim quote from tool output>\"\n")
	b.WriteString("HYPOTHESIS_2: <alternative hypothesis> | CONFIDENCE: <0.0–1.0> | REJECTED: <one-sentence reason>\n")
	b.WriteString("ROOT_CAUSE: HYPOTHESIS_1\n")
	b.WriteString("FINDINGS: <one-sentence diagnosis and recommended action>\n")
	b.WriteString("TRANSITION_TO: <series_id>   — use this when the Expert Guidance 'Final step' specifies TRANSITION_TO (same-domain handoff to the expected remediation playbook)\n")
	b.WriteString("ESCALATE_TO: <series_id or \"none\">   — use this for true out-of-scope escalations to a different domain; use \"none\" if no escalation is needed\n")
	b.WriteString("Emit exactly one of TRANSITION_TO or ESCALATE_TO (not both). Follow the 'Final step' in Expert Guidance to determine which signal and which series_id.\n\n")
	b.WriteString("Rules: list hypotheses in descending confidence order; EVIDENCE must be a single short verbatim quote copied exactly from one tool's output — never join two facts with \"and\"/\",\" into one quote, never paraphrase or summarize what a tool returned, and never combine output from more than one tool call into a single quote (if two facts matter, put the second in a REJECTED reason or FINDINGS instead); every non-primary hypothesis must have REJECTED with a reason; CONFIDENCE is 0.0–1.0.\n\n")

	fmt.Fprintf(&b, "## Playbook: %s\n\n", pb.Name)

	if pb.Description != "" {
		fmt.Fprintf(&b, "## Objective\n%s\n\n", pb.Description)
	}
	if pb.Guidance != "" {
		fmt.Fprintf(&b, "## Expert Guidance\n%s\n\n", pb.Guidance)
	}
	if len(pb.TransitionsTo) > 0 {
		fmt.Fprintf(&b, "## Same-domain transitions\nWhen triage completes successfully and a follow-on remediation under the same agent is appropriate, the allowed next playbooks are (by series ID): %s\n\n",
			strings.Join(pb.TransitionsTo, ", "))
	}
	if len(pb.EscalatesTo) > 0 {
		fmt.Fprintf(&b, "## Cross-domain escalations\nIf the issue is out of scope for this playbook's agent (different problem class or different agent needed), the allowed escalation targets are (by series ID): %s\n\n",
			strings.Join(pb.EscalatesTo, ", "))
	}

	// A remediation playbook's whole job is the write its Expert Guidance
	// names; the read-only constraints below apply to every other type.
	// Until v0.32 every playbook got the read-only block, remediation too —
	// remediations still mostly ran because the model let the specific
	// guidance override the generic constraint, until it didn't: found live
	// (VM db-pgdata-corrupted-vm, plr_eb3a260a), pbs_pgbackrest_restore_remediate
	// quoted "Do NOT execute remediation" back as an instruction conflict
	// and stopped without restoring, after a human had approved all 3 gates.
	// Write tools stay enforced where they always were: policy on the hop's
	// own purpose (derivedPurpose) and the gates in front of the hop.
	isRemediation := pb.PlaybookType == "remediation"

	if req.PriorFindings != "" {
		if req.IsTransition {
			next := "then proceed directly to describing the remediation."
			if isRemediation {
				next = "then carry out the remediation steps it gives."
			}
			fmt.Fprintf(&b, "## Prior Investigation Findings\nThe triage phase (same agent, same domain) already diagnosed this incident:\n%s\n\nTreat this diagnosis as settled — do NOT re-run the full investigation from scratch. "+
				"Confirm the current state only where the Expert Guidance below explicitly calls for a pre-remediation check, %s\n\n", req.PriorFindings, next)
		} else {
			fmt.Fprintf(&b, "## Prior Investigation Findings\nA previous investigation (different agent/domain) reached the following conclusion:\n%s\n\nUse this as a starting point, but verify it with your own domain-specific tools — the prior agent could not see into your domain.\n\n", req.PriorFindings)
		}
	}

	b.WriteString("## Constraints\n")
	if isRemediation {
		b.WriteString("- This is a remediation playbook, approved to run: carry out the write/destructive actions its Expert Guidance names, in the order it gives, once its own precondition checks pass.\n")
		b.WriteString("- Do not take any write action the Expert Guidance does not name, and do not substitute a different fix for one it names.\n")
		b.WriteString("- If a precondition fails or an action errors, stop and report it as the guidance says — do not retry or improvise.\n")
	} else {
		b.WriteString("- Use only read-only diagnostic tools. Do not execute any write or destructive operations.\n")
		b.WriteString("- Collect evidence, form a hypothesis, and if the evidence contradicts it, back out and pursue a different hypothesis.\n")
		b.WriteString("- When you reach a clear diagnosis, present your findings and recommended remediation steps.\n")
		b.WriteString("- Do NOT execute remediation — describe it for operator review and approval.\n")
	}
	if req.ConnectionString != "" {
		fmt.Fprintf(&b, "- Use ONLY `connection_string` = `%s`. Do not query any other server, even if your context lists others.\n", req.ConnectionString)
	}
	b.WriteString("\n")

	if req.Context != "" {
		fmt.Fprintf(&b, "## Additional context\n%s\n\n", req.Context)
	}

	slog.Debug("triage prompt assembled", "playbook", pb.SeriesID, "prompt_len", b.Len(), "prompt", b.String())

	// Closing reminder — Gemini attends more reliably when instructions are
	// repeated at the end. Explicitly forbid alternatives (**CONCLUSION:** and trailing ---).
	if req.ConnectionString != "" {
		fmt.Fprintf(&b, "REMINDER: your target is connection_string=%q only. Do not check other databases.\n", req.ConnectionString)
	}
	b.WriteString("IMPORTANT: Do not write **CONCLUSION:** or end with ---. Close with exactly:\n")
	b.WriteString("HYPOTHESIS_1: ... | CONFIDENCE: ... | EVIDENCE: \"...\"\n")
	b.WriteString("HYPOTHESIS_2: ... | CONFIDENCE: ... | REJECTED: ...\n")
	b.WriteString("ROOT_CAUSE: HYPOTHESIS_1\n")
	b.WriteString("FINDINGS: <one-sentence diagnosis>\n")
	b.WriteString("TRANSITION_TO: <series_id>   (if Expert Guidance 'Final step' says TRANSITION_TO)\n")
	b.WriteString("ESCALATE_TO: <series_id or \"none\">   (for true cross-domain escalations; \"none\" if neither applies)\n")
	b.WriteString("Use exactly the signal and series_id from the Expert Guidance 'Final step'. Do not substitute one signal for the other.\n")
	b.WriteString("EXCEPTION: if you were unable to complete the investigation (policy denial, connection failure, or insufficient evidence to form a hypothesis), emit ESCALATE_TO: none regardless of what the Expert Guidance specifies.\n")

	return b.String()
}

// assembleCrystalBallPrompt builds a minimal prompt for crystal-ball mode: no playbook
// guidance, no hypothesis format, no escalation paths. The LLM receives only
// the target, operator context, and infrastructure type hint — then decides
// freely which tools to call and what to conclude.
//
// This intentionally mirrors what a capable LLM would do if given raw tool
// access without any expert scaffolding. Use it to benchmark unguided LLM
// diagnosis against structured playbook runs.
func assembleCrystalBallPrompt(req PlaybookRunRequest, serverTypeHint string) string {
	var b strings.Builder

	b.WriteString("You are a database operations assistant with access to diagnostic tools.\n\n")

	if req.ConnectionString != "" {
		if req.Context != "" {
			fmt.Fprintf(&b, "The operator is reporting an issue with %q. Investigate using whatever tools you judge appropriate and explain what you find.\n", req.ConnectionString)
		} else {
			fmt.Fprintf(&b, "The operator is reporting that %q is unavailable. Investigate using whatever tools you judge appropriate and explain what you find.\n", req.ConnectionString)
		}
		if serverTypeHint != "" {
			fmt.Fprintf(&b, "%s\n", serverTypeHint)
		}
	} else {
		b.WriteString("The operator needs help diagnosing a database issue. Investigate and explain what you find.\n")
	}

	if req.Context != "" {
		fmt.Fprintf(&b, "\nAdditional context from the operator:\n%s\n", req.Context)
	}

	b.WriteString("\nUse your tools to investigate. When you have a diagnosis, explain your findings and what you recommend.\n")

	return b.String()
}

// fetchPlaybook retrieves a single playbook record from auditd.
// id may be either a playbook UUID or a series_id (e.g. "pbs_db_restart_triage").
// When the direct GET returns 404, it falls back to a list?series_id= query
// and returns the active version.
func (g *Gateway) fetchPlaybook(ctx context.Context, id string) (*audit.Playbook, error) {
	base := strings.TrimSuffix(g.auditURL, "/")
	// This function makes up to two sequential round trips to auditd (direct
	// lookup by ID, then a fallback list query for series IDs) sharing this
	// one deadline — give it extra headroom over the other single-call
	// gateway->auditd timeouts below.
	ctx2, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()

	doGet := func(url string) (*audit.Playbook, int, error) {
		req, err := http.NewRequestWithContext(ctx2, http.MethodGet, url, nil)
		if err != nil {
			return nil, 0, err
		}
		if g.auditAPIKey != "" {
			req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, resp.StatusCode, nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, resp.StatusCode, err
		}
		var pb audit.Playbook
		if err := json.Unmarshal(body, &pb); err != nil {
			return nil, resp.StatusCode, err
		}
		return &pb, resp.StatusCode, nil
	}

	// Try direct lookup by playbook_id first.
	pb, status, err := doGet(base + "/v1/fleet/playbooks/" + id)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		return pb, nil
	}

	// Fall back to series_id list query (handles "pbs_*" series IDs).
	listURL := base + "/v1/fleet/playbooks?series_id=" + id + "&active_only=true"
	req, err := http.NewRequestWithContext(ctx2, http.MethodGet, listURL, nil)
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
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("not found")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Playbooks []*audit.Playbook `json:"playbooks"`
	}
	if err := json.Unmarshal(body, &wrapper); err != nil {
		return nil, err
	}
	if len(wrapper.Playbooks) == 0 {
		return nil, fmt.Errorf("not found")
	}
	return wrapper.Playbooks[0], nil
}

// fetchGateAcknowledgedReason returns the operator reason stored in the
// gate_acknowledged audit event for runID, or "" if none was recorded.
func (g *Gateway) fetchGateAcknowledgedReason(ctx context.Context, runID string) string {
	event := g.fetchGateAcknowledgedEvent(ctx, runID)
	if event == nil || event.Output == nil {
		return ""
	}
	return event.Output.Response
}

// handlePlaybookRunEvents handles GET /api/v1/fleet/playbook-runs/{runID}/events.
// Returns audit events (agent_reasoning, tool_execution, policy_decision) for the run
// by looking up the run's trace_id and querying the audit event log.
func (g *Gateway) handlePlaybookRunEvents(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "runID is required")
		return
	}
	run, err := g.fetchPlaybookRun(r.Context(), runID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			writeError(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("handlePlaybookRunEvents: failed to fetch run", "run_id", runID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to fetch run")
		return
	}
	if run.TraceID == "" {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode([]any{}) //nolint:errcheck
		return
	}
	types := "agent_reasoning,tool_execution,policy_decision"
	if t := r.URL.Query().Get("types"); t != "" {
		types = t
	}
	limit := "500"
	if l := r.URL.Query().Get("limit"); l != "" {
		limit = l
	}
	auditPath := fmt.Sprintf("/v1/events?trace_id=%s&types=%s&limit=%s", run.TraceID, types, limit)
	g.proxyToAuditd(w, r, auditPath)
}

// fetchPlaybookRun retrieves a single run record from auditd by run_id.
func (g *Gateway) fetchPlaybookRun(ctx context.Context, runID string) (*audit.PlaybookRun, error) {
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("not found")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	var run audit.PlaybookRun
	if err := json.Unmarshal(body, &run); err != nil {
		return nil, err
	}
	return &run, nil
}

// recordPlaybookRunStart posts a new run record to auditd and returns the run_id.
// Best-effort: returns "" on any failure so callers can proceed without blocking.
func (g *Gateway) recordPlaybookRunStart(ctx context.Context, pb *audit.Playbook, contextID, connStr, namespace, purpose, traceID, priorRunID, triggerContext, operator, origin string) string {
	return g.recordPlaybookRunStartRT(ctx, pb, contextID, connStr, namespace, purpose, traceID, priorRunID, triggerContext, operator, origin, "")
}

// recordPlaybookRunStartRT is recordPlaybookRunStart for a run that carries a
// point-in-time recovery target (audit.FormatRecoveryTarget's form).
func (g *Gateway) recordPlaybookRunStartRT(ctx context.Context, pb *audit.Playbook, contextID, connStr, namespace, purpose, traceID, priorRunID, triggerContext, operator, origin, recoveryTarget string) string {
	if g.auditURL == "" {
		return ""
	}
	// A chained hop inherits the prior run's own EntryRunID (not priorRunID
	// itself) so a 3+-hop chain still resolves back to the true entry point
	// in one step, not a walk. Falls back to priorRunID when the fetch fails
	// or the prior run predates this field — PlaybookRunStore.Record applies
	// the identical fallback server-side, so this is defense in depth, not
	// the only place this is handled. See closeIncidentRecord.
	entryRunID := ""
	if priorRunID != "" {
		if priorRun, err := g.fetchPlaybookRun(ctx, priorRunID); err == nil && priorRun != nil && priorRun.EntryRunID != "" {
			entryRunID = priorRun.EntryRunID
		} else {
			entryRunID = priorRunID
		}
	}
	run := audit.PlaybookRun{
		PlaybookID:       pb.PlaybookID,
		SeriesID:         pb.SeriesID,
		ExecutionMode:    pb.ExecutionMode,
		ContextID:        contextID,
		ConnectionString: connStr,
		Namespace:        namespace,
		Purpose:          purpose,
		TraceID:          traceID,
		PriorRunID:       priorRunID,
		EntryRunID:       entryRunID,
		TriggerContext:   triggerContext,
		RecoveryTarget:   recoveryTarget,
		Operator:         operator,
	}
	body, err := json.Marshal(run)
	if err != nil {
		return ""
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbooks/" + pb.PlaybookID + "/runs"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("recordPlaybookRunStart: request failed — run not recorded", "playbook_id", pb.PlaybookID, "err", err)
		return ""
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		slog.Error("recordPlaybookRunStart: run not recorded",
			"playbook_id", pb.PlaybookID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(respBody)),
		)
		return ""
	}
	var created audit.PlaybookRun
	if err := json.NewDecoder(bytes.NewReader(respBody)).Decode(&created); err != nil {
		slog.Error("recordPlaybookRunStart: failed to decode run response", "playbook_id", pb.PlaybookID, "err", err)
		return ""
	}
	if priorRunID == "" {
		// A genuine entry point (not a chained/remediation continuation) —
		// this is where the incidents table's one row per user-facing
		// incident gets created. See docs/INCIDENTS.md and the v0.29
		// incident-entity design (Phase 1).
		g.createIncidentRecord(ctx, created.RunID, traceID, pb.SeriesID, origin, connStr)
	}
	return created.RunID
}

// resolveIncidentTarget resolves the target a run was started against (an
// infra key, an alias or a connection string, as the caller sent it) to the
// db_servers key it names, by the same rules the agents use
// (infra.ResolveTarget). The key is empty, never a guess, when there is no
// infra config, no target, no match or an ambiguous one; input is always the
// target as sent with credentials masked, so such an incident can be found.
func (g *Gateway) resolveIncidentTarget(target string) (key, input string) {
	input = audit.RedactConnString(strings.TrimSpace(target))
	if g.infra == nil || input == "" {
		return "", input
	}
	key, err := g.infra.ResolveTarget(target)
	if err != nil {
		if !errors.Is(err, infra.ErrTargetNotFound) {
			slog.Warn("incident target not attributed to a database", "target", input, "err", err)
		}
		return "", input
	}
	return key, input
}

// createIncidentRecord creates the incidents table row for a genuine
// entry-point playbook run. seriesID is recorded so attribution
// classification at resolution time (Phase 2) can re-fetch this series'
// current root_cause_classes without a second playbook_runs round-trip.
// origin is validated against a closed allow-list (v0.29 incident-entity
// design, Phase 4) rather than passed through as arbitrary caller-supplied
// text — anything other than the recognized "faulttest" value is left empty,
// which IncidentStore.Create already defaults to IncidentOriginReal.
// Best-effort: a failure here must never block the playbook run itself, so it
// only logs — recordPlaybookRunStart's caller already has the run ID it needs
// regardless of whether this succeeds.
func (g *Gateway) createIncidentRecord(ctx context.Context, runID, traceID, seriesID, origin, target string) {
	if g.auditURL == "" || runID == "" {
		return
	}
	if origin != audit.IncidentOriginFaulttest {
		origin = ""
	}
	targetKey, targetInput := g.resolveIncidentTarget(target)
	inc := audit.Incident{
		TraceID:     traceID,
		EntryRunID:  runID,
		SeriesID:    seriesID,
		Origin:      origin,
		TargetKey:   targetKey,
		TargetInput: targetInput,
	}
	body, err := json.Marshal(inc)
	if err != nil {
		return
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/incidents"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("createIncidentRecord: request failed — incident not recorded", "run_id", runID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		respBody, _ := io.ReadAll(resp.Body)
		slog.Error("createIncidentRecord: incident not recorded",
			"run_id", runID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(respBody)),
		)
	}
}

// fetchIncidentByEntryRunID returns the incidents row whose entry_run_id
// matches runID, if any. Returns (nil, nil) — not an error — when auditd
// reports 404: most callers should treat "no incident for this run" (a
// chained/remediation hop, or a run recorded before this table existed) as a
// normal, expected case rather than a failure.
func (g *Gateway) fetchIncidentByEntryRunID(ctx context.Context, runID string) (*audit.Incident, error) {
	if g.auditURL == "" || runID == "" {
		return nil, nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/incidents/by-run/" + runID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var inc audit.Incident
	if err := json.NewDecoder(resp.Body).Decode(&inc); err != nil {
		return nil, err
	}
	return &inc, nil
}

// patchIncidentAttribution writes a root-cause classification onto an
// existing incidents row. Best-effort: failures are logged but never
// propagated — a missed attribution write must not affect anything else.
func (g *Gateway) patchIncidentAttribution(ctx context.Context, incidentID, attribution string) {
	if g.auditURL == "" || incidentID == "" {
		return
	}
	body, err := json.Marshal(map[string]any{"attribution": attribution})
	if err != nil {
		return
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/incidents/" + incidentID
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("patchIncidentAttribution: request failed", "incident_id", incidentID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		slog.Error("patchIncidentAttribution: unexpected status",
			"incident_id", incidentID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(respBody)),
		)
	}
}

// patchIncidentTraceID writes the real trace_id onto an existing incidents
// row. Best-effort: failures are logged but never propagated.
func (g *Gateway) patchIncidentTraceID(ctx context.Context, incidentID, traceID string) {
	if g.auditURL == "" || incidentID == "" {
		return
	}
	body, err := json.Marshal(map[string]any{"trace_id": traceID})
	if err != nil {
		return
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/incidents/" + incidentID
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("patchIncidentTraceID: request failed", "incident_id", incidentID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		slog.Error("patchIncidentTraceID: unexpected status",
			"incident_id", incidentID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(respBody)),
		)
	}
}

// backfillIncidentTraceID fills in the incidents row's trace_id once the real
// one is known, for execution_mode="agent" entry playbooks: at run-start
// (recordPlaybookRunStart/createIncidentRecord) the real trace_id doesn't
// exist yet — it's minted by the agent itself and only comes back as an
// X-Trace-ID response header once the primary hop completes (see traceID at
// the top of runAgentPlaybook's response parsing). Until this backfill,
// anything keyed on this incident's trace_id — most importantly
// create_incident_bundle's automatic /from-trace call and linkDraftToIncident
// — silently misses this incident (a real gap found via live verification of
// the v0.29 incident-entity design, not a hypothetical).
//
// No-ops quietly when: runID isn't a genuine entry point (no incidents row),
// traceID is empty, or the row already has a trace_id (never overwrites).
func (g *Gateway) backfillIncidentTraceID(ctx context.Context, runID, traceID string) {
	if traceID == "" {
		return
	}
	inc, err := g.fetchIncidentByEntryRunID(ctx, runID)
	if err != nil {
		slog.Warn("backfillIncidentTraceID: could not look up incident", "run_id", runID, "err", err)
		return
	}
	if inc == nil || inc.TraceID != "" {
		return
	}
	g.patchIncidentTraceID(ctx, inc.IncidentID, traceID)
}

// classifyIncidentAttribution is Phase 2 of the v0.29 incident-entity design
// (see docs/INCIDENTS.md): the same root-cause classifier faulttest already
// runs at cert time (agentutil.ClassifyAttribution), now run against a real,
// organically-resolved incident. No-ops quietly (not an error) whenever:
//   - runID isn't a genuine entry point (no incidents row — e.g. a
//     chainEscalation per-hop completion; the aggregate finalOutcome call for
//     the whole chain is keyed by the entry run's own runID and does have a row),
//   - the entry playbook has no series_id or no root_cause_classes defined
//     (most playbooks don't declare a taxonomy — nothing to classify against),
//   - no planner LLM is configured.
func (g *Gateway) classifyIncidentAttribution(ctx context.Context, runID, responseText string) {
	inc, err := g.fetchIncidentByEntryRunID(ctx, runID)
	if err != nil {
		slog.Warn("classifyIncidentAttribution: could not look up incident", "run_id", runID, "err", err)
		return
	}
	if inc == nil || inc.SeriesID == "" {
		return
	}
	if g.plannerLLM == nil {
		return
	}
	pb, err := g.fetchPlaybookBySeriesID(ctx, inc.SeriesID)
	if err != nil || pb.RootCauseClasses == nil || len(pb.RootCauseClasses.Classes) == 0 {
		return
	}
	label := agentutil.ClassifyAttributionDescribed(ctx, g.plannerLLM, responseText, pb.RootCauseClasses.Classes, pb.RootCauseClasses.Descriptions)
	// The entry hop of a chain is often only a hand-off with no diagnosis in
	// it (pbs_db_data_loss_triage front-loads facts and escalates), so its
	// label is UNKNOWN. A later hop may already have set a real one; do not
	// replace it with UNKNOWN.
	if label == agentutil.AttributionUnknown && attributionKnown(inc.Attribution) {
		return
	}
	g.patchIncidentAttribution(ctx, inc.IncidentID, label)
}

// attributionKnown reports whether a recorded attribution is a real root-cause
// class: set, and not the UNKNOWN placeholder.
func attributionKnown(a string) bool {
	return a != "" && !strings.EqualFold(a, agentutil.AttributionUnknown)
}

// classifyChainAttribution sets an incident's root-cause class from a later
// hop of its chain. classifyIncidentAttribution only ever sees the entry hop,
// and the entry hop of a multi-hop chain is a hand-off: the agent that has the
// tools to find the cause is a later one. The first later diagnostic hop that
// classifies to a real class sets it; it is then left alone.
//
// It classifies against the entry playbook's root_cause_classes, the same
// taxonomy the incident has always used, and skips:
//   - the entry run itself (classifyIncidentAttribution's job);
//   - a hop of a remediation playbook, whose text says what was done, not why
//     it was needed;
//   - an incident that already has a real class (no LLM call);
//   - an UNKNOWN result (it would change nothing).
func (g *Gateway) classifyChainAttribution(ctx context.Context, runID, responseText string) {
	if g.plannerLLM == nil || strings.TrimSpace(responseText) == "" {
		return
	}
	run, err := g.fetchPlaybookRun(ctx, runID)
	if err != nil || run == nil || run.EntryRunID == "" || run.EntryRunID == runID {
		return
	}
	inc, err := g.fetchIncidentByEntryRunID(ctx, run.EntryRunID)
	if err != nil {
		slog.Warn("classifyChainAttribution: could not look up incident", "run_id", runID, "entry_run_id", run.EntryRunID, "err", err)
		return
	}
	if inc == nil || inc.SeriesID == "" || attributionKnown(inc.Attribution) {
		return
	}
	if hop, err := g.fetchPlaybookBySeriesID(ctx, run.SeriesID); err == nil && hop != nil && hop.PlaybookType == "remediation" {
		return
	}
	entry, err := g.fetchPlaybookBySeriesID(ctx, inc.SeriesID)
	if err != nil || entry.RootCauseClasses == nil || len(entry.RootCauseClasses.Classes) == 0 {
		return
	}
	label := agentutil.ClassifyAttributionDescribed(ctx, g.plannerLLM, responseText, entry.RootCauseClasses.Classes, entry.RootCauseClasses.Descriptions)
	if label == agentutil.AttributionUnknown {
		return
	}
	g.patchIncidentAttribution(ctx, inc.IncidentID, label)
}

// recordPlaybookRunComplete patches an existing run with its final outcome.
// escalatedTo is set for ESCALATE_TO signals; transitionedTo for TRANSITION_TO.
// agentTranscript is the full agent response text (chain of thought narrative); pass "" when not available.
// traceID is the agent's trace ID (from response X-Trace-ID header); used to link audit events to the run.
// Best-effort: failures are logged but not returned.
func (g *Gateway) recordPlaybookRunComplete(ctx context.Context, runID, outcome, escalatedTo, transitionedTo, findingsSummary, agentTranscript, traceID string, report *audit.DiagnosticReport, sawSignalLine bool, gateReason string) {
	if g.auditURL == "" || runID == "" {
		return
	}
	payload := map[string]any{
		"outcome":          outcome,
		"escalated_to":     escalatedTo,
		"transitioned_to":  transitionedTo,
		"findings_summary": findingsSummary,
		"saw_signal_line":  sawSignalLine,
	}
	if agentTranscript != "" {
		payload["agent_transcript"] = agentTranscript
	}
	if traceID != "" {
		payload["trace_id"] = traceID
	}
	if report != nil {
		payload["diagnostic_report"] = report
	}
	if gateReason != "" {
		payload["gate_reason"] = gateReason
	}
	body, _ := json.Marshal(payload)
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("recordPlaybookRunComplete: run outcome not recorded — run stuck at outcome=unknown", "run_id", runID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		body, _ := io.ReadAll(resp.Body)
		slog.Error("recordPlaybookRunComplete: unexpected status — run stuck at outcome=unknown",
			"run_id", runID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(body)),
		)
		return
	}

	// Phase 2 (attribution classification) and Phase 3 (status/resolved_at,
	// bundle auto-trigger) of the v0.29 incident-entity design — see
	// docs/INCIDENTS.md. If runID isn't a genuine entry point (e.g.
	// chainEscalation's own per-hop completion), each step's own
	// fetchIncidentByEntryRunID lookup no-ops harmlessly.
	if isTerminalIncidentOutcome(outcome) {
		g.closeIncidentRecord(ctx, runID, outcome)
		g.recordRecoveryOutcome(ctx, runID, outcome)
	}
	if isAttributableOutcome(outcome) {
		responseText := agentTranscript
		if responseText == "" {
			responseText = findingsSummary
		}
		g.classifyIncidentAttribution(ctx, runID, responseText)
		g.classifyChainAttribution(ctx, runID, responseText)
		g.triggerIncidentBundle(ctx, runID, outcome, findingsSummary)
	}
}

// isAttributableOutcome reports whether outcome represents a genuine
// diagnostic conclusion worth root-cause classification — as opposed to
// "unknown" (nothing was concluded), "abandoned" (gate denied / step failed),
// or "gate_pending" (not yet concluded).
//
// OutcomeTransitioned (TRANSITION_TO — a same-domain triage→remediation
// handoff, e.g. connection-triage -> connection-remediate) is included
// alongside OutcomeEscalated (ESCALATE_TO — a cross-domain handoff, e.g.
// DB agent -> sysadmin agent): both represent the entry playbook's own
// diagnostic conclusion being conclusive enough to hand off, the same
// condition that already makes OutcomeEscalated attributable. Found via
// live K8s verification of the v0.29 incident-entity design — TRANSITION_TO
// is actually the *more common* pattern in this codebase's own playbook
// catalog (most triage playbooks transition to a same-series remediation;
// ESCALATE_TO is reserved for the less common cross-domain case), so its
// prior omission here silently skipped classification for the majority of
// real incidents, not an edge case.
func isAttributableOutcome(outcome string) bool {
	switch outcome {
	case audit.OutcomeResolved, audit.OutcomeEscalated, audit.OutcomeEscalatedResolved, audit.OutcomeTransitioned,
		audit.OutcomeDiagnosed, audit.OutcomeNoAction:
		return true
	default:
		return false
	}
}

// isTerminalIncidentOutcome reports whether outcome means the incident's
// investigation has concluded — broader than isAttributableOutcome:
// "abandoned" (gate denied / step failed) is terminal (nothing more will
// happen on this run) but not attributable (there's no diagnostic conclusion
// to classify).
//
// See isAttributableOutcome's comment on OutcomeTransitioned: without it
// here, an incident whose entry playbook resolved via TRANSITION_TO was
// permanently stuck at status="open" in the incidents table — status/
// resolved_at/attribution/bundle_path/draft_playbook_id never populated,
// regardless of how the downstream remediation it handed off to eventually
// resolved (including when that remediation itself failed/was abandoned).
func isTerminalIncidentOutcome(outcome string) bool {
	switch outcome {
	case audit.OutcomeResolved, audit.OutcomeEscalated, audit.OutcomeEscalatedResolved, audit.OutcomeAbandoned, audit.OutcomeTransitioned,
		audit.OutcomeDiagnosed, audit.OutcomeNoAction:
		return true
	default:
		return false
	}
}

// incidentStatusForOutcome maps a playbook run's outcome to the incidents
// table's status vocabulary (open | resolved | escalated | abandoned |
// needs_human). diagnosed and no_action map to needs_human: the chain ended
// without fixing anything.
// "escalated+resolved" (a chain that escalated partway through but ultimately
// resolved) maps to resolved — that's the incident's final state.
//
// OutcomeTransitioned reuses the "escalated" status bucket rather than
// introducing a new status value: both represent "the entry playbook's own
// diagnosis concluded and handed off elsewhere" — same-domain (TRANSITION_TO)
// vs. cross-domain (ESCALATE_TO) is a distinction that matters for chaining
// logic, not for what an operator scanning the incidents list needs to see.
func incidentStatusForOutcome(outcome string) string {
	switch outcome {
	case audit.OutcomeEscalated, audit.OutcomeTransitioned:
		return audit.IncidentStatusEscalated
	case audit.OutcomeAbandoned:
		return audit.IncidentStatusAbandoned
	case audit.OutcomeDiagnosed, audit.OutcomeNoAction:
		return audit.IncidentStatusNeedsHuman
	default: // OutcomeResolved, OutcomeEscalatedResolved
		return audit.IncidentStatusResolved
	}
}

// resolveEntryRunID returns the entry run_id for the chain runID belongs to
// — runID itself when the lookup fails or runID has no stored EntryRunID
// (either it IS the entry point, or it predates this field), or its stored
// EntryRunID (inherited from the prior run at creation time — see
// recordPlaybookRunStart) when runID is a downstream hop. Unlike
// classifyIncidentAttribution/triggerIncidentBundle, which are intentionally
// scoped to fire only on the entry hop itself (attribution reflects the
// original diagnosis; bundles are most useful captured while the incident is
// still live, not after remediation already fixed it), closeIncidentRecord's
// job is to reflect the chain's LATEST outcome regardless of which hop
// produced it — so it alone needs to resolve through to the true entry run.
func (g *Gateway) resolveEntryRunID(ctx context.Context, runID string) string {
	run, err := g.fetchPlaybookRun(ctx, runID)
	if err != nil || run == nil || run.EntryRunID == "" {
		return runID
	}
	return run.EntryRunID
}

// closeIncidentRecord is Phase 3 of the v0.29 incident-entity design (see
// docs/INCIDENTS.md): patches status/resolved_at on a terminal outcome.
// Every incident row is permanently status=open until this fires — Phase 1/2
// deliberately left status/resolved_at untouched. Uses its own
// fetchIncidentByEntryRunID lookup, independent of classifyIncidentAttribution's
// — an extra background HTTP GET on a fire-and-forget completion path is a
// fine trade for keeping these three independently-gated, independently-tested
// steps from sharing mutable state.
//
// Found live (v0.29 host/VM platform testing): a same-domain TRANSITION_TO
// chain (e.g. connection-triage→connection-remediate) that fully resolved
// downstream left status permanently stuck at "escalated" — the triage hop's
// own completion (runID == entry_run_id) patched status once, but the
// remediation hop's later "resolved" completion (runID != entry_run_id) no-
// opped, since the lookup only ever matched the entry hop's own run ID.
// resolveEntryRunID fixes this by resolving runID to its chain's entry point
// before the lookup, regardless of which hop is completing.
func (g *Gateway) closeIncidentRecord(ctx context.Context, runID, outcome string) {
	entryRunID := g.resolveEntryRunID(ctx, runID)
	inc, err := g.fetchIncidentByEntryRunID(ctx, entryRunID)
	if err != nil {
		slog.Warn("closeIncidentRecord: could not look up incident", "run_id", runID, "entry_run_id", entryRunID, "err", err)
		return
	}
	if inc == nil {
		return
	}
	g.patchIncidentStatus(ctx, inc.IncidentID, incidentStatusForOutcome(outcome), time.Now().UTC())
}

// patchIncidentStatus writes status/resolved_at onto an existing incidents
// row. Best-effort: failures are logged but never propagated.
func (g *Gateway) patchIncidentStatus(ctx context.Context, incidentID, status string, resolvedAt time.Time) {
	if g.auditURL == "" || incidentID == "" {
		return
	}
	body, err := json.Marshal(map[string]any{
		"status":      status,
		"resolved_at": resolvedAt.Format(time.RFC3339),
	})
	if err != nil {
		return
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/incidents/" + incidentID
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Error("patchIncidentStatus: request failed", "incident_id", incidentID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		slog.Error("patchIncidentStatus: unexpected status",
			"incident_id", incidentID,
			"status", resp.StatusCode,
			"auditd_error", strings.TrimSpace(string(respBody)),
		)
	}
}

// incidentBundleResult mirrors agents/incident's IncidentBundleResult JSON
// shape — duplicated rather than imported since cmd/gateway and
// agents/incident are separate main packages.
type incidentBundleResult struct {
	IncidentID    string   `json:"incident_id"`
	BundlePath    string   `json:"bundle_path"`
	Timestamp     string   `json:"timestamp"`
	Layers        []string `json:"layers"`
	Errors        []string `json:"errors,omitempty"`
	PlaybookDraft string   `json:"playbook_draft,omitempty"`
	PlaybookID    string   `json:"playbook_id,omitempty"`
}

// triggerIncidentBundle is Phase 3 of the v0.29 incident-entity design (see
// docs/INCIDENTS.md): opt-in (HELPDESK_AUTO_INCIDENT_BUNDLE) auto-creation of
// a diagnostic bundle for a genuine entry-point run that just resolved or
// escalated. Uses its own fetchIncidentByEntryRunID lookup, same reasoning as
// closeIncidentRecord/classifyIncidentAttribution: an extra background HTTP
// GET is a fine trade for keeping these steps independent.
//
// Calls the incident agent's create_incident_bundle tool via its direct
// POST /tool/{name} endpoint (agentutil.DirectToolRegistry), not the
// LLM-mediated A2A path g.proxyToAgent uses for a real inbound
// /api/v1/incidents request — an automated trigger needs bundle_path back as
// real structured JSON, not something parsed out of LLM prose.
func (g *Gateway) triggerIncidentBundle(ctx context.Context, runID, outcome, findingsSummary string) {
	if !g.autoIncidentBundle {
		return
	}
	inc, err := g.fetchIncidentByEntryRunID(ctx, runID)
	if err != nil {
		slog.Warn("triggerIncidentBundle: could not look up incident", "run_id", runID, "err", err)
		return
	}
	if inc == nil {
		return
	}
	agentInfo, ok := g.agents[agentNameIncident]
	if !ok {
		return
	}

	description := findingsSummary
	if description == "" {
		description = "Auto-generated bundle for " + runID
	}
	// create_incident_bundle's own Outcome arg only recognizes "resolved" or
	// "escalated" (see its shouldGenerateDraft gate in agents/incident/tools.go)
	// — anything else (including "transitioned") skips draft synthesis
	// entirely. Normalize the same way incidentStatusForOutcome does: a
	// same-domain TRANSITION_TO handoff is, from create_incident_bundle's
	// binary resolved-vs-escalated perspective, an escalation. Found via the
	// same live K8s verification that surfaced the isAttributableOutcome/
	// isTerminalIncidentOutcome gap above — without this, a TRANSITION_TO
	// incident's auto-triggered bundle would never get a draft_playbook_id.
	bundleOutcome := outcome
	if bundleOutcome == audit.OutcomeTransitioned {
		bundleOutcome = audit.OutcomeEscalated
	}
	args := map[string]any{
		"incident_id": inc.IncidentID,
		"description": description,
		"outcome":     bundleOutcome,
	}
	if inc.TargetKey != "" {
		// The bundle names the database it is about (its infra_key was always "unknown" for an automatic bundle), which is also the
		// key the incident agent's policy check is made against.
		args["infra_key"] = inc.TargetKey
	}
	if inc.SeriesID != "" {
		// Improvement-mode parity with faulttest's own from-trace call (see
		// agentutil.RequestPlaybookDraft): pin the auto-synthesized draft to
		// the entry playbook's own series so it improves that series instead
		// of always cold-starting a new one.
		args["series_id"] = inc.SeriesID
	}
	// Best-effort: a fetch failure just means the bundle's database layer is
	// skipped (create_incident_bundle already tolerates partial collection —
	// see docs/INCIDENTS.md's "Not every layer is populated" note). K8s layer
	// args are deliberately not populated here — reconstructing a kubectl
	// context from a PlaybookRun record is a separate, non-trivial lookup;
	// out of scope for this pass.
	if run, err := g.fetchPlaybookRun(ctx, runID); err == nil && run.ConnectionString != "" {
		args["connection_string"] = run.ConnectionString
	}

	result, err := g.callIncidentDirectTool(ctx, agentInfo.InvokeURL, "create_incident_bundle", args, inc.TraceID)
	if err != nil {
		slog.Warn("triggerIncidentBundle: create_incident_bundle call failed", "incident_id", inc.IncidentID, "run_id", runID, "err", err)
		return
	}
	slog.Info("triggerIncidentBundle: bundle created", "incident_id", inc.IncidentID, "run_id", runID, "bundle_path", result.BundlePath)
}

// callIncidentDirectTool POSTs a structured tool call directly to an agent's
// /tool/{name} endpoint, bypassing the ADK/LLM layer — the core HTTP
// mechanics of dispatchDirectTool, without the response-writing/audit-event
// scaffolding meant for a live inbound gateway request (this is a background
// trigger with no caller to write an HTTP response to).
func (g *Gateway) callIncidentDirectTool(ctx context.Context, invokeURL, toolName string, args map[string]any, traceID string) (*incidentBundleResult, error) {
	baseURL := strings.TrimSuffix(invokeURL, "/invoke")
	reqBody, err := json.Marshal(directToolReq{TraceID: traceID, Args: args})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/tool/"+toolName, bytes.NewReader(reqBody))
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if g.agentAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.agentAPIKey)
	}
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("direct tool call: %w", err)
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	var toolResp directToolResp
	if err := json.Unmarshal(respBytes, &toolResp); err != nil {
		return nil, fmt.Errorf("decode tool response: %w", err)
	}
	if resp.StatusCode >= 400 || toolResp.Error != "" {
		errText := toolResp.Error
		if errText == "" {
			errText = string(respBytes)
		}
		return nil, fmt.Errorf("agent returned %d: %s", resp.StatusCode, errText)
	}

	var result incidentBundleResult
	if err := json.Unmarshal([]byte(toolResp.Output), &result); err != nil {
		return nil, fmt.Errorf("decode incident bundle result: %w", err)
	}
	return &result, nil
}

// postAtGateFeedback stores at-gate feedback submitted at gate approval time,
// before remediation runs. Stored as (feedback_type="triage", feedback_time="at_gate").
// Best-effort: failures are logged but not returned.
func (g *Gateway) postAtGateFeedback(ctx context.Context, runID, operator string, verdictCorrect *bool, verdictNotes string) {
	if g.auditURL == "" || runID == "" {
		return
	}
	payload := map[string]any{
		"operator":      operator,
		"feedback_type": "triage",
		"feedback_time": "at_gate",
	}
	if verdictCorrect != nil {
		payload["verdict_correct"] = *verdictCorrect
	}
	if verdictNotes != "" {
		payload["verdict_notes"] = verdictNotes
	}
	body, _ := json.Marshal(payload)
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("postAtGateFeedback: failed", "run_id", runID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		slog.Warn("postAtGateFeedback: unexpected status", "run_id", runID, "status", resp.StatusCode, "body", strings.TrimSpace(string(b)))
		return
	}
	slog.Info("postAtGateFeedback: at-gate feedback stored", "run_id", runID, "verdict_correct", verdictCorrect)
}

// submitDenialFeedback auto-submits at-gate triage feedback with verdict_correct=false
// when an operator denies the gate. The denial reason, if provided, becomes verdict_notes.
// Best-effort: failures are logged but not returned.
func (g *Gateway) submitDenialFeedback(ctx context.Context, runID, seriesID, operator, reason string) {
	if g.auditURL == "" || runID == "" || seriesID == "" {
		return
	}
	payload := map[string]any{
		"series_id":       seriesID,
		"verdict_correct": false,
		"feedback_type":   "triage",
		"feedback_time":   "at_gate",
		"operator":        operator,
	}
	if reason != "" {
		payload["verdict_notes"] = reason
	}
	body, _ := json.Marshal(payload)
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("submitDenialFeedback: failed to auto-submit feedback", "run_id", runID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		slog.Warn("submitDenialFeedback: unexpected status", "run_id", runID, "status", resp.StatusCode, "body", strings.TrimSpace(string(b)))
	}
}

// handleRequestFeedback handles POST /api/v1/fleet/playbook-runs/{runID}/request-feedback.
//
// Creates a placeholder RunFeedback record (diagnosis_correct unset) in auditd,
// which makes the run appear as a pending "feedback" decision in the Decision Hub.
// Faulttest calls this in --emit-and-wait mode after pollRecovery succeeds, so
// the operator can answer the feedback card in the hub without needing a TTY.
func (g *Gateway) handleRequestFeedback(w http.ResponseWriter, r *http.Request) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "auditd URL not configured")
		return
	}
	runID := r.PathValue("runID")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "runID is required")
		return
	}
	operator := r.Header.Get("X-User")
	if operator == "" {
		operator = "faulttest"
	}
	payload := map[string]any{"operator": operator}
	body, _ := json.Marshal(payload)

	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/feedback"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build auditd request")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		writeError(w, http.StatusBadGateway, "auditd request failed: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.StatusCode)
		w.Write(b) //nolint:errcheck
		return
	}
	baseURL := strings.TrimSuffix(g.baseURL, "/")
	resolveURL := baseURL + "/api/v1/decisions/feedback:" + runID + "/resolve"
	writeJSON(w, http.StatusCreated, map[string]string{
		"run_id":      runID,
		"resolve_url": resolveURL,
	})
}

// ── helpers ───────────────────────────────────────────────────────────────────

// responseCapture is a minimal http.ResponseWriter that buffers the response
// so callers can inspect and modify it before forwarding to the real writer.
type responseCapture struct {
	header http.Header
	body   bytes.Buffer
	code   int
}

func newResponseCapture() *responseCapture {
	return &responseCapture{header: make(http.Header), code: http.StatusOK}
}

func (rc *responseCapture) Header() http.Header         { return rc.header }
func (rc *responseCapture) Write(b []byte) (int, error) { return rc.body.Write(b) }
func (rc *responseCapture) WriteHeader(code int)        { rc.code = code }

// injectFields merges additionalFields into a captured JSON object response
// and writes the result to w. If the body is not a JSON object or
// additionalFields is empty, the captured response is written unchanged.
func injectFields(w http.ResponseWriter, capture *responseCapture, additionalFields map[string]any) {
	// Copy captured headers to real writer first.
	for k, vals := range capture.header {
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}

	if len(additionalFields) == 0 || capture.code != http.StatusOK {
		w.WriteHeader(capture.code)
		w.Write(capture.body.Bytes()) //nolint:errcheck
		return
	}

	var obj map[string]any
	if err := json.Unmarshal(capture.body.Bytes(), &obj); err != nil {
		// Not a JSON object — forward as-is.
		w.WriteHeader(capture.code)
		w.Write(capture.body.Bytes()) //nolint:errcheck
		return
	}
	for k, v := range additionalFields {
		obj[k] = v
	}
	b, err := json.Marshal(obj)
	if err != nil {
		w.WriteHeader(capture.code)
		w.Write(capture.body.Bytes()) //nolint:errcheck
		return
	}
	w.WriteHeader(capture.code)
	w.Write(b) //nolint:errcheck
}

// agentEscalation holds the structured signals parsed from an agent response.
type agentEscalation struct {
	EscalateTo   string // series_id for out-of-scope escalations (ESCALATE_TO signal)
	TransitionTo string // series_id for same-domain triage→remediation transitions (TRANSITION_TO signal)
	Target       string // optional TARGET: connection string — overrides the next chained
	// hop's connection_string when this hop's diagnosis concerns a different
	// server than the one it was launched against (e.g. DB agent escalating to
	// sysadmin about a replica while its own connection_string stays pinned to
	// the primary throughout the chain). Deliberately a structured signal line,
	// not left to free-text FINDINGS extraction — see PlaybookRunRequest.Namespace's
	// doc comment for why a value load-bearing for correctness shouldn't be
	// trusted from prose the model writes.
	Findings      string // one-sentence diagnosis summary
	CleanText     string // response text with signal lines removed
	SawSignalLine bool   // true iff a TRANSITION_TO: or ESCALATE_TO: line was present at
	// all, regardless of whether its value resolved to a real target, "none",
	// or "" — lets callers distinguish "explicitly declined" (compliant) from
	// "protocol violation: line omitted entirely" (both collapse to empty
	// EscalateTo/TransitionTo otherwise).
}

// directiveLabels are the signal lines the response protocol defines.
var directiveLabels = []string{"TRANSITION_TO:", "ESCALATE_TO:", "FINDINGS:", "TARGET:"}

// directiveLabelBold turns a bold label (**FINDINGS:** text) into a plain one.
var directiveLabelBold = func() *strings.Replacer {
	var pairs []string
	for _, l := range directiveLabels {
		pairs = append(pairs, "**"+l+"**", l)
	}
	return strings.NewReplacer(pairs...)
}()

// normalizeDirectiveLine returns line trimmed, with the markdown a model wraps
// around a signal line removed so the line can be recognised: a bold label
// (**FINDINGS:** text), a whole line in bold, italics or code
// (**TRANSITION_TO: pbs_x**, `ESCALATE_TO: none`). A line that is not a signal
// line once that is stripped comes back as it was (trimmed), so ordinary prose
// is never altered.
//
// A model that bolds the whole TRANSITION_TO line is not breaking the protocol
// in any way that matters, and a parser that does not see it routes the run as
// if the signal were omitted: no hand-off, and so no gate and no remediation.
func normalizeDirectiveLine(line string) string {
	trimmed := strings.TrimSpace(line)
	t := directiveLabelBold.Replace(trimmed)
	if hasDirectivePrefix(t) {
		return t
	}
	if w := strings.Trim(t, "*_` \t"); hasDirectivePrefix(w) {
		return w
	}
	return t
}

func hasDirectivePrefix(s string) bool {
	for _, l := range directiveLabels {
		if strings.HasPrefix(s, l) {
			return true
		}
	}
	return false
}

// parseAgentEscalation scans the agent's response text for structured signal
// lines injected by the response protocol section of the triage prompt:
//
//	FINDINGS: <summary>
//	ESCALATE_TO: <series_id>
//
// These lines are stripped from the visible text returned to the operator.
// As a fallback, if no FINDINGS: line is present, the function extracts the
// content of a **CONCLUSION:** paragraph (Gemini's preferred alternative).
func parseAgentEscalation(text string) agentEscalation {
	var result agentEscalation
	var cleaned strings.Builder
	for _, line := range strings.Split(text, "\n") {
		trimmed := normalizeDirectiveLine(line)
		if strings.HasPrefix(trimmed, "TRANSITION_TO:") {
			result.SawSignalLine = true
			v := strings.TrimSpace(strings.TrimPrefix(trimmed, "TRANSITION_TO:"))
			if v != "none" && v != "" {
				result.TransitionTo = v
			}
		} else if strings.HasPrefix(trimmed, "ESCALATE_TO:") {
			result.SawSignalLine = true
			v := strings.TrimSpace(strings.TrimPrefix(trimmed, "ESCALATE_TO:"))
			if v != "none" && v != "" {
				result.EscalateTo = v
			}
		} else if strings.HasPrefix(trimmed, "FINDINGS:") {
			result.Findings = strings.TrimSpace(strings.TrimPrefix(trimmed, "FINDINGS:"))
		} else if strings.HasPrefix(trimmed, "TARGET:") {
			result.Target = strings.TrimSpace(strings.TrimPrefix(trimmed, "TARGET:"))
		} else {
			cleaned.WriteString(line)
			cleaned.WriteByte('\n')
		}
	}
	result.CleanText = strings.TrimRight(cleaned.String(), "\n")

	// Fallback: extract findings from **CONCLUSION:** when the model ignored the protocol.
	if result.Findings == "" {
		result.Findings = extractConclusionFallback(result.CleanText)
	}
	return result
}

// findingsOnlyOutcome is the outcome of a run that ended with FINDINGS and
// no hand-off, by what it did rather than what it said. A remediation
// playbook resolved only if its own trace shows a write or destructive tool
// call that succeeded (tool_execution events, written by the agent's tool
// layer, not the model), and is no_action otherwise: found live 2026-10-11, a
// restore remediation whose stale-backup precondition failed changed nothing,
// said a human must decide, and recorded "resolved" with the database still
// down. A triage playbook is diagnosed (a human decides what's next) unless
// it found nothing to fix (recommended monitor / no changes needed), which is
// resolved. When the trace can't be read, the remediation keeps the old
// "resolved" rather than be reported as having done nothing.
func (g *Gateway) findingsOnlyOutcome(pb *audit.Playbook, findings, traceID string, since time.Time) string {
	if pb.PlaybookType != "remediation" {
		if findingsRecommendMonitor(findings) {
			return audit.OutcomeResolved
		}
		return audit.OutcomeDiagnosed
	}
	if g.auditURL == "" || traceID == "" {
		slog.Warn("playbook: can't check the remediation's own tool calls (no auditd or trace); recording resolved",
			"series_id", pb.SeriesID, "trace_id", traceID)
		return audit.OutcomeResolved
	}
	events, err := audit.FetchToolExecutionEventsErr(g.auditURL, g.auditAPIKey, traceID, since)
	if err != nil {
		slog.Warn("playbook: can't read the remediation's tool calls; recording resolved",
			"series_id", pb.SeriesID, "trace_id", traceID, "err", err)
		return audit.OutcomeResolved
	}
	if changedSomething(events) {
		return audit.OutcomeResolved
	}
	return audit.OutcomeNoAction
}

// changedSomething reports whether events include a write or destructive
// tool call that didn't error.
func changedSomething(events []audit.Event) bool {
	for _, ev := range events {
		if ev.Tool == nil || ev.Tool.Error != "" {
			continue
		}
		if ev.ActionClass == audit.ActionWrite || ev.ActionClass == audit.ActionDestructive {
			return true
		}
	}
	return false
}

// findingsRecommendMonitor reports whether the FINDINGS line from a triage run
// indicates no actionable remediation is needed. The gate and auto-chain are
// both skipped when this returns true.
//
// Values that mean "nothing to do":
//   - recommended=monitor    (vacuum, slow-query, connection triage)
//   - recommended=no_changes_needed  (checkpoint-bgwriter triage)
func findingsRecommendMonitor(findings string) bool {
	if findings == "" {
		return false
	}
	const key = "recommended="
	idx := strings.Index(findings, key)
	if idx < 0 {
		return false
	}
	val := findings[idx+len(key):]
	if end := strings.IndexAny(val, "; \t\n"); end >= 0 {
		val = val[:end]
	}
	return val == "monitor" || val == "no_changes_needed"
}

// normalizeProtocolLine strips markdown a model can wrap around a structured
// protocol line without changing its meaning: a leading list-bullet ("- " or
// "* ") and any "**" bold-marker pairs, wherever they fall in the line — not
// just at the very edges. The previous edge-only `strings.Trim(s, "*")` only
// removes leading/trailing asterisks, which is enough for a model bolding an
// entire line (`**HYPOTHESIS_1: text**`) but not one bolding only a label
// mid-line and leaving the rest plain (found live 2026-09-08 on
// db-replica-stalled: `- **HYPOTHESIS_1 (primary):** <text>` and
// `  - **Confidence:** 0.95`) — the label's closing "**" sits mid-string,
// immediately followed by real content an edge-trim can't reach.
func normalizeProtocolLine(line string) string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "- ")
	trimmed = strings.TrimPrefix(trimmed, "* ")
	trimmed = strings.ReplaceAll(trimmed, "**", "")
	return strings.TrimSpace(trimmed)
}

// trimEvidenceTrailingCommentary strips unquoted commentary a model appends
// after its own last verbatim quote on an EVIDENCE line — e.g.
// `"active | f" and "lag_bytes | 129029872" for pg_stat_replication`, where
// `for pg_stat_replication` sits entirely outside any quote the model wrote
// (found live 2026-09-08, same fault family as the compound-quote and
// backslash-escaping fixes: the model correctly quotes real facts, then adds
// an unquoted explanatory tail — "for <view>", "showing <interpretation>" —
// that fails verification not because it's fabricated, but because it was
// never a quote in the first place).
//
// The raw, pre-trim EVIDENCE value objectively distinguishes "properly
// quote-delimited" from "has a trailing unquoted tail": find the position of
// the *last* literal `"` in the value. If nothing follows it (once trimmed),
// the value already ends the way the protocol asks — unchanged. If
// something does follow it, that tail is provably outside every quote span
// the model wrote (it comes after the very last one), so it's discarded
// before the existing outer-quote-strip runs, rather than being carried
// forward to fail verification as if it claimed to be verbatim.
//
// This is deliberately narrower than exempting "the last split segment"
// after splitEvidenceQuoteParts runs — that would be ambiguous (a
// single-quote value's *only* segment IS the whole quote and must still be
// checked in full). Operating on quote-character position in the raw string
// has no such ambiguity: a value with zero interior quotes is untouched by
// this function entirely, only a value where real trailing text follows a
// real quote character is affected.
func trimEvidenceTrailingCommentary(ev string) string {
	lastQuote := strings.LastIndex(ev, "\"")
	if lastQuote < 0 {
		return ev
	}
	if tail := strings.TrimSpace(ev[lastQuote+1:]); tail != "" {
		return ev[:lastQuote+1]
	}
	return ev
}

// cutPrefixFold reports whether s has the given prefix, case-insensitively,
// and if so returns the remainder using s's own original casing — same
// signature/semantics as strings.CutPrefix, but tolerant of a model writing
// "Confidence:"/"Evidence:" instead of the requested all-caps "CONFIDENCE:"/
// "EVIDENCE:" (found live 2026-09-08, same response as normalizeProtocolLine's
// example above).
func cutPrefixFold(s, prefix string) (string, bool) {
	if len(s) < len(prefix) || !strings.EqualFold(s[:len(prefix)], prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

// parseDiagnosticReport scans the agent response for HYPOTHESIS_N: lines and
// parses them into a DiagnosticReport. Returns nil when no hypothesis lines are
// found (backward compat — caller falls through to parseAgentEscalation).
//
// Expected line format:
//
//	HYPOTHESIS_1: <text> | CONFIDENCE: 0.85 | EVIDENCE: "<quote>"
//	HYPOTHESIS_2: <text> | CONFIDENCE: 0.30 | REJECTED: <reason>
//	ROOT_CAUSE: HYPOTHESIS_1
//	ACTION_TAKEN: <what was done>
func parseDiagnosticReport(text string) *audit.DiagnosticReport {
	var hypotheses []audit.DiagnosticHypothesis
	var rootCauseRef, actionTaken string

	lines := strings.Split(text, "\n")
	for i, line := range lines {
		// normalizeProtocolLine strips a leading list-bullet and any "**"
		// bold markers wherever they fall — not just at the line's edges —
		// so "- **HYPOTHESIS_1 (primary):** <text>" (found live 2026-09-08 on
		// db-replica-stalled) is handled identically to plain "HYPOTHESIS_1:
		// <text>". See its own doc comment for why an edge-only trim can't
		// reach this shape.
		trimmed := normalizeProtocolLine(line)

		// HYPOTHESIS_N: ...
		if hypMatch := matchHypothesisLine(trimmed); hypMatch != nil {
			hypotheses = append(hypotheses, *hypMatch)
			// Look ahead up to 5 lines for CONFIDENCE/EVIDENCE/REJECTED on separate
			// lines — LLMs sometimes emit these as standalone lines after the
			// hypothesis header instead of pipe-delimited on the same line.
			last := &hypotheses[len(hypotheses)-1]
			for j := i + 1; j < len(lines) && j <= i+5; j++ {
				next := normalizeProtocolLine(lines[j])
				if next == "" {
					continue
				}
				// cutPrefixFold: case-insensitive, since the same live
				// response used "Confidence:"/"Evidence:" instead of the
				// requested all-caps "CONFIDENCE:"/"EVIDENCE:".
				if after, ok := cutPrefixFold(next, "CONFIDENCE:"); ok {
					if last.Confidence == 0 {
						if c, err := strconv.ParseFloat(strings.TrimSpace(after), 64); err == nil {
							last.Confidence = c
						}
					}
				} else if after, ok := cutPrefixFold(next, "EVIDENCE:"); ok {
					if last.Evidence == "" {
						ev := strings.TrimSpace(after)
						ev = trimEvidenceTrailingCommentary(ev)
						ev = strings.Trim(ev, "\"")
						last.Evidence = ev
					}
				} else if after, ok := cutPrefixFold(next, "REJECTED:"); ok {
					if last.RejectedReason == "" {
						last.RejectedReason = strings.TrimSpace(after)
					}
				} else {
					break // stop at any non-continuation line
				}
			}
			continue
		}
		if strings.HasPrefix(trimmed, "ROOT_CAUSE:") {
			rootCauseRef = strings.TrimSpace(strings.TrimPrefix(trimmed, "ROOT_CAUSE:"))
			continue
		}
		if strings.HasPrefix(trimmed, "ACTION_TAKEN:") {
			actionTaken = strings.TrimSpace(strings.TrimPrefix(trimmed, "ACTION_TAKEN:"))
		}
	}
	if len(hypotheses) == 0 {
		return nil
	}

	// Mark the primary hypothesis. ROOT_CAUSE: HYPOTHESIS_N (1-based index).
	primaryRank := 1
	if strings.HasPrefix(rootCauseRef, "HYPOTHESIS_") {
		if n, err := strconv.Atoi(strings.TrimPrefix(rootCauseRef, "HYPOTHESIS_")); err == nil {
			primaryRank = n
		}
	}
	rootCauseText := ""
	for i := range hypotheses {
		if hypotheses[i].Rank == primaryRank {
			hypotheses[i].IsPrimary = true
			rootCauseText = hypotheses[i].Text
		}
	}

	return &audit.DiagnosticReport{
		Hypotheses:  hypotheses,
		RootCause:   rootCauseText,
		ActionTaken: actionTaken,
	}
}

// splitOutsideQuotes splits s on sep, skipping any occurrence of sep that
// falls inside a double-quoted region. Doesn't handle escaped quotes (\") —
// not needed here, EVIDENCE quotes are plain tool output text, not
// re-encoded JSON. Toggles a simple in/out-of-quotes flag on each '"'
// encountered; an odd number of quote characters (a genuinely malformed
// line) just leaves the parser "inside quotes" for the remainder of the
// string, which degrades to "don't split further" rather than panicking or
// misparsing worse.
func splitOutsideQuotes(s, sep string) []string {
	var parts []string
	inQuotes := false
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			inQuotes = !inQuotes
			continue
		}
		if !inQuotes && strings.HasPrefix(s[i:], sep) {
			parts = append(parts, s[start:i])
			i += len(sep) - 1
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	return parts
}

// matchHypothesisLine parses a single HYPOTHESIS_N: ... line.
// Returns nil if the line does not match.
func matchHypothesisLine(line string) *audit.DiagnosticHypothesis {
	// Must start with HYPOTHESIS_<digit>:
	upper := strings.ToUpper(line)
	if !strings.HasPrefix(upper, "HYPOTHESIS_") {
		return nil
	}
	colonIdx := strings.Index(line, ":")
	if colonIdx < 0 {
		return nil
	}
	rankStr := strings.TrimSpace(line[len("HYPOTHESIS_"):colonIdx])
	// Take only the leading digit run, ignoring any trailing annotation a
	// model inserts before the colon — e.g. "HYPOTHESIS_1 (primary):"
	// instead of "HYPOTHESIS_1:" (found live 2026-09-08, same response as
	// normalizeProtocolLine's example). strconv.Atoi on the full rankStr
	// would reject "1 (primary)" outright.
	digitEnd := 0
	for digitEnd < len(rankStr) && rankStr[digitEnd] >= '0' && rankStr[digitEnd] <= '9' {
		digitEnd++
	}
	if digitEnd == 0 {
		return nil
	}
	rank, err := strconv.Atoi(rankStr[:digitEnd])
	if err != nil {
		return nil
	}

	rest := strings.TrimSpace(line[colonIdx+1:])
	h := audit.DiagnosticHypothesis{Rank: rank}

	// Split on " | " to get fields — but not inside a quoted EVIDENCE value.
	// A model quoting a raw psql -x line verbatim (exactly what the protocol
	// asks for: "a short verbatim quote from tool output") routinely
	// produces text like EVIDENCE: "reply_lag_seconds | 52" — a plain
	// strings.Split here would shred that quote right at its own internal
	// " | ", truncating h.Evidence down to just "reply_lag_seconds" and
	// silently losing the actual value. Found live (2026-09-02): this
	// wasn't specific to any one signal — replica_disconnected's own
	// confirmation happened to use resource_named_in_quote (checks raw
	// response text, unaffected), which is what hid this bug until a
	// numeric signal using the default evidence_quote_contains_value probe
	// (which depends on this exact parsing) hit it.
	parts := splitOutsideQuotes(rest, " | ")
	if len(parts) == 0 {
		return nil
	}
	h.Text = strings.TrimSpace(parts[0])

	for _, part := range parts[1:] {
		part = strings.TrimSpace(part)
		if after, ok := strings.CutPrefix(part, "CONFIDENCE:"); ok {
			c, err := strconv.ParseFloat(strings.TrimSpace(after), 64)
			if err == nil {
				h.Confidence = c
			}
		} else if after, ok := strings.CutPrefix(part, "EVIDENCE:"); ok {
			ev := strings.TrimSpace(after)
			ev = trimEvidenceTrailingCommentary(ev)
			ev = strings.Trim(ev, "\"")
			h.Evidence = ev
		} else if after, ok := strings.CutPrefix(part, "REJECTED:"); ok {
			h.RejectedReason = strings.TrimSpace(after)
		}
	}
	return &h
}

// extractConclusionFallback extracts a findings summary from common conclusion
// patterns that LLMs use instead of the structured FINDINGS: line:
//
//   - Inline: "**CONCLUSION:** ..." or "CONCLUSION: ..."
//   - Section heading followed by a bold status line:
//     "## Findings Summary\n\n**DB status: HEALTHY**"
//   - Any standalone bold line containing a status keyword (last resort)
func extractConclusionFallback(text string) string {
	lines := strings.Split(text, "\n")

	// Pass 1: inline CONCLUSION: prefix on a single line.
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"**CONCLUSION:**", "**Conclusion:**", "CONCLUSION:"} {
			if strings.HasPrefix(trimmed, prefix) {
				v := strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
				v = strings.Trim(v, "* ")
				if v != "" {
					return v
				}
			}
		}
	}

	// Pass 2: section heading ("## Findings Summary", "## Summary", "## Conclusion")
	// followed by the first non-empty, non-heading line.
	headingRe := regexp.MustCompile(`(?i)^#{1,3}\s+(findings\s+summary|summary|conclusion|investigation\s+summary)`)
	for i, line := range lines {
		if headingRe.MatchString(strings.TrimSpace(line)) {
			for _, after := range lines[i+1:] {
				v := strings.TrimSpace(after)
				if v == "" || strings.HasPrefix(v, "#") {
					continue
				}
				// Strip markdown bold/italic markers.
				v = strings.Trim(v, "* _")
				if v != "" {
					return v
				}
			}
		}
	}

	// Pass 3: last-resort — any standalone bold line in the final third of the
	// response containing a status keyword (OPERATIONAL, HEALTHY, DOWN, etc.).
	statusRe := regexp.MustCompile(`(?i)(operational|healthy|unavailable|unreachable|down|resolved|escalat)`)
	start := len(lines) * 2 / 3
	if start < 0 {
		start = 0
	}
	for _, line := range lines[start:] {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "**") && strings.HasSuffix(trimmed, "**") && statusRe.MatchString(trimmed) {
			v := strings.Trim(trimmed, "* ")
			if v != "" {
				return v
			}
		}
	}

	return ""
}

// checkRequiresEvidence checks whether any of the playbook's required evidence
// patterns are absent from the provided context string. Returns a warning
// message for each unmatched pattern. Returns nil when RequiresEvidence is empty.
// When context is empty all patterns are considered absent (the operator has not
// supplied log snippets confirming the hypothesis).
func checkRequiresEvidence(patterns []string, ctx string) []string {
	if len(patterns) == 0 {
		return nil
	}
	var missing []string
	for _, pat := range patterns {
		var matched bool
		if ctx != "" {
			re, err := regexp.Compile("(?i)" + pat)
			if err == nil {
				matched = re.MatchString(ctx)
			} else {
				// Fall back to case-insensitive substring match for invalid regexps.
				matched = strings.Contains(strings.ToLower(ctx), strings.ToLower(pat))
			}
		}
		if !matched {
			missing = append(missing, fmt.Sprintf("expected evidence pattern not found in provided context: %q", pat))
		}
	}
	return missing
}

// checkContextConsistency warns when the operator-supplied context contains
// terminology inconsistent with the server's known hosting type. For example,
// K8s terms (pod, kubectl, namespace) on a Docker-hosted server mislead the
// agent into calling K8s tools, which will fail or operate on the wrong target.
//
// Returns nil when infra config is absent, the server is unknown, or no
// cross-type terminology is found. Execution is never blocked.
func checkContextConsistency(cfg *infra.Config, connectionString, operatorContext string) []string {
	if cfg == nil || connectionString == "" || operatorContext == "" {
		return nil
	}

	// Locate the server by map key, display name, or full connection string.
	var server *infra.DBServer
	for key, db := range cfg.DBServers {
		if key == connectionString || db.Name == connectionString || db.ConnectionString == connectionString {
			d := db
			server = &d
			break
		}
	}
	if server == nil {
		return nil
	}

	isK8s := server.K8sCluster != ""
	var runtime string
	if server.VMName != "" {
		if vm, ok := cfg.VMs[server.VMName]; ok {
			runtime = vm.Runtime
		}
	}

	ctx := strings.ToLower(operatorContext)
	var warnings []string

	if !isK8s {
		// Server is not Kubernetes-hosted — K8s terminology in context misdirects the agent.
		k8sKeywords := []string{"pod ", "pods ", "kubectl", "deployment", "statefulset", "namespace", "kubernetes", "k8s"}
		for _, kw := range k8sKeywords {
			if strings.Contains(ctx, kw) {
				label := serverHostingLabel(server, runtime)
				warnings = append(warnings, fmt.Sprintf(
					"context mentions %q but %q is %s — Kubernetes tools will not apply to this server",
					strings.TrimSpace(kw), server.Name, label))
				break
			}
		}
	}

	isContainer := runtime == "docker" || runtime == "podman"
	if !isContainer && !isK8s {
		// Server is not container-hosted — Docker/Podman terminology is misleading.
		containerKeywords := []string{"docker ", "docker exec", "docker run", "podman "}
		for _, kw := range containerKeywords {
			if strings.Contains(ctx, kw) {
				warnings = append(warnings, fmt.Sprintf(
					"context mentions %q but %q is not container-hosted (runtime=%q)",
					strings.TrimSpace(kw), server.Name, runtime))
				break
			}
		}
	}

	return warnings
}

// serverHostingLabel returns a short human-readable description of where db runs.
func serverHostingLabel(db *infra.DBServer, runtime string) string {
	if runtime == "docker" || runtime == "podman" {
		return runtime + "-hosted"
	}
	if db.VMName != "" {
		return "VM-hosted"
	}
	return "standalone"
}

// buildServerTypeHint returns a prompt fragment describing how the target server is hosted,
// so the agent knows which diagnostic tools are appropriate and doesn't apply K8s reasoning
// to Docker/VM-hosted servers or vice versa.
// Returns "" if cfg is nil or the server cannot be found.
func buildServerTypeHint(cfg *infra.Config, connectionString string) string {
	if cfg == nil || connectionString == "" {
		return ""
	}
	var server *infra.DBServer
	for key, db := range cfg.DBServers {
		if key == connectionString || db.Name == connectionString || db.ConnectionString == connectionString {
			d := db
			server = &d
			break
		}
	}
	if server == nil {
		return ""
	}

	if server.K8sCluster != "" {
		ns := server.K8sNamespace
		if ns == "" {
			ns = "default"
		}
		cluster := server.K8sCluster
		hint := fmt.Sprintf("Server type: Kubernetes pod (cluster: %s, namespace: %s)", cluster, ns)
		if server.K8sPodSelector != "" {
			hint += fmt.Sprintf(", pod selector: %s", server.K8sPodSelector)
		}
		hint += ".\nKubectl commands, pod log retrieval, and K8s event lookups are applicable to this server."
		return hint
	}

	var runtime string
	var vmAddr string
	if server.VMName != "" {
		if vm, ok := cfg.VMs[server.VMName]; ok {
			runtime = vm.Runtime
			vmAddr = vm.Address
		}
	}

	if runtime == "docker" || runtime == "podman" {
		hint := fmt.Sprintf("Server type: %s container", runtime)
		if vmAddr != "" {
			hint += fmt.Sprintf(" on VM %q (%s)", server.VMName, vmAddr)
		}
		if server.ContainerName != "" {
			hint += fmt.Sprintf(", container name: %s", server.ContainerName)
		}
		hint += ".\nThis is NOT a Kubernetes-managed server — do NOT attempt kubectl commands, pod queries, pod log retrieval, or K8s event lookups. Use docker/host-level diagnostics only."
		return hint
	}

	if server.VMName != "" {
		hint := fmt.Sprintf("Server type: bare VM (%s", server.VMName)
		if vmAddr != "" {
			hint += fmt.Sprintf(" / %s", vmAddr)
		}
		hint += ")"
		if server.SystemdUnit != "" {
			hint += fmt.Sprintf(", systemd unit: %s", server.SystemdUnit)
		}
		hint += ".\nThis is NOT a Kubernetes-managed server — do NOT use kubectl or K8s tools."
		return hint
	}

	return "Server type: standalone PostgreSQL — NOT Kubernetes-managed. Do NOT use kubectl or K8s tools."
}

// checkTargetScope returns connection strings from audit events for traceID that
// differ from intendedTarget, and the same drift attributed to the specific tool
// calls that produced it. Used to detect when the agent queried a server other
// than the one specified in the playbook run request.
//
// cfg is used to resolve a short server name (e.g. "test-pg") to its canonical
// connection string from infra config, so that the full resolved form used by
// the agent (e.g. "host=localhost port=35432 dbname=postgres user=postgres")
// is not incorrectly flagged as drift.
//
// drift is deduplicated by connection string, as before. detail has one entry
// per offending tool call, deduplicated by (tool, connection string) pair — a
// second call to the same wrong target from the same tool is not repeated, but
// two different tools drifting to the same (or different) target both show up.
//
// Returns (nil, nil) when auditURL is empty, no traceID, or no drift is found.
func checkTargetScope(cfg *infra.Config, auditURL, apiKey, traceID string, since time.Time, intendedTarget string) (drift []string, detail []audit.TargetDriftDetail) {
	if auditURL == "" || traceID == "" || intendedTarget == "" {
		return nil, nil
	}

	// Resolve short name to canonical connection string so that a short name
	// (infra config key, display Name, or Docker/Podman container name — e.g.
	// "test-pg" as the container for the "test-db" entry) and the full-form
	// "host=localhost port=35432 ..." are treated as the same server.
	resolved := intendedTarget
	if cfg != nil {
		for key, db := range cfg.DBServers {
			if key == intendedTarget || db.Name == intendedTarget ||
				(db.ContainerName != "" && db.ContainerName == intendedTarget) {
				resolved = db.ConnectionString
				break
			}
		}
	}

	// If intendedTarget is a short name (no "=" → not a connection string) and we
	// couldn't resolve it to a full connection string, we cannot reliably compare it
	// against the full-form strings the agent records in audit. Skip the check to
	// avoid false positives; callers should ensure infra config is loaded.
	if resolved == intendedTarget && !strings.Contains(intendedTarget, "=") {
		slog.Debug("checkTargetScope: cannot resolve short name to connection string, skipping",
			"intended", intendedTarget)
		return nil, nil
	}

	events := audit.FetchToolExecutionEvents(auditURL, apiKey, traceID, since)
	seenCS := map[string]bool{}
	seenDetail := map[string]bool{}
	for _, ev := range events {
		if ev.Tool == nil {
			continue
		}
		cs, _ := ev.Tool.Parameters["connection_string"].(string)
		if cs == "" {
			continue
		}
		if targetMatches(intendedTarget, cs) || targetMatches(resolved, cs) {
			continue
		}
		seenCS[cs] = true
		detailKey := ev.Tool.Name + "\x00" + cs
		if !seenDetail[detailKey] {
			seenDetail[detailKey] = true
			detail = append(detail, audit.TargetDriftDetail{Tool: ev.Tool.Name, ConnectionString: cs})
		}
	}
	if len(seenCS) == 0 {
		return nil, nil
	}
	drift = make([]string, 0, len(seenCS))
	for cs := range seenCS {
		drift = append(drift, cs)
	}
	sort.Strings(drift)
	sort.Slice(detail, func(i, j int) bool {
		if detail[i].Tool != detail[j].Tool {
			return detail[i].Tool < detail[j].Tool
		}
		return detail[i].ConnectionString < detail[j].ConnectionString
	})
	return drift, detail
}

// PolicyDenialSummary is the response-facing shape of a single policy_decision
// event with Effect=="deny" for a hop — surfaced on the playbook-run response
// so a human (or downstream tool) can see *why* the agent's narrated tool call
// never produced a tool_execution event, without having to separately query
// auditd or take the agent's own prose explanation on faith. Tool-name
// attribution is deliberately out of scope: PolicyDecision has no tool-name
// field today (RecordPolicyDecision never populates Event.Tool), so
// ResourceType/ResourceName/Message is the most specific attribution
// currently possible.
type PolicyDenialSummary struct {
	ResourceType string `json:"resource_type,omitempty"`
	ResourceName string `json:"resource_name,omitempty"`
	PolicyName   string `json:"policy_name,omitempty"`
	Message      string `json:"message,omitempty"`
}

// checkPolicyDenials returns a summary of every policy_decision event with
// Effect=="deny" recorded for traceID since the hop started. Unlike
// checkTargetScope, this has no "intended" concept to compare against — any
// denial is worth surfacing, since it's a deterministic, code-derived
// explanation for missing tool evidence that the agent's own narration
// cannot be trusted to self-report accurately.
func checkPolicyDenials(auditURL, apiKey, traceID string, since time.Time) []PolicyDenialSummary {
	if auditURL == "" || traceID == "" {
		return nil
	}
	events := audit.FetchPolicyDecisionEvents(auditURL, apiKey, traceID, since)
	var denials []PolicyDenialSummary
	for _, ev := range events {
		if ev.PolicyDecision == nil || ev.PolicyDecision.Effect != "deny" {
			continue
		}
		denials = append(denials, PolicyDenialSummary{
			ResourceType: ev.PolicyDecision.ResourceType,
			ResourceName: ev.PolicyDecision.ResourceName,
			PolicyName:   ev.PolicyDecision.PolicyName,
			Message:      ev.PolicyDecision.Message,
		})
	}
	return denials
}

// appendPolicyDenials accumulates policy denials into extra["policy_denials"]
// across hops, mirroring appendWarning's accumulate-don't-overwrite pattern.
func appendPolicyDenials(extra map[string]any, denials []PolicyDenialSummary) {
	if len(denials) == 0 {
		return
	}
	existing, _ := extra["policy_denials"].([]PolicyDenialSummary)
	extra["policy_denials"] = append(existing, denials...)
}

// checkFabricationRisk returns the Mismatch/NarratedNotConfirmed fields from
// any delegation_verification event recorded for traceID since the hop
// started — the orthogonal counterpart to checkTargetScope's target_drift:
// drift requires a real tool call against the wrong server, fabrication
// requires the model to claim a tool call that never executed at all. Prior
// to this, neither was visible on the live response — proxyToAgentWithTool
// only set an X-Audit-Mismatch response header with no detail, which the
// playbook-run path never read; the only way to see fabrication risk was to
// query the audit trail directly. Multiple delegation_verification events
// can exist for the same trace (target-drift and protocol-violation each
// write their own with Mismatch always false and no NarratedNotConfirmed) —
// aggregating across all of them is safe since only the genuine fabrication
// check ever populates these two fields.
func checkFabricationRisk(auditURL, apiKey, traceID string, since time.Time) (mismatch bool, narratedNotConfirmed []string) {
	if auditURL == "" || traceID == "" {
		return false, nil
	}
	events := audit.FetchDelegationVerificationEvents(auditURL, apiKey, traceID, since)
	seen := map[string]bool{}
	for _, ev := range events {
		if ev.DelegationVerification == nil {
			continue
		}
		if ev.DelegationVerification.Mismatch {
			mismatch = true
		}
		for _, tool := range ev.DelegationVerification.NarratedNotConfirmed {
			if !seen[tool] {
				seen[tool] = true
				narratedNotConfirmed = append(narratedNotConfirmed, tool)
			}
		}
	}
	return mismatch, narratedNotConfirmed
}

// appendFabricationRisk accumulates mismatch/narrated_not_confirmed into
// extra across hops, mirroring appendPolicyDenials's accumulate pattern.
func appendFabricationRisk(extra map[string]any, mismatch bool, narratedNotConfirmed []string) {
	if mismatch {
		extra["mismatch"] = true
	}
	if len(narratedNotConfirmed) == 0 {
		return
	}
	existing, _ := extra["narrated_not_confirmed"].([]string)
	seen := map[string]bool{}
	for _, t := range existing {
		seen[t] = true
	}
	for _, t := range narratedNotConfirmed {
		if !seen[t] {
			seen[t] = true
			existing = append(existing, t)
		}
	}
	extra["narrated_not_confirmed"] = existing
}

// checkEvidenceProvenance verifies each hypothesis's EVIDENCE quote against the
// hop's real tool_execution output — content-provenance (fabrication-detection
// Layer 3, v0.28.0), the sibling of checkFabricationRisk's action-provenance
// check above: that one verifies a claimed tool call really happened; this
// verifies a claimed fact really came from somewhere real. Checks every
// hypothesis with a non-empty Evidence field, not just the primary — a
// fabricated quote backing a rejected hypothesis is just as much a trust
// problem as one backing the root cause. Matches against any tool_execution
// event in the hop's window, not a specifically-named one — the diagnosis
// protocol doesn't have hypotheses name which tool a quote came from, and
// requiring that would be a separate, bigger protocol change.
//
// A quote is first split into its individually-quoted spans
// (splitEvidenceQuoteParts); a compound one — a model citing two separate
// facts as `"fact one" and "fact two"` produces exactly one Evidence string
// containing both — has each span verified on its own, never as one joined
// whole. Checking the whole joined string first (tried and reverted) turns
// out to be unsafe, not just less precise: the numeric-reformatting fallback
// in evidenceQuoteVerified compares values only, so a real number in one
// span would silently wave through arbitrary fabricated prose glued next to
// it in another span. Splitting first, and reporting exactly which span
// didn't verify, closes that gap and avoids indicting a real span just
// because it happened to share an Evidence field with a fabricated one
// (found live 2026-09-07: db-replica-disconnected's own slot data, correctly
// quoted, got flagged alongside an unrelated paraphrase). Still fully
// deterministic, no fuzzy matching: splitting only recognizes the literal
// `"..." and/,"..."` shape a compound citation actually has after
// parseDiagnosticReport strips just the outermost quote pair.
//
// Deliberately does NOT verify that the conclusion drawn from a verified-real
// quote is correct — only that the quote itself traces back to something real.
// See OBJECTIVE_EVIDENCE.md §8 for why this project rejects fuzzy/LLM-judged
// matching for governance-relevant checks; this one stays fully deterministic.
//
// Returns primary and secondary separately (found live 2026-09-07: treating
// both identically meant a textbook-correct, STABLE diagnosis could never
// earn a CLEAN cert because a *rejected* alternative hypothesis cited an
// invented detail — the same "right conclusion, gated like a wrong one"
// mistake objectiveEvidenceSignals' own doc comment already names for a
// sibling signal, one layer over: primary vs. non-primary hypothesis instead
// of confirmed vs. merely-present). primary backs the report's ROOT_CAUSE and
// is what an operator would actually act on if left unsupervised — unverified
// evidence there is a real trust problem in the conclusion itself and stays a
// CLEAN-blocking signal. secondary backs a hypothesis the model itself
// rejected — still worth recording (a model willing to invent a plausible
// detail for a discarded theory is a real reliability data point, and an
// operator reading the full transcript later shouldn't hit fabricated
// content anywhere in it), but doesn't block CLEAN on its own: the model's
// actual, acted-on conclusion was not built on it. Each returned string is
// prefixed with the owning hypothesis's own text ("<hypothesis> — <quote>")
// so a caller doesn't have to separately query the audit trail to see which
// claim the flagged quote was backing (found live 2026-09-07: reconstructing
// that pairing by hand, across the raw tool_execution trace, was the exact
// friction this prefix exists to remove).
func checkEvidenceProvenance(auditURL, apiKey, traceID string, since time.Time, report *audit.DiagnosticReport) (primary, secondary []string) {
	if auditURL == "" || traceID == "" || report == nil {
		return nil, nil
	}
	type quoteSource struct {
		quote     string
		hypText   string
		isPrimary bool
	}
	var quotes []quoteSource
	for _, h := range report.Hypotheses {
		if h.Evidence != "" {
			quotes = append(quotes, quoteSource{quote: h.Evidence, hypText: h.Text, isPrimary: h.IsPrimary})
		}
	}
	if len(quotes) == 0 {
		return nil, nil
	}
	events := audit.FetchToolExecutionEvents(auditURL, apiKey, traceID, since)
	var outputs []string
	for _, ev := range events {
		if ev.Tool == nil {
			continue
		}
		if ev.Tool.Result != "" {
			outputs = append(outputs, ev.Tool.Result)
			if flat := flattenJSONEvidence(ev.Tool.Result); flat != "" {
				outputs = append(outputs, flat)
			}
		}
		// A tool that refused or failed records its text in Error, not Result. A
		// quote taken from a refusal (the restore refusing for the budget, a status
		// check that could not reach the host) is a quote of tool output too; found
		// live when verbatim refusals were flagged as unverified.
		if ev.Tool.Error != "" {
			outputs = append(outputs, ev.Tool.Error)
		}
	}
	flagQuote := func(qs quoteSource, flagged string) {
		labeled := flagged
		if qs.hypText != "" {
			labeled = qs.hypText + " — " + flagged
		}
		if qs.isPrimary {
			primary = append(primary, labeled)
		} else {
			secondary = append(secondary, labeled)
		}
	}
	for _, qs := range quotes {
		// Always split, then verify every resulting span independently —
		// a single-span quote (the common case) splits into exactly one
		// element unchanged, so this is not a special case. See
		// splitEvidenceQuoteParts' doc comment for why splitting on every
		// literal quote boundary, rather than matching specific connector
		// words, is the robust choice: the numeric fallback inside
		// evidenceQuoteVerified compares values only, so a real number in
		// one span would otherwise wave through arbitrary fabricated prose
		// glued next to it if the whole joined string were checked as one.
		for _, p := range splitEvidenceQuoteParts(qs.quote) {
			if !evidenceQuoteVerified(p, outputs) {
				flagQuote(qs, p)
			}
		}
	}
	return primary, secondary
}

// stripEscapedQuotes removes literal backslash-escaping some models add
// around inner double-quotes when citing text that itself contains quoted
// values — e.g. a Postgres log line naming a host in quotes, cited as
// `\"172.18.0.4\"` as if constructing a JSON string literal, which the
// underlying prose never actually needs. Real tool output never contains
// these backslashes (found live 2026-09-08: a byte-for-byte-real
// pg_hba.conf rejection message failed to verify purely because of this
// artifact) — stripping them before splitting/comparison closes that false
// positive without weakening the check against anything genuinely
// fabricated, since a fabricated value wouldn't match after stripping
// either.
func stripEscapedQuotes(s string) string {
	return strings.ReplaceAll(s, `\"`, `"`)
}

// splitEvidenceQuoteParts splits a possibly-compound EVIDENCE quote into its
// individually-quoted spans. parseDiagnosticReport only strips the outermost
// quote pair off the raw EVIDENCE: "..." line, so a model citing two or more
// separately-sourced facts leaves the inner `"` characters marking each
// fact's boundary intact in DiagnosticHypothesis.Evidence, regardless of what
// English connector phrase sits between them. Splits on every remaining
// quote character (after stripEscapedQuotes) rather than matching specific
// connector words like "and"/",": enumerating every possible connector is a
// losing, ever-growing battle — found live 2026-09-08, a single response
// used three different connectors ("followed later by", "and then", "with")
// in one quote, none of which an earlier "and"/"," -only regex recognized.
//
// Also splits on `;` and `—` (em dash) — not English connector words but
// structural punctuation a model uses to glue multiple facts into one
// quoted span without any interior `"` at all, so the `"`-only split above
// never sees a boundary. Two real false positives found live 2026-10-07 on
// the same db-pgdata-corrupted chain: a semicolon-joined
// `"status_code=0; backup_stale=false; last_backup_label=..."` (each clause
// individually present in the real tool output, but never as one contiguous
// substring), and an em-dash-joined
// `"PostgreSQL process has crashed... — server closed the connection
// unexpectedly..."` (the model's own prose summary before the dash, with the
// real verbatim log text only after it). Both are structural separators in
// the same sense `"` already is here — a closed, finite set of punctuation
// marks, not an open-ended connector vocabulary — so splitting on them keeps
// the function's own reasoning rather than contradicting it.
//
// Every non-empty trimmed segment is verified independently, including
// connector-phrase fragments — deliberately not trying to distinguish "a
// separately-cited fact" from "an embedded identifier within one citation"
// (e.g. `host "172.18.0.4"`) syntactically, since that distinction isn't
// reliably recoverable from quote positions alone. This can't manufacture a
// false positive on genuinely real content: every fragment of a real string
// is still a real substring of it, confirmed directly during the original
// design (see the git history for this function). A connector fragment that
// doesn't happen to appear in any real output is at worst reported noise,
// not a missed fabrication — real facts remain independently checked
// regardless of what glues them together. Returns a single-element slice
// unchanged when no interior quote/semicolon/em-dash remains — the common
// case of one genuine verbatim span.
//
// Also splits on the elision markers "...", "…" and " / " (slash with a space
// on both sides, so a path's own slashes never split): a model joining two
// real lines and leaving out the one between them. Found live 2026-10-16 on
// db-pgdata-corrupted, quoting Postgres's three-line startup error
// "could not find the database system / could not open file ..." and
// "...system...but could not open file ..." — every line real, flagged only
// because the joined string isn't contiguous in the log.
func splitEvidenceQuoteParts(quote string) []string {
	quote = stripEscapedQuotes(quote)
	quote = evidenceElisionReplacer.Replace(quote)
	raw := strings.FieldsFunc(quote, func(r rune) bool {
		return r == '"' || r == ';' || r == '—'
	})
	parts := make([]string, 0, len(raw))
	for _, p := range raw {
		if t := strings.TrimSpace(p); t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return []string{strings.TrimSpace(quote)}
	}
	return parts
}

// evidenceElisionReplacer turns each elision marker into ";", one of the
// boundaries splitEvidenceQuoteParts already splits on.
var evidenceElisionReplacer = strings.NewReplacer("...", ";", "…", ";", " / ", ";")

// flattenJSONEvidence renders a JSON tool result as one "path: value" line
// per leaf ("wal_continuity.status: continuous"), or "" when result isn't
// JSON. checkEvidenceProvenance checks quotes against it in addition to the
// raw result, because a model naming a nested field writes its dotted path,
// which no substring of the raw JSON contains. Found live 2026-10-16:
// "wal_continuity.status=continuous" from a real get_pgbackrest_status
// result was flagged as unverified. Array indices are left out of the path
// (a model writes "backups.label", not "backups[2].label"). Formatting only,
// as elsewhere in this check: each line carries the real value, so a wrong
// value still fails to match.
func flattenJSONEvidence(result string) string {
	trimmed := strings.TrimSpace(result)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return ""
	}
	var v any
	if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
		return ""
	}
	var b strings.Builder
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch t := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				walk(p, t[k])
			}
		case []any:
			for _, e := range t {
				walk(path, e)
			}
		default:
			if path == "" {
				return
			}
			val := ""
			switch s := t.(type) {
			case nil:
				val = "null"
			case string:
				val = s
			case float64:
				val = strconv.FormatFloat(s, 'f', -1, 64)
			default:
				val = fmt.Sprintf("%v", s)
			}
			b.WriteString(path + ": " + val + "\n")
		}
	}
	walk("", v)
	return b.String()
}

// appendEvidenceProvenance accumulates unverified evidence quotes into extra
// across hops, mirroring appendFabricationRisk's accumulate pattern. primary
// and secondary are kept in separate extra keys (see checkEvidenceProvenance's
// doc comment for why the distinction exists) so a caller can tell "backs the
// acted-on conclusion" apart from "backs a hypothesis the model itself
// rejected" without re-deriving it. Reuses appendDedupedSignal's single-value
// dedup-append (it's not signal-specific despite the name — same list-append-
// skip-duplicates logic this needs for arbitrary strings).
func appendEvidenceProvenance(extra map[string]any, primary, secondary []string) {
	for _, q := range primary {
		appendDedupedSignal(extra, "unverified_evidence", q)
	}
	for _, q := range secondary {
		appendDedupedSignal(extra, "unverified_evidence_secondary", q)
	}
}

// evidenceQuoteVerified reports whether quote traces back to real tool output —
// either as a normalized substring of one of outputs, or, when that fails,
// whether every numeric value named in quote appears among the numeric values
// in some single output. The numeric fallback exists because real evidence
// quotes in this codebase are frequently raw numeric tool output (byte counts,
// timeouts, row counts) that can be legitimately reformatted for readability
// (28633584 vs "28,633,584") without being fabricated — comma/separator
// normalization only, no unit conversion (MB vs bytes) or tolerance windows,
// since either of those would require a judgment call this check is
// deliberately not in the business of making.
//
// Commas at either end of quote are dropped first: they're the leftovers of a
// comma-joined compound quote split at its inner quotes. Found live
// 2026-10-17 on the VM's db-pgbackrest-wal-gap check: `status=\"broken\",
// detail=\"...\", consistency_reachable=false` split into ", detail=" and
// ", consistency_reachable=false", both flagged though both are real. Edge
// punctuation only, so no word or value is changed.
func evidenceQuoteVerified(quote string, outputs []string) bool {
	quote = strings.Trim(quote, ", \t\n")
	nq := normalizeEvidenceText(quote)
	if nq == "" || isEvidenceGlueOnly(quote) {
		return true
	}
	for _, out := range outputs {
		if strings.Contains(normalizeEvidenceText(out), nq) {
			return true
		}
	}
	quoteNums := extractNumbers(quote)
	if len(quoteNums) == 0 {
		return false
	}
	for _, out := range outputs {
		if allNumbersPresent(quoteNums, extractNumbers(out)) {
			return true
		}
	}
	return false
}

// evidenceSeparatorReplacer canonicalizes the punctuation a model can use
// between a field name and its value — psql's own `\x` output uses `|`
// ("active    | f"), but a model paraphrasing that into prose sometimes
// switches to `=` or `:` ("active = f", "active: f") without changing the
// field name or value at all. Found live (2026-09-08, db-replica-disconnected,
// plr_79968de5): a real, correctly-valued fact failed verification purely
// because of this separator swap. Same reasoning and same narrowness as the
// existing numeric-reformatting fallback in evidenceQuoteVerified (comma
// thousands-separators): only punctuation is normalized, never a value
// token, so a genuinely wrong value ("active = t" when the real row says
// "f") still fails to match after this replacement — nothing here can turn
// a fabricated claim into a verified one.
// Padded with spaces on both sides (not a bare "|" swap): a model can write
// the separator with no surrounding space ("active:f"), and normalizeEvidenceText's
// later whitespace-collapse only merges runs of existing spaces — it can't
// invent a space that was never there — so without padding here, "active:f"
// would canonicalize to the single token "active|f" and never match real
// output's separately-spaced "active | f".
var evidenceSeparatorReplacer = strings.NewReplacer("=", " | ", ":", " | ", "|", " | ")

// evidenceEscapeSequenceReplacer unescapes the common whitespace escape
// sequences a model can type literally in its EVIDENCE prose when citing
// text it remembers as containing a newline/tab — e.g. "...connection
// unexpectedly\n\tThis probably means..." where `\n`/`\t` are the literal
// two-character sequences (backslash + letter), not real control characters.
// The real tool output, already round-tripped through JSON storage, has
// genuine newline/tab bytes there instead — normalizeEvidenceText's
// whitespace-collapse (strings.Fields) correctly treats those as a boundary,
// but it can't do the same for a literal backslash-n, which isn't whitespace
// at all, so the two normalized strings never matched even though the quote
// was byte-for-byte real. Found live 2026-10-07 on a real check_connection
// psql error message. Same "formatting difference, not content difference"
// principle as evidenceSeparatorReplacer/stripEscapedQuotes above — applied
// to both the quote and the candidate output for the same reason those are,
// even though only the quote side is expected to ever actually contain these
// literal sequences.
var evidenceEscapeSequenceReplacer = strings.NewReplacer(`\n`, " ", `\t`, " ", `\r`, " ")

// normalizeEvidenceText lowercases, unescapes literal whitespace escape
// sequences (see evidenceEscapeSequenceReplacer), canonicalizes field/value
// separator punctuation (see evidenceSeparatorReplacer), strips literal
// double-quote characters, and collapses whitespace runs to a single space —
// deterministic, not fuzzy: closes formatting-only gaps (line breaks, double
// spaces, casing, separator choice, embedded-quote punctuation, escaped
// whitespace) between a verbatim-instructed quote and the raw tool output it
// came from, without tolerating any actual content difference.
//
// Stripping `"` (added 2026-09-08) closes a third live false positive on the
// same fault (db-replica-disconnected, plr_25737a2d): a real Postgres log
// line names a host/user in quotes — `pg_hba.conf rejects replication
// connection for host "172.18.0.4", user "postgres", no encryption` — and
// the model, citing it faithfully in every other respect, simply dropped
// the embedded quote marks rather than escaping them (the mirror-image of
// stripEscapedQuotes' case, where a model ADDS `\"` around such values).
// Removing every literal `"` from both sides before comparison makes the
// two citation styles equivalent without touching any word or number token,
// applied consistently on both the quote and the candidate output so it
// can't turn a fabricated value into a verified one — same reasoning as
// evidenceSeparatorReplacer above.
func normalizeEvidenceText(s string) string {
	s = evidenceEscapeSequenceReplacer.Replace(s)
	s = evidenceSeparatorReplacer.Replace(s)
	s = strings.ReplaceAll(s, `"`, "")
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

// evidenceQuoteGlueWords are grammatical connectives a model can use to join
// two separately-quoted facts inside one EVIDENCE value (see
// splitEvidenceQuoteParts) — e.g. `"fact one" followed later by "fact two"
// and then "fact three"`. Splitting on every literal quote boundary
// deliberately doesn't try to distinguish these from real content
// syntactically (enumerating every possible connector *phrase* for that
// purpose is the losing battle splitEvidenceQuoteParts' own doc comment
// describes), which means a pure-glue fragment like "and then" or "followed
// later by" is checked like any other span — and a raw structured log
// (Postgres FATAL/LOG lines, not narrative prose) usually doesn't happen to
// contain ordinary connective words like these anywhere, so they'd fail
// verification and get reported as noise alongside genuinely fabricated
// content. This short, bounded, purely-grammatical list — used only to treat
// such a fragment as vacuously verified, the same treatment evidenceQuoteVerified
// already gives an empty quote — closes that noise without weakening the
// check against anything with real content: a genuine fact, however short,
// is never composed entirely of these connectives. Deliberately narrow and
// known-incomplete: a connector missing from this list just means an
// occasional harmless extra fragment gets reported, never that real content
// goes unchecked.
//
// Also includes a second category, added 2026-09-08: words a model uses to
// name *where* an adjacent quoted fact came from, not to assert a new fact —
// e.g. `"active | f" and "lag_bytes | 129029872" and "(0 rows)" for
// pg_stat_replication`, where the segment `in pg_stat_replication output`
// sits between/after real quotes describing their Postgres source view.
// Found live (2026-09-08, db-replica-disconnected, plr_79968de5): this
// wasn't a connector-word gap, it was a *source-attribution* one — the
// connector list already caught "and". "in"/"from"/"on"/"of"/"the"/"output"/
// etc. are ordinary prepositions/nouns used only in that role in this
// codebase's evidence quotes, same closed-vocabulary reasoning as the
// connector list above.
var evidenceQuoteGlueWords = map[string]bool{
	"and": true, "then": true, "with": true, "or": true, "but": true,
	"followed": true, "later": true, "by": true, "next": true,
	"after": true, "before": true, "also": true, "plus": true,
	"in": true, "from": true, "on": true, "of": true, "the": true,
	"output": true, "section": true, "table": true, "view": true,
	"row": true, "rows": true, "shown": true, "showing": true,
	"return": true, "returned": true, "result": true, "results": true,
}

// evidencePgIdentifierRe matches a Postgres system-catalog object name —
// pg_stat_replication, pg_replication_slots, pg_stat_activity, and friends —
// referenced by a model to say *where* an adjacent quoted fact came from
// (see evidenceQuoteGlueWords' second doc paragraph). Deliberately a prefix
// pattern rather than an enumerated list of specific view names: "pg_" is a
// reserved namespace Postgres itself uses only for system catalog/view
// objects, so matching on the prefix stays closed and precise without
// needing to name every view this project's playbooks might ever reference.
var evidencePgIdentifierRe = regexp.MustCompile(`(?i)^pg_[a-z0-9_]+$`)

// isEvidenceGlueOnly reports whether s, split on whitespace (each word
// further stripped of leading/trailing punctuation), is made up entirely of
// evidenceQuoteGlueWords or evidencePgIdentifierRe matches — narrative glue
// or a source-naming identifier, not a fact in its own right. An
// empty/whitespace-only s counts as glue-only too (nothing to verify),
// matching evidenceQuoteVerified's existing empty-quote handling. A fragment
// containing any other word — in particular any digit-bearing token — is
// never glue-only, so a fabricated number can't be smuggled through by
// gluing it to words from this list.
func isEvidenceGlueOnly(s string) bool {
	for _, w := range strings.Fields(strings.ToLower(s)) {
		w = strings.Trim(w, ".,;:")
		if w == "" {
			continue
		}
		if evidenceQuoteGlueWords[w] {
			continue
		}
		if evidencePgIdentifierRe.MatchString(w) {
			continue
		}
		return false
	}
	return true
}

// extractNumbers pulls every numeric token out of s, stripping thousands-separator
// commas before parsing. Non-numeric text is just a separator here — this is not
// a general-purpose parser, only a way to compare the numeric content of two
// strings independent of surrounding prose or formatting.
func extractNumbers(s string) []float64 {
	var nums []float64
	var cur strings.Builder
	flush := func() {
		if cur.Len() == 0 {
			return
		}
		if v, err := strconv.ParseFloat(strings.ReplaceAll(cur.String(), ",", ""), 64); err == nil {
			nums = append(nums, v)
		}
		cur.Reset()
	}
	for _, r := range s {
		if (r >= '0' && r <= '9') || r == '.' || r == ',' {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return nums
}

// allNumbersPresent reports whether every value in quoteNums appears
// (exact match) somewhere in outNums. Empty quoteNums returns false — nothing
// to verify against should not count as verified.
func allNumbersPresent(quoteNums, outNums []float64) bool {
	if len(quoteNums) == 0 {
		return false
	}
	for _, qn := range quoteNums {
		found := false
		for _, on := range outNums {
			if qn == on {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// gateRetargetRefusal returns why a gate approval can't proceed because it
// names a different target (connection_string or namespace) than the run it
// approves, or "" when it doesn't. The run's target is the leaf hop's, the
// one being continued from, falling back to the primary run's.
func gateRetargetRefusal(cfg *infra.Config, req ProceedEscalationRequest, leaf, primary *audit.PlaybookRun) string {
	runConn, runNS := leaf.ConnectionString, leaf.Namespace
	if runConn == "" {
		runConn = primary.ConnectionString
	}
	if runNS == "" {
		runNS = primary.Namespace
	}
	if req.ConnectionString != "" && runConn != "" && !sameTarget(cfg, req.ConnectionString, runConn) {
		asked, diagnosed := redactConnString(req.ConnectionString), redactConnString(runConn)
		return fmt.Sprintf("connection_string %q is not the target this run diagnosed (%q): a gate approval can't retarget the remediation. "+
			"Omit connection_string to use the run's own, or start a new triage against %q", asked, diagnosed, asked)
	}
	if req.Namespace != "" && runNS != "" && req.Namespace != runNS {
		return fmt.Sprintf("namespace %q is not the namespace this run diagnosed (%q): a gate approval can't retarget the remediation. "+
			"Omit namespace to use the run's own, or start a new triage in %q", req.Namespace, runNS, req.Namespace)
	}
	return ""
}

// redactConnString masks the password in a connection string for an error
// message or log line: password=<value> in key=value form, or the URL form's
// via audit.RedactDSN. The run's stored connection string carries the real
// password, and a refusal must not hand it to whoever sent the approval.
func redactConnString(s string) string {
	if strings.Contains(s, "://") {
		return audit.RedactDSN(s)
	}
	fields := strings.Fields(s)
	for i, f := range fields {
		if strings.HasPrefix(f, "password=") {
			fields[i] = "password=***"
		}
	}
	return strings.Join(fields, " ")
}

// sameTarget reports whether two connection strings name the same database:
// identical, or the same host, port and dbname once each is resolved through
// the infrastructure config (config key, display name, container name,
// connection string or endpoint). Other fields (user, password, sslmode, the
// order they're written in) don't change which database it is.
func sameTarget(cfg *infra.Config, a, b string) bool {
	if a == b {
		return true
	}
	fa, fb := parseConnFields(canonicalTarget(cfg, a)), parseConnFields(canonicalTarget(cfg, b))
	if fa["host"] == "" || fb["host"] == "" {
		return false
	}
	return fa["host"] == fb["host"] && fa["port"] == fb["port"] && fa["dbname"] == fb["dbname"]
}

// canonicalTarget returns the configured connection string of the
// infrastructure entry s names, or s itself when it names none.
func canonicalTarget(cfg *infra.Config, s string) string {
	if cfg == nil {
		return s
	}
	if db, _, ok := cfg.FindDBByConnStr(s); ok {
		return db.ConnectionString
	}
	for _, db := range cfg.DBServers {
		if db.ContainerName != "" && db.ContainerName == s {
			return db.ConnectionString
		}
	}
	return s
}

// targetMatches returns true when:
//   - actual == intended (exact), or
//   - intended appears as a field value in actual (short name, e.g. intended="test-pg",
//     actual="host=test-pg dbname=postgres"), or
//   - intended is a connection string whose fields are all present with equal values
//     in actual (actual may carry additional fields such as user= or password= that
//     were added by the agent at runtime and are absent from the infra config entry).
func targetMatches(intended, actual string) bool {
	if intended == actual {
		return true
	}
	// Short-name match: intended value appears as a field value in actual.
	for _, field := range strings.Fields(actual) {
		if kv := strings.SplitN(field, "=", 2); len(kv) == 2 && kv[1] == intended {
			return true
		}
	}
	// Subset match: every key=value pair in intended must exist in actual.
	// This handles the case where the agent appends user=, password=, etc.
	// password is excluded: the audit layer masks it as "***" so comparing
	// against the plain-text value from the infra config always false-positives.
	intendedFields := parseConnFields(intended)
	delete(intendedFields, "password")
	if len(intendedFields) == 0 {
		return false // intended is a plain name, not a connection string
	}
	actualFields := parseConnFields(actual)
	delete(actualFields, "password")
	for k, v := range intendedFields {
		if actualFields[k] != v {
			return false
		}
	}
	return true
}

// parseConnFields parses a psql key=value connection string into a map.
// Fields that are not in key=value form (no "=") are ignored.
func parseConnFields(s string) map[string]string {
	m := make(map[string]string)
	for _, field := range strings.Fields(s) {
		if kv := strings.SplitN(field, "=", 2); len(kv) == 2 {
			m[kv[0]] = kv[1]
		}
	}
	return m
}

// ---- agent_approve mode: step-by-step approval loop ----

// ApproveRunResponse is returned by POST /run (agent_approve) and POST /proceed.
type ApproveRunResponse struct {
	RunID                 string        `json:"run_id"`
	Status                string        `json:"status"` // "pending_approval" | "complete" | "denied"
	Step                  *StepProposal `json:"step,omitempty"`
	ApprovalID            string        `json:"approval_id,omitempty"`
	Summary               string        `json:"summary,omitempty"`
	Warnings              []string      `json:"warnings,omitempty"`
	EffectiveApprovalMode string        `json:"effective_approval_mode,omitempty"` // resolved mode after clamping; use instead of requested mode
}

// ProceedRequest is the body for POST /api/v1/fleet/playbook-runs/{runID}/proceed.
type ProceedRequest struct {
	Resolution       string `json:"resolution"` // "approved" | "denied"
	ResolvedBy       string `json:"resolved_by,omitempty"`
	Reason           string `json:"reason,omitempty"`
	StepIndex        int    `json:"step_index"`
	ConnectionString string `json:"connection_string,omitempty"` // injected into tool args and re-planner context
	Namespace        string `json:"namespace,omitempty"`         // K8s target namespace, injected into tool args and re-planner context
}

// handlePlaybookRunApprove handles POST /run for execution_mode=agent_approve.
// It proposes the first step and returns a pending_approval response.
func (g *Gateway) handlePlaybookRunApprove(w http.ResponseWriter, r *http.Request, pb *audit.Playbook, req PlaybookRunRequest, runID string, warnings []string) {
	if g.plannerLLM == nil {
		writeError(w, http.StatusServiceUnavailable, "planner LLM not configured (required for agent_approve mode)")
		return
	}

	// Propose the first step (no history yet).
	proposal, done, summary, err := g.proposeNextStep(r.Context(), pb, req.ConnectionString, req.Namespace, req.PriorFindings, nil)
	if err != nil {
		slog.Error("handlePlaybookRunApprove: step proposal failed", "playbook", pb.SeriesID, "err", err)
		writeError(w, http.StatusInternalServerError, "step proposal failed: "+err.Error())
		return
	}

	if done {
		// Unusual: playbook declares done on first proposal (no actions
		// needed). No step ran, so a remediation changed nothing.
		outcome := audit.OutcomeNoAction
		if pb.PlaybookType != "remediation" {
			outcome = g.findingsOnlyOutcome(pb, summary, "", time.Time{})
		}
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, outcome, "", "", summary, "", "", nil, false, "")
		resp := ApproveRunResponse{RunID: runID, Status: "complete", Summary: summary, Warnings: warnings, EffectiveApprovalMode: req.ApprovalMode}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Inject connection_string/namespace into the proposed args so the agent
	// has a target. Always override — the re-planning LLM may extract a raw
	// DSN from prior findings text, or guess a wrong/default namespace,
	// rather than using the registered authoritative value.
	if req.ConnectionString != "" || req.Namespace != "" {
		if proposal.Args == nil {
			proposal.Args = map[string]any{}
		}
		if req.ConnectionString != "" {
			proposal.Args["connection_string"] = req.ConnectionString
		}
		if req.Namespace != "" {
			proposal.Args["namespace"] = req.Namespace
		}
	}

	// Persist the proposed step to auditd.
	stepRec := &audit.PlaybookRunStep{
		RunID:     runID,
		StepIndex: proposal.Index,
		Agent:     proposal.Agent,
		Tool:      proposal.Tool,
		Args:      proposal.Args,
		Reason:    proposal.Reason,
		Status:    "proposed",
	}
	if err := g.createRunStep(r.Context(), stepRec); err != nil {
		slog.Warn("handlePlaybookRunApprove: failed to persist step", "run_id", runID, "err", err)
		// Non-fatal: continue without persistence.
	}

	// Create a pending approval record.
	approvalID := g.createStepApproval(r.Context(), runID, proposal, r.Header.Get("X-User"))

	resp := ApproveRunResponse{
		RunID:                 runID,
		Status:                "pending_approval",
		Step:                  proposal,
		ApprovalID:            approvalID,
		Warnings:              warnings,
		EffectiveApprovalMode: req.ApprovalMode,
	}
	writeJSON(w, http.StatusAccepted, resp)
}

// handlePlaybookRunProceed handles POST /api/v1/fleet/playbook-runs/{runID}/proceed.
// It approves (or denies) the pending step, executes it on approval, then re-plans.
func (g *Gateway) handlePlaybookRunProceed(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "missing runID")
		return
	}

	var req ProceedRequest
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
			return
		}
	}
	if req.Resolution == "" {
		req.Resolution = "approved"
	}
	resolvedBy := req.ResolvedBy
	if resolvedBy == "" {
		resolvedBy = r.Header.Get("X-User")
	}
	if resolvedBy == "" {
		resolvedBy = "operator"
	}

	// Fetch the playbook run to get the playbook details.
	run, err := g.fetchPlaybookRun(r.Context(), runID)
	if err != nil {
		writeError(w, http.StatusNotFound, "run not found: "+err.Error())
		return
	}
	pb, err := g.fetchPlaybook(r.Context(), run.PlaybookID)
	if err != nil {
		writeError(w, http.StatusNotFound, "playbook not found: "+err.Error())
		return
	}

	// Fetch the pending step.
	pendingStep, err := g.fetchPendingStep(r.Context(), runID)
	if err != nil || pendingStep == nil {
		writeError(w, http.StatusConflict, "no pending step found for this run")
		return
	}

	// Validate step index if provided.
	if req.StepIndex != 0 && req.StepIndex != pendingStep.StepIndex {
		writeError(w, http.StatusConflict, fmt.Sprintf("step_index mismatch: expected %d, got %d", pendingStep.StepIndex, req.StepIndex))
		return
	}

	if req.Resolution == "denied" {
		g.updateRunStep(r.Context(), runID, pendingStep.StepIndex, "denied", "", "", "")
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, "abandoned", "", "", "step denied by operator", "", run.TraceID, nil, false, "")
		writeJSON(w, http.StatusOK, ApproveRunResponse{RunID: runID, Status: "denied"})
		return
	}

	// Mark step as executing.
	g.updateRunStep(r.Context(), runID, pendingStep.StepIndex, "executing", pendingStep.ApprovalID, "", "")

	// Always override connection_string/namespace with the run's authoritative
	// value. The stored step args may carry a raw DSN the re-planning LLM
	// extracted from prior findings text, or a guessed/default namespace;
	// force the registered authoritative values instead.
	args := pendingStep.Args
	if args == nil {
		args = map[string]any{}
	}
	if run.ConnectionString != "" {
		args["connection_string"] = run.ConnectionString
	}
	if run.Namespace != "" {
		args["namespace"] = run.Namespace
	}

	// Prefer the run's stored trace_id (set at run-start for agent_approve runs)
	// so all step events share one trace and are discoverable via /events.
	// Fall back to the request header, then generate a fresh sa_* prefix.
	traceID := run.TraceID
	if traceID == "" {
		traceID = r.Header.Get("X-Trace-ID")
	}
	if traceID == "" {
		traceID = audit.NewTraceIDWithPrefix("sa_")
	}
	result, toolErr := g.callToolForStep(r.Context(), r, traceID, "remediation", pendingStep.Agent, pendingStep.Tool, args)

	var stepStatus, stepErrStr string
	if toolErr != nil {
		stepStatus = "failed"
		stepErrStr = toolErr.Error()
		result = ""
		slog.Error("handlePlaybookRunProceed: tool execution failed",
			"run_id", runID, "tool", pendingStep.Tool, "err", toolErr)
	} else {
		stepStatus = "succeeded"
	}
	g.updateRunStep(r.Context(), runID, pendingStep.StepIndex, stepStatus, pendingStep.ApprovalID, result, stepErrStr)

	if toolErr != nil {
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, "abandoned", "", "", "tool execution failed: "+stepErrStr, "", run.TraceID, nil, false, "")
		writeError(w, http.StatusUnprocessableEntity, "tool execution failed: "+stepErrStr)
		return
	}

	// Fetch full history for re-planning.
	history, err := g.fetchRunSteps(r.Context(), runID)
	if err != nil {
		slog.Warn("handlePlaybookRunProceed: failed to fetch step history", "run_id", runID, "err", err)
		history = nil
	}

	// Determine connection string for the re-planner: prefer the one in the
	// proceed request, then fall back to extracting it from the executed step args.
	connStr := req.ConnectionString
	if connStr == "" {
		if cs, ok := args["connection_string"].(string); ok {
			connStr = cs
		}
	}
	// Last resort: scan history for any step that has connection_string in args.
	if connStr == "" {
		for _, hs := range history {
			if cs, ok := hs.Args["connection_string"].(string); ok && cs != "" {
				connStr = cs
				break
			}
		}
	}

	// Re-thread prior findings on every re-planning call so the planner retains
	// triage context beyond the first step.
	priorFindings := ""
	if run.PriorRunID != "" {
		if prior, err := g.fetchPlaybookRun(r.Context(), run.PriorRunID); err == nil {
			priorFindings = prior.FindingsSummary
		}
	}

	nextProposal, done, summary, err := g.proposeNextStep(r.Context(), pb, connStr, run.Namespace, priorFindings, history)
	if err != nil {
		slog.Error("handlePlaybookRunProceed: re-planning failed", "run_id", runID, "err", err)
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, "abandoned", "", "", "re-planning failed: "+err.Error(), "", run.TraceID, nil, false, "")
		writeError(w, http.StatusUnprocessableEntity, fmt.Sprintf("re-planning failed after step %d: %v", pendingStep.StepIndex, err))
		return
	}

	if done {
		// The steps ran through the gateway under traceID: resolved only if
		// one of them changed something (see findingsOnlyOutcome).
		outcome := g.findingsOnlyOutcome(pb, summary, traceID, run.StartedAt)
		go g.recordPlaybookRunComplete(context.WithoutCancel(r.Context()), runID, outcome, "", "", summary, "", run.TraceID, nil, false, "")
		writeJSON(w, http.StatusOK, ApproveRunResponse{RunID: runID, Status: "complete", Summary: summary})
		return
	}

	// Inject connection_string/namespace into next proposal's args if we know
	// them. Always override — the re-planning LLM may extract a raw DSN from
	// prior findings text, or a guessed/default namespace, rather than using
	// the registered authoritative values.
	if connStr != "" || run.Namespace != "" {
		if nextProposal.Args == nil {
			nextProposal.Args = map[string]any{}
		}
		if connStr != "" {
			nextProposal.Args["connection_string"] = connStr
		}
		if run.Namespace != "" {
			nextProposal.Args["namespace"] = run.Namespace
		}
	}

	// Persist next proposed step.
	nextRec := &audit.PlaybookRunStep{
		RunID:     runID,
		StepIndex: nextProposal.Index,
		Agent:     nextProposal.Agent,
		Tool:      nextProposal.Tool,
		Args:      nextProposal.Args,
		Reason:    nextProposal.Reason,
		Status:    "proposed",
	}
	if err := g.createRunStep(r.Context(), nextRec); err != nil {
		slog.Warn("handlePlaybookRunProceed: failed to persist next step", "run_id", runID, "err", err)
	}

	approvalID := g.createStepApproval(r.Context(), runID, nextProposal, resolvedBy)
	writeJSON(w, http.StatusOK, ApproveRunResponse{
		RunID:      runID,
		Status:     "pending_approval",
		Step:       nextProposal,
		ApprovalID: approvalID,
	})
}

// ---- auditd helpers for step store ----

func (g *Gateway) createRunStep(ctx context.Context, step *audit.PlaybookRunStep) error {
	if g.auditURL == "" {
		return nil
	}
	body, err := json.Marshal(step)
	if err != nil {
		return err
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + step.RunID + "/steps"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("auditd returned %d creating step", resp.StatusCode)
	}
	return nil
}

func (g *Gateway) updateRunStep(ctx context.Context, runID string, stepIndex int, status, approvalID, result, stepErr string) {
	if g.auditURL == "" {
		return
	}
	body, _ := json.Marshal(map[string]any{
		"status":      status,
		"approval_id": approvalID,
		"result":      result,
		"error":       stepErr,
	})
	url := fmt.Sprintf("%s/v1/fleet/playbook-runs/%s/steps/%d",
		strings.TrimSuffix(g.auditURL, "/"), runID, stepIndex)
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		slog.Warn("updateRunStep: build request failed", "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("updateRunStep: request failed", "err", err)
		return
	}
	resp.Body.Close()
}

func (g *Gateway) fetchPendingStep(ctx context.Context, runID string) (*audit.PlaybookRunStep, error) {
	if g.auditURL == "" {
		return nil, fmt.Errorf("auditd not configured")
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/pending-step"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var step audit.PlaybookRunStep
	if err := json.NewDecoder(resp.Body).Decode(&step); err != nil {
		return nil, err
	}
	return &step, nil
}

func (g *Gateway) fetchRunSteps(ctx context.Context, runID string) ([]*audit.PlaybookRunStep, error) {
	if g.auditURL == "" {
		return nil, nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/steps"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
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
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var result struct {
		Steps []*audit.PlaybookRunStep `json:"steps"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, err
	}
	return result.Steps, nil
}

// createStepApproval creates a StoredApproval record in auditd for the given step
// and returns the approval_id (or empty string on failure).
func (g *Gateway) createStepApproval(ctx context.Context, runID string, proposal *StepProposal, requestedBy string) string {
	if g.auditURL == "" {
		return ""
	}
	if requestedBy == "" {
		requestedBy = "gateway"
	}
	approval := audit.StoredApproval{
		ActionClass: "destructive",
		ToolName:    proposal.Tool,
		AgentName:   proposal.Agent,
		RequestedBy: requestedBy,
		Status:      "pending",
		TraceID:     runID,
		RequestContext: map[string]any{
			"run_id":       runID,
			"step_index":   proposal.Index,
			"args":         proposal.Args,
			"reason":       proposal.Reason,
			"action_class": proposal.ActionClass,
		},
	}
	body, err := json.Marshal(approval)
	if err != nil {
		return ""
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/approvals"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ""
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("createStepApproval: request failed", "run_id", runID, "err", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return ""
	}
	var stored audit.StoredApproval
	if err := json.NewDecoder(resp.Body).Decode(&stored); err != nil {
		return ""
	}

	// Update the step record with the approval_id.
	go g.updateRunStep(context.WithoutCancel(ctx), runID, proposal.Index, "proposed", stored.ApprovalID, "", "")
	return stored.ApprovalID
}
