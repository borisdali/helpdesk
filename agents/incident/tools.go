package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"

	"helpdesk/agentutil"
	"helpdesk/internal/audit"
	"helpdesk/internal/policy"
)

// toolAuditor records tool execution events to the audit store.
// Set during initialization when auditing is enabled.
var toolAuditor *audit.ToolAuditor

// policyEnforcer gates create_incident_bundle (this agent's one
// ActionWrite-classified tool) — set during initialization when a policy
// engine is configured. Was entirely absent until 2026-09-30: found live
// that main.go hardcoded its own governance log line to "policy": false
// rather than reading cfg.PolicyEnabled, and this package had no
// PolicyEnforcer/CheckTool call anywhere — HELPDESK_POLICY_ENABLED/
// HELPDESK_POLICY_FILE were silently ignored regardless of what an operator
// set them to. Mirrors agents/database and agents/sysadmin's own
// policyEnforcer pattern.
var policyEnforcer *agentutil.PolicyEnforcer

// currentTraceStore holds the active trace ID for each A2A request.
// Set during initialization and shared with ServeWithTracing.
var currentTraceStore *audit.CurrentTraceStore

// --- Command helpers ---

// runPsql executes a psql command. Tests can replace this variable.
var runPsql = runPsqlExec

func runPsqlExec(ctx context.Context, connStr string, query string) (string, error) {
	args := []string{"-c", query, "-x"}
	if connStr != "" {
		args = append([]string{connStr}, args...)
	}
	cmd := exec.CommandContext(ctx, "psql", args...)
	cmd.Env = append(os.Environ(), "PGCONNECT_TIMEOUT=10")
	output, err := cmd.CombinedOutput()
	if err != nil {
		out := strings.TrimSpace(string(output))
		if out == "" {
			out = "(no output from psql)"
		}
		slog.Error("psql command failed", "err", err, "output", out)
		return "", fmt.Errorf("psql failed: %v\nOutput: %s", err, out)
	}
	return string(output), nil
}

// runKubectl executes a kubectl command. Tests can replace this variable.
var runKubectl = runKubectlExec

func runKubectlExec(ctx context.Context, kubeContext string, args ...string) (string, error) {
	prefix := []string{"--request-timeout=10s"}
	if kubeContext != "" {
		prefix = append(prefix, "--context", kubeContext)
	}
	args = append(prefix, args...)
	cmd := exec.CommandContext(ctx, "kubectl", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		out := strings.TrimSpace(string(output))
		if out == "" {
			out = "(no output from kubectl)"
		}
		slog.Error("kubectl command failed", "args", args, "err", err, "output", out)
		return "", fmt.Errorf("kubectl failed: %v\nOutput: %s", err, out)
	}
	return string(output), nil
}

// runCommand executes a generic command. Tests can replace this variable.
var runCommand = runCommandExec

func runCommandExec(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		out := strings.TrimSpace(string(output))
		if out == "" {
			out = "(no output)"
		}
		slog.Error("command failed", "cmd", name, "args", args, "err", err, "output", out)
		return "", fmt.Errorf("%s failed: %v\nOutput: %s", name, err, out)
	}
	return string(output), nil
}

// --- Layer collectors ---
// Each returns (filename→content, errors).

func collectDatabaseLayer(ctx context.Context, connStr string) (map[string]string, []string) {
	files := make(map[string]string)
	var errs []string

	queries := []struct {
		filename string
		query    string
	}{
		{"version.txt", "SELECT version(), current_database(), current_user, inet_server_addr(), inet_server_port();"},
		{"databases.txt", `SELECT
			d.datname as database,
			pg_size_pretty(pg_database_size(d.datname)) as size,
			pg_catalog.pg_get_userbyid(d.datdba) as owner,
			pg_catalog.pg_encoding_to_char(d.encoding) as encoding,
			d.datcollate as collation,
			d.datconnlimit as connection_limit,
			CASE WHEN pg_is_in_recovery() THEN 'Yes' ELSE 'No' END as in_recovery
		FROM pg_database d
		WHERE d.datistemplate = false
		ORDER BY pg_database_size(d.datname) DESC;`},
		{"active_connections.txt", `SELECT
			pid, usename as user, datname as database, client_addr, state,
			wait_event_type, wait_event,
			EXTRACT(EPOCH FROM (now() - query_start))::int as query_seconds,
			LEFT(query, 200) as query_preview
		FROM pg_stat_activity
		WHERE pid != pg_backend_pid() AND state != 'idle'
		ORDER BY query_start ASC NULLS LAST
		LIMIT 100;`},
		{"connection_stats.txt", `SELECT
			datname as database,
			COUNT(*) as total_connections,
			COUNT(*) FILTER (WHERE state = 'active') as active,
			COUNT(*) FILTER (WHERE state = 'idle') as idle,
			COUNT(*) FILTER (WHERE state = 'idle in transaction') as idle_in_transaction,
			COUNT(*) FILTER (WHERE wait_event_type = 'Lock') as waiting_on_lock,
			(SELECT setting::int FROM pg_settings WHERE name = 'max_connections') as max_connections
		FROM pg_stat_activity
		GROUP BY datname
		ORDER BY total_connections DESC;`},
		{"database_stats.txt", `SELECT
			datname as database, numbackends as connections,
			xact_commit as commits, xact_rollback as rollbacks,
			blks_read as blocks_read, blks_hit as cache_hits,
			ROUND(100.0 * blks_hit / NULLIF(blks_read + blks_hit, 0), 2) as cache_hit_ratio,
			tup_returned as rows_returned, tup_fetched as rows_fetched,
			tup_inserted as rows_inserted, tup_updated as rows_updated, tup_deleted as rows_deleted,
			conflicts, deadlocks
		FROM pg_stat_database
		WHERE datname NOT LIKE 'template%'
		ORDER BY numbackends DESC;`},
		{"config_params.txt", `SELECT name, setting, unit, short_desc
		FROM pg_settings
		WHERE name IN (
			'max_connections', 'shared_buffers', 'effective_cache_size',
			'work_mem', 'maintenance_work_mem', 'wal_level',
			'max_wal_senders', 'max_replication_slots', 'hot_standby',
			'listen_addresses', 'port', 'log_min_duration_statement',
			'statement_timeout', 'lock_timeout', 'idle_in_transaction_session_timeout'
		)
		ORDER BY name;`},
		{"replication_status.txt", `SELECT
			CASE WHEN pg_is_in_recovery() THEN 'Replica' ELSE 'Primary' END as role,
			pg_is_in_recovery() as is_in_recovery;
		SELECT client_addr, usename as user, application_name, state, sync_state,
			pg_wal_lsn_diff(sent_lsn, write_lsn) as write_lag_bytes,
			pg_wal_lsn_diff(sent_lsn, flush_lsn) as flush_lag_bytes,
			pg_wal_lsn_diff(sent_lsn, replay_lsn) as replay_lag_bytes
		FROM pg_stat_replication;
		SELECT slot_name, slot_type, active,
			pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) as lag_bytes
		FROM pg_replication_slots;`},
		{"locks.txt", `SELECT
			blocked_locks.pid AS blocked_pid,
			blocked_activity.usename AS blocked_user,
			blocking_locks.pid AS blocking_pid,
			blocking_activity.usename AS blocking_user,
			blocked_activity.query AS blocked_query,
			blocking_activity.query AS blocking_query
		FROM pg_catalog.pg_locks blocked_locks
		JOIN pg_catalog.pg_stat_activity blocked_activity ON blocked_activity.pid = blocked_locks.pid
		JOIN pg_catalog.pg_locks blocking_locks
			ON blocking_locks.locktype = blocked_locks.locktype
			AND blocking_locks.database IS NOT DISTINCT FROM blocked_locks.database
			AND blocking_locks.relation IS NOT DISTINCT FROM blocked_locks.relation
			AND blocking_locks.page IS NOT DISTINCT FROM blocked_locks.page
			AND blocking_locks.tuple IS NOT DISTINCT FROM blocked_locks.tuple
			AND blocking_locks.virtualxid IS NOT DISTINCT FROM blocked_locks.virtualxid
			AND blocking_locks.transactionid IS NOT DISTINCT FROM blocked_locks.transactionid
			AND blocking_locks.classid IS NOT DISTINCT FROM blocked_locks.classid
			AND blocking_locks.objid IS NOT DISTINCT FROM blocked_locks.objid
			AND blocking_locks.objsubid IS NOT DISTINCT FROM blocked_locks.objsubid
			AND blocking_locks.pid != blocked_locks.pid
		JOIN pg_catalog.pg_stat_activity blocking_activity ON blocking_activity.pid = blocking_locks.pid
		WHERE NOT blocked_locks.granted;`},
		{"table_stats.txt", `SELECT
			schemaname, relname as table_name,
			pg_size_pretty(pg_total_relation_size(relid)) as total_size,
			n_live_tup as live_rows, n_dead_tup as dead_rows,
			ROUND(100.0 * n_dead_tup / NULLIF(n_live_tup + n_dead_tup, 0), 2) as dead_ratio,
			last_vacuum, last_autovacuum, last_analyze, last_autoanalyze,
			seq_scan, idx_scan
		FROM pg_stat_user_tables
		ORDER BY pg_total_relation_size(relid) DESC
		LIMIT 30;`},
	}

	for _, q := range queries {
		output, err := runPsql(ctx, connStr, q.query)
		if err != nil {
			errs = append(errs, fmt.Sprintf("database/%s: %v", q.filename, err))
			files[q.filename] = fmt.Sprintf("ERROR: %v", err)
		} else {
			files[q.filename] = output
		}
	}

	return files, errs
}

func collectKubernetesLayer(ctx context.Context, kubeContext, namespace string) (map[string]string, []string) {
	files := make(map[string]string)
	var errs []string

	commands := []struct {
		filename string
		args     []string
	}{
		{"pods.txt", []string{"get", "pods", "-o", "wide", "-n", namespace}},
		{"pods_all.txt", []string{"get", "pods", "-o", "wide", "--all-namespaces"}},
		{"services.txt", []string{"get", "svc", "-o", "wide", "-n", namespace}},
		{"endpoints.txt", []string{"get", "endpoints", "-o", "wide", "-n", namespace}},
		{"events.txt", []string{"get", "events", "--sort-by=.lastTimestamp", "-n", namespace}},
		{"nodes.txt", []string{"get", "nodes", "-o", "wide"}},
		{"top_nodes.txt", []string{"top", "nodes"}},
		{"top_pods.txt", []string{"top", "pods", "-n", namespace}},
	}

	for _, c := range commands {
		output, err := runKubectl(ctx, kubeContext, c.args...)
		if err != nil {
			errs = append(errs, fmt.Sprintf("kubernetes/%s: %v", c.filename, err))
			files[c.filename] = fmt.Sprintf("ERROR: %v", err)
		} else {
			files[c.filename] = output
		}
	}

	return files, errs
}

func collectOSLayer(ctx context.Context) (map[string]string, []string) {
	files := make(map[string]string)
	var errs []string

	type osCmd struct {
		filename string
		name     string
		args     []string
	}

	var commands []osCmd
	if runtime.GOOS == "darwin" {
		commands = []osCmd{
			{"uname.txt", "uname", []string{"-a"}},
			{"uptime.txt", "uptime", nil},
			{"hostname.txt", "hostname", nil},
			// macOS top: -l <samples> for logging mode, -n <procs>, no -b flag.
			{"top.txt", "top", []string{"-l", "1", "-n", "20", "-s", "0"}},
			// macOS ps: --sort is a GNU extension; plain aux is sufficient.
			{"ps.txt", "ps", []string{"aux"}},
			// macOS has no `free`; vm_stat covers both free and vmstat.
			{"vm_stat.txt", "vm_stat", nil},
			{"sysctl.txt", "sysctl", []string{"-a"}},
			// dmesg requires sudo on macOS — skipped.
		}
	} else {
		commands = []osCmd{
			{"uname.txt", "uname", []string{"-a"}},
			{"uptime.txt", "uptime", nil},
			{"hostname.txt", "hostname", nil},
			{"top.txt", "top", []string{"-b", "-n", "1"}},
			{"ps.txt", "ps", []string{"aux", "--sort=-pcpu"}},
			{"free.txt", "free", []string{"-h"}},
			{"vmstat.txt", "vmstat", []string{"1", "3"}},
			{"dmesg.txt", "dmesg", []string{"--time-format=iso", "-T"}},
			{"sysctl.txt", "sysctl", []string{"-a"}},
		}
	}

	for _, c := range commands {
		output, err := runCommand(ctx, c.name, c.args...)
		if err != nil {
			errs = append(errs, fmt.Sprintf("os/%s: %v", c.filename, err))
			files[c.filename] = fmt.Sprintf("ERROR: %v", err)
		} else {
			files[c.filename] = output
		}
	}

	return files, errs
}

func collectStorageLayer(ctx context.Context) (map[string]string, []string) {
	files := make(map[string]string)
	var errs []string

	type storageCmd struct {
		filename string
		name     string
		args     []string
	}

	var commands []storageCmd
	if runtime.GOOS == "darwin" {
		commands = []storageCmd{
			{"df.txt", "df", []string{"-h"}},
			{"df_inodes.txt", "df", []string{"-i"}},
			{"mount.txt", "mount", nil},
			// macOS has no lsblk; diskutil list gives equivalent disk inventory.
			{"diskutil.txt", "diskutil", []string{"list"}},
			// macOS iostat: -x is Linux-only; -c <count> -w <wait> is the macOS syntax.
			{"iostat.txt", "iostat", []string{"-c", "3", "-w", "1"}},
		}
	} else {
		commands = []storageCmd{
			{"df.txt", "df", []string{"-h"}},
			{"df_inodes.txt", "df", []string{"-i"}},
			{"mount.txt", "mount", nil},
			{"lsblk.txt", "lsblk", []string{"-f"}},
			{"iostat.txt", "iostat", []string{"-x", "1", "3"}},
		}
	}

	for _, c := range commands {
		output, err := runCommand(ctx, c.name, c.args...)
		if err != nil {
			errs = append(errs, fmt.Sprintf("storage/%s: %v", c.filename, err))
			files[c.filename] = fmt.Sprintf("ERROR: %v", err)
		} else {
			files[c.filename] = output
		}
	}

	return files, errs
}

// --- Tool definition ---

// CreateIncidentBundleArgs defines arguments for the create_incident_bundle tool.
type CreateIncidentBundleArgs struct {
	InfraKey              string `json:"infra_key,omitempty" jsonschema:"Identifier for the infrastructure being diagnosed (e.g., 'global-corp-db'). Defaults to 'unknown'."`
	Description           string `json:"description,omitempty" jsonschema:"Brief description of the incident or reason for the bundle. Defaults to 'Diagnostic bundle'."`
	ConnectionString      string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string for database layer collection. If empty, database layer is skipped."`
	K8sContext            string `json:"k8s_context,omitempty" jsonschema:"Kubernetes context for k8s layer collection. If empty, k8s layer is skipped."`
	K8sNamespace          string `json:"k8s_namespace,omitempty" jsonschema:"Kubernetes namespace for k8s commands. Defaults to 'default'."`
	CallbackURL           string `json:"callback_url,omitempty" jsonschema:"Optional HTTP(S) URL. When set, the agent POSTs the IncidentBundleResult JSON to this URL after the bundle is created. Best-effort: failures are logged but do not affect the tool result."`
	Outcome               string `json:"outcome,omitempty" jsonschema:"Incident outcome: 'resolved', 'escalated', or '' (still investigating). When 'resolved' or 'escalated' and HELPDESK_GATEWAY_URL is set, a playbook draft is automatically synthesized from the audit trace and saved to the vault as an inactive draft."`
	SeriesID              string `json:"series_id,omitempty" jsonschema:"Optional existing Playbook series ID to pin the synthesized draft to (e.g. 'pbs_vacuum_triage'), so the draft improves that series instead of starting a new one. Only used when a draft is generated (see outcome)."`
	GeneratePlaybookDraft bool   `json:"generate_playbook_draft,omitempty" jsonschema:"Deprecated: set outcome='resolved' instead. When true, requests a playbook draft from the gateway's from-trace endpoint using the current audit trace."`
	IncidentID            string `json:"incident_id,omitempty" jsonschema:"Optional aiHelpDesk incidents-table ID (e.g. 'inc_a1b2c3d4'), supplied by the gateway when this bundle is being created for a tracked incident. When set, the resulting bundle_path is PATCHed onto that incidents row via auditd instead of being recorded in the local incidents.json index."`
}

// IncidentBundleResult is the output of create_incident_bundle.
type IncidentBundleResult struct {
	IncidentID string   `json:"incident_id"`
	BundlePath string   `json:"bundle_path"`
	Timestamp  string   `json:"timestamp"`
	Layers     []string `json:"layers"`
	Errors     []string `json:"errors,omitempty"`
	// PlaybookDraft is a synthesized playbook YAML generated from the audit trace.
	// Populated when outcome='resolved'/'escalated' and HELPDESK_GATEWAY_URL is set,
	// or when generate_playbook_draft=true (deprecated).
	PlaybookDraft string `json:"playbook_draft,omitempty"`
	// PlaybookID is the ID of the persisted draft playbook saved to the vault,
	// when the gateway's auditd integration is configured. Operators can activate
	// this draft with POST /api/v1/fleet/playbooks/{id}/activate.
	PlaybookID string `json:"playbook_id,omitempty"`
}

// createIncidentBundleTool is the ADK/LLM-mediated tool wrapper — required by
// functiontool.New's Func[TArgs, TResults] signature, which is hardcoded to
// agent.ToolContext. createIncidentBundleImpl below (plain context.Context)
// holds the actual logic and is also called directly from the direct-tool
// registry (NewIncidentDirectRegistry), same split already established in
// agents/database/tools.go (see checkConnectionImpl/checkConnectionTool).
func createIncidentBundleTool(ctx agent.ToolContext, args CreateIncidentBundleArgs) (IncidentBundleResult, error) {
	return createIncidentBundleImpl(ctx, args)
}

func createIncidentBundleImpl(ctx context.Context, args CreateIncidentBundleArgs) (IncidentBundleResult, error) {
	start := time.Now()
	now := start
	incidentID := generateShortID()

	if args.InfraKey == "" {
		args.InfraKey = "unknown"
	}
	if args.Description == "" {
		args.Description = "Diagnostic bundle"
	}

	if policyEnforcer != nil {
		policyCtx := agentutil.WithToolName(ctx, "create_incident_bundle")
		if err := policyEnforcer.CheckTool(policyCtx, "incident", args.InfraKey,
			policy.ActionWrite, nil, "create incident bundle: "+args.Description, nil); err != nil {
			slog.Warn("policy denied incident bundle creation", "infra_key", args.InfraKey, "err", err)
			return IncidentBundleResult{}, err
		}
	}

	namespace := args.K8sNamespace
	if namespace == "" {
		namespace = "default"
	}

	outputDir := os.Getenv("HELPDESK_INCIDENT_DIR")
	if outputDir == "" {
		outputDir = "."
	}

	slog.Info("creating incident bundle",
		"incident_id", incidentID,
		"infra_key", args.InfraKey,
		"description", args.Description,
	)

	layers := make(map[string]map[string]string)
	var collectedLayers []string
	var allErrors []string

	// Database layer
	if args.ConnectionString != "" {
		slog.Info("collecting database layer", "incident_id", incidentID)
		files, errs := collectDatabaseLayer(ctx, args.ConnectionString)
		layers["database"] = files
		collectedLayers = append(collectedLayers, "database")
		allErrors = append(allErrors, errs...)
	}

	// The facts about the database, read by the same allowlisted query that reads a clone. Never from the text files above.
	var facts *audit.SourceFacts
	if args.ConnectionString != "" {
		f, err := collectSourceFacts(ctx, args.ConnectionString)
		if err != nil {
			allErrors = append(allErrors, fmt.Sprintf("source facts: %v", err))
		} else {
			facts = f
		}
	}

	// Kubernetes layer
	if args.K8sContext != "" {
		slog.Info("collecting kubernetes layer", "incident_id", incidentID)
		files, errs := collectKubernetesLayer(ctx, args.K8sContext, namespace)
		layers["kubernetes"] = files
		collectedLayers = append(collectedLayers, "kubernetes")
		allErrors = append(allErrors, errs...)
	}

	// OS layer (always collected)
	slog.Info("collecting os layer", "incident_id", incidentID)
	{
		files, errs := collectOSLayer(ctx)
		layers["os"] = files
		collectedLayers = append(collectedLayers, "os")
		allErrors = append(allErrors, errs...)
	}

	// Storage layer (always collected)
	slog.Info("collecting storage layer", "incident_id", incidentID)
	{
		files, errs := collectStorageLayer(ctx)
		layers["storage"] = files
		collectedLayers = append(collectedLayers, "storage")
		allErrors = append(allErrors, errs...)
	}

	var traceID string
	if currentTraceStore != nil {
		traceID = currentTraceStore.Get()
	}
	manifest := Manifest{
		IncidentID:  incidentID,
		InfraKey:    args.InfraKey,
		Description: args.Description,
		Timestamp:   now,
		Layers:      collectedLayers,
		Errors:      allErrors,
		TraceID:     traceID,

		BundleFormat:    BundleFormatStructured,
		HostLayersScope: HostLayersIncidentAgentMachine,
	}

	// The structured files go in the bundle with a digest each in the manifest, so that a bundle sent to someone who cannot reach the
	// database carries what a program may read of it. The incident record keeps its own copy, for the customer's use.
	structured := map[string][]byte{}
	if facts != nil {
		// The digest of the bundle file cannot be inside the file it is the digest of: the copy in the bundle has none.
		inBundle := *facts
		inBundle.BundleSHA256 = ""
		data, err := json.MarshalIndent(inBundle, "", "  ")
		if err != nil {
			manifest.Errors = append(manifest.Errors, fmt.Sprintf("source facts: could not be written into the bundle: %v", err))
		} else {
			const factsPath = "facts/source_facts.json"
			structured[factsPath] = data
			sum := sha256.Sum256(data)
			manifest.Structured = append(manifest.Structured, StructuredFile{Path: factsPath, Kind: "source_facts",
				SchemaVersion: inBundle.Schema(), SHA256: hex.EncodeToString(sum[:])})
		}
	}

	bundlePath, err := assembleBundle(manifest, layers, structured, outputDir)
	if err != nil {
		return IncidentBundleResult{}, fmt.Errorf("failed to assemble tarball: %v", err)
	}

	// v0.29 incident-entity design, Phase 3 (see docs/INCIDENTS.md): when the
	// caller supplies a real incidents-table ID (the gateway does, for any
	// bundle it triggers), record bundle_path there instead of the local
	// incidents.json index — a durable, queryable record instead of a flat
	// file with no cross-reference to the audit trace. Callers with no
	// incidents-table awareness (a human hitting this tool directly, srebot's
	// existing flow) keep the legacy index untouched.
	if args.IncidentID != "" {
		if err := patchIncidentBundlePath(ctx, args.IncidentID, bundlePath); err != nil {
			slog.Warn("failed to record bundle_path on incidents table", "incident_id", args.IncidentID, "err", err)
			// Non-fatal: the tarball was already written successfully.
		}
		if facts != nil {
			if sum, err := fileSHA256(bundlePath); err == nil {
				facts.BundleSHA256 = sum
			}
			if err := doPatchIncident(ctx, os.Getenv("HELPDESK_AUDIT_URL"), os.Getenv("HELPDESK_AUDIT_API_KEY"), args.IncidentID,
				map[string]any{"source_facts": facts}); err != nil {
				slog.Warn("failed to record source facts on incidents table", "incident_id", args.IncidentID, "err", err)
			}
		}
	} else if err := appendToIndex(outputDir, manifest, bundlePath); err != nil {
		slog.Warn("failed to update incidents.json index", "err", err)
		// Non-fatal: the tarball was already written successfully.
	}

	slog.Info("incident bundle created",
		"incident_id", incidentID,
		"bundle_path", bundlePath,
		"layers", collectedLayers,
		"error_count", len(allErrors),
	)

	result := IncidentBundleResult{
		IncidentID: incidentID,
		BundlePath: bundlePath,
		Timestamp:  now.Format("20060102-150405"),
		Layers:     collectedLayers,
		Errors:     allErrors,
	}

	// Record tool execution to audit store.
	if toolAuditor != nil {
		resultJSON, _ := json.Marshal(result)
		toolAuditor.RecordToolCall(ctx, audit.ToolCall{
			Name: "create_incident_bundle",
			Parameters: map[string]any{
				"infra_key":   args.InfraKey,
				"description": args.Description,
				"layers":      result.Layers,
			},
		}, audit.ToolResult{Output: string(resultJSON)}, time.Since(start))
	}

	// Automatically generate a playbook draft when the incident is resolved or
	// escalated and the gateway is configured — no opt-in required.
	// Use the real audit trace ID (from the incoming A2A request) so that
	// from-trace can find the tool execution events we just recorded above.
	outcome := args.Outcome
	shouldGenerateDraft := args.GeneratePlaybookDraft ||
		(outcome == "resolved" || outcome == "escalated") && os.Getenv("HELPDESK_GATEWAY_URL") != ""
	if shouldGenerateDraft {
		if outcome == "" {
			outcome = "resolved"
		}
		traceID := incidentID // fallback when auditd is not configured
		if currentTraceStore != nil {
			if id := currentTraceStore.Get(); id != "" {
				traceID = id
			}
		}
		if draft, playbookID, err := requestPlaybookDraft(ctx, traceID, outcome, args.SeriesID); err != nil {
			slog.Warn("playbook draft generation failed", "incident_id", incidentID, "trace_id", traceID, "err", err)
		} else {
			result.PlaybookDraft = draft
			result.PlaybookID = playbookID
		}
	}

	if args.CallbackURL != "" {
		go postCallback(args.CallbackURL, result, incidentID)
	}

	return result, nil
}

// requestPlaybookDraft calls the gateway's from-trace endpoint to synthesize a
// playbook YAML draft from the current audit trace. The trace_id is the incident
// bundle ID (best-effort approximation when a real auditd trace is unavailable).
// Returns the draft YAML and the persisted playbook_id (empty when auditd is not
// configured on the gateway).
func requestPlaybookDraft(ctx context.Context, incidentID, outcome, seriesID string) (draft, playbookID string, err error) {
	return doPlaybookDraftRequest(context.Background(), os.Getenv("HELPDESK_GATEWAY_URL"), os.Getenv("HELPDESK_CLIENT_API_KEY"), incidentID, outcome, seriesID)
}

// doPlaybookDraftRequest performs the actual HTTP call to the from-trace endpoint.
// Extracted for testability (takes plain context.Context, explicit URL and API key).
// Thin wrapper around agentutil.RequestPlaybookDraft, shared with faulttest's
// own from-trace caller.
func doPlaybookDraftRequest(ctx context.Context, gatewayURL, apiKey, incidentID, outcome, seriesID string) (draft, playbookID string, err error) {
	return agentutil.RequestPlaybookDraft(ctx, gatewayURL, apiKey, incidentID, outcome, seriesID)
}

// postCallback POSTs the incident result to a callback URL. Best-effort: failures
// are logged but do not affect the tool result.
func postCallback(callbackURL string, result IncidentBundleResult, incidentID string) {
	body, err := json.Marshal(result)
	if err != nil {
		slog.Warn("callback: failed to marshal result", "incident_id", incidentID, "err", err)
		return
	}

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(callbackURL, "application/json", bytes.NewReader(body))
	if err != nil {
		slog.Warn("callback: POST failed", "incident_id", incidentID, "url", callbackURL, "err", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		slog.Warn("callback: non-success status", "incident_id", incidentID, "url", callbackURL, "status", resp.StatusCode)
		return
	}

	slog.Info("callback: delivered", "incident_id", incidentID, "url", callbackURL, "status", resp.StatusCode)
}

// generateShortID returns an 8-character hex string using crypto/rand.
func generateShortID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		// Fallback to timestamp if crypto/rand fails (should never happen).
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(b)
}

// --- Index file (incidents.json) ---

const indexFileName = "incidents.json"

// IndexEntry is one record in the incidents.json append-only log.
type IndexEntry struct {
	IncidentID  string   `json:"incident_id"`
	InfraKey    string   `json:"infra_key"`
	Description string   `json:"description"`
	Timestamp   string   `json:"timestamp"`
	BundlePath  string   `json:"bundle_path"`
	Layers      []string `json:"layers"`
	ErrorCount  int      `json:"error_count"`
}

// appendToIndex reads the existing incidents.json (if any), appends a new entry, and writes it back.
func appendToIndex(outputDir string, m Manifest, bundlePath string) error {
	indexPath := filepath.Join(outputDir, indexFileName)

	var entries []IndexEntry
	if data, err := os.ReadFile(indexPath); err == nil {
		if err := json.Unmarshal(data, &entries); err != nil {
			slog.Warn("incidents.json is corrupted, starting fresh", "err", err)
			entries = nil
		}
	}

	entries = append(entries, IndexEntry{
		IncidentID:  m.IncidentID,
		InfraKey:    m.InfraKey,
		Description: m.Description,
		Timestamp:   m.Timestamp.Format("20060102-150405"),
		BundlePath:  bundlePath,
		Layers:      m.Layers,
		ErrorCount:  len(m.Errors),
	})

	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal index: %v", err)
	}
	return os.WriteFile(indexPath, data, 0644)
}

// patchIncidentBundlePath PATCHes bundle_path onto an existing auditd
// incidents-table row (v0.29 incident-entity design, Phase 3). Uses
// HELPDESK_AUDIT_URL/HELPDESK_AUDIT_API_KEY directly — the same env vars
// already loaded via agentutil.MustLoadConfig for this agent's own tool-call
// auditing, read here the same way doPlaybookDraftRequest already reads
// HELPDESK_GATEWAY_URL/HELPDESK_CLIENT_API_KEY directly rather than
// threading cfg through.
func patchIncidentBundlePath(ctx context.Context, incidentID, bundlePath string) error {
	return doPatchIncidentBundlePath(ctx, os.Getenv("HELPDESK_AUDIT_URL"), os.Getenv("HELPDESK_AUDIT_API_KEY"), incidentID, bundlePath)
}

// doPatchIncidentBundlePath performs the actual HTTP call. Extracted for
// testability (takes plain context.Context, explicit URL and API key) —
// same pattern as doPlaybookDraftRequest above.
func doPatchIncidentBundlePath(ctx context.Context, auditURL, apiKey, incidentID, bundlePath string) error {
	return doPatchIncident(ctx, auditURL, apiKey, incidentID, map[string]any{"bundle_path": bundlePath})
}

// collectSourceFacts reads the facts about the database the bundle is about (audit.SourceFactsSQL, the same query that reads a
// clone), so that a clone can later be compared with what the source looked like when the incident happened.
func collectSourceFacts(ctx context.Context, connStr string) (*audit.SourceFacts, error) {
	out, err := runPsql(ctx, connStr, audit.SourceFactsSQL())
	if err != nil {
		return nil, err
	}
	return audit.ParseSourceFacts(out, time.Now())
}

// fileSHA256 is the digest of a file, to tie the facts to the bundle they were taken with.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// doPatchIncident sends a partial update of an incident to auditd.
func doPatchIncident(ctx context.Context, auditURL, apiKey, incidentID string, fields map[string]any) error {
	if auditURL == "" {
		return fmt.Errorf("HELPDESK_AUDIT_URL not set")
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return fmt.Errorf("marshal request: %w", err)
	}
	url := strings.TrimSuffix(auditURL, "/") + "/v1/incidents/" + incidentID
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("PATCH incidents: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("auditd returned %d: %s", resp.StatusCode, strings.TrimSpace(string(respBody)))
	}
	return nil
}

// --- list_incidents tool ---

// ListIncidentsArgs defines arguments for the list_incidents tool.
type ListIncidentsArgs struct{}

// ListIncidentsResult is the output of list_incidents.
type ListIncidentsResult struct {
	Incidents []IndexEntry `json:"incidents"`
}

func listIncidentsTool(ctx agent.ToolContext, args ListIncidentsArgs) (ListIncidentsResult, error) {
	outputDir := os.Getenv("HELPDESK_INCIDENT_DIR")
	if outputDir == "" {
		outputDir = "."
	}

	indexPath := filepath.Join(outputDir, indexFileName)
	data, err := os.ReadFile(indexPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ListIncidentsResult{}, nil
		}
		return ListIncidentsResult{}, fmt.Errorf("failed to read incidents index: %v", err)
	}

	var entries []IndexEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return ListIncidentsResult{}, fmt.Errorf("failed to parse incidents index: %v", err)
	}

	return ListIncidentsResult{Incidents: entries}, nil
}

// --- Tool registration ---

func createTools() ([]tool.Tool, error) {
	bundleTool, err := functiontool.New(functiontool.Config{
		Name:        "create_incident_bundle",
		Description: "Collect diagnostic data from database, Kubernetes, OS, and storage layers, then package everything into a timestamped .tar.gz bundle for vendor support.",
	}, createIncidentBundleTool)
	if err != nil {
		return nil, err
	}

	listTool, err := functiontool.New(functiontool.Config{
		Name:        "list_incidents",
		Description: "List all previously created incident bundles with their IDs, timestamps, infrastructure keys, and bundle file paths.",
	}, listIncidentsTool)
	if err != nil {
		return nil, err
	}

	return []tool.Tool{bundleTool, listTool}, nil
}

// --- Direct tool dispatch (bypasses the ADK/LLM layer) ---

func argsToStruct[T any](args map[string]any) (T, error) {
	var result T
	data, err := json.Marshal(args)
	if err != nil {
		return result, err
	}
	return result, json.Unmarshal(data, &result)
}

// NewIncidentDirectRegistry builds a DirectToolRegistry for create_incident_bundle,
// invoked via POST /tool/create_incident_bundle on this agent's HTTP server.
// This is what the gateway's auto-bundle trigger (v0.29 incident-entity design,
// Phase 3 — see docs/INCIDENTS.md) calls: a real, structured JSON result
// (crucially, bundle_path) rather than free-form LLM narration, which the
// gateway would otherwise have to parse out of prose unreliably.
func NewIncidentDirectRegistry() *agentutil.DirectToolRegistry {
	r := agentutil.NewDirectToolRegistry()
	r.Register("create_incident_bundle", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[CreateIncidentBundleArgs](args)
		if err != nil {
			return "", err
		}
		result, err := createIncidentBundleImpl(ctx, a)
		if err != nil {
			return "", err
		}
		out, err := json.Marshal(result)
		if err != nil {
			return "", err
		}
		return string(out), nil
	})
	return r
}
