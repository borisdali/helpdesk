package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func costServer(t *testing.T, withCost bool) (*faultStabilityServer, *audit.PlaybookRunStore, *audit.PlaybookRunStepStore) {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	fs, err := audit.NewFaultStabilityStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	runs, err := audit.NewPlaybookRunStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := audit.NewPlaybookRunStepStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	srv := &faultStabilityServer{store: fs}
	if withCost {
		costs, err := audit.NewCertCostStore(store.DB(), false)
		if err != nil {
			t.Fatal(err)
		}
		srv.runs, srv.costs = runs, costs
	}
	return srv, runs, steps
}

func upsertCostCert(t *testing.T, srv *faultStabilityServer, cert audit.FaultStabilityCert) {
	t.Helper()
	body, _ := json.Marshal(cert)
	w := httptest.NewRecorder()
	srv.handleUpsert(w, httptest.NewRequest(http.MethodPost, "/x", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("upsert = %d: %s", w.Code, w.Body.String())
	}
}

func costHistory(t *testing.T, srv *faultStabilityServer, fault string) []audit.CertCost {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/x?diagnosis_model=m", nil)
	req.SetPathValue("faultID", fault)
	w := httptest.NewRecorder()
	srv.handleCost(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("cost = %d: %s", w.Code, w.Body.String())
	}
	var out struct {
		Costs []audit.CertCost `json:"costs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Costs
}

// An upserted cert is followed by what its batch cost, measured on the runs of the cert's
// playbook version, and the cost is readable per fault and model.
func TestUpsert_RecordsWhatTheBatchCost(t *testing.T) {
	ctx := context.Background()
	srv, runs, steps := costServer(t, true)
	base := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	for i, n := range []int{4, 6} {
		id := "r" + string(rune('a'+i))
		started := base.Add(time.Duration(i) * time.Minute)
		if err := runs.Record(ctx, &audit.PlaybookRun{RunID: id, PlaybookID: "pb_v16", SeriesID: "pbs_x", Outcome: "resolved",
			StartedAt: started, CompletedAt: started.Add(time.Duration(40+20*i) * time.Second)}); err != nil {
			t.Fatal(err)
		}
		for s := 0; s < n; s++ {
			if err := steps.CreateStep(ctx, &audit.PlaybookRunStep{RunID: id, StepIndex: s + 1, Agent: "a", Tool: "t"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	upsertCostCert(t, srv, audit.FaultStabilityCert{FaultID: "f1", DiagnosisModel: "m", PlaybookSeriesID: "pbs_x", NRuns: 2,
		IsStable: true, IsClean: true, PlaybookID: "pb_v16", PlaybookVersion: "1.6", TestedAt: base})

	got := costHistory(t, srv, "f1")
	if len(got) != 1 {
		t.Fatalf("costs = %d, want 1", len(got))
	}
	c := got[0]
	if c.PlaybookVersion != "1.6" || c.SeriesID != "pbs_x" || c.NRuns != 2 || c.Runs != 2 || c.AvgSteps != 5 || c.AvgWorkSecs != 50 {
		t.Errorf("cost = %+v, want 1.6 on pbs_x, 2 runs, 5 steps, 50s", c)
	}
}

// A cert with no playbook ID (an older client), or a server without the cost store, is
// stored exactly as before and records no cost.
func TestUpsert_NoCostWithoutAVersionOrAStore(t *testing.T) {
	ctx := context.Background()
	srv, runs, _ := costServer(t, true)
	if err := runs.Record(ctx, &audit.PlaybookRun{RunID: "r", PlaybookID: "pb_v", SeriesID: "s", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	upsertCostCert(t, srv, audit.FaultStabilityCert{FaultID: "f", DiagnosisModel: "m", NRuns: 1, TestedAt: time.Now()})
	if got := costHistory(t, srv, "f"); len(got) != 0 {
		t.Errorf("a cert with no playbook id recorded a cost: %+v", got)
	}

	plain, _, _ := costServer(t, false)
	upsertCostCert(t, plain, audit.FaultStabilityCert{FaultID: "f", DiagnosisModel: "m", NRuns: 1, PlaybookID: "pb_v", TestedAt: time.Now()})
	if got := costHistory(t, plain, "f"); len(got) != 0 {
		t.Errorf("a server without the cost store recorded one: %+v", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.SetPathValue("faultID", "f")
	w := httptest.NewRecorder()
	srv.handleCost(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("no diagnosis_model = %d, want 400", w.Code)
	}
}
