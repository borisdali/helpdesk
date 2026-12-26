package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/evidence"
)

// IncidentNarrative is the unified timeline view for a single triage incident:
// triage → operator gate → remediation, with evaluation scores and all feedback slots.
type IncidentNarrative struct {
	IncidentID     string        `json:"incident_id"` // triage run_id
	StartedAt      time.Time     `json:"started_at"`
	ResolvedAt     *time.Time    `json:"resolved_at,omitempty"`
	DurationSec    float64       `json:"duration_sec,omitempty"`
	Operator       string        `json:"operator"`
	TriggerContext string        `json:"trigger_context,omitempty"` // original alert text that initiated the run
	Triage         TriageChapter `json:"triage"`
	Gate           *GateChapter  `json:"gate,omitempty"`
	// Escalations holds every intermediate hop that is not itself the
	// terminal remediation chapter — whether reached via an explicit
	// ESCALATE_TO (further diagnosis, possibly on a different agent) or via
	// TRANSITION_TO targeting another triage-type playbook (a same-domain
	// diagnosis hand-off, e.g. pbs_sysadmin_host_triage ->
	// pbs_pgbackrest_health_triage). Most incidents have zero entries here.
	Escalations []EscalationHop `json:"escalations,omitempty"`
	// Remediation is populated only when the chain reaches a hop whose own
	// active playbook is playbook_type "remediation" — it is not simply
	// "whatever hop was reached via TRANSITION_TO." TRANSITION_TO is also used
	// for same-domain triage->triage hand-offs, so classifying purely by
	// which signal reached a hop (the pre-2026-10-07 rule) misclassified such
	// a hop as Remediation and stopped the walk there, silently dropping the
	// real remediation hop that followed — found live on a real 4-hop
	// db-pgdata-corrupted chain. See hopIsRemediation in handleGetIncident.
	Remediation *RemediationChapter `json:"remediation,omitempty"`
	// Feedback holds all operator feedback records for this incident (up to four:
	// triage/at_gate, triage/post_incident, remediation/at_gate, remediation/post_incident).
	Feedback []audit.RunFeedback `json:"feedback,omitempty"`
	// Evaluation holds automated faulttest eval scores for the triage run.
	Evaluation *audit.RunEvaluation `json:"evaluation,omitempty"`
	// Journeys links each phase of this incident to its audit Journey trace.
	// Triage = the WHY (reasoning chain, hypothesis building).
	// Remediation = the WHAT (tool calls, approvals, blast-radius decisions).
	Journeys []audit.IncidentJourneyRef `json:"journeys,omitempty"`
	// IncidentRecord is the v0.29 incidents-table row (Origin, Status,
	// Attribution, BundlePath, DraftPlaybookID, etc.) for this run, when one
	// exists — best-effort, looked up by entry_run_id via
	// audit.FetchIncidentByEntryRunID. nil for any run that predates the
	// incident-entity redesign, or that was never tracked as an incident at
	// all (e.g. an ad-hoc diagnostic query with no gate/remediation chain).
	// Closes a real gap found during v0.29 doc review: GET /api/v1/incidents
	// (list) was rewired to read this table and carries these fields, but
	// this single-item endpoint (GET /api/v1/incidents/{runID}) never did —
	// a caller listing incidents got the rich object, drilling into one got
	// none of it. Its own IncidentID (an inc_* identifier) is intentionally
	// not the same value as this struct's IncidentID field above (the
	// triage run_id) — the two identify different rows in different tables.
	IncidentRecord *audit.Incident `json:"incident_record,omitempty"`
	// RecoveryDecisions is the incident's recovery decision, stage by stage and
	// oldest first: every plan that was shown, the gate approval or denial, and
	// the restore tool's decision to proceed or refuse. Empty for an incident
	// that involved no recovery decision. See audit.RecoveryDecision.
	RecoveryDecisions []RecoveryDecisionRecord `json:"recovery_decisions,omitempty"`
}

// RecoveryDecisionRecord is one recovery_decision event as the narrative shows
// it: when, and what was decided.
type RecoveryDecisionRecord struct {
	At       time.Time              `json:"at"`
	EventID  string                 `json:"event_id"`
	Decision audit.RecoveryDecision `json:"decision"`
}

// fetchRecoveryDecisions gathers an incident's recovery_decision events. The
// agent's stages are keyed by the request traces of its journeys; the gate
// stage, like gate_acknowledged, by the triage run's own ID. Best-effort and
// fail-open like every other join in the narrative.
func (g *Gateway) fetchRecoveryDecisions(runID string, journeys []audit.IncidentJourneyRef, since time.Time) []RecoveryDecisionRecord {
	if g.auditURL == "" {
		return nil
	}
	seen := map[string]bool{}
	traces := []string{runID}
	for _, j := range journeys {
		if j.TraceID != "" && !seen[j.TraceID] {
			seen[j.TraceID] = true
			traces = append(traces, j.TraceID)
		}
	}
	var out []RecoveryDecisionRecord
	ids := map[string]bool{}
	for _, tr := range traces {
		for _, ev := range audit.FetchRecoveryDecisionEvents(g.auditURL, g.auditAPIKey, tr, since) {
			if ev.RecoveryDecision == nil || ids[ev.EventID] {
				continue
			}
			ids[ev.EventID] = true
			out = append(out, RecoveryDecisionRecord{At: ev.Timestamp, EventID: ev.EventID, Decision: *ev.RecoveryDecision})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out
}

// TriageChapter holds the investigative phase of the incident.
type TriageChapter struct {
	RunID    string `json:"run_id"`
	Playbook string `json:"playbook"` // series_id
	// Usage is what this hop used and what ran it: the model, the agent's build and the tokens (audit.RunUsage). Nil when nothing
	// was reported for the run: an older run, or an agent that did not say. That is not a hop that used nothing.
	Usage            *audit.RunUsage         `json:"usage,omitempty"`
	Findings         string                  `json:"findings,omitempty"`
	DiagnosticReport *audit.DiagnosticReport `json:"diagnostic_report,omitempty"`
	Transcript       string                  `json:"transcript,omitempty"`
	// TraceID identifies this chapter's Journey — the WHAT view behind this
	// chapter's WHY. Used to fetch HasMismatch/HasTargetDrift/HasProtocolViolation/
	// HasUnverifiedEvidence below.
	TraceID string `json:"trace_id,omitempty"`
	// HasMismatch/HasTargetDrift/HasProtocolViolation/HasUnverifiedEvidence mirror the corresponding
	// Journey's flags (GET /v1/journeys?trace_id=X) — surfaced inline here so a
	// reader doesn't have to separately look up the Journey to know this
	// chapter's tool calls weren't fully verified. Absent (false) can mean
	// either "verified clean" or "no Journey data exists for this trace"
	// (fail-open by design, same ambiguity already present at the Journey
	// layer) — not a positive attestation either way.
	HasMismatch          bool `json:"has_mismatch,omitempty"`
	HasTargetDrift       bool `json:"has_target_drift,omitempty"`
	HasProtocolViolation bool `json:"has_protocol_violation,omitempty"`
	// HasUnverifiedEvidence is true iff UnverifiedEvidence is non-empty —
	// kept as a plain bool for backward compatibility alongside the three
	// flags above; UnverifiedEvidence/UnverifiedEvidenceSecondary below carry
	// the actual content.
	HasUnverifiedEvidence bool `json:"has_unverified_evidence,omitempty"`
	// UnverifiedEvidence lists the actual PRIMARY-hypothesis quotes flagged
	// by content-provenance (fabrication-detection Layer 3) for this chapter,
	// each already prefixed with its owning hypothesis's own text by
	// checkEvidenceProvenance (playbooks.go) — e.g. "replica disconnected —
	// FATAL: terminating walreceiver due to timeout". Added 2026-09-07: a
	// plain bool told a reader fabrication happened somewhere in this
	// chapter but not what, or which claim it backed — reconstructing that
	// required querying the raw tool_execution audit trail by hand.
	// UnverifiedEvidenceSecondary is the same for non-primary (rejected)
	// hypotheses — see DelegationVerification.UnverifiedEvidenceSecondary's
	// doc comment for why fabrication there is tracked but doesn't
	// contribute to HasUnverifiedEvidence/CLEAN-cert gating.
	UnverifiedEvidence          []string `json:"unverified_evidence,omitempty"`
	UnverifiedEvidenceSecondary []string `json:"unverified_evidence_secondary,omitempty"`
	// SawSignalLine is read directly off the persisted PlaybookRun (not a
	// Journey lookup like the three flags above) — true iff the agent's raw
	// response had a TRANSITION_TO:/ESCALATE_TO: line at all, regardless of
	// its resolved value. Lets a reader distinguish "explicitly declined"
	// from a genuine protocol violation without needing the raw transcript.
	SawSignalLine bool `json:"saw_signal_line,omitempty"`
	// ObjectiveEvidenceConfirmed/Unconfirmed mirror the response-level
	// objective_evidence_confirmed/unconfirmed fields (see
	// objectiveEvidenceSignals, playbooks.go) — Layer 4 of
	// docs/AIGOVERNANCE.md's fabrication detection, computed fresh from the
	// persisted objective_evidence audit events and this chapter's own
	// transcript rather than stored at run time, same as the three flags
	// above. Unconfirmed means real, code-derived tool evidence existed that
	// this chapter's own response never demonstrably engaged with —
	// confirmed means the opposite: proof the model saw and cited the real
	// data, not a concern.
	ObjectiveEvidenceConfirmed   []string `json:"objective_evidence_confirmed,omitempty"`
	ObjectiveEvidenceUnconfirmed []string `json:"objective_evidence_unconfirmed,omitempty"`
}

// GateChapter holds the operator approval decision.
type GateChapter struct {
	ApprovedBy     string    `json:"approved_by,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
	Resolution     string    `json:"resolution"` // "approved" | "denied"
	Reason         string    `json:"reason,omitempty"`
	ApprovalMode   string    `json:"approval_mode,omitempty"`
	// GateReason is WHY the gate fired in the first place (e.g.
	// "objective_evidence:pgbackrest_backup_unhealthy", "trust_not_earned",
	// "low_confidence") — distinct from Reason above, which is the
	// operator's own rationale for their decision. Read directly off the
	// persisted PlaybookRun (set by chainEscalation when the force-gate
	// first fires, preserved through approval/denial — see
	// TestHandleProceedEscalation_PreservesGateReason). Was computed
	// server-side all along but never surfaced to a human reader before —
	// found live 2026-10-08: without it, a reader has no way to tell
	// *why* a gate fired, only that one did and who resolved it.
	GateReason string `json:"gate_reason,omitempty"`
}

// RemediationChapter holds the remediation playbook run.
type RemediationChapter struct {
	RunID      string                   `json:"run_id"`
	Playbook   string                   `json:"playbook"`        // series_id
	Usage      *audit.RunUsage          `json:"usage,omitempty"` // see TriageChapter.Usage
	Outcome    string                   `json:"outcome"`
	Steps      []*audit.PlaybookRunStep `json:"steps,omitempty"`
	Findings   string                   `json:"findings,omitempty"`
	Transcript string                   `json:"transcript,omitempty"`
	// TraceID/HasMismatch/HasTargetDrift/HasProtocolViolation/HasUnverifiedEvidence/
	// UnverifiedEvidence/UnverifiedEvidenceSecondary — see TriageChapter's doc comment.
	TraceID                     string   `json:"trace_id,omitempty"`
	HasMismatch                 bool     `json:"has_mismatch,omitempty"`
	HasTargetDrift              bool     `json:"has_target_drift,omitempty"`
	HasProtocolViolation        bool     `json:"has_protocol_violation,omitempty"`
	HasUnverifiedEvidence       bool     `json:"has_unverified_evidence,omitempty"`
	UnverifiedEvidence          []string `json:"unverified_evidence,omitempty"`
	UnverifiedEvidenceSecondary []string `json:"unverified_evidence_secondary,omitempty"`
	// SawSignalLine — see TriageChapter's doc comment.
	SawSignalLine bool `json:"saw_signal_line,omitempty"`
	// ObjectiveEvidenceConfirmed/Unconfirmed — see TriageChapter's doc comment.
	ObjectiveEvidenceConfirmed   []string `json:"objective_evidence_confirmed,omitempty"`
	ObjectiveEvidenceUnconfirmed []string `json:"objective_evidence_unconfirmed,omitempty"`
}

// EscalationHop is one intermediate playbook run reached via ESCALATE_TO,
// strictly between the triage chapter and the (optional) terminal
// remediation chapter. Most incidents have zero entries here — they only
// appear when an agent can't reach a diagnosis and hands off to another
// agent (e.g. a database agent escalating to a sysadmin agent).
type EscalationHop struct {
	RunID       string          `json:"run_id"`
	Playbook    string          `json:"playbook"`        // series_id
	Usage       *audit.RunUsage `json:"usage,omitempty"` // see TriageChapter.Usage
	Outcome     string          `json:"outcome"`
	EscalatedTo string          `json:"escalated_to,omitempty"`
	// TransitionedTo mirrors EscalatedTo for the other half of "what did this
	// hop's own response point to next" — non-empty when this hop emitted a
	// same-domain TRANSITION_TO rather than a cross-domain ESCALATE_TO (never
	// both). A hop can land here via TRANSITION_TO and still itself emit
	// TRANSITION_TO onward — e.g. pbs_sysadmin_host_triage, reached by
	// ESCALATE_TO, itself transitions to pbs_pgbackrest_health_triage, which
	// is still triage-type and belongs here too, not in Remediation.
	TransitionedTo   string                   `json:"transitioned_to,omitempty"`
	Findings         string                   `json:"findings,omitempty"`
	DiagnosticReport *audit.DiagnosticReport  `json:"diagnostic_report,omitempty"`
	Steps            []*audit.PlaybookRunStep `json:"steps,omitempty"`
	Transcript       string                   `json:"transcript,omitempty"`
	TraceID          string                   `json:"trace_id,omitempty"`
	StartedAt        time.Time                `json:"started_at"`
	CompletedAt      *time.Time               `json:"completed_at,omitempty"`
	// HasMismatch/HasTargetDrift/HasProtocolViolation/HasUnverifiedEvidence/
	// UnverifiedEvidence/UnverifiedEvidenceSecondary — see TriageChapter's doc comment.
	HasMismatch                 bool     `json:"has_mismatch,omitempty"`
	HasTargetDrift              bool     `json:"has_target_drift,omitempty"`
	HasProtocolViolation        bool     `json:"has_protocol_violation,omitempty"`
	HasUnverifiedEvidence       bool     `json:"has_unverified_evidence,omitempty"`
	UnverifiedEvidence          []string `json:"unverified_evidence,omitempty"`
	UnverifiedEvidenceSecondary []string `json:"unverified_evidence_secondary,omitempty"`
	// SawSignalLine — see TriageChapter's doc comment.
	SawSignalLine bool `json:"saw_signal_line,omitempty"`
	// ObjectiveEvidenceConfirmed/Unconfirmed — see TriageChapter's doc comment.
	ObjectiveEvidenceConfirmed   []string `json:"objective_evidence_confirmed,omitempty"`
	ObjectiveEvidenceUnconfirmed []string `json:"objective_evidence_unconfirmed,omitempty"`
}

// handleGetIncident handles GET /api/v1/incidents/{runID}.
// Assembles a unified IncidentNarrative from triage run, gate event,
// remediation run, and feedback.
// errIncidentNotFound is entryRunOfIncident's answer for an unknown incident.
var errIncidentNotFound = errors.New("incident not found")

// entryRunOfIncident reads an incident from auditd and returns its entry run: the
// playbook run the incident's narrative is keyed by. "" with no error means the
// incident exists but has no entry run.
func (g *Gateway) entryRunOfIncident(ctx context.Context, incidentID string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(g.auditURL, "/")+"/v1/incidents/"+incidentID, nil)
	if err != nil {
		return "", err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx2))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", errIncidentNotFound
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var inc struct {
		EntryRunID string `json:"entry_run_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inc); err != nil {
		return "", err
	}
	return inc.EntryRunID, nil
}

func (g *Gateway) handleGetIncident(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("runID")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "runID is required")
		return
	}

	// An incident ID (inc_…) names the same thing as its entry run: the narrative
	// is keyed by the entry run, so resolve one to the other.
	if strings.HasPrefix(runID, "inc_") {
		entry, err := g.entryRunOfIncident(r.Context(), runID)
		switch {
		case errors.Is(err, errIncidentNotFound):
			writeError(w, http.StatusNotFound, "incident not found")
			return
		case err != nil:
			slog.Error("handleGetIncident: failed to resolve incident", "incident_id", runID, "err", err)
			writeError(w, http.StatusBadGateway, "could not look up the incident in the audit service: "+err.Error())
			return
		case entry == "":
			writeError(w, http.StatusNotFound, "incident "+runID+" has no entry run to show a narrative for")
			return
		}
		runID = entry
	}

	// 1. Fetch the triage run.
	run, err := g.fetchPlaybookRun(r.Context(), runID)
	if err != nil {
		if strings.Contains(err.Error(), "not found") {
			writeError(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("handleGetIncident: failed to fetch triage run", "run_id", runID, "err", err)
		writeError(w, http.StatusInternalServerError, "failed to fetch run")
		return
	}

	// hops is fetched here, ahead of the classification loop below, so each
	// chapter's own hopVerificationFlags window can be bounded by the NEXT
	// hop's StartedAt rather than this hop's own CompletedAt. CompletedAt is
	// too fragile a boundary: it can be recorded with a timestamp at or
	// before some event that still genuinely belongs to this same hop (e.g.
	// clock/goroutine-scheduling variance), which would wrongly exclude that
	// event — found via a real test failure after first shipping a
	// CompletedAt-bounded version of this fix. Hops run strictly
	// sequentially within one auto-chain, so "the next hop hadn't started
	// yet" is a race-free boundary that doesn't depend on exactly when
	// CompletedAt gets stamped. The last hop in the chain (whichever chapter
	// it becomes) has no next hop, so its window stays unbounded, same as
	// before.
	hops := g.fetchEscalationHops(r.Context(), runID)
	var triageWindowEnd time.Time
	if len(hops) > 0 {
		triageWindowEnd = hops[0].StartedAt
	}

	// eventsCache dedupes FetchDelegationVerificationEvents calls when two
	// chapters share a trace_id (e.g. an agent that ran triage and remediation
	// in one session — buildJourneyRefs already merges this case for the
	// Journeys[] list; this cache prevents fetching the same trace's events
	// twice for the flags below). Unlike a whole-trace Journey lookup, the raw
	// events are further narrowed per-chapter by hopVerificationFlags below —
	// necessary because force-mode auto-chaining can put multiple hops under
	// one shared trace_id (chainEscalation) when the caller supplies its own
	// X-Trace-ID, and a whole-trace aggregate can't distinguish between them
	// (found live via the real 3-hop DB→sysadmin→K8s chain: a later hop's
	// genuine mismatch was leaking backward onto an earlier, actually-clean
	// hop's reported HasMismatch).
	eventsCache := make(map[string][]audit.Event)
	lookupTraceEvents := func(traceID string) []audit.Event {
		if traceID == "" {
			return nil
		}
		if events, ok := eventsCache[traceID]; ok {
			return events
		}
		events := audit.FetchDelegationVerificationEvents(g.auditURL, g.auditAPIKey, traceID, run.StartedAt)
		eventsCache[traceID] = events
		return events
	}

	// oevEventsCache mirrors eventsCache above, for objective_evidence events
	// (a separate event_type, so a separate auditd query) — same dedup reason,
	// same reason the per-chapter window still matters below (a force-mode
	// auto-chain hop sharing a trace_id with another hop must not have that
	// other hop's evidence leak onto its own chapter, same bug class
	// hopVerificationFlags's own windowing already guards against for
	// mismatch/target_drift).
	oevEventsCache := make(map[string][]audit.Event)
	lookupOEVEvents := func(traceID string) []audit.Event {
		if traceID == "" {
			return nil
		}
		if events, ok := oevEventsCache[traceID]; ok {
			return events
		}
		events := audit.FetchObjectiveEvidenceEvents(g.auditURL, g.auditAPIKey, traceID, run.StartedAt)
		oevEventsCache[traceID] = events
		return events
	}

	narrative := IncidentNarrative{
		IncidentID:     runID,
		StartedAt:      run.StartedAt,
		Operator:       run.Operator,
		TriggerContext: run.TriggerContext,
		Triage: TriageChapter{
			RunID:            run.RunID,
			Playbook:         run.SeriesID,
			Findings:         run.FindingsSummary,
			DiagnosticReport: run.DiagnosticReport,
			Transcript:       run.AgentTranscript,
			TraceID:          run.TraceID,
			SawSignalLine:    run.SawSignalLine,
		},
	}
	narrative.Triage.HasMismatch, narrative.Triage.HasTargetDrift, narrative.Triage.HasProtocolViolation =
		hopVerificationFlags(lookupTraceEvents(run.TraceID), run.StartedAt, triageWindowEnd)
	narrative.Triage.UnverifiedEvidence, narrative.Triage.UnverifiedEvidenceSecondary =
		hopUnverifiedEvidence(lookupTraceEvents(run.TraceID), run.StartedAt, triageWindowEnd)
	narrative.Triage.HasUnverifiedEvidence = len(narrative.Triage.UnverifiedEvidence) > 0
	narrative.Triage.ObjectiveEvidenceConfirmed, narrative.Triage.ObjectiveEvidenceUnconfirmed = hopObjectiveEvidence(
		lookupOEVEvents(run.TraceID), run.StartedAt, triageWindowEnd,
		evidence.HopOutcome{Report: run.DiagnosticReport, RawText: run.AgentTranscript, SawSignalLine: run.SawSignalLine})

	// 2. Gate chapter — present when triage was an informed gate.
	isGated := run.Outcome == audit.OutcomeTransitioned ||
		run.Outcome == audit.OutcomeEscalated ||
		run.Outcome == audit.OutcomeAbandoned

	if isGated || run.Outcome == audit.OutcomeGatePending {
		gate := &GateChapter{GateReason: run.GateReason}
		switch run.Outcome {
		case audit.OutcomeTransitioned, audit.OutcomeEscalated:
			gate.Resolution = "approved"
		case audit.OutcomeAbandoned:
			gate.Resolution = "denied"
		default:
			gate.Resolution = "pending"
		}
		// Enrich gate chapter from the gate_acknowledged audit event.
		if event := g.fetchGateAcknowledgedEvent(r.Context(), runID); event != nil {
			gate.AcknowledgedAt = event.Timestamp
			gate.Reason = ""
			if event.Output != nil {
				gate.Reason = event.Output.Response
			}
			// Extract resolvedBy from reasoning chain: "operator {X} acknowledged..."
			if len(event.Decision.ReasoningChain) > 0 {
				chain0 := event.Decision.ReasoningChain[0]
				if parts := strings.SplitN(chain0, " acknowledged", 2); len(parts) == 2 {
					gate.ApprovedBy = strings.TrimPrefix(parts[0], "operator ")
				}
			}
		}
		narrative.Gate = gate
	}

	// 3. Escalation hops — every run that followed the triage run, walked to
	// completion (not just one hop). Each hop is classified by its OWN active
	// playbook's playbook_type, not by which signal its predecessor emitted:
	// a hop whose playbook is playbook_type "remediation" is the Remediation
	// chapter — singular, wherever it falls in the chain; every other hop is
	// a diagnosis hop (Escalations), regardless of whether it was reached via
	// ESCALATE_TO (cross-domain) or TRANSITION_TO (same-domain triage->triage
	// hand-off, e.g. pbs_sysadmin_host_triage -> pbs_pgbackrest_health_triage).
	// Classifying by "reached via TRANSITION_TO" alone (the pre-2026-10-07
	// rule) assumed TRANSITION_TO always points straight at the remediation
	// playbook — true until a same-domain triage->triage TRANSITION_TO was
	// introduced, at which point it misclassified that triage hop as
	// Remediation and broke the walk right there, silently dropping the real
	// remediation hop that followed (found live on a real 4-hop
	// db-pgdata-corrupted chain: pbs_pgbackrest_restore_remediate never
	// appeared in the narrative at all). Classification still stops at the
	// first true remediation hop found; a remediation run that itself
	// further escalates is out of scope for now.
	//
	// Each hop also gets a lookupTraceEvents call for HasMismatch/HasTargetDrift,
	// plus one isRemediationPlaybook lookup for classification. This is
	// sequential, matching fetchRunSteps just below it and the rest of this
	// file/package's convention (no goroutine fan-out anywhere in
	// cmd/gateway) — worst case (maxEscalationHops = 20) this roughly triples
	// the original per-hop round-trip count, the same risk class as the
	// fetchRunSteps calls already here, not a new one.
	// hops was already fetched above (needed early for triageWindowEnd).

	// isRemediationPlaybook looks up seriesID's active playbook and reports
	// whether it is playbook_type "remediation" — cached per series_id since
	// a chain can in principle revisit the same series (e.g. a retry loop).
	// Fails open to false (treat as a diagnosis hop) on a lookup error,
	// matching this function's existing "never guess a hop into Remediation
	// without confirmation" discipline.
	playbookTypeCache := make(map[string]bool)
	isRemediationPlaybook := func(seriesID string) bool {
		if v, ok := playbookTypeCache[seriesID]; ok {
			return v
		}
		pb, err := g.fetchPlaybookBySeriesID(r.Context(), seriesID)
		v := err == nil && pb.PlaybookType == "remediation"
		playbookTypeCache[seriesID] = v
		return v
	}

	var classified []*audit.PlaybookRun
	var remediationRunID string
	for i, hop := range hops {
		classified = append(classified, hop)
		var hopWindowEnd time.Time
		if i+1 < len(hops) {
			hopWindowEnd = hops[i+1].StartedAt
		}
		if isRemediationPlaybook(hop.SeriesID) {
			steps, _ := g.fetchRunSteps(r.Context(), hop.RunID)
			rem := &RemediationChapter{
				RunID:         hop.RunID,
				Playbook:      hop.SeriesID,
				Outcome:       hop.Outcome,
				Steps:         steps,
				Findings:      hop.FindingsSummary,
				Transcript:    hop.AgentTranscript,
				TraceID:       hop.TraceID,
				SawSignalLine: hop.SawSignalLine,
			}
			rem.HasMismatch, rem.HasTargetDrift, rem.HasProtocolViolation =
				hopVerificationFlags(lookupTraceEvents(hop.TraceID), hop.StartedAt, hopWindowEnd)
			rem.UnverifiedEvidence, rem.UnverifiedEvidenceSecondary =
				hopUnverifiedEvidence(lookupTraceEvents(hop.TraceID), hop.StartedAt, hopWindowEnd)
			rem.HasUnverifiedEvidence = len(rem.UnverifiedEvidence) > 0
			rem.ObjectiveEvidenceConfirmed, rem.ObjectiveEvidenceUnconfirmed = hopObjectiveEvidence(
				lookupOEVEvents(hop.TraceID), hop.StartedAt, hopWindowEnd,
				evidence.HopOutcome{Report: hop.DiagnosticReport, RawText: hop.AgentTranscript, SawSignalLine: hop.SawSignalLine})
			narrative.Remediation = rem
			remediationRunID = hop.RunID
			break
		}

		// Still a diagnosis hop: this playbook's own type isn't "remediation".
		hopSteps, _ := g.fetchRunSteps(r.Context(), hop.RunID)
		eh := EscalationHop{
			RunID:            hop.RunID,
			Playbook:         hop.SeriesID,
			Outcome:          hop.Outcome,
			EscalatedTo:      hop.EscalatedTo,
			TransitionedTo:   hop.TransitionedTo,
			Findings:         hop.FindingsSummary,
			DiagnosticReport: hop.DiagnosticReport,
			Steps:            hopSteps,
			Transcript:       hop.AgentTranscript,
			TraceID:          hop.TraceID,
			StartedAt:        hop.StartedAt,
			SawSignalLine:    hop.SawSignalLine,
		}
		eh.HasMismatch, eh.HasTargetDrift, eh.HasProtocolViolation =
			hopVerificationFlags(lookupTraceEvents(hop.TraceID), hop.StartedAt, hopWindowEnd)
		eh.UnverifiedEvidence, eh.UnverifiedEvidenceSecondary =
			hopUnverifiedEvidence(lookupTraceEvents(hop.TraceID), hop.StartedAt, hopWindowEnd)
		eh.HasUnverifiedEvidence = len(eh.UnverifiedEvidence) > 0
		eh.ObjectiveEvidenceConfirmed, eh.ObjectiveEvidenceUnconfirmed = hopObjectiveEvidence(
			lookupOEVEvents(hop.TraceID), hop.StartedAt, hopWindowEnd,
			evidence.HopOutcome{Report: hop.DiagnosticReport, RawText: hop.AgentTranscript, SawSignalLine: hop.SawSignalLine})
		if !hop.CompletedAt.IsZero() {
			t := hop.CompletedAt
			eh.CompletedAt = &t
		}
		narrative.Escalations = append(narrative.Escalations, eh)
	}

	if len(classified) > 0 {
		terminal := classified[len(classified)-1]
		if !terminal.CompletedAt.IsZero() {
			t := terminal.CompletedAt
			narrative.ResolvedAt = &t
			narrative.DurationSec = t.Sub(run.StartedAt).Seconds()
		}
	} else if !run.CompletedAt.IsZero() && run.Outcome != audit.OutcomeGatePending {
		t := run.CompletedAt
		narrative.ResolvedAt = &t
		narrative.DurationSec = t.Sub(run.StartedAt).Seconds()
	}
	narrative.Journeys = buildJourneyRefs(run, classified, remediationRunID)

	// The recovery decision, if the incident had one: plans shown, the gate,
	// and what the restore decided. Looked up by the journeys' traces and the
	// run itself.
	narrative.RecoveryDecisions = g.fetchRecoveryDecisions(runID, narrative.Journeys, run.StartedAt)

	// 4. Feedback — all operator feedback slots for this incident.
	narrative.Feedback = g.fetchAllRunFeedback(r.Context(), runID)

	// 5. Evaluation — automated faulttest eval scores.
	narrative.Evaluation = g.fetchRunEvaluation(r.Context(), runID)

	// 6. IncidentRecord — the v0.29 incidents-table row, if one exists for
	// this run. Reuses the same fetchIncidentByEntryRunID already used by
	// classifyIncidentAttribution/closeIncidentRecord/triggerIncidentBundle
	// (playbooks.go) rather than a new client — best-effort/fail-open, same
	// as every other join above: a pre-v0.29 or never-tracked run, or a
	// lookup error, simply leaves this nil rather than failing the request.
	if inc, err := g.fetchIncidentByEntryRunID(r.Context(), runID); err != nil {
		slog.Warn("handleGetIncident: could not look up incident record", "run_id", runID, "err", err)
	} else {
		narrative.IncidentRecord = inc
	}

	// What each hop used and what ran it, from the hop's own run.
	g.attachRunUsage(r.Context(), &narrative)

	writeJSON(w, http.StatusOK, narrative)
}

// fetchGateAcknowledgedEvent fetches the gate_acknowledged audit event for runID.
func (g *Gateway) fetchGateAcknowledgedEvent(ctx context.Context, runID string) *audit.Event {
	if g.auditURL == "" {
		return nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/events?trace_id=" + runID + "&event_type=gate_acknowledged&limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	defer resp.Body.Close()
	var events []audit.Event
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil || len(events) == 0 {
		return nil
	}
	return &events[0]
}

// hopVerificationFlags computes HasMismatch/HasTargetDrift/HasProtocolViolation
// for one hop by filtering the trace's delegation_verification events to those
// recorded within this hop's own [start, end) window — end exclusive when
// non-zero, unbounded when zero (still-open/most-recent hop). Needed because
// force-mode auto-chaining can put multiple hops under one shared trace_id
// (chainEscalation) when the caller supplies its own X-Trace-ID — a whole-trace
// aggregate can't distinguish between them; found live via the real 3-hop
// DB→sysadmin→K8s chain, where a later hop's genuine mismatch was leaking backward
// onto an earlier, actually-clean hop. UnverifiedEvidence's own hop-scoped
// computation lives in hopUnverifiedEvidence below (it returns the actual
// quotes, not just a bool — see that function's doc comment for why).
func hopVerificationFlags(events []audit.Event, start, end time.Time) (hasMismatch, hasTargetDrift, hasProtocolViolation bool) {
	for _, ev := range events {
		dv := ev.DelegationVerification
		if dv == nil || ev.Timestamp.Before(start) {
			continue
		}
		if !end.IsZero() && !ev.Timestamp.Before(end) {
			continue
		}
		hasMismatch = hasMismatch || dv.Mismatch
		hasTargetDrift = hasTargetDrift || len(dv.TargetDrift) > 0
		hasProtocolViolation = hasProtocolViolation || dv.ProtocolViolation
	}
	return
}

// hopUnverifiedEvidence computes UnverifiedEvidence/UnverifiedEvidenceSecondary
// for one hop, time-windowed the same way hopVerificationFlags is (same
// cross-hop-leak reasoning). Returns the actual flagged quotes rather than a
// bool — found live 2026-09-07: reconstructing which hypothesis a flagged
// quote belonged to, and what it actually said, required querying the raw
// audit trail by hand; a plain HasUnverifiedEvidence bool doesn't tell a
// reader anything actionable. Each quote is already prefixed with its owning
// hypothesis's text by checkEvidenceProvenance (playbooks.go), so no further
// lookup is needed here — this just accumulates and dedupes across events in
// the window, mirroring hopObjectiveEvidence's shape.
func hopUnverifiedEvidence(events []audit.Event, start, end time.Time) (primary, secondary []string) {
	seenPrimary, seenSecondary := map[string]bool{}, map[string]bool{}
	for _, ev := range events {
		dv := ev.DelegationVerification
		if dv == nil || ev.Timestamp.Before(start) {
			continue
		}
		if !end.IsZero() && !ev.Timestamp.Before(end) {
			continue
		}
		for _, q := range dv.UnverifiedEvidence {
			if !seenPrimary[q] {
				seenPrimary[q] = true
				primary = append(primary, q)
			}
		}
		for _, q := range dv.UnverifiedEvidenceSecondary {
			if !seenSecondary[q] {
				seenSecondary[q] = true
				secondary = append(secondary, q)
			}
		}
	}
	return primary, secondary
}

// hopObjectiveEvidence computes ObjectiveEvidenceConfirmed/Unconfirmed for one
// hop — the incident-narrative counterpart to objectiveEvidenceSignals
// (playbooks.go), which computes the same thing live during a chain's own
// request. Time-windowed to [start, end) for the same reason
// hopVerificationFlags is: a force-mode auto-chain can put multiple hops
// under one shared trace_id, and an unbounded scan would leak a later hop's
// evidence backward onto an earlier, unrelated chapter.
func hopObjectiveEvidence(events []audit.Event, start, end time.Time, outcome evidence.HopOutcome) (confirmed, unconfirmed []string) {
	var windowed []audit.Event
	for _, ev := range events {
		if ev.Timestamp.Before(start) {
			continue
		}
		if !end.IsZero() && !ev.Timestamp.Before(end) {
			continue
		}
		windowed = append(windowed, ev)
	}
	all, unconf := objectiveEvidenceSignals(windowed, outcome)
	return splitConfirmedUnconfirmed(all, unconf)
}

// maxEscalationHops bounds how many prior_run_id hops handleGetIncident will
// walk when assembling an incident narrative. This is a read-path
// runaway/cycle guard only — it is intentionally independent of, and larger
// than, playbooks.go's maxChainDepth (5), which is a live auto-chaining
// *policy* enforced during a single POST /playbooks/{id}/run request. This
// endpoint must be able to fully replay any historical incident even if that
// policy value changes in the future, so the two constants are deliberately
// unrelated.
const maxEscalationHops = 20

// fetchNextHop finds the run whose prior_run_id equals runID — i.e. the run
// that runID escalated or transitioned into — or nil if none exists (yet).
// This is the single-hop primitive fetchEscalationHops uses to walk forward.
func (g *Gateway) fetchNextHop(ctx context.Context, runID string) *audit.PlaybookRun {
	if g.auditURL == "" {
		return nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs?prior_run_id=" + runID + "&limit=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil
	}
	var result struct {
		Runs []*audit.PlaybookRun `json:"runs"`
	}
	if err := json.Unmarshal(body, &result); err != nil || len(result.Runs) == 0 {
		return nil
	}
	return result.Runs[0]
}

// fetchEscalationHops walks the prior_run_id chain starting from triageRunID,
// returning every subsequent PlaybookRun in chronological order: hops[0] is
// the immediate escalation from triage, hops[len(hops)-1] is the last run
// found. Returns an empty slice when the triage run has no follow-on runs.
// Stops early (logging a warning) on a detected cycle or once
// maxEscalationHops is reached, returning whatever was collected so far
// rather than failing the whole request.
func (g *Gateway) fetchEscalationHops(ctx context.Context, triageRunID string) []*audit.PlaybookRun {
	var hops []*audit.PlaybookRun
	seen := map[string]bool{triageRunID: true}
	cursor := triageRunID
	for i := 0; i < maxEscalationHops; i++ {
		next := g.fetchNextHop(ctx, cursor)
		if next == nil {
			return hops
		}
		if seen[next.RunID] {
			slog.Warn("fetchEscalationHops: cycle detected, stopping walk",
				"triage_run_id", triageRunID, "repeated_run_id", next.RunID)
			return hops
		}
		seen[next.RunID] = true
		hops = append(hops, next)
		cursor = next.RunID
	}
	slog.Warn("fetchEscalationHops: hit maxEscalationHops without reaching a terminal run",
		"triage_run_id", triageRunID, "max_hops", maxEscalationHops)
	return hops
}

// buildJourneyRefs assembles one audit.IncidentJourneyRef per phase of the
// incident: triage, any intermediate escalation hops, and the terminal
// remediation hop (if the chain reached one). Intermediate hops are labeled
// "escalation:1", "escalation:2", etc.; the hop whose RunID matches
// remediationRunID (pass "" if the chain never reached a remediation-type
// playbook) is labeled "remediation" regardless of its position in the
// chain. This is a pure function — the remediation/escalation classification
// itself (which requires a playbook_type lookup) happens once in the caller
// and is passed in by RunID, rather than re-derived here from
// hop.TransitionedTo; re-deriving it from TransitionedTo alone was the
// pre-2026-10-07 bug (see the Remediation field's doc comment above).
// Adjacent phases that share a non-empty trace_id (the agent handled both in
// a single session) are merged into one "phaseA+phaseB" entry, generalizing
// the historical "triage+remediation" merge to N-hop chains.
func buildJourneyRefs(run *audit.PlaybookRun, hops []*audit.PlaybookRun, remediationRunID string) []audit.IncidentJourneyRef {
	type labeled struct{ phase, traceID string }
	all := []labeled{{phase: "triage", traceID: run.TraceID}}

	escalationNum := 0
	for _, hop := range hops {
		var phase string
		if remediationRunID != "" && hop.RunID == remediationRunID {
			phase = "remediation"
		} else {
			escalationNum++
			phase = fmt.Sprintf("escalation:%d", escalationNum)
		}
		all = append(all, labeled{phase: phase, traceID: hop.TraceID})
	}

	var refs []audit.IncidentJourneyRef
	for i := 0; i < len(all); i++ {
		if all[i].traceID == "" {
			continue
		}
		phase, trace := all[i].phase, all[i].traceID
		for i+1 < len(all) && all[i+1].traceID == trace {
			phase += "+" + all[i+1].phase
			i++
		}
		refs = append(refs, audit.IncidentJourneyRef{Phase: phase, TraceID: trace})
	}
	return refs
}

// fetchAllRunFeedback fetches all operator feedback records for a run (up to four:
// triage/at_gate, triage/post_incident, remediation/at_gate, remediation/post_incident).
func (g *Gateway) fetchAllRunFeedback(ctx context.Context, runID string) []audit.RunFeedback {
	if g.auditURL == "" {
		return nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/feedback"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	defer resp.Body.Close()
	var envelope struct {
		Feedback []audit.RunFeedback `json:"feedback"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		return nil
	}
	return envelope.Feedback
}

// fetchRunEvaluation fetches automated eval scores for a run. Returns nil when none recorded.
func (g *Gateway) fetchRunEvaluation(ctx context.Context, runID string) *audit.RunEvaluation {
	if g.auditURL == "" {
		return nil
	}
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/fleet/playbook-runs/" + runID + "/evaluation"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		return nil
	}
	defer resp.Body.Close()
	var ev audit.RunEvaluation
	if err := json.NewDecoder(resp.Body).Decode(&ev); err != nil || ev.RunID == "" {
		return nil
	}
	return &ev
}
