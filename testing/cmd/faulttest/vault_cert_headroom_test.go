package main

import (
	"bytes"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

func hcert(id, series, version string, pass float64, stable, clean, attr bool) audit.FaultStabilityCert {
	return audit.FaultStabilityCert{FaultID: id, PlaybookSeriesID: series, DiagnosisModel: "m", PlaybookVersion: version,
		NRuns: 5, PassRate: pass, IsStable: stable, IsClean: clean, AttributionConsistent: attr}
}

func TestHeadroomTier(t *testing.T) {
	cases := []struct {
		name string
		c    audit.FaultStabilityCert
		want int
	}{
		{"unstable outranks everything", hcert("f", "s", "1", 0.6, false, false, false), tierUnstable},
		{"dirty", hcert("f", "s", "1", 1, true, false, false), tierDirty},
		{"attribution", hcert("f", "s", "1", 1, true, true, false), tierAttribution},
		{"stable and clean, one run failed", hcert("f", "s", "1", 0.8, true, true, true), tierPassRate},
		{"nothing weak", hcert("f", "s", "1", 1, true, true, true), tierClean},
	}
	for _, tc := range cases {
		if got := headroomTier(tc.c); got != tc.want {
			t.Errorf("%s: tier %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestHeadroomWhy(t *testing.T) {
	c := hcert("f", "s", "1", 0.6, false, false, false)
	c.ConfRangePP, c.WarningCount = 41, 3
	c.WarningDistribution = map[string]int{"mismatch": 1, "protocol_violation": 2}
	c.PrimaryAttribution = attributionUnknown
	why := strings.Join(headroomWhy(c), " | ")
	for _, want := range []string{
		"UNSTABLE (pass 60%, confidence spread 41pp)",
		"DIRTY (3 run(s) tripped a verified warning: protocol_violation ×2, mismatch ×1)",
		"attribution UNKNOWN", "taxonomy may lack a class",
	} {
		if !strings.Contains(why, want) {
			t.Errorf("why lacks %q:\n%s", want, why)
		}
	}

	split := hcert("f", "s", "1", 1, true, true, false)
	split.PrimaryAttribution = "a"
	split.AttributionDistribution = map[string]int{"a": 3, "b": 2}
	if got := strings.Join(headroomWhy(split), "|"); !strings.Contains(got, "attribution inconsistent (a ×3, b ×2)") {
		t.Errorf("a split attribution says how it split: %q", got)
	}
	thin := hcert("f", "s", "1", 1, true, true, true)
	thin.NRuns = 3
	if got := strings.Join(headroomWhy(thin), "|"); !strings.Contains(got, "only 3 run(s): thin evidence") {
		t.Errorf("thin evidence is said: %q", got)
	}
	if got := headroomWhy(hcert("f", "s", "1", 1, true, true, true)); len(got) != 1 || got[0] != "nothing in the cert" {
		t.Errorf("a clean cert = %v", got)
	}
	if got := strings.Join(headroomWhy(hcert("f", "s", "1", 0.8, true, true, true)), "|"); !strings.Contains(got, "pass rate 80%") {
		t.Errorf("a stable cert with a failed run says the pass rate: %q", got)
	}
}

// A dirty cert with no warning count recorded says DIRTY and nothing invented after it, and a
// series whose weakest cert is clean is hidden by --by-series like a clean row.
func TestHeadroom_DirtyWithoutCount_AndCleanSeriesHiddenBySeries(t *testing.T) {
	if got := headroomWhy(hcert("f", "s", "1", 1, true, false, true)); len(got) != 1 || got[0] != "DIRTY" {
		t.Errorf("why = %v", got)
	}
	rows := assessHeadroom([]audit.FaultStabilityCert{
		hcert("weak", "pbs_a", "1", 0.4, false, true, true),
		hcert("fine1", "pbs_b", "1", 1, true, true, true),
		hcert("fine2", "pbs_b", "1", 1, true, true, true),
	}, "m", nil, nil, nil)
	out := formatHeadroom(rows, "m", headroomOptions{Limit: 15, BySeries: true}, 0)
	if !strings.Contains(out, "pbs_a") || strings.Contains(out, "pbs_b") {
		t.Errorf("--by-series hides a series whose weakest cert is clean:\n%s", out)
	}
	all := formatHeadroom(rows, "m", headroomOptions{Limit: 15, BySeries: true, All: true}, 0)
	if !strings.Contains(all, "2 certs on this series: fine1, fine2") {
		t.Errorf("--all --by-series lists it with its certs:\n%s", all)
	}
}

func TestAssessHeadroom_RanksWorstFirst_PerModel(t *testing.T) {
	certs := []audit.FaultStabilityCert{
		hcert("clean-slow", "pbs_a", "1.0", 1, true, true, true),
		hcert("passrate", "pbs_b", "1.0", 0.8, true, true, true),
		hcert("unstable-bad", "pbs_c", "1.0", 0.4, false, true, true),
		hcert("unstable-less-bad", "pbs_d", "1.0", 0.6, false, true, true),
		hcert("dirty", "pbs_e", "1.0", 1, true, false, true),
		hcert("attr", "pbs_f", "1.0", 1, true, true, false),
		hcert("clean-fast", "pbs_g", "1.0", 1, true, true, true),
		{FaultID: "other-model", PlaybookSeriesID: "pbs_h", DiagnosisModel: "x", IsStable: false},
	}
	costs := map[string]*audit.CertCost{"clean-slow": {AvgSteps: 9}, "clean-fast": {AvgSteps: 3}}
	rows := assessHeadroom(certs, "m", nil, nil, func(id, _ string) *audit.CertCost { return costs[id] })

	var got []string
	for _, r := range rows {
		got = append(got, r.CertID)
	}
	want := "unstable-bad,unstable-less-bad,dirty,attr,passrate,clean-slow,clean-fast"
	if strings.Join(got, ",") != want {
		t.Errorf("order = %v\nwant    %s: tier, then lower pass rate, and among clean certs the costlier first", got, want)
	}
	for _, r := range rows {
		if r.CertID == "other-model" {
			t.Error("a cert under another model is not ranked")
		}
	}
}

func TestAssessHeadroom_CatalogJoinHopsAndStale(t *testing.T) {
	cat := &Catalog{Failures: []Failure{{ID: "f-idle", Name: "Idle", Category: "database", Severity: "high"}}}
	certs := []audit.FaultStabilityCert{
		hcert("f-idle", "pbs_triage", "1.7", 1, true, true, true),
		hcert("f-idle::hop:pbs_remed", "pbs_remed", "1.5", 1, true, true, true),
		hcert("not-in-catalog", "pbs_x", "", 1, true, true, true),
	}
	rows := assessHeadroom(certs, "m", cat, map[string]string{"pbs_triage": "1.7", "pbs_remed": "1.6", "pbs_x": "2.0"}, nil)
	by := map[string]headroomRow{}
	for _, r := range rows {
		by[r.CertID] = r
	}
	if r := by["f-idle::hop:pbs_remed"]; r.FaultID != "f-idle" || r.Category != "database" || r.Severity != "high" || r.Series != "pbs_remed" {
		t.Errorf("a hop cert takes its fault's catalog entry: %+v", r)
	}
	if !by["f-idle::hop:pbs_remed"].Stale || by["f-idle::hop:pbs_remed"].ActiveVersion != "1.6" {
		t.Errorf("a cert earned on 1.5 with 1.6 active is stale: %+v", by["f-idle::hop:pbs_remed"])
	}
	if by["f-idle"].Stale {
		t.Error("a cert on the active version is not stale")
	}
	if !by["not-in-catalog"].Stale {
		t.Error("a cert with no recorded version cannot be said to describe the active one")
	}
}

func TestRollupBySeries(t *testing.T) {
	rows := assessHeadroom([]audit.FaultStabilityCert{
		hcert("a1", "pbs_a", "1", 1, true, true, true),
		hcert("a2", "pbs_a", "1", 0.4, false, true, true),
		hcert("b1", "pbs_b", "1", 1, true, false, true),
	}, "m", nil, nil, nil)
	roll := rollupBySeries(rows)
	if len(roll) != 2 || roll[0].Series != "pbs_a" || roll[0].Worst.CertID != "a2" || roll[0].Certs != 2 || roll[1].Series != "pbs_b" {
		t.Errorf("rollup = %+v: a series is as weak as its weakest cert", roll)
	}
}

func TestFormatHeadroom(t *testing.T) {
	cat := &Catalog{Failures: []Failure{{ID: "weak", Category: "database", Severity: "high"}, {ID: "fine"}, {ID: "never-run"}}}
	weak := hcert("weak", "pbs_a", "1.5", 0.6, false, true, true)
	rows := assessHeadroom([]audit.FaultStabilityCert{weak, hcert("fine", "pbs_b", "1.0", 1, true, true, true)}, "m", cat,
		map[string]string{"pbs_a": "1.6", "pbs_b": "1.0"}, func(id, _ string) *audit.CertCost {
			if id == "weak" {
				return &audit.CertCost{AvgSteps: 6.5, AvgWorkSecs: 70}
			}
			return nil
		})

	out := formatHeadroom(rows, "m", headroomOptions{Limit: 15}, faultsWithoutCert(cat, []audit.FaultStabilityCert{weak, hcert("fine", "pbs_b", "1.0", 1, true, true, true)}, "m"))
	for _, want := range []string{
		"model m", " 1. weak †", "UNSTABLE", "pass 60%", "6.5 steps, 1m10s", "(database, high)", "series pbs_a:",
		"2 cert(s) for this model: 1 unstable, 0 dirty, 0 attribution, 0 pass<100%, 1 clean.",
		"1 catalog fault(s) have no cert for this model", "† the cert was earned on a version other than",
		"a candidate, not a verdict",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "fine") {
		t.Errorf("clean certs are hidden unless --all:\n%s", out)
	}
	all := formatHeadroom(rows, "m", headroomOptions{Limit: 15, All: true}, 0)
	if !strings.Contains(all, "fine") || strings.Contains(all, "no cert for this model") {
		t.Errorf("--all lists the clean ones, and the missing-cert line is left out when none:\n%s", all)
	}
	one := formatHeadroom(rows, "m", headroomOptions{Limit: 1, All: true}, 0)
	if strings.Contains(one, "fine") {
		t.Errorf("--limit 1 shows one row:\n%s", one)
	}
	none := formatHeadroom(assessHeadroom(nil, "m", nil, nil, nil), "m", headroomOptions{}, 0)
	if !strings.Contains(none, "(none)") {
		t.Errorf("no certs says none:\n%s", none)
	}
}

func headroomGateway(t *testing.T) *compareGateway {
	t.Helper()
	g := newCompareGateway(t)
	g.active = []playbookRef{
		{PlaybookID: "pb_t", SeriesID: "pbs_connection_triage", Version: "1.7", IsActive: true},
		{PlaybookID: "pb_v", SeriesID: "pbs_vacuum_triage", Version: "1.0", IsActive: true},
	}
	lock := hcert("db-tx-lock-chain-blocker", "pbs_lock_chain_triage", "1.0", 0.4, false, false, false)
	lock.PrimaryAttribution = attributionUnknown
	g.certs = []audit.FaultStabilityCert{
		lock,
		hcert("db-idle-in-transaction", "pbs_connection_triage", "1.7", 1, true, true, true),
		hcert("db-vacuum-needed", "pbs_vacuum_triage", "0.9", 0.8, true, true, true), // earned on the version before
	}
	g.costs["db-idle-in-transaction"] = []*audit.CertCost{{PlaybookVersion: "1.7", Runs: 5, AvgSteps: 4.8, AvgWorkSecs: 50}}
	return g
}

func runHeadroom(t *testing.T, g *compareGateway, mutate func(*certHeadroomCommand)) string {
	t.Helper()
	c := &certHeadroomCommand{Opts: headroomOptions{Limit: 15}, Cfg: g.cfg()}
	if mutate != nil {
		mutate(c)
	}
	var out bytes.Buffer
	if err := runCertHeadroom(&out, c); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// Through the gateway: the certs of the model are ranked, joined to the real catalog for
// category and severity, with the cost of the cert's version and the stale mark.
func TestRunCertHeadroom_ThroughTheGateway(t *testing.T) {
	g := headroomGateway(t)
	out := runHeadroom(t, g, func(c *certHeadroomCommand) { c.Opts.All = true })
	if strings.Index(out, "db-tx-lock-chain-blocker") > strings.Index(out, "db-vacuum-needed") ||
		strings.Index(out, "db-vacuum-needed") > strings.Index(out, "db-idle-in-transaction") {
		t.Errorf("order is unstable, then pass<100%%, then clean:\n%s", out)
	}
	for _, want := range []string{
		"UNSTABLE", "DIRTY", "attribution UNKNOWN", "(database, high)", // joined from the catalog
		"db-vacuum-needed †", // earned on 0.9, 1.0 is active
		"4.8 steps, 50s",     // the cost of the cert's own version
		"catalog fault(s) have no cert for this model",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestRunCertHeadroom_CategoriesAndBySeries(t *testing.T) {
	g := headroomGateway(t)
	if out := runHeadroom(t, g, func(c *certHeadroomCommand) { c.Cfg.Categories = []string{"kubernetes"} }); strings.Contains(out, "db-tx-lock-chain-blocker") {
		t.Errorf("--categories kubernetes leaves out the database faults:\n%s", out)
	}
	if out := runHeadroom(t, g, func(c *certHeadroomCommand) { c.Cfg.Categories = []string{"database"} }); !strings.Contains(out, "db-tx-lock-chain-blocker") {
		t.Errorf("--categories database keeps them:\n%s", out)
	}
	g.certs = append(g.certs, hcert("db-lock-contention", "pbs_lock_chain_triage", "1.0", 1, true, true, true))
	out := runHeadroom(t, g, func(c *certHeadroomCommand) { c.Opts.BySeries = true })
	if !strings.Contains(out, "2 certs on this series: db-tx-lock-chain-blocker, db-lock-contention") {
		t.Errorf("--by-series says which certs a series has:\n%s", out)
	}
}

// A cert is stale for headroom exactly when `vault uncertified` calls the series STALE: the
// two commands must not disagree about which version a cert covers.
func TestCertHeadroom_StaleAgreesWithUncertified(t *testing.T) {
	g := headroomGateway(t)
	active := map[string]string{}
	for _, p := range g.active {
		active[p.SeriesID] = p.Version
	}
	rows := assessHeadroom(g.certs, "m", nil, active, nil)
	statuses := assessSeriesCerts(g.active, g.certs, nil, "m")
	status := map[string]string{}
	for _, s := range statuses {
		status[s.SeriesID] = s.Status
	}
	for _, r := range rows {
		if _, ok := active[r.Series]; !ok {
			continue
		}
		if r.Stale != (status[r.Series] == certStale) {
			t.Errorf("%s: headroom stale=%v but vault uncertified says %s", r.CertID, r.Stale, status[r.Series])
		}
	}
}

// The ranking comes from the certs; the rest is a courtesy. When the cost route fails the
// certs are still ranked, without a cost; when the active playbooks cannot be read nothing is
// marked stale (it cannot be known); when the catalog cannot be read the rows lose category
// and severity and the output says so. None of them stops the list.
func TestRunCertHeadroom_DegradesWithoutTheExtras(t *testing.T) {
	g := headroomGateway(t)
	g.costDown = true
	out := runHeadroom(t, g, func(c *certHeadroomCommand) { c.Opts.All = true })
	if !strings.Contains(out, "db-idle-in-transaction") || strings.Contains(out, " steps,") {
		t.Errorf("with the cost route down the certs are ranked with no cost:\n%s", out)
	}

	g = headroomGateway(t)
	g.activeDown = true
	out = runHeadroom(t, g, nil)
	if strings.Contains(out, "†") || !strings.Contains(out, "db-vacuum-needed") {
		t.Errorf("without the active playbooks nothing can be called stale:\n%s", out)
	}

	g = headroomGateway(t)
	out = runHeadroom(t, g, func(c *certHeadroomCommand) { c.Cfg.CatalogPath = "/no/such/failures.yaml" })
	if !strings.Contains(out, "the fault catalog could not be read") || !strings.Contains(out, "db-tx-lock-chain-blocker") ||
		strings.Contains(out, "(database, high)") {
		t.Errorf("without the catalog the rows lose category and severity, and the output says so:\n%s", out)
	}
}

// With no gateway the command fails with a message, not an empty list that reads as "all clear".
func TestRunCertHeadroom_UnreachableGatewayIsAnError(t *testing.T) {
	g := headroomGateway(t)
	cfg := g.cfg()
	g.srv.Close()
	var out bytes.Buffer
	err := runCertHeadroom(&out, &certHeadroomCommand{Opts: headroomOptions{Limit: 15}, Cfg: cfg})
	if err == nil || !strings.Contains(err.Error(), "reading the certs") {
		t.Errorf("err = %v, want a read failure", err)
	}
	if out.Len() != 0 {
		t.Errorf("nothing is printed when the certs cannot be read: %q", out.String())
	}
}

// --limit 0 means all of them, and a limit smaller than the list cuts it.
func TestFormatHeadroom_LimitZeroShowsAll(t *testing.T) {
	var certs []audit.FaultStabilityCert
	for _, id := range []string{"a", "b", "c", "d"} {
		certs = append(certs, hcert(id, "pbs_"+id, "1", 0.4, false, true, true))
	}
	rows := assessHeadroom(certs, "m", nil, nil, nil)
	all := formatHeadroom(rows, "m", headroomOptions{Limit: 0}, 0)
	two := formatHeadroom(rows, "m", headroomOptions{Limit: 2}, 0)
	const rowMark = " run(s)  pass " // once per ranked row
	if strings.Count(all, rowMark) != 4 || strings.Count(two, rowMark) != 2 {
		t.Errorf("limit 0 shows %d rows and limit 2 shows %d, want 4 and 2:\n%s\n%s", strings.Count(all, rowMark), strings.Count(two, rowMark), all, two)
	}
}

func TestParseCertHeadroomArgs(t *testing.T) {
	t.Setenv("HELPDESK_MODEL_NAME", "m")
	t.Setenv("FAULTTEST_GATEWAY_URL", "http://gw")
	c, err := parseCertHeadroomArgs([]string{"--limit", "5", "--all", "--by-series"})
	if err != nil || c.Opts.Limit != 5 || !c.Opts.All || !c.Opts.BySeries {
		t.Errorf("flags = %+v %v", c, err)
	}
	if c, err := parseCertHeadroomArgs(nil); err != nil || c.Opts.Limit != 15 {
		t.Errorf("default limit = %+v %v", c, err)
	}
	if _, err := parseCertHeadroomArgs([]string{"pbs_x"}); err == nil || !strings.Contains(err.Error(), "Usage: faulttest vault cert-headroom") {
		t.Errorf("a stray argument = %v", err)
	}
	if _, err := parseCertHeadroomArgs([]string{"--limit", "-1"}); err == nil {
		t.Error("a negative limit is refused")
	}
	t.Setenv("HELPDESK_MODEL_NAME", "")
	if _, err := parseCertHeadroomArgs(nil); err == nil || !strings.Contains(err.Error(), "model is unknown") {
		t.Errorf("no model = %v", err)
	}
}
