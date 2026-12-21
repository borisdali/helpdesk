package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

func testCatalog() *Catalog {
	return &Catalog{Failures: []Failure{
		{ID: "f-idle", DiagnosisPlaybookSeriesID: "pbs_triage", Remediation: faultlib.RemediationSpec{PlaybookID: "pbs_remed"}},
		{ID: "f-lock", DiagnosisPlaybookSeriesID: "pbs_triage"},
		{ID: "f-vac", DiagnosisPlaybookSeriesID: "pbs_vac_triage", Remediation: faultlib.RemediationSpec{PlaybookID: "pbs_vac_remed"}},
	}}
}

func TestFaultsForSeries(t *testing.T) {
	cat := testCatalog()
	ids := func(fs []Failure) string {
		var s []string
		for _, f := range fs {
			s = append(s, f.ID)
		}
		return strings.Join(s, ",")
	}
	if got := ids(faultsForSeries(cat, "pbs_triage", nil)); got != "f-idle,f-lock" {
		t.Errorf("by diagnosis series = %q", got)
	}
	if got := ids(faultsForSeries(cat, "pbs_remed", nil)); got != "f-idle" {
		t.Errorf("by remediation series = %q", got)
	}
	if got := ids(faultsForSeries(cat, "pbs_triage", []string{"f-lock"})); got != "f-lock" {
		t.Errorf("--ids narrows, got %q", got)
	}
	if got := faultsForSeries(cat, "pbs_nothing", nil); len(got) != 0 {
		t.Errorf("a series no fault names = %v", got)
	}
	f := cat.Failures[0]
	if certFaultID(f, "pbs_triage") != "f-idle" || certFaultID(f, "pbs_remed") != "f-idle::hop:pbs_remed" {
		t.Errorf("cert ids: %q %q", certFaultID(f, "pbs_triage"), certFaultID(f, "pbs_remed"))
	}
}

func TestCheckCertifyTarget(t *testing.T) {
	path := infraWithEnvironments(t)
	cfg := func(conn, agent string) *HarnessConfig {
		c := &HarnessConfig{}
		c.InfraConfigPath, c.ConnStr, c.AgentConnStr = path, conn, agent
		return c
	}
	cases := []struct {
		name      string
		cfg       *HarnessConfig
		allowProd bool
		wantErr   string
	}{
		{"a staging target passes", cfg("stage", "stage"), false, ""},
		{"a prod target is refused", cfg("orders", "stage"), false, "production environment"},
		{"a prod agent target is refused too", cfg("stage", "orders"), false, "production environment"},
		{"the override lets a mislabelled one through", cfg("orders", "orders"), true, ""},
		{"a target with no test tag is refused by the tag check", cfg("host=nowhere.local port=5432", "stage"), false, "not found in infrastructure config"},
		{"no --conn", cfg("", "stage"), false, "--conn is required"},
		{"no --agent-conn", cfg("stage", ""), false, "--agent-conn is required"},
		{"no infra config", func() *HarnessConfig { c := cfg("stage", "stage"); c.InfraConfigPath = ""; return c }(), false, "--infra-config"},
	}
	for _, tc := range cases {
		err := checkCertifyTarget(tc.cfg, tc.allowProd)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.wantErr)
		}
	}
}

func cost(version string, runs int, steps, secs float64) *audit.CertCost {
	return &audit.CertCost{PlaybookVersion: version, Runs: runs, NRuns: runs, AvgSteps: steps, AvgWorkSecs: secs}
}

func TestPickCostPair(t *testing.T) {
	costs := []*audit.CertCost{cost("1.7", 5, 5, 50), cost("1.6", 5, 5.5, 57), cost("1.6", 5, 5.4, 55), cost("1.5", 5, 4.8, 50)}
	cur, prev := pickCostPair(costs, "1.7")
	if cur.PlaybookVersion != "1.7" || prev.PlaybookVersion != "1.6" || prev.AvgSteps != 5.5 {
		t.Errorf("pair = %+v %+v: the predecessor is the newest batch of the version before", cur, prev)
	}
	if cur, _ := pickCostPair(costs, "9.9"); cur != nil {
		t.Errorf("a version with no batch has no current batch: %v", cur)
	}
	if cur, prev := pickCostPair(costs[3:], "1.5"); cur == nil || prev != nil {
		t.Errorf("a version certified alone has nothing to be set against: %v %v", cur, prev)
	}
	// After a rollback the active version's batch is the OLDER one: it is set against the
	// newer version it replaced, not left with nothing.
	cur, prev = pickCostPair(costs, "1.5")
	if cur == nil || cur.PlaybookVersion != "1.5" || prev == nil || prev.PlaybookVersion != "1.7" {
		t.Errorf("after a rollback 1.5 is set against the newest other version, 1.7: %+v %+v", cur, prev)
	}
}

func certRow(pass float64, stable, clean, attr bool) *audit.FaultStabilityCert {
	return &audit.FaultStabilityCert{PassRate: pass, IsStable: stable, IsClean: clean, AttributionConsistent: attr}
}

func TestCompareCerts(t *testing.T) {
	good := certRow(1, true, true, true)
	cases := []struct {
		name      string
		cur, prev *audit.CertCost
		cc, pc    *audit.FaultStabilityCert
		want      string
		wantIn    []string
	}{
		{"nothing moved", cost("1.6", 5, 5, 50), cost("1.5", 5, 5, 50), good, good, learningFlat, []string{"steps", "same"}},
		{"fewer steps and less time", cost("1.6", 5, 3, 30), cost("1.5", 5, 5, 50), good, good, learningImproving, []string{"better"}},
		{"more steps, same time (the v0.37 experiment's shape, past a fifth)", cost("1.6", 5, 6.5, 50), cost("1.5", 5, 5, 50), good, good, learningWorse, []string{"worse"}},
		{"faster but loses the gate's trust", cost("1.6", 5, 3, 30), cost("1.5", 5, 5, 50), certRow(1, true, false, true), good, playbookMixed, []string{"gate trust", "not earned"}},
		{"slower and loses trust", cost("1.6", 5, 5, 80), cost("1.5", 5, 5, 50), certRow(0.6, false, true, true), good, learningWorse, []string{"pass rate"}},
		{"no earlier batch", cost("1.6", 5, 5, 50), nil, good, nil, learningNotEnough, nil},
		{"no cost for this batch", nil, cost("1.5", 5, 5, 50), good, good, learningNotEnough, nil},
	}
	for _, tc := range cases {
		cmp := compareCerts("f", tc.cur, tc.prev, tc.cc, tc.pc)
		if cmp.Verdict != tc.want {
			t.Errorf("%s: verdict = %q, want %q (%+v)", tc.name, cmp.Verdict, tc.want, cmp.Changes)
		}
		out := formatCertComparison(cmp, "pbs_x")
		for _, w := range tc.wantIn {
			if !strings.Contains(out, w) {
				t.Errorf("%s: output lacks %q:\n%s", tc.name, w, out)
			}
		}
	}
}

// A worse or mixed verdict names the rollback command and leaves running it to the operator.
func TestFormatCertComparison_OffersRollbackOnlyWhenWorse(t *testing.T) {
	good := certRow(1, true, true, true)
	worse := formatCertComparison(compareCerts("f", cost("1.6", 5, 8, 50), cost("1.5", 5, 5, 50), good, good), "pbs_x")
	if !strings.Contains(worse, "vault playbook rollback pbs_x --to 1.5") {
		t.Errorf("a worse verdict prints the rollback command:\n%s", worse)
	}
	flat := formatCertComparison(compareCerts("f", cost("1.6", 5, 5, 50), cost("1.5", 5, 5, 50), good, good), "pbs_x")
	if strings.Contains(flat, "rollback") {
		t.Errorf("a flat verdict does not suggest a rollback:\n%s", flat)
	}
	none := formatCertComparison(compareCerts("f", cost("1.6", 5, 5, 50), nil, good, nil), "pbs_x")
	if !strings.Contains(none, "No earlier version has a certification") || !strings.Contains(none, "--baseline") {
		t.Errorf("no predecessor says how to get one:\n%s", none)
	}
}

func TestCertifyPlan(t *testing.T) {
	cfg := &HarnessConfig{}
	cfg.DiagnosisModel, cfg.AgentConnStr, cfg.ConnStr = "m", "faulttest-db-local", "host=localhost port=15432"
	out := certifyPlan(cfg, "pbs_remed", "1.6", testCatalog().Failures[:2], 5)
	for _, want := range []string{"pbs_remed 1.6", "model:   m", "f-idle, f-lock", "5 per fault", "20 minute(s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "not enough") {
		t.Errorf("five runs is enough:\n%s", out)
	}
	if !strings.Contains(certifyPlan(cfg, "pbs_remed", "1.6", testCatalog().Failures[:1], 3), "not enough") {
		t.Error("three runs must say the comparison says not enough")
	}
}

// The flags of certify, activate and rollback are registered on the same flag set as the
// run's: a duplicate name panics at start-up, so each command's set must build.
func TestCertificationFlagsDoNotClash(t *testing.T) {
	build := func(register func(*flag.FlagSet)) {
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("flag registration panicked: %v", r)
			}
		}()
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		register(fs)
		loadConfig(fs, []string{"--conn", "x", "--agent-conn", "y", "pbs_x"})
	}
	build(func(fs *flag.FlagSet) { var o certifyOptions; registerCertifyFlags(fs, &o, true) })
	build(func(fs *flag.FlagSet) {
		var o certifyOptions
		var s string
		var b bool
		fs.StringVar(&s, "reason", "", "")
		fs.BoolVar(&b, "force", false, "")
		fs.BoolVar(&b, "certify", false, "")
		fs.BoolVar(&b, "baseline", false, "")
		fs.StringVar(&s, "to", "", "")
		registerCertifyFlags(fs, &o, false)
	})
}

func certifyGateway(t *testing.T, version string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/fleet/playbooks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"playbooks": []map[string]any{ //nolint:errcheck
			{"playbook_id": "pb_1", "series_id": r.URL.Query().Get("series_id"), "version": version, "name": "N"}}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestRunCertify_Refusals_AndDryRun(t *testing.T) {
	path := infraWithEnvironments(t)
	gw := certifyGateway(t, "1.6")
	base := func() *HarnessConfig {
		c := &HarnessConfig{}
		c.GatewayURL, c.DiagnosisModel, c.InfraConfigPath = gw.URL, "m", path
		c.ConnStr, c.AgentConnStr = "stage", "stage"
		return c
	}
	var out bytes.Buffer
	run := func(cfg *HarnessConfig, series string, opts certifyOptions) error {
		out.Reset()
		return runCertify(&out, cfg, series, 5, false, opts)
	}
	if err := run(base(), "pb_notaseries", certifyOptions{}); err == nil || !strings.Contains(err.Error(), "not a series ID") {
		t.Errorf("a playbook id = %v", err)
	}
	noModel := base()
	noModel.DiagnosisModel = ""
	if err := run(noModel, "pbs_connection_remediate", certifyOptions{}); err == nil || !strings.Contains(err.Error(), "diagnosis model") {
		t.Errorf("no model = %v", err)
	}
	prod := base()
	prod.ConnStr = "orders"
	if err := run(prod, "pbs_connection_remediate", certifyOptions{}); err == nil || !strings.Contains(err.Error(), "refusing to certify") ||
		!strings.Contains(err.Error(), "production environment") {
		t.Errorf("a prod target = %v", err)
	}
	if err := run(base(), "pbs_no_fault_names_this", certifyOptions{}); err == nil || !strings.Contains(err.Error(), "no fault in the catalog") {
		t.Errorf("a series no fault names = %v", err)
	}
	if err := run(base(), "pbs_connection_remediate", certifyOptions{DryRun: true}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	for _, want := range []string{"Certifying pbs_connection_remediate 1.6", "db-idle-in-transaction", "5 per fault", "--dry-run: nothing was run"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out.String())
		}
	}
}
