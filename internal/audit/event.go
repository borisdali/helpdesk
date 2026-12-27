// Package audit provides structured audit logging for agent delegation decisions.
package audit

import (
	"encoding/json"
	"time"

	"helpdesk/internal/identity"
)

// Milliseconds is a duration expressed in milliseconds, for JSON fields
// named duration_ms. A plain time.Duration there would be wrong: Go's
// default JSON encoding of time.Duration is its raw nanosecond count, which
// silently mislabels a "_ms" field name. Found live (2026-10-10) via a real
// /v1/events response showing duration_ms=1032796958 for a call that took
// about one second — 1,032,796,958 ns, off by exactly 1e6 from what the
// field name promised. Construct via MillisecondsFromDuration; convert back
// with .Duration() wherever real time.Duration arithmetic is needed.
type Milliseconds int64

// MillisecondsFromDuration converts a time.Duration to its millisecond count
// for storage in a Milliseconds field.
func MillisecondsFromDuration(d time.Duration) Milliseconds {
	return Milliseconds(d.Milliseconds())
}

// Duration converts back to a time.Duration for arithmetic/formatting.
func (m Milliseconds) Duration() time.Duration {
	return time.Duration(m) * time.Millisecond
}

// EventType identifies the type of audit event.
type EventType string

const (
	EventTypeDelegation          EventType = "delegation_decision"
	EventTypeOutcome             EventType = "delegation_outcome"
	EventTypeGatewayRequest      EventType = "gateway_request"
	EventTypeToolExecution       EventType = "tool_execution"
	EventTypePolicyDecision      EventType = "policy_decision"
	EventTypeAgentReasoning      EventType = "agent_reasoning"
	EventTypeGovernanceViolation EventType = "governance_violation"
	// EventTypeToolInvoked is emitted unconditionally at the start of every
	// tool dispatch, before any policy check. Comparing tool_invoked events
	// against policy_decision events reveals tool calls that bypassed policy.
	EventTypeToolInvoked EventType = "tool_invoked"
	// EventTypeToolRetry is emitted for each re-check attempt made by
	// post-mutation verification recovery loops (e.g. waiting for a pod to
	// finish terminating). Each attempt emits one event with outcome_status
	// "retrying" or "resolved". These events are intentionally NOT "error"
	// so they never flip a journey's outcome status to failure.
	EventTypeToolRetry EventType = "tool_retry"
	// EventTypeVerificationOutcome is emitted once after the full
	// post-mutation verification loop completes with a non-OK status.
	// It carries the final VerifyStatus as outcome_status using the
	// canonical vocabulary: "verified_warning", "verified_failed", or
	// "escalation_required". It is NOT emitted when verification passes
	// cleanly (VerifyStatus "ok" or ""), since the parent tool_execution
	// event already records "success" in that case.
	// These events do NOT contribute to tools_used or event_count in
	// journey aggregation — they are internal plumbing, not user-visible steps.
	EventTypeVerificationOutcome EventType = "verification_outcome"
	// EventTypeDelegationVerification is emitted by DelegateTool after every
	// sub-agent call. It records which tools the sub-agent actually executed
	// (from the audit trail), independent of the agent's text response.
	// When Mismatch is true — either a destructive or write delegation produced no
	// confirmed tool execution of that class or stronger, OR (regardless of action
	// class, including read) the model's own reasoning named a tool call that never
	// produced a matching tool_execution event and no policy denial explains the
	// absence — the journey outcome is set to "unverified_claim". The ActionClass
	// field distinguishes write mismatches from destructive mismatches without
	// joining to the delegation event; NarratedNotConfirmed distinguishes the
	// narration-based mismatch from the write/destructive-absence one.
	// When TargetDrift is non-empty — a tool call in this hop used a different
	// connection_string than the playbook run was invoked with — the journey
	// outcome is set to "target_drift_detected" instead (see checkTargetScope in
	// cmd/gateway/playbooks.go); this is independent of Mismatch and may appear on
	// its own event for the same hop.
	// Like verification_outcome, these events do NOT contribute to tools_used
	// or event_count in journey aggregation.
	EventTypeDelegationVerification EventType = "delegation_verification"
	// EventTypeNoDelegationTurn is emitted by NoDelegationCallback whenever the
	// orchestrator LLM produced a text-only response in an invocation where
	// delegate_to_agent was never called. This is the real-time signal for
	// LLM fabrication: the model answered a request without actually delegating.
	// Attempt records which correction injection attempt this is (1-based);
	// Final=true means max retries were exhausted and the suppressed response
	// was returned to the user.
	EventTypeNoDelegationTurn EventType = "no_delegation_turn"
	// EventTypeGateAcknowledged is emitted when an operator approves or denies a
	// pending_gate — the informed gate at the triage→remediation phase boundary.
	// It records who acted, the resolution, the chosen approval mode, and any
	// confidence warning that was surfaced.
	EventTypeGateAcknowledged EventType = "gate_acknowledged"

	// EventTypeRollbackInitiated is emitted when an operator requests rollback
	// of a prior mutation. It carries the RollbackPlan and triggers the approval
	// workflow when required.
	EventTypeRollbackInitiated EventType = "rollback_initiated"
	// EventTypeRollbackExecuted is emitted when the compensating operation
	// completes (success or failure). Carries the rollback_trace_id and outcome.
	EventTypeRollbackExecuted EventType = "rollback_executed"
	// EventTypeRollbackVerified is emitted after the post-rollback verification
	// loop confirms the resource returned to the expected pre-mutation state.
	EventTypeRollbackVerified EventType = "rollback_verified"
	// EventTypeObjectiveEvidence is emitted by an agent immediately after a tool
	// call, when the tool's raw structured result (not the LLM's narrative text)
	// contains a deterministic, code-derived distress signal — e.g. a Kubernetes
	// pod's real restart count or OOMKilled state, read directly off the
	// client-go object before it is ever summarized for the LLM or truncated for
	// the audit trail. Unlike DiagnosticHypothesis.Confidence (self-reported by
	// the model), this is independently verifiable: the same tool output would
	// produce the same signal regardless of what the model concludes from it.
	// Used by objectiveEvidenceForceGate (cmd/gateway/playbooks.go) to force a
	// human-reviewed gate even when the model's own ESCALATE_TO/confidence would
	// otherwise let a hop close out silently.
	EventTypeObjectiveEvidence EventType = "objective_evidence"
)

// RequestCategory classifies the type of user request.
type RequestCategory string

const (
	CategoryDatabase   RequestCategory = "database"
	CategoryKubernetes RequestCategory = "kubernetes"
	CategoryIncident   RequestCategory = "incident"
	CategoryResearch   RequestCategory = "research"
	CategoryFleet      RequestCategory = "fleet"
	CategorySysadmin   RequestCategory = "sysadmin"
	CategoryUnknown    RequestCategory = "unknown"
)

// Alternative represents an agent that was considered but not chosen.
type Alternative struct {
	Agent           string `json:"agent"`
	RejectedBecause string `json:"rejected_because"`
}

// Decision captures the routing decision made by the orchestrator.
type Decision struct {
	Agent                  string          `json:"agent"`
	RequestCategory        RequestCategory `json:"request_category"`
	Confidence             float64         `json:"confidence"`
	UserIntent             string          `json:"user_intent"`
	ReasoningChain         []string        `json:"reasoning_chain"`
	AlternativesConsidered []Alternative   `json:"alternatives_considered"`
	// PlaybookSeriesID is set when the router auto-selected an existing
	// triage playbook for this query instead of proxying directly to the agent.
	PlaybookSeriesID string `json:"playbook_series_id,omitempty"`
}

// Session identifies the user session context.
type Session struct {
	ID              string    `json:"id"`
	UserID          string    `json:"user_id,omitempty"`
	AgentName       string    `json:"agent_name,omitempty"` // name of the agent that owns this session (e.g. "helpdesk_orchestrator")
	StartedAt       time.Time `json:"started_at"`
	DelegationCount int       `json:"delegation_count"`
}

// Input captures the user's request and context.
type Input struct {
	UserQuery             string   `json:"user_query"`
	InfrastructureContext []string `json:"infrastructure_context,omitempty"`
}

// Output captures the agent's response.
type Output struct {
	Response string `json:"response,omitempty"`
}

// ToolExecution captures details of a tool invocation.
type ToolExecution struct {
	// Name is the tool that was called (e.g., "check_connection", "get_pods").
	Name string `json:"name"`

	// Agent is the agent that executed this tool (for tool_execution events).
	Agent string `json:"agent,omitempty"`

	// Parameters are the arguments passed to the tool.
	Parameters map[string]any `json:"parameters,omitempty"`

	// RawCommand is the actual command executed (e.g., SQL query, kubectl command).
	// This is filled in by the agent when available.
	RawCommand string `json:"raw_command,omitempty"`

	// Result is a summary of the tool's output.
	Result string `json:"result,omitempty"`

	// Error contains any error message if the tool failed.
	Error string `json:"error,omitempty"`

	// Duration is how long the tool execution took, in milliseconds.
	Duration Milliseconds `json:"duration_ms,omitempty"`

	// PreState captures the resource state immediately before a mutation.
	// Only populated for reversible operations (scale_deployment, future DML tools).
	// Stored as raw JSON so the shape varies by tool without coupling audit to agent packages.
	PreState json.RawMessage `json:"pre_state,omitempty"`
}

// Outcome captures the result of a delegation (filled in after completion).
type Outcome struct {
	Status       string       `json:"status"` // success, error, timeout
	ErrorMessage string       `json:"error_message,omitempty"`
	Duration     Milliseconds `json:"duration_ms"`
}

// PolicyDecision captures the outcome of a policy evaluation.
// Emitted by PolicyEnforcer before every tool execution, regardless of outcome.
type PolicyDecision struct {
	// ToolName is the specific tool being invoked/checked (e.g. "get_pods",
	// "terminate_idle_connections") — populated by PolicyEnforcer.CheckTool/
	// CheckResult from agentutil.WithToolName's context value (already
	// threaded there for policy *matching*; this field is what makes that
	// same value queryable in the audit_events.tool_name column for
	// tool_invoked/policy_decision events too, not just tool_execution).
	// Empty when the caller never set it — see agentutil.toolNameFromContext.
	ToolName      string   `json:"tool_name,omitempty"`
	ResourceType  string   `json:"resource_type"`            // "database", "kubernetes"
	ResourceName  string   `json:"resource_name"`            // db name, namespace, etc.
	Action        string   `json:"action"`                   // "read", "write", "destructive"
	Tags          []string `json:"tags,omitempty"`           // resource tags used for matching
	Effect        string   `json:"effect"`                   // "allow", "deny", "require_approval"
	PolicyName    string   `json:"policy_name"`              // which policy matched
	RuleIndex     int      `json:"rule_index,omitempty"`     // index of the matched rule within the policy
	Message       string   `json:"message,omitempty"`        // denial or approval message from the policy rule
	Note          string   `json:"note,omitempty"`           // diagnostic context (e.g. why tags are missing)
	DryRun        bool     `json:"dry_run,omitempty"`        // true when policy is in dry-run mode
	PostExecution bool     `json:"post_execution,omitempty"` // true for post-execution blast-radius checks

	// Explainability fields — populated by agentutil.PolicyEnforcer when using engine.Explain().
	// Trace is the JSON-serialised policy.DecisionTrace (stored as raw JSON to avoid import cycles).
	Trace       json.RawMessage `json:"trace,omitempty"`       // full evaluation trace
	Explanation string          `json:"explanation,omitempty"` // human-readable explanation

	// Identity fields — who made the request.
	UserID     string   `json:"user_id,omitempty"`
	Roles      []string `json:"roles,omitempty"`
	Service    string   `json:"service,omitempty"`
	AuthMethod string   `json:"auth_method,omitempty"`

	// AutoApproved is true when the action was pre-authorised by approval_mode=auto
	// forwarded from the gateway. The audit event will carry an auto_approved record.
	AutoApproved bool `json:"auto_approved,omitempty"`

	// Purpose fields — why the request was made.
	Purpose     string `json:"purpose,omitempty"`
	PurposeNote string `json:"purpose_note,omitempty"`

	// Sensitivity — data sensitivity classes of the resource accessed.
	Sensitivity []string `json:"sensitivity,omitempty"`
}

// DiagnosticHypothesis is one ranked candidate root-cause produced by an
// investigative agent. Agents that support the structured output format emit
// one hypothesis per HYPOTHESIS_N: line in their response.
type DiagnosticHypothesis struct {
	// Rank is 1-based, ordered by descending confidence.
	Rank int `json:"rank"`
	// Text is the hypothesis statement.
	Text string `json:"text"`
	// Confidence is the agent's self-reported confidence, 0.0–1.0.
	Confidence float64 `json:"confidence"`
	// Evidence is a verbatim short quote from a tool output that supports this hypothesis.
	Evidence string `json:"evidence,omitempty"`
	// RejectedReason explains why this hypothesis was not chosen as the root cause.
	// Empty on the primary (IsPrimary=true) hypothesis.
	RejectedReason string `json:"rejected_reason,omitempty"`
	// IsPrimary is true on the hypothesis selected as the root cause.
	IsPrimary bool `json:"is_primary"`
}

// DiagnosticReport is the structured output of an investigative agent run.
// It is populated when the agent emits HYPOTHESIS_N: lines in its response.
type DiagnosticReport struct {
	Hypotheses  []DiagnosticHypothesis `json:"hypotheses"`
	RootCause   string                 `json:"root_cause,omitempty"`
	ActionTaken string                 `json:"action_taken,omitempty"`
}

// AgentReasoning captures the LLM's text deliberation immediately before
// it issues one or more tool calls. This fills the gap between policy
// decision events (which rule matched) and tool execution events (what ran):
// it records *why* the agent decided to call a specific tool.
type AgentReasoning struct {
	// Reasoning is the model's text output that preceded the tool call(s).
	Reasoning string `json:"reasoning"`
	// ToolCalls lists the names of the tools the model decided to invoke.
	ToolCalls []string `json:"tool_calls"`
}

// DelegationVerification records the audit-trail evidence for a single delegation.
// It is emitted by DelegateTool after every sub-agent call, regardless of outcome.
type DelegationVerification struct {
	// DelegationEventID is the evt_ ID of the corresponding delegation_decision event.
	DelegationEventID string `json:"delegation_event_id"`
	// Agent is the sub-agent that was called.
	Agent string `json:"agent"`
	// ActionClass is the class of the delegation (read, write, destructive).
	// Stored here so consumers can distinguish write vs destructive mismatches
	// without joining back to the delegation_decision event.
	ActionClass ActionClass `json:"action_class"`
	// ToolsConfirmed lists every tool name confirmed in the audit trail for this delegation.
	ToolsConfirmed []string `json:"tools_confirmed"`
	// WriteConfirmed is the subset of ToolsConfirmed whose ActionClass is Write.
	WriteConfirmed []string `json:"write_confirmed"`
	// DestructiveConfirmed is the subset of ToolsConfirmed whose ActionClass is Destructive.
	DestructiveConfirmed []string `json:"destructive_confirmed"`
	// Mismatch is true when the delegation was classified as destructive or write but
	// the audit trail contains no confirmed tool execution of that class or stronger,
	// OR when NarratedNotConfirmed is non-empty (see below) — the two causes are
	// distinguished by which of DestructiveConfirmed/WriteConfirmed/NarratedNotConfirmed
	// is populated, not by a separate flag.
	Mismatch bool `json:"mismatch"`
	// MismatchReason explains why a potential mismatch was downgraded to non-alerting
	// (e.g. approval_mode=manual means no execution is expected).
	MismatchReason string `json:"mismatch_reason,omitempty"`
	// NarratedNotConfirmed lists tool names the model's own reasoning (agent_reasoning
	// events' ToolCalls) said it invoked, but which produced no matching tool_execution
	// event anywhere in the trace, and which no policy_decision deny event explains.
	// Computed regardless of ActionClass — unlike the write/destructive check above,
	// this catches fabricated-or-narrated tool use on read delegations too, which are
	// the bulk of actual triage/diagnosis work.
	NarratedNotConfirmed []string `json:"narrated_not_confirmed,omitempty"`
	// TargetDrift lists connection strings a tool call in this hop actually used that
	// differ from the connection_string the playbook run was invoked with. Populated
	// by checkTargetScope (cmd/gateway/playbooks.go), independent of Mismatch — a
	// real tool call can execute cleanly (no Mismatch) while still targeting the wrong
	// server. May be recorded on its own event, separate from the event this hop's
	// write/destructive/narration verification produced.
	TargetDrift []string `json:"target_drift,omitempty"`
	// TargetDriftDetail carries the same drift as TargetDrift, but attributed to
	// the specific tool call that produced each divergent connection string —
	// TargetDrift alone discards this, since it's built from a deduplicated set.
	// Additive: a new field alongside TargetDrift rather than a breaking change
	// to it, so existing consumers of TargetDrift are unaffected. May be empty
	// even when TargetDrift is non-empty, for events recorded before this field
	// existed.
	TargetDriftDetail []TargetDriftDetail `json:"target_drift_detail,omitempty"`
	// ProtocolViolation is true when a triage-typed playbook's hop ended
	// without emitting a required TRANSITION_TO/ESCALATE_TO signal at all
	// (not even an explicit "none") — computed by protocolViolation
	// (cmd/gateway/playbooks.go), independent of Mismatch/TargetDrift. May be
	// recorded on its own event, separate from the event this hop's
	// write/destructive/narration verification produced.
	ProtocolViolation bool `json:"protocol_violation,omitempty"`
	// UnverifiedEvidence lists PRIMARY-hypothesis EVIDENCE quotes (see
	// DiagnosticHypothesis.Evidence/IsPrimary) that could not be matched
	// against any real tool_execution output recorded for this hop —
	// content-provenance (fabrication-detection Layer 3, v0.28.0), the
	// sibling of Mismatch/NarratedNotConfirmed above: those verify a claimed
	// *action* really happened; this verifies a claimed *fact* really came from
	// somewhere real. Computed by checkEvidenceProvenance (cmd/gateway/playbooks.go),
	// independent of Mismatch/TargetDrift/ProtocolViolation. Deliberately does NOT
	// verify that the conclusion drawn from a verified-real quote is correct —
	// that's a different, harder problem (see OBJECTIVE_EVIDENCE.md's narrower,
	// registered-signal-specific confirmation checks for the closest thing this
	// project has to that). May be recorded on its own event, separate from the
	// event this hop's write/destructive/narration verification produced.
	// Scoped to the primary/root-cause hypothesis only as of 2026-09-07 (see
	// UnverifiedEvidenceSecondary) — this is the hypothesis an operator would
	// actually act on, so fabrication here is a trust problem in the acted-on
	// conclusion itself and stays a CLEAN-blocking signal. Each entry is
	// prefixed with the owning hypothesis's own text ("<hypothesis text> —
	// <quote>"), same as UnverifiedEvidenceSecondary below.
	UnverifiedEvidence []string `json:"unverified_evidence,omitempty"`
	// UnverifiedEvidenceSecondary is UnverifiedEvidence's sibling for
	// *non-primary* hypotheses — a quote backing a theory the model itself
	// rejected. Added 2026-09-07 after a live false-negative-shaped-as-a-
	// false-cost: a STABLE, correctly-attributed diagnosis could never earn a
	// CLEAN cert because a rejected alternative hypothesis cited an invented
	// detail (the same "right conclusion, gated like a wrong one" mistake
	// objectiveEvidenceSignals' own doc comment names for a sibling signal,
	// one layer over). Still recorded and surfaced — a model willing to
	// invent a plausible detail for a discarded theory is a real reliability
	// signal, and an operator reading the full transcript later shouldn't hit
	// fabricated content anywhere in it — but does not block CLEAN on its
	// own, since the model's actual, acted-on conclusion was not built on it.
	// Each entry is prefixed with the owning hypothesis's own text ("<hypothesis
	// text> — <quote>") so a caller can see what claim it was backing without
	// separately reconstructing that pairing from the raw tool_execution trace.
	UnverifiedEvidenceSecondary []string `json:"unverified_evidence_secondary,omitempty"`
}

// TargetDriftDetail attributes a single instance of target-scope drift to the
// tool call that produced it. See DelegationVerification.TargetDriftDetail.
type TargetDriftDetail struct {
	// Tool is the tool name whose call used ConnectionString.
	Tool string `json:"tool"`
	// ConnectionString is the divergent connection string the tool call used —
	// one of the values also present (deduplicated) in TargetDrift.
	ConnectionString string `json:"connection_string"`
}

// ObjectiveEvidence captures a deterministic, code-derived signal extracted
// from a tool's raw structured result — independent of anything the LLM says
// about it. Recorded by the agent immediately after the tool call, before the
// result is truncated/summarized for the audit trail or handed to the LLM as
// text. See EventTypeObjectiveEvidence for the rationale.
type ObjectiveEvidence struct {
	// Agent is the agent process that recorded this evidence (e.g. "k8s_agent").
	Agent string `json:"agent,omitempty"`
	// Tool is the tool name that produced this evidence (e.g. "get_pods").
	Tool string `json:"tool"`
	// Resource identifies the specific resource this evidence is about
	// (e.g. a pod name), when applicable.
	Resource string `json:"resource,omitempty"`
	// Signal is a short, stable machine-readable identifier for the distress
	// condition (e.g. "pod_restarted", "oom_killed"). objectiveEvidenceSignals
	// matches on this field, not on Detail.
	Signal string `json:"signal"`
	// Detail is a short human-readable description for operators reading the
	// audit trail directly.
	Detail string `json:"detail,omitempty"`
	// Value is the raw probe value that made the rule fire (float64/bool/
	// string, matching the probe's Kind) — e.g. 95475440, or true. Populated
	// by evidence.Evaluate alongside Detail (which is just this same value
	// formatted into a sentence). Used by the confirmation-probe registry
	// (internal/evidence's HopOutcome/Confirmed) to check whether the
	// model's own response actually engaged with the real data behind this
	// signal, not merely that the signal exists.
	Value any `json:"value,omitempty"`
	// ConfirmationProbe/ConfirmationOperator/ConfirmationThreshold declare
	// how to decide whether a hop's own response confirms this signal —
	// authored on the evidence.Rule that fired it and carried through onto
	// the event so the gateway (which evaluates confirmation, in a
	// different process than the agent that recorded this event) never
	// needs file access to the agent's own rules YAML. Empty
	// ConfirmationProbe defaults to "evidence_quote_contains_value" with
	// operator "==" and threshold true.
	ConfirmationProbe     string `json:"confirmation_probe,omitempty"`
	ConfirmationOperator  string `json:"confirmation_operator,omitempty"`
	ConfirmationThreshold any    `json:"confirmation_threshold,omitempty"`
	// ConfirmationTerms are the strings evidence_quote_contains_any looks for
	// in the EVIDENCE quote — the raw tool-output fields/values a derived
	// probe is computed from. Carried through for the same reason as the
	// three fields above.
	ConfirmationTerms []string `json:"confirmation_terms,omitempty"`
}

// RollbackExecution is set on rollback_initiated, rollback_executed, and
// rollback_verified events. It links the rollback to the original mutation
// and carries the plan and outcome.
type RollbackExecution struct {
	// RollbackID is the "rbk_" prefixed identifier for this rollback record.
	RollbackID string `json:"rollback_id"`
	// OriginalEventID is the tool_execution event being reversed.
	OriginalEventID string `json:"original_event_id"`
	// OriginalTraceID links to the originating user request journey.
	OriginalTraceID string `json:"original_trace_id"`
	// Plan is the derived rollback plan (omitted on rollback_verified).
	Plan *RollbackPlan `json:"plan,omitempty"`
	// Status is the outcome of execution: "success" or "failed".
	Status string `json:"status,omitempty"`
	// ErrorMessage holds any error from the compensating operation.
	ErrorMessage string `json:"error_message,omitempty"`
}

// GovernanceViolation records a compliance violation when a required governance
// module is disabled or misconfigured in fix mode (HELPDESK_OPERATING_MODE=fix).
type GovernanceViolation struct {
	OperatingMode string `json:"operating_mode"` // "fix"
	Module        string `json:"module"`         // "audit", "policy_engine", "guardrails", etc.
	Severity      string `json:"severity"`       // "fatal" or "warning"
	Description   string `json:"description"`
	Remediation   string `json:"remediation,omitempty"`
}

// Event is a single audit event for delegation decisions.
type Event struct {
	EventID   string    `json:"event_id"`
	Timestamp time.Time `json:"timestamp"`
	EventType EventType `json:"event_type"`

	// Trace fields for end-to-end correlation
	TraceID  string `json:"trace_id,omitempty"`  // correlates all events in a request chain
	ParentID string `json:"parent_id,omitempty"` // immediate parent event (causality)
	Origin   string `json:"origin,omitempty"`    // "direct_tool" | "agent" (A2A/LLM) | "gateway"

	// Action classification for approval workflow
	ActionClass ActionClass `json:"action_class,omitempty"` // read, write, destructive

	// Hash chain for tamper evidence
	PrevHash  string `json:"prev_hash,omitempty"`  // hash of previous event
	EventHash string `json:"event_hash,omitempty"` // hash of this event

	// Principal is the verified identity of the caller. Set on gateway_request
	// and other entry-point events so every journey has an identity anchor.
	Principal   *identity.ResolvedPrincipal `json:"principal,omitempty"`
	Purpose     string                      `json:"purpose,omitempty"`
	PurposeNote string                      `json:"purpose_note,omitempty"`

	Session                Session                 `json:"session"`
	Input                  Input                   `json:"input"`
	Output                 *Output                 `json:"output,omitempty"`
	Tool                   *ToolExecution          `json:"tool,omitempty"`
	Approval               *Approval               `json:"approval,omitempty"`
	Decision               *Decision               `json:"decision,omitempty"`
	PolicyDecision         *PolicyDecision         `json:"policy_decision,omitempty"`
	AgentReasoning         *AgentReasoning         `json:"agent_reasoning,omitempty"`
	GovernanceViolation    *GovernanceViolation    `json:"governance_violation,omitempty"`
	DelegationVerification *DelegationVerification `json:"delegation_verification,omitempty"`
	Outcome                *Outcome                `json:"outcome,omitempty"`
	RollbackExecution      *RollbackExecution      `json:"rollback_execution,omitempty"`
	ObjectiveEvidence      *ObjectiveEvidence      `json:"objective_evidence,omitempty"`
	RecoveryDecision       *RecoveryDecision       `json:"recovery_decision,omitempty"`
	RestoreDrill           *DrillRecord            `json:"restore_drill,omitempty"`
	PlaybookActivation     *PlaybookActivation     `json:"playbook_activation,omitempty"`
	SiteNoteChange         *SiteNoteChange         `json:"site_note_change,omitempty"`
	ChainCheckpoint        *ChainCheckpoint        `json:"chain_checkpoint,omitempty"`
	PostmortemClosure      *PostmortemClosure      `json:"postmortem_closure,omitempty"`
	Exercise               *ExerciseRecord         `json:"exercise,omitempty"`
	CapturedFault          *CapturedFault          `json:"captured_fault,omitempty"`
}

// MarshalJSON returns the JSON encoding of the event.
func (e *Event) MarshalJSON() ([]byte, error) {
	type Alias Event
	return json.Marshal(&struct {
		*Alias
		Timestamp string `json:"timestamp"`
	}{
		Alias:     (*Alias)(e),
		Timestamp: e.Timestamp.Format(time.RFC3339Nano),
	})
}

// String returns a JSON string representation of the event.
func (e *Event) String() string {
	b, _ := json.Marshal(e)
	return string(b)
}
