package main

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"helpdesk/internal/audit"
)

func newUsageServer(t *testing.T) (*playbookRunServer, *audit.PlaybookRunStore) {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	runs, err := audit.NewPlaybookRunStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	us, err := audit.NewRunUsageStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	return &playbookRunServer{store: runs, usageStore: us}, runs
}

func seedRun(t *testing.T, runs *audit.PlaybookRunStore, id string) {
	t.Helper()
	if err := runs.Record(context.Background(), &audit.PlaybookRun{RunID: id, SeriesID: "pbs_x", PlaybookID: "pb_x"}); err != nil {
		t.Fatal(err)
	}
}

func usageBody(model string, calls, in, out int64) map[string]any {
	return map[string]any{"model_vendor": "anthropic", "model_name": model, "agent_build": "v0.37.0-abc1234",
		"llm_calls": calls, "input_tokens": in, "output_tokens": out, "usage_reported": true}
}

func TestRunUsageHandlers_AddsToTheRunsUsageAndReadsItBack(t *testing.T) {
	srv, runs := newUsageServer(t)
	seedRun(t, runs, "plr_u1")
	pv := map[string]string{"runID": "plr_u1"}

	rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/v1/fleet/playbook-runs/plr_u1/usage", usageBody("claude-haiku-4-5", 3, 1200, 340), pv)
	if rec.Code != http.StatusOK {
		t.Fatalf("add: %d %s", rec.Code, rec.Body.String())
	}
	rec = callPV(srv.handleAddRunUsage, http.MethodPost, "/v1/fleet/playbook-runs/plr_u1/usage", usageBody("claude-haiku-4-5", 2, 800, 60), pv)
	var got audit.RunUsage
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.RunID != "plr_u1" || got.LLMCalls != 5 || got.InputTokens != 2000 || got.OutputTokens != 400 || got.MixedModels {
		t.Errorf("two reports for one run: %+v", got)
	}

	rec = callPV(srv.handleGetRunUsage, http.MethodGet, "/v1/fleet/playbook-runs/plr_u1/usage", nil, pv)
	var read audit.RunUsage
	if rec.Code != http.StatusOK || json.NewDecoder(rec.Body).Decode(&read) != nil || read.ModelName != "claude-haiku-4-5" || read.AgentBuild != "v0.37.0-abc1234" || read.InputTokens != 2000 {
		t.Errorf("get: %d %+v", rec.Code, read)
	}
}

// The run in the path is the run; a body that names another is not believed.
func TestRunUsageHandlers_TheRunIsTheOneInThePath(t *testing.T) {
	srv, runs := newUsageServer(t)
	seedRun(t, runs, "plr_path")
	seedRun(t, runs, "plr_other")
	body := usageBody("m", 1, 10, 5)
	body["run_id"] = "plr_other"
	if rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/x", body, map[string]string{"runID": "plr_path"}); rec.Code != http.StatusOK {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if rec := callPV(srv.handleGetRunUsage, http.MethodGet, "/x", nil, map[string]string{"runID": "plr_other"}); rec.Code != http.StatusNotFound {
		t.Errorf("a body that named another run put usage on it: %d", rec.Code)
	}
}

func TestRunUsageHandlers_Refusals(t *testing.T) {
	srv, runs := newUsageServer(t)
	seedRun(t, runs, "plr_ok")
	pv := func(id string) map[string]string { return map[string]string{"runID": id} }

	// A run that is not on record cannot be given usage: a report cannot invent one.
	if rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/x", usageBody("m", 1, 1, 1), pv("plr_nope")); rec.Code != http.StatusNotFound {
		t.Errorf("an unknown run: %d, want 404", rec.Code)
	}
	if rec := callPV(srv.handleGetRunUsage, http.MethodGet, "/x", nil, pv("plr_nope")); rec.Code != http.StatusNotFound {
		t.Errorf("usage of an unknown run: %d, want 404", rec.Code)
	}
	// A run with nothing reported: 404, and not an empty record that would read as a free run.
	if rec := callPV(srv.handleGetRunUsage, http.MethodGet, "/x", nil, pv("plr_ok")); rec.Code != http.StatusNotFound {
		t.Errorf("a run nothing was reported for: %d, want 404", rec.Code)
	}
	for name, body := range map[string]any{
		"a negative count":   usageBody("m", -1, 1, 1),
		"negative tokens":    usageBody("m", 1, -5, 1),
		"a body not JSON":    "{",
		"a body of an array": "[1,2]",
	} {
		if rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/x", body, pv("plr_ok")); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, rec.Code)
		}
	}
	if rec := callPV(srv.handleGetRunUsage, http.MethodGet, "/x", nil, pv("plr_ok")); rec.Code != http.StatusNotFound {
		t.Errorf("a refused report left usage behind: %d", rec.Code)
	}
	// No store: unavailable, said so.
	none := &playbookRunServer{store: runs}
	if rec := callPV(none.handleAddRunUsage, http.MethodPost, "/x", usageBody("m", 1, 1, 1), pv("plr_ok")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no store: %d, want 503", rec.Code)
	}
	if rec := callPV(none.handleGetRunUsage, http.MethodGet, "/x", nil, pv("plr_ok")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no store, read: %d, want 503", rec.Code)
	}
	// What one request may weigh is bounded.
	huge := usageBody(strings.Repeat("m", 200<<10), 1, 1, 1)
	if rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/x", huge, pv("plr_ok")); rec.Code != http.StatusBadRequest {
		t.Errorf("a 200 KB model name: %d, want 400", rec.Code)
	}
}

// A second report naming another model is kept as mixed, and the reports of a run racing each other all count.
func TestRunUsageHandlers_MixedModelsAndRacingReports(t *testing.T) {
	srv, runs := newUsageServer(t)
	seedRun(t, runs, "plr_mix")
	seedRun(t, runs, "plr_race")
	add := func(id string, body map[string]any) audit.RunUsage {
		rec := callPV(srv.handleAddRunUsage, http.MethodPost, "/x", body, map[string]string{"runID": id})
		var u audit.RunUsage
		_ = json.NewDecoder(rec.Body).Decode(&u)
		return u
	}
	add("plr_mix", usageBody("claude-haiku-4-5", 1, 1, 1))
	if u := add("plr_mix", usageBody("claude-sonnet-5-5", 1, 1, 1)); !u.MixedModels || u.ModelName != "claude-haiku-4-5" {
		t.Errorf("a run that two models worked on: %+v", u)
	}

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			add("plr_race", usageBody("m", 1, 100, 10))
		}()
	}
	wg.Wait()
	rec := callPV(srv.handleGetRunUsage, http.MethodGet, "/x", nil, map[string]string{"runID": "plr_race"})
	var u audit.RunUsage
	_ = json.NewDecoder(rec.Body).Decode(&u)
	if u.LLMCalls != 16 || u.InputTokens != 1600 || u.OutputTokens != 160 {
		t.Errorf("16 racing reports: %+v, want 16, 1600, 160", u)
	}
}
