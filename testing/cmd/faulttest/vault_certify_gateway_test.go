package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// costGateway serves what a certification reads back: the cost history and the cert
// history of a fault, the active versions and every cert on record.
type costGateway struct {
	srv     *httptest.Server
	mu      sync.Mutex
	costs   map[string][]*audit.CertCost          // fault id -> newest first
	history map[string][]audit.FaultStabilityCert // fault id -> newest first
	certs   []audit.FaultStabilityCert
	active  []playbookRef
	paths   []string
}

func newCostGateway(t *testing.T) *costGateway {
	t.Helper()
	g := &costGateway{costs: map[string][]*audit.CertCost{}, history: map[string][]audit.FaultStabilityCert{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{faultID}/cost", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.paths = append(g.paths, r.URL.RequestURI())
		json.NewEncoder(w).Encode(map[string]any{"costs": g.costs[r.PathValue("faultID")]}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{faultID}/history", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"history": g.history[r.PathValue("faultID")]}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"certs": g.certs}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/playbooks", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"playbooks": g.active}) //nolint:errcheck
	})
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func (g *costGateway) cfg() *HarnessConfig {
	c := &HarnessConfig{}
	c.GatewayURL, c.DiagnosisModel = g.srv.URL, "m"
	return c
}

// After a batch, the result is read back per fault and printed against the version before:
// the cost of each, the cert verdicts and the rollback command when it got worse.
func TestPrintCertification_ComparesWithTheVersionBefore(t *testing.T) {
	g := newCostGateway(t)
	faults := testCatalog().Failures[:1] // f-idle: diagnosed by pbs_triage, remediated by pbs_remed
	id := certFaultID(faults[0], "pbs_remed")
	g.costs[id] = []*audit.CertCost{
		{PlaybookVersion: "1.6", Runs: 5, NRuns: 5, AvgSteps: 8, AvgWorkSecs: 50},
		{PlaybookVersion: "1.5", Runs: 5, NRuns: 5, AvgSteps: 5, AvgWorkSecs: 50},
	}
	g.history[id] = []audit.FaultStabilityCert{
		{FaultID: id, PlaybookVersion: "1.6", PassRate: 1, IsStable: true, IsClean: true, AttributionConsistent: true},
		{FaultID: id, PlaybookVersion: "1.5", PassRate: 1, IsStable: true, IsClean: true, AttributionConsistent: true},
	}
	var out bytes.Buffer
	printCertification(&out, g.cfg(), "pbs_remed", "1.6", faults)
	for _, want := range []string{
		"Certification of pbs_remed 1.6 (model m)", "f-idle::hop:pbs_remed", "STABLE, CLEAN", "gate trust EARNED",
		"against 1.5", "steps", "5.0 → 8.0", "worse", "vault playbook rollback pbs_remed --to 1.5",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	// The cost is asked for under the cert's own ID, with the model.
	if len(g.paths) != 1 || !strings.Contains(g.paths[0], "f-idle::hop:pbs_remed/cost") || !strings.Contains(g.paths[0], "diagnosis_model=m") {
		t.Errorf("cost request = %v", g.paths)
	}
}

func TestPrintCertification_NoCostAndNoGateway(t *testing.T) {
	g := newCostGateway(t)
	faults := testCatalog().Failures[:1]
	var out bytes.Buffer
	printCertification(&out, g.cfg(), "pbs_triage", "1.7", faults)
	if !strings.Contains(out.String(), "No cost was recorded for this batch") {
		t.Errorf("a batch with no cost says so:\n%s", out.String())
	}

	down := newCostGateway(t)
	cfg := down.cfg()
	down.srv.Close()
	out.Reset()
	printCertification(&out, cfg, "pbs_triage", "1.7", faults)
	if !strings.Contains(out.String(), "could not read what the batch cost") {
		t.Errorf("an unreachable gateway is reported, not swallowed:\n%s", out.String())
	}
}

// baselineCertified is true only when EVERY fault of the series has a batch on record for the
// version: one missing is enough to certify the version before replacing it.
func TestBaselineCertified(t *testing.T) {
	g := newCostGateway(t)
	cfg := g.cfg()
	cfg.FailureIDs = []string{"db-idle-in-transaction"}
	remedID := "db-idle-in-transaction::hop:pbs_connection_remediate"

	if ok, err := baselineCertified(cfg, "pbs_connection_remediate", "1.5"); err != nil || ok {
		t.Errorf("no batch on record = %v %v, want false", ok, err)
	}
	g.costs[remedID] = []*audit.CertCost{{PlaybookVersion: "1.5", Runs: 5, RecordedAt: time.Now()}}
	if ok, err := baselineCertified(cfg, "pbs_connection_remediate", "1.5"); err != nil || !ok {
		t.Errorf("a batch of the version on record = %v %v, want true", ok, err)
	}
	if ok, _ := baselineCertified(cfg, "pbs_connection_remediate", "1.6"); ok {
		t.Error("a batch of another version does not certify this one")
	}
	if _, err := baselineCertified(cfg, "pbs_no_fault_names_this", "1.0"); err == nil {
		t.Error("a series no fault names is an error")
	}
}

func TestCertifyBaseline_SaysWhatItDid(t *testing.T) {
	g := newCostGateway(t)
	g.active = []playbookRef{{PlaybookID: "pb_5", SeriesID: "pbs_connection_remediate", Version: "1.5", Name: "N"}}
	cfg := g.cfg()
	cfg.FailureIDs = []string{"db-idle-in-transaction"}
	g.costs["db-idle-in-transaction::hop:pbs_connection_remediate"] = []*audit.CertCost{{PlaybookVersion: "1.5", Runs: 5}}
	var out bytes.Buffer
	if err := certifyBaseline(&out, cfg, "pbs_connection_remediate", 5, false, certifyOptions{}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "already has a certification to compare with") {
		t.Errorf("a version that has a batch is not run again:\n%s", out.String())
	}
}

// The listing reads the active playbooks and the certs from the gateway and prints the
// series that need attention first.
func TestPrintUncertified(t *testing.T) {
	g := newCostGateway(t)
	g.active = []playbookRef{
		{SeriesID: "pbs_connection_remediate", Version: "1.6"},
		{SeriesID: "pbs_connection_triage", Version: "1.7"},
	}
	g.certs = []audit.FaultStabilityCert{
		{FaultID: "db-idle-in-transaction", PlaybookSeriesID: "pbs_connection_triage", DiagnosisModel: "m", PlaybookVersion: "1.7",
			IsStable: true, IsClean: true, AttributionConsistent: true},
	}
	var out bytes.Buffer
	if err := printUncertified(&out, g.cfg(), false); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Index(s, "pbs_connection_remediate") > strings.Index(s, "pbs_connection_triage") {
		t.Errorf("the uncertified series comes before the trusted one:\n%s", s)
	}
	for _, want := range []string{"UNCERTIFIED", "TRUSTED", "db-idle-in-transaction", "1 of 2 active series are trusted"} {
		if !strings.Contains(s, want) {
			t.Errorf("output lacks %q:\n%s", want, s)
		}
	}

	down := newCostGateway(t)
	cfg := down.cfg()
	down.srv.Close()
	if err := printUncertified(&out, cfg, false); err == nil {
		t.Error("an unreachable gateway is an error")
	}
}

// --certify checks the target before anything is switched: an activation that the
// certification then refuses would leave the new version live with no way to certify it.
func TestPreflightCertify(t *testing.T) {
	path := infraWithEnvironments(t)
	ok := func() *HarnessConfig {
		c := &HarnessConfig{}
		c.DiagnosisModel, c.InfraConfigPath, c.ConnStr, c.AgentConnStr = "m", path, "stage", "stage"
		return c
	}
	if err := preflightCertify(ok(), false); err != nil {
		t.Errorf("a staging target: %v", err)
	}
	noModel := ok()
	noModel.DiagnosisModel = ""
	if err := preflightCertify(noModel, false); err == nil || !strings.Contains(err.Error(), "diagnosis model") {
		t.Errorf("no model = %v", err)
	}
	prod := ok()
	prod.ConnStr = "orders"
	err := preflightCertify(prod, false)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "production environment") {
		t.Errorf("a prod target must say nothing was changed: %v", err)
	}
	if err := preflightCertify(prod, true); err != nil {
		t.Errorf("--allow-prod-environment: %v", err)
	}
}

// A version that is already the active one is not held back for a missing verdict: it is
// not being promoted, and the refusal would only block a harmless repeat.
func TestDoActivate_AlreadyActiveIsNotRefusedForNoVerdict(t *testing.T) {
	gw := newFakeActivationGateway(t, playbookRef{PlaybookID: "pb_live", SeriesID: "pbs_s", Version: "1.5", Name: "N", IsActive: true})
	var out bytes.Buffer
	if err := doActivate(&out, activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_live"}); err != nil {
		t.Errorf("activating the active version: %v", err)
	}
}
