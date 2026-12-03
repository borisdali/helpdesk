package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/memory"
	"google.golang.org/adk/session"
	"google.golang.org/adk/tool/toolconfirmation"
	"google.golang.org/genai"

	"helpdesk/agentutil"
	"helpdesk/agentutil/retryutil"
	"helpdesk/internal/audit"
	"helpdesk/internal/evidence"
	"helpdesk/internal/infra"
	"helpdesk/internal/policy"
)

// mockRunner implements CommandRunner for testing.
type mockRunner struct {
	output string
	err    error
}

func (m mockRunner) Run(_ context.Context, _ string, _ []string, _ []string) (string, error) {
	return m.output, m.err
}

// withMockRunner temporarily replaces cmdRunner for a test.
func withMockRunner(output string, err error) func() {
	old := cmdRunner
	cmdRunner = mockRunner{output: output, err: err}
	return func() { cmdRunner = old }
}

// psqlResponse holds one (output, error) pair for a sequenced psql mock.
type psqlResponse struct {
	out string
	err error
}

// seqMockRunner is a CommandRunner that returns a different response for each
// successive call. The last entry is reused once the slice is exhausted.
type seqMockRunner struct {
	calls []psqlResponse
	i     int
}

func (m *seqMockRunner) Run(_ context.Context, _ string, _ []string, _ []string) (string, error) {
	if m.i >= len(m.calls) {
		last := m.calls[len(m.calls)-1]
		return last.out, last.err
	}
	r := m.calls[m.i]
	m.i++
	return r.out, r.err
}

// withMockRunnerSequence replaces cmdRunner with a seqMockRunner.
// Use this instead of withMockRunner when a tool makes more than one psql call
// (e.g. inspectConnection + mutation + Level-2 verification).
func withMockRunnerSequence(calls ...psqlResponse) func() {
	old := cmdRunner
	cmdRunner = &seqMockRunner{calls: calls}
	return func() { cmdRunner = old }
}

// mockToolContext implements agent.ToolContext for testing.
type mockToolContext struct {
	context.Context
}

// ReadonlyContext methods
func (mockToolContext) UserContent() *genai.Content          { return nil }
func (mockToolContext) InvocationID() string                 { return "test-invocation" }
func (mockToolContext) AgentName() string                    { return "test-agent" }
func (mockToolContext) ReadonlyState() session.ReadonlyState { return nil }
func (mockToolContext) UserID() string                       { return "test-user" }
func (mockToolContext) AppName() string                      { return "test-app" }
func (mockToolContext) SessionID() string                    { return "test-session" }
func (mockToolContext) Branch() string                       { return "" }

// CallbackContext methods
func (mockToolContext) Artifacts() agent.Artifacts { return nil }
func (mockToolContext) State() session.State       { return nil }

// agent.ToolContext methods
func (mockToolContext) FunctionCallID() string         { return "test-call-id" }
func (mockToolContext) Actions() *session.EventActions { return nil }
func (mockToolContext) SearchMemory(context.Context, string) (*memory.SearchResponse, error) {
	return nil, nil
}
func (mockToolContext) ToolConfirmation() *toolconfirmation.ToolConfirmation { return nil }
func (mockToolContext) RequestConfirmation(string, any) error                { return nil }

func newTestContext() agent.ToolContext {
	return mockToolContext{context.Background()}
}

func TestParseRowsAffected(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   int
	}{
		{name: "DELETE", output: "DELETE 150\n", want: 150},
		{name: "UPDATE", output: "UPDATE 42\n", want: 42},
		{name: "INSERT", output: "INSERT 0 5\n", want: 5},
		{name: "INSERT single row", output: "INSERT 0 1\n", want: 1},
		{name: "DELETE embedded in expanded output", output: "-[ RECORD 1 ]---\ncol | val\nDELETE 7\n", want: 7},
		{name: "zero rows deleted", output: "DELETE 0\n", want: 0},
		{name: "SELECT returns nothing", output: "-[ RECORD 1 ]---\ncol | val\n", want: 0},
		{name: "empty output", output: "", want: 0},
		{name: "unrelated output", output: "ERROR: relation does not exist\n", want: 0},
		{name: "verb prefix but no number", output: "DELETE \n", want: 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseRowsAffected(tt.output)
			if got != tt.want {
				t.Errorf("parseRowsAffected(%q) = %d, want %d", tt.output, got, tt.want)
			}
		})
	}
}

func TestDiagnosePsqlError(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		wantSub string // substring expected in the diagnosis (empty = no diagnosis)
	}{
		{
			name:    "database does not exist",
			output:  `FATAL:  database "mydb" does not exist`,
			wantSub: "does not exist on this server",
		},
		{
			name:    "connection refused",
			output:  "could not connect to server: Connection refused",
			wantSub: "Connection refused",
		},
		{
			name:    "unknown host",
			output:  `psql: error: could not translate host name "badhost" to address`,
			wantSub: "hostname in the connection string could not be resolved",
		},
		{
			name:    "password auth failed",
			output:  `FATAL:  password authentication failed for user "postgres"`,
			wantSub: "Authentication failed",
		},
		{
			name:    "no pg_hba.conf entry",
			output:  `FATAL:  no pg_hba.conf entry for host "10.0.0.1"`,
			wantSub: "pg_hba.conf",
		},
		{
			name:    "timeout expired",
			output:  "timeout expired",
			wantSub: "Connection timed out",
		},
		{
			name:    "could not connect",
			output:  "could not connect to server: timed out",
			wantSub: "Connection timed out",
		},
		{
			name:    "role does not exist (caught by does-not-exist case)",
			output:  `FATAL:  role "baduser" does not exist`,
			wantSub: "does not exist on this server",
		},
		{
			name:    "ssl unsupported",
			output:  "SSL connection is unsupported by this server",
			wantSub: "SSL configuration mismatch",
		},
		{
			name:    "ssl required",
			output:  "SSL required by the server",
			wantSub: "SSL configuration mismatch",
		},
		{
			name:    "unknown error returns empty",
			output:  "some completely unrecognized error message",
			wantSub: "",
		},
		{
			name:    "empty output returns empty",
			output:  "",
			wantSub: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := diagnosePsqlError(tt.output)
			if tt.wantSub == "" {
				if got != "" {
					t.Errorf("diagnosePsqlError(%q) = %q, want empty", tt.output, got)
				}
				return
			}
			if got == "" {
				t.Fatalf("diagnosePsqlError(%q) = empty, want substring %q", tt.output, tt.wantSub)
			}
			if !strings.Contains(got, tt.wantSub) {
				t.Errorf("diagnosePsqlError(%q) = %q, missing substring %q", tt.output, got, tt.wantSub)
			}
		})
	}
}

func TestRunPsql_Success(t *testing.T) {
	defer withMockRunner("version | PostgreSQL 16.1\n", nil)()

	ctx := context.Background()
	output, err := runPsql(ctx, "host=localhost", "SELECT version();")
	if err != nil {
		t.Fatalf("runPsql() error = %v, want nil", err)
	}
	if !strings.Contains(output, "PostgreSQL") {
		t.Errorf("runPsql() output = %q, want to contain 'PostgreSQL'", output)
	}
}

func TestRunPsql_Error(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := context.Background()
	_, err := runPsql(ctx, "host=badhost", "SELECT 1;")
	if err == nil {
		t.Fatal("runPsql() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "Connection refused") {
		t.Errorf("runPsql() error = %v, want to contain diagnosis", err)
	}
}

func TestRunPsql_EmptyOutput(t *testing.T) {
	defer withMockRunner("", errors.New("exit status 1"))()

	ctx := context.Background()
	_, err := runPsql(ctx, "host=localhost", "SELECT 1;")
	if err == nil {
		t.Fatal("runPsql() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "no output from psql") {
		t.Errorf("runPsql() error = %v, want to contain 'no output from psql'", err)
	}
}

func TestRunPsql_UndiagnosedError(t *testing.T) {
	defer withMockRunner("some weird error", errors.New("exit status 1"))()

	ctx := context.Background()
	_, err := runPsql(ctx, "host=localhost", "SELECT 1;")
	if err == nil {
		t.Fatal("runPsql() error = nil, want error")
	}
	if !strings.Contains(err.Error(), "psql failed") {
		t.Errorf("runPsql() error = %v, want to contain 'psql failed'", err)
	}
}

func TestRunPsql_EmptyConnStr(t *testing.T) {
	defer withMockRunner("version | PostgreSQL 16.1\n", nil)()

	ctx := context.Background()
	output, err := runPsql(ctx, "", "SELECT version();")
	if err != nil {
		t.Fatalf("runPsql() error = %v, want nil", err)
	}
	if output == "" {
		t.Error("runPsql() output is empty")
	}
}

func TestCheckConnectionTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]-----+------------------------------------------
version           | PostgreSQL 16.1 on x86_64-linux-gnu
current_database  | testdb
current_user      | postgres
inet_server_addr  | 127.0.0.1
inet_server_port  | 5432
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := checkConnectionTool(ctx, CheckConnectionArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("checkConnectionTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "Connection successful") {
		t.Errorf("checkConnectionTool() output = %q, want to contain 'Connection successful'", result.Output)
	}
	if !strings.Contains(result.Output, "PostgreSQL 16.1") {
		t.Errorf("checkConnectionTool() output = %q, want to contain 'PostgreSQL 16.1'", result.Output)
	}
}

func TestCheckConnectionTool_Failure(t *testing.T) {
	defer withMockRunner("password authentication failed", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := checkConnectionTool(ctx, CheckConnectionArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("checkConnectionTool() unexpected Go error: %v", err)
	}
	// Errors are now returned in the output, not as Go errors
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("checkConnectionTool() output = %q, want to contain 'ERROR'", result.Output)
	}
	if !strings.Contains(result.Output, "check_connection") {
		t.Errorf("checkConnectionTool() output = %q, want to contain 'check_connection'", result.Output)
	}
}

func TestGetServerInfoTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]------+------------------------------
version            | PostgreSQL 16.1
server_started     | 2024-01-15 08:30:00+00
uptime             | 3 days 14:25:33
data_directory     | /var/lib/postgresql/16/main
config_file        | /etc/postgresql/16/main/postgresql.conf
hba_file           | /etc/postgresql/16/main/pg_hba.conf
ident_file         | /etc/postgresql/16/main/pg_ident.conf
log_directory      | /var/log/postgresql
log_filename       | postgresql-%Y-%m-%d_%H%M%S.log
current_db_size    | 250 MB
role               | primary
total_connections  | 15
active_connections | 3
max_connections    | 100
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getServerInfoTool(ctx, GetServerInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getServerInfoTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "uptime") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'uptime'", result.Output)
	}
	if !strings.Contains(result.Output, "primary") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'primary'", result.Output)
	}
	if !strings.Contains(result.Output, "pg_hba.conf") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'pg_hba.conf'", result.Output)
	}
	if !strings.Contains(result.Output, "pg_ident.conf") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'pg_ident.conf'", result.Output)
	}
	if !strings.Contains(result.Output, "log_directory") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'log_directory'", result.Output)
	}
	if !strings.Contains(result.Output, "log_filename") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'log_filename'", result.Output)
	}
}

func TestGetServerInfoTool_Failure(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := getServerInfoTool(ctx, GetServerInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getServerInfoTool() unexpected Go error: %v", err)
	}
	// Errors are now returned in the output, not as Go errors
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'ERROR'", result.Output)
	}
	if !strings.Contains(result.Output, "get_server_info") {
		t.Errorf("getServerInfoTool() output = %q, want to contain 'get_server_info'", result.Output)
	}
}

func TestGetActiveConnectionsTool_WithConnections(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+----------------------------------------
pid             | 12345
user            | postgres
database        | testdb
client_addr     | 192.168.1.100
state           | active
wait_event_type |
wait_event      |
query_seconds   | 5
query_preview   | SELECT * FROM users WHERE id = 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "12345") {
		t.Errorf("getActiveConnectionsTool() output = %q, want to contain pid", result.Output)
	}
}

func TestGetActiveConnectionsTool_NoConnections(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "No active connections found") {
		t.Errorf("getActiveConnectionsTool() output = %q, want 'No active connections found'", result.Output)
	}
}

func TestGetActiveConnectionsTool_EmptyOutput(t *testing.T) {
	defer withMockRunner("   \n  ", nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "No active connections found") {
		t.Errorf("getActiveConnectionsTool() output = %q, want 'No active connections found'", result.Output)
	}
}

func TestGetActiveConnectionsTool_IdleIncludedByDefault(t *testing.T) {
	// Idle sessions (psql at prompt) must appear in the default output.
	mockOutput := "-[ RECORD 1 ]---+---\npid | 123\nstate | idle\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if result.Output == "" {
		t.Error("getActiveConnectionsTool() output is empty — idle session should be included by default")
	}
}

func TestGetActiveConnectionsTool_ActiveOnly(t *testing.T) {
	// With ActiveOnly=true only state='active' connections are queried; idle sessions are excluded.
	mockOutput := "-[ RECORD 1 ]---+---\npid | 456\nstate | active\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{
		ConnectionString: "host=localhost",
		ActiveOnly:       true,
	})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "456") {
		t.Errorf("getActiveConnectionsTool() output = %q, want to contain pid 456", result.Output)
	}
}

// --- get_active_connections: typed Connections + objective_evidence ---

func TestGetActiveConnectionsTool_ParsesConnections(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+-----------------------------------
pid             | 12345
user            | app_user
database        | testdb
client_addr     | 192.168.1.100
state           | active
wait_event_type |
wait_event      |
query_seconds   | 5
query_preview   | SELECT * FROM users WHERE id = 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if len(result.Connections) != 1 {
		t.Fatalf("got %d connections, want 1", len(result.Connections))
	}
	c := result.Connections[0]
	if c.PID != 12345 {
		t.Errorf("PID = %d, want 12345", c.PID)
	}
	if c.User != "app_user" || c.Database != "testdb" || c.State != "active" {
		t.Errorf("got %+v, want user=app_user database=testdb state=active", c)
	}
	if c.QuerySeconds != 5 {
		t.Errorf("QuerySeconds = %d, want 5", c.QuerySeconds)
	}
}

func TestGetActiveConnectionsTool_NoConnections_EmptyConnectionsSlice(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if len(result.Connections) != 0 {
		t.Errorf("got %d connections, want 0", len(result.Connections))
	}
}

// withActiveConnectionEvidenceRules installs a real idle-in-transaction rule
// for the duration of the calling test and restores the prior (production)
// rules afterward — mirrors how agents/k8s/tools_test.go's TestMain loads
// the real shipped file, except here it's per-test since not every test in
// this package wants evidence rules active.
func withActiveConnectionEvidenceRules(t *testing.T) {
	t.Helper()
	orig := activeConnectionEvidenceRules
	activeConnectionEvidenceRules = []evidence.Rule{
		{Tool: "get_active_connections", Probe: "idle_in_transaction_seconds", Operator: ">", Threshold: float64(300), Signal: "idle_in_transaction_stuck", Detail: "connection %s idle in transaction for %v seconds"},
	}
	t.Cleanup(func() { activeConnectionEvidenceRules = orig })
}

func TestGetActiveConnectionsTool_IdleInTransactionStuck_RecordsObjectiveEvidence(t *testing.T) {
	withActiveConnectionEvidenceRules(t)
	mockOutput := `-[ RECORD 1 ]---+-----------------------------------
pid             | 777
user            | app_user
database        | testdb
client_addr     | 192.168.1.100
state           | idle in transaction
wait_event_type | Client
wait_event      | ClientRead
query_seconds   | 900
query_preview   | UPDATE accounts SET balance = balance - 100 WHERE id = 5
`
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "idle_in_tx_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_idle_tx", "trace_idle_tx")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	if _, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event, got %d", len(events))
	}
	ev := events[0].ObjectiveEvidence
	if ev == nil {
		t.Fatal("ObjectiveEvidence field is nil")
	}
	if ev.Signal != "idle_in_transaction_stuck" {
		t.Errorf("Signal = %q, want idle_in_transaction_stuck", ev.Signal)
	}
	if ev.Resource != "777" {
		t.Errorf("Resource = %q, want 777 (the PID)", ev.Resource)
	}
	if ev.Tool != "get_active_connections" {
		t.Errorf("Tool = %q, want get_active_connections", ev.Tool)
	}
}

func TestGetActiveConnectionsTool_ActiveState_NoObjectiveEvidence(t *testing.T) {
	withActiveConnectionEvidenceRules(t)
	// Same query_seconds as the stuck case above, but state=active — the
	// precondition folded into the probe must exclude this, not just a
	// high duration alone.
	mockOutput := `-[ RECORD 1 ]---+-----------------------------------
pid             | 778
state           | active
query_seconds   | 900
`
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "active_state_no_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_active", "trace_active")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	if _, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events for state=active regardless of duration, got %d", len(events))
	}
}

func TestGetActiveConnectionsTool_IdleInTransactionBelowThreshold_NoObjectiveEvidence(t *testing.T) {
	withActiveConnectionEvidenceRules(t)
	mockOutput := `-[ RECORD 1 ]---+-----------------------------------
pid             | 779
state           | idle in transaction
query_seconds   | 10
`
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "idle_below_threshold_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_below", "trace_below")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	if _, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events (10s is below the 300s threshold), got %d", len(events))
	}
}

// TestGetActiveConnectionsTool_MultipleConnections_SelectiveEvidence exercises
// real multi-record parsing + selective per-item firing together — the
// underlying primitives (psqlx multi-record parsing, evidence.Evaluate's
// multi-item loop) are each tested in isolation elsewhere, but a boundary-
// detection bug in parseActiveConnections' own per-record mapping loop
// specifically wouldn't be caught by either of those alone.
func TestGetActiveConnectionsTool_MultipleConnections_SelectiveEvidence(t *testing.T) {
	withActiveConnectionEvidenceRules(t)
	mockOutput := `-[ RECORD 1 ]---+-----------------------------------
pid             | 100
state           | active
query_seconds   | 900
-[ RECORD 2 ]---+-----------------------------------
pid             | 200
state           | idle in transaction
query_seconds   | 900
-[ RECORD 3 ]---+-----------------------------------
pid             | 300
state           | idle in transaction
query_seconds   | 5
`
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "multi_conn_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_multi", "trace_multi")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	result, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getActiveConnectionsTool() error = %v, want nil", err)
	}
	if len(result.Connections) != 3 {
		t.Fatalf("got %d connections, want 3", len(result.Connections))
	}
	if result.Connections[0].PID != 100 || result.Connections[1].PID != 200 || result.Connections[2].PID != 300 {
		t.Fatalf("connections out of order or misparsed: %+v", result.Connections)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 objective_evidence event (only pid 200 qualifies), got %d: %+v", len(events), events)
	}
	if events[0].ObjectiveEvidence.Resource != "200" {
		t.Errorf("Resource = %q, want 200 (pid 100 is active, pid 300 is below threshold)", events[0].ObjectiveEvidence.Resource)
	}
}

func TestParseInt64Field(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want int64
	}{
		{"normal value", "1024", 1024},
		{"empty (NULL)", "", 0},
		{"zero", "0", 0},
		{"garbage", "not-a-number", 0},
		{"negative", "-5", -5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseInt64Field(tt.in); got != tt.want {
				t.Errorf("parseInt64Field(%q) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestReplicationSummaryFrom(t *testing.T) {
	tests := []struct {
		name string
		in   GetReplicationStatusResult
		want ReplicationSummary
	}{
		{
			name: "connected replica, active slot — nothing inactive",
			in: GetReplicationStatusResult{
				Role:     "Primary",
				Replicas: []ReplicationPeer{{ApplicationName: "replica1"}},
				Slots:    []ReplicationSlot{{SlotName: "slot1", Active: true, LagBytes: 0}},
			},
			want: ReplicationSummary{Role: "Primary", ConnectedReplicaCount: 1},
		},
		{
			name: "disconnected: zero replicas, one inactive slot with lag",
			in: GetReplicationStatusResult{
				Role:  "Primary",
				Slots: []ReplicationSlot{{SlotName: "slot1", Active: false, LagBytes: 8388608}},
			},
			want: ReplicationSummary{Role: "Primary", InactiveSlotsWithLag: []string{"slot1"}},
		},
		{
			name: "inactive slot but zero lag — never actually used, not a disconnect signal",
			in: GetReplicationStatusResult{
				Role:  "Primary",
				Slots: []ReplicationSlot{{SlotName: "unused_slot", Active: false, LagBytes: 0}},
			},
			want: ReplicationSummary{Role: "Primary"},
		},
		{
			name: "multiple slots — only the inactive-with-lag ones collected",
			in: GetReplicationStatusResult{
				Role: "Primary",
				Slots: []ReplicationSlot{
					{SlotName: "active_slot", Active: true, LagBytes: 0},
					{SlotName: "dead_slot_1", Active: false, LagBytes: 100},
					{SlotName: "unused_slot", Active: false, LagBytes: 0},
					{SlotName: "dead_slot_2", Active: false, LagBytes: 200},
				},
			},
			want: ReplicationSummary{Role: "Primary", InactiveSlotsWithLag: []string{"dead_slot_1", "dead_slot_2"}},
		},
		{
			name: "streaming replica with high reply_lag_seconds — stalled",
			in: GetReplicationStatusResult{
				Role:     "Primary",
				Replicas: []ReplicationPeer{{ApplicationName: "replica1", State: "streaming", ReplyLagSeconds: 90}},
			},
			want: ReplicationSummary{Role: "Primary", ConnectedReplicaCount: 1, MaxReplyLagSeconds: 90, StalledReplicaName: "replica1"},
		},
		{
			name: "catchup state excluded even with high reply_lag_seconds — expected during a fresh clone",
			in: GetReplicationStatusResult{
				Role:     "Primary",
				Replicas: []ReplicationPeer{{ApplicationName: "replica1", State: "catchup", ReplyLagSeconds: 90}},
			},
			want: ReplicationSummary{Role: "Primary", ConnectedReplicaCount: 1},
		},
		{
			name: "non-primary role excluded even with a streaming row and high reply_lag_seconds",
			in: GetReplicationStatusResult{
				Role:     "Replica",
				Replicas: []ReplicationPeer{{ApplicationName: "replica1", State: "streaming", ReplyLagSeconds: 90}},
			},
			want: ReplicationSummary{Role: "Replica", ConnectedReplicaCount: 1},
		},
		{
			name: "multiple streaming replicas — only the worst becomes MaxReplyLagSeconds/StalledReplicaName",
			in: GetReplicationStatusResult{
				Role: "Primary",
				Replicas: []ReplicationPeer{
					{ApplicationName: "replica_ok", State: "streaming", ReplyLagSeconds: 2},
					{ApplicationName: "replica_stalled", State: "streaming", ReplyLagSeconds: 120},
				},
			},
			want: ReplicationSummary{Role: "Primary", ConnectedReplicaCount: 2, MaxReplyLagSeconds: 120, StalledReplicaName: "replica_stalled"},
		},
		{
			name: "empty ApplicationName falls back to ClientAddr",
			in: GetReplicationStatusResult{
				Role:     "Primary",
				Replicas: []ReplicationPeer{{ClientAddr: "10.0.0.5", State: "streaming", ReplyLagSeconds: 90}},
			},
			want: ReplicationSummary{Role: "Primary", ConnectedReplicaCount: 1, MaxReplyLagSeconds: 90, StalledReplicaName: "10.0.0.5"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := replicationSummaryFrom(tt.in)
			if got.Role != tt.want.Role || got.ConnectedReplicaCount != tt.want.ConnectedReplicaCount {
				t.Errorf("got Role=%q ConnectedReplicaCount=%d, want Role=%q ConnectedReplicaCount=%d", got.Role, got.ConnectedReplicaCount, tt.want.Role, tt.want.ConnectedReplicaCount)
			}
			if fmt.Sprint(got.InactiveSlotsWithLag) != fmt.Sprint(tt.want.InactiveSlotsWithLag) {
				t.Errorf("got InactiveSlotsWithLag=%v, want %v", got.InactiveSlotsWithLag, tt.want.InactiveSlotsWithLag)
			}
			if got.MaxReplyLagSeconds != tt.want.MaxReplyLagSeconds {
				t.Errorf("got MaxReplyLagSeconds=%d, want %d", got.MaxReplyLagSeconds, tt.want.MaxReplyLagSeconds)
			}
			if got.StalledReplicaName != tt.want.StalledReplicaName {
				t.Errorf("got StalledReplicaName=%q, want %q", got.StalledReplicaName, tt.want.StalledReplicaName)
			}
		})
	}
}

func TestGetReplicationStatusTool_MultipleSlots_OnlyMatchingOneReported(t *testing.T) {
	withReplicationEvidenceRules(t)
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

(0 rows)

-[ RECORD 1 ]---+-----
slot_name       | healthy_slot
active          | t
lag_bytes       | 0
-[ RECORD 2 ]---+-----
slot_name       | dead_slot
active          | f
lag_bytes       | 4096
-[ RECORD 3 ]---+-----
slot_name       | unused_slot
active          | f
lag_bytes       | 0
`
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "multi_slot_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_multislot", "trace_multislot")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	result, err := getReplicationStatusTool(ctx, GetReplicationStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getReplicationStatusTool() error = %v, want nil", err)
	}
	if len(result.Slots) != 3 {
		t.Fatalf("got %d slots, want 3", len(result.Slots))
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) != 1 {
		t.Fatalf("expected exactly 1 objective_evidence event, got %d: %+v", len(events), events)
	}
	if events[0].ObjectiveEvidence.Resource != "dead_slot" {
		t.Errorf("Resource = %q, want dead_slot (the only inactive slot with real lag)", events[0].ObjectiveEvidence.Resource)
	}
}

func TestParseReplicationStatus_TruncatedOutput_NoPanic(t *testing.T) {
	// Only the role/recovery statement present — a malformed or unexpectedly
	// short response (e.g. a psql version/behavior change) must degrade to
	// empty Replicas/Slots, not panic on an out-of-range statements index.
	result := parseReplicationStatus("-[ RECORD 1 ]\nrole | Primary\nis_in_recovery | f\n")
	if result.Role != "Primary" {
		t.Errorf("Role = %q, want Primary", result.Role)
	}
	if result.Replicas != nil {
		t.Errorf("Replicas = %v, want nil (statement never present)", result.Replicas)
	}
	if result.Slots != nil {
		t.Errorf("Slots = %v, want nil (statement never present)", result.Slots)
	}
}

func TestParseReplicationStatus_EmptyOutput_NoPanic(t *testing.T) {
	result := parseReplicationStatus("")
	if result.Role != "" || result.Replicas != nil || result.Slots != nil {
		t.Errorf("got %+v, want zero value aside from Output", result)
	}
}

func TestGetLockInfoTool_WithLocks(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]--+----------------------------------------
blocked_pid    | 12345
blocked_user   | app_user
blocking_pid   | 12346
blocking_user  | admin
blocked_query  | UPDATE users SET name = 'foo'
blocking_query | ALTER TABLE users ADD COLUMN bar TEXT
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getLockInfoTool(ctx, GetLockInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getLockInfoTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "blocked_pid") {
		t.Errorf("getLockInfoTool() output = %q, want lock info", result.Output)
	}
}

func TestGetLockInfoTool_NoLocks(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getLockInfoTool(ctx, GetLockInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getLockInfoTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "No blocking locks found") {
		t.Errorf("getLockInfoTool() output = %q, want 'No blocking locks found'", result.Output)
	}
}

func TestGetLockInfoTool_EmptyOutput(t *testing.T) {
	defer withMockRunner("", nil)()

	ctx := newTestContext()
	result, err := getLockInfoTool(ctx, GetLockInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getLockInfoTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "No blocking locks found") {
		t.Errorf("getLockInfoTool() output = %q, want 'No blocking locks found'", result.Output)
	}
}

func TestGetTableStatsTool_WithTableName(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]----+----------------------
schemaname       | public
table_name       | users
total_size       | 1024 kB
live_rows        | 1000
dead_rows        | 50
dead_ratio       | 4.76
last_vacuum      | 2024-01-15 10:30:00
last_autovacuum  | 2024-01-15 12:00:00
last_analyze     | 2024-01-15 10:30:00
last_autoanalyze | 2024-01-15 12:00:00
seq_scan         | 100
idx_scan         | 5000
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getTableStatsTool(ctx, GetTableStatsArgs{
		ConnectionString: "host=localhost",
		TableName:        "users",
	})
	if err != nil {
		t.Fatalf("getTableStatsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "users") {
		t.Errorf("getTableStatsTool() output = %q, want to contain 'users'", result.Output)
	}
	if !strings.Contains(result.Output, "dead_rows") {
		t.Errorf("getTableStatsTool() output = %q, want to contain 'dead_rows'", result.Output)
	}
}

func TestGetTableStatsTool_CustomSchema(t *testing.T) {
	mockOutput := "-[ RECORD 1 ]---+---\ntable_name | my_table\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getTableStatsTool(ctx, GetTableStatsArgs{
		ConnectionString: "host=localhost",
		SchemaName:       "custom_schema",
	})
	if err != nil {
		t.Fatalf("getTableStatsTool() error = %v, want nil", err)
	}
	if result.Output == "" {
		t.Error("getTableStatsTool() output is empty")
	}
}

func TestGetTableStatsTool_DefaultSchema(t *testing.T) {
	mockOutput := "-[ RECORD 1 ]---+---\ntable_name | public_table\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getTableStatsTool(ctx, GetTableStatsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getTableStatsTool() error = %v, want nil", err)
	}
	if result.Output == "" {
		t.Error("getTableStatsTool() output is empty")
	}
}

func TestGetDatabaseInfoTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]----+---------
database         | testdb
size             | 50 MB
owner            | postgres
encoding         | UTF8
collation        | en_US.UTF-8
connection_limit | -1
in_recovery      | No
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getDatabaseInfoTool(ctx, GetDatabaseInfoArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getDatabaseInfoTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "testdb") {
		t.Errorf("getDatabaseInfoTool() output = %q, want to contain 'testdb'", result.Output)
	}
}

func TestGetConnectionStatsTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]--------+--------
database             | testdb
total_connections    | 10
active               | 2
idle                 | 7
idle_in_transaction  | 1
waiting_on_lock      | 0
max_connections      | 100
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getConnectionStatsTool(ctx, GetConnectionStatsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getConnectionStatsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "total_connections") {
		t.Errorf("getConnectionStatsTool() output = %q, want connection stats", result.Output)
	}
}

func TestGetDatabaseStatsTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+---------
database        | testdb
connections     | 5
commits         | 10000
rollbacks       | 10
blocks_read     | 5000
cache_hits      | 95000
cache_hit_ratio | 95.00
rows_returned   | 50000
rows_fetched    | 40000
rows_inserted   | 1000
rows_updated    | 500
rows_deleted    | 100
conflicts       | 0
deadlocks       | 0
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getDatabaseStatsTool(ctx, GetDatabaseStatsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getDatabaseStatsTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "cache_hit_ratio") {
		t.Errorf("getDatabaseStatsTool() output = %q, want database stats", result.Output)
	}
}

func TestGetConfigParameterTool_SpecificParameter(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+-------------------------------
name       | max_connections
setting    | 100
unit       |
short_desc | Sets the maximum number of concurrent connections.
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getConfigParameterTool(ctx, GetConfigParameterArgs{
		ConnectionString: "host=localhost",
		ParameterName:    "max_connections",
	})
	if err != nil {
		t.Fatalf("getConfigParameterTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "max_connections") {
		t.Errorf("getConfigParameterTool() output = %q, want 'max_connections'", result.Output)
	}
}

func TestGetConfigParameterTool_DefaultParameters(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+---
name       | max_connections
setting    | 100
-[ RECORD 2 ]+---
name       | shared_buffers
setting    | 128MB
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getConfigParameterTool(ctx, GetConfigParameterArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getConfigParameterTool() error = %v, want nil", err)
	}
	if result.Output == "" {
		t.Error("getConfigParameterTool() output is empty")
	}
}

func TestGetReplicationStatusTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

-[ RECORD 1 ]---+---------------
client_addr     | 192.168.1.101
user            | replicator
application_name| replica1
state           | streaming
sync_state      | async
write_lag_bytes | 0
flush_lag_bytes | 0
replay_lag_bytes| 1024
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getReplicationStatusTool(ctx, GetReplicationStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getReplicationStatusTool() error = %v, want nil", err)
	}
	if !strings.Contains(result.Output, "Primary") {
		t.Errorf("getReplicationStatusTool() output = %q, want replication status", result.Output)
	}
}

func TestGetReplicationStatusTool_ParsesTypedFields_ConnectedReplica(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

-[ RECORD 1 ]---+---------------
client_addr     | 192.168.1.101
user            | replicator
application_name| replica1
state           | streaming
sync_state      | async
write_lag_bytes | 0
flush_lag_bytes | 0
replay_lag_bytes| 1024
reply_lag_seconds| 3

-[ RECORD 1 ]---+-----
slot_name       | replica1_slot
slot_type       | physical
active          | t
lag_bytes       | 0
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getReplicationStatusTool(ctx, GetReplicationStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getReplicationStatusTool() error = %v, want nil", err)
	}
	if result.Role != "Primary" || result.IsInRecovery {
		t.Errorf("got Role=%q IsInRecovery=%v, want Primary/false", result.Role, result.IsInRecovery)
	}
	if len(result.Replicas) != 1 {
		t.Fatalf("got %d replicas, want 1", len(result.Replicas))
	}
	r := result.Replicas[0]
	if r.ApplicationName != "replica1" || r.State != "streaming" || r.ReplayLagBytes != 1024 || r.ReplyLagSeconds != 3 {
		t.Errorf("got %+v, want application_name=replica1 state=streaming replay_lag_bytes=1024 reply_lag_seconds=3", r)
	}
	if len(result.Slots) != 1 {
		t.Fatalf("got %d slots, want 1", len(result.Slots))
	}
	if s := result.Slots[0]; s.SlotName != "replica1_slot" || !s.Active {
		t.Errorf("got %+v, want slot_name=replica1_slot active=true", s)
	}
}

// withReplicationEvidenceRules installs a real disconnected-replica rule for
// the duration of the calling test, mirroring
// withActiveConnectionEvidenceRules above.
func withReplicationEvidenceRules(t *testing.T) {
	t.Helper()
	orig := replicationEvidenceRules
	replicationEvidenceRules = []evidence.Rule{
		{Tool: "get_replication_status", Probe: "disconnected", Operator: "==", Threshold: true, Signal: "replica_disconnected", Detail: "replica disconnected — inactive slot %s"},
		{Tool: "get_replication_status", Probe: "max_reply_lag_seconds", Operator: ">", Threshold: float64(20), Signal: "replica_stalled", Detail: "replica %s stalled, reply_lag_seconds=%v"},
	}
	t.Cleanup(func() { replicationEvidenceRules = orig })
}

func getReplicationStatusWithEvidence(t *testing.T, mockOutput string) []audit.Event {
	t.Helper()
	withReplicationEvidenceRules(t)
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "replication_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_repl", "trace_repl")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	if _, err := getReplicationStatusTool(ctx, GetReplicationStatusArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatalf("getReplicationStatusTool() error = %v, want nil", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	return events
}

// TestGetReplicationStatusTool_DisconnectedReplica_RecordsObjectiveEvidence
// is the scenario this whole tool conversion was motivated by: the exact
// signature testing/catalog/failures.yaml's db-replica-disconnected fault
// produces — pg_stat_replication has zero rows (the replica vanished, not
// merely lagging) and pg_replication_slots shows the slot inactive with
// real retained WAL.
func TestGetReplicationStatusTool_DisconnectedReplica_RecordsObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

(0 rows)

-[ RECORD 1 ]---+-----
slot_name       | replica1_slot
slot_type       | physical
active          | f
lag_bytes       | 8388608
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event, got %d", len(events))
	}
	ev := events[0].ObjectiveEvidence
	if ev == nil {
		t.Fatal("ObjectiveEvidence field is nil")
	}
	if ev.Signal != "replica_disconnected" {
		t.Errorf("Signal = %q, want replica_disconnected", ev.Signal)
	}
	if ev.Resource != "replica1_slot" {
		t.Errorf("Resource = %q, want replica1_slot", ev.Resource)
	}
	if ev.Tool != "get_replication_status" {
		t.Errorf("Tool = %q, want get_replication_status", ev.Tool)
	}
}

// TestGetReplicationStatusTool_StalledReplica_RecordsObjectiveEvidence
// verifies the row-present-but-stale case: unlike
// TestGetReplicationStatusTool_DisconnectedReplica_RecordsObjectiveEvidence
// above, this replica IS present in pg_stat_replication (state=streaming) —
// a naive absent-row check would call this healthy.
func TestGetReplicationStatusTool_StalledReplica_RecordsObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

-[ RECORD 1 ]---+---------------
client_addr     | 192.168.1.101
user            | replicator
application_name| replica1
state           | streaming
sync_state      | async
write_lag_bytes | 0
flush_lag_bytes | 0
replay_lag_bytes| 0
reply_lag_seconds| 145

-[ RECORD 1 ]---+-----
slot_name       | replica1_slot
slot_type       | physical
active          | t
lag_bytes       | 0
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event, got %d", len(events))
	}
	ev := events[0].ObjectiveEvidence
	if ev == nil {
		t.Fatal("ObjectiveEvidence field is nil")
	}
	if ev.Signal != "replica_stalled" {
		t.Errorf("Signal = %q, want replica_stalled", ev.Signal)
	}
	if ev.Resource != "replica1" {
		t.Errorf("Resource = %q, want replica1", ev.Resource)
	}
	if ev.Value != float64(145) {
		t.Errorf("Value = %v, want 145", ev.Value)
	}
}

// TestGetReplicationStatusTool_StalledReplica_BelowThreshold_NoObjectiveEvidence
// confirms a replica that's merely slow to reply (below the threshold) does
// not fire — only a genuinely stale one does.
func TestGetReplicationStatusTool_StalledReplica_BelowThreshold_NoObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

-[ RECORD 1 ]---+---------------
client_addr     | 192.168.1.101
application_name| replica1
state           | streaming
reply_lag_seconds| 12

-[ RECORD 1 ]---+-----
slot_name       | replica1_slot
active          | t
lag_bytes       | 0
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Fatalf("expected 0 objective_evidence events, got %d: %+v", len(events), events)
	}
}

func TestGetReplicationStatusTool_ConnectedReplica_NoObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

-[ RECORD 1 ]---+---------------
client_addr     | 192.168.1.101
state           | streaming
replay_lag_bytes| 1024

-[ RECORD 1 ]---+-----
slot_name       | replica1_slot
active          | t
lag_bytes       | 0
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events for a healthy connected replica, got %d", len(events))
	}
}

// TestGetReplicationStatusTool_NoReplicaEverAttached_NoObjectiveEvidence
// guards the deliberate distinction this probe makes: an empty
// pg_stat_replication result alone must NOT be read as "disconnected" — a
// primary with no slots at all (nothing was ever attached here) is a
// completely different, unremarkable situation from one where a slot
// exists, inactive, with real retained WAL. Only the latter fires.
func TestGetReplicationStatusTool_NoReplicaEverAttached_NoObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Primary
is_in_recovery  | f

(0 rows)

(0 rows)
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events when no slot was ever configured, got %d", len(events))
	}
}

func TestGetReplicationStatusTool_ReplicaRole_NoObjectiveEvidence(t *testing.T) {
	// A replica reporting on its own (nonexistent) downstream replication
	// must not fire this primary-scoped signal, even with a matching
	// zero-rows + inactive-slot shape.
	mockOutput := `-[ RECORD 1 ]---+--------
role            | Replica
is_in_recovery  | t

(0 rows)

-[ RECORD 1 ]---+-----
slot_name       | some_slot
active          | f
lag_bytes       | 100
`
	events := getReplicationStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events for role=Replica, got %d", len(events))
	}
}

func TestGetBackupStatusTool_ParsesTypedFields(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+--
archive_mode | on

-[ RECORD 1 ]----+----------------------------
archived_count   | 42
last_archived_wal| 000000010000000000000001
last_archived_time| 2026-09-24 12:00:00.000000+00
failed_count     | 3
last_failed_wal  | 000000010000000000000000
last_failed_time | 2026-09-24 11:00:00.000000+00
stats_reset      | 2026-09-01 00:00:00.000000+00
archiving_stale  | f
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getBackupStatusTool(ctx, GetBackupStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBackupStatusTool() error = %v, want nil", err)
	}
	if result.ArchiveMode != "on" {
		t.Errorf("ArchiveMode = %q, want on", result.ArchiveMode)
	}
	if result.ArchivedCount != 42 || result.FailedCount != 3 {
		t.Errorf("got ArchivedCount=%d FailedCount=%d, want 42/3", result.ArchivedCount, result.FailedCount)
	}
	if result.LastArchivedWAL != "000000010000000000000001" {
		t.Errorf("LastArchivedWAL = %q, want 000000010000000000000001", result.LastArchivedWAL)
	}
	if result.ArchivingStale {
		t.Error("ArchivingStale = true, want false (most recent success is after the most recent failure)")
	}
}

// withBackupArchiverEvidenceRules installs a real archiving-stale rule for
// the duration of the calling test, mirroring withReplicationEvidenceRules.
func withBackupArchiverEvidenceRules(t *testing.T) {
	t.Helper()
	orig := backupArchiverEvidenceRules
	backupArchiverEvidenceRules = []evidence.Rule{
		{Tool: "get_backup_status", Probe: "archiving_stale", Operator: "==", Threshold: true, Signal: "backup_archiving_stale", Detail: "WAL archiving failing — most recent attempt (%s) has not been followed by a success"},
	}
	t.Cleanup(func() { backupArchiverEvidenceRules = orig })
}

func getBackupStatusWithEvidence(t *testing.T, mockOutput string) []audit.Event {
	t.Helper()
	withBackupArchiverEvidenceRules(t)
	defer withMockRunner(mockOutput, nil)()

	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "backup_evidence_test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "database_agent", "sess_backup", "trace_backup")
	t.Cleanup(func() { toolAuditor = origAuditor })

	ctx := newTestContext()
	if _, err := getBackupStatusTool(ctx, GetBackupStatusArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatalf("getBackupStatusTool() error = %v, want nil", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{EventType: audit.EventTypeObjectiveEvidence})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	return events
}

// TestGetBackupStatusTool_StaleArchiving_RecordsObjectiveEvidence is the
// scenario db-backup-archiving-broken (v0.30) produces: the most recent
// archiving attempt failed and no later success has occurred.
func TestGetBackupStatusTool_StaleArchiving_RecordsObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+--
archive_mode | on

-[ RECORD 1 ]----+----------------------------
archived_count   | 10
last_archived_wal| 000000010000000000000001
last_archived_time| 2026-09-24 11:00:00.000000+00
failed_count     | 4
last_failed_wal  | 000000010000000000000005
last_failed_time | 2026-09-24 12:00:00.000000+00
stats_reset      | 2026-09-01 00:00:00.000000+00
archiving_stale  | t
`
	events := getBackupStatusWithEvidence(t, mockOutput)
	if len(events) != 1 {
		t.Fatalf("expected 1 objective_evidence event, got %d", len(events))
	}
	ev := events[0].ObjectiveEvidence
	if ev == nil {
		t.Fatal("ObjectiveEvidence field is nil")
	}
	if ev.Signal != "backup_archiving_stale" {
		t.Errorf("Signal = %q, want backup_archiving_stale", ev.Signal)
	}
	if ev.Resource != "000000010000000000000005" {
		t.Errorf("Resource = %q, want last_failed_wal 000000010000000000000005", ev.Resource)
	}
	if ev.Tool != "get_backup_status" {
		t.Errorf("Tool = %q, want get_backup_status", ev.Tool)
	}
}

// TestGetBackupStatusTool_HealthyArchiving_NoObjectiveEvidence verifies a
// historical failure that's since been followed by a success does not fire
// — pg_stat_archiver is a cumulative counter, not a "has this ever failed"
// flag, and this is the case that distinction exists for.
func TestGetBackupStatusTool_HealthyArchiving_NoObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+--
archive_mode | on

-[ RECORD 1 ]----+----------------------------
archived_count   | 50
last_archived_wal| 00000001000000000000000A
last_archived_time| 2026-09-24 13:00:00.000000+00
failed_count     | 4
last_failed_wal  | 000000010000000000000005
last_failed_time | 2026-09-24 12:00:00.000000+00
stats_reset      | 2026-09-01 00:00:00.000000+00
archiving_stale  | f
`
	events := getBackupStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events when the last failure was since followed by a success, got %d", len(events))
	}
}

// TestGetBackupStatusTool_ArchivingNotConfigured_NoObjectiveEvidence
// verifies archive_mode=off never fires this signal even if a raw
// archiving_stale computation would otherwise be true — not configuring
// archiving at all is a policy choice, not a failure to report on.
func TestGetBackupStatusTool_ArchivingNotConfigured_NoObjectiveEvidence(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]+---
archive_mode | off

-[ RECORD 1 ]----+----------------------------
archived_count   | 0
last_archived_wal|
last_archived_time|
failed_count     | 0
last_failed_wal  |
last_failed_time |
stats_reset      | 2026-09-01 00:00:00.000000+00
archiving_stale  | f
`
	events := getBackupStatusWithEvidence(t, mockOutput)
	if len(events) != 0 {
		t.Errorf("expected 0 objective_evidence events when archive_mode=off, got %d", len(events))
	}
}

func TestSetArchiveCommandTool_Success(t *testing.T) {
	mockOutput := "ALTER SYSTEM\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := setArchiveCommandTool(ctx, SetArchiveCommandArgs{
		ConnectionString: "host=localhost",
		Command:          "/usr/bin/wal-archive %p %f",
	})
	if err != nil {
		t.Fatalf("setArchiveCommandTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ALTER SYSTEM") {
		t.Errorf("setArchiveCommandTool() output = %q, want to contain ALTER SYSTEM", result.Output)
	}
}

// allCallsCapturingRunner is like capturingRunner but keeps every call's
// args, not just the last — needed here because setArchiveCommandImpl makes
// two sequential psql invocations (ALTER SYSTEM SET, then
// SELECT pg_reload_conf()) and the escaping under test is only in the
// first one.
type allCallsCapturingRunner struct {
	calls [][]string
}

func (m *allCallsCapturingRunner) Run(_ context.Context, _ string, args []string, _ []string) (string, error) {
	m.calls = append(m.calls, args)
	return "ALTER SYSTEM\n", nil
}

// TestSetArchiveCommandTool_EscapesSingleQuotes guards against SQL
// injection via a command value containing a single quote — a real
// possibility here, unlike drop_replication_slot's alphanumeric-only slot
// names, since a shell command can legitimately contain any character.
func TestSetArchiveCommandTool_EscapesSingleQuotes(t *testing.T) {
	capture := &allCallsCapturingRunner{}
	old := cmdRunner
	cmdRunner = capture
	defer func() { cmdRunner = old }()

	ctx := newTestContext()
	_, err := setArchiveCommandTool(ctx, SetArchiveCommandArgs{
		ConnectionString: "host=localhost",
		Command:          "echo 'test' && cp %p /archive/%f",
	})
	if err != nil {
		t.Fatalf("setArchiveCommandTool() unexpected Go error: %v", err)
	}
	if len(capture.calls) == 0 {
		t.Fatal("expected at least one psql invocation")
	}
	joined := strings.Join(capture.calls[0], " ")
	if !strings.Contains(joined, `echo ''test''`) {
		t.Errorf("first psql call args = %v, want single quotes in Command doubled for safe embedding", capture.calls[0])
	}
}

// Test error handling for all tools
// Note: Errors are now returned in the output text (not as Go errors)
// so that the LLM can see them when orchestrator calls sub-agents.
func TestToolsErrorHandling(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()
	ctx := newTestContext()

	tests := []struct {
		name     string
		fn       func() (string, error) // extracts .Output — decouples this table from each tool's exact result type
		toolName string
	}{
		{"getServerInfoTool", func() (string, error) { r, err := getServerInfoTool(ctx, GetServerInfoArgs{}); return r.Output, err }, "get_server_info"},
		{"getDatabaseInfoTool", func() (string, error) {
			r, err := getDatabaseInfoTool(ctx, GetDatabaseInfoArgs{})
			return r.Output, err
		}, "get_database_info"},
		{"getActiveConnectionsTool", func() (string, error) {
			r, err := getActiveConnectionsTool(ctx, GetActiveConnectionsArgs{})
			return r.Output, err
		}, "get_active_connections"},
		{"getConnectionStatsTool", func() (string, error) {
			r, err := getConnectionStatsTool(ctx, GetConnectionStatsArgs{})
			return r.Output, err
		}, "get_connection_stats"},
		{"getDatabaseStatsTool", func() (string, error) {
			r, err := getDatabaseStatsTool(ctx, GetDatabaseStatsArgs{})
			return r.Output, err
		}, "get_database_stats"},
		{"getConfigParameterTool", func() (string, error) {
			r, err := getConfigParameterTool(ctx, GetConfigParameterArgs{})
			return r.Output, err
		}, "get_config_parameter"},
		{"getReplicationStatusTool", func() (string, error) {
			r, err := getReplicationStatusTool(ctx, GetReplicationStatusArgs{})
			return r.Output, err
		}, "get_replication_status"},
		{"getLockInfoTool", func() (string, error) { r, err := getLockInfoTool(ctx, GetLockInfoArgs{}); return r.Output, err }, "get_lock_info"},
		{"getTableStatsTool", func() (string, error) { r, err := getTableStatsTool(ctx, GetTableStatsArgs{}); return r.Output, err }, "get_table_stats"},
		{"getBgwriterStatsTool", func() (string, error) {
			r, err := getBgwriterStatsTool(ctx, GetBgwriterStatsArgs{})
			return r.Output, err
		}, "get_bgwriter_stats"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			output, err := tt.fn()
			if err != nil {
				t.Errorf("%s() unexpected Go error: %v", tt.name, err)
			}
			if !strings.Contains(output, "ERROR") {
				t.Errorf("%s() output = %q, want to contain 'ERROR'", tt.name, output)
			}
			if !strings.Contains(output, tt.toolName) {
				t.Errorf("%s() output = %q, want to contain %q", tt.name, output, tt.toolName)
			}
		})
	}
}

// =============================================================================
// get_status_summary
// =============================================================================

func TestGetStatusSummaryTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+---
status_summary | {"status":"ok","version":"PG 16.3","uptime":"15d 17h","connections":10,"max_connections":100,"cache_hit_ratio":99.98}
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getStatusSummaryTool(ctx, GetStatusSummaryArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getStatusSummaryTool() error = %v, want nil", err)
	}

	var summary struct {
		Status        string  `json:"status"`
		Version       string  `json:"version"`
		Uptime        string  `json:"uptime"`
		Connections   int     `json:"connections"`
		MaxConns      int     `json:"max_connections"`
		CacheHitRatio float64 `json:"cache_hit_ratio"`
	}
	if err := json.Unmarshal([]byte(result.Output), &summary); err != nil {
		t.Fatalf("output is not valid JSON: %v\noutput: %s", err, result.Output)
	}
	if summary.Status != "ok" {
		t.Errorf("status = %q, want ok", summary.Status)
	}
	if summary.Version != "PG 16.3" {
		t.Errorf("version = %q, want PG 16.3", summary.Version)
	}
	if summary.Connections != 10 {
		t.Errorf("connections = %d, want 10", summary.Connections)
	}
	if summary.MaxConns != 100 {
		t.Errorf("max_connections = %d, want 100", summary.MaxConns)
	}
}

func TestGetStatusSummaryTool_PsqlError(t *testing.T) {
	defer withMockRunner("", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := getStatusSummaryTool(ctx, GetStatusSummaryArgs{})
	if err != nil {
		t.Fatalf("getStatusSummaryTool() unexpected Go error: %v", err)
	}

	// Error is encoded in JSON, not returned as a Go error.
	var summary struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(result.Output), &summary); err != nil {
		t.Fatalf("error output is not valid JSON: %v\noutput: %s", err, result.Output)
	}
	if summary.Status != "error" {
		t.Errorf("status = %q, want error", summary.Status)
	}
}

func TestGetStatusSummaryTool_MalformedOutput(t *testing.T) {
	// psql returns output that doesn't contain the expected field name.
	defer withMockRunner("unexpected output with no status_summary field", nil)()

	ctx := newTestContext()
	result, err := getStatusSummaryTool(ctx, GetStatusSummaryArgs{})
	if err != nil {
		t.Fatalf("getStatusSummaryTool() unexpected Go error: %v", err)
	}

	var summary struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(result.Output), &summary); err != nil {
		t.Fatalf("malformed-output result is not valid JSON: %v\noutput: %s", err, result.Output)
	}
	if summary.Status != "error" {
		t.Errorf("status = %q, want error", summary.Status)
	}
}

// =============================================================================
// parseTerminatedCount
// =============================================================================

func TestParseTerminatedCount(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   int
	}{
		{
			name:   "single row terminated",
			output: "-[ RECORD 1 ]---+---\nterminated | 5\n",
			want:   5,
		},
		{
			name:   "zero terminated",
			output: "-[ RECORD 1 ]---+---\nterminated | 0\n",
			want:   0,
		},
		{
			name:   "large count",
			output: "-[ RECORD 1 ]---+---\nterminated | 42\n",
			want:   42,
		},
		{
			name:   "no terminated field",
			output: "-[ RECORD 1 ]---+---\npid | 12345\nstate | idle\n",
			want:   0,
		},
		{
			name:   "empty output",
			output: "",
			want:   0,
		},
		{
			name:   "unrelated pipe line",
			output: "name | value\n",
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseTerminatedCount(tt.output)
			if got != tt.want {
				t.Errorf("parseTerminatedCount(%q) = %d, want %d", tt.output, got, tt.want)
			}
		})
	}
}

// =============================================================================
// parsePgFunctionResult
// =============================================================================

func TestParsePgFunctionResult(t *testing.T) {
	tests := []struct {
		name   string
		output string
		want   int
	}{
		{
			// Typical psql -x output when pg_cancel_backend succeeds.
			name: "cancelled true",
			output: `-[ RECORD 1 ]---+------------------------------
cancelled       | t
pid             | 12345
usename         | app_user
datname         | testdb
state           | active
query_preview   | SELECT 1
`,
			want: 1,
		},
		{
			// pg_cancel_backend returned false (backend existed but cancel failed).
			name: "cancelled false",
			output: `-[ RECORD 1 ]---+------------------------------
cancelled       | f
pid             | 12345
usename         | app_user
datname         | testdb
state           | active
query_preview   | SELECT 1
`,
			want: 0,
		},
		{
			// Typical psql -x output when pg_terminate_backend succeeds.
			name: "terminated true",
			output: `-[ RECORD 1 ]---+------------------------------
terminated      | t
pid             | 5678
usename         | other_user
datname         | proddb
state           | idle
query_preview   | COMMIT
`,
			want: 1,
		},
		{
			// pg_terminate_backend returned false.
			name: "terminated false",
			output: `-[ RECORD 1 ]---+------------------------------
terminated      | f
pid             | 5678
usename         | other_user
datname         | proddb
state           | idle
query_preview   | COMMIT
`,
			want: 0,
		},
		{
			// No matching column — should return 0.
			name:   "no relevant column",
			output: "-[ RECORD 1 ]---+---\npid | 12345\nstate | idle\n",
			want:   0,
		},
		{
			name:   "empty output",
			output: "",
			want:   0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parsePgFunctionResult(tt.output)
			if got != tt.want {
				t.Errorf("parsePgFunctionResult(%q) = %d, want %d", tt.output, got, tt.want)
			}
		})
	}
}

// =============================================================================
// parseExpandedRow / parseConnectionPlan / formatDuration / formatConnectionPlan
// =============================================================================

func TestParseExpandedRow(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  map[string]string
	}{
		{
			name: "simple record",
			input: `-[ RECORD 1 ]---+----
pid             | 12345
usename         | alice
datname         | mydb
state           | active
`,
			want: map[string]string{
				"pid":     "12345",
				"usename": "alice",
				"datname": "mydb",
				"state":   "active",
			},
		},
		{
			name: "boolean fields",
			input: `-[ RECORD 1 ]---+----
has_open_tx     | t
has_writes      | f
`,
			want: map[string]string{
				"has_open_tx": "t",
				"has_writes":  "f",
			},
		},
		{
			name: "empty value",
			input: `-[ RECORD 1 ]---+----
locked_tables   |
current_query   | SELECT 1
`,
			want: map[string]string{
				"locked_tables": "",
				"current_query": "SELECT 1",
			},
		},
		{
			name:  "empty input",
			input: "",
			want:  map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseExpandedRow(tt.input)
			for k, want := range tt.want {
				if got[k] != want {
					t.Errorf("parseExpandedRow()[%q] = %q, want %q", k, got[k], want)
				}
			}
			if len(got) != len(tt.want) {
				t.Errorf("parseExpandedRow() returned %d keys, want %d; got %v", len(got), len(tt.want), got)
			}
		})
	}
}

func TestParseConnectionPlan(t *testing.T) {
	t.Run("idle session no tx", func(t *testing.T) {
		output := `-[ RECORD 1 ]---+----
pid                  | 111
usename              | alice
datname              | mydb
client_addr          | 10.0.0.1
state                | idle
state_duration_secs  | 30
has_open_tx          | f
open_tx_secs         | 0
has_writes           | f
total_locks          | 2
row_locks            | 0
locked_tables        | pg_class
current_query        | SELECT 1
`
		plan := parseConnectionPlan(111, output)
		if plan.PID != 111 {
			t.Errorf("PID = %d, want 111", plan.PID)
		}
		if plan.User != "alice" {
			t.Errorf("User = %q, want alice", plan.User)
		}
		if plan.State != "idle" {
			t.Errorf("State = %q, want idle", plan.State)
		}
		if plan.StateDurationSecs != 30 {
			t.Errorf("StateDurationSecs = %d, want 30", plan.StateDurationSecs)
		}
		if plan.HasOpenTransaction {
			t.Error("HasOpenTransaction = true, want false")
		}
		if plan.HasWrites {
			t.Error("HasWrites = true, want false")
		}
		if plan.RollbackMinSecs != 0 || plan.RollbackMaxSecs != 0 {
			t.Errorf("rollback estimate = [%d, %d], want [0, 0] for read-only", plan.RollbackMinSecs, plan.RollbackMaxSecs)
		}
	})

	t.Run("write tx with locks", func(t *testing.T) {
		output := `-[ RECORD 1 ]---+----
pid                  | 222
usename              | writer
datname              | proddb
client_addr          | 192.168.1.5
state                | idle in transaction
state_duration_secs  | 120
has_open_tx          | t
open_tx_secs         | 600
has_writes           | t
total_locks          | 5
row_locks            | 2
locked_tables        | orders, customers
current_query        | UPDATE orders SET status = 'shipped' WHERE id = 42
`
		plan := parseConnectionPlan(222, output)
		if !plan.HasOpenTransaction {
			t.Error("HasOpenTransaction = false, want true")
		}
		if plan.OpenTxAgeSecs != 600 {
			t.Errorf("OpenTxAgeSecs = %d, want 600", plan.OpenTxAgeSecs)
		}
		if !plan.HasWrites {
			t.Error("HasWrites = false, want true")
		}
		if len(plan.LockedTables) != 2 {
			t.Errorf("LockedTables = %v, want [orders customers]", plan.LockedTables)
		}
		if plan.TotalLocks != 5 {
			t.Errorf("TotalLocks = %d, want 5", plan.TotalLocks)
		}
		if plan.RowLocks != 2 {
			t.Errorf("RowLocks = %d, want 2", plan.RowLocks)
		}
		// 600 seconds: min = max(1, 300) = 300, max = 1200
		if plan.RollbackMinSecs != 300 {
			t.Errorf("RollbackMinSecs = %d, want 300", plan.RollbackMinSecs)
		}
		if plan.RollbackMaxSecs != 1200 {
			t.Errorf("RollbackMaxSecs = %d, want 1200", plan.RollbackMaxSecs)
		}
	})

	t.Run("short write tx rollback minimum", func(t *testing.T) {
		// open_tx_secs=1 → min = max(1, 0) = 1, max = 2
		output := `-[ RECORD 1 ]---+----
pid                  | 333
usename              | u
datname              | db
client_addr          | local
state                | idle in transaction
state_duration_secs  | 0
has_open_tx          | t
open_tx_secs         | 1
has_writes           | t
total_locks          | 1
row_locks            | 0
locked_tables        |
current_query        | INSERT INTO t VALUES (1)
`
		plan := parseConnectionPlan(333, output)
		if plan.RollbackMinSecs != 1 {
			t.Errorf("RollbackMinSecs = %d, want 1 (clamped minimum)", plan.RollbackMinSecs)
		}
		if plan.RollbackMaxSecs != 2 {
			t.Errorf("RollbackMaxSecs = %d, want 2", plan.RollbackMaxSecs)
		}
	})
}

func TestFormatDuration(t *testing.T) {
	tests := []struct {
		secs int
		want string
	}{
		{0, "0s"},
		{-5, "0s"},
		{1, "1s"},
		{59, "59s"},
		{60, "1m 0s"},
		{90, "1m 30s"},
		{3599, "59m 59s"},
		{3600, "1h 0m"},
		{3661, "1h 1m"},
		{7322, "2h 2m"},
	}
	for _, tt := range tests {
		got := formatDuration(tt.secs)
		if got != tt.want {
			t.Errorf("formatDuration(%d) = %q, want %q", tt.secs, got, tt.want)
		}
	}
}

func TestFormatConnectionPlan(t *testing.T) {
	t.Run("no open transaction", func(t *testing.T) {
		plan := ConnectionPlan{
			PID:               42,
			User:              "alice",
			Database:          "mydb",
			ClientAddr:        "10.0.0.1",
			State:             "idle",
			StateDurationSecs: 15,
		}
		out := formatConnectionPlan(plan)
		if !strings.Contains(out, "Session PID 42") {
			t.Errorf("missing PID header: %q", out)
		}
		if !strings.Contains(out, "No open transaction") {
			t.Errorf("missing no-tx message: %q", out)
		}
		if strings.Contains(out, "Transaction:") {
			t.Errorf("should not contain Transaction section: %q", out)
		}
	})

	t.Run("read-only transaction", func(t *testing.T) {
		plan := ConnectionPlan{
			PID:                42,
			User:               "bob",
			Database:           "proddb",
			State:              "idle in transaction",
			HasOpenTransaction: true,
			OpenTxAgeSecs:      300,
			HasWrites:          false,
		}
		out := formatConnectionPlan(plan)
		if !strings.Contains(out, "Transaction:") {
			t.Errorf("missing Transaction section: %q", out)
		}
		if !strings.Contains(out, "read-only") {
			t.Errorf("missing read-only label: %q", out)
		}
		if strings.Contains(out, "Rollback estimate") {
			t.Errorf("should not have rollback estimate for read-only: %q", out)
		}
	})

	t.Run("write transaction with estimate", func(t *testing.T) {
		plan := ConnectionPlan{
			PID:                99,
			User:               "writer",
			Database:           "orders",
			State:              "idle in transaction",
			HasOpenTransaction: true,
			OpenTxAgeSecs:      600,
			HasWrites:          true,
			TotalLocks:         3,
			RowLocks:           1,
			LockedTables:       []string{"orders"},
			RollbackMinSecs:    300,
			RollbackMaxSecs:    1200,
			CurrentQuery:       "UPDATE orders SET x=1",
		}
		out := formatConnectionPlan(plan)
		if !strings.Contains(out, "Has writes:    yes") {
			t.Errorf("missing has-writes: %q", out)
		}
		if !strings.Contains(out, "Locked tables: orders") {
			t.Errorf("missing locked tables: %q", out)
		}
		if !strings.Contains(out, "Rollback estimate") {
			t.Errorf("missing rollback estimate: %q", out)
		}
		if !strings.Contains(out, "UPDATE orders") {
			t.Errorf("missing last query: %q", out)
		}
	})
}

// =============================================================================
// getSessionInfoTool
// =============================================================================

func TestGetSessionInfoTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+----
pid                  | 38553
usename              | app_user
datname              | production
client_addr          | 10.1.2.3
state                | idle in transaction
state_duration_secs  | 45
has_open_tx          | t
open_tx_secs         | 45
has_writes           | t
total_locks          | 3
row_locks            | 1
locked_tables        | orders
current_query        | UPDATE orders SET shipped = true WHERE id = 7
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getSessionInfoTool(ctx, GetSessionInfoArgs{
		ConnectionString: "host=localhost",
		PID:              38553,
	})
	if err != nil {
		t.Fatalf("getSessionInfoTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "Session PID 38553") {
		t.Errorf("output missing PID header: %q", result.Output)
	}
	if !strings.Contains(result.Output, "app_user") {
		t.Errorf("output missing user: %q", result.Output)
	}
	if !strings.Contains(result.Output, "Has writes:    yes") {
		t.Errorf("output missing has-writes: %q", result.Output)
	}
	if !strings.Contains(result.Output, "Rollback estimate") {
		t.Errorf("output missing rollback estimate: %q", result.Output)
	}
}

func TestGetSessionInfoTool_NoPidFound(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getSessionInfoTool(ctx, GetSessionInfoArgs{
		ConnectionString: "host=localhost",
		PID:              9999,
	})
	if err != nil {
		t.Fatalf("getSessionInfoTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "no session found with pid 9999") {
		t.Errorf("output = %q, want 'no session found' message", result.Output)
	}
}

// =============================================================================
// cancelQueryTool
// =============================================================================

func TestCancelQueryTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+------------------------------
cancelled       | t
pid             | 12345
usename         | app_user
datname         | testdb
state           | active
query_preview   | SELECT * FROM orders WHERE id = 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "cancelled") {
		t.Errorf("cancelQueryTool() output = %q, want to contain 'cancelled'", result.Output)
	}
	if !strings.Contains(result.Output, "12345") {
		t.Errorf("cancelQueryTool() output = %q, want to contain pid", result.Output)
	}
}

func TestCancelQueryTool_NoPidFound(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              99999,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	// inspectConnection is now called first; "(0 rows)" from the mock causes it to
	// report "no session found" before the actual cancel runs.
	if !strings.Contains(result.Output, "no session found with pid 99999") {
		t.Errorf("cancelQueryTool() output = %q, want 'no session found' message", result.Output)
	}
}

func TestCancelQueryTool_Failure(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              123,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("cancelQueryTool() output = %q, want ERROR on failure", result.Output)
	}
	if !strings.Contains(result.Output, "cancel_query") {
		t.Errorf("cancelQueryTool() output = %q, want tool name in error", result.Output)
	}
}

func TestCancelQueryTool_Level1_ReturnedFalse(t *testing.T) {
	// pg_cancel_backend() returned "f" — SIGINT was not delivered.
	// Level-1 check must surface CANCELLATION FAILED instead of silent success.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_cancel_backend returns "f"
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled       | f\npid             | 12345\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "CANCELLATION FAILED") {
		t.Errorf("cancelQueryTool() output = %q, want 'CANCELLATION FAILED'", result.Output)
	}
	if !strings.Contains(result.Output, "12345") {
		t.Errorf("cancelQueryTool() output = %q, want PID in failure message", result.Output)
	}
}

// withZeroVerifyConfig replaces verifyRetryConfig with a zero-delay 1-attempt
// config for the duration of the test, then restores the original on cleanup.
func withZeroVerifyConfig() func() {
	old := verifyRetryConfig
	verifyRetryConfig = retryutil.Config{MaxAttempts: 1, InitialDelay: 0, BackoffFactor: 1}
	return func() { verifyRetryConfig = old }
}

// withZeroTerminateConfig does the same for verifyTerminateConfig.
func withZeroTerminateConfig() func() {
	old := verifyTerminateConfig
	verifyTerminateConfig = retryutil.Config{MaxAttempts: 1, InitialDelay: 0, BackoffFactor: 1}
	return func() { verifyTerminateConfig = old }
}

func TestCancelQueryTool_Level2_StillActive(t *testing.T) {
	// pg_cancel_backend() returned "t" but the backend's state is still "active".
	// The query may be in a non-interruptible kernel call; Level-2 fires a warning.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_cancel_backend returns "t"
	//   call #3: runPsql (verify) — state = active (exhausted → 1 attempt, immediate)
	defer withZeroVerifyConfig()()
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled       | t\npid             | 12345\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+------\nstate | active\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "VERIFICATION WARNING") {
		t.Errorf("cancelQueryTool() output = %q, want 'VERIFICATION WARNING'", result.Output)
	}
	if !strings.Contains(result.Output, "12345") {
		t.Errorf("cancelQueryTool() output = %q, want PID in warning", result.Output)
	}
	if result.VerifyStatus != "warning" {
		t.Errorf("cancelQueryTool() VerifyStatus = %q, want warning", result.VerifyStatus)
	}
}

func TestCancelQueryTool_Level2_ResolvesOnRetry(t *testing.T) {
	// Level-2 re-check: first verify call still shows active; second shows cleared.
	// The tool should return success with RetryCount=1.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_cancel_backend returns "t"
	//   call #3: verify — state = active (still running)
	//   call #4: verify — no rows (pid gone) → resolved
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled       | t\npid             | 12345\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+------\nstate | active\n", err: nil},
		psqlResponse{out: "(0 rows)", err: nil},
	)()
	// Use zero delays but keep MaxAttempts=3 so the retry loop runs.
	old := verifyRetryConfig
	verifyRetryConfig = retryutil.Config{MaxAttempts: 3, InitialDelay: 0, BackoffFactor: 1}
	defer func() { verifyRetryConfig = old }()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if result.VerifyStatus != "ok" {
		t.Errorf("cancelQueryTool() VerifyStatus = %q, want ok", result.VerifyStatus)
	}
	if result.RetryCount != 1 {
		t.Errorf("cancelQueryTool() RetryCount = %d, want 1", result.RetryCount)
	}
	if strings.Contains(result.Output, "VERIFICATION WARNING") {
		t.Errorf("cancelQueryTool() output contains unexpected VERIFICATION WARNING when resolved")
	}
}

func TestCancelQueryTool_Level2_ExhaustedWarning(t *testing.T) {
	// All re-checks return active — retry loop exhausted; tool returns warning.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_cancel_backend returns "t"
	//   call #3-5: verify — state = active (always, seqMockRunner reuses last)
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled       | t\npid             | 12345\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+------\nstate | active\n", err: nil},
	)()
	old := verifyRetryConfig
	verifyRetryConfig = retryutil.Config{MaxAttempts: 3, InitialDelay: 0, BackoffFactor: 1}
	defer func() { verifyRetryConfig = old }()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if result.VerifyStatus != "warning" {
		t.Errorf("cancelQueryTool() VerifyStatus = %q, want warning", result.VerifyStatus)
	}
	if result.RetryCount != 2 {
		t.Errorf("cancelQueryTool() RetryCount = %d, want 2", result.RetryCount)
	}
	if !strings.Contains(result.Output, "VERIFICATION WARNING") {
		t.Errorf("cancelQueryTool() output = %q, want 'VERIFICATION WARNING'", result.Output)
	}
}

func TestCancelQueryTool_IdleInTransaction_FalsePositive(t *testing.T) {
	// pg_cancel_backend() returns true for an idle-in-transaction session, but the
	// connection and its locks persist — SIGINT has no effect when no query is running.
	// Level-2 verification also passes: it checks whether state left "active", but the
	// session was never active, so the first poll succeeds immediately.
	// The tool returns VerifyStatus="ok" with no warning — a false positive.
	// Callers must read the "idle in transaction" state in the output and escalate
	// to terminate_connection rather than treating cancelled=t as proof of fix.
	//   call #1: inspectConnection — state=idle in transaction
	//   call #2: pg_cancel_backend — cancelled=t (signal delivered, session unaffected)
	//   call #3: level-2 verify   — state=idle in transaction (not "active" → passes)
	defer withZeroVerifyConfig()()
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled       | t\npid             | 5678\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+------\nstate | idle in transaction\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	// Tool reports ok — the false positive.
	if result.VerifyStatus != "ok" {
		t.Errorf("VerifyStatus = %q, want ok (idle-in-tx cancel produces false positive)", result.VerifyStatus)
	}
	if strings.Contains(result.Output, "VERIFICATION WARNING") {
		t.Errorf("output contains unexpected VERIFICATION WARNING; idle-in-tx cancel passes level-2 silently")
	}
	// The "idle in transaction" state must be visible in the output so a caller
	// can detect the false positive and escalate to terminate_connection.
	if !strings.Contains(result.Output, "idle in transaction") {
		t.Errorf("output = %q, want 'idle in transaction' state visible to caller", result.Output)
	}
}

// =============================================================================
// terminateConnectionTool
// =============================================================================

func TestTerminateConnectionTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+------------------------------
terminated      | t
pid             | 5678
usename         | slow_client
datname         | appdb
state           | idle in transaction
query_preview   | BEGIN
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "terminated") {
		t.Errorf("terminateConnectionTool() output = %q, want to contain 'terminated'", result.Output)
	}
	if !strings.Contains(result.Output, "5678") {
		t.Errorf("terminateConnectionTool() output = %q, want to contain pid", result.Output)
	}
}

func TestTerminateConnectionTool_NoPidFound(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              11111,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	// inspectConnection is now called first; "(0 rows)" from the mock causes it to
	// report "no session found" before the actual terminate runs.
	if !strings.Contains(result.Output, "no session found with pid 11111") {
		t.Errorf("terminateConnectionTool() output = %q, want 'no session found' message", result.Output)
	}
}

func TestTerminateConnectionTool_Failure(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateConnectionTool() output = %q, want ERROR on failure", result.Output)
	}
	if !strings.Contains(result.Output, "terminate_connection") {
		t.Errorf("terminateConnectionTool() output = %q, want tool name in error", result.Output)
	}
}

// inspectOutput is a minimal pg_stat_activity record used as the response for
// the inspectConnection step (call #1) in sequence-mock tests.
const testInspectOutput = `-[ RECORD 1 ]---+------------------------------
pid             | 5678
usename         | slow_client
datname         | appdb
state           | idle in transaction
current_query   | BEGIN
`

func TestTerminateConnectionTool_Level1_ReturnedFalse(t *testing.T) {
	// pg_terminate_backend() returned "f" — the backend was not terminated.
	// Level-1 check must surface a clear TERMINATION FAILED message instead of
	// silently returning success (the hallucination scenario).
	//   call #1: inspectConnection (get_session_info)
	//   call #2: runPsqlAs — pg_terminate_backend returns "f"
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\nterminated      | f\npid             | 5678\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "TERMINATION FAILED") {
		t.Errorf("terminateConnectionTool() output = %q, want 'TERMINATION FAILED'", result.Output)
	}
	if !strings.Contains(result.Output, "5678") {
		t.Errorf("terminateConnectionTool() output = %q, want PID in failure message", result.Output)
	}
}

func TestTerminateConnectionTool_Level2_PidStillAlive(t *testing.T) {
	// pg_terminate_backend() returned "t" but the backend is still present in
	// pg_stat_activity — the Level-2 verification check must fire.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_terminate_backend returns "t"
	//   call #3: runPsql (verify) — still_alive = 1 (both attempts, reused)
	defer withZeroTerminateConfig()()
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\nterminated      | t\npid             | 5678\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+---\nstill_alive | 1\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "VERIFICATION FAILED") {
		t.Errorf("terminateConnectionTool() output = %q, want 'VERIFICATION FAILED'", result.Output)
	}
	if !strings.Contains(result.Output, "5678") {
		t.Errorf("terminateConnectionTool() output = %q, want PID in verification message", result.Output)
	}
	if result.VerifyStatus != "escalation_required" {
		t.Errorf("terminateConnectionTool() VerifyStatus = %q, want escalation_required", result.VerifyStatus)
	}
}

func TestTerminateConnectionTool_Level2_ResolvesOnRetry(t *testing.T) {
	// Level-2 re-check: first verify still shows pid alive; second verify confirms gone.
	// The tool should return success with RetryCount=1.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_terminate_backend returns "t"
	//   call #3: verify — still_alive = 1 (not yet gone)
	//   call #4: verify — 0 rows (pid gone) → resolved
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\nterminated      | t\npid             | 5678\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+---\nstill_alive | 1\n", err: nil},
		psqlResponse{out: "(0 rows)", err: nil},
	)()
	old := verifyTerminateConfig
	verifyTerminateConfig = retryutil.Config{MaxAttempts: 2, InitialDelay: 0, BackoffFactor: 1}
	defer func() { verifyTerminateConfig = old }()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if result.VerifyStatus != "ok" {
		t.Errorf("terminateConnectionTool() VerifyStatus = %q, want ok", result.VerifyStatus)
	}
	if result.RetryCount != 1 {
		t.Errorf("terminateConnectionTool() RetryCount = %d, want 1", result.RetryCount)
	}
	if strings.Contains(result.Output, "VERIFICATION FAILED") {
		t.Errorf("terminateConnectionTool() output contains unexpected VERIFICATION FAILED when resolved")
	}
}

func TestTerminateConnectionTool_Level2_EscalationRequired(t *testing.T) {
	// Both verify attempts show pid still alive — escalation required.
	//   call #1: inspectConnection
	//   call #2: runPsqlAs — pg_terminate_backend returns "t"
	//   call #3-4: verify — still_alive = 1 (always, reused)
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutput, err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+-----\nterminated      | t\npid             | 5678\n", err: nil},
		psqlResponse{out: "-[ RECORD 1 ]---+---\nstill_alive | 1\n", err: nil},
	)()
	old := verifyTerminateConfig
	verifyTerminateConfig = retryutil.Config{MaxAttempts: 2, InitialDelay: 0, BackoffFactor: 1}
	defer func() { verifyTerminateConfig = old }()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if result.VerifyStatus != "escalation_required" {
		t.Errorf("terminateConnectionTool() VerifyStatus = %q, want escalation_required", result.VerifyStatus)
	}
	if result.RetryCount != 1 {
		t.Errorf("terminateConnectionTool() RetryCount = %d, want 1", result.RetryCount)
	}
	if !strings.Contains(result.Output, "ESCALATION REQUIRED") {
		t.Errorf("terminateConnectionTool() output = %q, want 'ESCALATION REQUIRED'", result.Output)
	}
}

// =============================================================================
// terminateIdleConnectionsTool
// =============================================================================

func TestTerminateIdleConnectionsTool_NegativeIdle(t *testing.T) {
	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      -1, // Negative is invalid
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want ERROR for idle_minutes < 0", result.Output)
	}
	if !strings.Contains(result.Output, "idle_minutes") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want idle_minutes in error", result.Output)
	}
}

func TestTerminateIdleConnectionsTool_DryRun_Found(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]---+----------
pid             | 100
usename         | app
datname         | testdb
client_addr     | 10.0.0.1
state           | idle
idle_minutes    | 15
last_query      | SELECT 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "[DRY RUN]") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want [DRY RUN] prefix", result.Output)
	}
	if !strings.Contains(result.Output, "Would terminate") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want 'Would terminate' in dry-run output", result.Output)
	}
}

func TestTerminateIdleConnectionsTool_DryRun_NoneFound(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      30,
		DryRun:           true,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "[DRY RUN]") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want [DRY RUN] prefix", result.Output)
	}
	if !strings.Contains(result.Output, "No idle connections") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want 'No idle connections'", result.Output)
	}
}

func TestTerminateIdleConnectionsTool_Success(t *testing.T) {
	mockOutput := "-[ RECORD 1 ]---+---\nterminated | 3\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "terminated") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want terminated count", result.Output)
	}
}

// replyingCapture records the psql arguments like capturingRunner but answers
// with a configurable reply, which the terminate tests need (a count, not an
// EXPLAIN plan).
type replyingCapture struct {
	lastArgs []string
	reply    string
}

func (c *replyingCapture) Run(_ context.Context, _ string, args []string, _ []string) (string, error) {
	c.lastArgs = args
	return c.reply, nil
}

func withReplyingCapture(t *testing.T, reply string) *replyingCapture {
	t.Helper()
	c := &replyingCapture{reply: reply}
	old := cmdRunner
	cmdRunner = c
	t.Cleanup(func() { cmdRunner = old })
	return c
}

// sentQuery returns the -c argument of the last psql call c saw.
func (c *replyingCapture) sentQuery(t *testing.T) string {
	t.Helper()
	return psqlQueryArg(t, &capturingRunner{lastArgs: c.lastArgs})
}

// exclude_applications spares the sessions a human has said to protect. The
// protection has to be in the SQL that kills, not in the model's say-so, so
// the test reads the statement that was actually sent.
func TestTerminateIdleConnectionsTool_ExcludeApplicationsIsInTheKillQuery(t *testing.T) {
	for _, dryRun := range []bool{false, true} {
		capture := withReplyingCapture(t, "-[ RECORD 1 ]---+---\nterminated | 93\n")
		if _, err := terminateIdleConnectionsTool(newTestContext(), TerminateIdleConnectionsArgs{
			ConnectionString:    "host=localhost",
			IdleMinutes:         0,
			DryRun:              dryRun,
			ExcludeApplications: []string{"ldgr_sync", "etl.nightly-2"},
		}); err != nil {
			t.Fatal(err)
		}
		q := capture.sentQuery(t)
		want := "AND application_name NOT IN ('ldgr_sync', 'etl.nightly-2')"
		if !strings.Contains(q, want) {
			t.Errorf("dry_run=%v: query = %q, want it to contain %q", dryRun, q, want)
		}
	}
}

func TestTerminateIdleConnectionsTool_NoExcludeListLeavesQueryUnfiltered(t *testing.T) {
	capture := withReplyingCapture(t, "-[ RECORD 1 ]---+---\nterminated | 3\n")
	if _, err := terminateIdleConnectionsTool(newTestContext(), TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      5,
	}); err != nil {
		t.Fatal(err)
	}
	if q := capture.sentQuery(t); strings.Contains(q, "application_name") {
		t.Errorf("query = %q, want no application_name filter when nothing is excluded", q)
	}
}

// A malformed protection list must refuse to run. Escaping it instead could
// quietly leave the protected session unprotected.
func TestTerminateIdleConnectionsTool_ExcludeApplicationsRejectsOddNames(t *testing.T) {
	for _, name := range []string{"o'brien", "a; DROP TABLE x", "", "two words", "a\"b"} {
		capture := withReplyingCapture(t, "")
		result, err := terminateIdleConnectionsTool(newTestContext(), TerminateIdleConnectionsArgs{
			ConnectionString:    "host=localhost",
			IdleMinutes:         0,
			ExcludeApplications: []string{"ldgr_sync", name},
		})
		if err != nil {
			t.Fatalf("name %q: unexpected Go error: %v", name, err)
		}
		if !strings.Contains(result.Output, "ERROR") || !strings.Contains(result.Output, "exclude_applications") {
			t.Errorf("name %q: output = %q, want an exclude_applications error", name, result.Output)
		}
		if capture.lastArgs != nil {
			t.Errorf("name %q: psql was run (%v); a bad protection list must not reach the database", name, capture.lastArgs)
		}
	}
}

func TestTerminateIdleConnectionsTool_WithDatabaseFilter(t *testing.T) {
	mockOutput := "-[ RECORD 1 ]---+---\nterminated | 1\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
		Database:         "mydb",
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if result.Output == "" {
		t.Error("terminateIdleConnectionsTool() output is empty")
	}
}

func TestTerminateIdleConnectionsTool_Failure(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want ERROR on failure", result.Output)
	}
	if !strings.Contains(result.Output, "terminate_idle_connections") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want tool name in error", result.Output)
	}
}

// =============================================================================
// Policy enforcement helpers for agent-package tests
// =============================================================================

// writeTempDBPolicyFile writes a YAML policy to a temp file and returns its path.
func writeTempDBPolicyFile(t *testing.T, content string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "db-policies-*.yaml")
	if err != nil {
		t.Fatalf("create temp policy file: %v", err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatalf("write temp policy file: %v", err)
	}
	_ = f.Close()
	return f.Name()
}

// withPolicyEnforcer temporarily sets the package-level policyEnforcer for a test.
// Returns a cleanup function that restores the original value.
func withPolicyEnforcer(e *agentutil.PolicyEnforcer) func() {
	old := policyEnforcer
	policyEnforcer = e
	return func() { policyEnforcer = old }
}

// newDenyWriteEnforcer returns a PolicyEnforcer that denies write operations on databases.
func newDenyWriteEnforcer(t *testing.T) *agentutil.PolicyEnforcer {
	t.Helper()
	const yaml = `
version: "1"
policies:
  - name: deny-write
    resources:
      - type: database
    rules:
      - action: write
        effect: deny
        message: "write operations are not permitted in this test"
`
	path := writeTempDBPolicyFile(t, yaml)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "allow",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

// newDenyDestructiveEnforcer returns a PolicyEnforcer that denies destructive operations on databases.
func newDenyDestructiveEnforcer(t *testing.T) *agentutil.PolicyEnforcer {
	t.Helper()
	const yaml = `
version: "1"
policies:
  - name: deny-destructive
    resources:
      - type: database
    rules:
      - action: destructive
        effect: deny
        message: "destructive operations are not permitted in this test"
`
	path := writeTempDBPolicyFile(t, yaml)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "allow",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

// newDenyToolEnforcer returns a PolicyEnforcer that denies access to a specific
// tool name by exact match (using match.tool in the policy YAML).
func newDenyToolEnforcer(t *testing.T, toolName string) *agentutil.PolicyEnforcer {
	t.Helper()
	yamlContent := fmt.Sprintf(`
version: "1"
policies:
  - name: deny-tool-%s
    resources:
      - type: database
        match:
          tool: %s
    rules:
      - action: [read, write, destructive]
        effect: deny
        message: "tool %s is disabled by policy"
`, toolName, toolName, toolName)
	path := writeTempDBPolicyFile(t, yamlContent)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "allow",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

// newDenyToolPatternEnforcer returns a PolicyEnforcer that denies access to tools
// matching a glob pattern (using match.tool_pattern in the policy YAML).
func newDenyToolPatternEnforcer(t *testing.T, toolPattern string) *agentutil.PolicyEnforcer {
	t.Helper()
	yamlContent := fmt.Sprintf(`
version: "1"
policies:
  - name: deny-tool-pattern
    resources:
      - type: database
        match:
          tool_pattern: "%s"
    rules:
      - action: [read, write, destructive]
        effect: deny
        message: "tool matching %s is disabled by policy"
`, toolPattern, toolPattern)
	path := writeTempDBPolicyFile(t, yamlContent)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "allow",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

// newBlastRadiusDBEnforcer returns a PolicyEnforcer that allows destructive ops
// but enforces a max_rows_affected limit (used to test terminate_idle_connections blast-radius).
func newBlastRadiusDBEnforcer(t *testing.T, maxRows int) *agentutil.PolicyEnforcer {
	t.Helper()
	yamlContent := fmt.Sprintf(`
version: "1"
policies:
  - name: db-blast-radius
    resources:
      - type: database
    rules:
      - action: destructive
        effect: allow
        conditions:
          max_rows_affected: %d
`, maxRows)
	path := writeTempDBPolicyFile(t, yamlContent)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "deny",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

// =============================================================================
// Policy enforcement tests
// =============================================================================

func TestCancelQueryTool_PolicyDenied(t *testing.T) {
	// cancel_query uses ActionWrite; the deny-write policy should block it.
	defer withPolicyEnforcer(newDenyWriteEnforcer(t))()
	defer withMockRunner("", nil)() // should not be reached

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              123,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("cancelQueryTool() output = %q, want ERROR on policy denial", result.Output)
	}
	if !strings.Contains(result.Output, "policy denied") {
		t.Errorf("cancelQueryTool() output = %q, want 'policy denied' in error", result.Output)
	}
}

func TestTerminateConnectionTool_PolicyDenied(t *testing.T) {
	// terminate_connection uses ActionDestructive; the deny-destructive policy should block it.
	defer withPolicyEnforcer(newDenyDestructiveEnforcer(t))()
	defer withMockRunner("", nil)() // should not be reached

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateConnectionTool() output = %q, want ERROR on policy denial", result.Output)
	}
	if !strings.Contains(result.Output, "policy denied") {
		t.Errorf("terminateConnectionTool() output = %q, want 'policy denied' in error", result.Output)
	}
}

func TestCancelQueryTool_PostExecPolicyChecked(t *testing.T) {
	// Verifies that when policyEnforcer is set and pg_cancel_backend returns "t",
	// the explicit post-exec CheckDatabaseResult block is exercised.
	// cancel_query targets a single backend — blast-radius ceiling is always 1,
	// so this test focuses on exercising the code path (not triggering denial).
	defer withPolicyEnforcer(newDenyDestructiveEnforcer(t))() // allows write, denies destructive
	mockOutput := `-[ RECORD 1 ]---+------------------------------
cancelled       | t
pid             | 12345
usename         | app_user
datname         | testdb
state           | active
query_preview   | SELECT 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              12345,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	// Write action is allowed by newDenyDestructiveEnforcer (DefaultPolicy: allow).
	// Post-exec block runs with RowsAffected=1; policy allows write → no error.
	if strings.Contains(result.Output, "ERROR") {
		t.Errorf("cancelQueryTool() output = %q, want no error when write is allowed", result.Output)
	}
}

func TestTerminateConnectionTool_PostExecPolicyChecked(t *testing.T) {
	// Verifies that when policyEnforcer is set and pg_terminate_backend returns "t",
	// the explicit post-exec CheckDatabaseResult block is exercised.
	// terminate_connection targets a single backend — blast-radius ceiling is always 1,
	// so this test focuses on exercising the code path (not triggering denial).
	defer withPolicyEnforcer(newDenyWriteEnforcer(t))() // allows destructive, denies write
	mockOutput := `-[ RECORD 1 ]---+------------------------------
terminated      | t
pid             | 5678
usename         | app_user
datname         | testdb
state           | idle
query_preview   | COMMIT
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	// Destructive action is allowed by newDenyWriteEnforcer (DefaultPolicy: allow).
	// Post-exec block runs with RowsAffected=1; policy allows destructive → no error.
	if strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateConnectionTool() output = %q, want no error when destructive is allowed", result.Output)
	}
}

func TestTerminateIdleConnectionsTool_BlastRadiusDenied(t *testing.T) {
	// Policy allows destructive with max 5 rows affected.
	// Mock returns 20 terminated — exceeds the limit.
	// terminate_idle_connections has an explicit secondary blast-radius check
	// using parseTerminatedCount since its output is a SELECT, not a DML tag.
	defer withPolicyEnforcer(newBlastRadiusDBEnforcer(t, 5))()
	mockOutput := "-[ RECORD 1 ]---+---\nterminated | 20\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("output = %q, want ERROR when blast-radius limit (5) is exceeded (20 terminated)", result.Output)
	}
	if !strings.Contains(result.Output, "terminate_idle_connections") {
		t.Errorf("output = %q, want tool name in blast-radius error", result.Output)
	}
}

// =============================================================================
// Infra.json enforcement tests
// =============================================================================

// withInfraConfig temporarily sets the package-level infraConfig for a test.
func withInfraConfig(cfg *infra.Config) func() {
	old := infraConfig
	infraConfig = cfg
	return func() { infraConfig = old }
}

// makeTestInfraConfig builds a minimal infra.Config with one registered database.
func makeTestInfraConfig() *infra.Config {
	return &infra.Config{
		DBServers: map[string]infra.DBServer{
			"prod-db": {
				Name:             "prod-db",
				ConnectionString: "host=prod.example.com dbname=mydb user=postgres",
				Tags:             []string{"production"},
			},
		},
	}
}

func TestResolveDatabaseInfo_InfraEnforced_UnknownConnString(t *testing.T) {
	// infraConfig is set but the connection string is not registered → hard reject.
	defer withInfraConfig(makeTestInfraConfig())()

	_, err := resolveDatabaseInfo("host=unknown.example.com dbname=other user=postgres")
	if err == nil {
		t.Fatal("resolveDatabaseInfo() error = nil, want error for unregistered conn string with infra config set")
	}
	if !strings.Contains(err.Error(), "not registered in infrastructure config") {
		t.Errorf("resolveDatabaseInfo() error = %q, want 'not registered in infrastructure config'", err.Error())
	}
	if !strings.Contains(err.Error(), "prod-db") {
		t.Errorf("resolveDatabaseInfo() error = %q, want known database 'prod-db' listed", err.Error())
	}
}

func TestResolveDatabaseInfo_InfraEnforced_UnknownName(t *testing.T) {
	// infraConfig is set but the database name is not registered → hard reject.
	defer withInfraConfig(makeTestInfraConfig())()

	_, err := resolveDatabaseInfo("unknown-db")
	if err == nil {
		t.Fatal("resolveDatabaseInfo() error = nil, want error for unregistered name with infra config set")
	}
	if !strings.Contains(err.Error(), "not registered in infrastructure config") {
		t.Errorf("resolveDatabaseInfo() error = %q, want 'not registered in infrastructure config'", err.Error())
	}
	if !strings.Contains(err.Error(), "prod-db") {
		t.Errorf("resolveDatabaseInfo() error = %q, want known database 'prod-db' listed", err.Error())
	}
}

func TestResolveDatabaseInfo_InfraEnforced_RegisteredConnString(t *testing.T) {
	// infraConfig is set and the connection string is registered → succeed with tags.
	defer withInfraConfig(makeTestInfraConfig())()

	info, err := resolveDatabaseInfo("host=prod.example.com dbname=mydb user=postgres")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil for registered conn string", err)
	}
	if info.Name != "prod-db" {
		t.Errorf("resolveDatabaseInfo() Name = %q, want 'prod-db'", info.Name)
	}
	if len(info.Tags) == 0 || info.Tags[0] != "production" {
		t.Errorf("resolveDatabaseInfo() Tags = %v, want ['production']", info.Tags)
	}
}

func TestResolveDatabaseInfo_InfraPermissive_UnknownConnString(t *testing.T) {
	// infraConfig is nil (dev mode) → unregistered conn string is allowed with no tags.
	defer withInfraConfig(nil)()

	info, err := resolveDatabaseInfo("host=localhost dbname=devdb user=dev")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil in dev mode (no infra config)", err)
	}
	if info.Tags != nil {
		t.Errorf("resolveDatabaseInfo() Tags = %v, want nil in dev mode", info.Tags)
	}
}

func TestResolveDatabaseInfo_PasswordEnv_ByName(t *testing.T) {
	// password_env is set; env var present → resolved conn string includes password.
	t.Setenv("TEST_DB_PW", "secret123")
	defer withInfraConfig(&infra.Config{
		DBServers: map[string]infra.DBServer{
			"secured-db": {
				Name:             "secured-db",
				ConnectionString: "host=db.example.com dbname=app user=postgres",
				PasswordEnv:      "TEST_DB_PW",
				Tags:             []string{"development"},
			},
		},
	})()

	info, err := resolveDatabaseInfo("secured-db")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil", err)
	}
	if info.ConnectionStr != "host=db.example.com dbname=app user=postgres password=secret123" {
		t.Errorf("resolveDatabaseInfo() ConnectionStr = %q, want password appended", info.ConnectionStr)
	}
}

func TestResolveDatabaseInfo_ContainerNameAlias(t *testing.T) {
	// "test-pg" is only the Docker container_name nested inside the "test-db"
	// entry, not a top-level key — before this fix, resolveDatabaseInfo hard-
	// rejected this input even though the infra config explicitly records the
	// alias, relying on the model to silently substitute the canonical key
	// from prompt context instead of resolving deterministically here.
	defer withInfraConfig(&infra.Config{
		DBServers: map[string]infra.DBServer{
			"test-db": {
				Name:             "Test DB",
				ConnectionString: "host=localhost port=35432 dbname=postgres",
				ContainerName:    "test-pg",
				Tags:             []string{"development", "chaos"},
			},
		},
	})()

	info, err := resolveDatabaseInfo("test-pg")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil", err)
	}
	if info.Name != "test-db" {
		t.Errorf("resolveDatabaseInfo() Name = %q, want test-db (the canonical key, not the container alias)", info.Name)
	}
	if info.ConnectionStr != "host=localhost port=35432 dbname=postgres" {
		t.Errorf("resolveDatabaseInfo() ConnectionStr = %q, want the test-db entry's connection string", info.ConnectionStr)
	}
	if len(info.Tags) != 2 || info.Tags[0] != "development" || info.Tags[1] != "chaos" {
		t.Errorf("resolveDatabaseInfo() Tags = %v, want [development chaos]", info.Tags)
	}
}

func TestResolveDatabaseInfo_PasswordEnv_Missing(t *testing.T) {
	// password_env is set but env var absent → base connection string returned without error.
	t.Setenv("TEST_DB_PW_MISSING", "")
	defer withInfraConfig(&infra.Config{
		DBServers: map[string]infra.DBServer{
			"secured-db": {
				Name:             "secured-db",
				ConnectionString: "host=db.example.com dbname=app user=postgres",
				PasswordEnv:      "TEST_DB_PW_MISSING",
				Tags:             []string{"development"},
			},
		},
	})()

	info, err := resolveDatabaseInfo("secured-db")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil", err)
	}
	if info.ConnectionStr != "host=db.example.com dbname=app user=postgres" {
		t.Errorf("resolveDatabaseInfo() ConnectionStr = %q, want base string when env var absent", info.ConnectionStr)
	}
}

func withEphemeralDBs(entries map[string]infra.DBServer) func() {
	ephemeralDBsMu.Lock()
	old := ephemeralDBs
	ephemeralDBs = entries
	ephemeralDBsMu.Unlock()
	return func() {
		ephemeralDBsMu.Lock()
		ephemeralDBs = old
		ephemeralDBsMu.Unlock()
	}
}

func TestResolveDatabaseInfo_EphemeralFallback_ConnString(t *testing.T) {
	// infraConfig is set but the connection string isn't there; it IS in ephemeralDBs.
	defer withInfraConfig(makeTestInfraConfig())()
	defer withEphemeralDBs(map[string]infra.DBServer{
		"faulttest-auto-61195": {
			Name:             "Auto-DB faulttest instance",
			ConnectionString: "host=127.0.0.1 port=61195 dbname=faulttest user=postgres password=faulttest sslmode=disable",
			Tags:             []string{"chaos", "test"},
		},
	})()

	info, err := resolveDatabaseInfo("host=127.0.0.1 port=61195 dbname=faulttest user=postgres password=faulttest sslmode=disable")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil for ephemeral DB", err)
	}
	if info.Name != "faulttest-auto-61195" {
		t.Errorf("Name = %q, want faulttest-auto-61195", info.Name)
	}
	if len(info.Tags) == 0 || info.Tags[0] != "chaos" {
		t.Errorf("Tags = %v, want [chaos test]", info.Tags)
	}
	if !info.IsFromInfraConfig {
		t.Error("IsFromInfraConfig = false, want true for ephemeral entry")
	}
}

func TestResolveDatabaseInfo_EphemeralFallback_Name(t *testing.T) {
	// infraConfig is set but the name isn't there; it IS in ephemeralDBs.
	defer withInfraConfig(makeTestInfraConfig())()
	defer withEphemeralDBs(map[string]infra.DBServer{
		"faulttest-auto-61195": {
			Name:             "Auto-DB faulttest instance",
			ConnectionString: "host=127.0.0.1 port=61195 dbname=faulttest user=postgres",
			Tags:             []string{"chaos", "test"},
		},
	})()

	info, err := resolveDatabaseInfo("faulttest-auto-61195")
	if err != nil {
		t.Fatalf("resolveDatabaseInfo() error = %v, want nil for ephemeral DB by name", err)
	}
	if info.ConnectionStr != "host=127.0.0.1 port=61195 dbname=faulttest user=postgres" {
		t.Errorf("ConnectionStr = %q", info.ConnectionStr)
	}
}

func TestResolveDatabaseInfo_EphemeralFallback_NotInEphemeral(t *testing.T) {
	// infraConfig is set, ephemeralDBs is populated but doesn't have this entry → still reject.
	defer withInfraConfig(makeTestInfraConfig())()
	defer withEphemeralDBs(map[string]infra.DBServer{
		"faulttest-auto-61195": {ConnectionString: "host=127.0.0.1 port=61195 dbname=faulttest user=postgres"},
	})()

	_, err := resolveDatabaseInfo("host=unknown.example.com dbname=other user=postgres")
	if err == nil {
		t.Fatal("want error for DB not in infra config or ephemeral registry")
	}
	if !strings.Contains(err.Error(), "not registered in infrastructure config") {
		t.Errorf("error = %q, want 'not registered in infrastructure config'", err.Error())
	}
}

func TestHandleRegisterDB_Valid(t *testing.T) {
	defer withEphemeralDBs(map[string]infra.DBServer{})()

	body := `{"server_id":"faulttest-auto-61195","name":"Auto-DB","connection_string":"host=127.0.0.1 port=61195 dbname=faulttest user=postgres","tags":["chaos","test"]}`
	req := httptest.NewRequest(http.MethodPost, "/admin/register-db", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleRegisterDB(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.String())
	}
	ephemeralDBsMu.RLock()
	db, ok := ephemeralDBs["faulttest-auto-61195"]
	ephemeralDBsMu.RUnlock()
	if !ok {
		t.Fatal("faulttest-auto-61195 not in ephemeralDBs after registration")
	}
	if db.ConnectionString != "host=127.0.0.1 port=61195 dbname=faulttest user=postgres" {
		t.Errorf("ConnectionString = %q", db.ConnectionString)
	}
}

func TestHandleRegisterDB_MissingFields(t *testing.T) {
	for _, body := range []string{
		`{"name":"no server_id","connection_string":"host=localhost"}`,
		`{"server_id":"no-conn"}`,
		`not json`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/admin/register-db", strings.NewReader(body))
		rec := httptest.NewRecorder()
		handleRegisterDB(rec, req)
		if rec.Code == http.StatusOK {
			t.Errorf("body %q: want non-200, got 200", body)
		}
	}
}

func TestCheckConnectionTool_InfraEnforced_Rejected(t *testing.T) {
	// infraConfig is set but connection string is not registered → tool returns ERROR.
	defer withInfraConfig(makeTestInfraConfig())()
	defer withMockRunner("", nil)() // should not be reached

	ctx := newTestContext()
	result, err := checkConnectionTool(ctx, CheckConnectionArgs{
		ConnectionString: "host=unknown.example.com dbname=other user=postgres",
	})
	if err != nil {
		t.Fatalf("checkConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("checkConnectionTool() output = %q, want ERROR for unregistered database", result.Output)
	}
	if !strings.Contains(result.Output, "not registered in infrastructure config") {
		t.Errorf("checkConnectionTool() output = %q, want infra rejection message", result.Output)
	}
}

// =============================================================================
// Session plan forwarding to approval context
// =============================================================================

// multiMockRunner returns successive outputs for each call to Run.
// Useful when a tool makes multiple psql calls (e.g. inspectConnection
// followed by the action query).
type multiMockRunner struct {
	outputs []string
	call    int
}

func (m *multiMockRunner) Run(_ context.Context, _ string, _ []string, _ []string) (string, error) {
	i := m.call
	if i >= len(m.outputs) {
		i = len(m.outputs) - 1
	}
	m.call++
	return m.outputs[i], nil
}

// withMultiRunner temporarily replaces cmdRunner with a multiMockRunner that
// cycles through the given outputs. Returns a cleanup func.
func withMultiRunner(outputs ...string) func() {
	r := &multiMockRunner{outputs: outputs}
	old := cmdRunner
	cmdRunner = r
	return func() { cmdRunner = old }
}

// mockApprovalServerForTools starts a minimal approval API mock.
// It captures POST /v1/approvals bodies and records them; list queries return an
// empty list (no pre-existing approvals). The POST handler returns a pending
// response — callers receive ApprovalPendingError and must retry.
//
// To test the full success path (simulating a pre-approved cross-turn retry), use
// mockApprovalServerForToolsPreApproved instead.
func mockApprovalServerForTools(t *testing.T) (string, <-chan audit.ApprovalCreateRequest) {
	t.Helper()
	ch := make(chan audit.ApprovalCreateRequest, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/approvals":
			var req audit.ApprovalCreateRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			ch <- req
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(audit.ApprovalCreateResponse{
				ApprovalID: "tool-approval-1",
				Status:     "pending",
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/approvals":
			// List query — return empty (no existing approvals).
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode([]audit.StoredApproval{})
		default:
			http.Error(w, "unexpected: "+r.URL.Path, http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL, ch
}

const requireApprovalPolicy = `
version: "1"
policies:
  - name: require-approval-policy
    resources:
      - type: database
    rules:
      - action: read
        effect: allow
      - action: write
        effect: require_approval
      - action: destructive
        effect: require_approval
`

// newToolTestEnforcer creates a PolicyEnforcer that requires approval for
// write and destructive database actions, pointing at the given approval server.
func newToolTestEnforcer(t *testing.T, approvalURL string) *agentutil.PolicyEnforcer {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "policy-*.yaml")
	if err != nil {
		t.Fatalf("create temp policy file: %v", err)
	}
	if _, err := f.WriteString(requireApprovalPolicy); err != nil {
		t.Fatalf("write temp policy file: %v", err)
	}
	_ = f.Close()

	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    f.Name(),
		DefaultPolicy: "deny",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{
		Engine:         engine,
		ApprovalClient: audit.NewApprovalClient(approvalURL),
	})
}

// sessionInfoMockOutput is a realistic psql expanded-format response that
// inspectConnection can parse via parseConnectionPlan.
const sessionInfoMockOutput = `-[ RECORD 1 ]---+------------------------------
usename         | app_user
datname         | appdb
client_addr     | 10.0.0.5
state           | active
state_duration_secs | 300
has_open_tx     | f
open_tx_secs    | 0
has_writes      | f
total_locks     | 0
row_locks       | 0
locked_tables   |
current_query   | SELECT * FROM orders LIMIT 10`

func TestCancelQueryTool_SessionPlanSentToPolicy(t *testing.T) {
	// On first call requestApproval creates the request and returns immediately with
	// ApprovalPendingError (embedded in result.Output — tools never return Go errors).
	// We verify that the create request carries the session plan.
	appURL, captured := mockApprovalServerForTools(t)
	defer withPolicyEnforcer(newToolTestEnforcer(t, appURL))()

	defer withMultiRunner(sessionInfoMockOutput, "")() // cancel output never reached (pending)

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "approval required") {
		t.Fatalf("cancelQueryTool(): expected output to contain 'approval required', got: %s", result.Output)
	}

	// The approval create request must carry the session plan.
	select {
	case req := <-captured:
		if req.Context == nil {
			t.Fatal("approval request_context is nil; cancelQueryTool must pass session plan to policy check")
		}
		si, ok := req.Context["session_info"]
		if !ok {
			t.Fatalf("approval request_context missing 'session_info'; got: %v", req.Context)
		}
		sessionPlan := fmt.Sprintf("%v", si)
		for _, want := range []string{"5678", "app_user", "active"} {
			if !strings.Contains(sessionPlan, want) {
				t.Errorf("session_info missing %q; got: %s", want, sessionPlan)
			}
		}
	default:
		t.Fatal("no approval request captured; policy enforcer was not called or did not require approval")
	}
}

func TestTerminateConnectionTool_SessionPlanSentToPolicy(t *testing.T) {
	// On first call requestApproval creates the request and returns immediately with
	// ApprovalPendingError (embedded in result.Output — tools never return Go errors).
	// We verify that the create request carries the session plan.
	appURL, captured := mockApprovalServerForTools(t)
	defer withPolicyEnforcer(newToolTestEnforcer(t, appURL))()

	defer withMultiRunner(sessionInfoMockOutput, "")() // terminate output never reached (pending)

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              7890,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "approval required") {
		t.Fatalf("terminateConnectionTool(): expected output to contain 'approval required', got: %s", result.Output)
	}

	// The approval create request must carry the session plan.
	select {
	case req := <-captured:
		if req.Context == nil {
			t.Fatal("approval request_context is nil; terminateConnectionTool must pass session plan to policy check")
		}
		si, ok := req.Context["session_info"]
		if !ok {
			t.Fatalf("approval request_context missing 'session_info'; got: %v", req.Context)
		}
		sessionPlan := fmt.Sprintf("%v", si)
		// PID comes from the args (7890), user/state come from inspectConnection mock output.
		for _, want := range []string{"7890", "app_user", "active"} {
			if !strings.Contains(sessionPlan, want) {
				t.Errorf("session_info missing %q; got: %s", want, sessionPlan)
			}
		}
	default:
		t.Fatal("no approval request captured; policy enforcer was not called or did not require approval")
	}
}

// =============================================================================
// estimateRowsAffected
// =============================================================================

func TestEstimateRowsAffected(t *testing.T) {
	// Minimal EXPLAIN (FORMAT JSON) output that parseRowsAffected parses.
	explainJSON := `[{"Plan": {"Node Type": "Seq Scan", "Plan Rows": 5000}}]`

	tests := []struct {
		name        string
		query       string
		mockOut     string
		mockErr     error
		wantRows    int
		wantOk      bool
		callsRunner bool
	}{
		{
			name:        "SELECT is skipped without calling runner",
			query:       "SELECT * FROM orders",
			wantRows:    0,
			wantOk:      false,
			callsRunner: false,
		},
		{
			name:        "DELETE returns planner estimate",
			query:       "DELETE FROM orders WHERE status = 'cancelled'",
			mockOut:     explainJSON,
			wantRows:    5000,
			wantOk:      true,
			callsRunner: true,
		},
		{
			name:        "UPDATE returns planner estimate",
			query:       "UPDATE orders SET shipped = true WHERE id = 42",
			mockOut:     explainJSON,
			wantRows:    5000,
			wantOk:      true,
			callsRunner: true,
		},
		{
			name:        "psql error silently skipped",
			query:       "DELETE FROM orders",
			mockErr:     errors.New("exit status 1"),
			wantRows:    0,
			wantOk:      false,
			callsRunner: true,
		},
		{
			name:        "malformed JSON silently skipped",
			query:       "DELETE FROM orders",
			mockOut:     "not valid json at all",
			wantRows:    0,
			wantOk:      false,
			callsRunner: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.callsRunner {
				defer withMockRunner(tt.mockOut, tt.mockErr)()
			}
			gotRows, gotOk := estimateRowsAffected(ctx, "", tt.query)
			if gotOk != tt.wantOk {
				t.Errorf("estimateRowsAffected() ok = %v, want %v", gotOk, tt.wantOk)
			}
			if gotRows != tt.wantRows {
				t.Errorf("estimateRowsAffected() rows = %d, want %d", gotRows, tt.wantRows)
			}
		})
	}
}

// =============================================================================
// runPsqlAs — pre-execution EXPLAIN blast-radius check
// =============================================================================

func TestRunPsqlAs_PreExecBlastRadiusDenied(t *testing.T) {
	// Policy allows destructive ops with max_rows_affected: 1000.
	// EXPLAIN estimates 50 000 rows — exceeds the limit.
	// runPsqlAs must be denied before the actual DML executes.
	defer withPolicyEnforcer(newBlastRadiusDBEnforcer(t, 1000))()

	explainJSON := `[{"Plan": {"Plan Rows": 50000}}]`
	// call #1 = EXPLAIN; call #2 = real DML (must never be reached).
	defer withMockRunnerSequence(
		psqlResponse{out: explainJSON, err: nil},
		psqlResponse{out: "DELETE 50000\n", err: nil},
	)()

	ctx := context.Background()
	_, err := runPsqlAs(ctx, "", "DELETE FROM orders WHERE status = 'old'",
		"delete_old_orders", policy.ActionDestructive, "")
	if err == nil {
		t.Fatal("runPsqlAs() error = nil, want blast radius denial")
	}
	if !strings.Contains(err.Error(), "blast radius check") {
		t.Errorf("runPsqlAs() error = %q, want 'blast radius check'", err.Error())
	}
	if !strings.Contains(err.Error(), "50000") {
		t.Errorf("runPsqlAs() error = %q, want estimated row count 50000", err.Error())
	}
}

// =============================================================================
// xact-age guardrail helpers and tests
// =============================================================================

// testInspectOutputWithWriteTx is a fully-parsed pg_stat_activity record for a
// session that has been running a write transaction for 2 hours (7200 s).
// Used as the inspectConnection mock in xact-age guardrail tests.
const testInspectOutputWithWriteTx = `-[ RECORD 1 ]---+------------------------------
pid                  | 5678
usename              | slow_client
datname              | appdb
client_addr          | 10.0.0.1
state                | idle in transaction
state_duration_secs  | 7200
has_open_tx          | t
open_tx_secs         | 7200
has_writes           | t
total_locks          | 1
row_locks            | 0
locked_tables        | orders
current_query        | UPDATE orders SET x = 1`

// newXactAgeEnforcer returns a PolicyEnforcer that enforces max_xact_age_secs
// for the given action class ("destructive" or "write").
func newXactAgeEnforcer(t *testing.T, maxSecs int, action string) *agentutil.PolicyEnforcer {
	t.Helper()
	yamlContent := fmt.Sprintf(`
version: "1"
policies:
  - name: xact-age-limit
    resources:
      - type: database
    rules:
      - action: %s
        effect: allow
        conditions:
          max_xact_age_secs: %d
`, action, maxSecs)
	path := writeTempDBPolicyFile(t, yamlContent)
	engine, err := agentutil.InitPolicyEngine(agentutil.Config{
		PolicyEnabled: true,
		PolicyFile:    path,
		DefaultPolicy: "allow",
	})
	if err != nil {
		t.Fatalf("InitPolicyEngine: %v", err)
	}
	return agentutil.NewPolicyEnforcerWithConfig(agentutil.PolicyEnforcerConfig{Engine: engine})
}

func TestTerminateConnectionTool_XactAgeGuardrail(t *testing.T) {
	// Session has a 2-hour write transaction. Policy blocks termination when
	// the open transaction is older than 30 min (1800 s). The tool must return
	// an error before pg_terminate_backend is ever executed.
	defer withPolicyEnforcer(newXactAgeEnforcer(t, 1800, "destructive"))()
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutputWithWriteTx, err: nil},
		// pg_terminate_backend must NOT be reached:
		psqlResponse{out: "-[ RECORD 1 ]---+-----\nterminated | t\npid | 5678\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateConnectionTool() output = %q, want ERROR for xact-age denial", result.Output)
	}
	if !strings.Contains(result.Output, "rollback") {
		t.Errorf("terminateConnectionTool() output = %q, want rollback warning in denial message", result.Output)
	}
}

func TestCancelQueryTool_XactAgeGuardrail(t *testing.T) {
	// Session has a 2-hour write transaction. Policy blocks cancellation when
	// the open transaction is older than 30 min (1800 s). The tool must return
	// an error before pg_cancel_backend is ever executed.
	defer withPolicyEnforcer(newXactAgeEnforcer(t, 1800, "write"))()
	defer withMockRunnerSequence(
		psqlResponse{out: testInspectOutputWithWriteTx, err: nil},
		// pg_cancel_backend must NOT be reached:
		psqlResponse{out: "-[ RECORD 1 ]---+-----\ncancelled | t\npid | 5678\n", err: nil},
	)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("cancelQueryTool() output = %q, want ERROR for xact-age denial", result.Output)
	}
	if !strings.Contains(result.Output, "rollback") {
		t.Errorf("cancelQueryTool() output = %q, want rollback warning in denial message", result.Output)
	}
}

// =============================================================================
// Tool-name-based policy enforcement tests
// These verify that match.tool and match.tool_pattern policies are enforced
// through the full chain: tool → runPsqlAs → WithToolName → CheckDatabase.
// =============================================================================

func TestTerminateConnectionTool_ToolNamePolicyDenied(t *testing.T) {
	// A policy with match.tool: terminate_connection should block that specific
	// tool even though other destructive tools are allowed.
	defer withPolicyEnforcer(newDenyToolEnforcer(t, "terminate_connection"))()
	defer withMockRunner("", nil)() // must not be reached

	ctx := newTestContext()
	result, err := terminateConnectionTool(ctx, TerminateConnectionArgs{
		ConnectionString: "host=localhost",
		PID:              5678,
	})
	if err != nil {
		t.Fatalf("terminateConnectionTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateConnectionTool() output = %q, want ERROR on tool-name policy denial", result.Output)
	}
	if !strings.Contains(result.Output, "policy denied") {
		t.Errorf("terminateConnectionTool() output = %q, want 'policy denied'", result.Output)
	}
}

func TestCancelQueryTool_ToolNamePolicyAllows_WhenOtherToolDenied(t *testing.T) {
	// A policy that only denies terminate_connection should NOT block cancel_query,
	// even though both are mutation operations.
	defer withPolicyEnforcer(newDenyToolEnforcer(t, "terminate_connection"))()

	mockOutput := `-[ RECORD 1 ]---+-----
cancelled       | t
pid             | 123
usename         | app
datname         | testdb
state           | active
query_preview   | SELECT 1
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := cancelQueryTool(ctx, CancelQueryArgs{
		ConnectionString: "host=localhost",
		PID:              123,
	})
	if err != nil {
		t.Fatalf("cancelQueryTool() unexpected Go error: %v", err)
	}
	if strings.Contains(result.Output, "ERROR") {
		t.Errorf("cancelQueryTool() output = %q, should NOT be denied when only terminate_connection is blocked", result.Output)
	}
}

func TestTerminateIdleConnectionsTool_ToolPatternPolicyDenied(t *testing.T) {
	// A policy with match.tool_pattern: "terminate_*" should block both
	// terminate_connection and terminate_idle_connections.
	defer withPolicyEnforcer(newDenyToolPatternEnforcer(t, "terminate_*"))()
	defer withMockRunner("", nil)() // must not be reached

	ctx := newTestContext()
	result, err := terminateIdleConnectionsTool(ctx, TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost",
		IdleMinutes:      10,
		DryRun:           false,
	})
	if err != nil {
		t.Fatalf("terminateIdleConnectionsTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want ERROR on tool-pattern policy denial", result.Output)
	}
	if !strings.Contains(result.Output, "policy denied") {
		t.Errorf("terminateIdleConnectionsTool() output = %q, want 'policy denied'", result.Output)
	}
}

// =============================================================================
// get_pg_settings
// =============================================================================

func TestGetPgSettingsTool_NonDefaultSettings(t *testing.T) {
	mockOutput := `  category  |         name          | setting | unit | default_value | source | short_desc
------------+-----------------------+---------+------+---------------+--------+------------------------------
 Autovacuum | autovacuum_max_workers| 5       |      | 3             | file   | Sets the maximum number of...`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getPgSettingsTool(ctx, GetPgSettingsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getPgSettingsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "autovacuum_max_workers") {
		t.Errorf("getPgSettingsTool() output = %q, want autovacuum_max_workers", result.Output)
	}
}

func TestGetPgSettingsTool_AllDefaultsReturnsMessage(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getPgSettingsTool(ctx, GetPgSettingsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getPgSettingsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "default values") {
		t.Errorf("getPgSettingsTool() output = %q, want default values message", result.Output)
	}
}

func TestGetPgSettingsTool_CategoryFilter(t *testing.T) {
	mockOutput := ` category   |       name       | setting | unit | default_value | source | short_desc
-------------+------------------+---------+------+---------------+--------+-------
 Autovacuum  | autovacuum       | on      |      | on            | file   | Enables autovacuum.`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getPgSettingsTool(ctx, GetPgSettingsArgs{
		ConnectionString: "host=localhost",
		Category:         "autovacuum",
	})
	if err != nil {
		t.Fatalf("getPgSettingsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "Autovacuum") {
		t.Errorf("getPgSettingsTool() output = %q, want Autovacuum", result.Output)
	}
}

// =============================================================================
// get_extensions
// =============================================================================

func TestGetExtensionsTool_WithExtensions(t *testing.T) {
	mockOutput := `   name    | installed_version | default_version |           comment
-----------+-------------------+-----------------+------------------------------
 pg_stat_statements | 1.10    | 1.10            | track planning and execution statistics`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getExtensionsTool(ctx, GetExtensionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getExtensionsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "pg_stat_statements") {
		t.Errorf("getExtensionsTool() output = %q, want pg_stat_statements", result.Output)
	}
}

func TestGetExtensionsTool_NoExtensions(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getExtensionsTool(ctx, GetExtensionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getExtensionsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "No extensions") {
		t.Errorf("getExtensionsTool() output = %q, want 'No extensions'", result.Output)
	}
}

// =============================================================================
// get_baseline
// =============================================================================

func TestGetBaselineTool_Success(t *testing.T) {
	// Each sub-tool call returns non-empty output. withMockRunner returns the
	// same value for all calls, which is fine — baseline just concatenates sections.
	mockOutput := `-[ RECORD 1 ]---+---
version | PostgreSQL 16.3`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getBaselineTool(ctx, GetBaselineArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBaselineTool() error = %v", err)
	}
	// All four section headers should appear
	for _, section := range []string{"Server Info", "PG Settings", "Extensions", "Disk Usage"} {
		if !strings.Contains(result.Output, section) {
			t.Errorf("getBaselineTool() output missing section %q\noutput: %s", section, result.Output)
		}
	}
}

func TestGetBaselineTool_PartialFailure(t *testing.T) {
	// All calls fail — baseline still returns output; sub-tool errors appear as ERROR text.
	defer withMockRunner("", errors.New("connection refused"))()

	ctx := newTestContext()
	result, err := getBaselineTool(ctx, GetBaselineArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBaselineTool() unexpected Go error: %v", err)
	}
	// At least one ERROR section from a failed sub-tool should appear
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("getBaselineTool() output = %q, want ERROR text from failed sub-tools", result.Output)
	}
}

// =============================================================================
// get_slow_queries
// =============================================================================

func TestGetSlowQueriesTool_WithResults(t *testing.T) {
	mockOutput := ` query                                | calls | total_ms | mean_ms | max_ms | rows
--------------------------------------+-------+----------+---------+--------+------
 SELECT * FROM users WHERE id = $1    |  1250 |  3500.00 |    2.80 |  42.00 | 1250`
	// Pre-check (pg_extension) confirms extension present, then main query runs.
	defer withMockRunnerSequence(
		psqlResponse{out: " 1\n(1 row)", err: nil},
		psqlResponse{out: mockOutput, err: nil},
	)()

	ctx := newTestContext()
	result, err := getSlowQueriesTool(ctx, GetSlowQueriesArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getSlowQueriesTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "total_ms") {
		t.Errorf("getSlowQueriesTool() output = %q, want total_ms", result.Output)
	}
}

func TestGetSlowQueriesTool_ExtensionMissing(t *testing.T) {
	// Pre-check (pg_extension) returns 0 rows → extension absent; main query never called.
	defer withMockRunnerSequence(
		psqlResponse{out: "(0 rows)", err: nil},
	)()

	ctx := newTestContext()
	result, err := getSlowQueriesTool(ctx, GetSlowQueriesArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getSlowQueriesTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "pg_stat_statements extension is not installed") {
		t.Errorf("getSlowQueriesTool() output = %q, want extension-not-installed message", result.Output)
	}
}

func TestGetSlowQueriesTool_NoResults(t *testing.T) {
	// Pre-check succeeds (extension present), main query returns 0 rows.
	defer withMockRunnerSequence(
		psqlResponse{out: " 1\n(1 row)", err: nil},
		psqlResponse{out: "(0 rows)", err: nil},
	)()

	ctx := newTestContext()
	result, err := getSlowQueriesTool(ctx, GetSlowQueriesArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getSlowQueriesTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "No queries recorded") {
		t.Errorf("getSlowQueriesTool() output = %q, want no-queries message", result.Output)
	}
}

// =============================================================================
// get_vacuum_status
// =============================================================================

func TestGetVacuumStatusTool_WithResults(t *testing.T) {
	mockOutput := ` schemaname | table_name | live_rows | dead_rows | dead_ratio | last_autovacuum
------------+------------+-----------+-----------+------------+-------------------
 public     | orders     | 500000    | 50000     | 9.09       | 2026-03-29 10:00`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getVacuumStatusTool(ctx, GetVacuumStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getVacuumStatusTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "dead_ratio") {
		t.Errorf("getVacuumStatusTool() output = %q, want dead_ratio", result.Output)
	}
}

func TestGetVacuumStatusTool_NoResults(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getVacuumStatusTool(ctx, GetVacuumStatusArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getVacuumStatusTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "No tables") {
		t.Errorf("getVacuumStatusTool() output = %q, want 'No tables' message", result.Output)
	}
}

// =============================================================================
// get_disk_usage
// =============================================================================

func TestGetDiskUsageTool_WithResults(t *testing.T) {
	mockOutput := ` db_name | size
---------+-------
 prod    | 5 GB`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getDiskUsageTool(ctx, GetDiskUsageArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getDiskUsageTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "size") {
		t.Errorf("getDiskUsageTool() output = %q, want size", result.Output)
	}
}

// =============================================================================
// get_wait_events
// =============================================================================

func TestGetWaitEventsTool_WithEvents(t *testing.T) {
	mockOutput := ` wait_event_type | wait_event | count
-----------------+------------+-------
 Lock            | relation   |     8
 IO              | DataFileRead|    3`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getWaitEventsTool(ctx, GetWaitEventsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getWaitEventsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "wait_event") {
		t.Errorf("getWaitEventsTool() output = %q, want wait_event", result.Output)
	}
}

func TestGetWaitEventsTool_NoWaits(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getWaitEventsTool(ctx, GetWaitEventsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getWaitEventsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "No sessions currently waiting") {
		t.Errorf("getWaitEventsTool() output = %q, want 'No wait events'", result.Output)
	}
}

// =============================================================================
// get_bgwriter_stats
// =============================================================================

func TestGetBgwriterStatsTool_Success(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]------------------+------------------------------
checkpoints_timed             | 42
checkpoints_req               | 7
checkpoint_write_secs         | 1.23
checkpoint_sync_secs          | 0.04
buffers_checkpoint            | 12500
buffers_clean                 | 890
maxwritten_clean              | 3
buffers_backend               | 410
buffers_backend_fsync         | 0
buffers_alloc                 | 18000
stats_reset                   | 2026-05-13 00:00:00+00
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getBgwriterStatsTool(ctx, GetBgwriterStatsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBgwriterStatsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "maxwritten_clean") {
		t.Errorf("getBgwriterStatsTool() output = %q, want maxwritten_clean", result.Output)
	}
	if !strings.Contains(result.Output, "buffers_backend") {
		t.Errorf("getBgwriterStatsTool() output = %q, want buffers_backend", result.Output)
	}
}

// =============================================================================
// get_blocking_queries
// =============================================================================

func TestGetBlockingQueriesTool_WithBlocks(t *testing.T) {
	mockOutput := `-[ RECORD 1 ]------+-------------------------------
blocked_pid        | 1234
blocked_user       | app
blocking_pid       | 5678
blocking_user      | admin
wait_event_type    | Lock
lock_mode          | ShareLock
relation_name      | users
duration           | 00:00:45.123`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getBlockingQueriesTool(ctx, GetBlockingQueriesArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBlockingQueriesTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "blocked_pid") {
		t.Errorf("getBlockingQueriesTool() output = %q, want blocked_pid", result.Output)
	}
}

func TestGetBlockingQueriesTool_NoBlocking(t *testing.T) {
	defer withMockRunner("(0 rows)", nil)()

	ctx := newTestContext()
	result, err := getBlockingQueriesTool(ctx, GetBlockingQueriesArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getBlockingQueriesTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "No blocking queries") {
		t.Errorf("getBlockingQueriesTool() output = %q, want 'No blocking queries'", result.Output)
	}
}

// =============================================================================
// explain_query
// =============================================================================

func TestExplainQueryTool_SelectQuery(t *testing.T) {
	mockOutput := `Seq Scan on users  (cost=0.00..15.00 rows=500 width=40) (actual time=0.012..0.123 rows=500 loops=1)
Planning Time: 0.1 ms
Execution Time: 0.2 ms`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := explainQueryTool(ctx, ExplainQueryArgs{
		ConnectionString: "host=localhost",
		Query:            "SELECT * FROM users",
	})
	if err != nil {
		t.Fatalf("explainQueryTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "Seq Scan") {
		t.Errorf("explainQueryTool() output = %q, want Seq Scan plan", result.Output)
	}
}

func TestExplainQueryTool_DMLRejectedByDefault(t *testing.T) {
	// DML without allow_dml=true should be rejected without calling psql.
	defer withMockRunner("should not be called", nil)()

	ctx := newTestContext()
	result, err := explainQueryTool(ctx, ExplainQueryArgs{
		ConnectionString: "host=localhost",
		Query:            "UPDATE users SET active = false WHERE last_login < '2020-01-01'",
	})
	if err != nil {
		t.Fatalf("explainQueryTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "allow_dml=true") {
		t.Errorf("explainQueryTool() output = %q, want allow_dml hint", result.Output)
	}
}

func TestExplainQueryTool_DMLAllowedWithFlag(t *testing.T) {
	mockOutput := `Update on users  (cost=0.00..25.00 rows=100 width=40)
Planning Time: 0.3 ms
Execution Time: 0.5 ms`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := explainQueryTool(ctx, ExplainQueryArgs{
		ConnectionString: "host=localhost",
		Query:            "UPDATE users SET active = false WHERE last_login < '2020-01-01'",
		AllowDML:         true,
	})
	if err != nil {
		t.Fatalf("explainQueryTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "Planning Time") {
		t.Errorf("explainQueryTool() output = %q, want plan output", result.Output)
	}
}

func TestExplainQueryTool_EmptyQuery(t *testing.T) {
	ctx := newTestContext()
	result, err := explainQueryTool(ctx, ExplainQueryArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("explainQueryTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "query is required") {
		t.Errorf("explainQueryTool() output = %q, want 'query is required'", result.Output)
	}
}

// capturingRunner is a CommandRunner that records the args from the last Run call.
type capturingRunner struct {
	lastArgs []string
}

func (c *capturingRunner) Run(_ context.Context, _ string, args []string, _ []string) (string, error) {
	c.lastArgs = args
	return `Update on users  (cost=0.00..25.00 rows=1 width=40)
Planning Time: 0.2 ms
Execution Time: 0.3 ms`, nil
}

func TestExplainQueryTool_DMLWrappedInTransaction(t *testing.T) {
	capture := &capturingRunner{}
	old := cmdRunner
	cmdRunner = capture
	defer func() { cmdRunner = old }()

	ctx := newTestContext()
	_, err := explainQueryTool(ctx, ExplainQueryArgs{
		ConnectionString: "host=localhost",
		Query:            "UPDATE users SET active = false WHERE id = 1",
		AllowDML:         true,
	})
	if err != nil {
		t.Fatalf("explainQueryTool() error = %v", err)
	}

	// The -c argument passed to psql must contain BEGIN and ROLLBACK.
	foundBEGIN := false
	foundROLLBACK := false
	for _, arg := range capture.lastArgs {
		if strings.Contains(arg, "BEGIN") {
			foundBEGIN = true
		}
		if strings.Contains(arg, "ROLLBACK") {
			foundROLLBACK = true
		}
	}
	if !foundBEGIN {
		t.Errorf("expected psql args to contain BEGIN; got %v", capture.lastArgs)
	}
	if !foundROLLBACK {
		t.Errorf("expected psql args to contain ROLLBACK; got %v", capture.lastArgs)
	}
}

// =============================================================================
// read_uploaded_file
// =============================================================================

// withMockAuditServer starts an httptest.Server that serves the given body/status
// at GET /v1/uploads/{id}/content, sets auditBaseURL to point at it, and returns
// a cleanup function. The upload_id in the URL is ignored — any ID returns the
// same response (sufficient for unit tests).
func withMockAuditServer(status int, body string) func() {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		w.Write([]byte(body)) //nolint:errcheck
	}))
	old := auditBaseURL
	auditBaseURL = srv.URL
	return func() {
		auditBaseURL = old
		srv.Close()
	}
}

func TestReadUploadedFileTool_Success(t *testing.T) {
	logContent := "2024-01-15 10:00:00 UTC: LOG: connection received\n" +
		"2024-01-15 10:00:01 UTC: FATAL: invalid value for parameter \"max_connections\"\n" +
		"2024-01-15 10:00:02 UTC: LOG: database system is shut down\n"
	defer withMockAuditServer(http.StatusOK, logContent)()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{UploadID: "ul_abc123"})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "Uploaded File") {
		t.Errorf("output = %q, want header", result.Output)
	}
	if !strings.Contains(result.Output, "FATAL") {
		t.Errorf("output = %q, want FATAL line present", result.Output)
	}
}

// TestReadUploadedFileTool_RecordsToolExecution is a regression test for the
// same class of bug as TestGetSavedSnapshotsTool_RecordsToolExecution:
// readUploadedFileImpl also queries auditd directly over HTTP, bypassing the
// shared psql-audited helper, and never called toolAuditor.RecordToolCall.
func TestReadUploadedFileTool_RecordsToolExecution(t *testing.T) {
	defer withMockAuditServer(http.StatusOK, "2024-01-15 10:00:00 UTC: LOG: connection received\n")()

	store, err := audit.NewStore(audit.StoreConfig{
		DBPath: filepath.Join(t.TempDir(), "read_uploaded_file_audit_test.db"),
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "postgres_database_agent", "sess_upload", "trace_upload")
	defer func() { toolAuditor = origAuditor }()

	ctx := newTestContext()
	if _, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{UploadID: "ul_abc123"}); err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{
		ToolName:  "read_uploaded_file",
		EventType: audit.EventTypeToolExecution,
	})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) == 0 {
		t.Fatal("no read_uploaded_file tool_execution audit event found — RecordToolCall was not called")
	}
}

func TestReadUploadedFileTool_WithFilter(t *testing.T) {
	logContent := "2024-01-15 10:00:00 UTC: LOG: connection received\n" +
		"2024-01-15 10:00:01 UTC: FATAL: invalid value for parameter \"max_connections\"\n" +
		"2024-01-15 10:00:02 UTC: LOG: database system is shut down\n"
	defer withMockAuditServer(http.StatusOK, logContent)()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{
		UploadID: "ul_abc123",
		Filter:   "FATAL",
	})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "FATAL") {
		t.Errorf("output = %q, want FATAL line", result.Output)
	}
	if strings.Contains(result.Output, "connection received") {
		t.Errorf("output should not contain non-FATAL lines")
	}
}

func TestReadUploadedFileTool_NotFound(t *testing.T) {
	defer withMockAuditServer(http.StatusNotFound, "upload not found or expired")()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{UploadID: "ul_gone"})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "not found or expired") {
		t.Errorf("output = %q, want not-found message", result.Output)
	}
}

func TestReadUploadedFileTool_NoAuditURL(t *testing.T) {
	old := auditBaseURL
	auditBaseURL = ""
	defer func() { auditBaseURL = old }()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{UploadID: "ul_abc123"})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "HELPDESK_AUDIT_URL") {
		t.Errorf("output = %q, want HELPDESK_AUDIT_URL hint", result.Output)
	}
}

func TestReadUploadedFileTool_EmptyUploadID(t *testing.T) {
	defer withMockAuditServer(http.StatusOK, "irrelevant")()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "upload_id is required") {
		t.Errorf("output = %q, want upload_id required message", result.Output)
	}
}

func TestReadUploadedFileTool_FilterNoMatch(t *testing.T) {
	defer withMockAuditServer(http.StatusOK, "LOG: autovacuum running\n")()

	ctx := newTestContext()
	result, err := readUploadedFileTool(ctx, ReadUploadedFileArgs{
		UploadID: "ul_abc123",
		Filter:   "PANIC",
	})
	if err != nil {
		t.Fatalf("readUploadedFileTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "no lines matched") {
		t.Errorf("output = %q, want no-match message", result.Output)
	}
}

// =============================================================================
// read_pg_log
// =============================================================================

func TestGetPgLogTool_ReturnsLastNLines(t *testing.T) {
	// Simulate a log file with 200 lines; mock returns them as raw text
	// (as runPsqlTuples would with -t -A flags).
	var sb strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&sb, "2024-01-15 10:%02d:00 UTC [1234]: LOG: line %d\n", i%60, i)
	}
	defer withMockRunner(sb.String(), nil)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{
		ConnectionString: "host=localhost",
		Lines:            50,
	})
	if err != nil {
		t.Fatalf("getPgLogTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "last 50 lines") {
		t.Errorf("getPgLogTool() output = %q, want '50 lines' in header", result.Output)
	}
	// Should contain the last line but not early lines.
	if !strings.Contains(result.Output, "line 200") {
		t.Errorf("getPgLogTool() output does not contain last log line")
	}
	if strings.Contains(result.Output, "line 1\n") {
		t.Errorf("getPgLogTool() output should not contain early lines when truncated to 50")
	}
}

func TestGetPgLogTool_WithFilter(t *testing.T) {
	mockOutput := `2024-01-15 10:00:00 UTC [1]: LOG: connection received
2024-01-15 10:00:01 UTC [1]: FATAL: invalid value for parameter "max_connections": "unlimited"
2024-01-15 10:00:02 UTC [1]: LOG: database system is shut down
`
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{
		ConnectionString: "host=localhost",
		Filter:           "FATAL",
	})
	if err != nil {
		t.Fatalf("getPgLogTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "FATAL") {
		t.Errorf("getPgLogTool() output = %q, want FATAL line", result.Output)
	}
	if strings.Contains(result.Output, "connection received") {
		t.Errorf("getPgLogTool() output should not contain non-FATAL lines")
	}
	if strings.Contains(result.Output, "shut down") {
		t.Errorf("getPgLogTool() output should not contain non-FATAL lines")
	}
}

func TestGetPgLogTool_FilterCaseInsensitive(t *testing.T) {
	mockOutput := "2024-01-15 10:00:00 UTC: PANIC: could not locate a valid checkpoint record\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{Filter: "panic"})
	if err != nil {
		t.Fatalf("getPgLogTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "PANIC") {
		t.Errorf("getPgLogTool() filter should be case-insensitive; output = %q", result.Output)
	}
}

func TestGetPgLogTool_EmptyLog(t *testing.T) {
	defer withMockRunner("", nil)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{})
	if err != nil {
		t.Fatalf("getPgLogTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "no log content") {
		t.Errorf("getPgLogTool() output = %q, want 'no log content' message", result.Output)
	}
}

func TestGetPgLogTool_FilterNoMatch(t *testing.T) {
	mockOutput := "2024-01-15 10:00:00 UTC: LOG: autovacuum: processing table\n"
	defer withMockRunner(mockOutput, nil)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{Filter: "PANIC"})
	if err != nil {
		t.Fatalf("getPgLogTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "no log lines matched") {
		t.Errorf("getPgLogTool() output = %q, want no-match message", result.Output)
	}
}

func TestGetPgLogTool_ConnectionError(t *testing.T) {
	defer withMockRunner("connection refused", errors.New("exit status 1"))()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getPgLogTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "ERROR") {
		t.Errorf("getPgLogTool() output = %q, want ERROR on connection failure", result.Output)
	}
	if !strings.Contains(result.Output, "read_pg_log") {
		t.Errorf("getPgLogTool() output = %q, want tool name in error", result.Output)
	}
}

func TestGetPgLogTool_PermissionDeniedPgLsLogdir(t *testing.T) {
	// Simulate psql returning the pg_ls_logdir permission error (k8s postgres without superuser).
	pgErr := errors.New("ERROR:  permission denied for function pg_ls_logdir\nexit status 1")
	defer withMockRunner("", pgErr)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{ConnectionString: "host=pg-cluster-minkube"})
	if err != nil {
		t.Fatalf("getPgLogTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "pg_read_server_files") {
		t.Errorf("getPgLogTool() output = %q, want privilege hint", result.Output)
	}
	if !strings.Contains(result.Output, "get_pod_logs") {
		t.Errorf("getPgLogTool() output = %q, want k8s alternative hint", result.Output)
	}
}

func TestGetPgLogTool_LoggingCollectorDisabled(t *testing.T) {
	// Simulate postgres with logging_collector=off — pg_ls_logdir fails with ENOENT.
	pgErr := errors.New(`ERROR:  could not open directory "log": No such file or directory
exit status 1`)
	defer withMockRunner("", pgErr)()

	ctx := newTestContext()
	result, err := getPgLogTool(ctx, GetPgLogArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatalf("getPgLogTool() unexpected Go error: %v", err)
	}
	if !strings.Contains(result.Output, "logging_collector") {
		t.Errorf("getPgLogTool() output = %q, want logging_collector hint", result.Output)
	}
}

func TestRunPsqlTuples_UsesTupleFlags(t *testing.T) {
	capture := &capturingRunner{}
	old := cmdRunner
	cmdRunner = capture
	defer func() { cmdRunner = old }()

	ctx := newTestContext()
	_, _ = runPsqlTuples(ctx, "", "SELECT 1", "test_tool")

	foundT := false
	foundA := false
	for _, arg := range capture.lastArgs {
		if arg == "-t" {
			foundT = true
		}
		if arg == "-A" {
			foundA = true
		}
	}
	if !foundT {
		t.Errorf("runPsqlTuples: expected -t flag in psql args; got %v", capture.lastArgs)
	}
	if !foundA {
		t.Errorf("runPsqlTuples: expected -A flag in psql args; got %v", capture.lastArgs)
	}
	// Must NOT use expanded mode (-x).
	for _, arg := range capture.lastArgs {
		if arg == "-x" {
			t.Errorf("runPsqlTuples: must not use -x (expanded) flag; got %v", capture.lastArgs)
		}
	}
}

// =============================================================================
// get_saved_snapshots
// =============================================================================

// mockToolResultsResponse builds a JSON body in the shape auditd returns for
// GET /v1/tool-results.
func mockToolResultsResponse(results []map[string]any) string {
	body, _ := json.Marshal(map[string]any{
		"results": results,
		"count":   len(results),
	})
	return string(body)
}

func TestGetSavedSnapshots_Success(t *testing.T) {
	body := mockToolResultsResponse([]map[string]any{
		{
			"result_id":   "res_aaa",
			"server_name": "prod-db-1",
			"tool_name":   "get_baseline",
			"tool_args":   "{}",
			"output":      "config_file | /etc/postgresql/14/main/postgresql.conf\ndata_directory | /var/lib/postgresql/14/main\n",
			"recorded_by": "alice@example.com",
			"recorded_at": "2026-03-15T10:23:00Z",
			"success":     true,
		},
	})
	defer withMockAuditServer(http.StatusOK, body)()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{
		ToolName:   "get_baseline",
		ServerName: "prod-db-1",
		Limit:      1,
	})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "prod-db-1") {
		t.Errorf("output missing server name: %s", result.Output)
	}
	if !strings.Contains(result.Output, "config_file") {
		t.Errorf("output missing snapshot content: %s", result.Output)
	}
	if !strings.Contains(result.Output, "alice@example.com") {
		t.Errorf("output missing recorded_by: %s", result.Output)
	}
}

// TestGetSavedSnapshotsTool_RecordsToolExecution is a regression test for a
// real bug found during live 3-hop escalation-chain verification:
// getSavedSnapshotsImpl queries auditd directly over HTTP (bypassing the
// shared psql-audited helper that every other read tool funnels through) and
// never called toolAuditor.RecordToolCall — so a genuinely-executed
// get_saved_snapshots call left no tool_execution audit event, causing
// buildDelegationVerification to flag it as "narrated but unconfirmed" and
// fire a false FABRICATION RISK alert even though nothing was fabricated.
func TestGetSavedSnapshotsTool_RecordsToolExecution(t *testing.T) {
	body := mockToolResultsResponse([]map[string]any{
		{
			"result_id":   "res_aaa",
			"server_name": "prod-db-1",
			"tool_name":   "get_baseline",
			"tool_args":   "{}",
			"output":      "config_file | /etc/postgresql/14/main/postgresql.conf\n",
			"recorded_by": "alice@example.com",
			"recorded_at": "2026-03-15T10:23:00Z",
			"success":     true,
		},
	})
	defer withMockAuditServer(http.StatusOK, body)()

	store, err := audit.NewStore(audit.StoreConfig{
		DBPath: filepath.Join(t.TempDir(), "get_saved_snapshots_audit_test.db"),
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	origAuditor := toolAuditor
	toolAuditor = audit.NewToolAuditor(store, "postgres_database_agent", "sess_snap", "trace_snap")
	defer func() { toolAuditor = origAuditor }()

	ctx := newTestContext()
	if _, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{ToolName: "get_baseline"}); err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}

	events, queryErr := store.Query(context.Background(), audit.QueryOptions{
		ToolName:  "get_saved_snapshots",
		EventType: audit.EventTypeToolExecution,
	})
	if queryErr != nil {
		t.Fatalf("Query: %v", queryErr)
	}
	if len(events) == 0 {
		t.Fatal("no get_saved_snapshots tool_execution audit event found — RecordToolCall was not called")
	}
}

func TestGetSavedSnapshots_MultipleSnapshots(t *testing.T) {
	body := mockToolResultsResponse([]map[string]any{
		{
			"result_id":   "res_bbb",
			"server_name": "prod-db-1",
			"tool_name":   "get_pg_settings",
			"tool_args":   "{}",
			"output":      "work_mem | 64MB\n",
			"recorded_by": "bob@example.com",
			"recorded_at": "2026-03-20T08:00:00Z",
			"success":     true,
		},
		{
			"result_id":   "res_aaa",
			"server_name": "prod-db-1",
			"tool_name":   "get_pg_settings",
			"tool_args":   "{}",
			"output":      "work_mem | 4MB\n",
			"recorded_by": "alice@example.com",
			"recorded_at": "2026-03-10T12:00:00Z",
			"success":     true,
		},
	})
	defer withMockAuditServer(http.StatusOK, body)()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{
		ToolName: "get_pg_settings",
		Limit:    2,
	})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	// Both snapshots should appear so the agent can diff them.
	if !strings.Contains(result.Output, "Snapshot 1") {
		t.Errorf("output missing Snapshot 1: %s", result.Output)
	}
	if !strings.Contains(result.Output, "Snapshot 2") {
		t.Errorf("output missing Snapshot 2: %s", result.Output)
	}
	if !strings.Contains(result.Output, "64MB") || !strings.Contains(result.Output, "4MB") {
		t.Errorf("output missing both work_mem values: %s", result.Output)
	}
}

func TestGetSavedSnapshots_Empty(t *testing.T) {
	defer withMockAuditServer(http.StatusOK, mockToolResultsResponse(nil))()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{
		ToolName:   "get_baseline",
		ServerName: "prod-db-1",
	})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "no saved results") {
		t.Errorf("output = %q, want no-results message", result.Output)
	}
	if !strings.Contains(result.Output, "get_baseline") {
		t.Errorf("output should mention the tool name: %s", result.Output)
	}
}

func TestGetSavedSnapshots_NoAuditURL(t *testing.T) {
	old := auditBaseURL
	auditBaseURL = ""
	defer func() { auditBaseURL = old }()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{ToolName: "get_baseline"})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "HELPDESK_AUDIT_URL") {
		t.Errorf("output = %q, want HELPDESK_AUDIT_URL hint", result.Output)
	}
}

func TestGetSavedSnapshots_NoToolName(t *testing.T) {
	defer withMockAuditServer(http.StatusOK, "irrelevant")()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "tool_name is required") {
		t.Errorf("output = %q, want tool_name required message", result.Output)
	}
}

func TestGetSavedSnapshots_Truncation(t *testing.T) {
	// Build a snapshot whose output exceeds the 32 KB cap.
	largeOutput := strings.Repeat("x", maxSnapshotOutputBytes+1)
	body := mockToolResultsResponse([]map[string]any{
		{
			"result_id":   "res_big",
			"server_name": "prod-db-1",
			"tool_name":   "get_baseline",
			"output":      largeOutput,
			"recorded_by": "alice@example.com",
			"recorded_at": "2026-03-15T10:00:00Z",
			"success":     true,
		},
		{
			"result_id":   "res_big2",
			"server_name": "prod-db-1",
			"tool_name":   "get_baseline",
			"output":      "second snapshot — should not appear",
			"recorded_by": "alice@example.com",
			"recorded_at": "2026-03-14T10:00:00Z",
			"success":     true,
		},
	})
	defer withMockAuditServer(http.StatusOK, body)()

	ctx := newTestContext()
	result, err := getSavedSnapshotsTool(ctx, GetSavedSnapshotsArgs{
		ToolName: "get_baseline",
		Limit:    2,
	})
	if err != nil {
		t.Fatalf("getSavedSnapshotsTool() error = %v", err)
	}
	if !strings.Contains(result.Output, "truncated") {
		preview := result.Output
		if len(preview) > 200 {
			preview = preview[:200]
		}
		t.Errorf("output should contain truncation notice: %s", preview)
	}
	if strings.Contains(result.Output, "second snapshot") {
		t.Errorf("truncated output should not include second snapshot")
	}
}

// psqlQueryArg returns the -c argument of the last psql call capture saw.
func psqlQueryArg(t *testing.T, capture *capturingRunner) string {
	t.Helper()
	for i, a := range capture.lastArgs {
		if a == "-c" && i+1 < len(capture.lastArgs) {
			return capture.lastArgs[i+1]
		}
	}
	t.Fatalf("no -c argument in %v", capture.lastArgs)
	return ""
}

func withCapturingRunner(t *testing.T) *capturingRunner {
	t.Helper()
	capture := &capturingRunner{}
	old := cmdRunner
	cmdRunner = capture
	t.Cleanup(func() { cmdRunner = old })
	return capture
}

// explain_query is a read tool, and EXPLAIN ANALYZE executes the statement:
// it must always run inside a transaction that is rolled back, read-only by
// default (v0.32: it used to run unwrapped, so a statement that writes, such
// as a data-modifying CTE, was committed).
func TestExplainQueryTool_ReadOnlyTransactionRolledBack(t *testing.T) {
	capture := withCapturingRunner(t)
	if _, err := explainQueryTool(newTestContext(), ExplainQueryArgs{ConnectionString: "host=localhost", Query: "SELECT * FROM users;"}); err != nil {
		t.Fatal(err)
	}
	q := psqlQueryArg(t, capture)
	if q != "BEGIN READ ONLY; EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) SELECT * FROM users; ROLLBACK;" {
		t.Errorf("psql -c = %q, want the SELECT (trailing ';' dropped) in a read-only transaction that is rolled back", q)
	}
}

// allow_dml plans a DML statement in a transaction that is rolled back, not
// read-only (the DML has to run for ANALYZE to measure it).
func TestExplainQueryTool_AllowDMLRolledBack(t *testing.T) {
	capture := withCapturingRunner(t)
	if _, err := explainQueryTool(newTestContext(), ExplainQueryArgs{ConnectionString: "host=localhost", Query: "UPDATE users SET active = false WHERE id = 1", AllowDML: true}); err != nil {
		t.Fatal(err)
	}
	q := psqlQueryArg(t, capture)
	if !strings.HasPrefix(q, "BEGIN; EXPLAIN (ANALYZE, BUFFERS, FORMAT TEXT) UPDATE users") || !strings.HasSuffix(q, "; ROLLBACK;") {
		t.Errorf("psql -c = %q, want the DML between BEGIN and ROLLBACK", q)
	}
}

// More than one statement is refused before psql runs: psql -c runs every
// statement in its string, so a second one would run outside the transaction.
func TestExplainQueryTool_MultipleStatementsRefused(t *testing.T) {
	for _, allowDML := range []bool{false, true} {
		capture := withCapturingRunner(t)
		res, err := explainQueryTool(newTestContext(), ExplainQueryArgs{ConnectionString: "host=localhost", Query: "SELECT 1; SELECT 2", AllowDML: allowDML})
		if err != nil {
			t.Fatal(err)
		}
		if capture.lastArgs != nil || !strings.Contains(res.Output, "exactly one SQL statement") {
			t.Errorf("allow_dml=%v: psql called with %v, output %q; want a refusal without running psql", allowDML, capture.lastArgs, res.Output)
		}
	}
}

// Caller text goes into these read tools' SQL only as the body of a quoted
// literal, quotes doubled, so it can't end the literal.
func TestReadTools_QuoteTextArguments(t *testing.T) {
	capture := withCapturingRunner(t)
	if _, err := getConfigParameterTool(newTestContext(), GetConfigParameterArgs{ConnectionString: "host=localhost", ParameterName: "it's"}); err != nil {
		t.Fatal(err)
	}
	if q := psqlQueryArg(t, capture); !strings.Contains(q, "ILIKE '%it''s%'") {
		t.Errorf("get_config_parameter SQL = %q, want the name's quote doubled", q)
	}
	if _, err := getTableStatsTool(newTestContext(), GetTableStatsArgs{ConnectionString: "host=localhost", SchemaName: "o'brien", TableName: "t'1"}); err != nil {
		t.Fatal(err)
	}
	if q := psqlQueryArg(t, capture); !strings.Contains(q, "schemaname = 'o''brien' AND relname = 't''1'") {
		t.Errorf("get_table_stats SQL = %q, want schema and table quotes doubled", q)
	}
}
