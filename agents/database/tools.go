package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/adk/agent"

	"helpdesk/agentutil"
	"helpdesk/agentutil/retryutil"
	"helpdesk/internal/audit"
	"helpdesk/internal/evidence"
	"helpdesk/internal/infra"
	"helpdesk/internal/policy"
	"helpdesk/internal/psqlx"
)

// ephemeralDBs holds DB entries registered at runtime (e.g. by --auto-db faulttest runs).
// These supplement infraConfig and are consulted when infraConfig doesn't contain a match.
var (
	ephemeralDBsMu sync.RWMutex
	ephemeralDBs   = map[string]infra.DBServer{}
)

// patchEphemeralDB adds or replaces a DB entry in the ephemeral registry.
func patchEphemeralDB(serverID string, server infra.DBServer) {
	ephemeralDBsMu.Lock()
	defer ephemeralDBsMu.Unlock()
	ephemeralDBs[serverID] = server
	slog.Info("ephemeral DB registered", "server_id", serverID, "connection_string", server.ConnectionString)
}

// toolAuditor is set during initialization if auditing is enabled.
var toolAuditor *audit.ToolAuditor

// policyEnforcer is set during initialization for policy enforcement.
var policyEnforcer *agentutil.PolicyEnforcer

// auditBaseURL and auditAPIKey are set during initialization and used by
// read_uploaded_file to retrieve operator-uploaded files from auditd.
var auditBaseURL string
var auditAPIKey string

// currentTraceStore is set during initialization so snapshot tools can include
// the current trace ID when persisting results to the ToolResultStore.
var currentTraceStore *audit.CurrentTraceStore

// verifyRetryConfig controls the re-check retry loop for Level 2 post-mutation
// verification (cancel_query). Overridable in tests to use zero delays.
var verifyRetryConfig = retryutil.Default

// verifyTerminateConfig controls the re-check loop for terminate_connection
// Level 2. Uses a longer initial delay (5 s) because SIGTERM needs time to
// propagate before pg_stat_activity reflects the backend as gone.
// Overridable in tests to use zero delays.
var verifyTerminateConfig = retryutil.Config{
	MaxAttempts:  2,
	InitialDelay: 5 * time.Second,
	MaxDelay:     30 * time.Second,
}

// databaseInfo holds resolved database information for policy checks.
type databaseInfo struct {
	Name              string
	ConnectionStr     string
	Tags              []string
	Sensitivity       []string
	IsFromInfraConfig bool
}

// connStrCoreFields parses a libpq key=value connection string and returns only
// the non-sensitive, non-mode fields used for identity matching (host, port, dbname, user).
func connStrCoreFields(s string) map[string]string {
	skip := map[string]bool{
		"password": true, "sslpassword": true,
		"sslmode": true, "sslcert": true, "sslkey": true, "sslrootcert": true,
		"connect_timeout": true, "application_name": true,
	}
	fields := make(map[string]string)
	for _, part := range strings.Fields(s) {
		eq := strings.IndexByte(part, '=')
		if eq < 0 {
			continue
		}
		k := part[:eq]
		if !skip[k] {
			fields[k] = part[eq+1:]
		}
	}
	return fields
}

// connStrCoreFieldsMatch returns true when the infra connection string's core
// fields are a subset of (or equal to) the input's core fields.
func connStrCoreFieldsMatch(infraConn string, inputCore map[string]string) bool {
	infraCore := connStrCoreFields(infraConn)
	if len(infraCore) == 0 {
		return false
	}
	for k, v := range infraCore {
		if inputCore[k] != v {
			return false
		}
	}
	return true
}

// resolveDatabaseInfo resolves a connection string or database name to full info.
// Returns the resolved info and metadata for policy checks.
// When infraConfig is set and the database is not registered, returns an error
// (hard reject) so callers can fail before any tool execution.
func resolveDatabaseInfo(connStrOrName string) (databaseInfo, error) {
	connStrOrName = strings.TrimSpace(connStrOrName)

	// If it contains "=" it's already a connection string
	if strings.Contains(connStrOrName, "=") {
		// Extract dbname from connection string if present
		dbName := ""
		for _, part := range strings.Split(connStrOrName, " ") {
			if strings.HasPrefix(part, "dbname=") {
				dbName = strings.TrimPrefix(part, "dbname=")
				break
			}
		}

		// Reverse lookup: find which infraConfig entry has this connection string.
		// Compare core fields only (host/port/dbname/user) so that extra fields in
		// the input (password=, sslmode=) or in the infra entry do not break the match.
		if infraConfig != nil {
			inputCore := connStrCoreFields(connStrOrName)
			for id, db := range infraConfig.DBServers {
				slog.Debug("reverse lookup comparing", "id", id, "db_conn", db.ConnectionString, "input_conn", connStrOrName, "tags", db.Tags)
				if connStrCoreFieldsMatch(db.ConnectionString, inputCore) {
					slog.Debug("reverse resolved connection string to database", "id", id, "tags", db.Tags)
					return databaseInfo{
						Name:              id,
						ConnectionStr:     db.ResolvedConnectionString(),
						Tags:              db.Tags,
						Sensitivity:       db.Sensitivity,
						IsFromInfraConfig: true,
					}, nil
				}
			}
			// Exact match failed — try host field as an infra ID. Handles the case
			// where the LLM builds a DSN using the alias as the hostname
			// (e.g. host=pg-cluster-minkube) instead of the stored FQDN.
			inputHost := ""
			for _, part := range strings.Split(connStrOrName, " ") {
				if strings.HasPrefix(part, "host=") {
					inputHost = strings.TrimPrefix(part, "host=")
					break
				}
			}
			if inputHost != "" {
				if db, ok := infraConfig.DBServers[inputHost]; ok {
					slog.Debug("resolved connection string via host-as-infra-id", "id", inputHost)
					return databaseInfo{
						Name:              inputHost,
						ConnectionStr:     db.ResolvedConnectionString(),
						Tags:              db.Tags,
						Sensitivity:       db.Sensitivity,
						IsFromInfraConfig: true,
					}, nil
				}
			}
			// infraConfig is set but connection string not registered — check ephemeral registry.
			ephemeralDBsMu.RLock()
			for id, db := range ephemeralDBs {
				if db.ConnectionString == connStrOrName {
					ephemeralDBsMu.RUnlock()
					slog.Info("resolved connection string from ephemeral registry", "id", id)
					return databaseInfo{
						Name:              id,
						ConnectionStr:     db.ResolvedConnectionString(),
						Tags:              db.Tags,
						IsFromInfraConfig: true,
					}, nil
				}
			}
			ephemeralDBsMu.RUnlock()
			// Hard reject: not in infra config or ephemeral registry.
			known := make([]string, 0, len(infraConfig.DBServers))
			for id := range infraConfig.DBServers {
				known = append(known, id)
			}
			sort.Strings(known)
			return databaseInfo{}, fmt.Errorf(
				"database not registered in infrastructure config; "+
					"contact your IT administrator to add it. Known databases: %s",
				strings.Join(known, ", "))
		}

		slog.Warn("connection string not found in infraConfig; policy will evaluate with no tags",
			"connection_string", connStrOrName,
			"known_databases", 0,
		)
		return databaseInfo{
			Name:          dbName,
			ConnectionStr: connStrOrName,
			Tags:          nil, // No tags - connection string not in infraConfig
		}, nil
	}

	// If we have infrastructure config, try to look up the database name
	if infraConfig != nil {
		if db, ok := infraConfig.DBServers[connStrOrName]; ok {
			slog.Info("resolved database name to connection string", "name", connStrOrName)
			return databaseInfo{
				Name:              connStrOrName,
				ConnectionStr:     db.ResolvedConnectionString(),
				Tags:              db.Tags,
				Sensitivity:       db.Sensitivity,
				IsFromInfraConfig: true,
			}, nil
		}
		// Not a direct key match — check container_name as an alias. The infra
		// config schema records this explicitly (e.g. "test-pg" as the Docker
		// container for the "test-db" entry) and prompt context surfaces it to
		// the model, but until now no resolution path here actually recognized
		// it — a caller passing the container name literally (rather than
		// relying on the model to silently substitute the canonical key from
		// context) got a hard rejection below instead of a successful resolve.
		for id, db := range infraConfig.DBServers {
			if db.ContainerName != "" && db.ContainerName == connStrOrName {
				slog.Info("resolved container name to infra entry", "container_name", connStrOrName, "id", id)
				return databaseInfo{
					Name:              id,
					ConnectionStr:     db.ResolvedConnectionString(),
					Tags:              db.Tags,
					Sensitivity:       db.Sensitivity,
					IsFromInfraConfig: true,
				}, nil
			}
		}
		// infraConfig is set but name not registered — check ephemeral registry.
		ephemeralDBsMu.RLock()
		if db, ok := ephemeralDBs[connStrOrName]; ok {
			ephemeralDBsMu.RUnlock()
			slog.Info("resolved database name from ephemeral registry", "name", connStrOrName)
			return databaseInfo{
				Name:              connStrOrName,
				ConnectionStr:     db.ResolvedConnectionString(),
				Tags:              db.Tags,
				IsFromInfraConfig: true,
			}, nil
		}
		ephemeralDBsMu.RUnlock()
		// Hard reject: not in infra config or ephemeral registry.
		known := make([]string, 0, len(infraConfig.DBServers))
		for id := range infraConfig.DBServers {
			known = append(known, id)
		}
		sort.Strings(known)
		return databaseInfo{}, fmt.Errorf(
			"database %q not registered in infrastructure config; "+
				"contact your IT administrator to add it. Known databases: %s",
			connStrOrName, strings.Join(known, ", "))
	}

	// Dev mode: no infra config — return as-is
	return databaseInfo{
		Name:          connStrOrName,
		ConnectionStr: connStrOrName,
	}, nil
}

// CommandRunner abstracts command execution for testing.
type CommandRunner interface {
	Run(ctx context.Context, name string, args []string, env []string) (string, error)
}

// execRunner is the production implementation that calls os/exec.
type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args []string, env []string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// cmdRunner is the active command runner. Override in tests.
var cmdRunner CommandRunner = execRunner{}

// diagnosePsqlError examines psql output for common failure patterns and returns
// a clear, actionable error message alongside the raw output.
func diagnosePsqlError(output string) string {
	out := strings.ToLower(output)

	switch {
	case strings.Contains(out, "does not exist"):
		return "The requested database does not exist on this server. " +
			"Verify the 'dbname' in the connection string is correct, or create the database first (e.g., CREATE DATABASE <name>)."

	case strings.Contains(out, "connection refused"):
		return "Connection refused. The PostgreSQL server may not be running, " +
			"or the host/port in the connection string is wrong. " +
			"Check that the server is started and listening on the expected address and port."

	case strings.Contains(out, "could not translate host name"):
		return "The hostname in the connection string could not be resolved. " +
			"Check for typos in the 'host' parameter and ensure DNS is working."

	case strings.Contains(out, "password authentication failed"):
		return "Authentication failed. The username or password is incorrect. " +
			"Verify the 'user' and 'password' in the connection string and the server's pg_hba.conf."

	case strings.Contains(out, "no pg_hba.conf entry"):
		return "Connection rejected by pg_hba.conf. The server does not allow connections " +
			"from this host/user/database combination. Update pg_hba.conf and reload the server."

	case strings.Contains(out, "timeout expired"), strings.Contains(out, "could not connect"):
		return "Connection timed out. The server may be unreachable due to network issues, " +
			"firewall rules, or an incorrect host/port."

	case strings.Contains(out, "role") && strings.Contains(out, "does not exist"):
		return "The specified user role does not exist on this server. " +
			"Verify the 'user' in the connection string or create the role first."

	case strings.Contains(out, "ssl") && (strings.Contains(out, "unsupported") || strings.Contains(out, "required")):
		return "SSL configuration mismatch. The server and client disagree on SSL requirements. " +
			"Check the 'sslmode' parameter in the connection string."

	default:
		return ""
	}
}

// runPsql executes a psql command and returns the output.
// The provided ctx controls cancellation — if it expires, psql is killed.
// If connStr looks like a database name (no "=" sign), it will be resolved
// using the infrastructure config.
func runPsql(ctx context.Context, connStr string, query string) (string, error) {
	return runPsqlWithToolName(ctx, connStr, query, "")
}

// runPsqlWithToolName executes a psql command with auditing and policy enforcement.
// toolName is used for audit logging; if empty, a generic name is used.
// All callers that don't specify an action are read-only.
func runPsqlWithToolName(ctx context.Context, connStr string, query string, toolName string) (string, error) {
	return runPsqlAs(ctx, connStr, query, toolName, policy.ActionRead, "")
}

// runPsqlAs executes a psql command with explicit action class for policy enforcement.
// sessionPlan is optional free-text forwarded to the approver when approval is required
// (e.g. the output of formatConnectionPlan for terminate/cancel operations).
func runPsqlAs(ctx context.Context, connStr string, query string, toolName string, action policy.ActionClass, sessionPlan string) (string, error) {
	// Resolve database info for policy checks
	dbInfo, err := resolveDatabaseInfo(connStr)
	if err != nil {
		return "", err
	}

	// Check policy before executing
	if policyEnforcer != nil {
		note := sessionPlan
		if !dbInfo.IsFromInfraConfig {
			if note != "" {
				note += "\n\n"
			}
			note += "connection string not found in infraConfig; no tags available for policy matching"
		}
		// Carry the tool name in context for policy matching on ResourceMatch.Tool/ToolPattern.
		policyCtx := agentutil.WithToolName(ctx, toolName)
		if err := policyEnforcer.CheckDatabase(policyCtx, dbInfo.Name, action, dbInfo.Tags, note, dbInfo.Sensitivity); err != nil {
			slog.Warn("policy denied database access",
				"tool", toolName,
				"database", dbInfo.Name,
				"action", action,
				"tags", dbInfo.Tags,
				"from_infra_config", dbInfo.IsFromInfraConfig,
				"err", err)
			return "", fmt.Errorf("policy denied: %w", err)
		}
	}

	// Pre-execution blast-radius estimate for DELETE/UPDATE: run EXPLAIN to get
	// the query planner's row count before the mutation commits. Silently skipped
	// for non-DML statements or when EXPLAIN fails (post-execution check is the
	// backstop). The estimate may be imprecise — treat it as an order-of-magnitude
	// check.
	if policyEnforcer != nil && (action == policy.ActionWrite || action == policy.ActionDestructive) {
		if estRows, ok := estimateRowsAffected(ctx, dbInfo.ConnectionStr, query); ok {
			if preErr := policyEnforcer.CheckDatabaseResult(ctx, dbInfo.Name, action, dbInfo.Tags, agentutil.ToolOutcome{
				RowsAffected: estRows,
			}); preErr != nil {
				return "", fmt.Errorf("blast radius check (estimated %d rows): %w", estRows, preErr)
			}
		}
	}

	start := time.Now()
	connStr = dbInfo.ConnectionStr

	args := []string{"-w", "-c", query, "-x"}
	if connStr != "" {
		args = append([]string{connStr}, args...)
	}
	env := []string{
		"PGCONNECT_TIMEOUT=10",
		// Prevent diagnostic queries from blocking indefinitely on lock contention.
		// If a query cannot acquire a lock within 10s, PostgreSQL returns an error
		// ("canceling statement due to lock timeout") that the agent can reason about,
		// rather than the query hanging until the overall context deadline fires.
		"PGOPTIONS=-c lock_timeout=10000",
	}
	output, err := cmdRunner.Run(ctx, "psql", args, env)
	duration := time.Since(start)

	// Audit the tool execution
	if toolAuditor != nil && toolName != "" {
		var errMsg string
		if err != nil {
			errMsg = err.Error()
		}
		toolAuditor.RecordToolCall(ctx, audit.ToolCall{
			Name:       toolName,
			Parameters: map[string]any{"connection_string": maskPassword(connStr)},
			RawCommand: query,
		}, audit.ToolResult{
			Output: truncateForAudit(output, 500),
			Error:  errMsg,
		}, duration)
	}

	// Post-execution policy check: enforce blast-radius conditions using the
	// actual row count from the command tag (e.g. "DELETE 1500").
	if policyEnforcer != nil && err == nil {
		rowsAffected := parseRowsAffected(output)
		if postErr := policyEnforcer.CheckDatabaseResult(ctx, dbInfo.Name, action, dbInfo.Tags, agentutil.ToolOutcome{
			RowsAffected: rowsAffected,
			Err:          err,
		}); postErr != nil {
			return "", fmt.Errorf("policy denied after execution: %w", postErr)
		}
	}

	// Log successful tool execution at INFO level
	if err == nil && toolName != "" {
		slog.Info("tool ok", "name", toolName, "ms", duration.Milliseconds())
	}

	if err != nil {
		out := strings.TrimSpace(output)
		if out == "" {
			out = "(no output from psql)"
		}
		slog.Warn("psql command failed", "tool", toolName, "ms", duration.Milliseconds(), "err", err, "output", out)
		if ctx.Err() != nil {
			return "", fmt.Errorf("psql timed out or was cancelled: %v\nOutput: %s", ctx.Err(), out)
		}
		if diagnosis := diagnosePsqlError(out); diagnosis != "" {
			return "", fmt.Errorf("%s\n\nRaw error: %s", diagnosis, out)
		}
		return "", fmt.Errorf("psql failed: %v\nOutput: %s", err, out)
	}
	return output, nil
}

// maskPassword removes password from connection string for audit logging.
func maskPassword(connStr string) string {
	// Simple masking - replace password=xxx with password=***
	parts := strings.Split(connStr, " ")
	for i, part := range parts {
		if strings.HasPrefix(part, "password=") {
			parts[i] = "password=***"
		}
	}
	return strings.Join(parts, " ")
}

// truncateForAudit truncates a string for audit logging.
func truncateForAudit(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// parsePgFunctionResult parses the boolean result returned by pg_cancel_backend
// or pg_terminate_backend. These functions return a single-row SELECT with a
// boolean column aliased as "cancelled" or "terminated". psql always runs with
// -x (expanded mode), so each field appears as "column_name | value" on its
// own line. Returns 1 if the function succeeded (value is "t"), 0 otherwise.
func parsePgFunctionResult(output string) int {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		// In expanded psql output, the boolean column appears as:
		//   cancelled       | t
		//   terminated      | t
		if (strings.HasPrefix(line, "cancelled") || strings.HasPrefix(line, "terminated")) &&
			strings.Contains(line, "|") {
			parts := strings.SplitN(line, "|", 2)
			if len(parts) == 2 && strings.TrimSpace(parts[1]) == "t" {
				return 1
			}
		}
	}
	return 0
}

// parseTerminatedCount reads the integer value from a "terminated | N" line in
// psql expanded (-x) output. Used by terminate_idle_connections to extract the count
// of connections actually terminated so blast-radius policy can be enforced.
func parseTerminatedCount(output string) int {
	for _, line := range strings.Split(output, "\n") {
		if strings.Contains(line, "terminated") && strings.Contains(line, "|") {
			parts := strings.SplitN(line, "|", 2)
			if len(parts) == 2 {
				if n, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
					return n
				}
			}
		}
	}
	return 0
}

// parseRowsAffected extracts the number of rows affected from psql output.
// PostgreSQL command tags appear as standalone lines in the output:
//
//	DELETE 150
//	UPDATE 42
//	INSERT 0 5   (OID count followed by row count)
func parseRowsAffected(output string) int {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		for _, verb := range []string{"DELETE ", "UPDATE ", "INSERT "} {
			if strings.HasPrefix(line, verb) {
				parts := strings.Fields(line)
				if len(parts) >= 2 {
					// INSERT outputs "INSERT 0 N", others "VERB N"
					n, err := strconv.Atoi(parts[len(parts)-1])
					if err == nil {
						return n
					}
				}
			}
		}
	}
	return 0
}

// estimateRowsAffected runs EXPLAIN (FORMAT JSON) on a DELETE or UPDATE query
// and returns the query planner's estimated row count before the statement
// executes. Returns (0, false) if:
//   - the statement is not a DELETE or UPDATE
//   - psql returns an error (e.g. syntax error, connection failure)
//   - the EXPLAIN JSON cannot be parsed
//
// The estimate is approximate; callers should treat it as an order-of-magnitude
// check rather than an exact count. Uses -t -A flags for clean JSON output.
func estimateRowsAffected(ctx context.Context, connStr, query string) (int, bool) {
	upper := strings.ToUpper(strings.TrimSpace(query))
	if !strings.HasPrefix(upper, "DELETE") && !strings.HasPrefix(upper, "UPDATE") {
		return 0, false
	}
	args := []string{"-w", "-t", "-A", "-c", "EXPLAIN (FORMAT JSON) " + query}
	if connStr != "" {
		args = append([]string{connStr}, args...)
	}
	out, err := cmdRunner.Run(ctx, "psql", args, []string{"PGCONNECT_TIMEOUT=10", "PGOPTIONS=-c lock_timeout=10000"})
	if err != nil {
		return 0, false
	}
	var plans []struct {
		Plan struct {
			PlanRows int `json:"Plan Rows"`
		} `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &plans); err != nil || len(plans) == 0 {
		return 0, false
	}
	return plans[0].Plan.PlanRows, true
}

// ConnectionPlan holds the result of inspecting a database session before a
// destructive operation. It is returned by get_session_info and used as the
// pre-execution plan step inside terminate_connection and cancel_query.
type ConnectionPlan struct {
	PID               int
	User              string
	Database          string
	ClientAddr        string
	State             string // "idle", "active", "idle in transaction", ...
	StateDurationSecs int

	// Transaction state
	HasOpenTransaction bool
	OpenTxAgeSecs      int

	// Uncommitted-work signals — what would be rolled back on termination.
	// backend_xid IS NOT NULL is the definitive indicator that at least one
	// write has occurred; read-only transactions have a NULL xid and roll back
	// instantly. WAL bytes per backend are not exposed by PostgreSQL, so
	// transaction age is the primary proxy for rollback cost.
	HasWrites    bool     // false → read-only tx, rollback is instant
	TotalLocks   int      // all granted locks held by this backend
	RowLocks     int      // tuple-level (row-level) locks only
	LockedTables []string // table names with any lock held

	// Rollback time estimate (rule of thumb: 0.5× to 2× TX write duration).
	// Both fields are 0 when HasWrites is false.
	RollbackMinSecs int
	RollbackMaxSecs int

	// Context
	CurrentQuery string
}

// parseExpandedRow parses a single record from psql -x (expanded) output into
// a map of column → value. Handles multi-line values produced by long strings.
func parseExpandedRow(output string) map[string]string {
	result := make(map[string]string)
	var lastKey string
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		// Skip record separator lines: "-[ RECORD 1 ]---+---"
		if trimmed == "" || strings.HasPrefix(trimmed, "-[") {
			continue
		}
		idx := strings.Index(line, "|")
		if idx < 0 {
			continue
		}
		keyPart := strings.TrimSpace(line[:idx])
		val := strings.TrimSpace(line[idx+1:])
		if keyPart != "" {
			result[keyPart] = val
			lastKey = keyPart
		} else if lastKey != "" {
			// Continuation line for a multi-line value (psql wraps long strings).
			result[lastKey] += "\n" + val
		}
	}
	return result
}

// parseConnectionPlan builds a ConnectionPlan from the expanded psql output
// of inspectionQuery.
func parseConnectionPlan(pid int, output string) ConnectionPlan {
	row := parseExpandedRow(output)
	plan := ConnectionPlan{
		PID:        pid,
		User:       row["usename"],
		Database:   row["datname"],
		ClientAddr: row["client_addr"],
		State:      row["state"],
	}
	if v, err := strconv.Atoi(row["state_duration_secs"]); err == nil {
		plan.StateDurationSecs = v
	}
	plan.HasOpenTransaction = row["has_open_tx"] == "t"
	if v, err := strconv.Atoi(row["open_tx_secs"]); err == nil {
		plan.OpenTxAgeSecs = v
	}
	plan.HasWrites = row["has_writes"] == "t"
	if v, err := strconv.Atoi(row["total_locks"]); err == nil {
		plan.TotalLocks = v
	}
	if v, err := strconv.Atoi(row["row_locks"]); err == nil {
		plan.RowLocks = v
	}
	if tables := strings.TrimSpace(row["locked_tables"]); tables != "" {
		for _, t := range strings.Split(tables, ",") {
			if t = strings.TrimSpace(t); t != "" {
				plan.LockedTables = append(plan.LockedTables, t)
			}
		}
	}
	plan.CurrentQuery = strings.TrimSpace(row["current_query"])

	// Rollback estimate: 0.5× to 2× transaction age.
	// Only set when writes have been confirmed (backend_xid IS NOT NULL).
	if plan.HasWrites && plan.OpenTxAgeSecs > 0 {
		plan.RollbackMinSecs = max(1, plan.OpenTxAgeSecs/2)
		plan.RollbackMaxSecs = plan.OpenTxAgeSecs * 2
	}
	return plan
}

// inspectionQuery retrieves session state and uncommitted-work signals for a
// specific backend PID in a single round-trip. Lock subqueries give scope
// (which tables, how many rows) without requiring superuser privileges.
//
// Key signals:
//   - has_open_tx:  xact_start IS NOT NULL — a transaction is open
//   - has_writes:   backend_xid IS NOT NULL — at least one write occurred
//   - open_tx_secs: how long the transaction has been open (rollback proxy)
//   - locked_tables: table names helping estimate blast radius
const inspectionQuery = `SELECT
	a.pid,
	a.usename,
	COALESCE(a.datname, '')           AS datname,
	COALESCE(a.client_addr::text, 'local') AS client_addr,
	COALESCE(a.state, '')             AS state,
	COALESCE(EXTRACT(EPOCH FROM (now() - a.state_change))::int, 0) AS state_duration_secs,
	(a.xact_start IS NOT NULL)        AS has_open_tx,
	COALESCE(EXTRACT(EPOCH FROM (now() - a.xact_start))::int, 0)   AS open_tx_secs,
	(a.backend_xid IS NOT NULL)       AS has_writes,
	COALESCE((
		SELECT count(*)
		FROM pg_locks l
		WHERE l.pid = a.pid AND l.granted
	), 0) AS total_locks,
	COALESCE((
		SELECT count(*)
		FROM pg_locks l
		WHERE l.pid = a.pid AND l.granted AND l.locktype = 'tuple'
	), 0) AS row_locks,
	COALESCE((
		SELECT string_agg(DISTINCT c.relname, ', ' ORDER BY c.relname)
		FROM pg_locks l
		JOIN pg_class c ON l.relation = c.oid
		WHERE l.pid = a.pid AND l.granted AND l.relation IS NOT NULL
	), '') AS locked_tables,
	COALESCE(LEFT(a.query, 200), '')  AS current_query
FROM pg_stat_activity a
WHERE a.pid = %d;`

// inspectConnection runs a read-only inspection against a specific backend PID
// and returns a structured ConnectionPlan. It is called by getSessionInfoTool
// and as the mandatory plan step inside terminateConnectionTool and
// cancelQueryTool so every destructive action is preceded by an audit record
// of what was found.
func inspectConnection(ctx context.Context, connStr string, pid int) (ConnectionPlan, error) {
	query := fmt.Sprintf(inspectionQuery, pid)
	output, err := runPsqlWithToolName(ctx, connStr, query, "get_session_info")
	if err != nil {
		return ConnectionPlan{}, err
	}
	if strings.Contains(output, "(0 rows)") {
		return ConnectionPlan{}, fmt.Errorf("no session found with pid %d", pid)
	}
	return parseConnectionPlan(pid, output), nil
}

// formatDuration converts seconds to a human-readable duration string.
func formatDuration(secs int) string {
	if secs <= 0 {
		return "0s"
	}
	if secs < 60 {
		return fmt.Sprintf("%ds", secs)
	}
	if secs < 3600 {
		return fmt.Sprintf("%dm %ds", secs/60, secs%60)
	}
	return fmt.Sprintf("%dh %dm", secs/3600, (secs%3600)/60)
}

// formatConnectionPlan renders a ConnectionPlan as a human-readable summary
// for presenting to a user or including in an approval request body.
func formatConnectionPlan(plan ConnectionPlan) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Session PID %d\n", plan.PID)
	fmt.Fprintf(&b, "  User:     %s\n", plan.User)
	fmt.Fprintf(&b, "  Database: %s\n", plan.Database)
	fmt.Fprintf(&b, "  Client:   %s\n", plan.ClientAddr)
	fmt.Fprintf(&b, "  State:    %s (%s in current state)\n",
		plan.State, formatDuration(plan.StateDurationSecs))

	if !plan.HasOpenTransaction {
		fmt.Fprintf(&b, "\n  No open transaction.")
		if plan.CurrentQuery != "" {
			fmt.Fprintf(&b, "\n  Last query: %s", truncateForAudit(plan.CurrentQuery, 120))
		}
		return b.String()
	}

	fmt.Fprintf(&b, "\n  Transaction:\n")
	fmt.Fprintf(&b, "    Open TX age:   %s\n", formatDuration(plan.OpenTxAgeSecs))
	if !plan.HasWrites {
		fmt.Fprintf(&b, "    Has writes:    no  (read-only — rollback is instant)\n")
	} else {
		fmt.Fprintf(&b, "    Has writes:    yes\n")
		if len(plan.LockedTables) > 0 {
			fmt.Fprintf(&b, "    Locked tables: %s\n", strings.Join(plan.LockedTables, ", "))
		}
		if plan.RowLocks > 0 {
			fmt.Fprintf(&b, "    Row locks:     %d\n", plan.RowLocks)
		}
		if plan.TotalLocks > plan.RowLocks {
			fmt.Fprintf(&b, "    Total locks:   %d\n", plan.TotalLocks)
		}
		fmt.Fprintf(&b, "\n    Rollback estimate: ~%s to ~%s\n",
			formatDuration(plan.RollbackMinSecs),
			formatDuration(plan.RollbackMaxSecs))
	}
	if plan.CurrentQuery != "" {
		fmt.Fprintf(&b, "\n  Last query: %s\n", truncateForAudit(plan.CurrentQuery, 120))
	}
	return b.String()
}

// PsqlResult is the standard output type for all psql tools.
type PsqlResult struct {
	Output       string `json:"output"`
	VerifyStatus string `json:"verify_status,omitempty"` // "ok"|"warning"|"failed"|"escalation_required"
	RetryCount   int    `json:"retry_count,omitempty"`   // >0 when Level 2 resolved after re-checks
}

// errorResult formats an error as a PsqlResult that the LLM can see.
// We return errors as output text rather than Go errors because ADK may not
// properly relay Go errors to the orchestrator, causing empty responses.
func errorResult(toolName, connStr string, err error) PsqlResult {
	return PsqlResult{
		Output: fmt.Sprintf("---\nERROR — %s failed for %s\n\n%v\n---", toolName, connStr, err),
	}
}

// CheckConnectionArgs defines arguments for the check_connection tool.
type CheckConnectionArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string (e.g., 'host=localhost port=5432 dbname=postgres user=postgres'). If empty, uses environment defaults."`
}

func checkConnectionImpl(ctx context.Context, args CheckConnectionArgs) (PsqlResult, error) {
	query := "SELECT version(), current_database(), current_user, inet_server_addr(), inet_server_port();"
	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "check_connection")
	if err != nil {
		return errorResult("check_connection", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: fmt.Sprintf("Connection successful!\n%s", output)}, nil
}

func checkConnectionTool(ctx agent.ToolContext, args CheckConnectionArgs) (PsqlResult, error) {
	return checkConnectionImpl(ctx, args)
}

// GetServerInfoArgs defines arguments for the get_server_info tool.
type GetServerInfoArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getServerInfoImpl(ctx context.Context, args GetServerInfoArgs) (PsqlResult, error) {
	query := `SELECT
		version() as version,
		pg_postmaster_start_time() as server_started,
		now() - pg_postmaster_start_time() as uptime,
		current_setting('data_directory') as data_directory,
		current_setting('config_file') as config_file,
		current_setting('hba_file') as hba_file,
		current_setting('ident_file') as ident_file,
		current_setting('log_directory') as log_directory,
		current_setting('log_filename') as log_filename,
		pg_size_pretty(pg_database_size(current_database())) as current_db_size,
		CASE WHEN pg_is_in_recovery() THEN 'replica' ELSE 'primary' END as role,
		(SELECT count(*) FROM pg_stat_activity) as total_connections,
		(SELECT count(*) FROM pg_stat_activity WHERE state = 'active') as active_connections,
		current_setting('max_connections') as max_connections;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_server_info")
	if err != nil {
		return errorResult("get_server_info", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getServerInfoTool(ctx agent.ToolContext, args GetServerInfoArgs) (PsqlResult, error) {
	return getServerInfoImpl(ctx, args)
}

// GetDatabaseInfoArgs defines arguments for the get_database_info tool.
type GetDatabaseInfoArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getDatabaseInfoImpl(ctx context.Context, args GetDatabaseInfoArgs) (PsqlResult, error) {
	query := `SELECT
		d.datname as database,
		pg_size_pretty(pg_database_size(d.datname)) as size,
		pg_catalog.pg_get_userbyid(d.datdba) as owner,
		pg_catalog.pg_encoding_to_char(d.encoding) as encoding,
		d.datcollate as collation,
		d.datconnlimit as connection_limit,
		CASE WHEN pg_is_in_recovery() THEN 'Yes' ELSE 'No' END as in_recovery
	FROM pg_database d
	WHERE d.datistemplate = false
	ORDER BY pg_database_size(d.datname) DESC;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_database_info")
	if err != nil {
		return errorResult("get_database_info", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getDatabaseInfoTool(ctx agent.ToolContext, args GetDatabaseInfoArgs) (PsqlResult, error) {
	return getDatabaseInfoImpl(ctx, args)
}

// GetActiveConnectionsArgs defines arguments for the get_active_connections tool.
type GetActiveConnectionsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	ActiveOnly       bool   `json:"active_only,omitempty" jsonschema:"If true, show only connections currently executing a query (state=active). Default shows all connected sessions including idle ones."`
}

// ActiveConnection is one row from pg_stat_activity, parsed from the same
// psql -x output already captured for GetActiveConnectionsResult.Output —
// not a second query. Numeric fields default to 0 when the underlying psql
// value is empty (NULL) or unparseable.
type ActiveConnection struct {
	PID      int32  `json:"pid"`
	User     string `json:"user"`
	Database string `json:"database"`
	// ApplicationName is pg_stat_activity.application_name: what the client called itself. It is
	// how a person tells a batch loader from a pool, and a rule that names an application
	// ("never terminate ldgr_sync") can only be followed if the agent can read it.
	ApplicationName string `json:"application_name"`
	ClientAddr      string `json:"client_addr"`
	State           string `json:"state"`
	WaitEventType   string `json:"wait_event_type"`
	WaitEvent       string `json:"wait_event"`
	QuerySeconds    int32  `json:"query_seconds"`
	QueryPreview    string `json:"query_preview"`
}

// activeConnectionEvidenceSchema declares get_active_connections' one
// probe: how long a connection has been sitting idle-in-transaction. The
// State == "idle in transaction" precondition is folded into the probe
// itself (returns 0 — never trips a "> N seconds" threshold — for any other
// state), the same pattern podEvidenceSchema (agents/k8s/tools.go) uses for
// oom_killed's Restarts > 0 precondition: what "idle in transaction" means
// stays Go; how long is too long is the YAML-tunable knob (see
// agents/database/objective_evidence.yaml).
var activeConnectionEvidenceSchema = evidence.NewToolSchema[ActiveConnection]("get_active_connections", func(c ActiveConnection) string { return strconv.Itoa(int(c.PID)) }).
	Numeric("idle_in_transaction_seconds", func(c ActiveConnection) float64 {
		if c.State != "idle in transaction" {
			return 0
		}
		return float64(c.QuerySeconds)
	}).
	Register()

// activeConnectionEvidenceRules holds the loaded rules for
// activeConnectionEvidenceSchema, set by main() at startup. Evaluate
// no-ops on a nil/empty slice — see podEvidenceRules' doc comment.
var activeConnectionEvidenceRules []evidence.Rule

// GetActiveConnectionsResult is the structured result for
// get_active_connections. Output is unchanged from before this tool had any
// typed fields — the LLM and audit trail see exactly the same text as
// always. Connections is new: the same output, parsed, for
// objective_evidence probing (see agents/database/objective_evidence.yaml
// and internal/evidence's package doc).
type GetActiveConnectionsResult struct {
	Output      string             `json:"output"`
	Connections []ActiveConnection `json:"connections,omitempty"`
}

// parseActiveConnections parses get_active_connections' single-statement
// psql -x output into typed rows. Returns nil (not an error) if output
// doesn't parse as expected — a parse gap here should degrade to "no
// objective-evidence signal available," not break the tool.
func parseActiveConnections(output string) []ActiveConnection {
	statements := psqlx.ParseExpanded(output)
	if len(statements) == 0 {
		return nil
	}
	conns := make([]ActiveConnection, 0, len(statements[0]))
	for _, rec := range statements[0] {
		pid, _ := strconv.ParseInt(rec["pid"], 10, 32)
		querySecs, _ := strconv.ParseInt(rec["query_seconds"], 10, 32)
		conns = append(conns, ActiveConnection{
			PID:             int32(pid),
			User:            rec["user"],
			Database:        rec["database"],
			ApplicationName: rec["application_name"],
			ClientAddr:      rec["client_addr"],
			State:           rec["state"],
			WaitEventType:   rec["wait_event_type"],
			WaitEvent:       rec["wait_event"],
			QuerySeconds:    int32(querySecs),
			QueryPreview:    rec["query_preview"],
		})
	}
	return conns
}

func getActiveConnectionsImpl(ctx context.Context, args GetActiveConnectionsArgs) (GetActiveConnectionsResult, error) {
	// Default: show all user connections including idle sessions (connected but not running a query).
	// Autovacuum workers and background processes have state IS NULL and are excluded automatically.
	stateFilter := "AND state IS NOT NULL"
	if args.ActiveOnly {
		stateFilter = "AND state = 'active'"
	}

	query := fmt.Sprintf(`SELECT
		pid,
		usename as user,
		datname as database,
		application_name,
		client_addr,
		state,
		wait_event_type,
		wait_event,
		EXTRACT(EPOCH FROM (now() - query_start))::int as query_seconds,
		LEFT(query, 100) as query_preview
	FROM pg_stat_activity
	WHERE pid != pg_backend_pid()
	%s
	ORDER BY query_start ASC NULLS LAST
	LIMIT 50;`, stateFilter)

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_active_connections")
	if err != nil {
		return GetActiveConnectionsResult{Output: errorResult("get_active_connections", args.ConnectionString, err).Output}, nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return GetActiveConnectionsResult{Output: "No active connections found."}, nil
	}
	conns := parseActiveConnections(output)
	if toolAuditor != nil {
		evidence.Evaluate(ctx, toolAuditor, activeConnectionEvidenceSchema, conns, activeConnectionEvidenceRules)
	}
	return GetActiveConnectionsResult{Output: output, Connections: conns}, nil
}

func getActiveConnectionsTool(ctx agent.ToolContext, args GetActiveConnectionsArgs) (GetActiveConnectionsResult, error) {
	return getActiveConnectionsImpl(ctx, args)
}

// GetConnectionStatsArgs defines arguments for the get_connection_stats tool.
type GetConnectionStatsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getConnectionStatsImpl(ctx context.Context, args GetConnectionStatsArgs) (PsqlResult, error) {
	query := `SELECT
		datname as database,
		COUNT(*) as total_connections,
		COUNT(*) FILTER (WHERE state = 'active') as active,
		COUNT(*) FILTER (WHERE state = 'idle') as idle,
		COUNT(*) FILTER (WHERE state = 'idle in transaction') as idle_in_transaction,
		COUNT(*) FILTER (WHERE wait_event_type = 'Lock') as waiting_on_lock,
		(SELECT setting::int FROM pg_settings WHERE name = 'max_connections') as max_connections
	FROM pg_stat_activity
	GROUP BY datname
	ORDER BY total_connections DESC;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_connection_stats")
	if err != nil {
		return errorResult("get_connection_stats", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getConnectionStatsTool(ctx agent.ToolContext, args GetConnectionStatsArgs) (PsqlResult, error) {
	return getConnectionStatsImpl(ctx, args)
}

// GetStatusSummaryArgs defines arguments for the get_status_summary tool.
type GetStatusSummaryArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

// getStatusSummaryImpl returns a compact JSON object with status, version, uptime,
// connection counts, and cache hit ratio — designed for fleet-wide tabular display.
// Unlike get_server_info / get_database_stats, the Output field contains JSON, not
// psql expanded text, so callers can parse individual fields programmatically.
func getStatusSummaryImpl(ctx context.Context, args GetStatusSummaryArgs) (PsqlResult, error) {
	query := `SELECT json_build_object(
		'status',          'ok',
		'version',         regexp_replace(version(), '^PostgreSQL ([0-9]+\.[0-9]+).*', 'PG \1'),
		'uptime',          extract(day  FROM (now() - pg_postmaster_start_time()))::int::text || 'd '
		                || extract(hour FROM (now() - pg_postmaster_start_time()))::int::text || 'h',
		'connections',     (SELECT count(*)::int FROM pg_stat_activity),
		'max_connections', current_setting('max_connections')::int,
		'cache_hit_ratio', COALESCE(
		                     (SELECT ROUND(100.0 * sum(blks_hit) / NULLIF(sum(blks_read + blks_hit), 0), 2)
		                      FROM pg_stat_database WHERE datname NOT LIKE 'template%'),
		                     0)
	) AS status_summary`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_status_summary")
	if err != nil {
		return PsqlResult{Output: `{"status":"error"}`}, nil
	}

	// Extract the JSON value from the psql -x expanded output.
	row := parseExpandedRow(output)
	jsonStr, ok := row["status_summary"]
	if !ok || jsonStr == "" {
		return PsqlResult{Output: `{"status":"error"}`}, nil
	}
	return PsqlResult{Output: jsonStr}, nil
}

func getStatusSummaryTool(ctx agent.ToolContext, args GetStatusSummaryArgs) (PsqlResult, error) {
	return getStatusSummaryImpl(ctx, args)
}

// GetDatabaseStatsArgs defines arguments for the get_database_stats tool.
type GetDatabaseStatsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getDatabaseStatsImpl(ctx context.Context, args GetDatabaseStatsArgs) (PsqlResult, error) {
	query := `SELECT
		datname as database,
		numbackends as connections,
		xact_commit as commits,
		xact_rollback as rollbacks,
		blks_read as blocks_read,
		blks_hit as cache_hits,
		ROUND(100.0 * blks_hit / NULLIF(blks_read + blks_hit, 0), 2) as cache_hit_ratio,
		tup_returned as rows_returned,
		tup_fetched as rows_fetched,
		tup_inserted as rows_inserted,
		tup_updated as rows_updated,
		tup_deleted as rows_deleted,
		conflicts,
		deadlocks
	FROM pg_stat_database
	WHERE datname NOT LIKE 'template%'
	ORDER BY numbackends DESC;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_database_stats")
	if err != nil {
		return errorResult("get_database_stats", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getDatabaseStatsTool(ctx agent.ToolContext, args GetDatabaseStatsArgs) (PsqlResult, error) {
	return getDatabaseStatsImpl(ctx, args)
}

// GetConfigParameterArgs defines arguments for the get_config_parameter tool.
type GetConfigParameterArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	ParameterName    string `json:"parameter_name,omitempty" jsonschema:"Specific parameter name to retrieve (e.g., 'max_connections'). If empty, shows common important parameters."`
}

// sqlLiteralBody returns s for use inside a single-quoted SQL string literal
// ('...'), with quotes doubled, so a caller's text can't end the literal.
// standard_conforming_strings is on by default since PostgreSQL 9.1, so
// backslashes are literal.
func sqlLiteralBody(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func getConfigParameterImpl(ctx context.Context, args GetConfigParameterArgs) (PsqlResult, error) {
	var query string
	if args.ParameterName != "" {
		query = fmt.Sprintf(`SELECT name, setting, unit, short_desc
			FROM pg_settings
			WHERE name ILIKE '%%%s%%'
			ORDER BY name;`, sqlLiteralBody(args.ParameterName))
	} else {
		query = `SELECT name, setting, unit, short_desc
			FROM pg_settings
			WHERE name IN (
				'max_connections', 'shared_buffers', 'effective_cache_size',
				'work_mem', 'maintenance_work_mem', 'wal_level',
				'max_wal_senders', 'max_replication_slots', 'hot_standby',
				'listen_addresses', 'port', 'log_min_duration_statement',
				'statement_timeout', 'lock_timeout', 'idle_in_transaction_session_timeout'
			)
			ORDER BY name;`
	}

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_config_parameter")
	if err != nil {
		return errorResult("get_config_parameter", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getConfigParameterTool(ctx agent.ToolContext, args GetConfigParameterArgs) (PsqlResult, error) {
	return getConfigParameterImpl(ctx, args)
}

// GetReplicationStatusArgs defines arguments for the get_replication_status tool.
type GetReplicationStatusArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

// ReplicationPeer is one row from pg_stat_replication — a currently
// connected streaming replica. Absent entirely (zero rows, not a row with
// zero-ish values) is itself the signal for a disconnected replica; see
// ReplicationSummary.
type ReplicationPeer struct {
	ClientAddr      string `json:"client_addr"`
	User            string `json:"user"`
	ApplicationName string `json:"application_name"`
	State           string `json:"state"`
	SyncState       string `json:"sync_state"`
	WriteLagBytes   int64  `json:"write_lag_bytes"`
	FlushLagBytes   int64  `json:"flush_lag_bytes"`
	ReplayLagBytes  int64  `json:"replay_lag_bytes"`
	// ReplyLagSeconds is derived from pg_stat_replication.reply_time — how
	// long since this standby last sent a feedback message, in one snapshot
	// (no stored baseline needed, unlike a "hasn't moved" check would). This
	// is the field that distinguishes a genuinely healthy connection from
	// one that's present in pg_stat_replication (so absent-row checks like
	// ReplicationSummary.InactiveSlotsWithLag miss it entirely) but has
	// silently stopped communicating — e.g. a frozen/CPU-starved replica
	// process, or a network partition that doesn't tear down the TCP
	// connection. 0 for a freshly-connected replica that hasn't sent its
	// first reply yet (reply_time NULL) — that's normal startup, not stale.
	ReplyLagSeconds int64 `json:"reply_lag_seconds"`
}

// ReplicationSlot is one row from pg_replication_slots. Unlike
// pg_stat_replication, a slot persists across a disconnect — an inactive
// slot with growing retained WAL (LagBytes > 0) is the corroborating signal
// that a vanished pg_stat_replication row means "disconnected," not
// "nothing was ever attached here."
type ReplicationSlot struct {
	SlotName string `json:"slot_name"`
	SlotType string `json:"slot_type"`
	Active   bool   `json:"active"`
	LagBytes int64  `json:"lag_bytes"`
}

// GetReplicationStatusResult is the structured result for
// get_replication_status. Output is unchanged from before this tool had any
// typed fields. Role/IsInRecovery/Replicas/Slots are new, parsed from that
// same text (three separate result sets in one psql -x invocation — see
// internal/psqlx's package doc for how statement boundaries are detected).
type GetReplicationStatusResult struct {
	Output       string            `json:"output"`
	Role         string            `json:"role,omitempty"`
	IsInRecovery bool              `json:"is_in_recovery,omitempty"`
	Replicas     []ReplicationPeer `json:"replicas,omitempty"`
	Slots        []ReplicationSlot `json:"slots,omitempty"`
}

// ReplicationSummary is a single, synthesized item combining all three of
// get_replication_status' result sets into the one thing worth an
// objective_evidence probe: is a replica that should be connected actually
// disconnected. This is deliberately not a per-row signal (unlike
// get_pods/get_events/get_active_connections) — "a replica disconnected" is
// a property of the *whole* pg_stat_replication result being empty, not of
// any single row in it, so it can't be expressed as "threshold this field
// on this item." Folding the three-way condition (primary role + zero
// connected replicas + a corroborating inactive-slot-with-lag) into one
// synthesized item's bool probe reuses evidence.Evaluate unchanged, the
// same way podEvidenceSchema folds Restarts>0 into oom_killed's probe
// instead of expressing it as a second rule.
type ReplicationSummary struct {
	Role                  string
	ConnectedReplicaCount int
	InactiveSlotsWithLag  []string // slot_name, for any slot with Active=false and LagBytes>0
	// MaxReplyLagSeconds/StalledReplicaName cover the case InactiveSlotsWithLag
	// can't: a replica that IS present in pg_stat_replication (so an
	// absent-row check reads it as healthy) but has stopped sending reply
	// feedback. MaxReplyLagSeconds is the largest ReplyLagSeconds among
	// currently-streaming replicas (0 if none connected or none streaming);
	// StalledReplicaName is whichever replica that value belongs to
	// (ApplicationName, falling back to ClientAddr) — computed
	// unconditionally alongside it, not gated on any threshold, since "which
	// one is worst" is well-defined regardless of whether it crosses one.
	MaxReplyLagSeconds int64
	StalledReplicaName string
}

// replicationEvidenceSchema declares get_replication_status' probes:
// disconnected (bool, true only when all three conditions hold together —
// see ReplicationSummary's doc comment, nothing to threshold-tune, a fixed
// logical condition) and max_reply_lag_seconds (numeric — unlike
// disconnected, this DOES have a genuine tunable duration, so it's exposed
// as a plain numeric probe rather than pre-deciding "stalled" in Go, the
// same pattern get_active_connections' idle_in_transaction_seconds uses).
// The YAML layer controls whether each probe is active and what
// signal/detail it produces, matching every other tool's convention.
var replicationEvidenceSchema = evidence.NewToolSchema[ReplicationSummary]("get_replication_status", func(s ReplicationSummary) string {
	if len(s.InactiveSlotsWithLag) > 0 {
		return s.InactiveSlotsWithLag[0]
	}
	if s.StalledReplicaName != "" {
		return s.StalledReplicaName
	}
	return ""
}).
	Bool("disconnected", func(s ReplicationSummary) bool {
		return s.Role == "Primary" && s.ConnectedReplicaCount == 0 && len(s.InactiveSlotsWithLag) > 0
	}).
	Numeric("max_reply_lag_seconds", func(s ReplicationSummary) float64 {
		return float64(s.MaxReplyLagSeconds)
	}).
	Register()

// replicationEvidenceRules holds the loaded rules for
// replicationEvidenceSchema, set by main() at startup. See
// podEvidenceRules' doc comment re: nil/empty.
var replicationEvidenceRules []evidence.Rule

// parseReplicationStatus parses get_replication_status' three-statement
// psql -x output into typed fields. Returns the zero GetReplicationStatusResult
// (aside from Output) if output doesn't parse as expected — same
// degrade-don't-break convention as parseActiveConnections.
func parseReplicationStatus(output string) GetReplicationStatusResult {
	result := GetReplicationStatusResult{Output: output}
	statements := psqlx.ParseExpanded(output)
	if len(statements) > 0 && len(statements[0]) > 0 {
		roleRow := statements[0][0]
		result.Role = roleRow["role"]
		result.IsInRecovery = roleRow["is_in_recovery"] == "t"
	}
	if len(statements) > 1 {
		for _, rec := range statements[1] {
			result.Replicas = append(result.Replicas, ReplicationPeer{
				ClientAddr:      rec["client_addr"],
				User:            rec["user"],
				ApplicationName: rec["application_name"],
				State:           rec["state"],
				SyncState:       rec["sync_state"],
				WriteLagBytes:   parseInt64Field(rec["write_lag_bytes"]),
				FlushLagBytes:   parseInt64Field(rec["flush_lag_bytes"]),
				ReplayLagBytes:  parseInt64Field(rec["replay_lag_bytes"]),
				ReplyLagSeconds: parseInt64Field(rec["reply_lag_seconds"]),
			})
		}
	}
	if len(statements) > 2 {
		for _, rec := range statements[2] {
			result.Slots = append(result.Slots, ReplicationSlot{
				SlotName: rec["slot_name"],
				SlotType: rec["slot_type"],
				Active:   rec["active"] == "t",
				LagBytes: parseInt64Field(rec["lag_bytes"]),
			})
		}
	}
	return result
}

// parseInt64Field parses a psql -x field value as int64, defaulting to 0 for
// an empty (NULL) or unparseable value.
func parseInt64Field(s string) int64 {
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

// replicationSummaryFrom derives the single evidence-probing item from an
// already-parsed GetReplicationStatusResult.
func replicationSummaryFrom(r GetReplicationStatusResult) ReplicationSummary {
	summary := ReplicationSummary{Role: r.Role, ConnectedReplicaCount: len(r.Replicas)}
	for _, slot := range r.Slots {
		if !slot.Active && slot.LagBytes > 0 {
			summary.InactiveSlotsWithLag = append(summary.InactiveSlotsWithLag, slot.SlotName)
		}
	}
	// Only ever computed against the primary — a downstream replica in a
	// simple (non-cascading) topology has no rows in its own
	// pg_stat_replication, so this would naturally stay zero there anyway,
	// but the explicit guard matches disconnected's own Role=="Primary"
	// check for clarity rather than relying on incidental data absence.
	// Restricted to state=="streaming": a replica still in "catchup" after a
	// fresh clone can legitimately have a large gap and infrequent replies
	// for a while — the same false-positive risk pbs_replication_lag's own
	// guidance already calls out for lag-based checks — so it's excluded
	// here rather than double-counted as "stalled."
	if r.Role == "Primary" {
		for _, peer := range r.Replicas {
			if peer.State != "streaming" {
				continue
			}
			if peer.ReplyLagSeconds > summary.MaxReplyLagSeconds {
				summary.MaxReplyLagSeconds = peer.ReplyLagSeconds
				name := peer.ApplicationName
				if name == "" {
					name = peer.ClientAddr
				}
				summary.StalledReplicaName = name
			}
		}
	}
	return summary
}

func getReplicationStatusImpl(ctx context.Context, args GetReplicationStatusArgs) (GetReplicationStatusResult, error) {
	query := `SELECT
		CASE WHEN pg_is_in_recovery() THEN 'Replica' ELSE 'Primary' END as role,
		pg_is_in_recovery() as is_in_recovery;

	SELECT
		client_addr,
		usename as user,
		application_name,
		state,
		sync_state,
		pg_wal_lsn_diff(sent_lsn, write_lsn) as write_lag_bytes,
		pg_wal_lsn_diff(sent_lsn, flush_lsn) as flush_lag_bytes,
		pg_wal_lsn_diff(sent_lsn, replay_lsn) as replay_lag_bytes,
		COALESCE(extract(epoch from (now() - reply_time))::bigint, 0) as reply_lag_seconds
	FROM pg_stat_replication;

	SELECT
		slot_name,
		slot_type,
		active,
		pg_wal_lsn_diff(pg_current_wal_lsn(), restart_lsn) as lag_bytes
	FROM pg_replication_slots;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_replication_status")
	if err != nil {
		return GetReplicationStatusResult{Output: errorResult("get_replication_status", args.ConnectionString, err).Output}, nil
	}
	result := parseReplicationStatus(output)
	if toolAuditor != nil {
		summary := []ReplicationSummary{replicationSummaryFrom(result)}
		evidence.Evaluate(ctx, toolAuditor, replicationEvidenceSchema, summary, replicationEvidenceRules)
	}
	return result, nil
}

func getReplicationStatusTool(ctx agent.ToolContext, args GetReplicationStatusArgs) (GetReplicationStatusResult, error) {
	return getReplicationStatusImpl(ctx, args)
}

// GetBackupStatusArgs defines arguments for the get_backup_status tool.
type GetBackupStatusArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

// GetBackupStatusResult is the structured result for get_backup_status.
// aiHelpDesk has no visibility into an external pg_basebackup/pgBackRest
// job unless told where to look, but pg_stat_archiver is real, in-database,
// and already answers the actual precondition for both PITR and most base
// backup strategies: is WAL archiving healthy. ArchiveMode=="off" is a
// distinct, non-alarming case (a policy choice, not a failure) — kept
// separate from ArchivingStale rather than folded into one bool.
type GetBackupStatusResult struct {
	Output           string `json:"output"`
	ArchiveMode      string `json:"archive_mode,omitempty"`
	ArchivedCount    int64  `json:"archived_count,omitempty"`
	LastArchivedWAL  string `json:"last_archived_wal,omitempty"`
	LastArchivedTime string `json:"last_archived_time,omitempty"`
	FailedCount      int64  `json:"failed_count,omitempty"`
	LastFailedWAL    string `json:"last_failed_wal,omitempty"`
	LastFailedTime   string `json:"last_failed_time,omitempty"`
	StatsReset       string `json:"stats_reset,omitempty"`
	// ArchivingStale is true when the most recent archiving event was a
	// failure that hasn't since been followed by a success — computed in
	// SQL (last_failed_time > last_archived_time, or a failure with no
	// success ever) rather than parsed/compared in Go, since pg_stat_archiver
	// is a cumulative counter view: an old, since-retried-and-succeeded
	// failure (failed_count > 0 but last_archived_time is more recent) is
	// not evidence anything is currently wrong, only a genuinely unresolved
	// most-recent failure is.
	ArchivingStale bool `json:"archiving_stale,omitempty"`
}

// BackupArchiverSummary is the single synthesized item get_backup_status'
// objective_evidence probe thresholds, mirroring ReplicationSummary's own
// doc comment: ArchivingStale is already a property of the whole
// pg_stat_archiver row (computed in SQL), not a per-row signal, so this is
// one item, not a slice keyed by some resource name.
type BackupArchiverSummary struct {
	ArchiveMode    string
	ArchivingStale bool
	LastFailedWAL  string
}

// backupArchiverEvidenceSchema declares get_backup_status' probe:
// archiving_stale, gated on ArchiveMode=="on" so a deployment that never
// configured archiving in the first place — a policy choice, not a
// failure — never trips it. See agents/database/objective_evidence.yaml
// for the active threshold/signal configuration.
var backupArchiverEvidenceSchema = evidence.NewToolSchema[BackupArchiverSummary]("get_backup_status", func(s BackupArchiverSummary) string {
	return s.LastFailedWAL
}).
	Bool("archiving_stale", func(s BackupArchiverSummary) bool {
		return s.ArchiveMode == "on" && s.ArchivingStale
	}).
	Register()

// backupArchiverEvidenceRules holds the loaded rules for
// backupArchiverEvidenceSchema, set by main() at startup. See
// podEvidenceRules' doc comment re: nil/empty.
var backupArchiverEvidenceRules []evidence.Rule

// parseBackupStatus parses get_backup_status' two-statement psql -x output
// (archive_mode, then the single pg_stat_archiver row) into typed fields.
// Same degrade-don't-break convention as parseActiveConnections/
// parseReplicationStatus: returns the zero-value fields (aside from Output)
// if output doesn't parse as expected.
func parseBackupStatus(output string) GetBackupStatusResult {
	result := GetBackupStatusResult{Output: output}
	statements := psqlx.ParseExpanded(output)
	if len(statements) > 0 && len(statements[0]) > 0 {
		result.ArchiveMode = statements[0][0]["archive_mode"]
	}
	if len(statements) > 1 && len(statements[1]) > 0 {
		row := statements[1][0]
		result.ArchivedCount = parseInt64Field(row["archived_count"])
		result.LastArchivedWAL = row["last_archived_wal"]
		result.LastArchivedTime = row["last_archived_time"]
		result.FailedCount = parseInt64Field(row["failed_count"])
		result.LastFailedWAL = row["last_failed_wal"]
		result.LastFailedTime = row["last_failed_time"]
		result.StatsReset = row["stats_reset"]
		result.ArchivingStale = row["archiving_stale"] == "t"
	}
	return result
}

func getBackupStatusImpl(ctx context.Context, args GetBackupStatusArgs) (GetBackupStatusResult, error) {
	query := `SHOW archive_mode;

	SELECT
		archived_count,
		last_archived_wal,
		last_archived_time,
		failed_count,
		last_failed_wal,
		last_failed_time,
		stats_reset,
		(last_failed_time IS NOT NULL AND (last_archived_time IS NULL OR last_failed_time > last_archived_time)) AS archiving_stale
	FROM pg_stat_archiver;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_backup_status")
	if err != nil {
		return GetBackupStatusResult{Output: errorResult("get_backup_status", args.ConnectionString, err).Output}, nil
	}
	result := parseBackupStatus(output)
	if toolAuditor != nil {
		summary := []BackupArchiverSummary{{
			ArchiveMode:    result.ArchiveMode,
			ArchivingStale: result.ArchivingStale,
			LastFailedWAL:  result.LastFailedWAL,
		}}
		evidence.Evaluate(ctx, toolAuditor, backupArchiverEvidenceSchema, summary, backupArchiverEvidenceRules)
	}
	return result, nil
}

func getBackupStatusTool(ctx agent.ToolContext, args GetBackupStatusArgs) (GetBackupStatusResult, error) {
	return getBackupStatusImpl(ctx, args)
}

// GetLockInfoArgs defines arguments for the get_lock_info tool.
type GetLockInfoArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getLockInfoImpl(ctx context.Context, args GetLockInfoArgs) (PsqlResult, error) {
	query := `SELECT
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
	WHERE NOT blocked_locks.granted;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_lock_info")
	if err != nil {
		return errorResult("get_lock_info", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: "No blocking locks found."}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getLockInfoTool(ctx agent.ToolContext, args GetLockInfoArgs) (PsqlResult, error) {
	return getLockInfoImpl(ctx, args)
}

// GetTableStatsArgs defines arguments for the get_table_stats tool.
type GetTableStatsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	SchemaName       string `json:"schema_name,omitempty" jsonschema:"Schema name to filter tables. Default is 'public'."`
	TableName        string `json:"table_name,omitempty" jsonschema:"Specific table name to get stats for."`
}

func getTableStatsImpl(ctx context.Context, args GetTableStatsArgs) (PsqlResult, error) {
	schemaFilter := "public"
	if args.SchemaName != "" {
		schemaFilter = sqlLiteralBody(args.SchemaName)
	}
	tableName := sqlLiteralBody(args.TableName)

	var query string
	if args.TableName != "" {
		query = fmt.Sprintf(`SELECT
			schemaname,
			relname as table_name,
			pg_size_pretty(pg_total_relation_size(relid)) as total_size,
			n_live_tup as live_rows,
			n_dead_tup as dead_rows,
			ROUND(100.0 * n_dead_tup / NULLIF(n_live_tup + n_dead_tup, 0), 2) as dead_ratio,
			last_vacuum,
			last_autovacuum,
			last_analyze,
			last_autoanalyze,
			seq_scan,
			idx_scan
		FROM pg_stat_user_tables
		WHERE schemaname = '%s' AND relname = '%s';`, schemaFilter, tableName)
	} else {
		query = fmt.Sprintf(`SELECT
			relname as table_name,
			pg_size_pretty(pg_total_relation_size(relid)) as total_size,
			n_live_tup as live_rows,
			n_dead_tup as dead_rows,
			seq_scan,
			idx_scan
		FROM pg_stat_user_tables
		WHERE schemaname = '%s'
		ORDER BY pg_total_relation_size(relid) DESC
		LIMIT 20;`, schemaFilter)
	}

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_table_stats")
	if err != nil {
		return errorResult("get_table_stats", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getTableStatsTool(ctx agent.ToolContext, args GetTableStatsArgs) (PsqlResult, error) {
	return getTableStatsImpl(ctx, args)
}

// GetSessionInfoArgs defines arguments for the get_session_info tool.
type GetSessionInfoArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	PID              int    `json:"pid" jsonschema:"required,The process ID of the session to inspect."`
}

// getSessionInfoImpl inspects a specific backend PID and returns its current
// state, transaction status, uncommitted-work signals, and a rollback time
// estimate. Safe to call at any time — read-only, no side effects.
func getSessionInfoImpl(ctx context.Context, args GetSessionInfoArgs) (PsqlResult, error) {
	plan, err := inspectConnection(ctx, args.ConnectionString, args.PID)
	if err != nil {
		return errorResult("get_session_info", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: formatConnectionPlan(plan)}, nil
}

func getSessionInfoTool(ctx agent.ToolContext, args GetSessionInfoArgs) (PsqlResult, error) {
	return getSessionInfoImpl(ctx, args)
}

// CancelQueryArgs defines arguments for the cancel_query tool.
type CancelQueryArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	PID              int    `json:"pid" jsonschema:"required,The process ID (pid) of the backend to cancel. Use get_active_connections to find pids."`
}

func cancelQueryImpl(ctx context.Context, args CancelQueryArgs) (PsqlResult, error) {
	// Step 1: inspect the session — establishes plan context in the audit trail
	// before any destructive action is taken.
	plan, err := inspectConnection(ctx, args.ConnectionString, args.PID)
	if err != nil {
		return errorResult("cancel_query", args.ConnectionString, err), nil
	}

	// Pre-execution transaction age guardrail: if the session has uncommitted
	// writes in a long-running transaction, cancellation may cause a lengthy
	// rollback. Check against max_xact_age_secs policy condition.
	if policyEnforcer != nil {
		dbInfo, _ := resolveDatabaseInfo(args.ConnectionString)
		if ageErr := policyEnforcer.CheckDatabaseSessionAge(ctx, dbInfo.Name,
			policy.ActionWrite, dbInfo.Tags, plan.OpenTxAgeSecs, plan.HasWrites); ageErr != nil {
			return errorResult("cancel_query", args.ConnectionString, ageErr), nil
		}
	}

	// Step 2: cancel the query (policy pre-check happens inside runPsqlAs).
	query := fmt.Sprintf(`SELECT pg_cancel_backend(%d) AS cancelled, pid, usename, datname, state, LEFT(query, 100) AS query_preview
FROM pg_stat_activity WHERE pid = %d;`, args.PID, args.PID)
	output, err := runPsqlAs(ctx, args.ConnectionString, query, "cancel_query", policy.ActionWrite, formatConnectionPlan(plan))
	if err != nil {
		return errorResult("cancel_query", args.ConnectionString, err), nil
	}
	if strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: fmt.Sprintf("No backend found with pid %d.", args.PID)}, nil
	}
	// runPsqlAs uses parseRowsAffected which only reads DELETE/UPDATE/INSERT tags.
	// cancel_query uses SELECT pg_cancel_backend(), so we must parse the boolean
	// result explicitly and run a second post-execution blast-radius check.
	cancelled := parsePgFunctionResult(output)
	if policyEnforcer != nil {
		dbInfo, err := resolveDatabaseInfo(args.ConnectionString)
		if err != nil {
			return errorResult("cancel_query", args.ConnectionString, err), nil
		}
		if postErr := policyEnforcer.CheckDatabaseResult(ctx, dbInfo.Name, policy.ActionWrite, dbInfo.Tags, agentutil.ToolOutcome{
			RowsAffected: cancelled,
		}); postErr != nil {
			return errorResult("cancel_query", args.ConnectionString, postErr), nil
		}
	}

	// Level 1: pg_cancel_backend returned false — SIGINT was not delivered.
	if cancelled == 0 {
		return PsqlResult{Output: fmt.Sprintf(
			"CANCELLATION FAILED: pg_cancel_backend(%d) returned false.\n"+
				"The backend may have already finished or this role lacks pg_signal_backend privilege.\n\n"+
				"--- Session details ---\n%s", args.PID, formatConnectionPlan(plan))}, nil
	}

	// Level 2: verify the query is no longer active (state must have left 'active').
	// Re-check up to verifyRetryConfig.MaxAttempts times with exponential backoff
	// to handle transient lag between signal delivery and pg_stat_activity update.
	verifyQuery := fmt.Sprintf(`SELECT state FROM pg_stat_activity WHERE pid = %d;`, args.PID)
	resolved, attempts, _ := retryutil.WaitUntilResolved(ctx, verifyRetryConfig,
		func() (bool, error) {
			out, err := runPsql(ctx, args.ConnectionString, verifyQuery)
			if err != nil {
				return true, nil // pid gone → resolved
			}
			return !strings.Contains(out, "state | active"), nil
		},
		func(attempt int, r bool) {
			if toolAuditor != nil {
				toolAuditor.RecordToolRetry(ctx, "cancel_query", attempt, r)
			}
		},
	)
	retryCount := attempts - 1 // first check is not a retry
	if retryCount < 0 {
		retryCount = 0
	}
	if !resolved && toolAuditor != nil {
		toolAuditor.RecordToolVerification(ctx, "cancel_query", "warning")
	}
	if !resolved {
		return PsqlResult{
			Output: fmt.Sprintf(
				"VERIFICATION WARNING: PID %d is still in 'active' state after %d check(s).\n"+
					"The query may be in a non-interruptible kernel call. Monitor pg_stat_activity and consider terminate_connection if it persists.\n\n"+
					"--- Session details ---\n%s\n--- Cancel result ---\n%s",
				args.PID, attempts, formatConnectionPlan(plan), output),
			VerifyStatus: "warning",
			RetryCount:   retryCount,
		}, nil
	}

	// Step 3: return plan context + execution result so the agent can relay both.
	return PsqlResult{
		Output:       formatConnectionPlan(plan) + "\n--- Result ---\n" + output,
		VerifyStatus: "ok",
		RetryCount:   retryCount,
	}, nil
}

func cancelQueryTool(ctx agent.ToolContext, args CancelQueryArgs) (PsqlResult, error) {
	return cancelQueryImpl(ctx, args)
}

// TerminateConnectionArgs defines arguments for the terminate_connection tool.
type TerminateConnectionArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	PID              int    `json:"pid" jsonschema:"required,The process ID (pid) of the backend to terminate. Use get_active_connections to find pids."`
}

func terminateConnectionImpl(ctx context.Context, args TerminateConnectionArgs) (PsqlResult, error) {
	// Step 1: inspect the session — establishes plan context in the audit trail
	// before any destructive action is taken.
	plan, err := inspectConnection(ctx, args.ConnectionString, args.PID)
	if err != nil {
		return errorResult("terminate_connection", args.ConnectionString, err), nil
	}

	// Pre-execution transaction age guardrail: if the session has uncommitted
	// writes in a long-running transaction, termination triggers a rollback that
	// may take as long as the transaction age. Check against max_xact_age_secs.
	if policyEnforcer != nil {
		dbInfo, _ := resolveDatabaseInfo(args.ConnectionString)
		if ageErr := policyEnforcer.CheckDatabaseSessionAge(ctx, dbInfo.Name,
			policy.ActionDestructive, dbInfo.Tags, plan.OpenTxAgeSecs, plan.HasWrites); ageErr != nil {
			return errorResult("terminate_connection", args.ConnectionString, ageErr), nil
		}
	}

	// Step 2: terminate the connection (policy pre-check happens inside runPsqlAs).
	query := fmt.Sprintf(`SELECT pg_terminate_backend(%d) AS terminated, pid, usename, datname, state, LEFT(query, 100) AS query_preview
FROM pg_stat_activity WHERE pid = %d;`, args.PID, args.PID)
	output, err := runPsqlAs(ctx, args.ConnectionString, query, "terminate_connection", policy.ActionDestructive, formatConnectionPlan(plan))
	if err != nil {
		return errorResult("terminate_connection", args.ConnectionString, err), nil
	}
	if strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: fmt.Sprintf("No backend found with pid %d.", args.PID)}, nil
	}
	// runPsqlAs uses parseRowsAffected which only reads DELETE/UPDATE/INSERT tags.
	// terminate_connection uses SELECT pg_terminate_backend(), so we must parse
	// the boolean result explicitly and run a second post-execution blast-radius check.
	terminated := parsePgFunctionResult(output)
	if policyEnforcer != nil {
		dbInfo, err := resolveDatabaseInfo(args.ConnectionString)
		if err != nil {
			return errorResult("terminate_connection", args.ConnectionString, err), nil
		}
		if postErr := policyEnforcer.CheckDatabaseResult(ctx, dbInfo.Name, policy.ActionDestructive, dbInfo.Tags, agentutil.ToolOutcome{
			RowsAffected: terminated,
		}); postErr != nil {
			return errorResult("terminate_connection", args.ConnectionString, postErr), nil
		}
	}

	// Level 1: pg_terminate_backend returned false — SIGTERM was not delivered.
	if terminated == 0 {
		return PsqlResult{Output: fmt.Sprintf(
			"TERMINATION FAILED: pg_terminate_backend(%d) returned false.\n"+
				"The backend may have already exited or this role lacks pg_signal_backend privilege.\n\n"+
				"--- Session details ---\n%s", args.PID, formatConnectionPlan(plan))}, nil
	}

	// Level 2: verify the backend is actually gone from pg_stat_activity.
	// A single re-check after a short delay handles the common case where the
	// backend is in a brief kernel call. If it is still alive after that, escalate.
	verifyQuery := fmt.Sprintf(`SELECT count(*) AS still_alive FROM pg_stat_activity WHERE pid = %d;`, args.PID)
	resolved, attempts, _ := retryutil.WaitUntilResolved(ctx,
		verifyTerminateConfig,
		func() (bool, error) {
			out, err := runPsql(ctx, args.ConnectionString, verifyQuery)
			return err != nil || !strings.Contains(out, "still_alive | 1"), nil
		},
		func(attempt int, r bool) {
			if toolAuditor != nil {
				toolAuditor.RecordToolRetry(ctx, "terminate_connection", attempt, r)
			}
		},
	)
	retryCount := attempts - 1
	if retryCount < 0 {
		retryCount = 0
	}
	if !resolved && toolAuditor != nil {
		toolAuditor.RecordToolVerification(ctx, "terminate_connection", "escalation_required")
	}
	if !resolved {
		return PsqlResult{
			Output: fmt.Sprintf(
				"VERIFICATION FAILED: PID %d is still present in pg_stat_activity after termination.\n"+
					"ESCALATION REQUIRED: The backend ignored SIGTERM.\n"+
					"Next steps (in order):\n"+
					"  1. Retry as a superuser role (pg_terminate_backend requires pg_signal_backend for non-owned backends).\n"+
					"  2. OS-level: kill -9 <os_pid> on the database host (find os_pid via pg_stat_activity).\n\n"+
					"--- Session details ---\n%s\n--- Termination result ---\n%s",
				args.PID, formatConnectionPlan(plan), output),
			VerifyStatus: "escalation_required",
			RetryCount:   retryCount,
		}, nil
	}

	// Step 3: return plan context + execution result so the agent can relay both.
	return PsqlResult{
		Output:       formatConnectionPlan(plan) + "\n--- Result ---\n" + output,
		VerifyStatus: "ok",
		RetryCount:   retryCount,
	}, nil
}

func terminateConnectionTool(ctx agent.ToolContext, args TerminateConnectionArgs) (PsqlResult, error) {
	return terminateConnectionImpl(ctx, args)
}

// TerminateIdleConnectionsArgs defines arguments for the terminate_idle_connections tool.
type TerminateIdleConnectionsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	IdleMinutes      int    `json:"idle_minutes" jsonschema:"required,Terminate connections idle longer than this many minutes. Use 0 to terminate all idle connections regardless of age (no minimum). The default recommended minimum is 5 to protect legitimate short-lived connections; use 0 only when an explicit connection overload requires terminating all idle sessions."`
	Database         string `json:"database,omitempty" jsonschema:"Limit termination to connections in this specific database. If empty, targets all databases."`
	DryRun           bool   `json:"dry_run,omitempty" jsonschema:"If true, only list connections that would be terminated without actually terminating them. Defaults to false."`
	// ExcludeApplications spares sessions by application_name. It is for sessions
	// a human has said must not be killed (a batch loader holding staging state
	// between batches); the database cannot tell them from any other idle session.
	ExcludeApplications []string `json:"exclude_applications,omitempty" jsonschema:"Application names (pg_stat_activity.application_name) whose sessions must NOT be terminated, e.g. a batch loader that an operator has said to protect. Letters, digits, underscore, dot and hyphen only. Leave empty unless a playbook or operator names the applications to protect."`
}

// appNameRe limits exclude_applications to plain identifiers so the list can be
// embedded in SQL without quoting tricks.
var appNameRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// applicationExcludeFilter returns the SQL fragment that spares the named
// applications, or "" when the list is empty. A name outside appNameRe is an
// error rather than being escaped, so a malformed protection list never
// silently widens what gets terminated.
func applicationExcludeFilter(names []string) (string, error) {
	if len(names) == 0 {
		return "", nil
	}
	quoted := make([]string, 0, len(names))
	for _, n := range names {
		if !appNameRe.MatchString(n) {
			return "", fmt.Errorf("exclude_applications: %q is not a plain application name (letters, digits, _ . - only)", n)
		}
		quoted = append(quoted, "'"+n+"'")
	}
	return "AND application_name NOT IN (" + strings.Join(quoted, ", ") + ")", nil
}

func terminateIdleConnectionsImpl(ctx context.Context, args TerminateIdleConnectionsArgs) (PsqlResult, error) {
	if args.IdleMinutes < 0 {
		return PsqlResult{Output: "ERROR: idle_minutes must be 0 or greater (0 = no age filter)."}, nil
	}

	dbFilter := ""
	if args.Database != "" {
		dbFilter = fmt.Sprintf("AND datname = '%s'", strings.ReplaceAll(args.Database, "'", "''"))
	}
	appFilter, err := applicationExcludeFilter(args.ExcludeApplications)
	if err != nil {
		return PsqlResult{Output: "ERROR: " + err.Error()}, nil
	}
	dbFilter += " " + appFilter

	action := policy.ActionDestructive
	if args.DryRun {
		action = policy.ActionRead
	}

	if args.DryRun {
		query := fmt.Sprintf(`SELECT pid, usename, datname, application_name, client_addr, state,
	EXTRACT(EPOCH FROM (now() - state_change))::int / 60 AS idle_minutes,
	LEFT(query, 100) AS last_query
FROM pg_stat_activity
WHERE state = 'idle'
  AND state_change < now() - INTERVAL '%d minutes'
  AND pid != pg_backend_pid()
  %s
ORDER BY state_change ASC;`, args.IdleMinutes, dbFilter)
		output, err := runPsqlAs(ctx, args.ConnectionString, query, "terminate_idle_connections", action, "")
		if err != nil {
			return errorResult("terminate_idle_connections", args.ConnectionString, err), nil
		}
		if strings.Contains(output, "(0 rows)") {
			return PsqlResult{Output: fmt.Sprintf("[DRY RUN] No idle connections older than %d minutes found.", args.IdleMinutes)}, nil
		}
		return PsqlResult{Output: "[DRY RUN] Would terminate:\n" + output}, nil
	}

	query := fmt.Sprintf(`SELECT count(*) AS terminated
FROM (
  SELECT pg_terminate_backend(pid) AS terminated
  FROM pg_stat_activity
  WHERE state = 'idle'
    AND state_change < now() - INTERVAL '%d minutes'
    AND pid != pg_backend_pid()
    %s
) t
WHERE terminated IS TRUE;`, args.IdleMinutes, dbFilter)
	output, err := runPsqlAs(ctx, args.ConnectionString, query, "terminate_idle_connections", action, "")
	if err != nil {
		return errorResult("terminate_idle_connections", args.ConnectionString, err), nil
	}

	// runPsqlAs uses parseRowsAffected which only reads DELETE/UPDATE/INSERT tags.
	// terminate_idle_connections uses SELECT count(*), so we must parse the terminated
	// count explicitly and run a second post-execution blast-radius check.
	if policyEnforcer != nil {
		dbInfo, err := resolveDatabaseInfo(args.ConnectionString)
		if err != nil {
			return errorResult("terminate_idle_connections", args.ConnectionString, err), nil
		}
		terminated := parseTerminatedCount(output)
		if postErr := policyEnforcer.CheckDatabaseResult(ctx, dbInfo.Name, action, dbInfo.Tags, agentutil.ToolOutcome{
			RowsAffected: terminated,
		}); postErr != nil {
			return errorResult("terminate_idle_connections", args.ConnectionString, postErr), nil
		}
	}

	return PsqlResult{Output: output}, nil
}

func terminateIdleConnectionsTool(ctx agent.ToolContext, args TerminateIdleConnectionsArgs) (PsqlResult, error) {
	return terminateIdleConnectionsImpl(ctx, args)
}

// ResumeWalReplayArgs defines arguments for the resume_wal_replay tool.
type ResumeWalReplayArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string for the REPLICA (standby) instance — not the primary."`
}

func resumeWalReplayImpl(ctx context.Context, args ResumeWalReplayArgs) (PsqlResult, error) {
	output, err := runPsqlAs(ctx, args.ConnectionString, "SELECT pg_wal_replay_resume();",
		"resume_wal_replay", policy.ActionWrite,
		"Resume WAL replay on a paused standby to reduce replication lag")
	if err != nil {
		return errorResult("resume_wal_replay", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func resumeWalReplayTool(ctx agent.ToolContext, args ResumeWalReplayArgs) (PsqlResult, error) {
	return resumeWalReplayImpl(ctx, args)
}

// tableNameRe matches schema.table identifiers — alphanumeric and underscore only.
// Prevents SQL injection in run_vacuum.
var tableNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*\.[a-zA-Z_][a-zA-Z0-9_]*$`)

// identRe matches plain identifiers — alphanumeric and underscore only.
// Used to validate slot names and setting names.
var identRe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.]*$`)

// RunVacuumArgs defines arguments for the run_vacuum tool.
type RunVacuumArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string or server ID from infrastructure config."`
	Table            string `json:"table" jsonschema:"required,Table to vacuum in schema.table format (e.g. public.orders)."`
	Analyze          *bool  `json:"analyze,omitempty" jsonschema:"Also run ANALYZE to refresh planner statistics. Defaults to true."`
}

func runVacuumImpl(ctx context.Context, args RunVacuumArgs) (PsqlResult, error) {
	if !tableNameRe.MatchString(args.Table) {
		return errorResult("run_vacuum", args.ConnectionString, fmt.Errorf("invalid table name %q: must be schema.table with alphanumeric/underscore identifiers", args.Table)), nil
	}
	parts := strings.SplitN(args.Table, ".", 2)
	quoted := fmt.Sprintf(`"%s"."%s"`, parts[0], parts[1])

	analyze := true
	if args.Analyze != nil {
		analyze = *args.Analyze
	}
	cmd := "VACUUM"
	if analyze {
		cmd = "VACUUM ANALYZE"
	}
	sql := fmt.Sprintf("%s %s;", cmd, quoted)

	output, err := runPsqlAs(ctx, args.ConnectionString, sql, "run_vacuum", policy.ActionWrite,
		fmt.Sprintf("Reclaim dead tuples from %s", args.Table))
	if err != nil {
		return errorResult("run_vacuum", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func runVacuumTool(ctx agent.ToolContext, args RunVacuumArgs) (PsqlResult, error) {
	return runVacuumImpl(ctx, args)
}

// DropReplicationSlotArgs defines arguments for the drop_replication_slot tool.
type DropReplicationSlotArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string or server ID from infrastructure config."`
	SlotName         string `json:"slot_name" jsonschema:"required,Name of the inactive replication slot to drop. Irreversible — the replica cannot reconnect after the slot is dropped."`
}

func dropReplicationSlotImpl(ctx context.Context, args DropReplicationSlotArgs) (PsqlResult, error) {
	if !identRe.MatchString(args.SlotName) {
		return errorResult("drop_replication_slot", args.ConnectionString, fmt.Errorf("invalid slot name %q: must contain only alphanumeric characters and underscores", args.SlotName)), nil
	}
	// Single-quote escape (slot names are alphanumeric only, so this is defense in depth).
	escaped := strings.ReplaceAll(args.SlotName, "'", "''")
	sql := fmt.Sprintf("SELECT pg_drop_replication_slot('%s');", escaped)

	output, err := runPsqlAs(ctx, args.ConnectionString, sql, "drop_replication_slot", policy.ActionDestructive,
		fmt.Sprintf("Drop inactive replication slot %q to allow WAL recycling", args.SlotName))
	if err != nil {
		return errorResult("drop_replication_slot", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func dropReplicationSlotTool(ctx agent.ToolContext, args DropReplicationSlotArgs) (PsqlResult, error) {
	return dropReplicationSlotImpl(ctx, args)
}

// ResetPgSettingArgs defines arguments for the reset_pg_setting tool.
type ResetPgSettingArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string or server ID from infrastructure config."`
	SettingName      string `json:"setting_name" jsonschema:"required,Name of the PostgreSQL setting to reset to its compiled-in default via ALTER SYSTEM RESET, followed by pg_reload_conf(). Example: bgwriter_lru_maxpages."`
}

func resetPgSettingImpl(ctx context.Context, args ResetPgSettingArgs) (PsqlResult, error) {
	if !identRe.MatchString(args.SettingName) {
		return errorResult("reset_pg_setting", args.ConnectionString, fmt.Errorf("invalid setting name %q: must contain only alphanumeric characters, underscores, and dots", args.SettingName)), nil
	}
	// ALTER SYSTEM cannot run inside a transaction block. psql -c "stmt1; stmt2"
	// wraps multiple statements in an implicit transaction, so we split into two
	// separate invocations: one for ALTER SYSTEM RESET, one for pg_reload_conf().
	plan := fmt.Sprintf("Reset %s to compiled default and reload configuration", args.SettingName)
	resetSQL := fmt.Sprintf("ALTER SYSTEM RESET %s;", args.SettingName)
	out1, err := runPsqlAs(ctx, args.ConnectionString, resetSQL, "reset_pg_setting", policy.ActionWrite, plan)
	if err != nil {
		return errorResult("reset_pg_setting", args.ConnectionString, err), nil
	}
	out2, err := runPsqlAs(ctx, args.ConnectionString, "SELECT pg_reload_conf();", "reset_pg_setting", policy.ActionWrite, plan)
	if err != nil {
		return errorResult("reset_pg_setting", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: out1 + "\n" + out2}, nil
}

func resetPgSettingTool(ctx agent.ToolContext, args ResetPgSettingArgs) (PsqlResult, error) {
	return resetPgSettingImpl(ctx, args)
}

// SetArchiveCommandArgs defines arguments for the set_archive_command tool.
type SetArchiveCommandArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string or server ID from infrastructure config."`
	Command          string `json:"command" jsonschema:"required,The exact archive_command value to set via ALTER SYSTEM SET, followed by pg_reload_conf(). Must be an explicit, known-correct value — e.g. one confirmed from a get_saved_snapshots reading recorded before the failure, or one an operator supplied directly. Never guess or invent a plausible-looking command."`
}

// setArchiveCommandImpl is deliberately narrower than reset_pg_setting: it
// sets a specific, caller-supplied value rather than resetting to Postgres's
// compiled-in default (which, for archive_command, is an empty string —
// itself a broken configuration under archive_mode=on, not a fix). See
// pbs_db_backup_archiving_remediate's guidance for where Command is
// expected to come from.
func setArchiveCommandImpl(ctx context.Context, args SetArchiveCommandArgs) (PsqlResult, error) {
	escaped := strings.ReplaceAll(args.Command, "'", "''")
	sql := fmt.Sprintf("ALTER SYSTEM SET archive_command = '%s';", escaped)

	out1, err := runPsqlAs(ctx, args.ConnectionString, sql, "set_archive_command", policy.ActionWrite,
		fmt.Sprintf("Set archive_command to %q and reload configuration", args.Command))
	if err != nil {
		return errorResult("set_archive_command", args.ConnectionString, err), nil
	}
	out2, err := runPsqlAs(ctx, args.ConnectionString, "SELECT pg_reload_conf();", "set_archive_command", policy.ActionWrite,
		fmt.Sprintf("Set archive_command to %q and reload configuration", args.Command))
	if err != nil {
		return errorResult("set_archive_command", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: out1 + "\n" + out2}, nil
}

func setArchiveCommandTool(ctx agent.ToolContext, args SetArchiveCommandArgs) (PsqlResult, error) {
	return setArchiveCommandImpl(ctx, args)
}

// ResetCacheStatsArgs defines arguments for the reset_cache_stats tool.
type ResetCacheStatsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string or server ID from infrastructure config."`
}

func resetCacheStatsImpl(ctx context.Context, args ResetCacheStatsArgs) (PsqlResult, error) {
	output, err := runPsqlAs(ctx, args.ConnectionString, "SELECT pg_stat_reset();", "reset_cache_stats", policy.ActionWrite,
		"reset_cache_stats: clear pg_stat_database counters so cache hit ratio reflects current state")
	if err != nil {
		return errorResult("reset_cache_stats", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: "Cache statistics reset. blks_hit and blks_read counters cleared — ratio will reflect only activity after this point.\n" + output}, nil
}

func resetCacheStatsTool(ctx agent.ToolContext, args ResetCacheStatsArgs) (PsqlResult, error) {
	return resetCacheStatsImpl(ctx, args)
}

// argsToStruct converts a map[string]any to a typed struct via JSON round-trip.
// Used by the direct tool registry to adapt gateway requests to typed tool args.
func argsToStruct[T any](args map[string]any) (T, error) {
	var result T
	data, err := json.Marshal(args)
	if err != nil {
		return result, err
	}
	return result, json.Unmarshal(data, &result)
}

// NewDatabaseDirectRegistry builds a DirectToolRegistry for all database tools.
// These handlers are invoked via POST /tool/{name} on the agent HTTP server,
// bypassing the LLM layer for deterministic fleet job execution.
// ---------------------------------------------------------------------------
// get_pg_settings
// ---------------------------------------------------------------------------

// GetPgSettingsArgs defines arguments for the get_pg_settings tool.
type GetPgSettingsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	Category         string `json:"category,omitempty" jsonschema:"Filter by settings category (e.g. 'autovacuum', 'memory'). Empty returns all non-default settings."`
	ShowAll          bool   `json:"show_all,omitempty" jsonschema:"If true, return all settings not just non-default ones. Can produce large output."`
}

func getPgSettingsImpl(ctx context.Context, args GetPgSettingsArgs) (PsqlResult, error) {
	var where string
	if args.ShowAll {
		where = "1=1"
	} else {
		where = "source NOT IN ('default', 'override')"
	}
	categoryFilter := ""
	if args.Category != "" {
		categoryFilter = fmt.Sprintf(" AND category ILIKE '%%%s%%'", strings.ReplaceAll(args.Category, "'", "''"))
	}
	query := fmt.Sprintf(`SELECT
		category,
		name,
		setting,
		unit,
		boot_val as default_value,
		source,
		short_desc
	FROM pg_settings
	WHERE %s%s
	ORDER BY category, name;`, where, categoryFilter)

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_pg_settings")
	if err != nil {
		return errorResult("get_pg_settings", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		msg := "All settings are at their default values."
		if args.Category != "" {
			msg = fmt.Sprintf("All %q category settings are at their default values.", args.Category)
		}
		return PsqlResult{Output: msg}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getPgSettingsTool(ctx agent.ToolContext, args GetPgSettingsArgs) (PsqlResult, error) {
	return getPgSettingsImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_extensions
// ---------------------------------------------------------------------------

// GetExtensionsArgs defines arguments for the get_extensions tool.
type GetExtensionsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getExtensionsImpl(ctx context.Context, args GetExtensionsArgs) (PsqlResult, error) {
	query := `SELECT
		name,
		installed_version,
		default_version,
		comment
	FROM pg_available_extensions
	WHERE installed_version IS NOT NULL
	ORDER BY name;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_extensions")
	if err != nil {
		return errorResult("get_extensions", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: "No extensions installed."}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getExtensionsTool(ctx agent.ToolContext, args GetExtensionsArgs) (PsqlResult, error) {
	return getExtensionsImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_baseline
// ---------------------------------------------------------------------------

// GetBaselineArgs defines arguments for the get_baseline tool.
type GetBaselineArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getBaselineImpl(ctx context.Context, args GetBaselineArgs) (PsqlResult, error) {
	conn := args.ConnectionString
	sections := []struct {
		name string
		fn   func() (PsqlResult, error)
	}{
		{"Server Info", func() (PsqlResult, error) {
			return getServerInfoImpl(ctx, GetServerInfoArgs{ConnectionString: conn})
		}},
		{"PG Settings (non-default)", func() (PsqlResult, error) {
			return getPgSettingsImpl(ctx, GetPgSettingsArgs{ConnectionString: conn})
		}},
		{"Extensions", func() (PsqlResult, error) {
			return getExtensionsImpl(ctx, GetExtensionsArgs{ConnectionString: conn})
		}},
		{"Disk Usage", func() (PsqlResult, error) {
			return getDiskUsageImpl(ctx, GetDiskUsageArgs{ConnectionString: conn})
		}},
	}

	var sb strings.Builder
	for _, s := range sections {
		sb.WriteString("══════════════════════════════════════════\n")
		sb.WriteString("  " + s.name + "\n")
		sb.WriteString("══════════════════════════════════════════\n")
		result, err := s.fn()
		if err != nil {
			fmt.Fprintf(&sb, "  WARNING: failed to collect %s: %v\n\n", s.name, err)
			continue
		}
		sb.WriteString(result.Output)
		sb.WriteString("\n")
	}
	return PsqlResult{Output: sb.String()}, nil
}

func getBaselineTool(ctx agent.ToolContext, args GetBaselineArgs) (PsqlResult, error) {
	result, err := getBaselineImpl(ctx, args)
	if err == nil && result.Output != "" {
		// Persist the result so get_saved_snapshots can retrieve it later.
		// This covers the A2A/LLM path; the direct-tool path is persisted by the gateway.
		dbInfo, _ := resolveDatabaseInfo(args.ConnectionString)
		serverName := dbInfo.Name
		if serverName == "" {
			serverName = args.ConnectionString
		}
		argsJSON, _ := json.Marshal(args)
		go persistToolResult(context.WithoutCancel(ctx), "get_baseline", serverName, string(argsJSON), result.Output)
	}
	return result, err
}

// ---------------------------------------------------------------------------
// get_slow_queries
// ---------------------------------------------------------------------------

// GetSlowQueriesArgs defines arguments for the get_slow_queries tool.
type GetSlowQueriesArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	Limit            int    `json:"limit,omitempty" jsonschema:"Number of top queries to return by total execution time (default 10)."`
}

func getSlowQueriesImpl(ctx context.Context, args GetSlowQueriesArgs) (PsqlResult, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}

	// Pre-check: verify pg_stat_statements is installed before querying it.
	// This avoids a noisy ERROR log from a known-benign missing-extension case.
	checkOut, err := runPsqlWithToolName(ctx, args.ConnectionString,
		`SELECT 1 FROM pg_extension WHERE extname = 'pg_stat_statements';`,
		"get_slow_queries")
	if err != nil {
		return errorResult("get_slow_queries", args.ConnectionString, err), nil
	}
	if !strings.Contains(checkOut, "1") {
		return PsqlResult{Output: "pg_stat_statements extension is not installed. Enable it with: CREATE EXTENSION pg_stat_statements; and add it to shared_preload_libraries in postgresql.conf."}, nil
	}

	query := fmt.Sprintf(`SELECT
		LEFT(query, 120) as query,
		calls,
		ROUND(total_exec_time::numeric, 2) as total_ms,
		ROUND(mean_exec_time::numeric, 2) as mean_ms,
		ROUND(max_exec_time::numeric, 2) as max_ms,
		rows
	FROM pg_stat_statements
	ORDER BY total_exec_time DESC
	LIMIT %d;`, limit)

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_slow_queries")
	if err != nil {
		return errorResult("get_slow_queries", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: "No queries recorded yet. pg_stat_statements resets on server restart."}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getSlowQueriesTool(ctx agent.ToolContext, args GetSlowQueriesArgs) (PsqlResult, error) {
	return getSlowQueriesImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_vacuum_status
// ---------------------------------------------------------------------------

// GetVacuumStatusArgs defines arguments for the get_vacuum_status tool.
type GetVacuumStatusArgs struct {
	ConnectionString string  `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	MinDeadRatio     float64 `json:"min_dead_ratio,omitempty" jsonschema:"Only show tables with a dead row ratio >= this value (0–100). Default 0 returns all tables."`
}

func getVacuumStatusImpl(ctx context.Context, args GetVacuumStatusArgs) (PsqlResult, error) {
	query := fmt.Sprintf(`SELECT
		schemaname,
		relname as table_name,
		n_live_tup as live_rows,
		n_dead_tup as dead_rows,
		ROUND(100.0 * n_dead_tup / NULLIF(n_live_tup + n_dead_tup, 0), 2) as dead_ratio_pct,
		last_vacuum,
		last_autovacuum,
		last_analyze,
		last_autoanalyze,
		autovacuum_count,
		autoanalyze_count
	FROM pg_stat_user_tables
	WHERE ROUND(100.0 * n_dead_tup / NULLIF(n_live_tup + n_dead_tup, 0), 2) >= %g
	ORDER BY n_dead_tup DESC
	LIMIT 30;`, args.MinDeadRatio)

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_vacuum_status")
	if err != nil {
		return errorResult("get_vacuum_status", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: fmt.Sprintf("No tables with dead row ratio >= %.0f%%. Vacuum health looks good.", args.MinDeadRatio)}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getVacuumStatusTool(ctx agent.ToolContext, args GetVacuumStatusArgs) (PsqlResult, error) {
	return getVacuumStatusImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_disk_usage
// ---------------------------------------------------------------------------

// GetDiskUsageArgs defines arguments for the get_disk_usage tool.
type GetDiskUsageArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	TopN             int    `json:"top_n,omitempty" jsonschema:"Number of largest tables to include (default 10)."`
}

func getDiskUsageImpl(ctx context.Context, args GetDiskUsageArgs) (PsqlResult, error) {
	topN := args.TopN
	if topN <= 0 {
		topN = 10
	}
	// Part 1: database-level sizes
	dbQuery := `SELECT
		datname as database,
		pg_size_pretty(pg_database_size(datname)) as size,
		pg_database_size(datname) as size_bytes
	FROM pg_database
	WHERE datistemplate = false
	ORDER BY pg_database_size(datname) DESC;`

	dbOut, err := runPsqlWithToolName(ctx, args.ConnectionString, dbQuery, "get_disk_usage")
	if err != nil {
		return errorResult("get_disk_usage", args.ConnectionString, err), nil
	}

	// Part 2: top-N tables across all schemas
	tableQuery := fmt.Sprintf(`SELECT
		schemaname,
		relname as table_name,
		pg_size_pretty(pg_total_relation_size(relid)) as total_size,
		pg_size_pretty(pg_relation_size(relid)) as table_size,
		pg_size_pretty(pg_total_relation_size(relid) - pg_relation_size(relid)) as index_size
	FROM pg_stat_user_tables
	ORDER BY pg_total_relation_size(relid) DESC
	LIMIT %d;`, topN)

	tableOut, err := runPsqlWithToolName(ctx, args.ConnectionString, tableQuery, "get_disk_usage")
	if err != nil {
		return errorResult("get_disk_usage", args.ConnectionString, err), nil
	}

	return PsqlResult{Output: "-- Database Sizes --\n" + dbOut + "\n-- Top " + strconv.Itoa(topN) + " Tables by Disk Usage --\n" + tableOut}, nil
}

func getDiskUsageTool(ctx agent.ToolContext, args GetDiskUsageArgs) (PsqlResult, error) {
	return getDiskUsageImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_bgwriter_stats
// ---------------------------------------------------------------------------

// GetBgwriterStatsArgs defines arguments for the get_bgwriter_stats tool.
type GetBgwriterStatsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getBgwriterStatsImpl(ctx context.Context, args GetBgwriterStatsArgs) (PsqlResult, error) {
	// PG17 split pg_stat_bgwriter: checkpoint columns moved to pg_stat_checkpointer.
	// Detect version first, then query the right view(s).
	verOut, err := runPsql(ctx, args.ConnectionString,
		"SELECT current_setting('server_version_num')::int AS v")
	if err != nil {
		return errorResult("get_bgwriter_stats", args.ConnectionString, err), nil
	}
	verRow := parseExpandedRow(verOut)
	versionNum := 0
	if s, ok := verRow["v"]; ok {
		_, _ = fmt.Sscanf(s, "%d", &versionNum)
	}

	var query string
	if versionNum >= 180000 {
		// PG18 stripped pg_stat_bgwriter further: buffers_backend and
		// buffers_backend_fsync were removed (they live in pg_stat_io now).
		// pg_stat_checkpointer column names are the same as in PG17.
		query = `SELECT
			c.num_timed        AS checkpoints_timed,
			c.num_requested    AS checkpoints_req,
			round(c.write_time::numeric / 1000, 2)  AS checkpoint_write_secs,
			round(c.sync_time::numeric  / 1000, 2)  AS checkpoint_sync_secs,
			c.buffers_written  AS buffers_checkpoint,
			b.buffers_clean,
			b.maxwritten_clean,
			0                  AS buffers_backend,
			0                  AS buffers_backend_fsync,
			b.buffers_alloc,
			b.stats_reset
		FROM pg_stat_checkpointer c, pg_stat_bgwriter b;`
	} else if versionNum >= 170000 {
		// PG17: checkpoint columns moved to pg_stat_checkpointer with new names;
		// pg_stat_bgwriter still has buffers_backend and buffers_backend_fsync.
		//   checkpoints_timed  → num_timed
		//   checkpoints_req    → num_requested
		//   checkpoint_write_time → write_time / checkpoint_sync_time → sync_time
		//   buffers_checkpoint → buffers_written
		query = `SELECT
			c.num_timed        AS checkpoints_timed,
			c.num_requested    AS checkpoints_req,
			round(c.write_time::numeric / 1000, 2)  AS checkpoint_write_secs,
			round(c.sync_time::numeric  / 1000, 2)  AS checkpoint_sync_secs,
			c.buffers_written  AS buffers_checkpoint,
			b.buffers_clean,
			b.maxwritten_clean,
			b.buffers_backend,
			b.buffers_backend_fsync,
			b.buffers_alloc,
			b.stats_reset
		FROM pg_stat_checkpointer c, pg_stat_bgwriter b;`
	} else {
		query = `SELECT
			checkpoints_timed,
			checkpoints_req,
			round(checkpoint_write_time::numeric / 1000, 2) AS checkpoint_write_secs,
			round(checkpoint_sync_time::numeric  / 1000, 2) AS checkpoint_sync_secs,
			buffers_checkpoint,
			buffers_clean,
			maxwritten_clean,
			buffers_backend,
			buffers_backend_fsync,
			buffers_alloc,
			stats_reset
		FROM pg_stat_bgwriter;`
	}

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_bgwriter_stats")
	if err != nil {
		return errorResult("get_bgwriter_stats", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func getBgwriterStatsTool(ctx agent.ToolContext, args GetBgwriterStatsArgs) (PsqlResult, error) {
	return getBgwriterStatsImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_wait_events
// ---------------------------------------------------------------------------

// GetWaitEventsArgs defines arguments for the get_wait_events tool.
type GetWaitEventsArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getWaitEventsImpl(ctx context.Context, args GetWaitEventsArgs) (PsqlResult, error) {
	query := `SELECT
		wait_event_type,
		wait_event,
		count(*) as sessions,
		string_agg(state, ', ' ORDER BY state) as states
	FROM pg_stat_activity
	WHERE wait_event IS NOT NULL
	  AND pid <> pg_backend_pid()
	GROUP BY wait_event_type, wait_event
	ORDER BY sessions DESC;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_wait_events")
	if err != nil {
		return errorResult("get_wait_events", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: "No sessions currently waiting."}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getWaitEventsTool(ctx agent.ToolContext, args GetWaitEventsArgs) (PsqlResult, error) {
	return getWaitEventsImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// get_blocking_queries
// ---------------------------------------------------------------------------

// GetBlockingQueriesArgs defines arguments for the get_blocking_queries tool.
type GetBlockingQueriesArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
}

func getBlockingQueriesImpl(ctx context.Context, args GetBlockingQueriesArgs) (PsqlResult, error) {
	query := `SELECT
		blocked_locks.pid AS blocked_pid,
		blocked_activity.usename AS blocked_user,
		blocked_activity.application_name AS blocked_app,
		blocked_activity.wait_event_type AS wait_type,
		blocked_activity.wait_event,
		blocking_locks.pid AS blocking_pid,
		blocking_activity.usename AS blocking_user,
		blocking_locks.mode AS lock_mode,
		COALESCE(rel.relname, '(relation unknown)') AS relation,
		now() - blocked_activity.xact_start AS blocked_duration,
		LEFT(blocked_activity.query, 100) AS blocked_query,
		LEFT(blocking_activity.query, 100) AS blocking_query
	FROM pg_catalog.pg_locks blocked_locks
	JOIN pg_catalog.pg_stat_activity blocked_activity
		ON blocked_activity.pid = blocked_locks.pid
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
	JOIN pg_catalog.pg_stat_activity blocking_activity
		ON blocking_activity.pid = blocking_locks.pid
	LEFT JOIN pg_catalog.pg_class rel
		ON rel.oid = blocked_locks.relation
	WHERE NOT blocked_locks.granted
	ORDER BY blocked_duration DESC NULLS LAST;`

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, query, "get_blocking_queries")
	if err != nil {
		return errorResult("get_blocking_queries", args.ConnectionString, err), nil
	}
	if strings.TrimSpace(output) == "" || strings.Contains(output, "(0 rows)") {
		return PsqlResult{Output: "No blocking queries found."}, nil
	}
	return PsqlResult{Output: output}, nil
}

func getBlockingQueriesTool(ctx agent.ToolContext, args GetBlockingQueriesArgs) (PsqlResult, error) {
	return getBlockingQueriesImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// explain_query
// ---------------------------------------------------------------------------

// ExplainQueryArgs defines arguments for the explain_query tool.
type ExplainQueryArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	Query            string `json:"query" jsonschema:"required,SQL query to explain. Must be a SELECT/WITH statement unless allow_dml is true."`
	AllowDML         bool   `json:"allow_dml,omitempty" jsonschema:"If false (default), rejects non-SELECT/WITH statements. If true, runs EXPLAIN ANALYZE inside BEGIN/ROLLBACK so DML executes but is never committed."`
}

func explainQueryImpl(ctx context.Context, args ExplainQueryArgs) (PsqlResult, error) {
	if args.Query == "" {
		return PsqlResult{Output: "explain_query: query is required"}, nil
	}

	// Exactly one statement: psql -c runs every statement in the string, so a
	// second one would run outside the transaction below, unexplained and
	// committed. A trailing semicolon is fine; any other one is refused,
	// even inside a string literal (conservative: a plan rarely needs one).
	query := strings.TrimRight(strings.TrimSpace(args.Query), "; \t\r\n")
	if strings.Contains(query, ";") {
		return PsqlResult{Output: "explain_query: exactly one SQL statement is accepted (no ';' except a trailing one)."}, nil
	}

	trimmed := strings.ToUpper(query)
	isDML := !strings.HasPrefix(trimmed, "SELECT") &&
		!strings.HasPrefix(trimmed, "WITH") &&
		!strings.HasPrefix(trimmed, "EXPLAIN") &&
		!strings.HasPrefix(trimmed, "TABLE")

	if isDML && !args.AllowDML {
		return PsqlResult{Output: "explain_query: only SELECT/WITH queries are allowed by default. Set allow_dml=true to EXPLAIN DML statements (they will be wrapped in BEGIN/ROLLBACK and not committed)."}, nil
	}

	// EXPLAIN ANALYZE executes the statement, so it always runs in a
	// transaction that is rolled back, read-only unless allow_dml asks for a
	// DML plan: explain_query is a read tool, and nothing it runs may change
	// data. (A query calling a server function with side effects still runs
	// it: read-only blocks writes to tables, not every function.)
	begin := "BEGIN READ ONLY"
	if isDML && args.AllowDML {
		begin = "BEGIN"
	}
	psqlQuery := fmt.Sprintf("%s; EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) %s; ROLLBACK;", begin, query)

	output, err := runPsqlWithToolName(ctx, args.ConnectionString, psqlQuery, "explain_query")
	if err != nil {
		return errorResult("explain_query", args.ConnectionString, err), nil
	}
	return PsqlResult{Output: output}, nil
}

func explainQueryTool(ctx agent.ToolContext, args ExplainQueryArgs) (PsqlResult, error) {
	return explainQueryImpl(ctx, args)
}

// ---------------------------------------------------------------------------
// read_pg_log
// ---------------------------------------------------------------------------

const (
	pgLogReadBytes    = 131072 // 128 KB — enough for ~1000 typical log lines
	pgLogDefaultLines = 100
	pgLogMaxLines     = 500
)

// GetPgLogArgs defines arguments for the read_pg_log tool.
type GetPgLogArgs struct {
	ConnectionString string `json:"connection_string,omitempty" jsonschema:"PostgreSQL connection string. If empty, uses environment defaults."`
	Lines            int    `json:"lines,omitempty" jsonschema:"Number of recent log lines to return (default 100, max 500)."`
	Filter           string `json:"filter,omitempty" jsonschema:"Only return lines containing this string (case-insensitive). Useful for: ERROR, FATAL, PANIC, or a specific parameter name."`
}

func getPgLogImpl(ctx context.Context, args GetPgLogArgs) (PsqlResult, error) {
	lines := args.Lines
	if lines <= 0 {
		lines = pgLogDefaultLines
	}
	if lines > pgLogMaxLines {
		lines = pgLogMaxLines
	}

	// pg_ls_logdir() + pg_read_file() require PostgreSQL ≥ 10 and superuser or
	// pg_read_server_files. log_directory may be absolute (/var/log/postgresql)
	// or relative to data_directory (pg_log) — handle both.
	query := fmt.Sprintf(`
WITH latest AS (
  SELECT
    CASE WHEN current_setting('log_directory') LIKE '/%%'
      THEN current_setting('log_directory') || '/' || name
      ELSE current_setting('data_directory') || '/' || current_setting('log_directory') || '/' || name
    END AS path,
    size
  FROM pg_ls_logdir()
  ORDER BY modification DESC
  LIMIT 1
)
SELECT COALESCE(
  pg_read_file(path, GREATEST(0, size - %d), LEAST(size, %d)),
  ''
)
FROM latest;`, pgLogReadBytes, pgLogReadBytes)

	raw, err := runPsqlTuples(ctx, args.ConnectionString, query, "read_pg_log")
	if err != nil {
		errStr := err.Error()
		if strings.Contains(errStr, "pg_ls_logdir") && strings.Contains(errStr, "permission denied") {
			return PsqlResult{Output: "read_pg_log: permission denied for pg_ls_logdir — the database user lacks the pg_read_server_files privilege or superuser role.\n\nFor Kubernetes-managed PostgreSQL, use the k8s agent's get_pod_logs tool on the postgres pod instead (e.g. kubectl logs <pod> -n <namespace>)."}, nil
		}
		if strings.Contains(errStr, "could not open directory") || strings.Contains(errStr, "No such file or directory") {
			return PsqlResult{Output: "read_pg_log: log directory does not exist — logging_collector is likely disabled on this server. Enable it by setting logging_collector=on and log_destination=stderr in postgresql.conf, then restart PostgreSQL."}, nil
		}
		return errorResult("read_pg_log", args.ConnectionString, err), nil
	}

	content := strings.TrimRight(raw, "\n")
	if content == "" {
		return PsqlResult{Output: "read_pg_log: no log content found. Check that logging_collector=on and log_destination includes stderr or csvlog."}, nil
	}

	allLines := strings.Split(content, "\n")

	filterLower := strings.ToLower(strings.TrimSpace(args.Filter))
	if filterLower != "" {
		filtered := allLines[:0]
		for _, l := range allLines {
			if strings.Contains(strings.ToLower(l), filterLower) {
				filtered = append(filtered, l)
			}
		}
		allLines = filtered
		if len(allLines) == 0 {
			return PsqlResult{Output: fmt.Sprintf("read_pg_log: no log lines matched filter %q.", args.Filter)}, nil
		}
	}

	if len(allLines) > lines {
		allLines = allLines[len(allLines)-lines:]
	}

	header := fmt.Sprintf("=== PostgreSQL Log (last %d lines", len(allLines))
	if filterLower != "" {
		header += fmt.Sprintf(", filter=%q", args.Filter)
	}
	header += ") ===\n"

	return PsqlResult{Output: header + strings.Join(allLines, "\n")}, nil
}

func getPgLogTool(ctx agent.ToolContext, args GetPgLogArgs) (PsqlResult, error) {
	return getPgLogImpl(ctx, args)
}

// runPsqlTuples executes a read-only psql query and returns the raw column
// value without any formatting (-t -A flags, tuples-only unaligned output).
// Use this instead of runPsqlWithToolName when the result is large text that
// would be corrupted by psql's expanded (-x) column wrapping, e.g. pg_read_file.
func runPsqlTuples(ctx context.Context, connStr string, query string, toolName string) (string, error) {
	dbInfo, err := resolveDatabaseInfo(connStr)
	if err != nil {
		return "", err
	}

	if policyEnforcer != nil {
		note := ""
		if !dbInfo.IsFromInfraConfig {
			note = "connection string not found in infraConfig; no tags available for policy matching"
		}
		policyCtx := agentutil.WithToolName(ctx, toolName)
		if err := policyEnforcer.CheckDatabase(policyCtx, dbInfo.Name, policy.ActionRead, dbInfo.Tags, note, dbInfo.Sensitivity); err != nil {
			slog.Warn("policy denied database access", "tool", toolName, "database", dbInfo.Name, "err", err)
			return "", fmt.Errorf("policy denied: %w", err)
		}
	}

	start := time.Now()
	psqlArgs := []string{"-w", "-t", "-A", "-c", query}
	if dbInfo.ConnectionStr != "" {
		psqlArgs = append([]string{dbInfo.ConnectionStr}, psqlArgs...)
	}
	output, err := cmdRunner.Run(ctx, "psql", psqlArgs, []string{"PGCONNECT_TIMEOUT=10", "PGOPTIONS=-c lock_timeout=10000"})
	duration := time.Since(start)

	if toolAuditor != nil {
		var errMsg string
		if err != nil {
			errMsg = err.Error()
		}
		toolAuditor.RecordToolCall(ctx, audit.ToolCall{
			Name:       toolName,
			Parameters: map[string]any{"connection_string": maskPassword(connStr)},
			RawCommand: query,
		}, audit.ToolResult{
			Output: truncateForAudit(output, 500),
			Error:  errMsg,
		}, duration)
	}

	if err != nil {
		out := strings.TrimSpace(output)
		if out == "" {
			out = "(no output from psql)"
		}
		slog.Warn("psql command failed", "tool", toolName, "ms", duration.Milliseconds(), "err", err, "output", out)
		if ctx.Err() != nil {
			return "", fmt.Errorf("psql timed out or was cancelled: %v\nOutput: %s", ctx.Err(), out)
		}
		if diagnosis := diagnosePsqlError(out); diagnosis != "" {
			return "", fmt.Errorf("%s\n\nRaw error: %s", diagnosis, out)
		}
		return "", fmt.Errorf("psql failed: %v\nOutput: %s", err, out)
	}

	slog.Info("tool ok", "name", toolName, "ms", duration.Milliseconds())
	return output, nil
}

// ---------------------------------------------------------------------------
// read_uploaded_file
// ---------------------------------------------------------------------------

// ReadUploadedFileArgs defines arguments for the read_uploaded_file tool.
type ReadUploadedFileArgs struct {
	UploadID string `json:"upload_id" jsonschema:"Upload ID returned by the POST /api/v1/fleet/uploads endpoint (ul_ prefix)."`
	Lines    int    `json:"lines,omitempty" jsonschema:"Number of recent lines to return (default 100, max 500)."`
	Filter   string `json:"filter,omitempty" jsonschema:"Only return lines containing this string (case-insensitive). Useful for: ERROR, FATAL, PANIC, or a specific parameter name."`
}

func readUploadedFileImpl(ctx context.Context, args ReadUploadedFileArgs) (PsqlResult, error) {
	if auditBaseURL == "" {
		return PsqlResult{Output: "read_uploaded_file: HELPDESK_AUDIT_URL is not configured — cannot retrieve uploads"}, nil
	}
	if args.UploadID == "" {
		return PsqlResult{Output: "read_uploaded_file: upload_id is required"}, nil
	}

	lines := args.Lines
	if lines <= 0 {
		lines = pgLogDefaultLines
	}
	if lines > pgLogMaxLines {
		lines = pgLogMaxLines
	}

	url := strings.TrimSuffix(auditBaseURL, "/") + "/v1/uploads/" + args.UploadID + "/content"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return PsqlResult{Output: fmt.Sprintf("read_uploaded_file ERROR: failed to build request: %v", err)}, nil
	}
	if auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+auditAPIKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return PsqlResult{Output: fmt.Sprintf("read_uploaded_file ERROR: auditd unreachable: %v", err)}, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return PsqlResult{Output: fmt.Sprintf("read_uploaded_file: upload %q not found or expired (uploads expire after 24 hours)", args.UploadID)}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return PsqlResult{Output: fmt.Sprintf("read_uploaded_file ERROR: auditd returned status %d", resp.StatusCode)}, nil
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, pgLogReadBytes))
	if err != nil {
		return PsqlResult{Output: fmt.Sprintf("read_uploaded_file ERROR: failed to read response: %v", err)}, nil
	}

	content := strings.TrimRight(string(raw), "\n")
	if content == "" {
		return PsqlResult{Output: "read_uploaded_file: the uploaded file is empty."}, nil
	}

	allLines := strings.Split(content, "\n")

	filterLower := strings.ToLower(strings.TrimSpace(args.Filter))
	if filterLower != "" {
		filtered := allLines[:0]
		for _, l := range allLines {
			if strings.Contains(strings.ToLower(l), filterLower) {
				filtered = append(filtered, l)
			}
		}
		allLines = filtered
		if len(allLines) == 0 {
			return PsqlResult{Output: fmt.Sprintf("read_uploaded_file: no lines matched filter %q.", args.Filter)}, nil
		}
	}

	if len(allLines) > lines {
		allLines = allLines[len(allLines)-lines:]
	}

	header := fmt.Sprintf("=== Uploaded File (last %d lines", len(allLines))
	if filterLower != "" {
		header += fmt.Sprintf(", filter=%q", args.Filter)
	}
	header += ") ===\n"

	return PsqlResult{Output: header + strings.Join(allLines, "\n")}, nil
}

func readUploadedFileTool(ctx agent.ToolContext, args ReadUploadedFileArgs) (PsqlResult, error) {
	start := time.Now()
	result, err := readUploadedFileImpl(ctx, args)
	duration := time.Since(start)
	if toolAuditor != nil {
		var errMsg string
		if err != nil {
			errMsg = err.Error()
		}
		toolAuditor.RecordToolCall(ctx, audit.ToolCall{
			Name:       "read_uploaded_file",
			Parameters: map[string]any{"upload_id": args.UploadID, "lines": args.Lines, "filter": args.Filter},
		}, audit.ToolResult{
			Output: truncateForAudit(result.Output, 500),
			Error:  errMsg,
		}, duration)
	}
	return result, err
}

// ---------------------------------------------------------------------------
// persistToolResult — best-effort persistence for snapshot tools
// ---------------------------------------------------------------------------

// persistToolResult posts a tool result to auditd's /v1/tool-results endpoint
// so it is available to get_saved_snapshots. Intended for the A2A path where
// the gateway's recordToolResult is not called. Fire-and-forget: failures are
// logged but do not affect the tool response.
func persistToolResult(ctx context.Context, toolName, serverName, argsJSON, output string) {
	if auditBaseURL == "" {
		return
	}
	traceID := ""
	if currentTraceStore != nil {
		traceID = currentTraceStore.Get()
	}
	recordedBy := audit.PrincipalFromContext(ctx).EffectiveID()
	if recordedBy == "" {
		recordedBy = "database-agent"
	}

	body, err := json.Marshal(map[string]any{
		"server_name": serverName,
		"tool_name":   toolName,
		"tool_args":   argsJSON,
		"output":      output,
		"trace_id":    traceID,
		"recorded_by": recordedBy,
		"success":     true,
	})
	if err != nil {
		slog.Warn("persistToolResult: marshal failed", "tool", toolName, "err", err)
		return
	}

	url := strings.TrimSuffix(auditBaseURL, "/") + "/v1/tool-results"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(body)))
	if err != nil {
		slog.Warn("persistToolResult: build request failed", "tool", toolName, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+auditAPIKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("persistToolResult: request failed", "tool", toolName, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		slog.Warn("persistToolResult: unexpected status", "tool", toolName, "status", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// get_saved_snapshots
// ---------------------------------------------------------------------------

// maxSnapshotOutputBytes caps the total output returned to avoid filling the
// context window when multiple large baselines are fetched at once.
const maxSnapshotOutputBytes = 32 * 1024 // 32 KB total

// GetSavedSnapshotsArgs defines arguments for the get_saved_snapshots tool.
type GetSavedSnapshotsArgs struct {
	ToolName   string `json:"tool_name" jsonschema:"Name of the tool whose saved outputs to retrieve (e.g. 'get_baseline', 'get_pg_settings')."`
	ServerName string `json:"server_name,omitempty" jsonschema:"Filter to a specific server name. If omitted, results for all servers are returned."`
	Limit      int    `json:"limit,omitempty" jsonschema:"Number of snapshots to return, most recent first (default 3, max 10). Use 1 to extract a value; use 2 to diff; use 5–10 to find when something changed."`
	Since      string `json:"since,omitempty" jsonschema:"How far back to search, e.g. '7d', '30d', '90d' (default '90d')."`
}

func getSavedSnapshotsImpl(ctx context.Context, args GetSavedSnapshotsArgs) (PsqlResult, error) {
	if auditBaseURL == "" {
		return PsqlResult{Output: "get_saved_snapshots: HELPDESK_AUDIT_URL is not configured — snapshot history is unavailable"}, nil
	}
	if args.ToolName == "" {
		return PsqlResult{Output: "get_saved_snapshots: tool_name is required"}, nil
	}

	limit := args.Limit
	if limit <= 0 {
		limit = 3
	}
	if limit > 10 {
		limit = 10
	}
	since := args.Since
	if since == "" {
		since = "90d"
	}

	u := strings.TrimSuffix(auditBaseURL, "/") + "/v1/tool-results"
	u += fmt.Sprintf("?tool=%s&limit=%d&since=%s", args.ToolName, limit, since)
	if args.ServerName != "" {
		u += "&server=" + args.ServerName
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return PsqlResult{Output: fmt.Sprintf("get_saved_snapshots ERROR: failed to build request: %v", err)}, nil
	}
	if auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+auditAPIKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return PsqlResult{Output: fmt.Sprintf("get_saved_snapshots ERROR: auditd unreachable: %v", err)}, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return PsqlResult{Output: fmt.Sprintf("get_saved_snapshots ERROR: auditd returned status %d", resp.StatusCode)}, nil
	}

	var body struct {
		Results []*audit.PersistedToolResult `json:"results"`
		Count   int                          `json:"count"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return PsqlResult{Output: fmt.Sprintf("get_saved_snapshots ERROR: failed to parse response: %v", err)}, nil
	}

	if body.Count == 0 {
		msg := fmt.Sprintf("get_saved_snapshots: no saved results found for tool %q", args.ToolName)
		if args.ServerName != "" {
			msg += fmt.Sprintf(" on server %q", args.ServerName)
		}
		msg += fmt.Sprintf(" in the last %s", since)
		return PsqlResult{Output: msg}, nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "=== %d saved snapshot(s) for tool %q", body.Count, args.ToolName)
	if args.ServerName != "" {
		fmt.Fprintf(&sb, " on %q", args.ServerName)
	}
	fmt.Fprintf(&sb, " (most recent first) ===\n\n")

	for i, r := range body.Results {
		fmt.Fprintf(&sb, "── Snapshot %d ─ recorded: %s UTC ─ server: %s ─ by: %s ──\n",
			i+1, r.RecordedAt.UTC().Format("2006-01-02 15:04:05"), r.ServerName, r.RecordedBy)
		sb.WriteString(r.Output)
		if !strings.HasSuffix(r.Output, "\n") {
			sb.WriteByte('\n')
		}
		sb.WriteByte('\n')

		if sb.Len() > maxSnapshotOutputBytes {
			fmt.Fprintf(&sb, "[output truncated — %d of %d snapshots shown]\n", i+1, body.Count)
			break
		}
	}

	return PsqlResult{Output: sb.String()}, nil
}

func getSavedSnapshotsTool(ctx agent.ToolContext, args GetSavedSnapshotsArgs) (PsqlResult, error) {
	start := time.Now()
	result, err := getSavedSnapshotsImpl(ctx, args)
	duration := time.Since(start)
	if toolAuditor != nil {
		var errMsg string
		if err != nil {
			errMsg = err.Error()
		}
		toolAuditor.RecordToolCall(ctx, audit.ToolCall{
			Name:       "get_saved_snapshots",
			Parameters: map[string]any{"tool_name": args.ToolName, "server_name": args.ServerName, "limit": args.Limit, "since": args.Since},
		}, audit.ToolResult{
			Output: truncateForAudit(result.Output, 500),
			Error:  errMsg,
		}, duration)
	}
	return result, err
}

func NewDatabaseDirectRegistry() *agentutil.DirectToolRegistry {
	r := agentutil.NewDirectToolRegistry()
	r.Register("check_connection", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[CheckConnectionArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := checkConnectionImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_server_info", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetServerInfoArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getServerInfoImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_database_info", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetDatabaseInfoArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getDatabaseInfoImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_active_connections", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetActiveConnectionsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getActiveConnectionsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_connection_stats", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetConnectionStatsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getConnectionStatsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_database_stats", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetDatabaseStatsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getDatabaseStatsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_config_parameter", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetConfigParameterArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getConfigParameterImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_replication_status", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetReplicationStatusArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getReplicationStatusImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_backup_status", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetBackupStatusArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getBackupStatusImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("verify_restore_drill", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[VerifyRestoreDrillArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := verifyRestoreDrillImpl(ctx, a)
		// The gateway reads the structured verdict, so this direct tool returns
		// the whole result as JSON (its "output" field is the readable text).
		b, err := json.Marshal(result)
		if err != nil {
			return "", err
		}
		return string(b), nil
	})
	r.Register("get_lock_info", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetLockInfoArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getLockInfoImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_table_stats", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetTableStatsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getTableStatsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_session_info", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetSessionInfoArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getSessionInfoImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("cancel_query", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[CancelQueryArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := cancelQueryImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("terminate_connection", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[TerminateConnectionArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := terminateConnectionImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("terminate_idle_connections", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[TerminateIdleConnectionsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := terminateIdleConnectionsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_status_summary", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetStatusSummaryArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getStatusSummaryImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_pg_settings", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetPgSettingsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getPgSettingsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_extensions", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetExtensionsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getExtensionsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_baseline", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetBaselineArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getBaselineImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_slow_queries", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetSlowQueriesArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getSlowQueriesImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_vacuum_status", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetVacuumStatusArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getVacuumStatusImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_disk_usage", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetDiskUsageArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getDiskUsageImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_bgwriter_stats", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetBgwriterStatsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getBgwriterStatsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_wait_events", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetWaitEventsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getWaitEventsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_blocking_queries", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetBlockingQueriesArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getBlockingQueriesImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("explain_query", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[ExplainQueryArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := explainQueryImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("read_pg_log", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetPgLogArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getPgLogImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("read_uploaded_file", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[ReadUploadedFileArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := readUploadedFileImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("get_saved_snapshots", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[GetSavedSnapshotsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := getSavedSnapshotsImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("resume_wal_replay", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[ResumeWalReplayArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := resumeWalReplayImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("run_vacuum", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[RunVacuumArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := runVacuumImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("drop_replication_slot", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[DropReplicationSlotArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := dropReplicationSlotImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("reset_pg_setting", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[ResetPgSettingArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := resetPgSettingImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("set_archive_command", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[SetArchiveCommandArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := setArchiveCommandImpl(ctx, a)
		return result.Output, nil
	})
	r.Register("reset_cache_stats", func(ctx context.Context, args map[string]any) (string, error) {
		a, err := argsToStruct[ResetCacheStatsArgs](args)
		if err != nil {
			return "", err
		}
		result, _ := resetCacheStatsImpl(ctx, a)
		return result.Output, nil
	})
	return r
}
