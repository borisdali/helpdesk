package main

import (
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// What a replay of a capture is judged by (Phase A, item 3): fixed when the capture is proposed, from the matched fault's own checks
// and from what the original incident missed, plus what a person adds; an approval may add more and nothing removes any.

// storeAccepts says whether the store would accept a criterion: through a whole capture's Validate, the way it is ever checked.
func storeAccepts(c audit.CaptureCriterion) error {
	return audit.CapturedFault{EntryRunID: "plr_x", Status: audit.CaptureProposed, BasedOn: "f", MatchBasis: audit.CaptureMatchSeries,
		FaultImpact: "data", Criteria: []audit.CaptureCriterion{c}}.Validate()
}

func faultWith(id string, mutate func(*faultlib.Failure)) faultlib.Failure {
	f := fault(id, "pbs_pgbackrest_pitr_triage", "data")
	mutate(&f)
	return f
}

func TestFaultCriteria_WhatTheCatalogFaultItselfSaysAReplayIsJudgedBy(t *testing.T) {
	f := faultWith("f", func(f *faultlib.Failure) {
		f.Evaluation.ExpectedDiagnosis = faultlib.DiagnosisSpec{Category: "dropped_table", Narrative: "a   table\nwas dropped"}
		f.Remediation.VerifySQL = "SELECT to_regclass('public.t') IS NULL\n   AND (SELECT count(*) FROM public.t) = 5"
		f.Remediation.PreserveSQL = "SELECT count(*) > 0 FROM public.keep"
	})
	got := faultCriteria(f)
	if len(got) != 3 {
		t.Fatalf("criteria = %+v, want the diagnosis, the recovery check and what must be preserved", got)
	}
	for _, c := range got {
		if c.Source != audit.CriterionFromFault {
			t.Errorf("%+v: the fault's own checks are the fault's", c)
		}
	}
	if got[0].Kind != audit.CriterionDiagnosis || got[0].Text != "the diagnosis names the category dropped_table (a table was dropped)" {
		t.Errorf("diagnosis = %+v, want the category and the narrative on one line", got[0])
	}
	if got[1].Kind != audit.CriterionState || got[1].Text != "the recovery check passes: SELECT to_regclass('public.t') IS NULL AND (SELECT count(*) FROM public.t) = 5" {
		t.Errorf("state = %+v, want the recovery check on one line", got[1])
	}
	if got[2].Kind != audit.CriterionState || !strings.HasPrefix(got[2].Text, "what the recovery must not destroy still holds: SELECT count(*)") {
		t.Errorf("preserve = %+v", got[2])
	}
	for _, c := range got {
		if err := storeAccepts(c); err != nil {
			t.Errorf("%+v is not a criterion the store accepts: %v", c, err)
		}
	}
}

// A check that is a script, or looks like a connection string, is named and never copied into a record.
func TestFaultCriteria_ASecretOrAScriptIsNamedAndNotCopied(t *testing.T) {
	exec := faultWith("e", func(f *faultlib.Failure) {
		f.Remediation.VerifyExec = "psql postgres://app:s3cret@db1/orders -c 'select 1'"
	})
	for _, c := range faultCriteria(exec) {
		if strings.Contains(c.Text, "s3cret") || strings.Contains(c.Text, "psql") {
			t.Errorf("a verify_exec script was copied: %+v", c)
		}
	}
	if got := faultCriteria(exec); len(got) != 2 || got[1].Text != "the recovery check passes: the fault's verify_exec script (not copied here)" {
		t.Errorf("exec criteria = %+v", got)
	}
	leaky := faultWith("l", func(f *faultlib.Failure) {
		f.Remediation.VerifySQL = "SELECT 1 -- connect with postgres://app:s3cret@db1/orders"
	})
	got := faultCriteria(leaky)
	if len(got) != 2 || strings.Contains(got[1].Text, "s3cret") || got[1].Text != "the recovery check passes: the fault's verify_sql" {
		t.Errorf("a verify_sql that looks like a connection string must be named, not copied: %+v", got)
	}
	// VerifySQL wins over VerifyExec (the harness uses the exec only when it replaces the sql), and no check gives none.
	both := faultWith("b", func(f *faultlib.Failure) { f.Remediation.VerifySQL, f.Remediation.VerifyExec = "SELECT 1", "true" })
	if got := faultCriteria(both); len(got) != 2 || !strings.Contains(got[1].Text, "SELECT 1") {
		t.Errorf("both set: %+v", got)
	}
	bare := fault("n", "pbs_x", "data")
	bare.Evaluation = faultlib.EvalSpec{}
	if got := faultCriteria(bare); len(got) != 0 {
		t.Errorf("a fault that says nothing gives no criteria, and invents none: %+v", got)
	}
}

func TestIncidentCriteria_WhatTheOriginalMissedAndNothingWhenItMissedNothing(t *testing.T) {
	// The postmortem tests' restore: a gate approved with the rpo acknowledged, an incident of 5h against an rto of 1h, and a recovery
	// hop of 40m against a plan of 30m taken from history.
	got := incidentCriteria(restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)))
	var texts []string
	for _, c := range got {
		if c.Kind != audit.CriterionObjective || c.Source != audit.CriterionFromIncident {
			t.Errorf("%+v: what the original missed is an objective, from the incident", c)
		}
		texts = append(texts, c.Text)
	}
	all := strings.Join(texts, "\n")
	for _, want := range []string{"the recovery meets the rpo objective without a person setting it aside at the gate",
		"the incident is resolved within the rto in force (the original took 5h 00m against 1h 00m)",
		"the recovery hop takes no longer than its plan assumed (the original took 40m 00s against 30m 00s, taken from history_p90)"} {
		if !strings.Contains(all, want) {
			t.Errorf("criteria lack %q:\n%s", want, all)
		}
	}
	for _, c := range got {
		if err := storeAccepts(c); err != nil {
			t.Errorf("%+v is not a criterion the store accepts: %v", c, err)
		}
	}
	if clean := incidentCriteria(narr(t, `{"incident_id":"plr_i","triage":{"run_id":"plr_i","playbook":"pbs_x"}}`)); len(clean) != 0 {
		t.Errorf("an incident that missed nothing gives no criteria: %+v", clean)
	}
}

// Found on the real recorded PITR incidents of the dev stack: its database is configured with an rto and rpo of ONE SECOND so that a
// test run breaches them and the gate has something to acknowledge, and the approver is "faulttest harness". Carried as criteria,
// that made a capture say a replay must resolve "within the rto of 1s". What a test run missed is the harness's setting, not a failure's.
func TestBuildCapture_WhatATestRunMissedIsNotCarriedAsCriteriaAndWhatARealFailureMissedIs(t *testing.T) {
	at := time.Date(2026, 12, 25, 20, 0, 0, 0, time.UTC)
	f := cat(fault("f", "pbs_triage", "data"))

	test := restoreNarrative(at) // an rpo acknowledged at the gate, an rto and a plan overrun
	test.IncidentRecord.Origin = audit.IncidentOriginFaulttest
	res, err := buildCapture(test, f, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range res.Capture.Criteria {
		if c.Source == audit.CriterionFromIncident {
			t.Errorf("a test run's breach was carried as a criterion: %+v", c)
		}
	}
	if len(res.Capture.Criteria) != 1 || res.Capture.Criteria[0].Source != audit.CriterionFromFault {
		t.Errorf("criteria = %+v, want only the fault's own", res.Capture.Criteria)
	}
	if all := strings.Join(res.Notes, "\n"); !strings.Contains(all, "the harness's own settings, not a failure's") {
		t.Errorf("leaving them out must be said: %v", res.Notes)
	}

	real := restoreNarrative(at)
	real.IncidentRecord.Origin = audit.IncidentOriginReal
	res, err = buildCapture(real, f, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fromIncident := 0
	for _, c := range res.Capture.Criteria {
		if c.Source == audit.CriterionFromIncident {
			fromIncident++
		}
	}
	if fromIncident != 3 || strings.Contains(strings.Join(res.Notes, "\n"), "harness's own settings") {
		t.Errorf("a real failure's three misses must be carried and not excused: %d incident criteria, notes %v", fromIncident, res.Notes)
	}

	// A test run that breached nothing has nothing to say about it.
	clean := narr(t, strings.Replace(pitrNarrative, `"origin":"real"`, `"origin":"faulttest"`, 1))
	res, err = buildCapture(clean, cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if err != nil || strings.Contains(strings.Join(res.Notes, "\n"), "harness's own settings") {
		t.Errorf("a test run with no breach: %v, notes %v", err, res.Notes)
	}
}

func TestParseCriterion_APersonsWordsWithAnOptionalKind(t *testing.T) {
	for in, want := range map[string]audit.CaptureCriterion{
		"the restore finishes within the rto":         {Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "the restore finishes within the rto"},
		"state: the table has its five rows":          {Kind: audit.CriterionState, Source: audit.CriterionFromPerson, Text: "the table has its five rows"},
		"  Diagnosis :  names a dropped table  ":      {Kind: audit.CriterionDiagnosis, Source: audit.CriterionFromPerson, Text: "names a dropped table"},
		"objective: within the rto":                   {Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "within the rto"},
		"it must not take longer: that is the point":  {Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "it must not take longer: that is the point"},
		"time: 10 minutes at most (not a known kind)": {Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "time: 10 minutes at most (not a known kind)"},
	} {
		got, err := parseCriterion(in)
		if err != nil || got != want {
			t.Errorf("%q = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, empty := range []string{"", "   ", "state:", "diagnosis:   "} {
		if _, err := parseCriterion(empty); err == nil || !strings.Contains(err.Error(), "--criterion is empty") {
			t.Errorf("%q: %v, want a refusal that says what to give", empty, err)
		}
	}
}

func TestBuildCaptureWith_APersonsCriteriaAreAddedAndNothingToJudgeByIsRefused(t *testing.T) {
	bare := fault("bare", "pbs_pgbackrest_pitr_triage", "data")
	bare.Evaluation = faultlib.EvalSpec{}
	n := narr(t, pitrNarrative) // a clean incident: no breach, so nothing is derived from it

	// A fault that says nothing, an incident that missed nothing, no person's word: refused, in words that say what to do.
	_, err := buildCaptureWith(n, cat(bare), nil, "", nil, time.Now())
	if err == nil || !strings.Contains(err.Error(), "nothing to judge a replay of this capture by") || !strings.Contains(err.Error(), "--criterion") || !strings.Contains(err.Error(), "--not-reproducible") {
		t.Fatalf("no criteria: %v, want a refusal that names --criterion and --not-reproducible", err)
	}
	// The person's word is enough, and is the person's.
	person := []audit.CaptureCriterion{{Kind: audit.CriterionState, Source: audit.CriterionFromPerson, Text: "the orders table has five rows"}}
	res, err := buildCaptureWith(n, cat(bare), nil, "", person, time.Now())
	if err != nil || len(res.Capture.Criteria) != 1 || res.Capture.Criteria[0] != person[0] {
		t.Fatalf("a person's criterion: %+v, %v", res.Capture.Criteria, err)
	}
	if err := res.Capture.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
	// With a fault that does say something: the fault's first, then the incident's, then the person's.
	res, err = buildCaptureWith(narr(t, strings.Replace(pitrNarrative, `"recovery_decisions":[`, `"recovery_decisions":[{"at":"2026-12-01T09:00:00Z","event_id":"o","decision":{"stage":"outcome","decision":"resolved","incident_seconds":18000,"objectives":{"rto_seconds":3600}}},`, 1)),
		cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", person, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var sources []string
	for _, c := range res.Capture.Criteria {
		sources = append(sources, c.Source)
	}
	if got := strings.Join(sources, ","); got != "fault,incident,person" {
		t.Errorf("sources = %s, want fault, incident, person in that order", got)
	}
	// Too many: a capture takes eight in all, the person's always fit and the derived ones give way, and it is said.
	many := make([]audit.CaptureCriterion, audit.MaxCaptureCriteria)
	for i := range many {
		many[i] = audit.CaptureCriterion{Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "c" + string(rune('a'+i))}
	}
	res, err = buildCaptureWith(n, cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", many, time.Now())
	if err != nil || len(res.Capture.Criteria) != audit.MaxCaptureCriteria || !strings.Contains(strings.Join(res.Notes, " "), "kept the first 0 of") {
		t.Errorf("eight given: %v, %d criteria, notes %v", err, len(res.Capture.Criteria), res.Notes)
	}
	if _, err := buildCaptureWith(n, cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", append(many, many[0]), time.Now()); err == nil || !strings.Contains(err.Error(), "at most 8") {
		t.Errorf("nine given: %v", err)
	}
	// A failure declared not reproducible is judged by nothing, and carries nothing.
	res, err = buildCaptureWith(n, cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "the host lost power", nil, time.Now())
	if err != nil || len(res.Capture.Criteria) != 0 || res.Capture.Validate() != nil {
		t.Errorf("not reproducible: %v %+v", err, res.Capture)
	}
}

// Every fault of the real catalog must give a capture something to be judged by, or a capture of it would be refused: this guards a
// fault added without an expected diagnosis.
func TestFaultCriteria_EveryFaultInTheBuiltInCatalogGivesAtLeastTheDiagnosis(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range builtin.Failures {
		got := faultCriteria(f)
		if len(got) == 0 || got[0].Kind != audit.CriterionDiagnosis {
			t.Errorf("fault %s gives %+v: a fault with a series must say what diagnosis it expects", f.ID, got)
			continue
		}
		for _, c := range got {
			if err := storeAccepts(c); err != nil {
				t.Errorf("fault %s: %+v is not a criterion the store accepts: %v", f.ID, c, err)
			}
		}
	}
}

func TestRunCapture_CriteriaTravelWithTheProposalAndAreShown(t *testing.T) {
	g, srv := newFakeGateway(t)
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--operator", "dana@example.com", "--criterion", "state: the orders table has five rows", "--criterion", "restores within the rto"))
	if err != nil || len(c.criteria) != 2 || c.criteria[0].Kind != audit.CriterionState || c.criteria[1].Kind != audit.CriterionObjective {
		t.Fatalf("parsed %+v, %v", c.criteria, err)
	}
	var out strings.Builder
	if _, err := runCapture(&out, c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(g.saved.Criteria) < 3 || g.saved.Criteria[0].Source != audit.CriterionFromFault ||
		g.saved.Criteria[len(g.saved.Criteria)-1].Source != audit.CriterionFromPerson {
		t.Fatalf("sent criteria = %+v, want the fault's first and the person's last", g.saved.Criteria)
	}
	for _, want := range []string{"A replay is judged by (fixed when this was proposed", "[fault] diagnosis: the diagnosis names the category",
		"[person] state: the orders table has five rows", "[person] objective: restores within the rto"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestParseCaptureArgs_CriteriaAndAFailureThatCannotBeReproducedAreNotBoth(t *testing.T) {
	_, srv := newFakeGateway(t)
	if _, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--not-reproducible", "the host lost power", "--criterion", "x")); err == nil || !strings.Contains(err.Error(), "use one or the other") {
		t.Errorf("both: %v", err)
	}
	if _, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--criterion", "state:")); err == nil || !strings.Contains(err.Error(), "--criterion is empty") {
		t.Errorf("an empty criterion: %v", err)
	}
}

func TestCapturesDecide_AnApprovalCanAddCriteriaAndARejectionCannot(t *testing.T) {
	g, srv := newFakeGateway(t)
	g.saved = audit.CapturedFault{CaptureID: "cf_test0001", EntryRunID: "plr_c1", Status: audit.CaptureProposed}
	before := len(g.seen())

	// A rejection with a criterion, or an empty one, is refused before anything is sent.
	if err := runCapturesDecide(&strings.Builder{}, "reject", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com", "--note", "wrong fault", "--criterion", "x")); err == nil ||
		!strings.Contains(err.Error(), "added by an approval") {
		t.Errorf("a rejection with a criterion: %v", err)
	}
	if err := runCapturesDecide(&strings.Builder{}, "approve", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com", "--criterion", "state:")); err == nil {
		t.Error("an empty criterion on an approval was accepted")
	}
	if n := len(g.seen()); n != before {
		t.Errorf("%d request(s) sent by refused commands", n-before)
	}

	if err := runCapturesDecide(&strings.Builder{}, "approve", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com", "--note", "ok",
		"--criterion", "state: five rows", "--criterion", "within the rto")); err != nil {
		t.Fatal(err)
	}
	body := g.bodies[len(g.bodies)-1]
	for _, want := range []string{`"note":"ok"`, `"kind":"state","text":"five rows"`, `"kind":"objective","text":"within the rto"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body %s lacks %s", body, want)
		}
	}
	if strings.Contains(body, "source") {
		t.Errorf("the source of an added criterion is the person's and is set by the server, not sent: %s", body)
	}
	// An approval with no criteria sends none (the field is left out, not an empty list).
	if err := runCapturesDecide(&strings.Builder{}, "approve", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com")); err != nil {
		t.Fatal(err)
	}
	if body := g.bodies[len(g.bodies)-1]; strings.Contains(body, "criteria") {
		t.Errorf("a plain approval sent criteria: %s", body)
	}
}

func TestRenderCapture_TheCriteriaAreShownForADecidedCaptureToo(t *testing.T) {
	c := audit.CapturedFault{CaptureID: "cf_x", EntryRunID: "plr_x", Status: audit.CaptureApproved, BasedOn: "db-f", MatchBasis: audit.CaptureMatchSeries, FaultImpact: "data",
		ReviewedBy: "lead@example.com", Criteria: []audit.CaptureCriterion{
			{Kind: audit.CriterionDiagnosis, Source: audit.CriterionFromFault, Text: "the diagnosis names the category c"},
			{Kind: audit.CriterionObjective, Source: audit.CriterionFromPerson, Text: "within the rto"}}}
	var out strings.Builder
	renderStoredCapture(&out, c)
	for _, want := range []string{"[fault] diagnosis: the diagnosis names the category c", "[person] objective: within the rto"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("a decided capture must still show what it is judged by (%q):\n%s", want, out.String())
		}
	}
	var none strings.Builder
	renderStoredCapture(&none, audit.CapturedFault{CaptureID: "cf_y", EntryRunID: "plr_y", Status: audit.CaptureNoMatch, Reason: "r"})
	if strings.Contains(none.String(), "A replay is judged by") {
		t.Errorf("a capture with no criteria says nothing about them:\n%s", none.String())
	}
}
