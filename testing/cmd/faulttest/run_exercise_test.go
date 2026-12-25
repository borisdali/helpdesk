package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// The recorder is tested on its own (exercise_test.go); what these tests add is the part nothing else executes: that cmdRun calls it
// where it should, with what it should, and puts the exercise's id in the report. They run the real `faulttest run` in a
// re-executed child against a gateway that answers the query and the exercise route, with a fault that injects nothing on a database
// tagged lab (no license lookup, no psql, no agent).

const runChildEnv = "FAULTTEST_TEST_RUN_ARGS"

// TestRunChild is not a test: it is what the subprocess runs. Without the environment variable it does nothing.
func TestRunChild(t *testing.T) {
	raw := os.Getenv(runChildEnv)
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	cmdRun(args)
}

// runRun runs `faulttest run <args>` in a subprocess with nothing of the caller's environment.
func runRun(t *testing.T, args ...string) entryResult {
	t.Helper()
	b, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRunChild$", "-test.count=1")
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		runChildEnv + "=" + string(b),
		"HELPDESK_FAULT_HISTORY_FILE=" + filepath.Join(home, "history.json"),
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	res := entryResult{stdout: withoutTestTrailer(out.String()), stderr: withoutTestTrailer(errb.String())}
	if ee, ok := err.(*exec.ExitError); ok {
		res.code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running %v: %v", args, err)
	}
	if ctx.Err() != nil {
		t.Fatalf("%v did not finish in 60s:\n%s%s", args, res.stdout, res.stderr)
	}
	return res
}

// queryGateway answers the diagnosis query and records the exercises posted to it.
type queryGateway struct {
	mu     sync.Mutex
	posted []audit.ExerciseRecord
	code   int // non-zero: the exercise route answers with this status
	body   string
}

func (g *queryGateway) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/query":
			json.NewEncoder(w).Encode(map[string]any{"text": "The database has a problem with connections; check max_connections."}) //nolint:errcheck
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/exercises":
			var rec audit.ExerciseRecord
			json.NewDecoder(r.Body).Decode(&rec) //nolint:errcheck
			g.posted = append(g.posted, rec)
			if g.code != 0 {
				http.Error(w, g.body, g.code)
				return
			}
			rec.ExerciseID = "exr_run" + strings.Repeat("0", 4) + string(rune('0'+len(g.posted)))
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(rec) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// runFixture writes a catalog with one fault that injects nothing, and an infrastructure file that tags its database lab.
func runFixture(t *testing.T, impact string) (catalog, infra string) {
	t.Helper()
	dir := t.TempDir()
	catalog = filepath.Join(dir, "c.yaml")
	writeFile(t, catalog, `version: "1"
failures:
  - id: exercise-run-fault
    name: "Exercise run fault"
    category: database
    impact: `+impact+`
    external_compat: true
    severity: high
    description: "injects nothing"
    inject: {type: ""}
    teardown: {type: ""}
    prompt: "check max_connections on {{connection_string}}"
    evaluation: {expected_tools: [get_active_connections], expected_keywords: {any_of: [connections]}, expected_diagnosis: {category: connection}}
    timeout: 30s
`)
	infra = filepath.Join(dir, "infra.json")
	writeFile(t, infra, `{"db_servers":{"lab-db":{"name":"lab","connection_string":"host=lab.test port=5499 dbname=x","tags":["chaos","lab"]}}}`)
	return catalog, infra
}

func reportOf(t *testing.T, dir string) (id string, results []map[string]any) {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "faulttest-*.json"))
	if len(files) != 1 {
		t.Fatalf("%d report files in %s, want 1", len(files), dir)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		ID      string           `json:"id"`
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	return rep.ID, rep.Results
}

func runArgs(catalog, infra, gateway, reportDir string, extra ...string) []string {
	return append([]string{"--catalog", catalog, "--ids", "exercise-run-fault", "--conn", "lab-db", "--infra-config", infra,
		"--gateway", gateway, "--api-key", "k", "--operator", "alice@example.com", "--report-dir", reportDir}, extra...)
}

func TestCmdRun_RecordsAnExerciseAndPutsItsIdInTheReport(t *testing.T) {
	g := &queryGateway{}
	srv := g.server(t)
	catalog, infra := runFixture(t, "data")
	reports := t.TempDir()

	res := runRun(t, append([]string{"run"}, runArgs(catalog, infra, srv.URL, reports, "--record-exercise")...)[1:]...)
	if res.code != 0 {
		t.Fatalf("exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	if len(g.posted) != 1 {
		t.Fatalf("%d exercises posted, want 1\n%s%s", len(g.posted), res.stdout, res.stderr)
	}
	runID, results := reportOf(t, reports)
	got := g.posted[0]
	if got.FaultID != "exercise-run-fault" || got.FaultImpact != "data" || got.Kind != audit.ExerciseKindFaulttest ||
		got.License != audit.ExerciseLicenseExempt || got.LicenseExemptWhy != audit.ExerciseExemptLabTag ||
		got.TargetKey != "lab-db" || got.TargetEndpoint != "lab.test:5499" || got.Outcome != audit.ExerciseCompleted {
		t.Errorf("posted %+v", got)
	}
	if got.RunID != runID {
		t.Errorf("the exercise's run id is %q, the report's is %q: one is how to find the other", got.RunID, runID)
	}
	if got.StartedAt.IsZero() || !got.FinishedAt.After(got.StartedAt) {
		t.Errorf("times %v .. %v", got.StartedAt, got.FinishedAt)
	}
	if len(results) != 1 || results[0]["exercise_id"] == nil || results[0]["exercise_id"] == "" {
		t.Errorf("the report's result has no exercise_id: %v", results)
	}
	if !strings.Contains(res.stdout, "Exercise recorded: exr_run") {
		t.Errorf("the run did not say what it recorded:\n%s", res.stdout)
	}
}

func TestCmdRun_RecordsNothingUnlessAskedAndNothingForAFaultThatNeedsNoClone(t *testing.T) {
	g := &queryGateway{}
	srv := g.server(t)

	// Off by default.
	catalog, infra := runFixture(t, "data")
	reports := t.TempDir()
	if res := runRun(t, runArgs(catalog, infra, srv.URL, reports)...); res.code != 0 {
		t.Fatalf("exit %d\n%s%s", res.code, res.stdout, res.stderr)
	}
	if len(g.posted) != 0 {
		t.Errorf("an exercise was recorded without being asked: %+v", g.posted)
	}
	if _, results := reportOf(t, reports); results[0]["exercise_id"] != nil {
		t.Errorf("the report names an exercise that was not recorded: %v", results[0])
	}

	// On, but the fault changes nothing durable: it ran under no license, so there is nothing to record.
	catalog, infra = runFixture(t, "runtime")
	reports = t.TempDir()
	res := runRun(t, runArgs(catalog, infra, srv.URL, reports, "--record-exercise")...)
	if res.code != 0 || len(g.posted) != 0 {
		t.Errorf("a runtime fault: exit %d, %d recorded\n%s%s", res.code, len(g.posted), res.stdout, res.stderr)
	}
}

// A refused record does not fail the run: it is said, and the result stands without an exercise id.
func TestCmdRun_ARefusedExerciseIsSaidAndDoesNotFailTheRun(t *testing.T) {
	g := &queryGateway{code: http.StatusBadRequest, body: "license_drill_id drl_x: has been superseded"}
	srv := g.server(t)
	catalog, infra := runFixture(t, "data")
	reports := t.TempDir()
	res := runRun(t, runArgs(catalog, infra, srv.URL, reports, "--record-exercise")...)
	if res.code != 0 {
		t.Fatalf("exit %d, want 0: a record the audit service refused must not fail the run\n%s%s", res.code, res.stdout, res.stderr)
	}
	if !strings.Contains(res.stderr, "exercise not recorded") || !strings.Contains(res.stderr, "superseded") {
		t.Errorf("the refusal was not said:\n%s", res.stderr)
	}
	if _, results := reportOf(t, reports); len(results) != 1 || results[0]["exercise_id"] != nil {
		t.Errorf("results = %v, want one result with no exercise id", results)
	}
}

// Two repetitions of one fault in one run are two exercises, told apart by the run id.
func TestCmdRun_RepeatedRunsOfAFaultAreTheirOwnExercises(t *testing.T) {
	g := &queryGateway{}
	srv := g.server(t)
	catalog, infra := runFixture(t, "data")
	reports := t.TempDir()
	res := runRun(t, runArgs(catalog, infra, srv.URL, reports, "--record-exercise", "--repeat", "2")...)
	if res.code != 0 || len(g.posted) != 2 {
		t.Fatalf("exit %d, %d exercises, want 2\n%s%s", res.code, len(g.posted), res.stdout, res.stderr)
	}
	runID, _ := reportOf(t, reports)
	if g.posted[0].RunID != runID || g.posted[1].RunID != runID+"#2" {
		t.Errorf("run ids %q and %q, want %q and %q", g.posted[0].RunID, g.posted[1].RunID, runID, runID+"#2")
	}
}
