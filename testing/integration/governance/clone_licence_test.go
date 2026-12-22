//go:build integration

package governance

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fault that changes what it runs against runs only on a verified clone. The unit tests show the rule with the target and the
// drills faked; this runs the real command-line client against a real Postgres (whose system identifier it reads with psql),
// through the real gateway, to the real auditd's drill records, the one place the whole chain can go wrong. It uses the same
// disposable Postgres server as the audit tests (HELPDESK_TEST_PG_ADMIN_DSN) and never the dev audit database.

// pgTarget is the disposable Postgres server's DSN, or skips the test (fails it when HELPDESK_REQUIRE_INFRA says a skip is a failure).
func pgTarget(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("HELPDESK_TEST_PG_ADMIN_DSN")
	if dsn == "" {
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN is not set and HELPDESK_REQUIRE_INFRA is: this test needs a disposable PostgreSQL")
		}
		t.Skip("HELPDESK_TEST_PG_ADMIN_DSN is not set: no disposable PostgreSQL to act as the clone")
	}
	if strings.Contains(dsn, ":15440") {
		t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN points at the dev audit database (15440), which holds history")
	}
	return dsn
}

func psqlValue(t *testing.T, dsn, sql string) string {
	t.Helper()
	out, err := exec.Command("psql", dsn, "-v", "ON_ERROR_STOP=1", "-Atc", sql).CombinedOutput()
	if err != nil {
		t.Fatalf("psql %q: %v\n%s", sql, err, out)
	}
	return strings.TrimSpace(string(out))
}

// faulttestCLI runs `faulttest <args>` (not under `vault`) with a PATH that finds psql.
func faulttestCLI(t *testing.T, args ...string) (code int, out string) {
	t.Helper()
	cmd := exec.Command(faulttestBin, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("running faulttest %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	return code, b.String()
}

func TestIntegration_CloneLicence_FromTheRealCLIThroughTheRealGatewayAndAuditd(t *testing.T) {
	dsn := pgTarget(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := u.Host // host:port of the "clone"
	live := psqlValue(t, dsn, "SELECT system_identifier FROM pg_control_system()")
	if live == "" {
		t.Fatal("the disposable Postgres returned no system identifier")
	}
	suffix := randHex(t)
	dataTable, rtTable := "licence_data_"+suffix, "licence_runtime_"+suffix
	t.Cleanup(func() {
		psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; DROP TABLE IF EXISTS %s; SELECT 1", dataTable, rtTable))
	})
	exists := func(table string) bool {
		return psqlValue(t, dsn, fmt.Sprintf("SELECT to_regclass('public.%s') IS NOT NULL", table)) == "t"
	}

	// Two custom faults with harmless, visible effects: a table created, and dropped by the teardown.
	catalog := filepath.Join(t.TempDir(), "licence.yaml")
	yaml := fmt.Sprintf(`version: "1"
failures:
  - id: licence-data
    name: "Licence test, data"
    category: database
    impact: data
    severity: high
    description: "creates a table"
    inject: {type: sql, script_inline: "CREATE TABLE %[1]s(x int)"}
    teardown: {type: sql, script_inline: "DROP TABLE IF EXISTS %[1]s"}
    prompt: "n/a"
    evaluation: {expected_tools: [get_table_stats], expected_keywords: {any_of: [x]}, expected_diagnosis: {category: performance}}
    timeout: 60s
  - id: licence-runtime
    name: "Licence test, runtime"
    category: database
    impact: runtime
    severity: high
    description: "creates a table"
    inject: {type: sql, script_inline: "CREATE TABLE %[2]s(x int)"}
    teardown: {type: sql, script_inline: "DROP TABLE IF EXISTS %[2]s"}
    prompt: "n/a"
    evaluation: {expected_tools: [get_table_stats], expected_keywords: {any_of: [x]}, expected_diagnosis: {category: performance}}
    timeout: 60s
`, dataTable, rtTable)
	if err := os.WriteFile(catalog, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	inject := func(id string) (int, string) {
		return faulttestCLI(t, "inject", "--id", id, "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr)
	}
	teardown := func(id string) (int, string) {
		return faulttestCLI(t, "teardown", "--id", id, "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr)
	}
	postDrill := func(drill map[string]any) {
		t.Helper()
		post(t, auditdAddr, "/v1/drills", drill)
	}
	now := time.Now().UTC()
	drill := func(clone, cloneEndpoint, status string, startMin int) map[string]any {
		started := now.Add(time.Duration(startMin) * time.Minute)
		return map[string]any{
			"source_key": "prod-" + suffix, "clone_key": clone,
			"source_system_id": live, "clone_system_id": live,
			"source_endpoint": "prod-" + suffix + ".test:5432", "clone_endpoint": cloneEndpoint,
			"method": "pgbackrest", "status": status, "duration_source": "observed", "duration_seconds": 90,
			"started_at": started.Format(time.RFC3339), "finished_at": started.Add(90 * time.Second).Format(time.RFC3339),
			"recorded_by": "integration-test",
		}
	}

	// 1. No drill on record: a data fault is refused before anything runs, and its teardown is refused too.
	code, out := inject("licence-data")
	if code == 0 || !strings.Contains(out, "refusing to run licence-data (impact data)") || !strings.Contains(out, "no restore drill is on record") {
		t.Fatalf("no drill: exit %d\n%s", code, out)
	}
	if exists(dataTable) {
		t.Fatal("a refused injection created the table anyway")
	}
	if code, out := teardown("licence-data"); code == 0 || !strings.Contains(out, "refusing to run licence-data") {
		t.Errorf("a teardown with no injection and no drill: exit %d\n%s", code, out)
	}

	// 2. A fault that changes nothing durable needs no drill.
	if code, out := inject("licence-runtime"); code != 0 || !exists(rtTable) {
		t.Errorf("a runtime fault was refused: exit %d, table exists = %v\n%s", code, exists(rtTable), out)
	}

	// 3. A drill of a clone ELSEWHERE does not license this target; neither does one that was refused.
	postDrill(drill("clone-elsewhere-"+suffix, "elsewhere.test:5433", "verified", -30))
	postDrill(drill("clone-refused-"+suffix, endpoint, "refused", -20))
	code, out = inject("licence-data")
	if code == 0 || !strings.Contains(out, "none shows "+endpointNorm(endpoint)+" to be a verified clone") ||
		!strings.Contains(out, "a clone at elsewhere.test:5433") || !strings.Contains(out, "not verified (refused)") {
		t.Fatalf("drills that do not license this target: exit %d\n%s", code, out)
	}
	if exists(dataTable) {
		t.Fatal("a refused injection created the table anyway")
	}

	// 4. A verified drill that names this endpoint as the clone, and the live system identifier: licensed.
	postDrill(drill("orders-clone-"+suffix, endpoint, "verified", -10))
	if code, out := inject("licence-data"); code != 0 || !exists(dataTable) {
		t.Fatalf("a verified clone was refused: exit %d, table exists = %v\n%s", code, exists(dataTable), out)
	}
	// ...and a teardown by a separate process, which injected nothing itself, is licensed by the same drill.
	if code, out := teardown("licence-data"); code != 0 || exists(dataTable) {
		t.Errorf("the teardown of a licensed clone: exit %d, table still exists = %v\n%s", code, exists(dataTable), out)
	}
}

// endpointNorm is how the refusal prints a target's endpoint: lower-case, loopback names as "localhost".
func endpointNorm(hostport string) string {
	h := strings.ToLower(hostport)
	for _, lb := range []string{"127.0.0.1:", "[::1]:"} {
		h = strings.Replace(h, lb, "localhost:", 1)
	}
	return h
}
