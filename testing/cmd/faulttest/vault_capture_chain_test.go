package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// Chain-aware matching (Phase A, item 2): the entry triage is not always the playbook that found the failure. A wrong one must not
// propose its own faults with confidence, and a hand-off entry (which escalates at once by design) must still find its faults.

// chainNarr builds the narrative of an incident whose chain went entry -> later... -> remediation (none when ""). extra is more
// top-level JSON, starting with a comma: a recovery decision, operator feedback.
func chainNarr(t *testing.T, entry string, later []string, remediation, extra string) *incidentNarrative {
	t.Helper()
	var esc []string
	for i, s := range later {
		esc = append(esc, fmt.Sprintf(`{"run_id":"plr_e%d","playbook":%q,"outcome":"transitioned"}`, i+2, s))
	}
	rem := ""
	if remediation != "" {
		rem = fmt.Sprintf(`,"remediation":{"run_id":"plr_r","playbook":%q,"outcome":"resolved"}`, remediation)
	}
	return narr(t, fmt.Sprintf(`{"incident_id":"plr_c","started_at":"2026-12-01T03:00:00Z","triage":{"run_id":"plr_c","playbook":%q},"escalations":[%s]%s,`+
		`"incident_record":{"incident_id":"inc_c","entry_run_id":"plr_c","series_id":%q,"origin":"real","status":"resolved","target_key":"prod"}%s}`,
		entry, strings.Join(esc, ","), rem, entry, extra))
}

const timeDecision = `,"recovery_decisions":[{"at":"2026-12-01T03:10:00Z","event_id":"e1","decision":{"stage":"execution","decision":"proceed","recovery_target":"time=2026-12-01T02:57:00Z"}}]`

func withRemediation(f faultlib.Failure, playbook string) faultlib.Failure {
	f.Remediation = faultlib.RemediationSpec{PlaybookID: playbook}
	return f
}

func TestChainOf_TheSeriesAnIncidentPassedThrough(t *testing.T) {
	n := chainNarr(t, "pbs_a", []string{"pbs_b", "pbs_a", "pbs_b", "", "pbs_c"}, "pbs_r", "")
	ch := chainOf(n)
	if ch.Entry != "pbs_a" || strings.Join(ch.Later, ",") != "pbs_b,pbs_c" || ch.Remediation != "pbs_r" {
		t.Fatalf("chain = %+v, want entry pbs_a, later pbs_b,pbs_c (no repeats, never the entry, none empty) and remediation pbs_r", ch)
	}
	if got := ch.path(); got != "pbs_a → pbs_b → pbs_c → pbs_r" {
		t.Errorf("path = %q", got)
	}
	for _, s := range []string{"pbs_a", "pbs_b", "pbs_c", "pbs_r"} {
		if !ch.has(s) {
			t.Errorf("has(%s) = false", s)
		}
	}
	if ch.has("") || ch.has("pbs_z") {
		t.Error("an empty or foreign series is not in the chain")
	}
	if only := chainOf(chainNarr(t, "pbs_a", nil, "", "")); only.path() != "pbs_a" || only.Remediation != "" {
		t.Errorf("a one-hop incident: %+v", only)
	}
}

func TestMatchChain_RanksTheBasesAndChecksTheRemediationOnlyWhereItCanBeChecked(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := cat(
		fault("f-a-class", "pbs_e", "data"), fault("f-b-plain", "pbs_e", "data"),
		withRemediation(fault("f-agree", "pbs_e", "data"), "pbs_r"),       // remediated by what remediated the incident
		withRemediation(fault("f-intriage", "pbs_e", "data"), "pbs_l"),    // its remediation entry point is a triage that is in the chain
		withRemediation(fault("f-bad", "pbs_e", "data"), "pbs_other_rem"), // remediated by something this incident never used
		fault("f-later", "pbs_l", "data"), fault("f-later-cls", "pbs_l", "data"),
		withRemediation(fault("f-later-bad", "pbs_l", "data"), "pbs_y"),
		fault("f-elsewhere", "pbs_z", "data"), // a series the chain never went through
	)
	certs := []audit.FaultStabilityCert{
		certOf("f-a-class", "dropped-table", t0),
		certOf("f-later-cls", "something-else", t0), // a class that differs: not comparable for a later hop, so not a conflict
	}
	ch := captureChain{Entry: "pbs_e", Later: []string{"pbs_l"}, Remediation: "pbs_r"}
	got := matchChain(ch, "dropped-table", "", c, certs)
	var order []string
	for _, g := range got {
		tag := g.Basis
		if g.Conflict {
			tag = "conflict"
		}
		order = append(order, g.FaultID+":"+tag)
	}
	want := "f-a-class:series+class f-agree:series f-b-plain:series f-intriage:series f-later:chain f-later-cls:chain f-bad:conflict f-later-bad:conflict"
	if strings.Join(order, " ") != want {
		t.Fatalf("order =\n  %s\nwant\n  %s", strings.Join(order, "\n  "), strings.ReplaceAll(want, " ", "\n  "))
	}
	for _, g := range got {
		if g.Conflict && (!strings.Contains(g.Why, "nowhere in this incident's chain") || !strings.Contains(g.Why, ch.path())) {
			t.Errorf("%s ruled out without saying why: %q", g.FaultID, g.Why)
		}
		if g.Basis == audit.CaptureMatchChain && g.CertClass != "" {
			t.Errorf("%s: a later-hop fault's certified class was compared with the entry's: %+v", g.FaultID, g)
		}
	}

	// With no remediation run there is nothing to check a declared remediation against: nothing is ruled out for it.
	noRem := matchChain(captureChain{Entry: "pbs_e", Later: []string{"pbs_l"}}, "dropped-table", "", c, certs)
	for _, g := range noRem {
		if g.Conflict {
			t.Errorf("%s ruled out although the incident never reached a remediation run: %+v", g.FaultID, g)
		}
	}
	// A chain with no entry series matches nothing; one with no later hops is the entry's own match.
	if matchChain(captureChain{}, "x", "", c, nil) != nil || matchChain(ch, "x", "", nil, nil) != nil {
		t.Error("no entry series, or no catalog, matches nothing")
	}
	if single := matchChain(captureChain{Entry: "pbs_e"}, "dropped-table", "", c, certs); len(single) != 5 {
		t.Errorf("a one-series chain matches that series' faults only: %d", len(single))
	}
}

func TestMatchChain_ARecoveryTargetOfOneTypeRulesOutTheOtherTypeOnALaterHopToo(t *testing.T) {
	lsn := fault("f-lsn", "pbs_l", "data")
	lsn.PITR = &faultlib.PITRSpec{TargetType: "lsn"}
	tm := fault("f-time", "pbs_l", "data")
	tm.PITR = &faultlib.PITRSpec{TargetType: "time"}
	got := matchChain(captureChain{Entry: "pbs_e", Later: []string{"pbs_l"}}, "", "time=2026-12-01T02:57:00Z", cat(lsn, tm), nil)
	if len(got) != 2 || got[0].FaultID != "f-time" || got[0].Conflict || !got[1].Conflict || got[1].FaultID != "f-lsn" {
		t.Errorf("got %+v, want f-time usable and f-lsn ruled out", got)
	}
}

// The case the engine used to get wrong with confidence: the entry triage was the wrong playbook. The chain went on to the point-in-
// time triage and was remediated by its remediation; the connection faults the entry names declare a remediation that never ran.
func TestBuildCapture_AWrongEntryTriageDoesNotProposeItsOwnFaultsWhenTheRemediationSaysOtherwise(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	n := chainNarr(t, "pbs_connection_triage", []string{"pbs_pgbackrest_pitr_triage"}, "pbs_pgbackrest_pitr_remediate", timeDecision)
	res, err := buildCapture(n, builtin, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.Status != audit.CaptureProposed || cp.BasedOn != "db-pitr-dropped-table" || cp.MatchBasis != audit.CaptureMatchChain || cp.FaultImpact != "data" {
		t.Fatalf("capture = %+v, want a chain-basis proposal of db-pitr-dropped-table, not a connection fault", cp)
	}
	ruledOut := map[string]string{}
	for _, o := range res.Others {
		if o.Conflict {
			ruledOut[o.FaultID] = o.Why
		}
	}
	if why := ruledOut["db-max-connections"]; !strings.Contains(why, "pbs_connection_remediate") || !strings.Contains(why, "nowhere in this incident's chain") {
		t.Errorf("db-max-connections must be ruled out by the remediation that never ran: %q (all: %v)", why, ruledOut)
	}
	if _, ok := ruledOut["db-pitr-dropped-table-lsn"]; !ok {
		t.Errorf("the LSN variant cannot replay a time recovery on a later hop either: %v", ruledOut)
	}
	if p := hopPath(cp.Hops); p != "pbs_connection_triage → pbs_pgbackrest_pitr_triage → pbs_pgbackrest_pitr_remediate" {
		t.Errorf("the path the reviewer sees = %q", p)
	}
	if all := strings.Join(res.Notes, "\n"); !strings.Contains(all, "LATER hop of the chain") || !strings.Contains(all, "weakest kind of match") {
		t.Errorf("a later-hop match must say it is the weakest: %v", res.Notes)
	}
	var out strings.Builder
	renderCapture(&out, res)
	for _, want := range []string{"Path:       pbs_connection_triage → pbs_pgbackrest_pitr_triage → pbs_pgbackrest_pitr_remediate", "a LATER hop of the chain",
		"db-max-connections: ruled out"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("render lacks %q:\n%s", want, out.String())
		}
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse a chain-basis capture: %v", err)
	}
}

// With no remediation run, what fixed the incident is not on record, so nothing can rule the entry's faults out. The engine does not
// pretend to know: it takes the entry's fault as before, lists the later hop's faults, and says that it could not cross-check.
func TestBuildCapture_WithNoRemediationRunTheEntrysFaultsStandAndTheChainIsSaid(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	n := chainNarr(t, "pbs_connection_triage", []string{"pbs_pgbackrest_pitr_triage"}, "", timeDecision)
	res, err := buildCapture(n, builtin, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var entrySeries = map[string]bool{}
	for _, f := range builtin.Failures {
		if f.DiagnosisPlaybookSeriesID == "pbs_connection_triage" {
			entrySeries[f.ID] = true
		}
	}
	if !entrySeries[res.Capture.BasedOn] || res.Capture.MatchBasis != audit.CaptureMatchSeries {
		t.Fatalf("based on %q (%s): with nothing to check against, the entry's own faults stand", res.Capture.BasedOn, res.Capture.MatchBasis)
	}
	listed := map[string]string{}
	for _, o := range res.Others {
		if !o.Conflict {
			listed[o.FaultID] = o.Basis
		}
	}
	if listed["db-pitr-dropped-table"] != audit.CaptureMatchChain {
		t.Errorf("the later hop's faults must be listed for the reviewer: %v", listed)
	}
	all := strings.Join(res.Notes, "\n")
	if !strings.Contains(all, "went on past the entry triage") || !strings.Contains(all, "never reached a remediation run") {
		t.Errorf("the chain and the missing cross-check must be said: %v", res.Notes)
	}
}

// A hand-off entry (it front-loads facts and escalates at once, by design) is not a wrong triage: its own faults are the right ones.
func TestBuildCapture_AHandOffEntryStillFindsItsOwnFaultsFirst(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	n := chainNarr(t, "pbs_db_data_loss_triage", []string{"pbs_sysadmin_host_triage", "pbs_pgbackrest_health_triage"}, "pbs_pgbackrest_restore_remediate", "")
	res, err := buildCapture(n, builtin, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Capture.BasedOn, "db-pgdata-corrupted") || res.Capture.MatchBasis != audit.CaptureMatchSeries {
		t.Fatalf("based on %q (%s), want a db-pgdata-corrupted fault on the entry series", res.Capture.BasedOn, res.Capture.MatchBasis)
	}
	chainFaults := 0
	for _, o := range res.Others {
		if o.Basis == audit.CaptureMatchChain {
			chainFaults++
		}
	}
	if chainFaults == 0 || !strings.Contains(strings.Join(res.Notes, "\n"), "went on past the entry triage") {
		t.Errorf("faults of the later hops must be listed and the chain said: %d, %v", chainFaults, res.Notes)
	}
}

func TestBuildCapture_AnOperatorsWrongVerdictIsNotedAndNeverHidden(t *testing.T) {
	c := cat(fault("f", "pbs_e", "data"))
	wrong := `,"feedback":[{"run_id":"plr_c","feedback_type":"triage","verdict_correct":false,"operator":"dana@example.com"},` +
		`{"run_id":"plr_r","feedback_type":"remediation","verdict_correct":false}]`
	right := `,"feedback":[{"run_id":"plr_c","feedback_type":"triage","verdict_correct":true},{"run_id":"plr_c","feedback_type":"remediation"}]`
	res, _ := buildCapture(chainNarr(t, "pbs_e", nil, "", wrong), c, nil, "", time.Now())
	all := strings.Join(res.Notes, "\n")
	for _, want := range []string{"marked the triage of run plr_c wrong by dana@example.com", "marked the remediation of run plr_r wrong"} {
		if !strings.Contains(all, want) {
			t.Errorf("notes lack %q: %v", want, res.Notes)
		}
	}
	if res.Capture.Status != audit.CaptureProposed {
		t.Errorf("a wrong verdict is a note for the reviewer, not a refusal: %+v", res.Capture)
	}
	res, _ = buildCapture(chainNarr(t, "pbs_e", nil, "", right), c, nil, "", time.Now())
	if strings.Contains(strings.Join(res.Notes, "\n"), "marked the") {
		t.Errorf("a correct or unrecorded verdict must say nothing: %v", res.Notes)
	}
}

func TestHopPath_ShowsOnlyAChainAndRepeatsNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		hops []audit.CaptureHop
		want string
	}{
		"one series":                       {[]audit.CaptureHop{{SeriesID: "a"}}, "a"},
		"a chain":                          {[]audit.CaptureHop{{SeriesID: "a"}, {SeriesID: "b"}, {SeriesID: "c"}}, "a → b → c"},
		"the same series twice in a row":   {[]audit.CaptureHop{{SeriesID: "a"}, {SeriesID: "a"}, {SeriesID: "b"}}, "a → b"},
		"a series coming back is shown":    {[]audit.CaptureHop{{SeriesID: "a"}, {SeriesID: "b"}, {SeriesID: "a"}}, "a → b → a"},
		"a hop with no series is left out": {[]audit.CaptureHop{{SeriesID: "a"}, {RunID: "plr_x"}, {SeriesID: "b"}}, "a → b"},
		"no hops":                          {nil, ""},
	} {
		if got := hopPath(tc.hops); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
	// A one-series incident prints no Path line: there is no path to see.
	var out strings.Builder
	renderCapture(&out, &captureResult{Capture: audit.CapturedFault{EntryRunID: "plr_x", Status: audit.CaptureNoMatch, Reason: "r", Hops: []audit.CaptureHop{{RunID: "plr_x", SeriesID: "pbs_a"}}}})
	if strings.Contains(out.String(), "Path:") {
		t.Errorf("a one-series incident has no path:\n%s", out.String())
	}
}

func TestCapturedFault_TheChainMatchBasisIsAcceptedAndAnUnknownOneIsNot(t *testing.T) {
	c := audit.CapturedFault{EntryRunID: "plr_x", Status: audit.CaptureProposed, BasedOn: "f", FaultImpact: "data", MatchBasis: audit.CaptureMatchChain,
		Criteria: []audit.CaptureCriterion{{Kind: audit.CriterionDiagnosis, Source: audit.CriterionFromFault, Text: "the diagnosis names the category c"}}}
	if err := c.Validate(); err != nil {
		t.Errorf("a chain-basis proposal: %v", err)
	}
	c.MatchBasis = "guess"
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "series+class, chain") {
		t.Errorf("an unknown basis: %v, want a refusal that lists the three", err)
	}
}
