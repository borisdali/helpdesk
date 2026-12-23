package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// Report is the full structured test report.
type Report struct {
	ID        string       `json:"id"`
	Timestamp string       `json:"timestamp"`
	Results   []EvalResult `json:"results"`
	Summary   Summary      `json:"summary"`
}

// Summary contains aggregate statistics.
type Summary struct {
	Total  int `json:"total"`
	Passed int `json:"passed"`
	Failed int `json:"failed"`
	// Refused counts faults that were not run for want of a verified clone. They are in none of the other numbers.
	Refused    int                `json:"refused,omitempty"`
	PassRate   float64            `json:"pass_rate"`
	Categories map[string]CatStat `json:"categories"`
}

// CatStat holds per-category pass/fail counts.
type CatStat struct {
	Total  int     `json:"total"`
	Passed int     `json:"passed"`
	Rate   float64 `json:"rate"`
}

// BuildReport creates a Report from evaluation results.
func BuildReport(runID string, results []EvalResult) Report {
	report := Report{
		ID:        runID,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Results:   results,
	}

	cats := make(map[string]*CatStat)
	for _, r := range results {
		if r.Refused {
			report.Summary.Refused++
			continue
		}
		if _, ok := cats[r.Category]; !ok {
			cats[r.Category] = &CatStat{}
		}
		cats[r.Category].Total++
		if r.Passed {
			cats[r.Category].Passed++
			report.Summary.Passed++
		} else {
			report.Summary.Failed++
		}
	}

	report.Summary.Total = len(results) - report.Summary.Refused
	if report.Summary.Total > 0 {
		report.Summary.PassRate = float64(report.Summary.Passed) / float64(report.Summary.Total)
	}

	report.Summary.Categories = make(map[string]CatStat, len(cats))
	for name, stat := range cats {
		if stat.Total > 0 {
			stat.Rate = float64(stat.Passed) / float64(stat.Total)
		}
		report.Summary.Categories[name] = *stat
	}

	return report
}

// ranOnly is the results of faults that actually ran: those refused for want of a verified clone are left out, so they are
// scored, stored and certified as nothing.
func ranOnly(results []EvalResult) []EvalResult {
	var out []EvalResult
	for _, r := range results {
		if !r.Refused {
			out = append(out, r)
		}
	}
	return out
}

// WriteJSON writes the report to a JSON file.
func (r Report) WriteJSON(path string) error {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshaling report: %v", err)
	}
	return os.WriteFile(path, data, 0644)
}

// PrintJSON writes the full JSON report to stdout, prefixed with a sentinel
// line so it can be extracted from `kubectl logs` output.
func (r Report) PrintJSON() {
	data, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: could not marshal report to JSON: %v\n", err)
		return
	}
	fmt.Println("--- BEGIN FAULTTEST REPORT JSON ---")
	fmt.Println(string(data))
	fmt.Println("--- END FAULTTEST REPORT JSON ---")
}

// PrintSummary writes a human-readable summary to stdout.
func (r Report) PrintSummary() {
	fmt.Printf("\n=== Fault Test Report: %s ===\n\n", r.ID)

	textFallbackCount := 0
	judgeCount := 0
	crystalBallCount := 0
	protocolViolationCount := 0
	for _, res := range r.Results {
		if !res.JudgeSkipped && res.JudgeModel != "" {
			judgeCount++
		}
		if res.CrystalBall {
			crystalBallCount++
		}
		if res.ProtocolViolation {
			protocolViolationCount++
		}
	}

	for _, res := range r.Results {
		if res.Refused {
			fmt.Printf("[NOT RUN] %s (%s)\n       %s\n", res.FailureName, res.FailureID, strings.ReplaceAll(res.Error, "\n", "\n       "))
			continue
		}
		status := "PASS"
		if !res.Passed {
			status = "FAIL"
		}
		scorePercent := int(res.Score * 100)

		// Append a visible marker when tool evidence relied on text matching.
		toolNote := ""
		if res.ToolEvidenceMode == "text_fallback" {
			toolNote = " [tool evidence: text match]"
			textFallbackCount++
		}

		// Append crystal-ball marker when playbook scaffolding was bypassed.
		crystalBallNote := ""
		if res.CrystalBall {
			crystalBallNote = " ⚠ [crystal-ball]"
		}

		// Append judge indicator when diagnosis was scored by the LLM judge.
		judgeNote := ""
		if !res.JudgeSkipped && res.JudgeModel != "" {
			judgeNote = fmt.Sprintf(" [judge: %.0f%%]", res.DiagnosisScore*100)
		}

		fmt.Printf("[%s] %s (%s) - score: %d%%%s%s%s\n", status, res.FailureName, res.FailureID, scorePercent, crystalBallNote, toolNote, judgeNote)

		// Always show the 3 component scores so operators can see why the
		// composite came out as it did, and whether to trust each component.
		if res.Error == "" {
			diagLabel := "Category"
			noJudgeNote := " [no judge — add --judge for semantic scoring]"
			if !res.JudgeSkipped && res.JudgeModel != "" {
				diagLabel = "Judge"
				noJudgeNote = ""
			}
			fmt.Printf("       Keywords: %d%% | Tools: %d%% | %s: %d%%%s\n",
				int(res.KeywordScore*100), int(res.ToolScore*100),
				diagLabel, int(res.DiagnosisScore*100), noJudgeNote)
		}

		// Remediation line.
		if res.RemediationAttempted && res.OverallScore > 0 {
			overallPct := int(res.OverallScore * 100)
			method := res.RemediationMethod
			if method == "" {
				method = "unknown"
			}
			if res.RemediationPassed {
				fmt.Printf("       Remediation: %d%% (%.1fs, %s) | Overall: %d%%\n",
					int(res.RemediationScore*100), res.RecoveryTimeSecs, method, overallPct)
			} else {
				fmt.Printf("       Remediation: FAILED (%s) | Overall: %d%%\n",
					method, overallPct)
			}
			if !res.RemediationJudgeSkipped && res.RemediationJudgeReasoning != "" {
				fmt.Printf("       Remed-Judge: %d%% — %s\n",
					int(res.RemediationJudgeScore*100), res.RemediationJudgeReasoning)
			}
		}

		if res.ProtocolViolation {
			fmt.Printf("       [WARN] protocol violation: triage agent omitted TRANSITION_TO/ESCALATE_TO — diagnosis score capped at 75%%\n")
		}

		if res.Error != "" {
			fmt.Printf("       Error: %s\n", res.Error)
		}

		// Show judge reasoning when available, or error when judge skipped unexpectedly.
		if res.JudgeReasoning != "" {
			if res.JudgeSkipped {
				fmt.Printf("       [judge skipped: %s]\n", res.JudgeReasoning)
			} else {
				fmt.Printf("       Reasoning: %q\n", res.JudgeReasoning)
			}
		}
	}

	fmt.Printf("\n--- Summary ---\n")
	fmt.Printf("Total: %d | Passed: %d | Failed: %d | Rate: %d%%\n",
		r.Summary.Total, r.Summary.Passed, r.Summary.Failed,
		int(r.Summary.PassRate*100))
	if r.Summary.Refused > 0 {
		fmt.Printf("Not run: %d (no verified clone; not counted above)\n", r.Summary.Refused)
	}

	for name, stat := range r.Summary.Categories {
		fmt.Printf("  %s: %d/%d (%d%%)\n", name, stat.Passed, stat.Total, int(stat.Rate*100))
	}

	if textFallbackCount > 0 {
		fmt.Printf("\nNote: %d fault(s) used text-based tool evidence scoring (agent did not emit\n", textFallbackCount)
		fmt.Printf("structured tool call data). These scores may be less reliable. For precise\n")
		fmt.Printf("tool evidence, point --db-agent directly at the agent A2A URL rather than\n")
		fmt.Printf("the gateway, or use an ADK-based agent.\n")
	}
	if crystalBallCount > 0 {
		fmt.Printf("\nNote: %d fault(s) ran in crystal-ball mode — playbook scaffolding was bypassed.\n", crystalBallCount)
		fmt.Printf("Results measure unguided LLM capability only and are not comparable to guided runs.\n")
	}
	if protocolViolationCount > 0 {
		fmt.Printf("\nNote: %d fault(s) had a protocol violation — triage agent omitted the required\n", protocolViolationCount)
		fmt.Printf("TRANSITION_TO/ESCALATE_TO handoff signal. Diagnosis score was capped at 75%%.\n")
		fmt.Printf("Tighten playbook guidance to enforce the signal; the fallback gate caught this run.\n")
	}
	if judgeCount > 0 {
		fmt.Printf("\nLLM judge scored diagnosis for %d fault(s). Weights: tool*0.40 + judge*0.40 + keyword*0.20.\n", judgeCount)
	}
	fmt.Println()
}
