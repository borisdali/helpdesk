package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// compareGateway serves everything playbook-compare reads: the active playbooks, the stored
// versions of a series, one version's text, every cert, a cert ID's cost and cert history,
// and the per-version run statistics.
type compareGateway struct {
	srv      *httptest.Server
	active   []playbookRef
	versions map[string][]playbookRef  // series -> versions
	bodies   map[string]map[string]any // playbook id -> the playbook as the API returns it
	certs    []audit.FaultStabilityCert
	costs    map[string][]*audit.CertCost // cert id -> newest first
	history  map[string][]audit.FaultStabilityCert
	stats    map[string][]versionStats
	// statsDown makes the version-stats route fail, as a gateway that cannot reach its store would.
	statsDown bool
	// costDown and activeDown do the same for the cert cost route and the active playbooks list.
	costDown, activeDown bool
}

func newCompareGateway(t *testing.T) *compareGateway {
	t.Helper()
	g := &compareGateway{
		versions: map[string][]playbookRef{}, bodies: map[string]map[string]any{},
		costs: map[string][]*audit.CertCost{}, history: map[string][]audit.FaultStabilityCert{}, stats: map[string][]versionStats{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/fleet/playbooks", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("series_id") != "" {
			json.NewEncoder(w).Encode(map[string]any{"playbooks": g.versions[r.URL.Query().Get("series_id")]}) //nolint:errcheck
			return
		}
		if g.activeDown {
			http.Error(w, "store unavailable", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"playbooks": g.active}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/playbooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		b, ok := g.bodies[r.PathValue("id")]
		if !ok {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(b) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"certs": g.certs}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{id}/cost", func(w http.ResponseWriter, r *http.Request) {
		if g.costDown {
			http.Error(w, "store unavailable", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"costs": g.costs[r.PathValue("id")]}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"history": g.history[r.PathValue("id")]}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/series/{id}/version-stats", func(w http.ResponseWriter, r *http.Request) {
		if g.statsDown {
			http.Error(w, "store unavailable", http.StatusInternalServerError)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"versions": g.stats[r.PathValue("id")]}) //nolint:errcheck
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func (g *compareGateway) cfg() *HarnessConfig {
	c := &HarnessConfig{}
	c.GatewayURL, c.DiagnosisModel = g.srv.URL, "m"
	return c
}

func trustedCert(fault, series, version string) audit.FaultStabilityCert {
	return audit.FaultStabilityCert{FaultID: fault, PlaybookSeriesID: series, DiagnosisModel: "m", PlaybookVersion: version,
		PassRate: 1, IsStable: true, IsClean: true, AttributionConsistent: true}
}

// compareFixture is a fleet in which pbs_remed got worse (1.6 against 1.5), pbs_triage did
// not change, pbs_vac has a batch for its active version only, and pbs_new has no cert.
func compareFixture(t *testing.T) *compareGateway {
	t.Helper()
	g := newCompareGateway(t)
	pb := func(id, series, version, source string, active bool, verdict string) playbookRef {
		return playbookRef{PlaybookID: id, SeriesID: series, Version: version, Source: source, IsActive: active, JudgeVerdict: verdict, JudgeModel: "judge-m", Name: "N"}
	}
	g.versions["pbs_remed"] = []playbookRef{pb("pb_r5", "pbs_remed", "1.5", "system", false, ""), pb("pb_r6", "pbs_remed", "1.6", "generated", true, "APPROVE")}
	g.versions["pbs_triage"] = []playbookRef{pb("pb_t6", "pbs_triage", "1.6", "system", false, ""), pb("pb_t7", "pbs_triage", "1.7", "system", true, "")}
	g.versions["pbs_vac"] = []playbookRef{pb("pb_v1", "pbs_vac", "1.0", "system", true, "")}
	g.versions["pbs_new"] = []playbookRef{pb("pb_n1", "pbs_new", "1.0", "system", true, "")}
	g.active = []playbookRef{g.versions["pbs_new"][0], g.versions["pbs_remed"][1], g.versions["pbs_vac"][0], g.versions["pbs_triage"][1]}

	remedID, triageID, vacID := "f-idle::hop:pbs_remed", "f-idle", "f-vac"
	g.certs = []audit.FaultStabilityCert{
		trustedCert(remedID, "pbs_remed", "1.6"), trustedCert(triageID, "pbs_triage", "1.7"), trustedCert(vacID, "pbs_vac", "1.0"),
	}
	g.costs[remedID] = []*audit.CertCost{
		{PlaybookVersion: "1.6", Runs: 5, AvgSteps: 8, AvgWorkSecs: 50},
		{PlaybookVersion: "1.5", Runs: 5, AvgSteps: 5, AvgWorkSecs: 50},
	}
	g.history[remedID] = []audit.FaultStabilityCert{trustedCert(remedID, "pbs_remed", "1.6"), trustedCert(remedID, "pbs_remed", "1.5")}
	g.costs[triageID] = []*audit.CertCost{
		{PlaybookVersion: "1.7", Runs: 5, AvgSteps: 4, AvgWorkSecs: 30},
		{PlaybookVersion: "1.6", Runs: 5, AvgSteps: 4, AvgWorkSecs: 30},
	}
	g.history[triageID] = []audit.FaultStabilityCert{trustedCert(triageID, "pbs_triage", "1.7"), trustedCert(triageID, "pbs_triage", "1.6")}
	g.costs[vacID] = []*audit.CertCost{{PlaybookVersion: "1.0", Runs: 5, AvgSteps: 5, AvgWorkSecs: 40}}
	g.history[vacID] = []audit.FaultStabilityCert{trustedCert(vacID, "pbs_vac", "1.0")}

	g.bodies["pb_r5"] = map[string]any{"playbook_id": "pb_r5", "series_id": "pbs_remed", "version": "1.5", "name": "N", "description": "d",
		"guidance": "Step 1: look.\nStep 2: terminate.\nStep 3: verify.", "symptoms": []string{"a"}, "escalation": []string{"x"}, "execution_mode": "agent_approve", "approval_mode": "manual"}
	g.bodies["pb_r6"] = map[string]any{"playbook_id": "pb_r6", "series_id": "pbs_remed", "version": "1.6", "name": "N", "description": "d",
		"guidance": "Step 1: look.\nStep 1A: look at locks.\nStep 2: terminate.\nStep 3: verify.", "symptoms": []string{"a", "b"}, "escalation": []string{"x", "y", "z"},
		"execution_mode": "agent_approve", "approval_mode": "manual"}
	g.stats["pbs_remed"] = []versionStats{
		{Version: "1.5", TotalRuns: 13, ResolutionRate: 0.769, AvgStepCount: 5.0, AvgRecoverySecs: 28.6},
		{Version: "1.6", TotalRuns: 6, ResolutionRate: 1, AvgStepCount: 5.5, AvgRecoverySecs: 33.6, IsActive: true},
	}
	return g
}

func runCompare(t *testing.T, g *compareGateway, args ...string) (string, error) {
	t.Helper()
	cfg := g.cfg()
	c := &playbookCompareCommand{Cfg: cfg}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--problems":
			c.Problems = true
		case "--all":
			c.All = true
		case "--from":
			i++
			c.From = args[i]
		case "--to":
			i++
			c.To = args[i]
		default:
			c.Series = args[i]
		}
	}
	var out bytes.Buffer
	err := runPlaybookCompare(&out, c)
	return out.String(), err
}

func TestFleetComparison_WorstFirst_AndNotComparedHiddenUnlessAsked(t *testing.T) {
	g := compareFixture(t)
	out, err := runCompare(t, g)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Index(out, "pbs_remed") > strings.Index(out, "pbs_triage") {
		t.Errorf("the worse series comes before the flat one:\n%s", out)
	}
	for _, want := range []string{
		"by certification batches (model m)", "WORSE", "FLAT",
		"f-idle::hop:pbs_remed: steps 5.0 → 8.0 worse",
		"faulttest vault playbook rollback pbs_remed --to 1.5",
		"2 series compared: 1 worse, 0 mixed, 0 improving, 1 flat.",
		"2 have no comparison yet (--all lists them)", "nothing was rolled back",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "pbs_vac") || strings.Contains(out, "pbs_new") {
		t.Errorf("series with no comparison are hidden by default:\n%s", out)
	}

	all, _ := runCompare(t, g, "--all")
	for _, want := range []string{"pbs_vac", "NOT COMPARED", "no other version has a batch to compare with", "pbs_new", "no certification on record for this model"} {
		if !strings.Contains(all, want) {
			t.Errorf("--all lacks %q:\n%s", want, all)
		}
	}
	problems, _ := runCompare(t, g, "--problems")
	if strings.Contains(problems, "pbs_triage") || !strings.Contains(problems, "pbs_remed") {
		t.Errorf("--problems keeps only the worse and the mixed:\n%s", problems)
	}
}

// The point of one shared reader: for the same pair of versions, vault certify's read-back,
// the fleet table and the series view say the same thing, with the same numbers.
func TestPlaybookCompare_AgreesWithVaultCertify(t *testing.T) {
	g := compareFixture(t)

	var certify bytes.Buffer
	printCertification(&certify, g.cfg(), "pbs_remed", "1.6", testCatalogForRemed())
	fleet, _ := runCompare(t, g)
	series, err := runCompare(t, g, "pbs_remed")
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := runCompare(t, g, "pbs_remed", "--from", "1.5", "--to", "1.6")
	if err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(certify.String(), "Worse.") || !strings.Contains(fleet, "WORSE") ||
		!strings.Contains(series, "Verdict: worse") || !strings.Contains(explicit, "Verdict: worse") {
		t.Errorf("the verdict differs between commands:\ncertify:\n%s\nfleet:\n%s\nseries:\n%s\nexplicit:\n%s", certify.String(), fleet, series, explicit)
	}
	// The metric lines are the same function's output, so they read the same everywhere.
	for _, want := range []string{"5.0 → 8.0", "work time", "50s → 50s"} {
		for name, out := range map[string]string{"certify": certify.String(), "series": series, "explicit": explicit} {
			if !strings.Contains(out, want) {
				t.Errorf("%s output lacks %q:\n%s", name, want, out)
			}
		}
	}
}

func testCatalogForRemed() []Failure {
	return []Failure{testCatalog().Failures[0]} // f-idle: remediated by pbs_remed, so its cert id is f-idle::hop:pbs_remed
}

func TestSeriesComparison_Detail(t *testing.T) {
	g := compareFixture(t)
	out, err := runCompare(t, g, "pbs_remed")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Playbook pbs_remed: 1.5 → 1.6   (model m)",
		"judge verdict APPROVE (judge-m)",
		"guidance: +1 −0 lines", "symptoms: +1 −0", "escalation conditions: +2 −0",
		"full diff: faulttest vault playbook diff pb_r5 pb_r6",
		"Certification batches (the basis of the verdict)",
		"The judge approved this version; the batches say otherwise.",
		"All runs of each version (monitoring, not a verdict",
		"faulttest vault learning --series pbs_remed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "OPERATIONAL") {
		t.Errorf("no operational field changed:\n%s", out)
	}
}

// The run statistics shown beside the verdict read exactly as `vault versions` and
// `vault learning --series` print them: rounded, never truncated, the same duration format.
func TestSeriesComparison_StatsReadLikeTheOtherCommands(t *testing.T) {
	g := compareFixture(t)
	out, _ := runCompare(t, g, "pbs_remed")
	for _, want := range []string{"success 77%", "29s", "34s", "13 runs", "5.5 steps"} {
		if !strings.Contains(out, want) {
			t.Errorf("series output lacks %q:\n%s", want, out)
		}
	}
	var table bytes.Buffer
	table.WriteString(captureStdout(func() { printVersionTable("", g.stats["pbs_remed"]) }))
	table.WriteString(formatPlaybookLoop(assessPlaybookLoop("pbs_remed", g.stats["pbs_remed"])))
	for _, want := range []string{"77%", "29s", "34s"} {
		if !strings.Contains(table.String(), want) {
			t.Errorf("vault versions / learning lack %q, so the commands disagree:\n%s", want, table.String())
		}
	}
	if strings.Contains(out, "Improving") || strings.Contains(out, "Verdict: improving") {
		t.Errorf("the run statistics must not produce a second verdict:\n%s", out)
	}
}

func TestSeriesComparison_OperationalChangeIsFlagged(t *testing.T) {
	g := compareFixture(t)
	g.bodies["pb_r6"]["execution_mode"] = "agent_auto"
	out, _ := runCompare(t, g, "pbs_remed")
	if !strings.Contains(out, "OPERATIONAL fields changed (execution agent_approve → agent_auto") {
		t.Errorf("an operational change is called out:\n%s", out)
	}
}

func TestSeriesComparison_NoCertificationOnRecord(t *testing.T) {
	g := compareFixture(t)
	out, err := runCompare(t, g, "pbs_new")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"none on record for pbs_new under model m", "Verdict: not compared. no certification on record for this model.", "no other version to compare the text with"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestSeriesComparison_UnknownVersions(t *testing.T) {
	g := compareFixture(t)
	if _, err := runCompare(t, g, "pbs_remed", "--to", "9.9"); err == nil || !strings.Contains(err.Error(), "1.5, 1.6*") {
		t.Errorf("an unknown --to lists what is stored: %v", err)
	}
	if _, err := runCompare(t, g, "pbs_remed", "--from", "9.9"); err == nil || !strings.Contains(err.Error(), "no version \"9.9\"") {
		t.Errorf("an unknown --from: %v", err)
	}
}

func TestParsePlaybookCompareArgs(t *testing.T) {
	t.Setenv("HELPDESK_MODEL_NAME", "m")
	t.Setenv("FAULTTEST_GATEWAY_URL", "http://gw")
	if c, err := parsePlaybookCompareArgs(nil); err != nil || c.Series != "" {
		t.Errorf("fleet mode = %v %v", c, err)
	}
	if c, err := parsePlaybookCompareArgs([]string{"pbs_x", "--from", "1.5", "--to", "1.6"}); err != nil || c.Series != "pbs_x" || c.From != "1.5" || c.To != "1.6" {
		t.Errorf("series mode = %+v %v", c, err)
	}
	if _, err := parsePlaybookCompareArgs([]string{"--from", "1.5"}); err == nil || !strings.Contains(err.Error(), "need a series") {
		t.Errorf("--from without a series = %v", err)
	}
	if _, err := parsePlaybookCompareArgs([]string{"pb_abc"}); err == nil || !strings.Contains(err.Error(), "not a series ID") {
		t.Errorf("a playbook id = %v", err)
	}
	if _, err := parsePlaybookCompareArgs([]string{"pbs_a", "pbs_b"}); err == nil || !strings.Contains(err.Error(), "Usage: faulttest vault playbook-compare") {
		t.Errorf("two series = %v", err)
	}
	t.Setenv("HELPDESK_MODEL_NAME", "")
	if _, err := parsePlaybookCompareArgs(nil); err == nil || !strings.Contains(err.Error(), "model is unknown") {
		t.Errorf("no model = %v", err)
	}
}

func TestSeriesVerdict(t *testing.T) {
	good := certRow(1, true, true, true)
	cmpOf := func(cur, prev *audit.CertCost) faultCertification {
		return faultCertification{FaultID: "f", Cmp: compareCerts("f", cur, prev, good, good)}
	}
	flat := cmpOf(cost("1.6", 5, 5, 50), cost("1.5", 5, 5, 50))
	worse := cmpOf(cost("1.6", 5, 9, 50), cost("1.5", 5, 5, 50))
	better := cmpOf(cost("1.6", 5, 3, 50), cost("1.5", 5, 5, 50))
	noPrev := cmpOf(cost("1.6", 5, 5, 50), nil)
	noCur := cmpOf(nil, cost("1.5", 5, 5, 50))

	cases := []struct {
		name       string
		faults     []faultCertification
		certIDs    int
		want       string
		wantReason string
	}{
		{"all flat", []faultCertification{flat, flat}, 2, learningFlat, ""},
		{"one worse among flat is worse", []faultCertification{flat, worse}, 2, learningWorse, ""},
		{"better and worse across faults is mixed", []faultCertification{better, worse}, 2, playbookMixed, ""},
		{"only the comparable faults count", []faultCertification{worse, noPrev}, 2, learningWorse, ""},
		{"no cert on record", nil, 0, verdictNotCompared, "no certification on record"},
		{"active version has no batch", []faultCertification{noCur}, 1, verdictNotCompared, "the active version has no certification batch"},
		{"no other version has a batch", []faultCertification{noPrev}, 1, verdictNotCompared, "no other version has a batch"},
		{"a read error is said", []faultCertification{{FaultID: "f", Err: errors.New("down")}}, 1, verdictNotCompared, "could not read what a batch cost: down"},
	}
	for _, tc := range cases {
		v, reason, _, _ := seriesVerdict(tc.faults, tc.certIDs)
		if v != tc.want || !strings.Contains(reason, tc.wantReason) {
			t.Errorf("%s: verdict %q reason %q, want %q containing %q", tc.name, v, reason, tc.want, tc.wantReason)
		}
	}
}

func TestSummarizeTextChange(t *testing.T) {
	before := &diffPlaybook{Name: "n", Description: "d", Guidance: "a\nb\nc", Symptoms: []string{"s1"}, Escalation: []string{"e1", "e2"}, ExecutionMode: "agent", ApprovalMode: "manual"}
	after := &diffPlaybook{Name: "n", Description: "d", Guidance: "a\nc\nd\ne", Symptoms: []string{"s1"}, Escalation: []string{"e1"}, ExecutionMode: "agent", ApprovalMode: "manual"}
	got := strings.Join(summarizeTextChange(before, after), "; ")
	if !strings.Contains(got, "guidance: +2 −1 lines") || !strings.Contains(got, "escalation conditions: +0 −1") || strings.Contains(got, "symptoms") || strings.Contains(got, "OPERATIONAL") {
		t.Errorf("summary = %q", got)
	}
	if got := summarizeTextChange(before, before); len(got) != 1 || !strings.Contains(got[0], "no change") {
		t.Errorf("identical texts = %v", got)
	}
	after.ApprovalMode = "auto"
	if got := strings.Join(summarizeTextChange(before, after), "; "); !strings.Contains(got, "OPERATIONAL fields changed") {
		t.Errorf("an approval mode change is operational: %q", got)
	}
}

// The two views that show every run of a version point to the command that judges on
// batches, so a reader who finds them disagreeing is told where the verdict is made.
func TestRunStatisticsViewsPointToPlaybookCompare(t *testing.T) {
	g := compareFixture(t)
	loop := formatPlaybookLoop(assessPlaybookLoop("pbs_remed", g.stats["pbs_remed"]))
	if !strings.Contains(loop, "faulttest vault playbook-compare pbs_remed") {
		t.Errorf("vault learning --series does not point to playbook-compare:\n%s", loop)
	}
	if !strings.Contains(versionsCompareHint, "vault playbook-compare <series-id>") {
		t.Errorf("vault versions does not point to playbook-compare: %q", versionsCompareHint)
	}
}

// --problems keeps only the worse and the mixed, and a series with no comparison is not one
// of them: it stays hidden even when --all asks for the not-compared rows.
func TestFleetComparison_ProblemsWinsOverAll(t *testing.T) {
	g := compareFixture(t)
	out, err := runCompare(t, g, "--problems", "--all")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "pbs_remed") {
		t.Errorf("the worse series is kept:\n%s", out)
	}
	for _, hidden := range []string{"pbs_triage", "pbs_vac", "pbs_new", "NOT COMPARED"} {
		if strings.Contains(out, hidden) {
			t.Errorf("--problems --all still lists %q:\n%s", hidden, out)
		}
	}
	// The summary still counts every series: the flag filters rows, not the arithmetic.
	if !strings.Contains(out, "2 series compared: 1 worse, 0 mixed, 0 improving, 1 flat.") {
		t.Errorf("summary changed under --problems:\n%s", out)
	}

	g2 := compareFixture(t)
	g2.costs["f-idle::hop:pbs_remed"][0].AvgSteps = 5 // 1.6 no longer worse
	none, _ := runCompare(t, g2, "--problems")
	if !strings.Contains(none, "(none)") {
		t.Errorf("nothing worse says so:\n%s", none)
	}
}

// After a rollback the active version is the OLDER one, and the comparison is against the
// last other version that was certified: the one rolled away from. A worse 1.6 makes the
// restored 1.5 read as improving, and the row names what it is set against.
func TestFleetComparison_AfterARollbackTheOlderVersionIsSetAgainstTheNewer(t *testing.T) {
	g := compareFixture(t)
	g.versions["pbs_remed"][0].IsActive, g.versions["pbs_remed"][1].IsActive = true, false
	g.active = []playbookRef{g.versions["pbs_remed"][0]}
	g.certs = []audit.FaultStabilityCert{trustedCert("f-idle::hop:pbs_remed", "pbs_remed", "1.6")}
	// The cert history and costs still hold both batches; the newest batch is 1.6's.
	out, err := runCompare(t, g)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pbs_remed", "1.5", "1.6", "IMPROVING"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "WORSE") {
		t.Errorf("the version put back is not worse than the one it replaced:\n%s", out)
	}
}

// Certs are kept per model: certs under another model do not make a series comparable.
func TestFleetComparison_OnlyTheCurrentModelsCertsCount(t *testing.T) {
	g := compareFixture(t)
	for i := range g.certs {
		g.certs[i].DiagnosisModel = "another-model"
	}
	out, err := runCompare(t, g, "--all")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "WORSE") || !strings.Contains(out, "0 series compared") || !strings.Contains(out, "no certification on record for this model") {
		t.Errorf("certs under another model must not be compared:\n%s", out)
	}
}

// A series whose active version has no batch but an older one does is not compared, and the
// series view says why instead of printing an empty comparison.
func TestSeriesComparison_ActiveVersionHasNoBatch(t *testing.T) {
	g := compareFixture(t)
	g.costs["f-idle::hop:pbs_remed"] = g.costs["f-idle::hop:pbs_remed"][1:] // only 1.5's batch remains
	out, err := runCompare(t, g, "pbs_remed")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Verdict: not compared. the active version has no certification batch") {
		t.Errorf("output:\n%s", out)
	}
}

// The run statistics are a courtesy: when they cannot be read the verdict section stands.
func TestSeriesComparison_StatsUnavailableDoesNotHideTheVerdict(t *testing.T) {
	g := compareFixture(t)
	g.statsDown = true
	out, err := runCompare(t, g, "pbs_remed")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Verdict: worse") || strings.Contains(out, "All runs of each version") {
		t.Errorf("without statistics the verdict stays and the statistics section is left out:\n%s", out)
	}
}

// A judged version that has not run yet is listed as such, not as 0% success.
func TestStatsLine_NoRunsYet(t *testing.T) {
	if got := statsLine(versionStats{Version: "1.6"}); got != "1.6      no runs yet" {
		t.Errorf("statsLine = %q", got)
	}
}
