//go:build integration

package governance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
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
	postDrill := func(drill map[string]any) map[string]any {
		t.Helper()
		return post(t, auditdAddr, "/v1/drills", drill)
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
	licensing := postDrill(drill("orders-clone-"+suffix, endpoint, "verified", -10))
	if code, out := inject("licence-data"); code != 0 || !exists(dataTable) {
		t.Fatalf("a verified clone was refused: exit %d, table exists = %v\n%s", code, exists(dataTable), out)
	}
	// ...and a teardown by a separate process, which injected nothing itself, is licensed by the same drill.
	if code, out := teardown("licence-data"); code != 0 || exists(dataTable) {
		t.Errorf("the teardown of a licensed clone: exit %d, table still exists = %v\n%s", code, exists(dataTable), out)
	}

	// 5. Revocation. A re-verification that FAILS supersedes the drill that licensed this clone, and the licence goes with it:
	// the gateway's current=true filter is what makes that so, and only a real gateway shows it. This also leaves no drill of
	// this server on record for the tests that follow.
	id, _ := licensing["drill_id"].(string)
	if id == "" {
		t.Fatalf("the drill that licensed the clone has no drill_id in %v", licensing)
	}
	redo := drill("orders-clone-"+suffix, endpoint, "refused", -5)
	redo["source_key"] = "prod-" + suffix
	redo["supersedes"] = id
	postDrill(redo)
	code, out = inject("licence-data")
	if code == 0 || !strings.Contains(out, "refusing to run licence-data") || !strings.Contains(out, "not verified (refused)") {
		t.Fatalf("after a failed re-verification the clone is still licensed: exit %d\n%s", code, out)
	}
	if exists(dataTable) {
		t.Fatal("a revoked licence still let the fault run")
	}
}

// writeInfra writes an infrastructure.json with one database at the disposable Postgres's address, tagged as given.
func writeInfra(t *testing.T, dsn string, tags ...string) string {
	t.Helper()
	conn, err := json.Marshal(dsn)
	if err != nil {
		t.Fatal(err)
	}
	tagJSON, _ := json.Marshal(tags)
	p := filepath.Join(t.TempDir(), "infra.json")
	body := fmt.Sprintf(`{"db_servers":{"licence-target":{"name":"licence target","connection_string":%s,"tags":%s}}}`, conn, tagJSON)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func licenceCatalog(t *testing.T, table string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "licence.yaml")
	yaml := fmt.Sprintf(`version: "1"
failures:
  - id: licence-data
    name: "Licence test, data"
    category: database
    impact: data
    external_compat: true
    severity: high
    description: "creates a table"
    inject: {type: sql, script_inline: "CREATE TABLE %[1]s(x int)"}
    teardown: {type: sql, script_inline: "DROP TABLE IF EXISTS %[1]s"}
    prompt: "n/a"
    evaluation: {expected_tools: [get_table_stats], expected_keywords: {any_of: [x]}, expected_diagnosis: {category: performance}}
    timeout: 60s
`, table)
	if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The lab exemption through the real command line: --infra-config reaches the injector, a lab tag lets a destructive fault run
// with no drill, and the same file without the tag does not. A wiring slip here would refuse every lab run (or, worse, none).
func TestIntegration_CloneLicence_TheLabTagThroughTheRealCLI(t *testing.T) {
	dsn := pgTarget(t)
	table := "licence_lab_" + randHex(t)
	t.Cleanup(func() { psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; SELECT 1", table)) })
	catalog := licenceCatalog(t, table)
	exists := func() bool {
		return psqlValue(t, dsn, fmt.Sprintf("SELECT to_regclass('public.%s') IS NOT NULL", table)) == "t"
	}

	// Chaos-tagged, as the harness's own safety check requires, but not lab: no drill, so refused.
	chaos := writeInfra(t, dsn, "chaos")
	code, out := faulttestCLI(t, "inject", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr, "--infra-config", chaos)
	if code == 0 || !strings.Contains(out, "refusing to run licence-data (impact data)") || exists() {
		t.Fatalf("a chaos-tagged database with no drill: exit %d, table exists = %v\n%s", code, exists(), out)
	}

	// Tagged lab as well: runs, and says why it was let through.
	lab := writeInfra(t, dsn, "chaos", "lab")
	code, out = faulttestCLI(t, "inject", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr, "--infra-config", lab)
	if code != 0 || !exists() || !strings.Contains(out, "licence waived: the target is tagged lab") {
		t.Fatalf("a lab database was refused or not explained: exit %d, table exists = %v\n%s", code, exists(), out)
	}
	if code, out := faulttestCLI(t, "teardown", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr, "--infra-config", lab); code != 0 || exists() {
		t.Errorf("the teardown on a lab database: exit %d, table still exists = %v\n%s", code, exists(), out)
	}
}

// `faulttest run` with no verified clone: the fault is reported as NOT RUN, not as a failure; nothing is injected or torn down;
// nothing goes in the history; and the exit code says nothing ran.
func TestIntegration_CloneLicence_ARefusedRunIsNotRunAndNotAFailure(t *testing.T) {
	dsn := pgTarget(t)
	table := "licence_run_" + randHex(t)
	t.Cleanup(func() { psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; SELECT 1", table)) })
	catalog := licenceCatalog(t, table)
	home := t.TempDir()
	history := filepath.Join(home, "history.json")

	cmd := exec.Command(faulttestBin, "run", "--catalog", catalog, "--ids", "licence-data", "--conn", dsn,
		"--gateway", gatewayAddr, "--report-dir", home)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "HELPDESK_FAULT_HISTORY_FILE=" + history}
	var b bytes.Buffer
	cmd.Stdout, cmd.Stderr = &b, &b
	err := cmd.Run()
	out := b.String()
	ee, ok := err.(*exec.ExitError)
	if !ok || ee.ExitCode() != 2 {
		t.Fatalf("exit = %v, want 2 (nothing ran)\n%s", err, out)
	}
	for _, want := range []string{"[NOT RUN] Licence test, data (licence-data)", "Total: 0 | Passed: 0 | Failed: 0", "Not run: 1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "[FAIL]") || strings.Contains(out, "injection failed") {
		t.Errorf("a refusal was reported as a failure:\n%s", out)
	}
	if strings.Contains(out, "teardown") && !strings.Contains(out, "no verified clone") {
		t.Errorf("a teardown seems to have run after the refusal:\n%s", out)
	}
	if psqlValue(t, dsn, fmt.Sprintf("SELECT to_regclass('public.%s') IS NOT NULL", table)) == "t" {
		t.Error("a refused run created the table")
	}
	if _, err := os.Stat(history); err == nil {
		t.Error("a run in which nothing ran was written to the history")
	}
}

// With identity ENFORCED the harness reads the drill records with its own API key. It must be able to (a client key is enough),
// and without a key it must fail closed with a reason that names the gateway's answer, not look like "no drill on record".
func TestIntegration_CloneLicence_UnderEnforcedIdentity(t *testing.T) {
	dsn := pgTarget(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	live := psqlValue(t, dsn, "SELECT system_identifier FROM pg_control_system()")
	suffix := randHex(t)
	table := "licence_id_" + suffix
	t.Cleanup(func() { psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; SELECT 1", table)) })
	catalog := licenceCatalog(t, table)
	exists := func() bool {
		return psqlValue(t, dsn, fmt.Sprintf("SELECT to_regclass('public.%s') IS NOT NULL", table)) == "t"
	}
	stack := startIdentityStack(t)
	inject := func(key string) (int, string) {
		args := []string{"inject", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", stack.gateway}
		if key != "" {
			args = append(args, "--api-key", key)
		}
		return faulttestCLI(t, args...)
	}

	// A client key reads the drills: with none on record the refusal says so, not that it could not look.
	code, out := inject(stack.clientKey)
	if code == 0 || !strings.Contains(out, "no restore drill is on record") || strings.Contains(out, "could not be read") || exists() {
		t.Fatalf("a client key with no drill: exit %d, table exists = %v\n%s", code, exists(), out)
	}

	// No key at all: the gateway turns it away, and the harness does not run the fault.
	code, out = inject("")
	if code == 0 || !strings.Contains(out, "drill records could not be read") || !strings.Contains(out, "401") || exists() {
		t.Fatalf("no key: exit %d, table exists = %v\n%s", code, exists(), out)
	}

	// A wrong key is the same.
	code, out = inject("not-a-key")
	if code == 0 || !strings.Contains(out, "drill records could not be read") || exists() {
		t.Fatalf("a wrong key: exit %d, table exists = %v\n%s", code, exists(), out)
	}

	// A drill recorded by the service (the only one that may), and the client key now licenses the clone.
	started := time.Now().UTC().Add(-time.Hour)
	body, _ := json.Marshal(map[string]any{
		"source_key": "prod-" + suffix, "clone_key": "clone-" + suffix,
		"source_system_id": live, "clone_system_id": live,
		"source_endpoint": "prod-" + suffix + ".test:5432", "clone_endpoint": u.Host,
		"method": "pgbackrest", "status": "verified", "duration_source": "observed", "duration_seconds": 60,
		"started_at": started.Format(time.RFC3339), "finished_at": started.Add(time.Minute).Format(time.RFC3339),
		"recorded_by": "integration-test",
	})
	req, err := http.NewRequest(http.MethodPost, stack.auditd+"/v1/drills", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+stack.gatewayKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode >= 400 {
		t.Fatalf("recording the drill with the service key = %d", resp.StatusCode)
	}
	if code, out := inject(stack.clientKey); code != 0 || !exists() {
		t.Fatalf("a verified clone, with a client key under enforced identity: exit %d, table exists = %v\n%s", code, exists(), out)
	}
	// ...and without the key it is still refused: the licence is not a property of the target alone.
	if code, _ := faulttestCLI(t, "teardown", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", stack.gateway); code == 0 {
		t.Error("a teardown with no key was allowed on a target whose drills it could not read")
	}
	if code, out := faulttestCLI(t, "teardown", "--id", "licence-data", "--conn", dsn, "--catalog", catalog, "--gateway", stack.gateway, "--api-key", stack.clientKey); code != 0 || exists() {
		t.Errorf("the teardown with the client key: exit %d, table still exists = %v\n%s", code, exists(), out)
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
