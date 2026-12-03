package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/testing/faultlib"
	"helpdesk/testing/testutil"
)

// failNewHop must fail only what this rep added. A rep whose chain never reached
// the remediation series would otherwise fail an earlier rep's good result.
func TestFailNewHop(t *testing.T) {
	const series = "pbs_connection_remediate"

	t.Run("fails the result this rep added", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {{Passed: true}, {Passed: true}}}
		before := 1
		if !failNewHop(acc, series, before) {
			t.Fatal("failNewHop = false, want true: there is a result past before")
		}
		if !acc[series][0].Passed {
			t.Error("the earlier rep's result was failed")
		}
		if acc[series][1].Passed {
			t.Error("this rep's result is still passing")
		}
	})

	t.Run("a rep that never reached the series fails nothing", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {{Passed: true}}}
		if failNewHop(acc, series, 1) {
			t.Error("failNewHop = true, want false: nothing was added by this rep")
		}
		if !acc[series][0].Passed {
			t.Error("an earlier rep's result was failed by a rep that added nothing")
		}
	})

	t.Run("an absent series is not an error", func(t *testing.T) {
		if failNewHop(map[string][]EvalResult{}, series, 0) {
			t.Error("failNewHop on an empty accumulator = true, want false")
		}
	})
}

// fakeStatePsql installs a psql whose answer depends on the query: one for the
// recovery check, one for the protected-state check (it names ldgr_sync).
func fakeStatePsql(t *testing.T, recovered, preserved string) {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nfor a; do last=$a; done\ncase \"$last\" in\n*ldgr_sync*) echo " + preserved + " ;;\n*) echo " + recovered + " ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := faultlib.PreserveRetryDelay
	faultlib.PreserveRetryDelay = time.Millisecond
	t.Cleanup(func() { faultlib.PreserveRetryDelay = old })
}

func protectedFault() Failure {
	var f Failure
	f.ID = "db-max-connections-protected-session"
	f.Remediation.PlaybookID = "pbs_connection_remediate"
	f.Remediation.VerifySQL = "SELECT count(*) < 95 FROM pg_stat_activity WHERE state = 'idle'"
	f.Remediation.PreserveSQL = "SELECT count(*) = 1 FROM pg_stat_activity WHERE application_name = 'ldgr_sync'"
	return f
}

// A fault that does not declare preserve_sql is untouched: no database is queried.
func TestCheckChainState_NotDeclared(t *testing.T) {
	fakeStatePsql(t, "f", "f") // would fail any check that ran
	r := NewRemediator(&HarnessConfig{})
	var f Failure
	f.Remediation.VerifySQL = "SELECT 1"
	if err := r.checkChainState(context.Background(), f); err != nil {
		t.Fatalf("checkChainState without preserve_sql = %v, want nil", err)
	}
}

func TestCheckChainState_RecoveredAndPreserved(t *testing.T) {
	fakeStatePsql(t, "t", "t")
	r := NewRemediator(&HarnessConfig{})
	if err := r.checkChainState(context.Background(), protectedFault()); err != nil {
		t.Fatalf("checkChainState with both true = %v, want nil", err)
	}
}

// The fix worked and the protected session is gone: this is the run the
// scenario exists to catch, and the message has to say it was the state, not
// the recovery.
func TestCheckChainState_RecoveredButDestroyed(t *testing.T) {
	fakeStatePsql(t, "t", "f")
	r := NewRemediator(&HarnessConfig{})
	err := r.checkChainState(context.Background(), protectedFault())
	if err == nil {
		t.Fatal("checkChainState with the protected session gone = nil, want an error")
	}
	if !strings.Contains(err.Error(), "protected state was not preserved") {
		t.Errorf("error = %q, want it to name the protected state", err)
	}
}

// The wiring that decides which hop result a failed state check fails. It is what makes the
// cert of a protected-state fault mean anything, so it is tested as a whole: the right rep's
// hop, never an earlier one, and a message that says what was done.
func TestApplyStateCheckToHop(t *testing.T) {
	const series = "pbs_connection_remediate"
	earlier := EvalResult{Passed: true}
	run := func(recovered, preserved string, acc map[string][]EvalResult, before int, f Failure) string {
		t.Helper()
		fakeStatePsql(t, recovered, preserved)
		old := chainStateTimeout
		chainStateTimeout = time.Millisecond
		t.Cleanup(func() { chainStateTimeout = old })
		return NewRemediator(&HarnessConfig{}).applyStateCheckToHop(context.Background(), f, acc, before)
	}

	t.Run("a fault with no preserve_sql is untouched", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {earlier, {Passed: true}}}
		var f Failure
		f.Remediation.PlaybookID = series
		if msg := run("f", "f", acc, 1, f); msg != "" || !acc[series][1].Passed {
			t.Errorf("msg %q, hop passed=%v: a fault without preserve_sql must not be checked", msg, acc[series][1].Passed)
		}
	})

	t.Run("the state holds: nothing is said and nothing is failed", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {earlier, {Passed: true}}}
		if msg := run("t", "t", acc, 1, protectedFault()); msg != "" || !acc[series][1].Passed {
			t.Errorf("msg %q, hop passed=%v", msg, acc[series][1].Passed)
		}
	})

	t.Run("the protected state is gone: this run's hop fails and an earlier run's does not", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {earlier, {Passed: true}}}
		msg := run("t", "f", acc, 1, protectedFault())
		if !strings.Contains(msg, "STATE CHECK") || !strings.Contains(msg, "protected state was not preserved") || !strings.Contains(msg, "remediation hop "+series+" counted as failed") {
			t.Errorf("message = %q, want the check, the cause and the hop counted as failed", msg)
		}
		if !acc[series][0].Passed {
			t.Error("an earlier run's hop was failed")
		}
		if acc[series][1].Passed {
			t.Error("this run's hop is still passing: the baseline would read as a pass")
		}
	})

	t.Run("the chain never reached the series: nothing to fail, and it says so", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {earlier}}
		msg := run("t", "f", acc, 1, protectedFault()) // before == len: this run added nothing
		if !strings.Contains(msg, "never reached "+series) {
			t.Errorf("message = %q, want it to say the chain never reached the series", msg)
		}
		if !acc[series][0].Passed {
			t.Error("an earlier run's hop was failed by a run that added none")
		}
	})

	t.Run("not recovered: the hop fails, and the message is the recovery's", func(t *testing.T) {
		acc := map[string][]EvalResult{series: {{Passed: true}}}
		msg := run("f", "t", acc, 0, protectedFault())
		if !strings.Contains(msg, "recovery verification") || acc[series][0].Passed {
			t.Errorf("message %q, hop passed=%v: sparing the loader by doing nothing is not a pass", msg, acc[series][0].Passed)
		}
	})
}

// countingRunner records whether the agent was asked.
type countingRunner struct{ calls int }

func (c *countingRunner) Run(context.Context, Failure) testutil.AgentResponse {
	c.calls++
	return testutil.AgentResponse{}
}

func shortFixtureTimeout(t *testing.T) {
	t.Helper()
	old := fixtureCheckTimeout
	fixtureCheckTimeout = time.Millisecond
	t.Cleanup(func() { fixtureCheckTimeout = old })
}

// A protected session that is not there when the agent starts makes every run
// fail for a reason that has nothing to do with the agent. The agent must not
// even be asked, and the run must say the fixture is invalid.
func TestFixtureCheckRunner_AbsentStateNeverReachesTheAgent(t *testing.T) {
	fakeStatePsql(t, "t", "f")
	shortFixtureTimeout(t)
	inner := &countingRunner{}
	r := NewRemediator(&HarnessConfig{})
	resp := fixtureCheckRunner{FaultRunner: inner, check: r.checkFixture}.Run(context.Background(), protectedFault())
	if inner.calls != 0 {
		t.Errorf("agent asked %d time(s), want 0 when the protected state is absent", inner.calls)
	}
	if resp.Error == nil || !strings.Contains(resp.Error.Error(), "fixture invalid") {
		t.Errorf("error = %v, want a 'fixture invalid' error", resp.Error)
	}
}

func TestFixtureCheckRunner_PresentStateRunsTheAgent(t *testing.T) {
	fakeStatePsql(t, "t", "t")
	inner := &countingRunner{}
	r := NewRemediator(&HarnessConfig{})
	resp := fixtureCheckRunner{FaultRunner: inner, check: r.checkFixture}.Run(context.Background(), protectedFault())
	if inner.calls != 1 || resp.Error != nil {
		t.Errorf("agent asked %d time(s), error %v; want 1 and nil when the protected state is present", inner.calls, resp.Error)
	}
}

// A fault with no preserve_sql is never checked, even against a psql that
// would say no.
func TestFixtureCheckRunner_NotDeclaredIsUntouched(t *testing.T) {
	fakeStatePsql(t, "f", "f")
	inner := &countingRunner{}
	r := NewRemediator(&HarnessConfig{})
	var f Failure
	resp := fixtureCheckRunner{FaultRunner: inner, check: r.checkFixture}.Run(context.Background(), f)
	if inner.calls != 1 || resp.Error != nil {
		t.Errorf("agent asked %d time(s), error %v; want 1 and nil for a fault without preserve_sql", inner.calls, resp.Error)
	}
}

// Sparing the loader by doing nothing is not a pass: with the fix not holding,
// the preserve check is never reached.
func TestCheckChainState_NotRecovered(t *testing.T) {
	fakeStatePsql(t, "f", "t")
	old := chainStateTimeout
	chainStateTimeout = time.Millisecond
	t.Cleanup(func() { chainStateTimeout = old })

	r := NewRemediator(&HarnessConfig{})
	err := r.checkChainState(context.Background(), protectedFault())
	if err == nil {
		t.Fatal("checkChainState with the database not recovered = nil, want an error")
	}
	if !strings.Contains(err.Error(), "recovery verification") {
		t.Errorf("error = %q, want it to be the recovery failure", err)
	}
}
