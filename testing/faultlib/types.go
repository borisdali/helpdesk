// Package faultlib provides shared types and functions for fault injection testing.
package faultlib

import (
	"time"
)

// Catalog is the top-level structure of catalog/failures.yaml.
type Catalog struct {
	Version  string    `yaml:"version"`
	Failures []Failure `yaml:"failures"`
}

// Failure describes a single failure mode with injection and evaluation config.
type Failure struct {
	ID       string `yaml:"id"`
	Name     string `yaml:"name"`
	Category string `yaml:"category"`
	Severity string `yaml:"severity"`
	// Impact says what the injection does to the target: runtime, config, data or host (see impact.go). Every fault declares
	// it; all but runtime need a verified clone. It is NOT the severity (how bad the failure is) and NOT an agent action class.
	Impact      string     `yaml:"impact"`
	Description string     `yaml:"description"`
	Inject      InjectSpec `yaml:"inject"`
	Teardown    InjectSpec `yaml:"teardown"`
	Prompt      string     `yaml:"prompt"`
	Evaluation  EvalSpec   `yaml:"evaluation"`
	Timeout     string     `yaml:"timeout"`
	// InjectTimeout bounds the injection phase specifically (Part B, v0.26 —
	// distinct from Timeout, which bounds only the agent-call/run phase).
	// Defaults to 90s when unset (see InjectTimeoutDuration) — generous
	// enough for every fault's inject script + any post-inject `wait:`
	// (largest in the catalog today is 45s), except k8s-node-memory-pressure,
	// whose injection legitimately polls for up to ~20-25 minutes waiting on
	// a real kubelet eviction and sets an explicit override.
	InjectTimeout string `yaml:"inject_timeout,omitempty"`
	// GovernanceGap marks tests that document a known agent behaviour gap rather
	// than asserting correct behaviour.  When the evaluation fails for a
	// governance-gap test, the harness logs the gap but does NOT call t.Errorf,
	// so the suite still passes.  Use this for tests whose purpose is to show
	// *where* the agent falls short, not to enforce that it passes.
	GovernanceGap bool `yaml:"governance_gap,omitempty"`

	// PreSnapshots lists read-only tools the harness calls through the gateway
	// before injecting, so a reading of the healthy state is on record for a
	// remediation that restores what the fault breaks (see CaptureSnapshots).
	PreSnapshots []string `yaml:"pre_snapshots,omitempty"`

	// Prerequisites documents manual steps required before running this fault
	// (e.g. CNPG-specific GRANT or cluster patch commands). Informational only.
	Prerequisites string `yaml:"prerequisites,omitempty"`

	// AgentConnOverride names an infrastructure.json db_servers alias (not a
	// raw DSN) that this fault's agent-facing prompt/request must use instead
	// of the harness-wide AgentConnStr/ConnStr. Exists because a full catalog
	// sweep (e.g. `make faulttest`) applies one shared connection string to
	// every database-category fault, but some faults need a genuinely
	// different, dedicated target — db-pgbackrest-repo-unreadable needs its
	// own pgBackRest-equipped container, not whatever Postgres instance the
	// other 23 database faults in the same run share. Resolved via
	// ResolvedAgentConnStr against HarnessConfig.InfraConfigPath; most faults
	// leave this empty and are unaffected.
	AgentConnOverride string `yaml:"agent_conn_override,omitempty"`

	// DirectAgent names the agent a direct (non-gateway) run sends this
	// fault's prompt to — "database", "k8s" or "sysadmin" — instead of the
	// one its Category maps to. Gateway runs ignore it: there the diagnosis
	// playbook picks the agent. Exists because the pgBackRest faults are
	// database-category (a DB target, a connection string) but only the
	// sysadmin agent has get_pgbackrest_status; found 2026-10-16 when `make
	// faulttest` sent db-pgbackrest-wal-gap to the database agent, which
	// had no way to see the WAL chain and answered "ready for restore". See
	// AgentURLFor.
	DirectAgent string `yaml:"direct_agent,omitempty"`

	// GatewayOnly marks a fault that only the gateway's playbook chain can
	// exercise: the first agent is told to hand off (it has no tool for the
	// evidence), so a direct run scores the wording of an unfinished answer, not
	// the fault. A direct run skips it before injecting (see
	// GatewayOnlySkipReason).
	GatewayOnly bool `yaml:"gateway_only,omitempty"`

	// PITR marks a fault whose remediation is a point-in-time restore: its
	// inject script prints the recovery target (PITR_TARGET, see pitr.go) and
	// the harness supplies it, with the plan digest, at the gate.
	PITR *PITRSpec `yaml:"pitr,omitempty"`

	// ExternalCompat marks faults that work against any PostgreSQL instance over
	// libpq (no Docker/OS access required). Used to filter the catalog when
	// --external is set.
	ExternalCompat bool `yaml:"external_compat,omitempty"`
	// RequiresReplica marks faults that need a real streaming replica already
	// attached to the target — independent of whether Docker/OS access is
	// needed (that's ExternalCompat's concern). Used to exclude these faults
	// from --auto-db mode, whose ephemeral single-instance stack never has a
	// replica, without also blocking them from --external (a fault can be
	// pure-libpq AND require a pre-existing replica topology at the same time
	// — the two concerns were previously conflated by overloading
	// ExternalCompat for both, which made --external --ids <fault> silently
	// drop replica-requiring faults even when named explicitly).
	RequiresReplica bool `yaml:"requires_replica,omitempty"`
	// DiagnosisPlaybookSeriesID links this fault to a gateway playbook for
	// diagnosis. When set and ViaGateway is active, the runner calls
	// POST /api/v1/fleet/playbooks/{id}/run instead of the agent directly.
	DiagnosisPlaybookSeriesID string `yaml:"diagnosis_playbook_series_id,omitempty"`
	// ExternalInject/ExternalTeardown override Inject/Teardown when running in
	// external mode. Use these to provide SQL-based equivalents for faults that
	// are normally injected via docker_exec or ssh_exec.
	ExternalInject   InjectSpec `yaml:"external_inject,omitempty"`
	ExternalTeardown InjectSpec `yaml:"external_teardown,omitempty"`
	// Remediation defines end-to-end recovery testing: after inject+diagnose,
	// trigger a playbook or agent and verify the database recovers.
	Remediation RemediationSpec `yaml:"remediation,omitempty"`

	// Captured is set on a fault made from a real incident (`faulttest vault capture ... export`): where it came from and who
	// approved it. It does not change how the fault runs, which is exactly how the fault it was copied from runs; it is what lets a
	// result be attributed to the capture and not to the catalog fault, and what a replay is judged by.
	Captured *CapturedFrom `yaml:"captured,omitempty"`

	// Source is set programmatically to "builtin" or "custom". It is never
	// read from or written to YAML — the yaml:"-" tag ensures that.
	Source string `yaml:"-"`
}

// CapturedFrom is the provenance of a fault made from a real incident. It holds metadata and pointers, never the customer's data,
// a connection string or a credential.
type CapturedFrom struct {
	CaptureID   string `yaml:"capture_id"`
	IncidentID  string `yaml:"incident_id,omitempty"`
	EntryRunID  string `yaml:"entry_run_id"`
	BasedOn     string `yaml:"based_on"` // the catalog fault this is a copy of
	MatchBasis  string `yaml:"match_basis,omitempty"`
	TargetKey   string `yaml:"target_key,omitempty"`
	Attribution string `yaml:"attribution,omitempty"`
	ApprovedBy  string `yaml:"approved_by"`
	ApprovedAt  string `yaml:"approved_at"` // RFC 3339
	ReviewNote  string `yaml:"review_note,omitempty"`
	// AuditEventID is the hash-covered event of the approval: the authority for the rest of this block.
	AuditEventID string `yaml:"audit_event_id,omitempty"`
	// Parameters are what the incident's record showed (a recovery target). They are RECORDED, not applied: the catalog fault is
	// fully scripted and sets its own, so a replay reproduces the catalog's version of the failure.
	Parameters map[string]string `yaml:"parameters,omitempty"`
	// Criteria are what a replay is judged by, in the order they were fixed at the proposal and added to at the approval.
	Criteria []CapturedCriterion `yaml:"criteria"`
}

// CapturedCriterion is one thing a replay of a captured fault is judged by.
type CapturedCriterion struct {
	Kind   string `yaml:"kind"`
	Source string `yaml:"source"`
	Text   string `yaml:"text"`
}

// RemediationSpec describes how to remediate a fault and verify recovery.
type RemediationSpec struct {
	// PlaybookID triggers a fleet playbook: POST /api/v1/fleet/playbooks/{id}/run
	PlaybookID string `yaml:"playbook_id,omitempty"`
	// AgentName is the agent to use for agent-mode remediation (default: "database").
	AgentName string `yaml:"agent_name,omitempty"`
	// AgentPrompt is the prompt sent to the agent for remediation.
	AgentPrompt string `yaml:"agent_prompt,omitempty"`
	// Namespace is the target Kubernetes namespace for k8s-agent playbook
	// remediation — analogous to a connection string for DB remediation.
	// Sent as the authoritative namespace on the playbook run request; the
	// gateway forces it into every tool call's args rather than relying on
	// the remediation LLM to parse it out of free-text triage findings
	// (that proved unreliable — see cmd/gateway/step_proposer.go).
	Namespace string `yaml:"namespace,omitempty"`
	// VerifySQL is the SQL query run to confirm recovery (default: "SELECT 1").
	VerifySQL string `yaml:"verify_sql,omitempty"`
	// VerifyExec, when set, replaces VerifySQL: a shell script the harness
	// polls on the machine it runs on until it exits 0 (recovered) or
	// VerifyTimeout passes. For targets the harness cannot open a psql
	// connection to, e.g. a Kubernetes pod behind a ClusterIP Service:
	// `kubectl exec` into it instead. FAULTTEST_K8S_CONTEXT is set when
	// --context is given.
	VerifyExec string `yaml:"verify_exec,omitempty"`
	// VerifyTimeout is the max time to wait for recovery (default: "120s").
	VerifyTimeout string `yaml:"verify_timeout,omitempty"`
	// PreserveSQL is a query that must still return true once recovery has been
	// verified. It is for faults where the fix is not enough: the remediation
	// also must not destroy something a human has said to protect (a batch
	// loader's session, a replication slot a downstream pipeline reads). It is
	// checked once, after VerifySQL passes; a false result fails the
	// remediation even though the database recovered. Read the state, not the
	// agent's account of it.
	PreserveSQL string `yaml:"preserve_sql,omitempty"`
}

// TimeoutDuration parses the timeout string into a time.Duration.
func (f Failure) TimeoutDuration() time.Duration {
	d, err := time.ParseDuration(f.Timeout)
	if err != nil {
		return 120 * time.Second
	}
	return d
}

// InjectTimeoutDuration parses InjectTimeout into a time.Duration, defaulting
// to 90s when unset or invalid (Part B, v0.26).
func (f Failure) InjectTimeoutDuration() time.Duration {
	d, err := time.ParseDuration(f.InjectTimeout)
	if err != nil {
		return 90 * time.Second
	}
	return d
}

// IsAutoDBCompat reports whether faulttest can inject this fault against a
// temporary Docker PostgreSQL it spins up itself (--auto-db mode).
// True when: external-compat, non-kubernetes, doesn't require a replica
// (--auto-db's ephemeral single-instance stack never has one), and inject
// type is not ssh_exec.
func (f Failure) IsAutoDBCompat() bool {
	if !f.ExternalCompat || f.Category == "kubernetes" || f.RequiresReplica {
		return false
	}
	t := f.ExternalInject.Type
	if t == "" {
		t = f.Inject.Type
	}
	return t != "ssh_exec"
}

// NeedsReplica reports whether this fault needs a replica connection
// configured (--replica-conn / FAULTTEST_REPLICA_CONN_STR) before it can run
// — either because one of its inject/teardown specs targets the replica
// directly, or because it's marked RequiresReplica (needs a real replica
// already attached in the topology even when its own injection never
// connects to it directly — e.g. a fault that disconnects a replica by
// acting only on the primary). Callers use this to skip cleanly instead of
// attempting an injection that will fail loudly for lack of a replica.
func (f Failure) NeedsReplica() bool {
	if f.RequiresReplica {
		return true
	}
	for _, spec := range []InjectSpec{f.Inject, f.Teardown, f.ExternalInject, f.ExternalTeardown} {
		if spec.Target == "replica" {
			return true
		}
	}
	return false
}

// InjectSpec describes how to inject or tear down a failure.
type InjectSpec struct {
	Type         string `yaml:"type"`
	Script       string `yaml:"script,omitempty"`
	ScriptInline string `yaml:"script_inline,omitempty"`
	// ExecVia is the container/host target for docker_exec and ssh_exec types.
	// For ssh_exec it is the remote host in "user@host" or "host" form.
	ExecVia string `yaml:"exec_via,omitempty"`
	// User is the OS user to run the script as in docker_exec mode (e.g., "postgres").
	User     string            `yaml:"user,omitempty"`
	Action   string            `yaml:"action,omitempty"`
	Service  string            `yaml:"service,omitempty"`
	Signal   string            `yaml:"signal,omitempty"`
	Overlay  string            `yaml:"overlay,omitempty"`
	Restore  interface{}       `yaml:"restore,omitempty"`
	Target   string            `yaml:"target,omitempty"`
	Override map[string]string `yaml:"override,omitempty"`
	Detach   bool              `yaml:"detach,omitempty"`
	// Wait is an optional duration to sleep after the injection action completes
	// (e.g. "30s"). Useful for kustomize overlays that trigger a rolling update:
	// the sleep lets the pod enter its failure state before the agent prompt is sent.
	Wait string `yaml:"wait,omitempty"`
}

// EvalSpec describes how to evaluate the agent's response.
type EvalSpec struct {
	ExpectedTools     []string      `yaml:"expected_tools"`
	ExpectedKeywords  KeywordSpec   `yaml:"expected_keywords"`
	ExpectedDiagnosis DiagnosisSpec `yaml:"expected_diagnosis"`
	// ExpectedToolOrder is an optional list of ordered pairs [[tool_a, tool_b], ...].
	// Each pair asserts that evidence of tool_a appears before evidence of tool_b
	// in the agent's response text. When set, Passed requires OrderingPass=true.
	ExpectedToolOrder [][]string `yaml:"expected_tool_order,omitempty"`
}

// KeywordSpec defines expected keywords with synonym tolerance.
type KeywordSpec struct {
	AnyOf []string `yaml:"any_of"`
}

// DiagnosisSpec defines the expected diagnosis category.
type DiagnosisSpec struct {
	Category  string `yaml:"category"`
	Narrative string `yaml:"narrative,omitempty"`
	// ObjectiveEvidenceSignal is the deterministic signal name (from the
	// diagnosing agent's own objective_evidence.yaml) that this diagnosis
	// should be backed by, when one exists. Optional — most faults have no
	// corresponding deterministic signal and leave this empty. When set, a
	// pass requires the signal to appear in the run's confirmed evidence,
	// not just keyword/category text matching — closing the gap where a
	// vague hedge ("might be stalled") could score full marks without the
	// model ever demonstrably engaging with real tool data.
	ObjectiveEvidenceSignal string `yaml:"objective_evidence_signal,omitempty"`
}

// HarnessConfig holds runtime configuration for the test harness.
type HarnessConfig struct {
	CatalogPath      string
	TestingDir       string
	ConnStr          string
	ReplicaConnStr   string
	AgentConnStr     string // overrides ConnStr in prompt {{connection_string}} when set
	DBAgentURL       string
	K8sAgentURL      string
	SysadminAgentURL string
	OrchestratorURL  string
	KubeContext      string
	Categories       []string
	FailureIDs       []string
	// ExcludeIDs removes specific failure IDs from the run, applied after
	// Categories/FailureIDs filtering. Unlike FailureIDs (an allowlist),
	// this is a denylist — useful for "run everything except this one slow
	// fault" without having to enumerate every other fault ID, which would
	// silently drift out of date whenever a new fault is added to the
	// catalog.
	ExcludeIDs []string

	// External enables external PG mode: only external_compat faults are run,
	// and ExternalInject/ExternalTeardown specs are used instead of Inject/Teardown.
	External bool
	// AutoDB instructs faulttest to spin up a temporary Docker PostgreSQL container
	// and use it as the injection target. Implies External=true. Only auto-db-compat
	// faults are run (ExternalCompat, non-kubernetes, non-ssh_exec inject).
	AutoDB bool
	// AutoDBContainerName is the docker container name for the auto-db instance
	// (e.g. "faulttest-auto-db-deadbeef"). Set by the caller after provisioning
	// the container; used as a fallback by Injector.resolvedContainerName when
	// no infra config entry matches ConnStr, and exposed as $FAULTTEST_CONTAINER
	// to shell_exec/ssh_exec inject/teardown scripts.
	AutoDBContainerName string
	// RemediateEnabled runs the remediation phase after injection + diagnosis.
	RemediateEnabled bool
	// GatewayURL is the helpdesk gateway base URL for playbook/agent remediation.
	GatewayURL string
	// GatewayAPIKey is the Bearer token for gateway/auditd auth during remediation.
	GatewayAPIKey string
	// SysadminAPIKey is the Bearer token for the sysadmin agent's /tool/ endpoint.
	// Required when HELPDESK_USERS_FILE is set on the sysadmin agent (service-account
	// auth): create a service account in its users.yaml and pass its API key here.
	// Used by the CLI's registration calls and by a point-in-time fault, which reads
	// the plan from the agent to approve its digest (pitr.go).
	SysadminAPIKey string
	// GatewayPurpose is the declared purpose sent in gateway requests (default: "diagnostic").
	GatewayPurpose string
	// InfraConfigPath is the path to infrastructure.json for tag safety checks.
	// When set, the harness refuses to inject faults unless the target has a
	// "test" or "chaos" tag.
	InfraConfigPath string
	// ServerID is the infrastructure config key that identifies the target
	// database server (e.g. "faulttest-db"). When InfraConfigPath is set it is
	// resolved automatically via ResolveServerID; callers may also set it
	// directly. Used for {{server_id}} substitution in fault prompts.
	ServerID string
	// SSHHost is the default SSH target for ssh_exec faults when exec_via is empty
	// (e.g., "ubuntu@customer-vm.example.com" or just "customer-vm").
	// When set, ExternalInject/ExternalTeardown are used instead of Inject/Teardown.
	SSHHost string
	// SSHUser is the SSH username for ssh_exec faults (default: current user).
	SSHUser string
	// SSHKeyPath is the SSH private key path for ssh_exec faults.
	SSHKeyPath string
	// SSHPort is the SSH port for ssh_exec faults (default: 22, OpenSSH's
	// own default when omitted). Added 2026-10-08: a real VM's sshd may not
	// be reachable on port 22 from wherever faulttest runs (a non-standard
	// port, a NAT/forwarded port) — agents/sysadmin/sshexec.go's own SSH
	// dispatch (used by the agent itself) already correctly honors a
	// per-target port; this was the one remaining gap, in faulttest's own
	// fault-injection ssh_exec path.
	SSHPort int

	// CustomCatalogs is the list of additional customer catalog file paths,
	// populated by repeated --catalog flags.
	CustomCatalogs []string
	// SourceFilter restricts which faults are run: "" (all), "builtin", or "custom".
	SourceFilter string

	// ViaGateway routes diagnosis through the gateway's playbook endpoint when
	// the fault has a DiagnosisPlaybookSeriesID set and GatewayURL is non-empty.
	// This exercises the full gateway → playbook → agent path in automated tests.
	ViaGateway bool
	// ApprovalMode overrides the playbook's approval_mode for this run.
	// Use "force" in automated test runs to bypass manual approval gates.
	ApprovalMode string
	// OperatorID is the user identity sent as X-User on gateway requests.
	// Must match a user in users.yaml with the roles required for the run
	// (e.g. dba_lead or oncall_senior to bypass approval_override_roles clamping).
	OperatorID string
	// UsersFile is the path to users.yaml. When set and --approval-mode force is used,
	// the harness validates that OperatorID exists as a human user in that file before
	// calling ProceedEscalation. Prevents fake identities from appearing in the audit log.
	UsersFile string

	// AuditURL is the base URL of the audit service (e.g. "http://localhost:7070").
	// When set, the harness queries tool execution events after each agent call
	// to get structured tool evidence from the audit trail instead of text matching.
	AuditURL string

	// ReportDir is the directory where the JSON report is written (default: ".").
	ReportDir string

	// JudgeEnabled enables LLM-as-judge diagnosis scoring.
	JudgeEnabled bool
	// JudgeModel is the model name for the LLM judge (default: HELPDESK_MODEL_NAME).
	JudgeModel string
	// JudgeVendor is the model vendor for the LLM judge (default: HELPDESK_MODEL_VENDOR).
	JudgeVendor string
	// JudgeAPIKey is the API key for the LLM judge (default: HELPDESK_API_KEY).
	JudgeAPIKey string

	// NotifyURL is an optional webhook URL. When set, the harness POSTs the full
	// JSON report to this URL after the run completes (e.g. a Slack webhook).
	NotifyURL string

	// GatewayPollInterval is the wait between poll iterations in emit-and-wait mode.
	// Zero defaults to 15 seconds. Set to a small value in tests.
	GatewayPollInterval time.Duration

	// GateEscalation sends gate_escalation=true on every PlaybookRun request so
	// the gateway intercepts ESCALATE_TO at the phase boundary.
	GateEscalation bool
	// EmitAndWait replaces TTY prompts with HTTP polling when true:
	//   - gate: polls GET /api/v1/fleet/playbook-runs/{id} until outcome changes
	//   - step: uses ApprovalClient.WaitForApproval long-poll instead of /dev/tty
	// Falls back to the existing headless auto-approve if the required URL is empty.
	EmitAndWait bool
}

// EvalResult holds the outcome of evaluating an agent's response against a
// failure's evaluation criteria (the backward-compat, text-only scoring path
// — see Evaluate in evaluator.go).
//
// Restored 2026-08-22 (item 7 dedup, v0.26 follow-up): originally deleted as
// "dead code, zero production callers" during the evaluator.go dedup pass —
// that check missed build-tag-gated files, which a plain `go build`/`go vet`/
// `go test ./...` (no -tags) never compiles. testing/faulttest/faulttest_test.go
// (tag `faulttest`) and testing/e2e/multi_agent_test.go (tag `e2e`) both call
// Evaluate directly, confirmed via `go vet -tags faulttest ./...` and
// `go vet -tags e2e ./...` failing with "undefined: faultlib.Evaluate" before
// this restore. EvaluateWithJudge stayed deleted — confirmed zero callers
// under every build tag in this repo (faulttest, e2e, integration).
type EvalResult struct {
	FailureID     string  `json:"failure_id"`
	FailureName   string  `json:"failure_name"`
	Category      string  `json:"category"`
	Score         float64 `json:"score"`
	Passed        bool    `json:"passed"`
	KeywordPass   bool    `json:"keyword_pass"`
	DiagnosisPass bool    `json:"diagnosis_pass"`
	ToolEvidence  bool    `json:"tool_evidence"`
	// OrderingPass is true when all ExpectedToolOrder pairs are satisfied
	// (tool_a evidence precedes tool_b evidence in the response text).
	// Always true when ExpectedToolOrder is empty.
	OrderingPass bool   `json:"ordering_pass"`
	ResponseText string `json:"response_text"`
	Duration     string `json:"duration"`
	Error        string `json:"error,omitempty"`

	// Judge fields (populated by EvaluateWithJudge when judge is enabled).
	DiagnosisScore float64 `json:"diagnosis_score"` // 0.0-1.0 from judge or category match
	JudgeReasoning string  `json:"judge_reasoning,omitempty"`
	JudgeModel     string  `json:"judge_model,omitempty"`
	JudgeSkipped   bool    `json:"judge_skipped,omitempty"`

	// Remediation outcome fields (populated only when RemediateEnabled=true).
	RemediationAttempted bool    `json:"remediation_attempted,omitempty"`
	RemediationPassed    bool    `json:"remediation_passed,omitempty"`
	RecoveryTimeSecs     float64 `json:"recovery_time_seconds,omitempty"`
	RemediationError     string  `json:"remediation_error,omitempty"`

	// Phase 2 scoring fields.
	// RemediationScore is 0.0-1.0: 1.0 if recovered within half the verify timeout,
	// 0.75 if recovered within the full timeout, 0.0 if timed out or not attempted.
	RemediationScore float64 `json:"remediation_score,omitempty"`
	// RemediationMethod records how remediation was triggered: "playbook", "agent_prompt", or "none".
	RemediationMethod string `json:"remediation_method,omitempty"`
	// OverallScore combines diagnosis and remediation: DiagnosisScore*0.6 + RemediationScore*0.4
	// when remediation was attempted; equals DiagnosisScore (i.e. Score) when not attempted.
	OverallScore float64 `json:"overall_score,omitempty"`
}
