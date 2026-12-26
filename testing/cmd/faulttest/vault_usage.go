package main

import (
	"fmt"
	"sort"
	"strings"

	"helpdesk/internal/audit"
)

// What each hop of an incident used and what ran it (audit.RunUsage), as the vault shows it. Three rules govern every line here:
//   - a hop with no usage on record says so; it never reads as a hop that used nothing;
//   - tokens the model did not report are "not reported", never 0;
//   - a run that more than one model or build worked on says so, because a comparison of playbook versions must refuse it.

// notRecordedUsage is what is said of a hop nothing was reported for.
const notRecordedUsage = "not recorded (an agent built before v0.37, or one that did not report)"

// thousands writes a count with separators: 1540 is "1,540".
func thousands(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		return "-" + s
	}
	return s
}

func plural(n int64, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// usageText is one hop's usage on one line: the model, the agent's build, the calls and the tokens.
func usageText(u *audit.RunUsage) string {
	if u == nil {
		return notRecordedUsage
	}
	model := u.ModelName
	if model == "" {
		model = "model not named"
	}
	if u.ModelVendor != "" {
		model += " (" + u.ModelVendor + ")"
	}
	parts := []string{model}
	if u.AgentBuild != "" {
		parts = append(parts, "agent "+u.AgentBuild)
	}
	if u.LLMCalls > 0 {
		parts = append(parts, plural(u.LLMCalls, "LLM call"))
	}
	if u.UsageReported {
		parts = append(parts, fmt.Sprintf("%s tokens (%s in, %s out)", thousands(u.TotalTokens()), thousands(u.InputTokens), thousands(u.OutputTokens)))
	} else {
		parts = append(parts, "tokens not reported by the model")
	}
	s := strings.Join(parts, " · ")
	if u.MixedModels {
		s += "  [MIXED: more than one model or build reported for this run]"
	}
	return s
}

// usageShort is the part of a hop's usage a timeline line has room for: the model, the build and the tokens. "" when none is on
// record (a timeline says nothing of a hop it has nothing for; the deep-dive says "not recorded").
func usageShort(u *audit.RunUsage) string {
	if u == nil {
		return ""
	}
	s := blankOr(u.ModelName, "model not named")
	if u.AgentBuild != "" {
		s += " " + u.AgentBuild
	}
	if u.UsageReported {
		s += ", " + thousands(u.TotalTokens()) + " tokens"
	} else {
		s += ", tokens not reported"
	}
	if u.MixedModels {
		s += " [MIXED]"
	}
	return s
}

// usageTotals sums an incident's hops: the tokens of those that reported them, and which models ran which hops. "" when there are
// no hops. A hop that did not report, or reported no token counts, is counted apart, and the total says it is of the others only.
func usageTotals(usages []*audit.RunUsage) string {
	if len(usages) == 0 {
		return ""
	}
	var in, out int64
	counted, recorded := 0, 0
	models := map[string]int{}
	mixed := false
	for _, u := range usages {
		if u == nil {
			continue
		}
		recorded++
		models[blankOr(u.ModelName, "model not named")]++
		mixed = mixed || u.MixedModels
		if u.UsageReported {
			counted++
			in += u.InputTokens
			out += u.OutputTokens
		}
	}
	if recorded == 0 {
		return fmt.Sprintf("not recorded for any of the %s", plural(int64(len(usages)), "hop"))
	}
	var names []string
	for m := range models {
		names = append(names, m)
	}
	sort.Strings(names)
	for i, m := range names {
		if models[m] > 1 || len(names) > 1 {
			names[i] = fmt.Sprintf("%s ×%d", m, models[m])
		}
	}
	var s string
	if counted == 0 {
		s = "tokens not reported by any hop"
	} else {
		s = fmt.Sprintf("%s tokens (%s in, %s out)", thousands(in+out), thousands(in), thousands(out))
		if counted < len(usages) {
			s += fmt.Sprintf(", of %d of %d hops: the others did not report", counted, len(usages))
		} else {
			s += fmt.Sprintf(" across %s", plural(int64(len(usages)), "hop"))
		}
	}
	s += "; ran by " + strings.Join(names, ", ")
	if mixed {
		s += "  [a hop was worked on by more than one model or build]"
	}
	return s
}

// narrativeUsages are the usages of an incident's hops in the order they ran, with nil for a hop nothing was reported for.
func narrativeUsages(n *incidentNarrative) []*audit.RunUsage {
	out := []*audit.RunUsage{n.Triage.Usage}
	for _, e := range n.Escalations {
		out = append(out, e.Usage)
	}
	if n.Remediation != nil {
		out = append(out, n.Remediation.Usage)
	}
	return out
}
