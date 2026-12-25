package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// An exercise is what a run on a verified clone leaves behind (internal/audit/exercise_store.go, docs/API.md). `faulttest run
// --record-exercise` records one for each fault that needed a clone, through the gateway. It is off by default: a developer running
// the lab all day should not fill the evidence set. The `go test` harness of the make targets has the same switch through
// HELPDESK_FAULTTEST_RECORD_EXERCISE; both record through faultlib.ExerciseClient.RecordRun.

// envOn reads a switch from the environment: "1" or "true".
func envOn(name string) bool { return faultlib.EnvOn(name) }

// validateRecordExercise refuses --record-exercise without a gateway, rather than quietly recording nothing.
func validateRecordExercise(cfg *HarnessConfig) error {
	if cfg.RecordExercise && strings.TrimSpace(cfg.GatewayURL) == "" {
		return fmt.Errorf("--record-exercise needs a gateway (--gateway or FAULTTEST_GATEWAY_URL): an exercise is recorded through it")
	}
	return nil
}

// exerciseRunID is the run id an exercise carries: the faulttest run's, and for the second and later repetitions of a fault in one
// run a suffix, since one run of one fault is one exercise.
func exerciseRunID(runID string, rep, nReps int) string {
	if nReps <= 1 || rep == 0 {
		return runID
	}
	return fmt.Sprintf("%s#%d", runID, rep+1)
}

// exerciseOutcome says how a run went, for the record. A refusal is not an outcome: nothing ran, so nothing is recorded.
func exerciseOutcome(res EvalResult, injectFailed bool) string {
	switch {
	case injectFailed:
		return audit.ExerciseFaultFailed
	case res.Error != "":
		return audit.ExerciseAgentFailed
	case res.RemediationAttempted && !res.RemediationPassed:
		return audit.ExerciseAgentFailed
	}
	return audit.ExerciseCompleted
}

// exerciseRecorder records exercises. A nil recorder (the flag is off) records nothing, so call sites need no check.
type exerciseRecorder struct {
	injector *Injector
	client   faultlib.ExerciseClient
}

func newExerciseRecorder(cfg *HarnessConfig, injector *Injector) *exerciseRecorder {
	if !cfg.RecordExercise {
		return nil
	}
	return &exerciseRecorder{injector: injector, client: faultlib.ExerciseClientFor(&cfg.HarnessConfig)}
}

// Record writes the exercise of one run of one fault and returns its id, or "" when nothing was recorded. entryRunID is the
// triage run that began the chain, whose remediation hops are timed; "" when there were none. A failure to record is said out
// loud and does not fail the run: the result is already in the report.
func (x *exerciseRecorder) Record(ctx context.Context, f Failure, runID string, rep, nReps int, started time.Time, outcome, entryRunID string) string {
	if x == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	saved, recorded, err := x.client.RecordRun(ctx, x.injector.LicenseUsed, f, exerciseRunID(runID, rep, nReps), started, outcome, entryRunID)
	switch {
	case err != nil:
		slog.Warn("exercise not recorded", "fault", f.ID, "err", err)
		fmt.Fprintf(os.Stderr, "  exercise not recorded: %v\n", err)
		return ""
	case !recorded:
		slog.Info("exercise not recorded: the fault ran under no license (it needs no clone)", "fault", f.ID)
		return ""
	}
	fmt.Println("  " + faultlib.DescribeExercise(saved))
	return saved.ExerciseID
}
