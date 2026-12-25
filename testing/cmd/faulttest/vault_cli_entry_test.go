package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The entry points of the vault commands read their flags and exit the process, so what they do
// when called is only visible from outside. The parsers and the handlers under them are tested
// directly; these tests run the real `cmdVault` in a subprocess of the test binary and look at
// what a person would see: the exit code and the words. What they catch is the wiring, which is
// where "flag redefined: judge-model" lived: a panic that no parser test could reach because the
// parser was fine and the command that called it was not.

// entryChildEnv carries the arguments to the child process, which is this test binary run again.
const entryChildEnv = "FAULTTEST_TEST_ENTRY_ARGS"

// TestEntryChild is not a test: it is what the subprocess runs. Without the environment variable
// it does nothing, so it passes in an ordinary run.
func TestEntryChild(t *testing.T) {
	raw := os.Getenv(entryChildEnv)
	if raw == "" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		t.Fatal(err)
	}
	cmdVault(args)
}

type entryResult struct {
	code           int
	stdout, stderr string
}

// runEntry runs `faulttest vault <args>` in a subprocess against gateway, with nothing of the
// caller's environment (no real gateway, key or audit address) and a history file of its own.
func runEntry(t *testing.T, gateway string, args ...string) entryResult {
	t.Helper()
	b, _ := json.Marshal(args)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEntryChild$", "-test.count=1")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		entryChildEnv + "=" + string(b),
		"FAULTTEST_GATEWAY_URL=" + gateway,
		"HELPDESK_CLIENT_API_KEY=test-key",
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
		t.Fatalf("%v did not finish in 30s:\n%s%s", args, res.stdout, res.stderr)
	}
	return res
}

// coverageLine is what a test binary built with coverage prints when it exits.
var coverageLine = regexp.MustCompile(`(?m)^coverage: [0-9.]+% of statements.*\n?`)

// withoutTestTrailer removes what the test binary itself prints when the child exits normally: the PASS line, and under `go test
// -cover` (CI runs it so) a "coverage: N% of statements" line whose number differs from one run to the next. Neither is output of
// the command under test, and a test that compares two runs' output must not see them.
func withoutTestTrailer(s string) string {
	s = coverageLine.ReplaceAllString(s, "")
	s = strings.TrimSuffix(s, "PASS\n")
	return s
}

// CI runs the tests with coverage, which makes every re-executed child print a coverage figure that varies between runs; a test that
// compared two children's output failed on it alone (the playbook group against its older names), and passed locally.
func TestWithoutTestTrailer(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"nothing to remove":                  {"Gateway: x\nrows\n", "Gateway: x\nrows\n"},
		"the PASS line":                      {"rows\nPASS\n", "rows\n"},
		"PASS and a coverage line":           {"rows\nPASS\ncoverage: 1.2% of statements\n", "rows\n"},
		"a different coverage figure":        {"rows\nPASS\ncoverage: 11.1% of statements\n", "rows\n"},
		"coverage with a package list":       {"rows\nPASS\ncoverage: 1.1% of statements in ./...\n", "rows\n"},
		"a PASS that is part of a row":       {"PASSED 3\n", "PASSED 3\n"},
		"a PASS line that is not at the end": {"PASS\nrows\n", "PASS\nrows\n"},
	} {
		if got := withoutTestTrailer(c.in); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func (r entryResult) panicked() bool {
	return strings.Contains(r.stderr, "panic:") || strings.Contains(r.stderr, "goroutine ") || strings.Contains(r.stderr, "flag redefined")
}

// vaultSubcommands are the subcommands cmdVault dispatches, read from its source so that a new
// one is covered without anyone remembering to add it here.
func vaultSubcommands(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("vault.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "switch args[0] {")
	if i < 0 {
		t.Fatal("cmdVault's dispatch switch not found in vault.go")
	}
	rest := s[i:]
	if j := strings.Index(rest, "\n\t}\n"); j > 0 {
		rest = rest[:j]
	}
	var subs []string
	for _, m := range regexp.MustCompile(`(?m)^\tcase ((?:"[a-z-]+"(?:, )?)+):`).FindAllStringSubmatch(rest, -1) {
		for _, q := range regexp.MustCompile(`"([a-z-]+)"`).FindAllStringSubmatch(m[1], -1) {
			subs = append(subs, q[1])
		}
	}
	if len(subs) < 20 {
		t.Fatalf("found only %d subcommands in cmdVault (%v): the pattern no longer matches the source", len(subs), subs)
	}
	return subs
}

// A fake gateway that answers nothing: the commands are asked for help or given bad arguments, so
// none should need it, and none may panic when it says 404.
func nothingGateway(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestVaultEntryPoints_NoSubcommandPanicsOnHelpOrWithNoArguments(t *testing.T) {
	url := nothingGateway(t)
	for _, sub := range vaultSubcommands(t) {
		for _, args := range [][]string{{sub, "-h"}, {sub}} {
			r := runEntry(t, url, args...)
			if r.panicked() {
				t.Errorf("faulttest vault %s panicked:\n%s", strings.Join(args, " "), r.stderr)
			}
		}
	}
	// The new subcommands one level down, where the first panic was.
	for _, args := range [][]string{
		{"postmortem", "list", "-h"}, {"postmortem", "close", "-h"}, {"postmortem", "-h"},
		{"postmortem", "list"}, {"postmortem", "close"}, {"chain", "-h"},
		{"learning", "-h"}, {"learning", "--hypothesize", "-h"},
	} {
		if r := runEntry(t, url, args...); r.panicked() {
			t.Errorf("faulttest vault %s panicked:\n%s", strings.Join(args, " "), r.stderr)
		}
	}
}

func TestVaultEntryPoints_BadArgumentsAreRefusedInWordsAndNotWithAPanic(t *testing.T) {
	url := nothingGateway(t)
	for _, c := range []struct {
		name string
		args []string
		want string // in stderr
	}{
		{"close with no operator", []string{"postmortem", "close", "plr_x", "--kind", "accepted", "--reason", "r", "--gateway", url}, "--operator"},
		{"close of a policy with no ref", []string{"postmortem", "close", "plr_x", "--kind", "policy", "--reason", "r", "--operator", "alice@example.com", "--gateway", url}, "give a ref"},
		{"close with a lesson as a kind", []string{"postmortem", "close", "plr_x", "--kind", "lesson", "--reason", "r", "--operator", "alice@example.com", "--gateway", url}, "--lesson"},
		{"a postmortem with no run", []string{"postmortem", "--gateway", url}, "Error:"},
		{"a chain with no audit address", []string{"chain", "--gateway", url}, "--audit-url is required"},
		{"an acknowledgement with no operator", []string{"chain", "acknowledge", "--audit-url", url, "--gateway", url}, "--operator"},
		{"an acknowledgement with no reason", []string{"chain", "acknowledge", "--audit-url", url, "--operator", "alice@example.com", "--gateway", url}, "reason"},
		{"an unknown chain subcommand", []string{"chain", "nonsense", "--audit-url", url, "--gateway", url}, "unknown chain subcommand"},
	} {
		r := runEntry(t, url, c.args...)
		if r.panicked() {
			t.Errorf("%s: panicked:\n%s", c.name, r.stderr)
			continue
		}
		if r.code != 1 || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%s: exit %d, stderr %q, want exit 1 saying %q", c.name, r.code, r.stderr, c.want)
		}
	}
}

// The worklist, end to end through the real entry point: flags in, a table out, exit 0.
func TestVaultEntryPoints_PostmortemListPrintsItsTable(t *testing.T) {
	g := newLoopGateway(t)
	r := runEntry(t, g.Server.URL, "postmortem", "list", "--origin", "all", "--gateway", g.Server.URL, "--api-key", "k")
	if r.panicked() || r.code != 0 {
		t.Fatalf("exit %d:\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{"RUN", "FOLLOW-UP", "plr_b", "restore incident(s) read"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	// A gateway that cannot be reached is an error in words and a failing exit, never an empty list.
	g.Close()
	if gone := runEntry(t, g.Server.URL, "postmortem", "list", "--gateway", g.Server.URL); gone.code != 1 || !strings.Contains(gone.stderr, "reading the incidents") {
		t.Errorf("an unreachable gateway: exit %d, stderr %q, want exit 1 saying the incidents could not be read", gone.code, gone.stderr)
	}
}
