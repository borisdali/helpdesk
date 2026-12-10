package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/testing/faultlib"
)

// Every flag a hop can carry is printed with the layer that raised it.
func TestVerificationLines_EveryFlagCarriesItsLayer(t *testing.T) {
	v := verification{
		Mismatch: true, TargetDrift: true, ProtocolViolation: true,
		Unverified: []string{"primary quote"}, UnverifiedSecondary: []string{"rejected quote"},
		Confirmed: []string{"restart count 4"}, Unconfirmed: []string{"slot inactive"},
	}
	got := strings.Join(v.lines(), "\n")
	for _, want := range []string{
		"⚠ [Layer 2] an action or a tool call the model reported was not confirmed",
		"⚠ [Layer 2] a tool ran against a different target",
		"⚠ the response did not follow the diagnosis protocol",
		"⚠ [Layer 3] a quoted fact was found in no tool output: primary quote",
		"· [Layer 3] on a rejected hypothesis",
		"✓ [Layer 4] confirmed: restart count 4",
		"⚠ [Layer 4] not accounted for in the conclusion: slot inactive",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("lines lack %q:\n%s", want, got)
		}
	}
	if len((verification{}).lines()) != 0 {
		t.Error("a clean hop prints no verification lines")
	}
}

// An incident that went through more than one diagnosing hop shows each, labelled by how it was
// reached, and the runs of all of them can be cited.
func TestPostmortem_EscalationHopsAreShownAndCitable(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.Escalations = []narrativeEscalationHop{
		{RunID: "plr_h2", Playbook: "pbs_sysadmin", Outcome: "escalated", EscalatedTo: "sysadmin",
			Steps: []narrativeStep{{StepName: "a"}}, HasProtocolViolation: true},
		{RunID: "plr_h3", Playbook: "pbs_pgbackrest", Outcome: "transitioned", TransitionedTo: "pbs_restore"},
	}
	out, _ := buildPostmortem(postmortemInput{N: n}, "")
	for _, want := range []string{
		"Hop 2 (escalated to sysadmin): pbs_sysadmin (run plr_h2), escalated, 1 step(s)",
		"Hop 3 (transitioned to pbs_restore): pbs_pgbackrest (run plr_h3), transitioned",
		"**Hop 2 (escalated to sysadmin)** (pbs_sysadmin)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	ids := strings.Join(postmortemRunIDs(n), ",")
	if ids != "plr_b3,plr_h2,plr_h3,plr_b3r" {
		t.Errorf("citable runs = %s, want triage, both hops, then remediation", ids)
	}
}

func TestPmClip(t *testing.T) {
	if got := pmClip("  a \n b\tc ", 20); got != "a b c" {
		t.Errorf("clip collapses whitespace, got %q", got)
	}
	if got := pmClip("abcdefghij", 5); got != "abcd…" {
		t.Errorf("clip = %q, want abcd…", got)
	}
}

// Filing needs somewhere to file under; with none it files nothing and says why.
func TestFilePostmortemNotes_RefusesWhatItCannotPlace(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("nothing may be sent: %s %s", r.Method, r.URL.Path)
	}))
	defer srv.Close()
	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: srv.URL, OperatorID: "alice@example.com"}}
	breaches := []recoveryBreach{{Kind: breachRTO, ActualSeconds: 2, LimitSeconds: 1}}

	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.IncidentRecord = nil
	if _, err := filePostmortemNotes(cfg, postmortemInput{N: n}, breaches, "prod", "plr_b3"); err == nil || !strings.Contains(err.Error(), "no incident record") {
		t.Errorf("no incident record: err = %v", err)
	}
	n = restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.IncidentRecord.SeriesID = ""
	if _, err := filePostmortemNotes(cfg, postmortemInput{N: n}, breaches, "prod", "plr_b3"); err == nil || !strings.Contains(err.Error(), "no playbook series") {
		t.Errorf("no series: err = %v", err)
	}
	n = restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	if ids, err := filePostmortemNotes(cfg, postmortemInput{N: n}, nil, "prod", "plr_b3"); err != nil || ids != nil {
		t.Errorf("no breach: ids = %v, err = %v, want nothing filed and no error", ids, err)
	}
}

// An unresolved or unattributed incident has no class to compare with; the report is still built.
func TestGatherPostmortem_AnIncidentWithNoClassStillGetsAReport(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.IncidentRecord.Attribution = ""
	g := newPostmortemGateway(t, "real")
	g.Server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/incidents/plr_b3" {
			t.Errorf("an unattributed incident reads no listing: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"incident_id":"plr_b3","incident_record":{"incident_id":"inc_b3","entry_run_id":"plr_b3","target_key":"prod","status":"resolved","origin":"real"}}`)) //nolint:errcheck
	})
	in, err := gatherPostmortem(g.URL, "", "plr_b3")
	if err != nil {
		t.Fatal(err)
	}
	if in.Group != nil || in.GroupErr != "" {
		t.Errorf("group = %v, err = %q, want neither", in.Group, in.GroupErr)
	}
	out, _ := buildPostmortem(in, "")
	if !strings.Contains(out, "no failure class on record, or has not resolved") {
		t.Errorf("report:\n%s", out)
	}
}
