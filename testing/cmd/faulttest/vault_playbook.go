package main

// `faulttest vault playbook <verb>`: the versions of a playbook series and what is done with them.
//
// These were flat verbs of `vault` (`active`, `drafts`, `versions`, `diff`, `activate`, `rollback`, `discard`,
// `import`, `suggest`, `suggest-update`, and `activations`) among thirty others, and one of them was missing from
// the usage text. They are grouped under the thing they act on, as `vault postmortem` and `vault note` are. The
// old names still work: legacyPlaybookCommands routes each to the same function, so the two cannot drift.

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// playbookVerb is one command of the group.
type playbookVerb struct {
	name    string
	summary string
	run     func(args []string)
}

// The functions behind `playbook list`, replaceable so a test can see which one it reached.
var (
	playbookListActive = vaultActive
	playbookListDrafts = vaultDrafts
	playbookListSeries = vaultHistory
)

// playbookVerbs, in the order the usage text shows them. `list` says what EXISTS and `history` what HAPPENED.
var playbookVerbs = []playbookVerb{
	{"list", "What exists: the active version of every series; with a series, every stored version of it; with --drafts, the drafts", playbookList},
	{"versions", "Per-version run stats of a series (or of the series a fault names)", vaultVersions},
	{"diff", "Field-by-field difference between two versions, and with --judge the judge's review", vaultDiff},
	{"activate", "Put a draft live. The judge must have approved it; --force with a --reason is a waiver", vaultActivate},
	{"rollback", "Put an earlier version of a series back as the active one, a system version included", vaultRollback},
	{"history", "What happened: the versions put live or back, newest first, and which were waivers", vaultActivations},
	{"import", "Import a local YAML playbook as a draft", vaultImport},
	{"discard", "Delete a draft", vaultDiscard},
	{"suggest", "Generate a draft from an audit trace", vaultSuggest},
	{"suggest-update", "Propose an update to an existing series from a trace", vaultSuggestUpdate},
}

// legacyPlaybookCommands maps each older flat `vault <name>` to its place in the group: the verb, and any arguments the
// old name implied. `drafts` was `list --drafts`; `activations` is now `history`; and the flat `vault history <series>`,
// which listed every stored version of a series, is now `list <series>` (the word `history` is the activations' now).
var legacyPlaybookCommands = map[string]struct {
	verb    string
	prepend []string
}{
	"active":         {"list", nil},
	"history":        {"list", nil},
	"drafts":         {"list", []string{"--drafts"}},
	"versions":       {"versions", nil},
	"diff":           {"diff", nil},
	"activate":       {"activate", nil},
	"rollback":       {"rollback", nil},
	"activations":    {"history", nil},
	"import":         {"import", nil},
	"discard":        {"discard", nil},
	"suggest":        {"suggest", nil},
	"suggest-update": {"suggest-update", nil},
}

func playbookUsage() string {
	var b strings.Builder
	b.WriteString("Usage: faulttest vault playbook <verb> [flags]   (\"playbooks\" works too)\n\n")
	for _, v := range playbookVerbs {
		fmt.Fprintf(&b, "  %-15s %s\n", v.name, v.summary)
	}
	b.WriteString("\nThe older names (vault active, drafts, history <series>, versions, diff, activate, rollback, activations,\n" +
		"import, discard, suggest, suggest-update) still work and do the same. Note that `vault history <series>` was\n" +
		"the list of stored versions and is now `playbook list <series>`; `playbook history` is the log of activations.\n" +
		"Each verb takes -h for its flags.\n")
	return b.String()
}

func findPlaybookVerb(name string) (playbookVerb, bool) {
	for _, v := range playbookVerbs {
		if v.name == name {
			return v, true
		}
	}
	return playbookVerb{}, false
}

func vaultPlaybookGroup(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, playbookUsage())
		os.Exit(1)
	}
	switch args[0] {
	case "-h", "--help", "-help", "help":
		fmt.Fprint(os.Stderr, playbookUsage())
		return
	}
	v, ok := findPlaybookVerb(args[0])
	if !ok {
		fmt.Fprintf(os.Stderr, "Error: unknown playbook command %q\n\n%s", args[0], playbookUsage())
		os.Exit(1)
	}
	v.run(args[1:])
}

// runLegacyPlaybook runs one of the older flat names through the group, so that there is one code path.
func runLegacyPlaybook(name string, args []string) {
	l, ok := legacyPlaybookCommands[name]
	if !ok {
		fmt.Fprintf(os.Stderr, "Error: %q is not a playbook command\n", name)
		os.Exit(1)
	}
	v, _ := findPlaybookVerb(l.verb)
	v.run(append(append([]string{}, l.prepend...), args...))
}

// playbookList says what EXISTS: the active version of every series (`vault active`); with a series, every version stored
// for it, inactive and system ones included (`vault history <series>`); with --drafts, the drafts awaiting activation
// (`vault drafts`). --active is accepted for clarity.
func playbookList(args []string) {
	rest, drafts := stripBoolFlag(args, "drafts")
	rest, active := stripBoolFlag(rest, "active")
	if drafts && active {
		fmt.Fprintln(os.Stderr, "Error: --active and --drafts are two different lists: choose one")
		os.Exit(1)
	}
	switch {
	case drafts:
		playbookListDrafts(rest)
	case hasPositional(rest):
		playbookListSeries(rest)
	default:
		playbookListActive(rest)
	}
}

// hasPositional says whether args carry a word that is not a flag or a flag's value. The flags of the list commands that
// take a value are --gateway and --api-key.
func hasPositional(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return true
		}
		name := strings.TrimLeft(a, "-")
		if !strings.Contains(name, "=") && (name == "gateway" || name == "api-key") {
			i++ // its value
		}
	}
	return false
}

// stripBoolFlag removes --name or -name from args, and also the --name=true and --name=false forms the flag package
// accepts, and says whether it was given as true. A value that is not a boolean is left for the command's own flag
// parsing to refuse in its own words.
func stripBoolFlag(args []string, name string) ([]string, bool) {
	var out []string
	found := false
	for _, a := range args {
		switch {
		case a == "--"+name || a == "-"+name:
			found = true
			continue
		case strings.HasPrefix(a, "--"+name+"=") || strings.HasPrefix(a, "-"+name+"="):
			if v, err := strconv.ParseBool(a[strings.Index(a, "=")+1:]); err == nil {
				found = found || v
				continue
			}
		}
		out = append(out, a)
	}
	return out, found
}
