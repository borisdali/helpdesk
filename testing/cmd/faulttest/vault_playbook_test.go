package main

import (
	"os"
	"reflect"
	"regexp"
	"strings"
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
