package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
)

// ToolAuditor wraps tool executions with audit logging.
type ToolAuditor struct {
	auditor    Auditor
	agentName  string
	sessionID  string
	traceID    string             // Static trace ID (fallback)
	traceStore *CurrentTraceStore // Dynamic trace ID from incoming requests
}

// NewToolAuditor creates a new tool auditor for an agent.
// If auditor is nil, auditing is disabled (no-op).
func NewToolAuditor(auditor Auditor, agentName, sessionID, traceID string) *ToolAuditor {
	return &ToolAuditor{
		auditor:   auditor,
		agentName: agentName,
		sessionID: sessionID,
		traceID:   traceID,
	}
}

// NewToolAuditorWithTraceStore creates a tool auditor that gets trace_id dynamically.
// The traceStore is populated by TraceMiddleware from incoming A2A requests.
func NewToolAuditorWithTraceStore(auditor Auditor, agentName, sessionID string, traceStore *CurrentTraceStore) *ToolAuditor {
	return &ToolAuditor{
		auditor:    auditor,
		agentName:  agentName,
		sessionID:  sessionID,
		traceStore: traceStore,
	}
}

// getTraceID returns the current trace ID, preferring the dynamic store.
func (ta *ToolAuditor) getTraceID() string {
	if ta.traceStore != nil {
		if traceID := ta.traceStore.Get(); traceID != "" {
			return traceID
		}
	}
	return ta.traceID
}

// ToolCall represents a tool invocation to be audited.
type ToolCall struct {
	Name       string
	Parameters map[string]any
	RawCommand string // e.g., the actual SQL query or kubectl command
	// PreState is the resource state captured immediately before a mutation.
	// Agents populate this for reversible operations to enable rollback.
	// Must be valid JSON (or nil). Stored verbatim in the audit event.
	PreState json.RawMessage
}

// ToolResult represents the result of a tool invocation.
type ToolResult struct {
	Output string
	Error  string
}

// RecordToolCall records a tool execution event.
// Call this after the tool has executed with its result.
func (ta *ToolAuditor) RecordToolCall(ctx context.Context, call ToolCall, result ToolResult, duration time.Duration) {
	if ta.auditor == nil {
		return
	}

	// Classify the action based on tool name
	actionClass := ClassifyTool(call.Name)
	traceID := ta.getTraceID()

	var origin string
	if tc := TraceContextFromContext(ctx); tc != nil {
		origin = tc.Origin
	}

	event := &Event{
		EventID:     "tool_" + uuid.New().String()[:8],
		Timestamp:   time.Now().UTC(),
		EventType:   EventTypeToolExecution,
		TraceID:     traceID,
		Origin:      origin,
		ActionClass: actionClass,
		Session: Session{
			ID: ta.sessionID,
		},
		Input: Input{
			UserQuery: call.RawCommand, // Store the actual command as the "query"
		},
		Tool: &ToolExecution{
			Name:       call.Name,
			Parameters: call.Parameters,
			RawCommand: call.RawCommand,
			Result:     truncateString(result.Output, toolResultMaxLen),
			Error:      result.Error,
			Duration:   MillisecondsFromDuration(duration),
			Agent:      ta.agentName, // Track which agent executed this tool
			PreState:   call.PreState,
		},
		// No Decision for tool executions - they're not LLM decisions
		Outcome: &Outcome{
			Status:   outcomeStatus(result.Error),
			Duration: MillisecondsFromDuration(duration),
		},
	}

	if result.Error != "" {
		event.Outcome.ErrorMessage = result.Error
	}

	// Attach auto-approval record when the chain was pre-authorised via approval_mode=auto or force.
	if tc := TraceContextFromContext(ctx); tc != nil && (tc.ApprovalMode == "auto" || tc.ApprovalMode == "force") {
		if actionClass == ActionWrite || actionClass == ActionDestructive {
			now := time.Now().UTC()
			event.Approval = &Approval{
				Required:    true,
				Status:      ApprovalAutoApproved,
				RequestedBy: tc.Principal.EffectiveID(),
				ApprovedBy:  "approval_mode:auto",
				ApprovedAt:  now,
				RequestedAt: now,
				PolicyName:  "approval_mode:auto",
			}
		}
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record tool audit event", "tool", call.Name, "err", err)
	}
}

// RecordToolCallRejected records a tool call that failed in the agent framework
// (argument validation or conversion, a panic) and so may never have reached the
// tool's own code, which is where RecordToolCall is called from. Without it the
// audit trail shows only the model's retry, never the call that failed or the
// error text it was shown (scenario A attempt 3: a rejected exclude_applications
// call left no trace, only the retry without it).
//
// The event is a tool_execution with ActionClass read and outcome "rejected": the
// call did nothing, so it must not trip the auditor's unauthorized-destructive
// check for a destructive tool name, nor count as an "error" outcome that would
// flip the journey's status when the model recovers with a corrected call.
// Parameters must already be redacted by the caller.
func (ta *ToolAuditor) RecordToolCallRejected(ctx context.Context, toolName string, params map[string]any, errMsg string) {
	if ta.auditor == nil {
		return
	}

	var origin string
	if tc := TraceContextFromContext(ctx); tc != nil {
		origin = tc.Origin
	}

	event := &Event{
		EventID:     "tool_" + uuid.New().String()[:8],
		Timestamp:   time.Now().UTC(),
		EventType:   EventTypeToolExecution,
		TraceID:     ta.getTraceID(),
		Origin:      origin,
		ActionClass: ActionRead,
		Session:     Session{ID: ta.sessionID},
		Input:       Input{UserQuery: "tool call rejected by the agent framework: " + toolName},
		Tool: &ToolExecution{
			Name:       toolName,
			Parameters: params,
			RawCommand: "tool call rejected by the agent framework before or during execution",
			Error:      truncateString(errMsg, toolResultMaxLen),
			Agent:      ta.agentName,
		},
		Outcome: &Outcome{Status: "rejected", ErrorMessage: truncateString(errMsg, toolResultMaxLen)},
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record rejected tool call event", "tool", toolName, "err", err)
	}
}

// RecordPolicyDecision records a policy evaluation result to the audit trail.
// Call this from PolicyEnforcer after every Evaluate(), before returning to the caller.
func (ta *ToolAuditor) RecordPolicyDecision(ctx context.Context, pd PolicyDecision) {
	if ta.auditor == nil {
		return
	}

	event := &Event{
		EventID:        "pol_" + uuid.New().String()[:8],
		Timestamp:      time.Now().UTC(),
		EventType:      EventTypePolicyDecision,
		TraceID:        ta.getTraceID(),
		ActionClass:    ActionClass(pd.Action),
		Session:        Session{ID: ta.sessionID},
		PolicyDecision: &pd,
	}

	// When the action was pre-authorised via approval_mode=auto, attach an
	// auto-approval record so the auditor's destructive-action check passes.
	if pd.AutoApproved {
		var principal string
		if tc := TraceContextFromContext(ctx); tc != nil {
			principal = tc.Principal.EffectiveID()
		}
		now := time.Now().UTC()
		event.Approval = &Approval{
			Required:    true,
			Status:      ApprovalAutoApproved,
			RequestedBy: principal,
			ApprovedBy:  "approval_mode:auto",
			ApprovedAt:  now,
			RequestedAt: now,
			PolicyName:  "approval_mode:auto",
		}
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record policy decision event", "err", err)
	}
}

// RecordToolInvoked emits an unconditional tool_invoked event at the very start
// of every tool dispatch, before any policy evaluation. This enables gap analysis:
// comparing tool_invoked events against policy_decision events reveals tool calls
// that bypassed policy entirely (no corresponding policy_decision event).
// toolName is best-effort — empty when the caller never set it via
// agentutil.WithToolName (see PolicyDecision.ToolName's own doc comment).
func (ta *ToolAuditor) RecordToolInvoked(ctx context.Context, resourceType, resourceName, action, toolName string, tags []string) {
	if ta.auditor == nil {
		return
	}

	var invOrigin string
	if tc := TraceContextFromContext(ctx); tc != nil {
		invOrigin = tc.Origin
	}

	event := &Event{
		EventID:     "inv_" + uuid.New().String()[:8],
		Timestamp:   time.Now().UTC(),
		EventType:   EventTypeToolInvoked,
		TraceID:     ta.getTraceID(),
		Origin:      invOrigin,
		ActionClass: ActionClass(action),
		Session:     Session{ID: ta.sessionID},
		PolicyDecision: &PolicyDecision{
			ToolName:     toolName,
			ResourceType: resourceType,
			ResourceName: resourceName,
			Action:       action,
			Tags:         tags,
		},
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record tool invoked event", "resource", resourceName, "err", err)
	}
}

// RecordToolRetry records a single re-check attempt from a post-mutation
// verification recovery loop (e.g. WaitUntilResolved). Call via the
// afterAttempt callback passed to retryutil.WaitUntilResolved.
//
// outcome_status is "retrying" when the check did not yet resolve, or
// "resolved" when it did. It is never "error" so it cannot flip a journey's
// outcome status from "success" to failure.
func (ta *ToolAuditor) RecordToolRetry(ctx context.Context, toolName string, attempt int, resolved bool) {
	if ta.auditor == nil {
		return
	}

	status := "retrying"
	if resolved {
		status = "resolved"
	}
	event := &Event{
		EventID:     "rty_" + uuid.New().String()[:8],
		Timestamp:   time.Now().UTC(),
		EventType:   EventTypeToolRetry,
		TraceID:     ta.getTraceID(),
		ActionClass: ActionRead, // re-checks are read-only
		Session:     Session{ID: ta.sessionID},
		Tool:        &ToolExecution{Name: toolName, Agent: ta.agentName},
		Input:       Input{UserQuery: fmt.Sprintf("retry check %d for %s", attempt, toolName)},
		Outcome:     &Outcome{Status: status},
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record tool retry event", "tool", toolName, "attempt", attempt, "err", err)
	}
}

// RecordToolVerification records the final outcome of a post-mutation verification
// loop. It is a no-op when verifyStatus is "ok" or empty (the parent
// tool_execution event already carries "success" in that case).
//
// verifyStatus values from WaitUntilResolved ("warning", "failed",
// "escalation_required") are mapped to the canonical journey outcome
// vocabulary before being stored.
func (ta *ToolAuditor) RecordToolVerification(ctx context.Context, toolName, verifyStatus string) {
	if ta.auditor == nil {
		return
	}

	outcomeStatus := verifyStatus
	switch verifyStatus {
	case "ok", "":
		outcomeStatus = "verified_ok"
	case "warning":
		outcomeStatus = "verified_warning"
	case "failed":
		outcomeStatus = "verified_failed"
	case "escalation_required":
		// already canonical
	}

	event := &Event{
		EventID:   "vfy_" + uuid.New().String()[:8],
		Timestamp: time.Now().UTC(),
		EventType: EventTypeVerificationOutcome,
		TraceID:   ta.getTraceID(),
		Session:   Session{ID: ta.sessionID},
		Tool:      &ToolExecution{Name: toolName, Agent: ta.agentName},
		Input:     Input{UserQuery: fmt.Sprintf("verification outcome for %s", toolName)},
		Outcome:   &Outcome{Status: outcomeStatus},
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record tool verification event", "tool", toolName, "err", err)
	}
}

// RecordAgentReasoning records the LLM's deliberation text that preceded a tool decision.
// Call from an AfterModelCallback whenever the model emits both text and function calls.
// No-op when auditor is nil or reasoning is empty.
func (ta *ToolAuditor) RecordAgentReasoning(ctx context.Context, reasoning string, toolCalls []string) {
	if ta.auditor == nil || reasoning == "" {
		return
	}

	event := &Event{
		EventID:   "rsn_" + uuid.New().String()[:8],
		Timestamp: time.Now().UTC(),
		EventType: EventTypeAgentReasoning,
		TraceID:   ta.getTraceID(),
		Session:   Session{ID: ta.sessionID},
		AgentReasoning: &AgentReasoning{
			Reasoning: reasoning,
			ToolCalls: toolCalls,
		},
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record agent reasoning event", "err", err)
	}
}

// RecordObjectiveEvidence records a deterministic, code-derived distress
// signal extracted from a tool's raw structured result. Call this from the
// agent's tool implementation immediately after building the tool's return
// value, before it is formatted as text for the LLM — the whole point is to
// capture the signal from the untruncated, structured result, independent of
// what the model later says about it. See EventTypeObjectiveEvidence.
func (ta *ToolAuditor) RecordObjectiveEvidence(ctx context.Context, ev ObjectiveEvidence) {
	if ta.auditor == nil || ev.Signal == "" {
		return
	}
	if ev.Agent == "" {
		ev.Agent = ta.agentName
	}

	event := &Event{
		EventID:           "oev_" + uuid.New().String()[:8],
		Timestamp:         time.Now().UTC(),
		EventType:         EventTypeObjectiveEvidence,
		TraceID:           ta.getTraceID(),
		Session:           Session{ID: ta.sessionID},
		ObjectiveEvidence: &ev,
	}

	if err := ta.auditor.Record(ctx, event); err != nil {
		slog.Warn("failed to record objective evidence event", "tool", ev.Tool, "signal", ev.Signal, "err", err)
	}
}

func outcomeStatus(errMsg string) string {
	if errMsg != "" {
		return "error"
	}
	return "success"
}
