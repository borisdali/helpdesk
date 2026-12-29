package main

import (
	"bufio"
	"fmt"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/playbooks"
	"helpdesk/testing/faultlib"
)

// Properties of the real catalog and the real shipped playbooks that the chain-aware matching depends on. A fault names the playbook
// that remediates it, and the matching rules a fault OUT when an incident was remediated by something else: if a name there does not
// match a real playbook series, that fault would be ruled out of every incident it ever applied to, and nothing would say so.

// shippedSeries are the series ids of the system playbooks embedded in the binary.
func shippedSeries(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := playbooks.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".yaml") {
			continue
		}
		f, err := playbooks.FS.Open(e.Name())
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "series_id:") {
				out[strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "series_id:")), `"'`)] = true
				break
			}
		}
		f.Close()
	}
	if len(out) < 20 {
		t.Fatalf("only %d shipped series read: the embedded playbooks did not load as expected", len(out))
	}
	return out
}

func TestCatalog_EveryDeclaredRemediationAndDiagnosisNamesAShippedPlaybookSeries(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	series := shippedSeries(t)
	declared := 0
	for _, f := range builtin.Failures {
		if s := f.DiagnosisPlaybookSeriesID; s != "" && !series[s] {
			t.Errorf("fault %s names diagnosis series %q, which no shipped playbook has: it could never be matched", f.ID, s)
		}
		if p := f.Remediation.PlaybookID; p != "" {
			declared++
			if !series[p] {
				t.Errorf("fault %s declares remediation %q, which no shipped playbook has: an incident remediated by anything real would rule the fault out", f.ID, p)
			}
		}
	}
	if declared < 10 {
		t.Fatalf("only %d faults declare a remediation playbook: this check would be vacuous", declared)
	}
}

// An incident that went through a fault's own diagnosis and its own remediation can never rule that fault out; one remediated by
// something else always does. Together they say the cross-check bites exactly where it should, for every fault that declares one.
func TestMatchChain_AFaultIsNeverRuledOutByItsOwnRemediationAndAlwaysByAnotherOne(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, f := range builtin.Failures {
		if f.DiagnosisPlaybookSeriesID == "" || f.Remediation.PlaybookID == "" {
			continue
		}
		checked++
		own := captureChain{Entry: f.DiagnosisPlaybookSeriesID, Remediation: f.Remediation.PlaybookID}
		if own.Remediation == own.Entry { // a fault whose remediation entry point is its own diagnosis playbook
			own.Remediation = ""
		}
		found := false
		for _, c := range matchChain(own, "", "", builtin, nil) {
			if c.FaultID == f.ID {
				found = true
				if c.Conflict {
					t.Errorf("fault %s was ruled out by an incident that went through its own diagnosis (%s) and remediation (%s): %s", f.ID, own.Entry, own.Remediation, c.Why)
				}
			}
		}
		if !found {
			t.Errorf("fault %s was not a candidate for an incident that went through its own diagnosis %s", f.ID, own.Entry)
		}

		// A fault whose remediation entry point IS its own diagnosis playbook (db-process-kill remediates through
		// pbs_db_restart_triage, which also diagnoses it) is in any incident that entered there, so nothing rules it out.
		if f.Remediation.PlaybookID == f.DiagnosisPlaybookSeriesID {
			continue
		}
		other := captureChain{Entry: f.DiagnosisPlaybookSeriesID, Remediation: "pbs_no_such_remediation"}
		for _, c := range matchChain(other, "", "", builtin, nil) {
			if c.FaultID == f.ID && !c.Conflict {
				t.Errorf("fault %s declares remediation %s and was NOT ruled out by an incident remediated by something else", f.ID, f.Remediation.PlaybookID)
			}
		}
	}
	if checked < 10 {
		t.Fatalf("only %d faults checked: this property would be vacuous", checked)
	}
}

// The choice must not depend on the order the catalog lists its faults in (a custom catalog is appended, a file may be reordered).
func TestMatchChain_TheChoiceAndTheOrderOfTheOthersDoNotDependOnTheCatalogOrder(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	reversed := &faultlib.Catalog{Version: builtin.Version}
	for i := len(builtin.Failures) - 1; i >= 0; i-- {
		reversed.Failures = append(reversed.Failures, builtin.Failures[i])
	}
	for name, ch := range map[string]captureChain{
		"the point-in-time triage":        {Entry: "pbs_pgbackrest_pitr_triage", Remediation: "pbs_pgbackrest_pitr_remediate"},
		"a wrong entry triage":            {Entry: "pbs_connection_triage", Later: []string{"pbs_pgbackrest_pitr_triage"}, Remediation: "pbs_pgbackrest_pitr_remediate"},
		"a hand-off entry":                {Entry: "pbs_db_data_loss_triage", Later: []string{"pbs_sysadmin_host_triage", "pbs_pgbackrest_health_triage"}},
		"two later hops with faults each": {Entry: "pbs_connection_triage", Later: []string{"pbs_pgbackrest_health_triage", "pbs_pgbackrest_pitr_triage"}},
	} {
		order := func(c *faultlib.Catalog) string {
			var ids []string
			for _, cand := range matchChain(ch, "", "time=2026-12-01T02:57:00Z", c, nil) {
				ids = append(ids, fmt.Sprintf("%s/%s/%v", cand.FaultID, cand.Basis, cand.Conflict))
			}
			return strings.Join(ids, " ")
		}
		if a, b := order(builtin), order(reversed); a != b || a == "" {
			t.Errorf("%s: the candidates differ with the catalog's order:\n  %s\n  %s", name, a, b)
		}
	}
}

// ── what the commands and the engine do at their edges ────────────────────

func TestQuotedUnverified_AnEmptyQuoteIsNotAFactAndASubstringOfAFlaggedOneIs(t *testing.T) {
	if !quotedUnverified("", []string{"anything"}) || !quotedUnverified("   ", nil) {
		t.Error("an empty quote is nothing to quote: it counts as not usable")
	}
	flagged := []string{"WAL segment 0000000100000000000000FF is archived"}
	for _, q := range []string{"WAL segment 0000000100000000000000FF is archived", "wal segment 0000000100000000000000ff is archived",
		"the log says: WAL segment 0000000100000000000000FF is archived, so the backup is fine", "0000000100000000000000FF"} {
		if !quotedUnverified(q, flagged) {
			t.Errorf("%q overlaps a flagged fact and must not be quoted", q)
		}
	}
	if quotedUnverified("relation \"orders\" does not exist", flagged) || quotedUnverified("anything", nil, []string{}) {
		t.Error("a quote that overlaps nothing flagged is usable")
	}
}

func TestBuildCapture_ADiagnosticReportWithNoPrimaryHypothesisGivesNoQuoteAndNoCrash(t *testing.T) {
	js := strings.Replace(pitrNarrative, `"is_primary":true`, `"is_primary":false`, 1)
	res, err := buildCapture(narr(t, js), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range res.Capture.Evidence {
		if strings.HasPrefix(e, "diagnosis (") {
			t.Errorf("a quote was taken from a report with no primary hypothesis: %q", e)
		}
	}
	if len(res.Capture.Evidence) != 1 || !strings.Contains(res.Capture.Evidence[0], "backup_stale") {
		t.Errorf("the confirmed signal must still be quoted: %v", res.Capture.Evidence)
	}
}

func TestRenderCapture_ASeriesAndClassMatchSaysWhyItIsTheStrongestKind(t *testing.T) {
	var out strings.Builder
	renderCapture(&out, &captureResult{Capture: audit.CapturedFault{EntryRunID: "plr_x", Status: audit.CaptureProposed, BasedOn: "f", MatchBasis: audit.CaptureMatchSeriesClass,
		FaultImpact: "data", Criteria: []audit.CaptureCriterion{{Kind: audit.CriterionDiagnosis, Source: audit.CriterionFromFault, Text: "x"}}}})
	if !strings.Contains(out.String(), "series+class: the fault's diagnosis playbook is the series that handled the incident, and the incident's class is the one the fault is certified to produce") {
		t.Errorf("the strongest match must say what makes it strong:\n%s", out.String())
	}
}

func TestCaptureCommands_ListSendsItsLimitAndACaptureNeedsAGateway(t *testing.T) {
	g, srv := newFakeGateway(t)
	if err := runCapturesList(&strings.Builder{}, captureArgs(srv, "--limit", "7", "--status", "approved")); err != nil {
		t.Fatal(err)
	}
	if last := g.seen()[len(g.seen())-1]; !strings.Contains(last, "limit=7") || !strings.Contains(last, "status=approved") {
		t.Errorf("the limit and filter did not reach the gateway: %s", last)
	}
	t.Setenv("FAULTTEST_GATEWAY_URL", "")
	if _, err := parseCaptureArgs([]string{"plr_c1"}); err == nil || !strings.Contains(err.Error(), "--gateway URL is required") {
		t.Errorf("with no gateway: %v, want a refusal that says so", err)
	}
}

// The refusal for a capture with nothing to judge by must reach the person through the command, with nothing sent; a criterion
// from the person is what lets it through.
func TestRunCapture_NothingToJudgeByIsRefusedBeforeAnythingIsSentAndACriterionLetsItThrough(t *testing.T) {
	g, srv := newFakeGateway(t)
	path := writeCatalog(t, `version: "1"
failures:
  - id: aaa-says-nothing
    name: "A customer fault that says nothing about success"
    category: database
    severity: high
    impact: data
    diagnosis_playbook_series_id: pbs_pgbackrest_pitr_triage
`)
	for _, dry := range []bool{true, false} {
		args := captureArgs(srv, "plr_c1", "--catalog", path, "--operator", "dana@example.com")
		if dry {
			args = append(args, "--dry-run")
		}
		c, err := parseCaptureArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		_, err = runCapture(&strings.Builder{}, c, time.Now())
		if err == nil || !strings.Contains(err.Error(), "nothing to judge a replay of this capture by") || !strings.Contains(err.Error(), "aaa-says-nothing") {
			t.Errorf("dry=%v: %v, want the refusal that names the fault and says what to do", dry, err)
		}
	}
	for _, call := range g.seen() {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("a refused capture was sent: %s", call)
		}
	}
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--catalog", path, "--operator", "dana@example.com", "--criterion", "state: the orders table has five rows"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	saved, err := runCapture(&out, c, time.Now())
	if err != nil || saved == nil || saved.BasedOn != "aaa-says-nothing" || len(saved.Criteria) < 1 || saved.Criteria[len(saved.Criteria)-1].Source != audit.CriterionFromPerson {
		t.Fatalf("with a criterion: %+v, %v\n%s", saved, err, out.String())
	}
}
