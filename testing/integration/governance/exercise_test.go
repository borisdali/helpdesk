//go:build integration

package governance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/availability"
	"helpdesk/testing/faultlib"
)

// What slice 2 adds, against the real services: the remediation chain of a run is read from the real audit trail, timed by each
// run's own start and finish, and the exercise is recorded through the real gateway, under a real verified drill, and read back.
func TestIntegration_Exercise_AFaulttestRunsChainIsReadFromTheAuditTrailAndRecorded(t *testing.T) {
	dsn := pgTarget(t)
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	live := psqlValue(t, dsn, "SELECT system_identifier FROM pg_control_system()")
	suffix := randHex(t)
	faultID := "exercise-chain-" + suffix
	ctx := context.Background()

	// The runs a faulttest run of a restore fault leaves in the audit trail: the triage that reached the gate, then the restore.
	start := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Second)
	entry := recordRun(t, "pbs_entry_"+suffix, map[string]any{"outcome": "gate_pending",
		"started_at": start.Format(time.RFC3339), "completed_at": start.Add(5 * time.Second).Format(time.RFC3339)})
	restore := recordRun(t, "pbs_pgbackrest_pitr_remediate", map[string]any{"outcome": "resolved", "prior_run_id": entry,
		"started_at": start.Add(10 * time.Second).Format(time.RFC3339), "completed_at": start.Add(47 * time.Second).Format(time.RFC3339)})

	client := faultlib.ExerciseClient{GatewayURL: gatewayAddr, AuditURL: auditdAddr, FinishWait: 2 * time.Second, PollEvery: 100 * time.Millisecond}
	hops := client.ChainHops(ctx, entry)
	if len(hops) != 1 || hops[0].RunID != restore || hops[0].SeriesID != "pbs_pgbackrest_pitr_remediate" || hops[0].DurationSeconds != 37 {
		t.Fatalf("hops read from the audit trail = %+v, want the restore run, 37s", hops)
	}
	// The same chain through the gateway's proxy, which is what a run with no --audit-url reads.
	viaGateway := faultlib.ExerciseClient{GatewayURL: gatewayAddr, FinishWait: 2 * time.Second, PollEvery: 100 * time.Millisecond}.ChainHops(ctx, entry)
	if len(viaGateway) != 1 || viaGateway[0].RunID != restore {
		t.Errorf("hops read through the gateway = %+v", viaGateway)
	}

	// A verified drill of this clone, recorded the way the gateway's service account does, is the license.
	drill := post(t, auditdAddr, "/v1/drills", map[string]any{
		"source_key": "prod-" + suffix, "clone_key": "clone-" + suffix,
		"source_system_id": live, "clone_system_id": live,
		"source_endpoint": "prod-" + suffix + ".test:5432", "clone_endpoint": u.Host,
		"method": "pgbackrest", "status": "verified", "duration_source": "observed", "duration_seconds": 60,
		"started_at": start.Format(time.RFC3339), "finished_at": start.Add(time.Minute).Format(time.RFC3339), "recorded_by": "integration-test",
	})
	drillID, _ := drill["drill_id"].(string)
	if drillID == "" {
		t.Fatalf("no drill id in %v", drill)
	}
	t.Cleanup(func() { // leave no current drill of this server for the tests that follow
		redo := map[string]any{
			"source_key": "prod-" + suffix, "clone_key": "clone-" + suffix, "supersedes": drillID,
			"source_system_id": live, "method": "pgbackrest", "status": "refused", "duration_source": "observed",
			"started_at": start.Add(time.Hour).Format(time.RFC3339), "finished_at": start.Add(time.Hour + time.Minute).Format(time.RFC3339),
		}
		_, _ = postStatus(t, auditdAddr, "/v1/drills", redo)
	})

	fault := faultlib.Failure{ID: faultID, Category: "database", Impact: faultlib.ImpactData}
	rec, ok := faultlib.BuildExercise(fault,
		faultlib.License{DrillID: drillID, SystemID: live, TargetKey: "clone-" + suffix, TargetEndpoint: u.Host},
		true, "ftr_"+suffix, audit.ExerciseCompleted, start, start.Add(2*time.Minute), hops)
	if !ok {
		t.Fatal("nothing to record for a data fault that ran under a drill")
	}
	saved, err := client.Record(ctx, rec)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	got := get(t, gatewayAddr, "/api/v1/exercises/"+saved.ExerciseID)
	raw, _ := json.Marshal(got)
	for _, want := range []string{`"license":"drill"`, `"license_drill_id":"` + drillID + `"`, `"run_id":"` + restore + `"`,
		`"duration_seconds":37`, `"series_id":"pbs_pgbackrest_pitr_remediate"`, `"outcome":"completed"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the stored exercise lacks %s:\n%s", want, raw)
		}
	}

	// The same run is not recorded twice, and the same restore is not a hop of a second exercise.
	if _, err := client.Record(ctx, rec); err == nil || !strings.Contains(err.Error(), "409") {
		t.Errorf("recording the same run again = %v, want a 409", err)
	}
	other := rec
	other.RunID, other.FaultID = "ftr_other"+suffix, faultID+"-b"
	if _, err := client.Record(ctx, other); err == nil || !strings.Contains(err.Error(), "already a hop of exercise "+saved.ExerciseID) {
		t.Errorf("the same restore in a second exercise = %v, want a 409 naming the first", err)
	}
}

// Slice 3 against the real services: exercises recorded through the real gateway are read back by the estimator through the real
// auditd, only with the switch on, only while their drill licenses them, and an exempt exercise is never counted.
func TestIntegration_Exercise_TheEstimateCountsDrillLicensedExercisesOnlyWhileTheirDrillStands(t *testing.T) {
	suffix := randHex(t)
	key, sys := "prod-est-"+suffix, "7"+suffix
	cloneEP := "clone-est-" + suffix + ".test:5433"
	ctx := context.Background()
	now := time.Now().UTC()
	const size = int64(10) << 30

	drill := post(t, auditdAddr, "/v1/drills", map[string]any{
		"source_key": key, "clone_key": "clone-est-" + suffix, "source_system_id": sys, "clone_system_id": sys,
		"source_endpoint": "prod-est-" + suffix + ".test:5432", "clone_endpoint": cloneEP,
		"method": "pgbackrest", "status": "verified", "duration_source": "observed", "duration_seconds": 90, "restore_bytes": size,
		"started_at": now.Add(-2 * time.Hour).Format(time.RFC3339), "finished_at": now.Add(-2*time.Hour + 90*time.Second).Format(time.RFC3339),
		"recorded_by": "integration-test",
	})
	drillID, _ := drill["drill_id"].(string)
	if drillID == "" {
		t.Fatalf("no drill id in %v", drill)
	}

	// Three restore hops of 30, 37 and 41 seconds, each its own recorded run, each in an exercise licensed by the drill.
	for i, took := range []int{30, 37, 41} {
		start := now.Add(-time.Duration(60-i) * time.Minute).Truncate(time.Second)
		run := recordRun(t, "pbs_pgbackrest_pitr_remediate", map[string]any{"outcome": "resolved",
			"started_at": start.Format(time.RFC3339), "completed_at": start.Add(time.Duration(took) * time.Second).Format(time.RFC3339)})
		post(t, gatewayAddr, "/api/v1/exercises", map[string]any{
			"kind": "faulttest", "run_id": fmt.Sprintf("ftr_est%d_%s", i, suffix), "fault_id": "est-fault-" + suffix,
			"target_endpoint": cloneEP, "target_system_id": sys, "license": "drill", "license_drill_id": drillID, "outcome": "completed",
			"started_at": start.Format(time.RFC3339), "finished_at": start.Add(time.Minute).Format(time.RFC3339),
			"hops": []map[string]any{{"series_id": "pbs_pgbackrest_pitr_remediate", "run_id": run, "duration_seconds": took, "duration_source": "observed"}},
		})
	}
	// And one run under an exemption, with a quick restore: it must change nothing.
	start := now.Add(-30 * time.Minute).Truncate(time.Second)
	quick := recordRun(t, "pbs_pgbackrest_pitr_remediate", map[string]any{"outcome": "resolved",
		"started_at": start.Format(time.RFC3339), "completed_at": start.Add(2 * time.Second).Format(time.RFC3339)})
	post(t, gatewayAddr, "/api/v1/exercises", map[string]any{
		"kind": "faulttest", "run_id": "ftr_estexempt_" + suffix, "fault_id": "est-fault-" + suffix, "target_endpoint": "lab.test:5432",
		"license": "exempt", "license_exempt_why": "lab-tag", "outcome": "completed",
		"hops": []map[string]any{{"series_id": "pbs_pgbackrest_pitr_remediate", "run_id": quick, "duration_seconds": 2, "duration_source": "observed"}},
	})

	c := &availability.Client{URL: auditdAddr}
	in := availability.DrillInputs{SystemID: sys, RestoreBytes: size}
	estimate := func() *availability.RecoveryEstimate {
		t.Helper()
		e, err := c.RecoveryEstimate(ctx, key, availability.RestoreSeries, nil, time.Now().UTC(), in)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	// Off by default: the exercises are on record and not in the estimate.
	t.Setenv(availability.UseExercisesEnv, "")
	if e := estimate(); e.Exercises != nil || e.PlanningSource == availability.PlanningFromExercises {
		t.Errorf("exercises are in the estimate with the switch off: %+v (planning from %q)", e.Exercises, e.PlanningSource)
	}

	// On: the three under the drill count, the exempt one does not, and the plan says where it comes from.
	t.Setenv(availability.UseExercisesEnv, "1")
	e := estimate()
	if e.Exercises == nil || e.Exercises.Status != availability.EstimateEstimated || e.Exercises.Samples != 3 || *e.Exercises.MaxSeconds != 41 {
		t.Fatalf("exercises: %+v", e.Exercises)
	}
	if e.PlanningSource != availability.PlanningFromExercises || *e.PlanningSeconds != 41 {
		t.Errorf("the plan is %v from %q, want 41s from exercises (one drill is too few to plan from)", e.PlanningSeconds, e.PlanningSource)
	}
	if e.Samples != 0 || e.Status == availability.EstimateEstimated {
		t.Errorf("exercises leaked into the real restores: %d samples, %q", e.Samples, e.Status)
	}
	if got := len(e.Exercises.ExerciseIDs); got != 3 {
		t.Errorf("%d exercise ids, want the three that count", got)
	}

	// A failed re-verification supersedes the drill, and the exercises it licensed stop counting with it.
	post(t, auditdAddr, "/v1/drills", map[string]any{
		"source_key": key, "clone_key": "clone-est-" + suffix, "supersedes": drillID, "source_system_id": sys,
		"method": "pgbackrest", "status": "refused", "duration_source": "observed",
		"started_at": now.Add(-time.Hour).Format(time.RFC3339), "finished_at": now.Add(-time.Hour + time.Minute).Format(time.RFC3339),
	})
	e = estimate()
	if e.Exercises == nil || e.Exercises.Samples != 0 || e.PlanningSource == availability.PlanningFromExercises {
		t.Errorf("after the license was withdrawn: %+v (planning from %q)", e.Exercises, e.PlanningSource)
	}
}

// seedHarnessExercises records n exercises the way the harness does, from real run chains in the real audit trail: for each, a
// triage run and the restore run that followed it (read back with ChainHops), built with BuildExercise and recorded through the
// gateway under the given drill. It returns the exercise ids.
func seedHarnessExercises(t *testing.T, suffix, drillID, sys, cloneKey, cloneEP string, secs []int) []string {
	t.Helper()
	ctx := context.Background()
	client := faultlib.ExerciseClient{GatewayURL: gatewayAddr, AuditURL: auditdAddr, FinishWait: 2 * time.Second, PollEvery: 100 * time.Millisecond}
	fault := faultlib.Failure{ID: "db-pitr-dropped-table", Category: "database", Impact: faultlib.ImpactData}
	var ids []string
	for i, took := range secs {
		start := time.Now().UTC().Add(-time.Duration(30-i) * time.Minute).Truncate(time.Second)
		entry := recordRun(t, "pbs_entry_"+suffix, map[string]any{"outcome": "gate_pending",
			"started_at": start.Format(time.RFC3339), "completed_at": start.Add(5 * time.Second).Format(time.RFC3339)})
		recordRun(t, "pbs_pgbackrest_pitr_remediate", map[string]any{"outcome": "resolved", "prior_run_id": entry,
			"started_at": start.Add(10 * time.Second).Format(time.RFC3339), "completed_at": start.Add(time.Duration(10+took) * time.Second).Format(time.RFC3339)})
		hops := client.ChainHops(ctx, entry)
		rec, ok := faultlib.BuildExercise(fault, faultlib.License{DrillID: drillID, SystemID: sys, TargetKey: cloneKey, TargetEndpoint: cloneEP},
			true, fmt.Sprintf("ftr_%s_%d", suffix, i), audit.ExerciseCompleted, start, start.Add(time.Minute), hops)
		if !ok {
			t.Fatal("nothing to record for a data fault that ran under a drill")
		}
		saved, err := client.Record(ctx, rec)
		if err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
		ids = append(ids, saved.ExerciseID)
	}
	return ids
}

// The contract between the two halves: what the harness records is what the estimator counts. Nothing here is hand-written JSON,
// so a mismatch between them (a series, an outcome, a duration) would show.
func TestIntegration_Exercise_WhatTheHarnessRecordsIsWhatTheEstimateCounts(t *testing.T) {
	for name, drillAgeDays := range map[string]int{"a drill verified an hour ago": 0, "a drill verified four months ago": 120} {
		t.Run(name, func(t *testing.T) {
			suffix := randHex(t)
			key, sys := "prod-con-"+suffix, "6"+suffix
			cloneKey, cloneEP := "clone-con-"+suffix, "clone-con-"+suffix+".test:5433"
			const size = int64(10) << 30
			finished := time.Now().UTC().Add(-time.Hour - time.Duration(drillAgeDays)*24*time.Hour)
			drill := post(t, auditdAddr, "/v1/drills", map[string]any{
				"source_key": key, "clone_key": cloneKey, "source_system_id": sys, "clone_system_id": sys,
				"source_endpoint": "prod-con-" + suffix + ".test:5432", "clone_endpoint": cloneEP,
				"method": "pgbackrest", "status": "verified", "duration_source": "observed", "duration_seconds": 90, "restore_bytes": size,
				"started_at": finished.Add(-90 * time.Second).Format(time.RFC3339), "finished_at": finished.Format(time.RFC3339),
				"recorded_by": "integration-test",
			})
			drillID, _ := drill["drill_id"].(string)
			if drillID == "" {
				t.Fatalf("no drill id in %v", drill)
			}
			ids := seedHarnessExercises(t, suffix, drillID, sys, cloneKey, cloneEP, []int{30, 37, 41})

			t.Setenv(availability.UseExercisesEnv, "1")
			e, err := (&availability.Client{URL: auditdAddr}).RecoveryEstimate(context.Background(), key, availability.RestoreSeries, nil,
				time.Now().UTC(), availability.DrillInputs{SystemID: sys, RestoreBytes: size})
			if err != nil {
				t.Fatal(err)
			}
			x := e.Exercises
			if x == nil || x.Status != availability.EstimateEstimated || x.Samples != 3 || *x.MaxSeconds != 41 || *x.P50Seconds != 37 {
				t.Fatalf("the exercises the harness recorded were not counted: %+v", x)
			}
			if e.PlanningSource != availability.PlanningFromExercises || *e.PlanningSeconds != 41 {
				t.Errorf("planning %v from %q, want 41s from exercises", e.PlanningSeconds, e.PlanningSource)
			}
			if got := len(x.ExerciseIDs); got != 3 || x.ExerciseIDs[0] == "" {
				t.Errorf("exercise ids = %v, want the three recorded: %v", x.ExerciseIDs, ids)
			}
			if x.Truncated {
				t.Error("three exercises reported as read up to a limit")
			}
		})
	}
}

// The command line: --record-exercise without a gateway is an error, and a fault that was refused for want of a clone leaves no
// exercise (nothing ran).
func TestIntegration_Exercise_TheFlagNeedsAGatewayAndARefusalRecordsNothing(t *testing.T) {
	dsn := pgTarget(t)
	suffix := randHex(t)
	table := "exercise_flag_" + suffix
	t.Cleanup(func() { psqlValue(t, dsn, fmt.Sprintf("DROP TABLE IF EXISTS %s; SELECT 1", table)) })
	catalog := licenseCatalog(t, table)

	code, out := faulttestCLI(t, "run", "--catalog", catalog, "--ids", "license-data", "--conn", dsn, "--record-exercise")
	if code != 1 || !strings.Contains(out, "--record-exercise needs a gateway") {
		t.Errorf("--record-exercise with no gateway: exit %d\n%s", code, out)
	}

	code, out = faulttestCLI(t, "run", "--catalog", catalog, "--ids", "license-data", "--conn", dsn, "--gateway", gatewayAddr,
		"--record-exercise", "--report-dir", t.TempDir())
	if code != 2 || !strings.Contains(out, "[NOT RUN]") {
		t.Fatalf("a refused run with --record-exercise: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "Exercise recorded") {
		t.Errorf("an exercise was recorded for a fault that did not run:\n%s", out)
	}
	if n := len(getList(t, gatewayAddr, "/api/v1/exercises?fault_id=license-data")); n != 0 {
		t.Errorf("%d exercises of a fault that was refused", n)
	}
}

// With identity ENFORCED, who recorded an exercise is the caller the real gateway verified, whatever the body says, and the audit
// service takes a record only from a service. This needs no database of its own: an exempt exercise has no drill to look up.
func TestIntegration_Exercise_UnderEnforcedIdentityTheRecorderIsTheVerifiedCaller(t *testing.T) {
	stack := startIdentityStack(t)
	suffix := randHex(t)
	body := func(run string) map[string]any {
		now := time.Now().UTC()
		return map[string]any{
			"kind": "faulttest", "run_id": run, "fault_id": "exercise-id-" + suffix,
			"target_endpoint": "lab.test:5432", "license": "exempt", "license_exempt_why": "lab-tag", "outcome": "completed",
			"started_at": now.Add(-time.Minute).Format(time.RFC3339), "finished_at": now.Format(time.RFC3339),
			"recorded_by": "mallory@example.com", // not believed
		}
	}
	record := func(run, user string) map[string]any {
		t.Helper()
		code, raw := stack.do(t, http.MethodPost, "/api/v1/exercises", user, body(run))
		if code != http.StatusCreated {
			t.Fatalf("record as %q = %d: %s", user, code, raw)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// A person acting through the client's service account is named; a service acting for nobody is the service.
	if got := record("ftr_a"+suffix, "alice@example.com")["recorded_by"]; got != "alice@example.com" {
		t.Errorf("recorded by %v, want alice@example.com, the operator the gateway verified (not the name in the body)", got)
	}
	if got := record("ftr_b"+suffix, "")["recorded_by"]; got != "tester" {
		t.Errorf("recorded by %v, want the service account tester", got)
	}

	// Read back through the gateway with the same credentials.
	code, raw := stack.do(t, http.MethodGet, "/api/v1/exercises?fault_id=exercise-id-"+suffix, "alice@example.com", nil)
	var listed []map[string]any
	if code != http.StatusOK || json.Unmarshal(raw, &listed) != nil || len(listed) != 2 {
		t.Fatalf("list = %d %s", code, raw)
	}
	for _, e := range listed {
		if e["recorded_by"] == "mallory@example.com" {
			t.Errorf("the name in the body was stored: %v", e)
		}
	}

	// The audit service takes a record only from a service: a request that names a person and carries no service credential is
	// refused, and nothing is stored.
	b, _ := json.Marshal(body("ftr_c" + suffix))
	for name, setup := range map[string]func(*http.Request){
		"no credentials":          func(r *http.Request) {},
		"only a person's name":    func(r *http.Request) { r.Header.Set("X-User", "alice@example.com") },
		"a key that is not a key": func(r *http.Request) { r.Header.Set("Authorization", "Bearer not-a-key") },
	} {
		req, err := http.NewRequest(http.MethodPost, stack.auditd+"/v1/exercises", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		setup(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Errorf("a direct POST to auditd with %s = %d, want 401 or 403", name, resp.StatusCode)
		}
	}
	if code, raw := stack.do(t, http.MethodGet, "/api/v1/exercises?fault_id=exercise-id-"+suffix, "alice@example.com", nil); code != http.StatusOK ||
		strings.Count(string(raw), `"exercise_id"`) != 2 {
		t.Errorf("the refused requests left records behind: %d %s", code, raw)
	}
}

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
