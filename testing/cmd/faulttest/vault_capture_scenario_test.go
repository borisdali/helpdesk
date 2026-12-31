package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// scenario describes one incident in the fields scenario fidelity compares; each test flips one.
type scenario struct {
	run, entry, remediation, class, origin, model string
	option, target                                string // the restore it went ahead with; "" for none
	breach                                        string // an objective the gate acknowledged; "" for none
	evidence                                      string // the primary hypothesis's quoted evidence; "" for none
}

func basePitr(run string) scenario {
	return scenario{run: run, entry: "pbs_pgbackrest_pitr_triage", remediation: "pbs_pgbackrest_pitr_remediate", class: "pitr-plan-feasible",
		origin: "faulttest", model: "claude-haiku-4-5", option: "point_in_time_restore", target: "time=2026-12-29T17:58:53Z", breach: "rpo",
		evidence: "status=feasible"}
}

func (s scenario) narrative(t *testing.T) *incidentNarrative {
	t.Helper()
	hyp := ""
	if s.evidence != "" {
		hyp = fmt.Sprintf(`"diagnostic_report":{"hypotheses":[{"rank":1,"text":"x","confidence":0.9,"evidence":%q,"is_primary":true}]},`, s.evidence)
	}
	rem := ""
	if s.remediation != "" {
		rem = fmt.Sprintf(`"remediation":{"run_id":%q,"playbook":%q,"outcome":"resolved","usage":{"model_name":%q,"usage_reported":true}},`, s.run+"r", s.remediation, s.model)
	}
	var ds []string
	if s.option != "" {
		opt := fmt.Sprintf(`"options":[{"name":%q,"chosen":true}]`, s.option)
		ds = append(ds,
			fmt.Sprintf(`{"at":"2026-12-29T17:59:01Z","event_id":"e1","decision":{"stage":"plan","decision":"planned","recovery_target":%q,%s}}`, s.target, opt),
			fmt.Sprintf(`{"at":"2026-12-29T17:59:16Z","event_id":"e2","decision":{"stage":"gate","decision":"approved","recovery_target":%q,"approval":{"acknowledged_breach":%v,"breaches":[%q]}}}`,
				s.target, s.breach != "", s.breach),
			fmt.Sprintf(`{"at":"2026-12-29T18:00:08Z","event_id":"e3","decision":{"stage":"execution","decision":"proceeded","recovery_target":%q,%s}}`, s.target, opt),
			`{"at":"2026-12-29T18:01:34Z","event_id":"e4","decision":{"stage":"outcome","decision":"resolved"}}`)
	}
	js := fmt.Sprintf(`{"incident_id":%q,"started_at":"2026-12-29T17:58:00Z",
	 "triage":{"run_id":%q,"playbook":%q,%s"usage":{"model_name":%q,"usage_reported":true}},
	 %s
	 "incident_record":{"incident_id":"inc_%s","entry_run_id":%q,"origin":%q,"status":"resolved","attribution":%q,"target_key":"pgbackrest-db"},
	 "recovery_decisions":[%s]}`, s.run, s.run, s.entry, hyp, s.model, rem, s.run, s.run, s.origin, s.class, strings.Join(ds, ","))
	var n incidentNarrative
	if err := json.Unmarshal([]byte(js), &n); err != nil {
		t.Fatalf("fixture: %v\n%s", err, js)
	}
	return &n
}

func compareScenarios(t *testing.T, orig, replay scenario) scenarioFidelity {
	t.Helper()
	return scenarioFidelityOf("cf_s1", orig.narrative(t), replay.narrative(t))
}

func TestScenarioFidelity_TheSameShapeIsTheSameWhateverTheWordingOfTheQuote(t *testing.T) {
	a, b := basePitr("plr_a"), basePitr("plr_b")
	b.evidence = `status":"feasible` // the model words it differently every time
	f := compareScenarios(t, a, b)
	if f.Verdict != verdictSame || len(f.Reasons) != 0 {
		t.Errorf("verdict %q reasons %v: the same playbooks, class, restore, objectives and a verified quote on both sides", f.Verdict, f.Reasons)
	}
}

func TestScenarioFidelity_EachDecisiveDimensionVoidsTheReplayOnItsOwn(t *testing.T) {
	for name, change := range map[string]func(*scenario){
		"a different later playbook": func(s *scenario) { s.remediation = "pbs_db_restart_action" },
		"no remediation reached":     func(s *scenario) { s.remediation = "" },
		"a different entry playbook": func(s *scenario) { s.entry = "pbs_connection_triage" },
		"a different class":          func(s *scenario) { s.class = "connection-pool-saturation" },
		"a different restore":        func(s *scenario) { s.option = "latest_backup_restore" },
		"a different target kind":    func(s *scenario) { s.target = "lsn=0/34000000" },
		"no restore at all":          func(s *scenario) { s.option = "" },
	} {
		replay := basePitr("plr_b")
		change(&replay)
		f := compareScenarios(t, basePitr("plr_a"), replay)
		if f.Verdict != verdictVoid || len(f.Reasons) == 0 {
			t.Errorf("%s: verdict %q, want the result void", name, f.Verdict)
		}
	}
}

func TestScenarioFidelity_ASecondaryDifferenceIsCloseNotVoid(t *testing.T) {
	for name, change := range map[string]func(*scenario){
		"other objectives in the way": func(s *scenario) { s.breach = "rto" },
		"none in the way":             func(s *scenario) { s.breach = "" },
		"no verified diagnosis quote": func(s *scenario) { s.evidence = "" },
	} {
		replay := basePitr("plr_b")
		change(&replay)
		f := compareScenarios(t, basePitr("plr_a"), replay)
		if f.Verdict != verdictClose || len(f.Reasons) != 1 {
			t.Errorf("%s: verdict %q reasons %v, want close on that one difference", name, f.Verdict, f.Reasons)
		}
	}
}

func TestScenarioFidelity_WhatOneSideDidNotRecordIsNotComparableAndNeverSame(t *testing.T) {
	replay := basePitr("plr_b")
	replay.class = "" // the replay's incident was never classified
	f := compareScenarios(t, basePitr("plr_a"), replay)
	if f.Verdict != verdictClose {
		t.Fatalf("verdict %q: a class missing on one side is not a difference, and not a match either", f.Verdict)
	}
	found := false
	for _, d := range f.Dims {
		if d.Name == "Kind of failure (class)" {
			found = d.Result == scenarioNotComparable
		}
	}
	if !found || !strings.Contains(strings.Join(f.Reasons, " "), "could not be compared") {
		t.Errorf("dims %+v reasons %v", f.Dims, f.Reasons)
	}
	// Control: a class that differs on both sides recorded is a void, not "not comparable".
	other := basePitr("plr_c")
	other.class = "bloat"
	if f := compareScenarios(t, basePitr("plr_a"), other); f.Verdict != verdictVoid {
		t.Errorf("a different class is void: %q", f.Verdict)
	}
}

func TestScenarioFidelity_ANoRestoreOnBothSidesIsTheSameFact(t *testing.T) {
	a, b := basePitr("plr_a"), basePitr("plr_b")
	a.option, b.option, a.breach, b.breach = "", "", "", ""
	f := compareScenarios(t, a, b)
	if f.Verdict != verdictSame {
		t.Errorf("verdict %q: neither restored, so there is nothing that differs", f.Verdict)
	}
}

func TestScenarioFidelity_ModelAndOriginAreContextNotDimensions(t *testing.T) {
	replay := basePitr("plr_b")
	replay.model, replay.origin = "claude-sonnet-5-5", "real"
	f := compareScenarios(t, basePitr("plr_a"), replay)
	if f.Verdict != verdictSame {
		t.Errorf("verdict %q: a different model is not a different scenario", f.Verdict)
	}
	joined := strings.Join(f.Context, "\n")
	if !strings.Contains(joined, "claude-haiku-4-5") || !strings.Contains(joined, "claude-sonnet-5-5") || !strings.Contains(joined, "origin faulttest") {
		t.Errorf("context = %q, want both models and both origins named", joined)
	}
}

func TestRenderScenarioFidelity_SaysWhatTheVerdictMeansAndThatItIsNotAResult(t *testing.T) {
	void := basePitr("plr_b")
	void.class = "bloat"
	var out strings.Builder
	renderScenarioFidelity(&out, compareScenarios(t, basePitr("plr_a"), void))
	for _, want := range []string{"NOT THE SAME: the result is void", "DIFFERS", "original: pitr-plan-feasible", "replay:   bloat", "Because:", "Do not read this replay's result",
		"not how well"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("void render lacks %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	renderScenarioFidelity(&out, compareScenarios(t, basePitr("plr_a"), basePitr("plr_b")))
	if strings.Contains(out.String(), "Do not read") || strings.Contains(out.String(), "Because:") || !strings.Contains(out.String(), "SAME") {
		t.Errorf("a same render:\n%s", out.String())
	}
}

func TestRunCapturesScenario_ReadsTheCaptureAndBothIncidentsAndRefusesTheOriginalAsItsOwnReplay(t *testing.T) {
	orig, replay := basePitr("plr_orig"), basePitr("plr_repl")
	replay.class = "bloat"
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/captures/cf_s1":
			_, _ = w.Write([]byte(`{"capture_id":"cf_s1","entry_run_id":"plr_orig","status":"approved"}`))
		case "/api/v1/incidents/plr_orig":
			_ = json.NewEncoder(w).Encode(orig.narrative(t))
		case "/api/v1/incidents/plr_repl":
			_ = json.NewEncoder(w).Encode(replay.narrative(t))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	var out strings.Builder
	if err := runCapturesFidelityScenario(&out, captureArgs(srv, "cf_s1", "plr_repl")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "NOT THE SAME") || !strings.Contains(strings.Join(paths, " "), "/api/v1/incidents/plr_orig") {
		t.Errorf("paths %v output:\n%s", paths, out.String())
	}
	if err := runCapturesFidelityScenario(io.Discard, captureArgs(srv, "cf_s1", "plr_orig")); err == nil || !strings.Contains(err.Error(), "a replay is a different run") {
		t.Errorf("the original as its own replay: %v", err)
	}
	for _, bad := range [][]string{{"cf_s1"}, {"plr_orig", "plr_repl"}, {"cf_s1", "inc_x"}} {
		if err := runCapturesFidelityScenario(io.Discard, captureArgs(srv, bad...)); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("arguments %v: %v, want the usage", bad, err)
		}
	}
	if err := runCapturesFidelityScenario(io.Discard, captureArgs(srv, "cf_s1", "plr_gone")); err == nil || !strings.Contains(err.Error(), "plr_gone") {
		t.Errorf("a replay that cannot be read: %v", err)
	}
}

func TestCaptureSubcommand_KnowsScenario(t *testing.T) {
	if sub, _, ok := captureSubcommand([]string{"fidelity-scenario", "cf_x", "plr_y"}); !ok || sub != "fidelity-scenario" {
		t.Errorf("fidelity-scenario is not a subcommand: %q %v", sub, ok)
	}
	// The old name is gone: it was never released, and a word that is not a subcommand is read as a run id.
	if _, _, ok := captureSubcommand([]string{"scenario", "cf_x", "plr_y"}); ok {
		t.Error("the old name `scenario` is still a subcommand")
	}
}
