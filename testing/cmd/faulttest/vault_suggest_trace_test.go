package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// narrativeWith builds an incident narrative with a triage journey, and optionally a remediation run.
func narrativeWith(triageTrace, remediationRunID string) *incidentNarrative {
	return narrativeWithRemediation(triageTrace, remediationRunID, "")
}

// narrativeWithRemediation is narrativeWith with the remediation hop's own audit trace as well.
func narrativeWithRemediation(triageTrace, remediationRunID, remediationTrace string) *incidentNarrative {
	n := &incidentNarrative{}
	if triageTrace != "" {
		n.Journeys = []narrativeJourneyRef{{Phase: "triage", TraceID: triageTrace}}
	}
	if remediationRunID != "" || remediationTrace != "" {
		n.Remediation = &struct {
			RunID                        string          `json:"run_id"`
			Playbook                     string          `json:"playbook"`
			Usage                        *audit.RunUsage `json:"usage,omitempty"`
			Outcome                      string          `json:"outcome"`
			Findings                     string          `json:"findings,omitempty"`
			Transcript                   string          `json:"transcript,omitempty"`
			Steps                        []narrativeStep `json:"steps,omitempty"`
			TraceID                      string          `json:"trace_id,omitempty"`
			HasMismatch                  bool            `json:"has_mismatch,omitempty"`
			HasTargetDrift               bool            `json:"has_target_drift,omitempty"`
			HasProtocolViolation         bool            `json:"has_protocol_violation,omitempty"`
			HasUnverifiedEvidence        bool            `json:"has_unverified_evidence,omitempty"`
			UnverifiedEvidence           []string        `json:"unverified_evidence,omitempty"`
			UnverifiedEvidenceSecondary  []string        `json:"unverified_evidence_secondary,omitempty"`
			SawSignalLine                bool            `json:"saw_signal_line,omitempty"`
			ObjectiveEvidenceConfirmed   []string        `json:"objective_evidence_confirmed,omitempty"`
			ObjectiveEvidenceUnconfirmed []string        `json:"objective_evidence_unconfirmed,omitempty"`
		}{RunID: remediationRunID, TraceID: remediationTrace}
	}
	return n
}

// A draft of a remediation playbook is made from the remediation run: the fix is what it is about.
// The triage trace gives the model the investigation and none of the fix, and the draft picks up
// investigation steps that do not belong in a remediation playbook.
func TestTraceForPlaybookType(t *testing.T) {
	cases := []struct {
		name         string
		n            *incidentNarrative
		playbookType string
		wantTrace    string
		wantPhase    string
	}{
		// The hop's own audit trace is where its tool calls are filed; a run ID carries none (the
		// first version of this resolved to the run ID and from-trace found nothing under it).
		{"remediation playbook, the hop has its own trace", narrativeWithRemediation("tr_triage", "plr_remed", "tr_remed"), "remediation", "tr_remed", "remediation"},
		{"remediation playbook, the narrative names only the run", narrativeWith("tr_triage", "plr_remed"), "remediation", "plr_remed", "remediation"},
		{"remediation playbook, a trace and no run ID", narrativeWithRemediation("tr_triage", "", "tr_remed"), "remediation", "tr_remed", "remediation"},
		{"remediation playbook, incident never reached remediation: the triage trace is all there is", narrativeWith("tr_triage", ""), "remediation", "tr_triage", "triage"},
		{"triage playbook, with a remediation present: still the triage trace", narrativeWith("tr_triage", "plr_remed"), "triage", "tr_triage", "triage"},
		{"no playbook type (as before): the triage trace", narrativeWith("tr_triage", "plr_remed"), "", "tr_triage", "triage"},
		{"nothing to resolve to", narrativeWith("", ""), "remediation", "", ""},
		{"no narrative", nil, "remediation", "", ""},
	}
	for _, c := range cases {
		trace, phase := traceForPlaybookType(c.n, c.playbookType)
		if trace != c.wantTrace || phase != c.wantPhase {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, trace, phase, c.wantTrace, c.wantPhase)
		}
	}
}

func TestResolutionLabel(t *testing.T) {
	if got := resolutionLabel("triage"); got != "triage journey" {
		t.Errorf("triage label = %q", got)
	}
	if got := resolutionLabel("remediation"); !strings.Contains(got, "remediation run") || !strings.Contains(got, "remediation playbook") {
		t.Errorf("remediation label = %q, want it to say why the remediation run was used", got)
	}
}

// What the picker does end to end against a gateway: a remediation series resolves to the remediation
// run, anything else (and the old entry point) to the triage journey.
func TestPickRunForSuggestFor_ResolvesByPlaybookType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/incidents/") {
			json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
				"incident_id": "inc_1",
				"journeys":    []map[string]any{{"phase": "triage", "trace_id": "ft_triage_trace"}},
				"remediation": map[string]any{"run_id": "plr_remed_1", "trace_id": "ft_remed_trace", "playbook": "pbs_connection_remediate"},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"runs": []map[string]any{{"run_id": "plr_best", "outcome": "resolved"}}}) //nolint:errcheck
	}))
	defer srv.Close()

	got, run, err := pickRunForSuggestFor(srv.URL, "", "pbs_connection_remediate", "remediation")
	if err != nil || got != "ft_remed_trace" || run.RunID != "plr_best" {
		t.Errorf("remediation series: trace %q, run %q, err %v, want the remediation hop's trace ft_remed_trace chosen from plr_best", got, run.RunID, err)
	}
	if got, _, err := pickRunForSuggestFor(srv.URL, "", "pbs_connection_triage", "triage"); err != nil || got != "ft_triage_trace" {
		t.Errorf("triage series: trace %q, err %v, want the triage journey", got, err)
	}
	// The original entry point is unchanged: the triage journey.
	if got, _, err := pickRunForSuggest(srv.URL, "", "pbs_connection_remediate"); err != nil || got != "ft_triage_trace" {
		t.Errorf("pickRunForSuggest: trace %q, err %v, want the triage journey as before", got, err)
	}
}
