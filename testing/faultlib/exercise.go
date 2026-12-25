package faultlib

// The harness's side of an exercise (internal/audit/exercise_store.go): what a test run on a clone leaves behind. It reads the
// remediation hops of a run from the audit trail and records the exercise through the gateway. It writes nothing the audit service
// does not check: the license drill and every hop's run are held to what is on record there, and a hop's duration is the run's own.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// ExerciseClient reads runs from the audit trail and records exercises through the gateway.
type ExerciseClient struct {
	GatewayURL string
	// AuditURL is read directly when set; otherwise the gateway's proxy of the same routes is.
	AuditURL string
	APIKey   string
	// Operator is the person the gateway names as having recorded the exercise (X-User).
	Operator string
	// FinishWait is how long to wait for a hop's finish to be written. The gateway stamps a run's outcome and completion from a
	// goroutine after the hop's response has returned, so a run read at the instant it ends can still look unfinished.
	FinishWait time.Duration
	// PollEvery is how often a hop that has not finished is read again; a second when zero.
	PollEvery time.Duration
	HTTP      *http.Client
}

// RunInfo is the part of a playbook run an exercise needs.
type RunInfo struct {
	RunID       string    `json:"run_id"`
	SeriesID    string    `json:"series_id"`
	Outcome     string    `json:"outcome"`
	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
}

func (c ExerciseClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// route is where a run read goes: the audit service when it is configured, else the gateway's proxy.
func (c ExerciseClient) route(auditPath, gatewayPath string) (string, bool) {
	if c.AuditURL != "" {
		return strings.TrimSuffix(c.AuditURL, "/") + auditPath, true
	}
	if c.GatewayURL != "" {
		return strings.TrimSuffix(c.GatewayURL, "/") + gatewayPath, true
	}
	return "", false
}

func (c ExerciseClient) get(ctx context.Context, url string) ([]byte, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, false
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return data, resp.StatusCode == http.StatusOK
}

// FetchRun reads one playbook run. false when it cannot be read.
func (c ExerciseClient) FetchRun(ctx context.Context, runID string) (RunInfo, bool) {
	if runID == "" {
		return RunInfo{}, false
	}
	url, ok := c.route("/v1/fleet/playbook-runs/"+runID, "/api/v1/fleet/playbook-runs/"+runID)
	if !ok {
		return RunInfo{}, false
	}
	data, ok := c.get(ctx, url)
	if !ok {
		return RunInfo{}, false
	}
	var run RunInfo
	if json.Unmarshal(data, &run) != nil {
		return RunInfo{}, false
	}
	return run, true
}

// ChildRun is the run started from priorRunID (by a proceed-escalation or a transition), or "".
func (c ExerciseClient) ChildRun(ctx context.Context, priorRunID string) string {
	if priorRunID == "" {
		return ""
	}
	q := "?prior_run_id=" + priorRunID + "&limit=1"
	url, ok := c.route("/v1/fleet/playbook-runs"+q, "/api/v1/fleet/playbook-runs"+q)
	if !ok {
		return ""
	}
	data, ok := c.get(ctx, url)
	if !ok {
		return ""
	}
	var out struct {
		Runs []struct {
			RunID string `json:"run_id"`
		} `json:"runs"`
	}
	if json.Unmarshal(data, &out) != nil || len(out.Runs) == 0 {
		return ""
	}
	return out.Runs[0].RunID
}

// finished waits for a run to carry its finish.
func (c ExerciseClient) finished(ctx context.Context, runID string) (RunInfo, bool) {
	wait := c.FinishWait
	if wait <= 0 {
		wait = 20 * time.Second
	}
	deadline := time.Now().Add(wait)
	for {
		run, ok := c.FetchRun(ctx, runID)
		if ok && !run.CompletedAt.IsZero() && run.CompletedAt.After(run.StartedAt) {
			return run, true
		}
		if !time.Now().Before(deadline) {
			return run, false
		}
		every := c.PollEvery
		if every <= 0 {
			every = time.Second
		}
		select {
		case <-ctx.Done():
			return run, false
		case <-time.After(every):
		}
	}
}

// ChainHops is the remediation hops that followed entryRunID: its child, that run's child, and so on, each timed by its own start
// and finish. Which of them is a restore is decided later, by series, by whoever reads the exercise. The entry run (the triage
// that reached the gate) is not a hop: it ends at the gate, and a person's wait there is not a restore. A run that cannot be read
// or has not finished is left out, and the walk goes on past it.
func (c ExerciseClient) ChainHops(ctx context.Context, entryRunID string) []audit.ExerciseHop {
	var hops []audit.ExerciseHop
	seen := map[string]bool{entryRunID: true}
	cur := entryRunID
	for len(hops) < audit.MaxExerciseHops {
		child := c.ChildRun(ctx, cur)
		if child == "" || seen[child] {
			break
		}
		seen[child] = true
		cur = child
		run, ok := c.finished(ctx, child)
		if !ok {
			slog.Warn("exercise: a hop has no finish yet and is left out", "run", child, "series", run.SeriesID)
			continue
		}
		hops = append(hops, audit.ExerciseHop{
			SeriesID: run.SeriesID, RunID: run.RunID, Outcome: run.Outcome,
			DurationSeconds: int64(math.Round(run.CompletedAt.Sub(run.StartedAt).Seconds())),
			DurationSource:  audit.DrillDurationObserved,
		})
	}
	return hops
}

// Record posts the exercise through the gateway and returns what was stored. A refusal from the audit service (a license that is
// not on record, a hop that does not match its run, a run already counted) comes back as an error that says why.
func (c ExerciseClient) Record(ctx context.Context, rec audit.ExerciseRecord) (audit.ExerciseRecord, error) {
	if c.GatewayURL == "" {
		return audit.ExerciseRecord{}, fmt.Errorf("no gateway is configured (--gateway): an exercise is recorded through it")
	}
	body, err := json.Marshal(rec)
	if err != nil {
		return audit.ExerciseRecord{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.GatewayURL, "/")+"/api/v1/exercises", bytes.NewReader(body))
	if err != nil {
		return audit.ExerciseRecord{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	if c.Operator != "" {
		req.Header.Set("X-User", c.Operator)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return audit.ExerciseRecord{}, fmt.Errorf("could not reach the gateway: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		return audit.ExerciseRecord{}, fmt.Errorf("the gateway answered %d: %s", resp.StatusCode, strings.TrimSpace(string(data)))
	}
	var saved audit.ExerciseRecord
	if err := json.Unmarshal(data, &saved); err != nil {
		return audit.ExerciseRecord{}, fmt.Errorf("unreadable answer from the gateway: %w", err)
	}
	return saved, nil
}

// RecordExerciseEnv is the switch that turns on recording an exercise for every run of a harness (the `faulttest run` command, which
// also has --record-exercise, and the `go test` harness of the make targets, which has only this).
const RecordExerciseEnv = "HELPDESK_FAULTTEST_RECORD_EXERCISE"

// EnvOn reads a switch from the environment: "1" or "true".
func EnvOn(name string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(name)))
	return v == "1" || v == "true"
}

// ExerciseClientFor is the client a harness configuration describes.
func ExerciseClientFor(cfg *HarnessConfig) ExerciseClient {
	return ExerciseClient{GatewayURL: cfg.GatewayURL, AuditURL: cfg.AuditURL, APIKey: cfg.GatewayAPIKey, Operator: cfg.OperatorID}
}

// LicenseUsed is the license a fault ran under in this Injector (a drill, or an exemption and why) and on what, if it ran under one.
func (i *Injector) LicenseUsed(faultID string) (License, bool) { return i.memory().Used(faultID) }

// RecordRun records the exercise of one run of one fault, as both harnesses do once it is over. lic says which license the fault
// ran under; entryRunID is the triage run that began the chain whose remediation hops are timed, or "". It returns the stored
// record and true, or false when there was nothing to record (the fault ran under no license, because it needs no clone), or an
// error when the audit service refused the record or could not be reached.
func (c ExerciseClient) RecordRun(ctx context.Context, lic func(faultID string) (License, bool), f Failure, runID string, started time.Time, outcome, entryRunID string) (audit.ExerciseRecord, bool, error) {
	// The run ended when it was handed over, not when its hops had been read: collecting them can wait for a finish to be stamped.
	finished := time.Now()
	l, licensed := lic(f.ID)
	if !licensed || !f.NeedsClone() {
		return audit.ExerciseRecord{}, false, nil
	}
	var hops []audit.ExerciseHop
	if entryRunID != "" {
		hops = c.ChainHops(ctx, entryRunID)
		if len(hops) == 0 {
			// Not an error (a run with no remediation has none), but a timing that is missing should never be missing silently.
			slog.Info("exercise: no remediation hop follows the triage run, so the exercise carries no timing", "run", entryRunID, "fault", f.ID)
		}
	}
	rec, ok := BuildExercise(f, l, licensed, runID, outcome, started, finished, hops)
	if !ok {
		return audit.ExerciseRecord{}, false, nil
	}
	saved, err := c.Record(ctx, rec)
	if err != nil {
		return audit.ExerciseRecord{}, false, err
	}
	return saved, true, nil
}

// HarnessExerciseOutcome is how the `go test` harness of the make targets says a run went. It sees a test's pass or fail, not the
// result of an evaluation, so it is coarser than the command's: an evaluation that scored low is still a completed run (the test
// failing for it says nothing about the agent), and the run is an agent failure only when the agent call itself failed or the
// remediation phase made the test fail, which is when the test was not failing before that phase began.
func HarnessExerciseOutcome(agentCallFailed, remediationRan, failedBeforeRemediation, failedNow bool) string {
	if agentCallFailed || (remediationRan && failedNow && !failedBeforeRemediation) {
		return audit.ExerciseAgentFailed
	}
	return audit.ExerciseCompleted
}

// DescribeExercise is the one line that says what was recorded.
func DescribeExercise(e audit.ExerciseRecord) string {
	how := "license " + e.License
	if e.License == audit.ExerciseLicenseDrill {
		how += " " + e.LicenseDrillID
	} else {
		how += " (" + e.LicenseExemptWhy + ")"
	}
	return fmt.Sprintf("Exercise recorded: %s (%s, %d hop(s), %s)", e.ExerciseID, how, len(e.Hops), e.Outcome)
}

// BuildExercise puts together the record of one run of one fault, or says there is nothing to record: a fault that needs no clone
// ran under no license, and an exercise is a run on a verified clone. lic is what the injector licensed the run with.
func BuildExercise(f Failure, lic License, licensed bool, runID, outcome string, started, finished time.Time, hops []audit.ExerciseHop) (audit.ExerciseRecord, bool) {
	if !licensed || !f.NeedsClone() {
		return audit.ExerciseRecord{}, false
	}
	rec := audit.ExerciseRecord{
		Kind: audit.ExerciseKindFaulttest, RunID: runID,
		FaultID: f.ID, FaultImpact: f.EffectiveImpact(),
		TargetKey: lic.TargetKey, TargetEndpoint: lic.TargetEndpoint, TargetSystemID: lic.SystemID,
		Outcome: outcome, StartedAt: started.UTC(), FinishedAt: finished.UTC(), Hops: hops,
	}
	if lic.Exempt {
		rec.License, rec.LicenseExemptWhy = audit.ExerciseLicenseExempt, lic.Why
	} else {
		rec.License, rec.LicenseDrillID = audit.ExerciseLicenseDrill, lic.DrillID
	}
	return rec, true
}
