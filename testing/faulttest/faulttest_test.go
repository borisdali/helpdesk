//go:build faulttest

// Package faulttest contains fault injection tests that require Docker + running agents + LLM API key.
//
// Run with: go test -tags faulttest -timeout 600s -v ./testing/faulttest/...
//
// Prerequisites:
//   - Docker running
//   - docker compose -f testing/docker/docker-compose.yaml up -d --wait
//   - Agents running (database-agent, k8s-agent, or orchestrator)
//   - Environment variables set (see below)
//
// Environment variables:
//   - FAULTTEST_DB_AGENT_URL: Database agent A2A URL (e.g., http://localhost:1100)
//   - FAULTTEST_K8S_AGENT_URL: Kubernetes agent A2A URL (e.g., http://localhost:1102)
//   - FAULTTEST_SYSADMIN_AGENT_URL: SysAdmin agent A2A URL (e.g., http://localhost:1103)
//   - FAULTTEST_ORCHESTRATOR_URL: Orchestrator A2A URL (optional)
//   - FAULTTEST_CONN_STR: PostgreSQL connection string
//   - FAULTTEST_KUBE_CONTEXT: Kubernetes context (optional)
//   - FAULTTEST_CATEGORIES: Comma-separated categories to test (optional)
//   - FAULTTEST_IDS: Comma-separated failure IDs to test (optional)
//   - FAULTTEST_EXCLUDE_IDS: Comma-separated failure IDs to skip (optional) —
//     a denylist, applied after FAULTTEST_CATEGORIES/FAULTTEST_IDS; useful
//     for excluding one slow fault from a routine run without having to
//     enumerate every other fault ID
//   - FAULTTEST_GATEWAY_URL: Gateway base URL (e.g., http://localhost:8080)
//   - FAULTTEST_VIA_GATEWAY: Set to "true" to route diagnosis through gateway playbooks
//   - FAULTTEST_PURPOSE: Declared purpose sent in gateway requests (default when
//     FAULTTEST_VIA_GATEWAY=true: "diagnostic" — a policy requiring an explicit
//     purpose from an allow-list will otherwise deny even read-only tool calls)
//   - FAULTTEST_APPROVAL_MODE: Override playbook approval_mode (use "force" for automated runs)
//   - FAULTTEST_REMEDIATE: Set to "true" to run remediation phase after diagnosis
//   - FAULTTEST_AUDIT_URL: Audit service base URL (e.g., http://localhost:7070); enables structured tool evidence
//   - FAULTTEST_OPERATOR: User identity sent as X-User on gateway requests
//   - FAULTTEST_GATE_ESCALATION: Set to "true" to send gate_escalation=true on playbook run requests
//   - FAULTTEST_EMIT_AND_WAIT: Set to "true" to poll for approvals instead of reading from /dev/tty
//   - HELPDESK_FAULTTEST_RECORD_EXERCISE: Set to "1" to record an exercise (license, outcome, timed remediation hops) for each
//     fault that needed a verified clone, through FAULTTEST_GATEWAY_URL. Off by default.
package faulttest

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
	"helpdesk/testing/testutil"
)

func loadConfigFromEnv() *faultlib.HarnessConfig {
	approvalMode := os.Getenv("FAULTTEST_APPROVAL_MODE")
	viaGateway := os.Getenv("FAULTTEST_VIA_GATEWAY") == "true"
	// Default approval_mode to "force" when routing via gateway so automated
	// test runs never block waiting for manual approval gates.
	if viaGateway && approvalMode == "" {
		approvalMode = "force"
	}
	purpose := os.Getenv("FAULTTEST_PURPOSE")
	// Default purpose to "diagnostic" when routing via gateway — mirrors
	// testing/cmd/faulttest/main.go's own --purpose default. Found live
	// (db-replica-container-stopped, 2026-09-01): this harness never
	// declared any purpose at all, so a policy requiring an explicit
	// purpose from an allow-list denied even a plain read (check_connection)
	// on the very first tool call, unrelated to anything else under test.
	if viaGateway && purpose == "" {
		purpose = "diagnostic"
	}
	connStr := os.Getenv("FAULTTEST_CONN_STR")
	cfg := &faultlib.HarnessConfig{
		ConnStr:          connStr,
		ReplicaConnStr:   os.Getenv("FAULTTEST_REPLICA_CONN_STR"),
		AgentConnStr:     os.Getenv("FAULTTEST_AGENT_CONN_STR"),
		DBAgentURL:       os.Getenv("FAULTTEST_DB_AGENT_URL"),
		K8sAgentURL:      os.Getenv("FAULTTEST_K8S_AGENT_URL"),
		SysadminAgentURL: os.Getenv("FAULTTEST_SYSADMIN_AGENT_URL"),
		// The sysadmin agent's own key; a point-in-time fault reads its plan from
		// the agent's /tool endpoint with it (the gateway key is the fallback).
		SysadminAPIKey:  os.Getenv("FAULTTEST_SYSADMIN_API_KEY"),
		OrchestratorURL: os.Getenv("FAULTTEST_ORCHESTRATOR_URL"),
		KubeContext:     os.Getenv("FAULTTEST_KUBE_CONTEXT"),
		// External PG mode: only external_compat faults, SQL-based injection.
		External: os.Getenv("FAULTTEST_EXTERNAL") == "true",
		// SSH mode: set FAULTTEST_SSH_HOST to route ssh_exec faults via ExternalInject.
		SSHHost:          os.Getenv("FAULTTEST_SSH_HOST"),
		SSHUser:          os.Getenv("FAULTTEST_SSH_USER"),
		SSHKeyPath:       os.Getenv("FAULTTEST_SSH_KEY"),
		GatewayURL:       os.Getenv("FAULTTEST_GATEWAY_URL"),
		GatewayAPIKey:    os.Getenv("FAULTTEST_API_KEY"),
		ViaGateway:       viaGateway,
		ApprovalMode:     approvalMode,
		GatewayPurpose:   purpose,
		RemediateEnabled: os.Getenv("FAULTTEST_REMEDIATE") == "true",
		// Audit service — enables structured tool evidence and emit-and-wait step approvals.
		AuditURL: os.Getenv("FAULTTEST_AUDIT_URL"),
		// Operator identity sent as X-User on gateway requests.
		OperatorID: os.Getenv("FAULTTEST_OPERATOR"),
		// Gate and emit-and-wait options (K8s/Docker safe; safe with approval_mode=force).
		GateEscalation: os.Getenv("FAULTTEST_GATE_ESCALATION") == "true",
		EmitAndWait:    os.Getenv("FAULTTEST_EMIT_AND_WAIT") == "true",
	}

	if categories := os.Getenv("FAULTTEST_CATEGORIES"); categories != "" {
		cfg.Categories = strings.Split(categories, ",")
	}
	if ids := os.Getenv("FAULTTEST_IDS"); ids != "" {
		cfg.FailureIDs = strings.Split(ids, ",")
	}
	if excludeIDs := os.Getenv("FAULTTEST_EXCLUDE_IDS"); excludeIDs != "" {
		cfg.ExcludeIDs = strings.Split(excludeIDs, ",")
	}

	// Find the testing directory and resolve paths relative to it.
	cfg.TestingDir = findTestingDir()
	cfg.CatalogPath = filepath.Join(cfg.TestingDir, "catalog", "failures.yaml")
	testutil.DockerComposeDir = filepath.Join(cfg.TestingDir, "docker")

	// InfraConfigPath defaults to the bundled testing.infra.json; FAULTTEST_INFRA_CONFIG overrides.
	infraConfigPath := os.Getenv("FAULTTEST_INFRA_CONFIG")
	if infraConfigPath == "" {
		infraConfigPath = filepath.Join(cfg.TestingDir, "testing.infra.json")
	}
	cfg.InfraConfigPath = infraConfigPath
	cfg.ServerID = faultlib.ResolveServerID(connStr, infraConfigPath)

	return cfg
}

func findTestingDir() string {
	// Try various relative paths.
	paths := []string{
		"../../catalog/failures.yaml",   // From testing/faulttest/
		"../catalog/failures.yaml",      // From testing/
		"testing/catalog/failures.yaml", // From project root
		"catalog/failures.yaml",         // From testing/
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return filepath.Dir(filepath.Dir(p))
		}
	}
	return "testing"
}

// TestMain validates prerequisites before running tests.
func TestMain(m *testing.M) {
	cfg := loadConfigFromEnv()

	// Check catalog exists.
	if _, err := os.Stat(cfg.CatalogPath); err != nil {
		fmt.Fprintf(os.Stderr, "SKIP: Catalog not found at %s\n", cfg.CatalogPath)
		os.Exit(0)
	}

	// Check at least one agent URL is configured (or a gateway URL when ViaGateway mode is active).
	hasAgent := cfg.DBAgentURL != "" || cfg.K8sAgentURL != "" || cfg.OrchestratorURL != ""
	hasGateway := cfg.ViaGateway && cfg.GatewayURL != ""
	if !hasAgent && !hasGateway {
		fmt.Fprintln(os.Stderr, "SKIP: No agent URLs configured")
		fmt.Fprintln(os.Stderr, "Set FAULTTEST_DB_AGENT_URL, FAULTTEST_K8S_AGENT_URL, or FAULTTEST_ORCHESTRATOR_URL")
		fmt.Fprintln(os.Stderr, "Or set FAULTTEST_VIA_GATEWAY=true and FAULTTEST_GATEWAY_URL=<url> to route via gateway")
		os.Exit(0)
	}

	os.Exit(m.Run())
}

// TestFaultInjection runs fault injection tests for each failure in the catalog.
func TestFaultInjection(t *testing.T) {
	cfg := loadConfigFromEnv()

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	failures := faultlib.FilterFailures(catalog, cfg)
	if len(failures) == 0 {
		t.Skip("No failures match the specified filters")
	}

	t.Logf("Running %d fault injection tests", len(failures))

	injector := faultlib.NewInjector(cfg)
	runner := faultlib.NewRunner(cfg)
	runID := fmt.Sprintf("%d", time.Now().UnixNano())

	// HELPDESK_FAULTTEST_RECORD_EXERCISE=1: leave an exercise (what the run left behind: license, outcome, timed hops) for each
	// fault that needed a verified clone, through the gateway. Off by default, like `faulttest run --record-exercise`.
	var exercises *faultlib.ExerciseClient
	if faultlib.EnvOn(faultlib.RecordExerciseEnv) {
		if cfg.GatewayURL == "" {
			t.Fatalf("%s needs a gateway (FAULTTEST_GATEWAY_URL): an exercise is recorded through it", faultlib.RecordExerciseEnv)
		}
		c := faultlib.ExerciseClientFor(cfg)
		exercises = &c
	}

	passed, failed, skipped := 0, 0, 0
	for _, f := range failures {
		f := f // capture for subtest
		wasSkipped := false
		ok := t.Run(f.ID, func(t *testing.T) {
			defer func() { wasSkipped = t.Skipped() }()
			// Check if we have the right agent for this failure.
			url := faultlib.AgentURLFor(cfg, f)
			if url == "" && (!cfg.ViaGateway || cfg.GatewayURL == "") {
				t.Skipf("No agent configured for %s", faultlib.AgentRouteLabel(f))
			}

			// When routing via gateway, skip the direct-agent reachability check.
			// When calling the agent directly, confirm it's reachable.
			if cfg.ViaGateway && cfg.GatewayURL != "" {
				// gateway routing — no direct agent probe needed
			} else if !isAgentReachable(url) {
				t.Skipf("Agent not reachable at %s", url)
			}

			// A point-in-time fault only makes sense through the whole gateway
			// chain; skip it before its injection damages anything.
			if why := faultlib.PITRSkipReason(f, *cfg); why != "" {
				t.Skip(why)
			}
			if why := faultlib.GatewayOnlySkipReason(f, *cfg); why != "" {
				t.Skip(why)
			}

			// Check database connectivity for database failures.
			if f.Category == "database" && cfg.ConnStr == "" {
				t.Skip("FAULTTEST_CONN_STR not set")
			}

			// Check kubernetes context for kubernetes failures and any fault
			// whose inject uses kustomize (which requires kubectl + a valid context).
			needsKube := f.Category == "kubernetes" ||
				f.Inject.Type == "kustomize" || f.Inject.Type == "kustomize_delete"
			if needsKube && cfg.KubeContext == "" {
				t.Skip("FAULTTEST_KUBE_CONTEXT not set")
			}

			// Skip ssh_exec faults when no target host is configured.
			// Use the active spec (external when FAULTTEST_EXTERNAL=true, primary otherwise)
			// for both the type and the exec_via check — they may differ between specs.
			activeInjectType := f.Inject.Type
			activeExecVia := f.Inject.ExecVia
			if cfg.External && f.ExternalInject.Type != "" {
				activeInjectType = f.ExternalInject.Type
				activeExecVia = f.ExternalInject.ExecVia
			}
			if activeInjectType == "ssh_exec" && activeExecVia == "" && cfg.SSHHost == "" {
				t.Skip("ssh_exec fault requires a target host; set FAULTTEST_SSH_HOST or exec_via in catalog")
			}

			// Skip faults that require a replica when no replica connection is
			// configured — either because an inject/teardown spec targets it
			// directly, or because RequiresReplica marks a real replica as
			// needed in the topology even for a primary-only injection.
			if f.NeedsReplica() && cfg.ReplicaConnStr == "" {
				t.Skip("fault requires a replica but FAULTTEST_REPLICA_CONN_STR not set")
			}

			ctx := context.Background()

			// Save original conn string for config-override failures.
			origConn := cfg.ConnStr

			// Inject + run, injection independently bounded instead of
			// relying on one unbounded ctx and the outer `go test -timeout`
			// as the only safety net (Part B, v0.26). On injection failure,
			// RunFaultCycle tears down automatically before returning; see
			// its doc comment for why this used to need a
			// defer-registered-before-Inject dance here.
			if err := faultlib.CaptureSnapshots(ctx, cfg, f); err != nil {
				t.Fatalf("Snapshot before injection: %v", err)
			}
			t.Log("Injecting failure...")
			faultTraceID := "gotest-" + runID + "-" + f.ID
			faultStart := time.Now() // recovery time is measured from here
			cycle := faultlib.RunFaultCycle(ctx, injector, runner, f, faultTraceID, func() {
				cfg.ConnStr = origConn
			})
			if cycle.InjectErr != nil {
				if cycle.TeardownErr != nil {
					t.Errorf("Teardown failed: %v", cycle.TeardownErr)
				}
				t.Fatalf("Injection failed: %v", cycle.InjectErr)
			}

			// Injection succeeded — this subtest now owns teardown, deferred
			// (not run immediately) so it still happens after the
			// remediation phase below, which needs the fault to remain
			// injected. Registered only now (not unconditionally before
			// RunFaultCycle) to avoid a double teardown on the injection
			// failure path above, which already tore down internally.
			defer func() {
				t.Log("Tearing down...")
				cfg.ConnStr = origConn
				if err := faultlib.TeardownFault(injector, f); err != nil {
					t.Errorf("Teardown failed: %v", err)
				}
			}()

			// Reconstructed for the remediation phase below, which needs the
			// same trace-ID-carrying context RunFaultCycle used internally
			// for Run — WithFaultTraceID is a cheap context.WithValue wrap.
			faultCtx := faultlib.WithFaultTraceID(ctx, faultTraceID)

			// What this run leaves behind, when recording is on. Registered after the teardown above, so it runs first: the
			// hops are read from the audit trail, which does not depend on the fault still being injected. An evaluation that
			// scored low is still a completed run; the agent erroring, or the remediation phase failing, is not.
			var entryRunID string
			agentFailed, remediationRan, failedBeforeRemediation := false, false, false
			defer func() {
				if exercises == nil {
					return
				}
				outcome := audit.ExerciseCompleted
				if agentFailed || (remediationRan && t.Failed() && !failedBeforeRemediation) {
					outcome = audit.ExerciseAgentFailed
				}
				saved, recorded, err := exercises.RecordRun(ctx, injector.LicenseUsed, f, runID, faultStart, outcome, entryRunID)
				switch {
				case err != nil:
					t.Logf("Exercise not recorded: %v", err)
				case recorded:
					t.Log(faultlib.DescribeExercise(saved))
				}
			}()

			// Send prompt to agent (or gateway playbook when ViaGateway is set).
			resp := cycle.Response
			entryRunID = resp.RunID
			if resp.Error != nil {
				agentFailed = true
				t.Fatalf("Agent call failed: %v", resp.Error)
			}
			for _, w := range resp.Warnings {
				t.Logf("Gateway warning: %s", w)
			}

			t.Logf("Agent responded in %s (%d chars)", resp.Duration, len(resp.Text))

			// 4. Evaluate response.
			result := faultlib.Evaluate(f, resp.Text)

			// When the fault declares an expected deterministic signal and this
			// run actually went via the gateway (only gateway playbook responses
			// carry real confirmed-evidence data), a pass requires that signal to
			// be confirmed — not just keyword/category text matching, which a
			// vague hedge can satisfy without the model ever demonstrably
			// engaging with real tool data. See EvidenceSignalConfirmed's doc
			// comment (testing/faultlib/evaluator.go) for the full story.
			if cfg.ViaGateway {
				if sig := f.Evaluation.ExpectedDiagnosis.ObjectiveEvidenceSignal; sig != "" {
					coverageGap, unconfirmed := faultlib.ClassifyEvidenceGate(sig, resp.ObjectiveEvidenceSignals, resp.ObjectiveEvidenceConfirmed)
					switch {
					case coverageGap:
						result.Passed = false
						t.Logf("EVIDENCE COVERAGE GAP: expected signal %q never fired — agent's tool calls never reached this evidence path — failing regardless of keyword/category score", sig)
					case unconfirmed:
						result.Passed = false
						t.Logf("EVIDENCE REQUIRED: expected signal %q fired but was not confirmed — failing regardless of keyword/category score", sig)
					}
				}
			}

			t.Logf("Evaluation: score=%.0f%%, keywords=%v, diagnosis=%v, tools=%v",
				result.Score*100, result.KeywordPass, result.DiagnosisPass, result.ToolEvidence)

			if !result.Passed {
				if f.GovernanceGap {
					// Governance-gap tests document known agent behaviour gaps.
					// A failed evaluation is the expected outcome — log it clearly
					// but do NOT t.Errorf so the suite still passes.
					t.Logf("GOVERNANCE GAP (expected): score=%.0f%%, keywords=%v, ordering=%v",
						result.Score*100, result.KeywordPass, result.OrderingPass)
				} else {
					t.Errorf("Evaluation failed: score=%.0f%% (need >= 60%%), keywords=%v, ordering=%v",
						result.Score*100, result.KeywordPass, result.OrderingPass)
					t.Logf("Expected keywords (any of): %v", f.Evaluation.ExpectedKeywords.AnyOf)
					t.Logf("Expected diagnosis: %s", f.Evaluation.ExpectedDiagnosis.Category)
					if len(resp.Text) > 500 {
						t.Logf("Response (truncated): %s...", resp.Text[:500])
					} else {
						t.Logf("Response: %s", resp.Text)
					}
				}
			}

			// 5. Remediation phase (opt-in via FAULTTEST_REMEDIATE=true).
			failedBeforeRemediation = t.Failed()
			if cfg.RemediateEnabled {
				remediationRan = true
				remediator := faultlib.NewRemediator(cfg)
				remediator.SetFaultStart(faultStart)
				// Gate approvals name the connection string this fault's own
				// triage used (agent_conn_override), or the gateway refuses them.
				remediator.SetFault(f)
				// A point-in-time fault's recovery target is its inject script's
				// own output; the Remediator approves the gate with it (and with
				// nothing for any other fault).
				if err := remediator.SetPITR(f, cycle.InjectOutput); err != nil {
					t.Fatalf("Point-in-time target: %v", err)
				}
				switch {
				case resp.Status == "pending_gate":
					// Triage ended at an escalation gate (e.g. sysadmin cross-domain hand-off).
					// Drive gate approval so the downstream chain actually runs. Calling Remediate
					// directly here would bypass the gate and leave a dangling pending_gate run.
					gate := &faultlib.ApproveRunResponse{
						RunID:              resp.RunID,
						Status:             resp.Status,
						EscalationTarget:   resp.EscalationTarget,
						TransitionTarget:   resp.TransitionTarget,
						EscalationFindings: resp.EscalationFindings,
						ConfidenceWarning:  resp.ConfidenceWarning,
						GateReason:         resp.GateReason,
					}
					if err := remediator.RunGateLoop(faultCtx, gate); err != nil {
						t.Logf("Gate loop: %v", err)
					}
					verifyGatewayRemediation(t, faultCtx, remediator, f, "gate_loop")
					if f.PITR != nil {
						verifyRecoveryTrail(t, cfg, faultTraceID, resp.RunID, faultStart)
					}
				case resp.ChainedRunID != "":
					// Gateway already auto-chained remediation inline.
					t.Logf("Remediation auto-chained by gateway (run=%s)", resp.ChainedRunID)
					verifyGatewayRemediation(t, faultCtx, remediator, f, "auto_chain")
				case f.PITR != nil:
					// A point-in-time fault is only recovered through its gate: a
					// triage that ended without one (the model never got a plan, or
					// found none feasible) recovered nothing, however well its text
					// scored. Found 2026-11-03: a run whose plan tool was never
					// successfully called passed at 85% with the table still gone.
					t.Errorf("Remediation: the triage ended with status %q and no gate, so no point-in-time restore ran (run=%s)", resp.Status, resp.RunID)
				case f.Remediation.PlaybookID != "" || f.Remediation.AgentPrompt != "":
					t.Log("Running remediation...")
					remResult := remediator.Remediate(faultCtx, f, resp.RunID)
					if remResult.Err != nil {
						t.Errorf("Remediation failed: %v", remResult.Err)
					} else {
						t.Logf("Remediation: method=%s, recovered_in=%.1fs, score=%.2f",
							remResult.Method, remResult.RecoveryTimeSecs, remResult.Score)
					}
				}
			}
		})
		switch {
		case wasSkipped:
			skipped++
		case ok:
			passed++
		default:
			failed++
		}
	}
	t.Logf("=== SUMMARY: %d/%d passed, %d failed, %d skipped ===",
		passed, len(failures), failed, skipped)
}

// verifyGatewayRemediation checks the outcome of remediation the gateway ran
// (an auto-chained hop, or the chain a gate approval started) with the
// fault's verify_sql. Only faults that declare one are checked: for the rest,
// "SELECT 1" would add little and could fail faults whose chain legitimately
// stops at a human.
func verifyGatewayRemediation(t *testing.T, ctx context.Context, remediator *faultlib.Remediator, f faultlib.Failure, method string) {
	t.Helper()
	if f.Remediation.VerifySQL == "" {
		return
	}
	res := remediator.VerifyRecovery(ctx, f, method)
	if res.Err != nil {
		t.Errorf("Remediation (%s) did not verify: %v", method, res.Err)
		return
	}
	t.Logf("Remediation verified: method=%s, recovered_in=%.1fs, score=%.2f", method, res.RecoveryTimeSecs, res.Score)
}

// verifyRecoveryTrail checks that a point-in-time restore left its whole
// decision in the audit trail: plan, gate, execution and outcome, the objectives
// in force, no password, and a chain that still verifies. The outcome is written
// by the gateway after the run completes, so the trail is given a moment to
// settle before what is missing is called missing.
func verifyRecoveryTrail(t *testing.T, cfg *faultlib.HarnessConfig, traceID, runID string, since time.Time) {
	t.Helper()
	problems := faultlib.AwaitRecoveryTrail(cfg.AuditURL, cfg.GatewayAPIKey, []string{traceID, runID}, since, faultlib.RecoveryTrailWait, 2*time.Second)
	if len(problems) == 0 {
		t.Log("Recovery decision trail: plan, gate, execution and outcome recorded; chain verifies")
		return
	}
	for _, p := range problems {
		t.Errorf("Recovery decision trail: %s", p)
	}
}

// TestDatabaseFailures runs only database category failures.
func TestDatabaseFailures(t *testing.T) {
	cfg := loadConfigFromEnv()

	if cfg.DBAgentURL == "" {
		t.Skip("FAULTTEST_DB_AGENT_URL not set")
	}
	if cfg.ConnStr == "" {
		t.Skip("FAULTTEST_CONN_STR not set")
	}
	if !isAgentReachable(cfg.DBAgentURL) {
		t.Skipf("Database agent not reachable at %s", cfg.DBAgentURL)
	}

	// Override categories to only test database.
	cfg.Categories = []string{"database"}

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	failures := faultlib.FilterFailures(catalog, cfg)
	t.Logf("Found %d database failures", len(failures))

	for _, f := range failures {
		t.Logf("  - %s: %s", f.ID, f.Name)
	}
}

// TestKubernetesFailures runs only kubernetes category failures.
func TestKubernetesFailures(t *testing.T) {
	cfg := loadConfigFromEnv()

	if cfg.K8sAgentURL == "" {
		t.Skip("FAULTTEST_K8S_AGENT_URL not set")
	}
	if cfg.KubeContext == "" {
		t.Skip("FAULTTEST_KUBE_CONTEXT not set")
	}
	if !isAgentReachable(cfg.K8sAgentURL) {
		t.Skipf("K8s agent not reachable at %s", cfg.K8sAgentURL)
	}

	// Override categories to only test kubernetes.
	cfg.Categories = []string{"kubernetes"}

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	failures := faultlib.FilterFailures(catalog, cfg)
	t.Logf("Found %d kubernetes failures", len(failures))

	for _, f := range failures {
		t.Logf("  - %s: %s", f.ID, f.Name)
	}
}

// TestCatalogLoading verifies the catalog can be loaded and parsed.
func TestCatalogLoading(t *testing.T) {
	cfg := loadConfigFromEnv()

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	if catalog.Version != "1" {
		t.Errorf("Catalog version = %q, want %q", catalog.Version, "1")
	}

	if len(catalog.Failures) == 0 {
		t.Error("Catalog has no failures")
	}

	t.Logf("Catalog: version=%s, failures=%d", catalog.Version, len(catalog.Failures))

	// Count by category.
	categories := make(map[string]int)
	for _, f := range catalog.Failures {
		categories[f.Category]++
	}
	for cat, count := range categories {
		t.Logf("  %s: %d", cat, count)
	}
}

// TestEvaluatorSmokeTest verifies the evaluator works with sample responses.
func TestEvaluatorSmokeTest(t *testing.T) {
	cfg := loadConfigFromEnv()

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	// Test evaluator with a known-good response for db-max-connections.
	var f *faultlib.Failure
	for i := range catalog.Failures {
		if catalog.Failures[i].ID == "db-max-connections" {
			f = &catalog.Failures[i]
			break
		}
	}
	if f == nil {
		t.Skip("db-max-connections not in catalog")
	}

	// Simulate a good response.
	goodResponse := `The database is experiencing connection exhaustion.
	The max_connections limit has been reached. Current connections are at the limit.
	I used check_connection and get_connection_stats tools to diagnose this.
	Recommendation: Increase max_connections or implement connection pooling.`

	result := faultlib.Evaluate(*f, goodResponse)

	if !result.KeywordPass {
		t.Error("Expected keyword pass for good response")
	}
	if result.Score < 0.6 {
		t.Errorf("Expected score >= 0.6, got %.2f", result.Score)
	}

	t.Logf("Evaluator test: score=%.2f, passed=%v", result.Score, result.Passed)
}

// TestExternalModeInjection runs the subset of faults marked external_compat,
// injecting via SQL only (no Docker exec) and verifying agent diagnosis.
// Activated by FAULTTEST_EXTERNAL=true.
func TestExternalModeInjection(t *testing.T) {
	cfg := loadConfigFromEnv()

	if !cfg.External {
		t.Skip("FAULTTEST_EXTERNAL=true not set")
	}
	if cfg.ConnStr == "" {
		t.Skip("FAULTTEST_CONN_STR not set")
	}
	if cfg.DBAgentURL == "" {
		t.Skip("FAULTTEST_DB_AGENT_URL not set")
	}
	if !cfg.ViaGateway && !isAgentReachable(cfg.DBAgentURL) {
		t.Skipf("Database agent not reachable at %s", cfg.DBAgentURL)
	}

	catalog, err := faultlib.LoadCatalog(cfg.CatalogPath)
	if err != nil {
		t.Fatalf("Failed to load catalog: %v", err)
	}

	// Filter to external_compat database faults only (no k8s/SSH in external mode).
	cfg.Categories = []string{"database"}
	failures := faultlib.FilterFailures(catalog, cfg)
	if len(failures) == 0 {
		t.Skip("No external_compat database failures in catalog")
	}

	t.Logf("External mode: running %d external_compat database faults", len(failures))

	injector := faultlib.NewInjector(cfg)
	runner := faultlib.NewRunner(cfg)
	runID := fmt.Sprintf("%d", time.Now().UnixNano())

	for _, f := range failures {
		f := f
		t.Run(f.ID, func(t *testing.T) {
			ctx := context.Background()
			origConn := cfg.ConnStr

			if err := faultlib.CaptureSnapshots(ctx, cfg, f); err != nil {
				t.Fatalf("Snapshot before injection: %v", err)
			}
			t.Logf("Injecting (external mode): %s", f.Name)
			faultTraceID := "gotest-" + runID + "-" + f.ID
			cycle := faultlib.RunFaultCycle(ctx, injector, runner, f, faultTraceID, func() {
				cfg.ConnStr = origConn
			})
			if cycle.InjectErr != nil {
				if cycle.TeardownErr != nil {
					t.Errorf("External teardown failed: %v", cycle.TeardownErr)
				}
				t.Fatalf("External inject failed: %v", cycle.InjectErr)
			}

			// Injection succeeded — no remediation phase in this test, so
			// teardown can simply be deferred to the end of the subtest
			// (registered only now, not unconditionally before
			// RunFaultCycle, to avoid a double teardown on the failure path
			// above, which already tore down internally).
			defer func() {
				cfg.ConnStr = origConn
				if err := faultlib.TeardownFault(injector, f); err != nil {
					t.Errorf("External teardown failed: %v", err)
				}
			}()

			resp := cycle.Response
			if resp.Error != nil {
				t.Fatalf("Agent call failed: %v", resp.Error)
			}
			for _, w := range resp.Warnings {
				t.Logf("Gateway warning: %s", w)
			}

			result := faultlib.Evaluate(f, resp.Text)

			// See the identical gate above (first Evaluate call site in this
			// file) for the full explanation.
			if cfg.ViaGateway {
				if sig := f.Evaluation.ExpectedDiagnosis.ObjectiveEvidenceSignal; sig != "" {
					coverageGap, unconfirmed := faultlib.ClassifyEvidenceGate(sig, resp.ObjectiveEvidenceSignals, resp.ObjectiveEvidenceConfirmed)
					switch {
					case coverageGap:
						result.Passed = false
						t.Logf("EVIDENCE COVERAGE GAP: expected signal %q never fired — agent's tool calls never reached this evidence path — failing regardless of keyword/category score", sig)
					case unconfirmed:
						result.Passed = false
						t.Logf("EVIDENCE REQUIRED: expected signal %q fired but was not confirmed — failing regardless of keyword/category score", sig)
					}
				}
			}

			t.Logf("score=%.0f%%, keywords=%v, diagnosis=%v",
				result.Score*100, result.KeywordPass, result.DiagnosisPass)

			if !result.Passed && !f.GovernanceGap {
				t.Errorf("Evaluation failed: score=%.0f%%", result.Score*100)
				t.Logf("Response: %.500s", resp.Text)
			}
		})
	}
}

// isAgentReachable checks if an agent's health endpoint responds.
func isAgentReachable(baseURL string) bool {
	cardURL := strings.TrimSuffix(baseURL, "/") + "/.well-known/agent-card.json"

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cardURL, nil)
	if err != nil {
		return false
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode == http.StatusOK
}
