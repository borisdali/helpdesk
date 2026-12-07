package main

// "Hypothesis": the second section beside a number that moved. A model reads the recorded
// changes (vault_learning_changes.go) and the run ids and offers what might explain the
// number, under a fixed label that says it is a hypothesis and not a finding.
//
// The rules it is held to are not in the prompt alone, because a prompt is a request:
//   - It sees only the change set and the figures. It is told nothing else about the system.
//   - Each hypothesis must cite what it rests on, and every citation must be an id the change
//     set or the incident listing actually contains. One that cites nothing, or cites an id
//     that does not exist, is dropped (a model's invented evidence is the failure the
//     fabrication checks exist for), and the output says how many were.
//   - Each must name a test: what would show it right or wrong. A hypothesis that cannot be
//     tested is not worth printing.
//   - It never feeds the loop's verdict or figures. Off unless asked for (--hypothesize).

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"helpdesk/testing/faultlib"
)

// maxHypotheses is how many are kept: more than a few is a list of guesses, not an aid.
const maxHypotheses = 3

// hypothesisLabel is printed above every hypothesis, unchanged.
const hypothesisLabel = "Hypothesis, not a finding: a model's reading of the changes above. It does not affect the verdict."

// hypothesis is one proposed explanation.
type hypothesis struct {
	Claim string   `json:"claim"`
	Cites []string `json:"cites"`
	Test  string   `json:"test"`
}

// buildHypothesisPrompt is everything the model is given: the loop's own text, the change set
// and the ids it may cite. The loop text carries the figures; the model computes none.
func buildHypothesisPrompt(subject, loopText string, cs changeSet, runIDs []string) string {
	var b strings.Builder
	b.WriteString("You are helping a database operator read a measurement from an incident-handling system.\n")
	b.WriteString("A number moved. Below are the measurement and the changes the system has on record in the\n")
	b.WriteString("same window. Offer at most three hypotheses for what might explain the movement.\n\n")
	b.WriteString("Rules:\n")
	b.WriteString("- Use only the information below. Do not assume anything else about the system.\n")
	b.WriteString("- Each hypothesis is a possibility, worded as one (\"may\", \"could\"), never as a cause.\n")
	b.WriteString("- Each must cite, in \"cites\", the ids of the recorded changes or runs it rests on, copied\n")
	b.WriteString("  exactly from the lists below. A hypothesis with no citation will be discarded.\n")
	b.WriteString("- Each must give a \"test\": what would show it right or wrong (for example certifying one\n")
	b.WriteString("  version against another on the same fault).\n")
	b.WriteString("- Recorded changes are only those listed. Things listed as not recorded may have changed too.\n")
	b.WriteString("  If the record cannot support any hypothesis, return an empty list.\n\n")
	fmt.Fprintf(&b, "Subject: %s\n\nMeasurement:\n%s\n", subject, strings.TrimSpace(loopText))
	b.WriteString("\nRecorded changes (id, then what):\n")
	if len(cs.Items) == 0 {
		b.WriteString("  (none on record)\n")
	}
	for _, it := range cs.Items {
		fmt.Fprintf(&b, "  [%s] %s  %s\n", it.Ref, changeStamp(it.At), it.What)
	}
	b.WriteString("\nNot recorded:\n")
	for _, n := range cs.NotRecorded {
		fmt.Fprintf(&b, "  - %s\n", n)
	}
	if len(runIDs) > 0 {
		b.WriteString("\nRun ids you may cite: " + strings.Join(runIDs, ", ") + "\n")
	}
	b.WriteString("\nAnswer with JSON only: {\"hypotheses\":[{\"claim\":\"...\",\"cites\":[\"id\"],\"test\":\"...\"}]}\n")
	return b.String()
}

// firstJSONObject returns the outermost {...} in s, since models wrap JSON in prose or fences.
func firstJSONObject(s string) string {
	i, j := strings.Index(s, "{"), strings.LastIndex(s, "}")
	if i < 0 || j < i {
		return s
	}
	return s[i : j+1]
}

// parseHypotheses keeps the hypotheses that cite something real and name a test, at most
// maxHypotheses, and says how many it dropped. allowed is every id a hypothesis may cite.
func parseHypotheses(raw string, allowed map[string]bool) (kept []hypothesis, dropped int, err error) {
	var parsed struct {
		Hypotheses []hypothesis `json:"hypotheses"`
	}
	if err := json.Unmarshal([]byte(firstJSONObject(raw)), &parsed); err != nil {
		return nil, 0, fmt.Errorf("the model's answer was not the expected JSON: %w", err)
	}
	for _, h := range parsed.Hypotheses {
		h.Claim, h.Test = strings.TrimSpace(h.Claim), strings.TrimSpace(h.Test)
		ok := h.Claim != "" && h.Test != "" && len(h.Cites) > 0
		for _, c := range h.Cites {
			if !allowed[strings.TrimSpace(c)] {
				ok = false
			}
		}
		if !ok {
			dropped++
			continue
		}
		if len(kept) == maxHypotheses {
			dropped++
			continue
		}
		kept = append(kept, h)
	}
	return kept, dropped, nil
}

// formatHypotheses prints the section. It always carries the label, even when there is
// nothing to show, so the reader sees that the section ran and what it was held to.
func formatHypotheses(model string, kept []hypothesis, dropped int, err error) string {
	var b strings.Builder
	b.WriteString("\n  " + hypothesisLabel + "\n")
	fmt.Fprintf(&b, "  Model: %s\n", blankOr(model, "unnamed"))
	switch {
	case err != nil:
		fmt.Fprintf(&b, "    No hypothesis: %v\n", err)
	case len(kept) == 0:
		b.WriteString("    The model offered no hypothesis that cites a recorded change.\n")
	}
	for i, h := range kept {
		fmt.Fprintf(&b, "    %d. %s\n", i+1, h.Claim)
		fmt.Fprintf(&b, "       Rests on: %s\n", strings.Join(h.Cites, ", "))
		fmt.Fprintf(&b, "       To test:  %s\n", h.Test)
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "    %d proposed hypothesis(es) were discarded for citing nothing recorded or naming no test.\n", dropped)
	}
	return b.String()
}

// hypothesize asks the model and returns the section. A nil completer returns "": the
// section is off. A failed call is reported in the section and never fails the loop.
func hypothesize(ctx context.Context, completer faultlib.TextCompleter, model, subject, loopText string, cs changeSet, runIDs []string) string {
	if completer == nil {
		return ""
	}
	allowed := cs.Refs()
	for _, id := range runIDs {
		allowed[id] = true
	}
	raw, err := completer(ctx, buildHypothesisPrompt(subject, loopText, cs, slices.Clone(runIDs)))
	if err != nil {
		return formatHypotheses(model, nil, 0, fmt.Errorf("the model call failed: %w", err))
	}
	kept, dropped, perr := parseHypotheses(raw, allowed)
	return formatHypotheses(model, kept, dropped, perr)
}
