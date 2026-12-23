//go:build integration

package governance

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

// An exercise through the real gateway to the real auditd's tables, and the property the whole record exists for: nothing a
// test run writes is ever read as proof that a target is a clone. Uses the same disposable Postgres as the license test.

func TestIntegration_Exercise_RecordedThroughTheRealGatewayAndNeverALicense(t *testing.T) {
	dsn := pgTarget(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	live := psqlValue(t, dsn, "SELECT system_identifier FROM pg_control_system()")
	suffix := randHex(t)
	table := "exercise_" + suffix
	t.Cleanup(func() { psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; SELECT 1", table)) })
	catalog := licenseCatalog(t, table)

	now := time.Now().UTC()
	exempt := map[string]any{
		"kind": "faulttest", "run_id": "ftr_" + suffix, "fault_id": "exercise-" + suffix, "fault_impact": "data",
		"target_key": "lab-" + suffix, "target_endpoint": u.Host, "target_system_id": live,
		"license": "exempt", "license_exempt_why": "lab-tag", "outcome": "completed",
		"started_at": now.Add(-time.Minute).Format(time.RFC3339), "finished_at": now.Format(time.RFC3339),
	}

	// 1. Recorded through the gateway; read back through it, by id and by filter.
	saved := post(t, gatewayAddr, "/api/v1/exercises", exempt)
	id, _ := saved["exercise_id"].(string)
	if !strings.HasPrefix(id, "exr_") || saved["audit_event_id"] == "" || saved["license"] != "exempt" {
		t.Fatalf("recorded exercise = %v", saved)
	}
	if got := get(t, gatewayAddr, "/api/v1/exercises/"+id); got["fault_id"] != "exercise-"+suffix {
		t.Errorf("GET by id = %v", got)
	}
	list := getList(t, gatewayAddr, "/api/v1/exercises?fault_id=exercise-"+suffix+"&license=exempt")
	if len(list) != 1 || list[0]["exercise_id"] != id {
		t.Errorf("GET by filter = %v", list)
	}

	// 2. The audit service holds the writer to what is on record, end to end: a drill that is not there, a run that is not there.
	badDrill := map[string]any{}
	for k, v := range exempt {
		badDrill[k] = v
	}
	badDrill["run_id"], badDrill["license"], badDrill["license_drill_id"] = "ftr_bad1"+suffix, "drill", "drl_nope0000"
	delete(badDrill, "license_exempt_why")
	if code, body := postStatus(t, gatewayAddr, "/api/v1/exercises", badDrill); code != 400 || !strings.Contains(body, "drill not found") {
		t.Errorf("a license that names no drill: %d %s, want 400 saying so", code, body)
	}
	badHop := map[string]any{}
	for k, v := range exempt {
		badHop[k] = v
	}
	badHop["run_id"] = "ftr_bad2" + suffix
	badHop["hops"] = []map[string]any{{"series_id": "pbs_pgbackrest_pitr_remediate", "run_id": "plr_nope0000", "duration_seconds": 3, "duration_source": "observed"}}
	if code, body := postStatus(t, gatewayAddr, "/api/v1/exercises", badHop); code != 400 || !strings.Contains(body, "is not on record") {
		t.Errorf("a hop that names no run: %d %s, want 400 saying so", code, body)
	}
	if n := len(getList(t, gatewayAddr, "/api/v1/exercises?fault_id=exercise-"+suffix)); n != 1 {
		t.Errorf("%d exercises of this fault, want only the one that was accepted", n)
	}

	// 3. The guard: the exercise names this very endpoint and system identifier, and a destructive fault is still refused for
	// want of a drill. The harness writes exercises; the license reads drills; nothing links them.
	faulttest := func() (int, string) {
		return faulttestCLI(t, "inject", "--id", "license-data", "--conn", dsn, "--catalog", catalog, "--gateway", gatewayAddr)
	}
	code, out := faulttest()
	if code == 0 || !strings.Contains(out, "refusing to run license-data (impact data)") {
		t.Fatalf("an exercise on record licensed a run: exit %d\n%s", code, out)
	}
	if psqlValue(t, dsn, fmt.Sprintf("SELECT to_regclass('public.%s') IS NOT NULL", table)) == "t" {
		t.Fatal("a refused injection created the table anyway")
	}

	// The exercise did not become a drill either.
	for _, d := range getList(t, gatewayAddr, "/api/v1/drills?system_id="+live+"&current=true") {
		if raw, _ := json.Marshal(d); strings.Contains(string(raw), id) {
			t.Errorf("the exercise appears among the drills: %s", raw)
		}
	}
}
