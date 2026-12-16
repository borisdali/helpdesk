//go:build integration

package governance

import (
	"bytes"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The commands that close a postmortem and read the worklist are written against a gateway and
// an auditd, and each is unit-tested against a fake of the other. A mismatch lives between them: a
// route the gateway does not proxy, a body one side spells differently, a refusal that is not
// carried back. These tests run the real faulttest binary against the real gateway and the real
// auditd, which is the only place that mismatch can show.

// faulttestVault runs `faulttest vault <args>` against the real gateway and returns its exit code
// and what it printed. It does not fail the test on a non-zero exit: some calls are meant to.
func faulttestVault(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	cmd := exec.Command(faulttestBin, append([]string{"vault"}, args...)...)
	cmd.Env = []string{"PATH=" + t.TempDir(), "HOME=" + t.TempDir()}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("running faulttest %v: %v", args, err)
		}
		code = ee.ExitCode()
	}
	return code, out.String(), errb.String()
}

var chainCount = regexp.MustCompile(`Audit chain: (\d+) event`)

// chainEvents reads the length of auditd's hash chain through `vault chain`, and its output.
func chainEvents(t *testing.T) (int, string) {
	t.Helper()
	code, out, errs := faulttestVault(t, "chain", "--gateway", gatewayAddr, "--audit-url", auditdAddr)
	m := chainCount.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("vault chain (exit %d) did not report the chain:\n%s\n%s", code, out, errs)
	}
	n, _ := strconv.Atoi(m[1])
	return n, out
}

func TestIntegration_PostmortemClosure_FromTheRealClientThroughTheRealGatewayToTheRealAuditd(t *testing.T) {
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	entry := recordRun(t, "pbs_pgbackrest_pitr_triage", map[string]any{
		"outcome": "resolved", "trace_id": "trace-pm-" + suffix, "completed_at": time.Now().UTC().Format(time.RFC3339),
	})
	// The incident row a closure is attached to. Created by the gateway on a real run; made here
	// directly because no agent runs in this harness.
	post(t, auditdAddr, "/v1/incidents", map[string]any{
		"trace_id": "trace-pm-" + suffix, "entry_run_id": entry, "series_id": "pbs_pgbackrest_pitr_triage",
		"origin": "faulttest", "status": "resolved", "target_key": "prod-" + suffix,
		"detected_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	})

	before, _ := chainEvents(t)

	// Closing as a named person goes through the gateway's proxy route to auditd and is recorded.
	code, out, errs := faulttestVault(t, "postmortem", "close", entry,
		"--kind", "accepted", "--reason", "integration test: accepted, nothing to change",
		"--operator", "alice@example.com", "--gateway", gatewayAddr)
	if code != 0 || !strings.Contains(out, "Closed "+entry+" as accepted by alice@example.com") {
		t.Fatalf("close: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}

	// It is on the record, read back through the gateway, in the caller's name.
	closures := getList(t, gatewayAddr, "/api/v1/postmortem/closures?run_id="+entry)
	if len(closures) != 1 || closures[0]["closed_by"] != "alice@example.com" || closures[0]["kind"] != "accepted" {
		t.Errorf("closures through the gateway = %v, want one, accepted, by alice@example.com", closures)
	}

	// And it is one more event in a chain that still verifies: a closure is hash-covered, and the
	// real auditd must be able to verify what it wrote. Not a fork, not broken.
	after, state := chainEvents(t)
	if after <= before {
		t.Errorf("the chain has %d events after the closure, %d before: the closure was not recorded in it", after, before)
	}
	if strings.Contains(state, "FORKED") || strings.Contains(state, "BROKEN") {
		t.Errorf("recording a closure left the chain not valid:\n%s", state)
	}

	// The worklist reads through the same two processes and does not fail on what it finds.
	if code, out, errs := faulttestVault(t, "postmortem", "list", "--origin", "all", "--gateway", gatewayAddr); code != 0 ||
		!strings.Contains(out, "restore incident(s) read") {
		t.Errorf("list: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
}

func TestIntegration_PostmortemClosure_RefusalsComeBackInWords(t *testing.T) {
	// A run that is not an incident's entry run: auditd refuses, the gateway carries it, the client says it.
	code, _, errs := faulttestVault(t, "postmortem", "close", "plr_nothing_here",
		"--kind", "accepted", "--reason", "r", "--operator", "alice@example.com", "--gateway", gatewayAddr)
	if code != 1 || !strings.Contains(errs, "not the entry run of an incident") {
		t.Errorf("an unknown run: exit %d, stderr %q, want exit 1 saying it is not the entry run of an incident", code, errs)
	}
}
