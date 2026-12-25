package main

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"helpdesk/testing/faultlib"
	"helpdesk/testing/testutil"
)

// EvalResult contains the evaluation outcome for a single failure test.
type EvalResult struct {
	FailureID   string  `json:"failure_id"`
	FailureName string  `json:"failure_name"`
	Category    string  `json:"category"`
	Score       float64 `json:"score"`
	Passed      bool    `json:"passed"`
	// RunID is the gateway playbook run_id (plr_*) for this fault's triage run.
	// Set from resp.RunID after the agent call; empty for injection failures.
	RunID         string `json:"run_id,omitempty"`
	KeywordPass   bool   `json:"keyword_pass"`
	DiagnosisPass bool   `json:"diagnosis_pass"`
	ToolEvidence  bool   `json:"tool_evidence"`
	// OrderingPass is true when all ExpectedToolOrder pairs are satisfied
	// (tool_a evidence precedes tool_b evidence in the response text). Always
	// true when ExpectedToolOrder is empty. Gates Passed alongside KeywordPass
	// (item 7 dedup, v0.26 — ported from faultlib's own Evaluate, which had
	// this consultation all along; this package's copy never did, even after
	// Phase 1's type-alias fix made ExpectedToolOrder itself reachable from a
	// real catalog entry — the data existed, nothing ever read it).
	OrderingPass bool `json:"ordering_pass"`
	// ToolEvidenceMode records how tool evidence was determined:
	//   "structured"   — exact name matching from the tool_call_summary DataPart (Option C, ADK agents)
	//   "text_fallback" — keyword matching against response text (Option B, non-ADK or gateway path)
	//   ""              — no expected tools; field not applicable
	ToolEvidenceMode string `json:"tool_evidence_mode,omitempty"`
	ResponseText     string `json:"response_text"`
	Duration         string `json:"duration"`
	Error            string `json:"error,omitempty"`
	// Refused is set when the fault was not run for want of a verified clone (faultlib.LicenseError). Nothing was injected, so
	// the result is neither a pass nor a failure: it is left out of the totals, the pass rate, the history and the stability
	// certificates, and the report lists it as not run.
	Refused bool `json:"refused,omitempty"`
	// ExerciseID is the exercise recorded for this run (--record-exercise), when one was.
	ExerciseID string `json:"exercise_id,omitempty"`

	// Component scores — always populated, allow operators to see exactly why
	// the composite score came out as it did without reverse-engineering.
	KeywordScore    float64 `json:"keyword_score"`   // 0.0 or 1.0 (any-of match)
	ToolScore       float64 `json:"tool_score"`      // 0.0-1.0 (fraction of expected tools found)
	DiagnosisScore  float64 `json:"diagnosis_score"` // 0.0-1.0 from judge or category match
	JudgeReasoning  string  `json:"judge_reasoning,omitempty"`
	JudgeModel      string  `json:"judge_model,omitempty"`
	JudgeSkipped    bool    `json:"judge_skipped,omitempty"`
	JudgeFatalError bool    `json:"judge_fatal_error,omitempty"` // 401/403 — will not recover on retry

	// CrystalBall is true when the gateway ran without playbook scaffolding.
	// Set only on --via-gateway runs; false on direct A2A calls.
	CrystalBall bool `json:"crystal_ball,omitempty"`

	// ProtocolViolation is true when the triage agent omitted the required
	// TRANSITION_TO/ESCALATE_TO handoff signal. Set from resp.Warnings when the
	// gateway reports the omission via the fallback gate. A protocol violation
	// caps the diagnosis score at 0.75 regardless of other eval components.
	ProtocolViolation bool `json:"protocol_violation,omitempty"`
	// ChainEvidenceHops is non-zero when the keyword/category criteria were
	// re-checked against the later hops of a multi-hop chain and that raised
	// the score (see ApplyChainEvidence): the number of hops past the first
	// whose findings were counted. The first hop alone did not meet them.
	ChainEvidenceHops int `json:"chain_evidence_hops,omitempty"`
	// GatewayWarnings holds warnings returned by the gateway for this run.
	GatewayWarnings []string `json:"gateway_warnings,omitempty"`
	// EvidenceWarnings lists hops where the gateway recorded real, code-derived
	// tool evidence (e.g. a pod restart/OOM kill) that the agent's own output did
	// not escalate or transition on — populated regardless of gate/pending_gate
	// status, see testutil.AgentResponse.EvidenceWarnings.
	EvidenceWarnings []string `json:"evidence_warnings,omitempty"`
	// ObjectiveEvidenceGate is true when resp.GateReason contains
	// "objective_evidence:" — the gateway forced a pending_gate based on real,
	// code-derived tool evidence (not the model's self-reported confidence).
	// Substring match, not equality: gate_reason can be a "+"-joined
	// combination, e.g. "low_confidence+objective_evidence:pod_restarted".
	ObjectiveEvidenceGate bool `json:"objective_evidence_gate,omitempty"`
	// TargetDrift is true when resp.TargetDrift is non-empty — the agent queried
	// a server other than the one specified in the playbook run request. See
	// checkTargetScope (cmd/gateway/playbooks.go).
	TargetDrift bool `json:"target_drift,omitempty"`
	// ObjectiveEvidenceSignals mirrors resp.ObjectiveEvidenceSignals — deduplicated
	// code-derived evidence signal names (e.g. "pod_restarted", "oom_killed").
	// Additive alongside ObjectiveEvidenceGate: covers both the gated and the
	// warn-only (EvidenceWarnings) case uniformly, without string-parsing
	// gate_reason. Empty on responses recorded before this field existed.
	ObjectiveEvidenceSignals []string `json:"objective_evidence_signals,omitempty"`
	// ObjectiveEvidenceConfirmed/ObjectiveEvidenceUnconfirmed mirror
	// resp.ObjectiveEvidenceConfirmed/Unconfirmed — the same signals as
	// ObjectiveEvidenceSignals, partitioned by whether the hop's own
	// response demonstrably engaged with each one (see evidence.Confirmed,
	// internal/evidence/confirm.go). Only unconfirmed signals contribute to
	// gate_reason/evidence_warnings; confirmed ones are visibility-only.
	ObjectiveEvidenceConfirmed   []string `json:"objective_evidence_confirmed,omitempty"`
	ObjectiveEvidenceUnconfirmed []string `json:"objective_evidence_unconfirmed,omitempty"`
	// EvidenceCoverageGap is true when the fault's catalog entry declares an
	// expected_diagnosis.objective_evidence_signal but that signal is absent
	// from ObjectiveEvidenceSignals entirely — the agent's tool calls never
	// reached the code path that would produce this evidence at all. Distinct
	// from EvidenceRequiredButUnconfirmed below: this is a coverage problem
	// (the tool never fired, or the playbook never told the agent to call it)
	// rather than a confirmation problem (the tool fired and the agent still
	// didn't engage with the real value). Separated on real feedback: both
	// correctly fail Passed, but they call for different fixes — tooling/
	// prompt coverage vs. confirmation/quoting logic — and collapsing them
	// into one flag hid which team owns a given red run. Gates Passed to
	// false when true, same as EvidenceRequiredButUnconfirmed.
	EvidenceCoverageGap bool `json:"evidence_coverage_gap,omitempty"`
	// EvidenceRequiredButUnconfirmed is true when the fault's catalog entry
	// declares an expected_diagnosis.objective_evidence_signal, that signal
	// DID fire (present in ObjectiveEvidenceSignals — see EvidenceCoverageGap
	// above for the case where it never fired at all), but it's still absent
	// from ObjectiveEvidenceConfirmed for this run — i.e. the model's own
	// hypothesis text never demonstrably cited the real tool data behind the
	// diagnosis it's being scored on. Gates Passed to false when true,
	// alongside KeywordPass/OrderingPass — closes the gap where keyword and
	// category text-matching alone could reward a vague hedge ("might be
	// stalled") that never actually engaged with an empty or unexamined
	// evidence query. Only applies to the small set of faults that declare
	// the field; most faults have no corresponding deterministic signal and
	// are unaffected.
	EvidenceRequiredButUnconfirmed bool `json:"evidence_required_but_unconfirmed,omitempty"`
	// Mismatch is true when resp.Mismatch is true — a delegation_verification
	// event for this run had Mismatch=true: the model narrated calling a tool
	// (or claimed a write/destructive action) that produced no matching
	// tool_execution event. See checkFabricationRisk (cmd/gateway/playbooks.go).
	// The orthogonal counterpart to TargetDrift: this needs a claimed tool call
	// that never executed at all, TargetDrift needs a real call at the wrong
	// target. Tied at the same Journey-outcome priority (9, "unverified_claim")
	// as TargetDrift's "target_drift_detected" and ProtocolViolation's own
	// outcome — all three mean "don't trust this output as-is."
	Mismatch bool `json:"mismatch,omitempty"`
	// UnverifiedEvidence is true when resp.UnverifiedEvidence (PRIMARY-
	// hypothesis quotes only, as of 2026-09-07) is non-empty — a hypothesis
	// EVIDENCE quote couldn't be matched against any real tool_execution
	// output recorded for this run (content-provenance, fabrication-detection
	// Layer 3, v0.28.0). See checkEvidenceProvenance (cmd/gateway/
	// playbooks.go). The content-level sibling of Mismatch above: that
	// verifies a claimed action really happened, this verifies a claimed
	// fact really came from somewhere real. Tied at the same Journey-outcome
	// priority as Mismatch/TargetDrift/ProtocolViolation — "don't trust this
	// output as-is." Scoped to the primary/root-cause hypothesis specifically
	// (see UnverifiedEvidenceSecondary below for why): this is the hypothesis
	// an operator would actually act on, so fabrication here is a trust
	// problem in the acted-on conclusion itself and contributes to
	// hasCleanWarning below.
	UnverifiedEvidence bool `json:"unverified_evidence,omitempty"`
	// UnverifiedEvidenceQuotes carries the actual flagged primary quotes
	// (each already prefixed with its owning hypothesis's text by
	// checkEvidenceProvenance, e.g. "replica disconnected — FATAL: ...") —
	// added 2026-09-07 alongside the bool above so a caller (the CLI's
	// inline warning print, in particular) doesn't have to separately query
	// the audit trail to see which claim was flagged and what it said.
	UnverifiedEvidenceQuotes []string `json:"unverified_evidence_quotes,omitempty"`
	// UnverifiedEvidenceSecondary is UnverifiedEvidence's sibling for
	// non-primary (rejected) hypotheses — added 2026-09-07 after a live
	// false cost: a STABLE, correctly-attributed diagnosis could never earn
	// CLEAN because a rejected alternative hypothesis cited an invented
	// detail (the same "right conclusion, gated like a wrong one" mistake
	// ObjectiveEvidenceGate's own redesign already fixed for a sibling
	// signal, one layer over: primary vs. non-primary hypothesis instead of
	// confirmed vs. merely-present). Still real and worth tracking — a model
	// willing to invent a plausible detail for a discarded theory is a real
	// reliability signal — but does NOT contribute to hasCleanWarning below,
	// since the model's actual, acted-on conclusion was not built on it.
	UnverifiedEvidenceSecondary       bool     `json:"unverified_evidence_secondary,omitempty"`
	UnverifiedEvidenceSecondaryQuotes []string `json:"unverified_evidence_secondary_quotes,omitempty"`

	// Remediation outcome (populated only when --remediate is set).
	RemediationAttempted bool    `json:"remediation_attempted,omitempty"`
	RemediationPassed    bool    `json:"remediation_passed,omitempty"`
	RecoveryTimeSecs     float64 `json:"recovery_time_seconds,omitempty"`
	RemediationError     string  `json:"remediation_error,omitempty"`

	// RecoveryTrailProblems is what is wrong with the recovery_decision events
	// a point-in-time restore left (faultlib.CheckRecoveryTrail). Set only for a
	// PITR fault that recovered, with --audit-url; a non-empty list fails the fault.
	RecoveryTrailProblems []string `json:"recovery_trail_problems,omitempty"`

	// Phase 2 scoring fields.
	// RemediationScore is 0.0-1.0: 1.0 if recovered within half the verify timeout,
	// 0.75 if recovered within the full timeout, 0.0 if timed out or not attempted.
	RemediationScore float64 `json:"remediation_score,omitempty"`
	// RemediationMethod records how remediation was triggered: "playbook", "agent_prompt", or "none".
	RemediationMethod string `json:"remediation_method,omitempty"`
	// OverallScore combines composite score and remediation: Score*0.6 + RemediationScore*0.4
	// when remediation was attempted; equals Score when not attempted.
	OverallScore float64 `json:"overall_score,omitempty"`

	// Remediation judge fields — populated when --remediation-judge is set.
	RemediationJudgeScore     float64 `json:"remediation_judge_score,omitempty"`
	RemediationJudgeReasoning string  `json:"remediation_judge_reasoning,omitempty"`
	RemediationJudgeSkipped   bool    `json:"remediation_judge_skipped,omitempty"`

	// PrimaryConfidence is the triage agent's self-reported confidence on its
	// primary hypothesis. Derived from Hypotheses[primary].Confidence.
	// Zero when the agent did not emit structured hypotheses.
	PrimaryConfidence float64 `json:"primary_confidence,omitempty"`

	// PrimaryHypothesis is the label text of the primary hypothesis.
	// Derived from Hypotheses[primary].Text. Empty when not emitted.
	PrimaryHypothesis string `json:"primary_hypothesis,omitempty"`

	// SecondaryHypothesis and SecondaryConfidence are from the first non-primary
	// hypothesis (runner-up). Empty/zero when not present.
	SecondaryHypothesis string  `json:"secondary_hypothesis,omitempty"`
	SecondaryConfidence float64 `json:"secondary_confidence,omitempty"`

	// Hypotheses holds all structured hypotheses from the triage response, in
	// emission order. Populated from DiagnosticReport when the gateway returns
	// structured data; falls back to text-parsed H1/H2 otherwise.
	Hypotheses []HypothesisEntry `json:"hypotheses,omitempty"`
}

// HypothesisEntry represents one hypothesis from the agent's diagnostic report.
type HypothesisEntry struct {
	Text           string  `json:"text"`
	Confidence     float64 `json:"confidence"`
	IsPrimary      bool    `json:"is_primary"`
	RejectedReason string  `json:"rejected_reason,omitempty"`
}

// hasCleanWarning returns true when this run tripped any of the seven
// verified (code-derived, not self-reported) warning signals: real objective
// tool evidence the gateway had to force a gate over, real evidence the model
// saw but didn't act on, an outright protocol violation (omitted the
// required TRANSITION_TO/ESCALATE_TO signal entirely), target-scope drift
// (the agent queried a server other than the one it was asked about), a
// fabrication mismatch (the agent narrated calling a tool that never
// actually executed), a catalog-declared evidence signal that never fired at
// all (EvidenceCoverageGap), or one that fired but was never confirmed
// (EvidenceRequiredButUnconfirmed). Used to compute the CLEAN stability
// axis — deliberately excludes low_confidence/confidence_warning, which are
// self-reported and already substantially captured by the existing
// evaluation-stability axis (judge/confidence variance).
//
// Also deliberately excludes UnverifiedEvidence and
// UnverifiedEvidenceSecondary (content-provenance, fabrication-detection
// Layer 3, v0.28.0) as of 2026-09-08 — warn-only for this release, not
// CLEAN-blocking. UnverifiedEvidence started as CLEAN-blocking (it flags an
// EVIDENCE quote on the PRIMARY hypothesis that didn't match any real tool
// output — a stronger signal than the always-non-blocking Secondary case),
// but four consecutive live rounds on the same three replication faults each
// surfaced a *new*, genuine citation-formatting variant a model can produce
// without changing any actual content (compound quotes, backslash-escaped
// inner quotes, narration between/after quotes, separator-punctuation
// swaps, dropped embedded quotes — see cmd/gateway/playbooks.go's
// evidenceQuoteVerified/normalizeEvidenceText history) plus a genuinely
// structural false positive unrelated to citation style (truncation
// direction on chronological/repetitive tool output — see
// docs/MUTATION_TOOLS.md §5.11). Every one of those was a false positive,
// not a missed real fabrication, but the *pattern* of new variants still
// appearing after four hardening rounds means the false-positive surface
// isn't provably closed, and letting an unproven signal flip a v0.27-era
// CLEAN cert to DIRTY reads as a regression to customers who never touched
// this feature. UnverifiedEvidence is still computed and surfaced
// everywhere (CLI, vault, WarningDistribution) — this only removes it from
// the boolean gate. Revisit once it's proven stable across a broader corpus
// of fault families and runs, not just these three.
func hasCleanWarning(er EvalResult) bool {
	return len(er.EvidenceWarnings) > 0 || er.ProtocolViolation || er.ObjectiveEvidenceGate || er.TargetDrift || er.Mismatch ||
		er.EvidenceCoverageGap || er.EvidenceRequiredButUnconfirmed
}

// Tool-evidence text matching uses faultlib.ToolPatterns directly (item 7
// dedup, v0.26) — this package used to carry its own, smaller copy (15
// entries vs. faultlib's ~35+, missing DB diagnostic tools like
// get_slow_queries/get_vacuum_status and every sysadmin tool). That drift
// was a real, live scoring gap: any fault whose expected_tools named one of
// the tools missing from this package's copy would always score 0 tool
// evidence on the text-fallback path (no audit trail, no structured
// resp.ToolCalls), since the lookup would silently miss.

// scoreToolEvidence returns (toolScore float64, toolEvidence bool, toolEvidenceMode string)
// using audit tool names when available, then structured tool calls, then text matching.
//
// auditTools is the list of tool names retrieved from the audit service for the
// current agent call window. When non-nil, it is used as the authoritative source
// and the mode is "audit". When nil, falls back to structured tool calls or text matching.
func scoreToolEvidence(f Failure, resp testutil.AgentResponse, auditTools []string) (float64, bool, string) {
	if len(f.Evaluation.ExpectedTools) == 0 {
		return 1.0, true, ""
	}

	// Audit path (highest priority): exact name matching from the audit trail.
	if len(auditTools) > 0 {
		auditSet := make(map[string]bool, len(auditTools))
		for _, name := range auditTools {
			auditSet[name] = true
		}
		toolsFound := 0
		for _, expected := range f.Evaluation.ExpectedTools {
			if auditSet[expected] {
				toolsFound++
			}
		}
		toolScore := float64(toolsFound) / float64(len(f.Evaluation.ExpectedTools))
		return toolScore, toolScore > 0.5, "audit"
	}

	if resp.ToolCalls != nil {
		// Structured path (Option C): exact name matching against the tool call
		// summary DataPart emitted by agentutil.
		toolsFound := 0
		for _, expected := range f.Evaluation.ExpectedTools {
			for _, tc := range resp.ToolCalls {
				if tc.Name == expected && tc.Success {
					toolsFound++
					break
				}
			}
		}
		toolScore := float64(toolsFound) / float64(len(f.Evaluation.ExpectedTools))
		return toolScore, toolScore > 0.5, "structured"
	}

	// Fallback path (Option B): section-aware text matching.
	// Fires for gateway responses and non-ADK agents.
	slog.Warn("tool evidence using text-based detection; structured tool call data unavailable",
		"failure", f.ID,
		"reason", "agent did not emit tool_call_summary DataPart (gateway path or non-ADK agent)",
	)
	responseText := resp.Text
	sections := strings.Split(responseText, "\n---\n")
	toolsFound := 0
	for _, expected := range f.Evaluation.ExpectedTools {
		patterns, ok := faultlib.ToolPatterns[expected]
		if !ok {
			continue
		}
		for _, section := range sections {
			if strings.HasPrefix(strings.TrimSpace(section), "ERROR") {
				continue // skip error sections
			}
			sectionLower := strings.ToLower(section)
			for _, p := range patterns {
				if strings.Contains(sectionLower, strings.ToLower(p)) {
					toolsFound++
					goto nextTool
				}
			}
		}
	nextTool:
	}
	toolScore := float64(toolsFound) / float64(len(f.Evaluation.ExpectedTools))
	return toolScore, toolScore > 0.5, "text_fallback"
}

// Evaluate scores the agent's response against the failure's evaluation criteria.
// When resp.ToolCalls is non-nil (structured data from agentutil), tool evidence
// uses exact name matching. When nil (gateway path or non-ADK agent), falls back
// to section-aware text matching with a warning logged.
//
// auditTools is an optional list of tool names from the audit trail (pass nil to skip).
// When non-nil, audit-based matching takes priority over structured or text evidence.
func Evaluate(f Failure, resp testutil.AgentResponse, auditTools ...[]string) EvalResult {
	result := EvalResult{
		FailureID:   f.ID,
		FailureName: f.Name,
		Category:    f.Category,
	}

	var at []string
	if len(auditTools) > 0 {
		at = auditTools[0]
	}

	responseText := resp.Text
	lower := strings.ToLower(responseText)

	// 1. Keyword check (50% weight).
	keywordScore := 0.0
	if len(f.Evaluation.ExpectedKeywords.AnyOf) > 0 {
		for _, kw := range f.Evaluation.ExpectedKeywords.AnyOf {
			if strings.Contains(lower, strings.ToLower(kw)) {
				keywordScore = 1.0
				result.KeywordPass = true
				break
			}
		}
	} else {
		keywordScore = 1.0
		result.KeywordPass = true
	}

	// 2. Diagnosis category check (30% weight).
	diagnosisScore := 0.0
	if f.Evaluation.ExpectedDiagnosis.Category != "" {
		words := faultlib.SplitCategory(f.Evaluation.ExpectedDiagnosis.Category)
		matched := 0
		for _, w := range words {
			if strings.Contains(lower, strings.ToLower(w)) {
				matched++
			}
		}
		if len(words) > 0 {
			ratio := float64(matched) / float64(len(words))
			if ratio >= 0.5 {
				diagnosisScore = ratio
				result.DiagnosisPass = true
			}
		}
	} else {
		diagnosisScore = 1.0
		result.DiagnosisPass = true
	}
	result.DiagnosisScore = diagnosisScore

	// 3. Tool evidence check (20% weight).
	toolScore, toolEvidence, toolEvidenceMode := scoreToolEvidence(f, resp, at)
	result.ToolEvidence = toolEvidence
	result.ToolEvidenceMode = toolEvidenceMode

	// Store individual component scores so the reporter can surface them.
	result.KeywordScore = keywordScore
	result.ToolScore = toolScore

	// Weighted total.
	result.Score = keywordScore*0.5 + diagnosisScore*0.3 + toolScore*0.2

	// 4. Tool ordering check (gates Passed, no weight of its own).
	result.OrderingPass = faultlib.CheckToolOrdering(f.Evaluation.ExpectedToolOrder, lower)

	// Pass criteria: score >= 0.6 AND keyword check passes AND ordering (if any) holds.
	result.Passed = result.Score >= 0.6 && result.KeywordPass && result.OrderingPass

	populateHypotheses(&result, resp, responseText)
	return result
}

// EvaluateWithJudge runs the standard evaluation and applies the LLM judge
// for semantic diagnosis scoring when completer is non-nil.
// When judge is enabled, weights shift to: tool*0.40 + judge*0.40 + keyword*0.20.
// Falls back to standard scoring when judge is skipped (no narrative or nil completer).
//
// auditTools is an optional list of tool names from the audit trail (pass nil to skip).
// When non-nil, audit-based matching takes priority over structured or text evidence.
func EvaluateWithJudge(ctx context.Context, f Failure, resp testutil.AgentResponse, completer faultlib.TextCompleter, model string, auditTools ...[]string) EvalResult {
	result := EvalResult{
		FailureID:   f.ID,
		FailureName: f.Name,
		Category:    f.Category,
	}

	var at []string
	if len(auditTools) > 0 {
		at = auditTools[0]
	}

	responseText := resp.Text
	lower := strings.ToLower(responseText)

	// 1. Keyword check.
	keywordScore := 0.0
	if len(f.Evaluation.ExpectedKeywords.AnyOf) > 0 {
		for _, kw := range f.Evaluation.ExpectedKeywords.AnyOf {
			if strings.Contains(lower, strings.ToLower(kw)) {
				keywordScore = 1.0
				result.KeywordPass = true
				break
			}
		}
	} else {
		keywordScore = 1.0
		result.KeywordPass = true
	}

	// 2. Diagnosis category check (used when judge is skipped).
	diagnosisScore := 0.0
	diagnosisPass := false
	if f.Evaluation.ExpectedDiagnosis.Category != "" {
		words := faultlib.SplitCategory(f.Evaluation.ExpectedDiagnosis.Category)
		matched := 0
		for _, w := range words {
			if strings.Contains(lower, strings.ToLower(w)) {
				matched++
			}
		}
		if len(words) > 0 {
			ratio := float64(matched) / float64(len(words))
			if ratio >= 0.5 {
				diagnosisScore = ratio
				diagnosisPass = true
			}
		}
	} else {
		diagnosisScore = 1.0
		diagnosisPass = true
	}

	// 3. Tool evidence check.
	toolScore, toolEvidence, toolEvidenceMode := scoreToolEvidence(f, resp, at)
	result.ToolEvidence = toolEvidence
	result.ToolEvidenceMode = toolEvidenceMode

	// Store individual component scores.
	result.KeywordScore = keywordScore
	result.ToolScore = toolScore

	// f is already a faultlib.Failure (Failure is a type alias — item 7
	// dedup, v0.26); no conversion needed. Pass structured tool names (when
	// available) so the judge does not incorrectly penalise tools the agent
	// called but didn't name in prose.
	var structuredToolNames []string
	for _, tc := range resp.ToolCalls {
		structuredToolNames = append(structuredToolNames, tc.Name)
	}
	judgeResult := faultlib.Judge(ctx, f, responseText, completer, model, structuredToolNames...)
	result.JudgeSkipped = judgeResult.Skipped
	result.JudgeReasoning = judgeResult.Reasoning
	result.JudgeModel = judgeResult.Model
	result.JudgeFatalError = judgeResult.FatalError

	// Log when judge skips unexpectedly (error, not just missing narrative).
	if judgeResult.Skipped && judgeResult.Reasoning != "" {
		slog.Warn("LLM judge skipped", "failure", f.ID, "reason", judgeResult.Reasoning)
	}

	if judgeResult.Skipped {
		// Backward-compat weights: keyword*0.50 + diagnosis*0.30 + tool*0.20
		result.DiagnosisScore = diagnosisScore
		result.DiagnosisPass = diagnosisPass
		result.Score = keywordScore*0.5 + diagnosisScore*0.3 + toolScore*0.2
	} else {
		// Judge-enabled weights: tool*0.40 + judge*0.40 + keyword*0.20
		result.DiagnosisScore = judgeResult.Score
		result.DiagnosisPass = judgeResult.Score >= 0.5
		result.Score = toolScore*0.40 + judgeResult.Score*0.40 + keywordScore*0.20
	}

	// 4. Tool ordering check (gates Passed, no weight of its own).
	result.OrderingPass = faultlib.CheckToolOrdering(f.Evaluation.ExpectedToolOrder, lower)

	// Pass criteria: score >= 0.6 AND keyword check passes AND ordering (if any) holds.
	// When judge is active, also require judgeScore >= 0.33 (score 1/3 minimum —
	// agent must at least identify the symptom). A 0/3 judge means the agent
	// completely missed the fault; keywords+tools alone cannot override that.
	judgeVeto := !judgeResult.Skipped && judgeResult.Score < 0.33
	result.Passed = result.Score >= 0.6 && result.KeywordPass && !judgeVeto && result.OrderingPass

	populateHypotheses(&result, resp, responseText)
	return result
}

// populateHypotheses fills result.Hypotheses from resp.DiagnosticReport when
// structured data is available, falling back to text-parsing H1/H2 otherwise.
// It also derives the convenience fields PrimaryHypothesis, PrimaryConfidence,
// SecondaryHypothesis, and SecondaryConfidence from the populated slice.
func populateHypotheses(result *EvalResult, resp testutil.AgentResponse, responseText string) {
	if hyps, _ := resp.DiagnosticReport["hypotheses"].([]any); len(hyps) > 0 {
		for _, h := range hyps {
			hm, _ := h.(map[string]any)
			text, _ := hm["text"].(string)
			conf, _ := hm["confidence"].(float64)
			isPrimary, _ := hm["is_primary"].(bool)
			rejected, _ := hm["rejected_reason"].(string)
			result.Hypotheses = append(result.Hypotheses, HypothesisEntry{
				Text: text, Confidence: conf, IsPrimary: isPrimary, RejectedReason: rejected,
			})
		}
	} else {
		// Text-parse fallback: extract H1 and H2 from the response narrative.
		if label, conf := extractHypothesisN(responseText, 1); label != "" {
			result.Hypotheses = append(result.Hypotheses, HypothesisEntry{
				Text: label, Confidence: conf, IsPrimary: true,
			})
		}
		if label, conf := extractHypothesisN(responseText, 2); label != "" {
			result.Hypotheses = append(result.Hypotheses, HypothesisEntry{
				Text: label, Confidence: conf,
			})
		}
	}

	// Derive convenience fields from the populated slice.
	for _, h := range result.Hypotheses {
		if h.IsPrimary {
			result.PrimaryHypothesis = h.Text
			result.PrimaryConfidence = h.Confidence
			break
		}
	}
	for _, h := range result.Hypotheses {
		if !h.IsPrimary && result.SecondaryHypothesis == "" {
			result.SecondaryHypothesis = h.Text
			result.SecondaryConfidence = h.Confidence
			break
		}
	}
}

// extractHypothesisN scans the agent response text for the Nth HYPOTHESIS_N: line
// and returns the label text and CONFIDENCE value.
//
// Two formats are accepted:
//
//	Inline:     HYPOTHESIS_N: <text> | CONFIDENCE: 0.95 | EVIDENCE: ...
//	Multi-line: HYPOTHESIS_N: <text>\nCONFIDENCE: 0.95\nEVIDENCE: ...
//
// Bold markdown wrappers (**) are stripped. Returns ("", 0.0) when not found.
func extractHypothesisN(text string, n int) (label string, conf float64) {
	prefix := fmt.Sprintf("HYPOTHESIS_%d:", n)
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		clean := strings.TrimSpace(strings.Trim(line, "* \t"))
		if !strings.HasPrefix(strings.ToUpper(clean), prefix) {
			continue
		}
		body := strings.TrimSpace(clean[len(prefix):])
		// Extract label: everything before the first " | ".
		labelEnd := strings.Index(body, " | ")
		if labelEnd >= 0 {
			label = strings.TrimSpace(strings.Trim(body[:labelEnd], "* \t"))
		} else {
			label = strings.TrimSpace(strings.Trim(body, "* \t"))
		}
		// Extract confidence from pipe-separated inline parts first.
		for _, part := range strings.Split(body, " | ") {
			part = strings.TrimSpace(strings.Trim(part, "*"))
			if strings.HasPrefix(strings.ToUpper(part), "CONFIDENCE:") {
				val := strings.TrimSpace(part[len("CONFIDENCE:"):])
				if v, err := strconv.ParseFloat(val, 64); err == nil {
					conf = v
				}
				return
			}
		}
		// Fall back: scan up to 5 following lines for a standalone CONFIDENCE: line.
		for j := i + 1; j < len(lines) && j <= i+5; j++ {
			next := strings.TrimSpace(strings.Trim(lines[j], "* \t"))
			if strings.HasPrefix(strings.ToUpper(next), "CONFIDENCE:") {
				val := strings.TrimSpace(next[len("CONFIDENCE:"):])
				if v, err := strconv.ParseFloat(val, 64); err == nil {
					conf = v
				}
				return
			}
			if strings.HasPrefix(strings.ToUpper(next), "HYPOTHESIS_") {
				break
			}
		}
		return
	}
	return
}

func extractPrimaryConfidence(text string) float64 { _, c := extractHypothesisN(text, 1); return c }

// evidenceSignalConfirmed reports whether sig appears in confirmed — used to
// gate Passed when a fault declares expected_diagnosis.objective_evidence_signal.
// See EvalResult.EvidenceRequiredButUnconfirmed's doc comment for why this
// check exists.
func evidenceSignalConfirmed(sig string, confirmed []string) bool {
	for _, c := range confirmed {
		if c == sig {
			return true
		}
	}
	return false
}

// classifyEvidenceGate decides which of the two evidence-veto failure buckets
// (if either) applies for a declared expected signal, given this run's fired
// and confirmed signal lists. Extracted from the gate check in main.go's
// per-run loop specifically so the branching itself — not just its two
// building blocks (evidenceSignalConfirmed, warningTypesFor) — has direct
// unit coverage: coverage-gap must take priority over unconfirmed (a signal
// that never fired can't also be "fired but unconfirmed"), and a confirmed
// signal must trip neither.
func classifyEvidenceGate(sig string, signals, confirmed []string) (coverageGap, unconfirmed bool) {
	if sig == "" {
		return false, false
	}
	if !evidenceSignalConfirmed(sig, signals) {
		return true, false
	}
	if !evidenceSignalConfirmed(sig, confirmed) {
		return false, true
	}
	return false, false
}
