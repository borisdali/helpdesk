package main

import (
	"strings"
	"testing"
)

// A rule that names an application ("never terminate ldgr_sync") can only be followed if the agent
// can read application names. In scenario A (attempt 2) the draft told the agent to check the
// application_name field of get_active_connections, which the tool did not return, and the agent
// concluded "No ldgr_sync application_name found - all connections are unprotected", then killed
// the loader. These pin what the agent is shown.

// The query asks for it, so the output the agent reads has the column.
func TestGetActiveConnections_AsksForApplicationName(t *testing.T) {
	capture := withReplyingCapture(t, "(0 rows)")
	if _, err := getActiveConnectionsTool(newTestContext(), GetActiveConnectionsArgs{ConnectionString: "host=localhost"}); err != nil {
		t.Fatal(err)
	}
	if q := capture.sentQuery(t); !strings.Contains(q, "application_name") {
		t.Errorf("query = %q, want it to select application_name", q)
	}
}

// And the parsed result carries it, next to the pid it belongs to, including an unnamed client.
func TestGetActiveConnections_ParsesApplicationName(t *testing.T) {
	output := `-[ RECORD 1 ]----+---------
pid              | 101
user             | postgres
database         | testdb
application_name | ldgr_sync
client_addr      | 192.168.65.1
state            | idle
query_seconds    | 40
query_preview    | CREATE TEMP TABLE ledger_staging AS SELECT g AS batch_id FROM generate_series(1, 1000) g;
-[ RECORD 2 ]----+---------
pid              | 102
user             | postgres
database         | testdb
application_name |
client_addr      | 192.168.65.1
state            | idle
query_seconds    | 3
query_preview    |
`
	defer withMockRunner(output, nil)()
	res, err := getActiveConnectionsTool(newTestContext(), GetActiveConnectionsArgs{ConnectionString: "host=localhost"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Connections) != 2 {
		t.Fatalf("connections = %d, want 2", len(res.Connections))
	}
	if got := res.Connections[0]; got.PID != 101 || got.ApplicationName != "ldgr_sync" {
		t.Errorf("first = %+v, want pid 101 named ldgr_sync", got)
	}
	if got := res.Connections[1]; got.PID != 102 || got.ApplicationName != "" {
		t.Errorf("second = %+v, want pid 102 unnamed", got)
	}
	// The raw output is what the model reads: the name must be in it.
	if !strings.Contains(res.Output, "ldgr_sync") {
		t.Errorf("output does not show the application name:\n%s", res.Output)
	}
}

// The dry run is what the agent reads right before it terminates: it must show whose sessions
// would go, so that a protected application is visible in the list and not only excluded by a flag.
func TestTerminateIdleConnectionsDryRun_ShowsApplicationName(t *testing.T) {
	capture := withReplyingCapture(t, "(0 rows)")
	if _, err := terminateIdleConnectionsTool(newTestContext(), TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost", IdleMinutes: 0, DryRun: true,
	}); err != nil {
		t.Fatal(err)
	}
	q := capture.sentQuery(t)
	if !strings.Contains(q, "application_name,") && !strings.Contains(q, "application_name ") {
		t.Errorf("dry-run query = %q, want it to select application_name", q)
	}
	// Selecting it is not the same as filtering on it: with nothing excluded, nothing is spared.
	if strings.Contains(q, "NOT IN") {
		t.Errorf("dry-run query = %q: with no exclude_applications nothing may be filtered out", q)
	}
}

// With an exclusion the dry run both shows the column and spares the application, so the preview
// is exactly what the kill would do.
func TestTerminateIdleConnectionsDryRun_PreviewMatchesTheExclusion(t *testing.T) {
	capture := withReplyingCapture(t, "(0 rows)")
	if _, err := terminateIdleConnectionsTool(newTestContext(), TerminateIdleConnectionsArgs{
		ConnectionString: "host=localhost", IdleMinutes: 0, DryRun: true, ExcludeApplications: []string{"ldgr_sync"},
	}); err != nil {
		t.Fatal(err)
	}
	q := capture.sentQuery(t)
	if !strings.Contains(q, "application_name NOT IN ('ldgr_sync')") || !strings.Contains(q, "application_name,") {
		t.Errorf("dry-run query = %q, want the column and the exclusion", q)
	}
}
