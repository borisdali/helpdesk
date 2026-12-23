package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

const (
	refusalSysID = "7436120000000000001"
	refusalDSN   = "host=clone.test port=5433 dbname=orders user=u"
)

func refusalDrill() audit.DrillRecord {
	return audit.DrillRecord{
		DrillID: "drl_good", SourceKey: "prod", CloneKey: "clone",
		SourceSystemID: refusalSysID, CloneSystemID: refusalSysID,
		SourceEndpoint: "prod.test:5432", CloneEndpoint: "clone.test:5433",
		Method: audit.DrillMethodPgBackRest, Status: audit.DrillVerified,
	}
}

// What `faulttest run` and the rest build is this wrapper, and it builds a fresh faultlib.Injector for every call. The memory of
// which faults it has licensed must survive that, or the teardown of a licensed fault is checked again from nothing: a target
// that cannot be re-verified then (a config fault has just swapped its connection string) leaves the fault injected.
func TestWrapperInjector_ATeardownFollowsItsOwnLicensedInjection(t *testing.T) {
	good := faultlib.LicenseSources{
		SystemID: func(context.Context, string) (string, error) { return refusalSysID, nil },
		Drills: func(context.Context, string, string, string) ([]audit.DrillRecord, error) {
			return []audit.DrillRecord{refusalDrill()}, nil
		},
	}
	cfg := &HarnessConfig{}
	cfg.ConnStr, cfg.GatewayURL = refusalDSN, "http://gateway.test"
	inj := NewInjector(cfg)
	inj.sources = good
	f := Failure{ID: "f-data", Category: "database", Impact: faultlib.ImpactData}
	if err := inj.Inject(context.Background(), f); err != nil {
		t.Fatalf("a verified clone was refused: %v", err)
	}

	// The target can no longer be read: the teardown of what was licensed must still run.
	inj.sources = faultlib.LicenseSources{
		SystemID: func(context.Context, string) (string, error) { return "", errors.New("connection string swapped") },
		Drills:   good.Drills,
	}
	if err := inj.Teardown(context.Background(), f); err != nil {
		t.Errorf("the teardown of a licensed injection was refused: %v", err)
	}

	// Control: forget what was licensed and the same teardown is refused. The shared memory is what lets it through.
	inj.mem = &faultlib.LicenseMemory{}
	if err := inj.Teardown(context.Background(), f); !faultlib.IsLicenseError(err) {
		t.Errorf("a teardown with the memory cleared = %v, want a license refusal", err)
	}
}

// A fault that was not run is not a fault that failed.
func TestReport_ARefusedFaultIsNotRunAndIsNotCounted(t *testing.T) {
	results := []EvalResult{
		{FailureID: "ran-ok", FailureName: "Ran fine", Category: "database", Passed: true, Score: 1},
		{FailureID: "ran-bad", FailureName: "Ran badly", Category: "database", Passed: false, Error: "injection failed: psql: boom"},
		{FailureID: "no-clone", FailureName: "No clone", Category: "database", Refused: true, Error: "refusing to run no-clone (impact data) on clone.test:5433: no restore drill is on record"},
	}
	rep := BuildReport("r1", results)
	s := rep.Summary
	if s.Total != 2 || s.Passed != 1 || s.Failed != 1 || s.Refused != 1 || s.PassRate != 0.5 {
		t.Errorf("summary = %+v, want total 2, passed 1, failed 1, refused 1, rate 0.5: a refusal is in none of the others", s)
	}
	if c := s.Categories["database"]; c.Total != 2 || c.Passed != 1 {
		t.Errorf("category = %+v, want 1 of 2: a refusal does not count against it", c)
	}
	// An ordinary injection failure is still a failure.
	if len(rep.Results) != 3 {
		t.Errorf("the report lists %d results, want all 3 so that the refusal is visible", len(rep.Results))
	}

	out := captureStdout(rep.PrintSummary)
	if !strings.Contains(out, "[NOT RUN] No clone (no-clone)") || strings.Contains(out, "[FAIL] No clone") {
		t.Errorf("the summary should list the refusal as NOT RUN, not FAIL:\n%s", out)
	}
	if !strings.Contains(out, "Not run: 1") {
		t.Errorf("the summary should count what was not run:\n%s", out)
	}

	if got := ranOnly(results); len(got) != 2 {
		t.Errorf("ranOnly kept %d results, want 2", len(got))
	}
}

// The history is what `vault status` and the trend lines are built from: a run in which nothing ran has no place in it, and a
// refused fault is not a failing one.
func TestHistory_ARefusedFaultIsNotRecorded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	t.Setenv("HELPDESK_FAULT_HISTORY_FILE", path)
	rep := BuildReport("r2", []EvalResult{
		{FailureID: "ran-ok", FailureName: "Ran fine", Category: "database", Passed: true, Score: 1},
		{FailureID: "no-clone", FailureName: "No clone", Category: "database", Refused: true, Error: "refused"},
	})
	if err := appendHistory(rep, "clone.test"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var runs []historyRun
	if err := json.Unmarshal(raw, &runs); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || len(runs[0].Results) != 1 || runs[0].Results[0].FailureID != "ran-ok" || runs[0].Total != 1 {
		t.Errorf("history = %s, want one run holding only the fault that ran", raw)
	}
}
