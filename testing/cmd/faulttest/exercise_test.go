package main

import (
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// Off by default: a developer running the lab all day must not fill the evidence set.
func TestRecordExerciseFlag_OffByDefaultOnByFlagOrEnvironment(t *testing.T) {
	t.Setenv("HELPDESK_FAULTTEST_RECORD_EXERCISE", "")
	if cfg := loadConfig(flag.NewFlagSet("t", flag.ContinueOnError), nil); cfg.RecordExercise {
		t.Error("exercises are recorded by default")
	}
	if cfg := loadConfig(flag.NewFlagSet("t", flag.ContinueOnError), []string{"--record-exercise"}); !cfg.RecordExercise {
		t.Error("--record-exercise did not turn it on")
	}
	t.Setenv("HELPDESK_FAULTTEST_RECORD_EXERCISE", "1")
	if cfg := loadConfig(flag.NewFlagSet("t", flag.ContinueOnError), nil); !cfg.RecordExercise {
		t.Error("HELPDESK_FAULTTEST_RECORD_EXERCISE=1 did not turn it on")
	}
	// The flag can still say no when the environment says yes.
	if cfg := loadConfig(flag.NewFlagSet("t", flag.ContinueOnError), []string{"--record-exercise=false"}); cfg.RecordExercise {
		t.Error("--record-exercise=false did not override the environment")
	}
}

// The report is what a person or a script reads to find the exercise of a result.
func TestEvalResult_ExerciseIDIsInTheReportOnlyWhenThereIsOne(t *testing.T) {
	with, _ := json.Marshal(EvalResult{FailureID: "f", ExerciseID: "exr_abcd1234"})
	if !strings.Contains(string(with), `"exercise_id":"exr_abcd1234"`) {
		t.Errorf("a recorded exercise is not in the report: %s", with)
	}
	without, _ := json.Marshal(EvalResult{FailureID: "f"})
	if strings.Contains(string(without), "exercise_id") {
		t.Errorf("a result with no exercise names one: %s", without)
	}
}

func TestValidateRecordExercise_NeedsAGateway(t *testing.T) {
	cfg := &HarnessConfig{}
	if err := validateRecordExercise(cfg); err != nil {
		t.Errorf("off, no gateway: %v", err)
	}
	cfg.RecordExercise = true
	if err := validateRecordExercise(cfg); err == nil || !strings.Contains(err.Error(), "--gateway") {
		t.Errorf("on, no gateway = %v, want an error that names the flag, not a silent no-op", err)
	}
	cfg.GatewayURL = "http://gateway.test"
	if err := validateRecordExercise(cfg); err != nil {
		t.Errorf("on, with a gateway: %v", err)
	}
}

func TestExerciseRunID_OneRunOfOneFaultIsOneExercise(t *testing.T) {
	for _, c := range []struct {
		rep, n int
		want   string
	}{{0, 1, "abc"}, {0, 3, "abc"}, {1, 3, "abc#2"}, {2, 3, "abc#3"}} {
		if got := exerciseRunID("abc", c.rep, c.n); got != c.want {
			t.Errorf("rep %d of %d: %q, want %q", c.rep, c.n, got, c.want)
		}
	}
}

func TestExerciseOutcome(t *testing.T) {
	for name, c := range map[string]struct {
		res    EvalResult
		inject bool
		want   string
	}{
		"a run that was evaluated":          {EvalResult{Passed: true}, false, audit.ExerciseCompleted},
		"one that was evaluated and failed": {EvalResult{Passed: false, Score: 0.2}, false, audit.ExerciseCompleted},
		"an injection that failed":          {EvalResult{Error: "injection failed: boom"}, true, audit.ExerciseFaultFailed},
		"an agent error":                    {EvalResult{Error: "agent unreachable"}, false, audit.ExerciseAgentFailed},
		"a remediation that did not work":   {EvalResult{RemediationAttempted: true, RemediationPassed: false}, false, audit.ExerciseAgentFailed},
		"a remediation that worked":         {EvalResult{RemediationAttempted: true, RemediationPassed: true}, false, audit.ExerciseCompleted},
	} {
		if got := exerciseOutcome(c.res, c.inject); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// recorderRig is a gateway that serves what the recorder talks to: the exercise route and the audit trail's runs.
type recorderRig struct {
	mu     sync.Mutex
	posted []audit.ExerciseRecord
	users  []string
	code   int    // non-zero: the exercise route answers with this status
	body   string // and this text
}

func (g *recorderRig) server(t *testing.T) *httptest.Server {
	t.Helper()
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	run := func(id, series string, took time.Duration, outcome string) map[string]any {
		return map[string]any{"run_id": id, "series_id": series, "outcome": outcome,
			"started_at": start.Format(time.RFC3339), "completed_at": start.Add(took).Format(time.RFC3339)}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/exercises":
			var rec audit.ExerciseRecord
			json.NewDecoder(r.Body).Decode(&rec) //nolint:errcheck
			g.posted = append(g.posted, rec)
			g.users = append(g.users, r.Header.Get("X-User"))
			if g.code != 0 {
				http.Error(w, g.body, g.code)
				return
			}
			rec.ExerciseID = "exr_rig00001"
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(rec) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbook-runs" && r.URL.Query().Get("prior_run_id") == "plr_entry":
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]string{{"run_id": "plr_restore"}}}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbook-runs":
			json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]string{}}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbook-runs/plr_restore":
			json.NewEncoder(w).Encode(run("plr_restore", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// licensedInjectorFor builds the wrapper the run uses and runs a fault through it, so that it holds the license the fault ran under.
func licensedInjectorFor(t *testing.T, cfg *HarnessConfig, f Failure) *Injector {
	t.Helper()
	inj := NewInjector(cfg)
	inj.sources = faultlib.LicenseSources{
		SystemID: func(context.Context, string) (string, error) { return refusalSysID, nil },
		Drills: func(context.Context, string, string, string) ([]audit.DrillRecord, error) {
			return []audit.DrillRecord{refusalDrill()}, nil
		},
	}
	if err := inj.Inject(context.Background(), f); err != nil {
		t.Fatalf("a verified clone was refused: %v", err)
	}
	return inj
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func dataFault() Failure {
	return Failure{ID: "db-pitr-dropped-table", Category: "database", Impact: faultlib.ImpactData}
}

func TestExerciseRecorder_RecordsALicensedRunWithItsTimedHops(t *testing.T) {
	rig := &recorderRig{}
	srv := rig.server(t)
	cfg := &HarnessConfig{RecordExercise: true}
	cfg.ConnStr, cfg.GatewayURL, cfg.OperatorID = refusalDSN, srv.URL, "alice@example.com"
	inj := licensedInjectorFor(t, cfg, dataFault())
	rec := newExerciseRecorder(cfg, inj)
	rec.client.PollEvery, rec.client.FinishWait = 10*time.Millisecond, 200*time.Millisecond

	id := rec.Record(context.Background(), dataFault(), "ftr_9", 1, 3, time.Now().Add(-time.Minute), audit.ExerciseCompleted, "plr_entry")
	if id != "exr_rig00001" {
		t.Fatalf("exercise id = %q", id)
	}
	got := rig.posted[0]
	if got.License != audit.ExerciseLicenseDrill || got.LicenseDrillID != "drl_good" || got.TargetEndpoint != "clone.test:5433" ||
		got.TargetSystemID != refusalSysID || got.FaultID != "db-pitr-dropped-table" || got.FaultImpact != faultlib.ImpactData ||
		got.Outcome != audit.ExerciseCompleted || got.Kind != audit.ExerciseKindFaulttest {
		t.Errorf("posted %+v", got)
	}
	if got.RunID != "ftr_9#2" {
		t.Errorf("run id %q, want ftr_9#2: the second repetition of the fault is its own exercise", got.RunID)
	}
	if len(got.Hops) != 1 || got.Hops[0].RunID != "plr_restore" || got.Hops[0].SeriesID != "pbs_pgbackrest_pitr_remediate" || got.Hops[0].DurationSeconds != 37 {
		t.Errorf("hops = %+v, want the restore run, timed by its own finish", got.Hops)
	}
	if rig.users[0] != "alice@example.com" {
		t.Errorf("recorded as %q, want the operator", rig.users[0])
	}
}

func TestExerciseRecorder_AnExemptRunSaysWhyAndAFailedInjectionHasNoHops(t *testing.T) {
	rig := &recorderRig{}
	srv := rig.server(t)
	infra := t.TempDir() + "/infra.json"
	writeFile(t, infra, `{"db_servers":{"lab-db":{"name":"lab","connection_string":"host=lab.test port=5499 dbname=x","tags":["chaos","lab"]}}}`)
	cfg := &HarnessConfig{RecordExercise: true}
	cfg.ConnStr, cfg.GatewayURL, cfg.InfraConfigPath = "lab-db", srv.URL, infra
	inj := NewInjector(cfg)
	inj.sources = faultlib.LicenseSources{ // a lab database is not looked up
		SystemID: func(context.Context, string) (string, error) { t.Error("a lab database was read"); return "", nil },
		Drills:   func(context.Context, string, string, string) ([]audit.DrillRecord, error) { return nil, nil },
	}
	if err := inj.Inject(context.Background(), dataFault()); err != nil {
		t.Fatal(err)
	}
	rec := newExerciseRecorder(cfg, inj)
	rec.Record(context.Background(), dataFault(), "ftr_1", 0, 1, time.Now(), audit.ExerciseFaultFailed, "")
	got := rig.posted[0]
	if got.License != audit.ExerciseLicenseExempt || got.LicenseExemptWhy != audit.ExerciseExemptLabTag || got.TargetKey != "lab-db" ||
		got.TargetEndpoint != "lab.test:5499" || got.Outcome != audit.ExerciseFaultFailed || len(got.Hops) != 0 {
		t.Errorf("posted %+v", got)
	}
}

func TestExerciseRecorder_RecordsNothingForAFaultThatNeedsNoCloneOrWhenOff(t *testing.T) {
	rig := &recorderRig{}
	srv := rig.server(t)
	cfg := &HarnessConfig{RecordExercise: true}
	cfg.ConnStr, cfg.GatewayURL = refusalDSN, srv.URL
	runtime := Failure{ID: "db-max-connections", Category: "database", Impact: faultlib.ImpactRuntime}
	inj := licensedInjectorFor(t, cfg, runtime)
	if id := newExerciseRecorder(cfg, inj).Record(context.Background(), runtime, "r", 0, 1, time.Now(), audit.ExerciseCompleted, ""); id != "" || len(rig.posted) != 0 {
		t.Errorf("a fault that needs no clone: id %q, %d posted", id, len(rig.posted))
	}
	// Off: no recorder, and calling one is harmless.
	cfg.RecordExercise = false
	off := newExerciseRecorder(cfg, inj)
	if off != nil {
		t.Fatal("a recorder was made with the flag off")
	}
	if id := off.Record(context.Background(), dataFault(), "r", 0, 1, time.Now(), audit.ExerciseCompleted, ""); id != "" || len(rig.posted) != 0 {
		t.Errorf("off: id %q, %d posted", id, len(rig.posted))
	}
}

// A refusal from the audit service does not fail the run: it is said, and the result is still in the report.
func TestExerciseRecorder_ARefusedRecordIsSaidAndDoesNotPanic(t *testing.T) {
	rig := &recorderRig{code: http.StatusBadRequest, body: "license_drill_id drl_good: has been superseded"}
	srv := rig.server(t)
	cfg := &HarnessConfig{RecordExercise: true}
	cfg.ConnStr, cfg.GatewayURL = refusalDSN, srv.URL
	inj := licensedInjectorFor(t, cfg, dataFault())
	rec := newExerciseRecorder(cfg, inj)
	rec.client.PollEvery, rec.client.FinishWait = 10*time.Millisecond, 100*time.Millisecond
	if id := rec.Record(context.Background(), dataFault(), "ftr_1", 0, 1, time.Now(), audit.ExerciseCompleted, "plr_entry"); id != "" {
		t.Errorf("a refused record returned id %q", id)
	}
	if len(rig.posted) != 1 {
		t.Errorf("%d posts, want the one that was refused", len(rig.posted))
	}
}
