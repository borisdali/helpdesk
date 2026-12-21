package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// The group `vault playbook <verb>` and the older flat names (`vault activate`, `vault active`, ...) must be one code path: if
// they could drift, a fix to one would not reach the other.

// legacyNamesInTheDispatcher reads, from the source of cmdVault, the names it hands to runLegacyPlaybook.
func legacyNamesInTheDispatcher(t *testing.T) []string {
	t.Helper()
	src, err := os.ReadFile("vault.go")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\tcase ((?:"[a-z-]+"(?:, )?)+):\n\t\t//[^\n]*\n\t\trunLegacyPlaybook\(`).FindStringSubmatch(string(src))
	if m == nil {
		t.Fatal("the dispatcher's case for runLegacyPlaybook was not found in vault.go: the pattern no longer matches the source")
	}
	var names []string
	for _, q := range regexp.MustCompile(`"([a-z-]+)"`).FindAllStringSubmatch(m[1], -1) {
		names = append(names, q[1])
	}
	return names
}

func TestLegacyPlaybookCommands_AreExactlyTheNamesTheDispatcherRoutes(t *testing.T) {
	routed := map[string]bool{}
	for _, n := range legacyNamesInTheDispatcher(t) {
		routed[n] = true
		if _, ok := legacyPlaybookCommands[n]; !ok {
			t.Errorf("the dispatcher routes %q to runLegacyPlaybook but legacyPlaybookCommands has no entry for it", n)
		}
	}
	for n, l := range legacyPlaybookCommands {
		if !routed[n] {
			t.Errorf("legacyPlaybookCommands has %q but the dispatcher does not route it: `vault %s` would be unknown", n, n)
		}
		if _, ok := findPlaybookVerb(l.verb); !ok {
			t.Errorf("%q maps to the verb %q, which the group does not have", n, l.verb)
		}
	}
	// Every verb of the group is reachable by its older name too, so nothing exists only in the new form by accident,
	// except `history`, which is the log of activations and was `activations`.
	reached := map[string]bool{}
	for _, l := range legacyPlaybookCommands {
		reached[l.verb] = true
	}
	for _, v := range playbookVerbs {
		if !reached[v.name] {
			t.Errorf("the verb %q has no older name routed to it", v.name)
		}
	}
}

// Each older name reaches the same function as its verb, with the arguments it implied and the caller's after them.
func TestRunLegacyPlaybook_ReachesTheVerbWithTheImpliedArguments(t *testing.T) {
	var gotVerb string
	var gotArgs []string
	saved := make([]func([]string), len(playbookVerbs))
	for i := range playbookVerbs {
		saved[i] = playbookVerbs[i].run
		name := playbookVerbs[i].name
		playbookVerbs[i].run = func(args []string) { gotVerb, gotArgs = name, args }
	}
	t.Cleanup(func() {
		for i := range playbookVerbs {
			playbookVerbs[i].run = saved[i]
		}
	})
	for old, l := range legacyPlaybookCommands {
		gotVerb, gotArgs = "", nil
		runLegacyPlaybook(old, []string{"pbs_x", "--gateway", "http://g"})
		want := append(append([]string{}, l.prepend...), "pbs_x", "--gateway", "http://g")
		if gotVerb != l.verb || !reflect.DeepEqual(gotArgs, want) {
			t.Errorf("vault %s reached %q with %v, want %q with %v", old, gotVerb, gotArgs, l.verb, want)
		}
	}
	// And the group itself reaches the same verb.
	gotVerb, gotArgs = "", nil
	vaultPlaybookGroup([]string{"activate", "pb_1", "--reason", "r"})
	if gotVerb != "activate" || !reflect.DeepEqual(gotArgs, []string{"pb_1", "--reason", "r"}) {
		t.Errorf("vault playbook activate reached %q with %v", gotVerb, gotArgs)
	}
}

// `list` says what exists: the active versions, a series' stored versions, or the drafts.
func TestPlaybookList_ChoosesWhatToList(t *testing.T) {
	var which string
	var rest []string
	oa, od, os_ := playbookListActive, playbookListDrafts, playbookListSeries
	playbookListActive = func(a []string) { which, rest = "active", a }
	playbookListDrafts = func(a []string) { which, rest = "drafts", a }
	playbookListSeries = func(a []string) { which, rest = "series", a }
	t.Cleanup(func() { playbookListActive, playbookListDrafts, playbookListSeries = oa, od, os_ })

	for _, c := range []struct {
		args []string
		want string
		rest []string
	}{
		{nil, "active", nil},
		{[]string{"--active"}, "active", nil},
		{[]string{"--gateway", "http://g", "--api-key", "k"}, "active", []string{"--gateway", "http://g", "--api-key", "k"}},
		{[]string{"--gateway=http://g"}, "active", []string{"--gateway=http://g"}},
		{[]string{"--drafts"}, "drafts", nil},
		{[]string{"--gateway", "http://g", "--drafts"}, "drafts", []string{"--gateway", "http://g"}},
		{[]string{"pbs_x"}, "series", []string{"pbs_x"}},
		// A series named after a flag with a value: the value is not the series.
		{[]string{"--gateway", "http://g", "pbs_x"}, "series", []string{"--gateway", "http://g", "pbs_x"}},
		{[]string{"pbs_x", "--gateway", "http://g"}, "series", []string{"pbs_x", "--gateway", "http://g"}},
	} {
		which, rest = "", nil
		playbookList(c.args)
		if which != c.want || !reflect.DeepEqual(rest, c.rest) {
			t.Errorf("playbook list %v reached %q with %v, want %q with %v", c.args, which, rest, c.want, c.rest)
		}
	}
}

func TestPlaybookUsage_NamesEveryVerbAndTheRenamedOnes(t *testing.T) {
	u := playbookUsage()
	for _, v := range playbookVerbs {
		if !strings.Contains(u, "  "+v.name+" ") {
			t.Errorf("the usage lacks the verb %q:\n%s", v.name, u)
		}
	}
	// The two that changed meaning are said, because someone with the old habit will look for them.
	for _, want := range []string{"history <series>", "playbook list <series>", "playbook history", "log of activations"} {
		if !strings.Contains(u, want) {
			t.Errorf("the usage should explain the rename, lacking %q:\n%s", want, u)
		}
	}
}

// --drafts=true and --drafts=false are valid forms of a Go flag; they must not be mistaken for a series or an unknown flag.
func TestStripBoolFlag_AcceptsTheEqualsForms(t *testing.T) {
	for _, c := range []struct {
		args []string
		want bool
		rest []string
	}{
		{[]string{"--drafts"}, true, nil},
		{[]string{"-drafts"}, true, nil},
		{[]string{"--drafts=true"}, true, nil},
		{[]string{"--drafts=1"}, true, nil},
		{[]string{"--drafts=false"}, false, nil},
		{[]string{"--gateway", "http://g", "--drafts=true"}, true, []string{"--gateway", "http://g"}},
		// Not a boolean: left for the command's own flag parsing to refuse in its words.
		{[]string{"--drafts=maybe"}, false, []string{"--drafts=maybe"}},
		// Another flag that merely starts with the name is not it.
		{[]string{"--drafts-only"}, false, []string{"--drafts-only"}},
	} {
		rest, got := stripBoolFlag(c.args, "drafts")
		if got != c.want || !reflect.DeepEqual(rest, c.rest) {
			t.Errorf("stripBoolFlag(%v) = %v, %v; want %v, %v", c.args, rest, got, c.rest, c.want)
		}
	}
}

// The older names and the group are one code path, so they must also MAKE the same requests and PRINT the same. Wiring
// tests show which function is reached; this shows what a person gets. Run through the real entry point, against a gateway that
// records what it is asked.
func TestPlaybookGroupAndTheOlderNames_MakeTheSameRequestsAndPrintTheSame(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.URL.RequestURI())
		mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/governance/events"):
			w.Write([]byte("[]")) //nolint:errcheck
		case strings.HasPrefix(r.URL.Path, "/api/v1/fleet/playbooks"):
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []map[string]any{ //nolint:errcheck
				{"playbook_id": "pb_live", "series_id": "pbs_x", "version": "1.1", "name": "N", "is_active": true, "source": "system"},
				{"playbook_id": "pb_draft", "series_id": "pbs_x", "version": "1.2", "name": "N", "is_active": false, "source": "generated"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	run := func(args []string) (entryResult, []string) {
		mu.Lock()
		reqs = nil
		mu.Unlock()
		r := runEntry(t, srv.URL, append(append([]string{}, args...), "--gateway", srv.URL, "--api-key", "k")...)
		mu.Lock()
		defer mu.Unlock()
		return r, append([]string{}, reqs...)
	}
	for _, c := range []struct {
		name     string
		new, old []string
		wantReq  string // a request both must make
	}{
		{"the active versions", []string{"playbook", "list"}, []string{"active"}, "active_only=true"},
		{"the drafts", []string{"playbook", "list", "--drafts"}, []string{"drafts"}, "active_only=false"},
		{"the drafts, spelled with =", []string{"playbook", "list", "--drafts=true"}, []string{"drafts"}, "active_only=false"},
		{"a series' stored versions", []string{"playbook", "list", "pbs_x"}, []string{"history", "pbs_x"}, "series_id=pbs_x"},
		{"the log of activations", []string{"playbook", "history"}, []string{"activations"}, "event_type=playbook_activated"},
	} {
		rn, qn := run(c.new)
		ro, qo := run(c.old)
		if rn.panicked() || ro.panicked() {
			t.Errorf("%s: a panic:\n%s\n%s", c.name, rn.stderr, ro.stderr)
			continue
		}
		if rn.code != ro.code || rn.stdout != ro.stdout || rn.stderr != ro.stderr {
			t.Errorf("%s: `vault %s` and `vault %s` differ:\n--- new (exit %d)\n%s%s\n--- old (exit %d)\n%s%s",
				c.name, strings.Join(c.new, " "), strings.Join(c.old, " "), rn.code, rn.stdout, rn.stderr, ro.code, ro.stdout, ro.stderr)
		}
		if !reflect.DeepEqual(qn, qo) || !strings.Contains(strings.Join(qn, "\n"), c.wantReq) {
			t.Errorf("%s: the requests differ or lack %q:\n new: %v\n old: %v", c.name, c.wantReq, qn, qo)
		}
		if rn.code != 0 {
			t.Errorf("%s: exit %d, want 0:\n%s%s", c.name, rn.code, rn.stdout, rn.stderr)
		}
	}
}

// Every `faulttest vault ...` a message tells a person to run must be a command that exists. A rename leaves hints behind
// (about fifteen still name the older flat commands, which work as aliases): this checks that none points nowhere, now and
// after the next rename.
func TestEveryCommandHintNamesACommandThatExists(t *testing.T) {
	top := map[string]bool{}
	for _, s := range vaultSubcommands(t) {
		top[s] = true
	}
	verbs := map[string]bool{}
	for _, v := range playbookVerbs {
		verbs[v.name] = true
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	hint := regexp.MustCompile("faulttest vault (playbooks? )?([a-z][a-z-]*)")
	checked := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			for _, m := range hint.FindAllStringSubmatch(line, -1) {
				checked++
				group, word := strings.TrimSpace(m[1]), m[2]
				switch {
				case group != "" && !verbs[word]:
					t.Errorf("%s:%d: `faulttest vault %s %s`: %q is not a verb of the playbook group", f, i+1, group, word, word)
				case group == "" && !top[word]:
					t.Errorf("%s:%d: `faulttest vault %s`: %q is not a vault command", f, i+1, word, word)
				}
			}
		}
	}
	if checked < 20 {
		t.Errorf("only %d hints were found: the pattern no longer matches how the messages are written", checked)
	}
}

// The real command, in a subprocess: no verb of the group panics on -h, the group answers a missing or an unknown verb in
// words, and `playbooks` is the same as `playbook`.
func TestVaultPlaybookGroup_ThroughTheRealEntryPoint(t *testing.T) {
	url := nothingGateway(t)
	for _, v := range playbookVerbs {
		if r := runEntry(t, url, "playbook", v.name, "-h"); r.panicked() {
			t.Errorf("faulttest vault playbook %s -h panicked:\n%s", v.name, r.stderr)
		}
	}
	if r := runEntry(t, url, "playbook"); r.code != 1 || !strings.Contains(r.stderr, "Usage: faulttest vault playbook") {
		t.Errorf("no verb: exit %d, stderr %q, want exit 1 and the usage", r.code, r.stderr)
	}
	if r := runEntry(t, url, "playbook", "-h"); r.code != 0 || !strings.Contains(r.stderr, "Usage: faulttest vault playbook") {
		t.Errorf("-h: exit %d, stderr %q, want exit 0 and the usage", r.code, r.stderr)
	}
	if r := runEntry(t, url, "playbook", "nonsense"); r.code != 1 || !strings.Contains(r.stderr, `unknown playbook command "nonsense"`) {
		t.Errorf("an unknown verb: exit %d, stderr %q", r.code, r.stderr)
	}
	if r := runEntry(t, url, "playbooks", "nonsense"); r.code != 1 || !strings.Contains(r.stderr, "unknown playbook command") {
		t.Errorf("`playbooks` should be `playbook`: exit %d, stderr %q", r.code, r.stderr)
	}
	if r := runEntry(t, url, "playbook", "list", "--active", "--drafts"); r.code != 1 || !strings.Contains(r.stderr, "choose one") {
		t.Errorf("--active with --drafts: exit %d, stderr %q", r.code, r.stderr)
	}
}
