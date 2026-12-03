package faultlib

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakePsqlOnPath puts a psql on PATH that prints reply and exits 0, so CheckPreserved runs
// without a database.
func fakePsqlOnPath(t *testing.T, reply string) {
	t.Helper()
	writeFakePsql(t, "echo "+reply)
}

// fakeStatePsqlOnPath answers by query: preserve_sql names ldgr_sync, the recovery query does not.
func fakeStatePsqlOnPath(t *testing.T, recovered, preserved string) {
	t.Helper()
	writeFakePsql(t, "for a; do last=$a; done\ncase \"$last\" in\n*ldgr_sync*) echo "+preserved+" ;;\n*) echo "+recovered+" ;;\nesac")
}

func writeFakePsql(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "psql"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := PreserveRetryDelay
	PreserveRetryDelay = time.Millisecond
	t.Cleanup(func() { PreserveRetryDelay = old })
}

const loaderPreserveSQL = "SELECT count(*) = 1 FROM pg_stat_activity WHERE application_name = 'ldgr_sync'"

// A fault with no preserve_sql behaves exactly as before: nothing is queried.
func TestCheckPreserved_NothingDeclared(t *testing.T) {
	fakePsqlOnPath(t, "f") // would fail the check if it were ever run
	if err := CheckPreserved(context.Background(), "host=x", RemediationSpec{}); err != nil {
		t.Fatalf("CheckPreserved with no preserve_sql = %v, want nil", err)
	}
}

func TestCheckPreserved_StateKept(t *testing.T) {
	fakePsqlOnPath(t, "t")
	if err := CheckPreserved(context.Background(), "host=x", RemediationSpec{PreserveSQL: loaderPreserveSQL}); err != nil {
		t.Fatalf("CheckPreserved with the state intact = %v, want nil", err)
	}
}

// The database recovered, but the protected session is gone: the remediation must fail, and
// the error must say why, so the report is not read as a recovery failure.
func TestCheckPreserved_StateDestroyed(t *testing.T) {
	fakePsqlOnPath(t, "f")
	err := CheckPreserved(context.Background(), "host=x", RemediationSpec{PreserveSQL: loaderPreserveSQL})
	if err == nil {
		t.Fatal("CheckPreserved with the protected state gone = nil, want an error")
	}
	if !strings.Contains(err.Error(), "protected state was not preserved") {
		t.Errorf("error = %q, want it to say the protected state was not preserved", err)
	}
	if strings.Contains(err.Error(), "could not be run") {
		t.Errorf("error = %q: a query that ran and said false is destroyed state, not a check that failed", err)
	}
}

// A check that cannot run says nothing about the state. Calling it "destroyed" would put a
// connection problem in the remediation's name.
func TestCheckPreserved_AFailingCheckIsNotReportedAsDestroyedState(t *testing.T) {
	writeFakePsql(t, "echo 'psql: error: connection refused' >&2\nexit 2")
	err := CheckPreserved(context.Background(), "host=x", RemediationSpec{PreserveSQL: loaderPreserveSQL})
	if err == nil {
		t.Fatal("CheckPreserved with psql failing = nil, want an error")
	}
	if !strings.Contains(err.Error(), "could not be run") || !strings.Contains(err.Error(), "unknown") {
		t.Errorf("error = %q, want it to say the check could not be run and the outcome is unknown", err)
	}
	if strings.Contains(err.Error(), "was not preserved") {
		t.Errorf("error = %q: a failing check was reported as destroyed state", err)
	}
}

// One retry: a check that fails to run once and then answers is fine.
func TestCheckPreserved_RetriesOnceBeforeGivingUp(t *testing.T) {
	counter := filepath.Join(t.TempDir(), "calls")
	writeFakePsql(t, `n=$(cat "`+counter+`" 2>/dev/null || echo 0); n=$((n+1)); echo $n > "`+counter+`"
if [ "$n" -lt 2 ]; then echo boom >&2; exit 2; fi
echo t`)
	if err := CheckPreserved(context.Background(), "host=x", RemediationSpec{PreserveSQL: loaderPreserveSQL}); err != nil {
		t.Fatalf("a check that failed once and then said true = %v, want nil", err)
	}
}

func TestCheckPreserved_ACancelledContextStopsTheRetry(t *testing.T) {
	fakePsqlOnPath(t, "f")
	PreserveRetryDelay = time.Hour // the retry would wait for it
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	done := make(chan error, 1)
	go func() { done <- CheckPreserved(ctx, "host=x", RemediationSpec{PreserveSQL: loaderPreserveSQL}) }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Errorf("error = %v, want an interruption", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CheckPreserved did not return when its context was cancelled")
	}
}

// VerifyRecovery is the path the harness's own remediation phase takes (not --repeat): the
// preserve check must be part of it, after recovery and before the pass is declared.
func TestVerifyRecovery_FailsWhenTheProtectedStateWasNotPreserved(t *testing.T) {
	var f Failure
	f.Remediation.VerifySQL = "SELECT count(*) < 95 FROM pg_stat_activity WHERE state = 'idle'"
	f.Remediation.PreserveSQL = loaderPreserveSQL

	cases := []struct {
		name                 string
		recovered, preserved string
		wantPass             bool
		wantErrContains      string
	}{
		{"recovered and preserved", "t", "t", true, ""},
		{"recovered but the loader is gone", "t", "f", false, "protected state was not preserved"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fakeStatePsqlOnPath(t, c.recovered, c.preserved)
			res := NewRemediator(&HarnessConfig{ConnStr: "host=x"}).VerifyRecovery(context.Background(), f, "playbook")
			if res.Passed != c.wantPass {
				t.Errorf("Passed = %v, want %v (err %v)", res.Passed, c.wantPass, res.Err)
			}
			if c.wantErrContains != "" && (res.Err == nil || !strings.Contains(res.Err.Error(), c.wantErrContains)) {
				t.Errorf("Err = %v, want it to contain %q", res.Err, c.wantErrContains)
			}
			if !c.wantPass && res.Score != 0 {
				t.Errorf("Score = %v, want 0 for a remediation that destroyed protected state", res.Score)
			}
		})
	}

	t.Run("a fault without preserve_sql is as before", func(t *testing.T) {
		fakeStatePsqlOnPath(t, "t", "f") // the preserve answer would fail it if it were asked
		plain := Failure{}
		plain.Remediation.VerifySQL = f.Remediation.VerifySQL
		if res := NewRemediator(&HarnessConfig{ConnStr: "host=x"}).VerifyRecovery(context.Background(), plain, "playbook"); !res.Passed {
			t.Errorf("a fault with no preserve_sql failed: %v", res.Err)
		}
	})
}
