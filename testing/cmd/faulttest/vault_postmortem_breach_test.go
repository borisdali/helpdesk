package main

import (
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// withIncident sets what the outcome stage recorded about the incident's length and
// what the objectives in force were, on a restore built by restoreDecisions.
func withIncident(ds []narrativeRecoveryDecision, incidentSecs int64, rto *int64) []narrativeRecoveryDecision {
	out := ds[len(ds)-1].Decision
	out.IncidentSeconds = &incidentSecs
	ds[len(ds)-1].Decision = out
	if rto != nil {
		ds[0].Decision.Objectives = &audit.ObjectivesInForce{RTOSeconds: rto}
	}
	return ds
}

// withGate puts an approved (or denied) gate stage, with an acknowledged breach of the given
// objectives, in front of the restore.
func withGate(ds []narrativeRecoveryDecision, decision string, acknowledged bool, breaches ...string) []narrativeRecoveryDecision {
	gate := narrativeRecoveryDecision{
		At: ds[0].At.Add(10 * time.Second),
		Decision: audit.RecoveryDecision{
			Stage: audit.RecoveryStageGate, Decision: decision,
			Approval: &audit.ApprovalFacts{AcknowledgedBreach: acknowledged, Breaches: breaches},
		},
	}
	return append([]narrativeRecoveryDecision{ds[0], gate}, ds[1:]...)
}

func kinds(bs []recoveryBreach) []string {
	var k []string
	for _, b := range bs {
		k = append(k, b.Key())
	}
	return k
}

func TestRecoveryBreaches(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	rto := ptr64(3600)

	cases := []struct {
		name string
		ds   []narrativeRecoveryDecision
		want []string
	}{
		{"no recovery decision at all", nil, nil},
		{"met the rto and its plan",
			withIncident(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), 3000, rto), nil},
		{"incident longer than the rto",
			withIncident(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), 4*3600, rto), []string{"rto"}},
		{"incident exactly at the rto is not a breach",
			withIncident(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), 3600, rto), nil},
		{"restore longer than its plan",
			withIncident(restoreDecisions(at, 1800, "history_p90", 2400, "resolved"), 3000, rto), []string{"plan"}},
		{"both",
			withIncident(restoreDecisions(at, 1800, "drill_p90", 2400, "resolved"), 4*3600, rto), []string{"rto", "plan"}},
		{"no rto recorded: the incident length has nothing to be set against",
			withIncident(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), 99999, nil), nil},
		{"a plan taken from the declared rto is checked as the rto, not twice",
			withIncident(restoreDecisions(at, 1800, "", 2400, "resolved"), 3000, rto), nil},
		// The value a real record carries (seen on the first real incident), as opposed to the empty
		// one of older records: both mean the plan assumed nothing of its own.
		{"a plan whose basis is declared_rto is the rto restated, not a prediction",
			withIncident(restoreDecisions(at, 1800, "declared_rto", 2400, "resolved"), 3000, rto), nil},
		{"a restore that did not end resolved has no restore time to set against its plan",
			withIncident(restoreDecisions(at, 1800, "history_p90", 5000, "escalated"), 3000, rto), nil},
		{"a failed recovery that ran past the rto is still a breach of it",
			withIncident(restoreDecisions(at, 1800, "history_p90", 5000, "failed"), 4*3600, rto), []string{"rto"}},
		{"acknowledged at the gate",
			withIncident(withGate(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), audit.RecoveryDecisionApproved, true, "rpo", "availability_budget"), 3000, rto),
			[]string{"acknowledged:rpo", "acknowledged:availability_budget"}},
		{"a gate that named breaches but whose approver acknowledged none",
			withGate(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), audit.RecoveryDecisionApproved, false, "rpo"), nil},
		{"a denied gate accepted nothing",
			withGate(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), audit.RecoveryDecisionDenied, true, "rpo"), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := kinds(recoveryBreaches(c.ds))
			if strings.Join(got, ",") != strings.Join(c.want, ",") {
				t.Errorf("breaches = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRecoveryBreaches_AcknowledgementNamedOnceWhenTwoStagesRecordIt(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	ds := withGate(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), audit.RecoveryDecisionApproved, true, "rpo")
	// The execution stage carries the same approval.
	for i := range ds {
		if ds[i].Decision.Stage == audit.RecoveryStageExecution {
			ds[i].Decision.Approval = &audit.ApprovalFacts{AcknowledgedBreach: true, Breaches: []string{"rpo"}}
		}
	}
	if got := kinds(recoveryBreaches(ds)); len(got) != 1 || got[0] != "acknowledged:rpo" {
		t.Errorf("breaches = %v, want one acknowledged:rpo", got)
	}
}

func TestRecoveryBreaches_PlanAndRTOUseTheDurationEachIsAbout(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	// The hop took 20 minutes against a plan of 30 and an rto of 30: it met both. The incident
	// ran 2 hours, because the approval waited. Only the incident figure is set against the rto.
	ds := withIncident(restoreDecisions(at, 1800, "history_p90", 1200, "resolved"), 7200, ptr64(1800))
	got := recoveryBreaches(ds)
	if len(got) != 1 || got[0].Kind != breachRTO || got[0].ActualSeconds != 7200 || got[0].LimitSeconds != 1800 {
		t.Fatalf("breaches = %+v, want one rto breach of 7200 against 1800", got)
	}
	// And the reverse: the hop overran its plan while the incident, short, met the rto.
	ds = withIncident(restoreDecisions(at, 600, "history_p90", 1200, "resolved"), 1500, ptr64(1800))
	got = recoveryBreaches(ds)
	if len(got) != 1 || got[0].Kind != breachPlan || got[0].ActualSeconds != 1200 || got[0].LimitSeconds != 600 || got[0].Basis != "history_p90" {
		t.Fatalf("breaches = %+v, want one plan breach of 1200 against 600", got)
	}
}

func TestBreachNoteText(t *testing.T) {
	cases := []struct {
		b    recoveryBreach
		want []string
	}{
		{recoveryBreach{Kind: breachRTO, ActualSeconds: 4 * 3600, LimitSeconds: 3600, Path: "point-in-time restore"},
			[]string{"On run plr_9", "recovery of prod by point-in-time restore", "took 4h 00m of incident time against an rto of 1h 00m"}},
		{recoveryBreach{Kind: breachPlan, ActualSeconds: 2400, LimitSeconds: 1800, Basis: "history_p90"},
			[]string{"took 40m 00s against the 30m 00s its plan assumed", "the p90 of past restores"}},
		{recoveryBreach{Kind: breachAcknowledged, Objective: "rpo"},
			[]string{"approved with an acknowledged breach of the rpo objective"}},
	}
	for _, c := range cases {
		got := breachNoteText(c.b, "prod", "plr_9")
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("note text lacks %q:\n%s", w, got)
			}
		}
		if !strings.Contains(got, "Consider whether this path should be used again") {
			t.Errorf("a note is advice, and says so:\n%s", got)
		}
	}
	if got := breachNoteText(recoveryBreach{Kind: "nonsense"}, "prod", "plr_9"); got != "" {
		t.Errorf("an unknown kind has no words, got %q", got)
	}
	if got := breachNoteText(recoveryBreach{Kind: breachRTO, ActualSeconds: 2, LimitSeconds: 1}, "", "plr_9"); !strings.Contains(got, "a recovery") {
		t.Errorf("a missing target reads as a recovery, got %q", got)
	}
}

// A note is advice about a path on a server. It names no person and passes no judgment on one,
// whatever the breach.
func TestBreachNoteText_IsBlameless(t *testing.T) {
	banned := []string{"mistake", "fault", "blame", "should have", "failed to", "negligen", "careless", "@", "operator", "approver", "approved by"}
	for _, b := range []recoveryBreach{
		{Kind: breachRTO, ActualSeconds: 9000, LimitSeconds: 3600, Path: "point-in-time restore"},
		{Kind: breachPlan, ActualSeconds: 2400, LimitSeconds: 1800, Basis: "drill_longest"},
		{Kind: breachAcknowledged, Objective: "availability_budget", Path: "restore"},
	} {
		text := strings.ToLower(breachNoteText(b, "prod", "plr_9"))
		for _, w := range banned {
			if strings.Contains(text, w) {
				t.Errorf("%s note text contains %q, which names or judges a person:\n%s", b.Kind, w, text)
			}
		}
	}
}
