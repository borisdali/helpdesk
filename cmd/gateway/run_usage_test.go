package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2aclient"

	"helpdesk/internal/audit"
)

// usageData is the data of a run_usage part as an agent sends it.
func usageData(vendor, model, build string, calls, in, out int64, reported bool) map[string]any {
	return map[string]any{"model_vendor": vendor, "model_name": model, "agent_build": build,
		"llm_calls": calls, "input_tokens": in, "output_tokens": out, "usage_reported": reported}
}

// mockA2AServerWithUsage is a minimal A2A agent whose answer carries the given run_usage parts, as agentutil/serve's does.
func mockA2AServerWithUsage(t *testing.T, agentName, responseText string, usages ...map[string]any) (*httptest.Server, *a2a.AgentCard) {
	t.Helper()
	var parts []map[string]any
	for _, u := range usages {
		parts = append(parts, map[string]any{"kind": "data", "data": u, "metadata": map[string]any{"helpdesk_type": "run_usage"}})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		json.NewDecoder(r.Body).Decode(&req) //nolint:errcheck
		result := map[string]any{
			"kind": "task", "id": "task-usage-1",
			"status": map[string]any{"state": "completed", "message": map[string]any{
				"role": "agent", "parts": []map[string]any{{"kind": "text", "text": responseText}}}},
		}
		if len(parts) > 0 {
			result["artifacts"] = []map[string]any{{"artifactId": "artifact-1", "parts": parts}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result}) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv, &a2a.AgentCard{Name: agentName, URL: srv.URL, PreferredTransport: a2a.TransportProtocolJSONRPC}
}

// usageAuditd is a fake audit service that serves one playbook, records the run, and keeps what is reported as usage.
type usageAuditd struct {
	mu      sync.Mutex
	usages  []audit.RunUsage
	paths   []string
	auth    []string
	status  int // non-zero: the usage route answers with this
	runID   string
	pbBytes []byte
}

func newUsageAuditd(t *testing.T, pb *audit.Playbook, runID string) (*usageAuditd, *httptest.Server) {
	t.Helper()
	a := &usageAuditd{runID: runID}
	a.pbBytes, _ = json.Marshal(pb)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/usage"):
			var u audit.RunUsage
			json.NewDecoder(r.Body).Decode(&u) //nolint:errcheck
			a.mu.Lock()
			a.usages, a.paths, a.auth = append(a.usages, u), append(a.paths, r.URL.Path), append(a.auth, r.Header.Get("Authorization"))
			status := a.status
			a.mu.Unlock()
			if status != 0 {
				http.Error(w, "no", status)
				return
			}
			json.NewEncoder(w).Encode(u) //nolint:errcheck
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/fleet/playbooks"):
			w.Write(a.pbBytes) //nolint:errcheck
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/runs"):
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]string{"run_id": a.runID}) //nolint:errcheck
		case r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/v1/incidents"):
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(audit.Incident{IncidentID: "inc_usage"}) //nolint:errcheck
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/incidents/by-run/"):
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPatch:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Write([]byte("[]")) //nolint:errcheck
		}
	}))
	t.Cleanup(srv.Close)
	return a, srv
}

func (a *usageAuditd) reports() []audit.RunUsage {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]audit.RunUsage(nil), a.usages...)
}

// waitFor polls until n reports have arrived or the time is up: the gateway records the usage from a goroutine.
func (a *usageAuditd) waitFor(n int, d time.Duration) []audit.RunUsage {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if got := a.reports(); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	return a.reports()
}

func usageGateway(t *testing.T, agentName, text string, usages ...map[string]any) (*Gateway, *usageAuditd) {
	t.Helper()
	pb := &audit.Playbook{PlaybookID: "pb_usage01", SeriesID: "pbs_usage_triage", Name: "Usage Test Triage", PlaybookType: "triage",
		ExecutionMode: "agent", AgentName: agentName, IsActive: true}
	aud, srv := newUsageAuditd(t, pb, "plr_usage_test01")
	_, card := mockA2AServerWithUsage(t, agentName, text, usages...)
	client, err := a2aclient.NewFromCard(context.Background(), card)
	if err != nil {
		t.Fatal(err)
	}
	gw := makePlaybookRunGateway(srv.URL, nil)
	gw.clients = map[string]*a2aclient.Client{agentName: client}
	gw.auditAPIKey = "svc-key"
	return gw, aud
}

const usageRunBody = `{"connection_string":"postgres://localhost/test","context":"routine check"}`

// What an agent says its hop used is recorded against the hop's run: its model, its build and its tokens.
func TestHandlePlaybookRun_AnAgentsUsageIsRecordedAgainstTheHopsRun(t *testing.T) {
	gw, aud := usageGateway(t, "usage_agent", "FINDINGS: all checks passed.\nESCALATE_TO: none\n",
		usageData("anthropic", "claude-haiku-4-5", "v0.37.0-abc1234", 3, 1200, 340, true))
	rec := postPlaybookRun(t, gw, "pb_usage01", usageRunBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	got := aud.waitFor(1, 3*time.Second)
	if len(got) != 1 {
		t.Fatalf("%d usage reports reached the audit service, want 1", len(got))
	}
	u := got[0]
	if u.ModelVendor != "anthropic" || u.ModelName != "claude-haiku-4-5" || u.AgentBuild != "v0.37.0-abc1234" ||
		u.LLMCalls != 3 || u.InputTokens != 1200 || u.OutputTokens != 340 || !u.UsageReported {
		t.Errorf("recorded %+v", u)
	}
	if aud.paths[0] != "/v1/fleet/playbook-runs/plr_usage_test01/usage" {
		t.Errorf("recorded against %s, want the hop's own run", aud.paths[0])
	}
	if aud.auth[0] != "Bearer svc-key" {
		t.Errorf("the report was sent with %q, want the gateway's own key", aud.auth[0])
	}
}

// An agent that says nothing about its usage (an older one) leaves the run with none on record: unknown, never a report of zero.
func TestHandlePlaybookRun_AnAgentThatReportsNoUsageRecordsNone(t *testing.T) {
	gw, aud := usageGateway(t, "old_agent", "FINDINGS: ok.\nESCALATE_TO: none\n")
	if rec := postPlaybookRun(t, gw, "pb_usage01", usageRunBody); rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if got := aud.waitFor(1, 400*time.Millisecond); len(got) != 0 {
		t.Errorf("a report was recorded for an agent that sent none: %+v", got)
	}
}

// A usage the audit service refuses does not fail the run: it is logged, and the run stands.
func TestHandlePlaybookRun_ARefusedUsageDoesNotFailTheRun(t *testing.T) {
	gw, aud := usageGateway(t, "usage_agent", "FINDINGS: ok.\nESCALATE_TO: none\n", usageData("anthropic", "m", "b", 1, 1, 1, true))
	aud.status = http.StatusNotFound
	if rec := postPlaybookRun(t, gw, "pb_usage01", usageRunBody); rec.Code != http.StatusOK {
		t.Fatalf("got %d, want 200: a usage that could not be recorded must not fail the run: %s", rec.Code, rec.Body.String())
	}
	if got := aud.waitFor(1, 3*time.Second); len(got) != 1 {
		t.Errorf("the report was not even tried: %d", len(got))
	}
}

func TestExtractResponse_ReadsTheRunUsagePart(t *testing.T) {
	task := func(parts ...a2a.Part) *a2a.Task {
		return &a2a.Task{ID: "t", Artifacts: []*a2a.Artifact{{ID: "a", Parts: parts}}}
	}
	dp := func(kind string, data map[string]any) a2a.DataPart {
		return a2a.DataPart{Data: data, Metadata: map[string]any{"helpdesk_type": kind}}
	}

	// One report, next to the tool-call summary it travels with.
	resp := extractResponse(task(
		dp("run_usage", usageData("anthropic", "claude-haiku-4-5", "v1", 2, 500, 90, true)),
		dp("tool_call_summary", map[string]any{"tool_calls": []any{"get_database_stats"}})))
	if resp.RunUsage == nil || resp.RunUsage.ModelName != "claude-haiku-4-5" || resp.RunUsage.LLMCalls != 2 || resp.RunUsage.InputTokens != 500 {
		t.Fatalf("run usage = %+v", resp.RunUsage)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0] != "get_database_stats" {
		t.Errorf("reading the usage lost the tool calls: %v", resp.ToolCalls)
	}
	// It is in the JSON the gateway writes, where runAgentPlaybook reads it back.
	raw, _ := json.Marshal(resp)
	if u := usageFromBody(raw); u == nil || u.OutputTokens != 90 {
		t.Errorf("usage read back from %s: %+v", raw, u)
	}

	// Two reports in one response add up; the model is the first one's.
	resp = extractResponse(task(
		dp("run_usage", usageData("anthropic", "claude-haiku-4-5", "v1", 2, 500, 90, true)),
		dp("run_usage", usageData("anthropic", "claude-sonnet-5-5", "v2", 1, 100, 10, false))))
	u := resp.RunUsage
	if u == nil || u.LLMCalls != 3 || u.InputTokens != 600 || u.OutputTokens != 100 || !u.UsageReported || u.ModelName != "claude-haiku-4-5" || u.AgentBuild != "v1" {
		t.Errorf("two reports: %+v", u)
	}

	// None, or one that cannot be read, is nothing; and a refused count is not taken.
	if got := extractResponse(task(dp("tool_call_summary", map[string]any{"tool_calls": []any{"x"}}))).RunUsage; got != nil {
		t.Errorf("a response with no usage part has usage %+v", got)
	}
	if got := extractResponse(task(dp("run_usage", map[string]any{"llm_calls": -3}))).RunUsage; got != nil {
		t.Errorf("a negative count was taken: %+v", got)
	}
	if got := extractResponse(task(dp("run_usage", nil))).RunUsage; got != nil {
		t.Errorf("an empty part was taken: %+v", got)
	}
	if u := usageFromBody([]byte(`{"text":"x"}`)); u != nil {
		t.Errorf("a body with no usage has %+v", u)
	}
	if u := usageFromBody([]byte(`not json`)); u != nil {
		t.Errorf("an unreadable body has %+v", u)
	}
}

func TestRecordRunUsage_NeedsAnAuditServiceAndARun(t *testing.T) {
	gw := &Gateway{}
	gw.recordRunUsage(context.Background(), "plr_x", audit.RunUsage{LLMCalls: 1}) // no audit service: nothing, and no panic

	aud, srv := newUsageAuditd(t, &audit.Playbook{PlaybookID: "pb"}, "plr_x")
	gw = &Gateway{auditURL: srv.URL}
	gw.recordRunUsage(context.Background(), "", audit.RunUsage{LLMCalls: 1}) // no run: nothing sent
	if got := aud.reports(); len(got) != 0 {
		t.Errorf("a report with no run was sent: %+v", got)
	}
	gw.recordRunUsage(context.Background(), "plr_x", audit.RunUsage{LLMCalls: 1})
	if got := aud.reports(); len(got) != 1 {
		t.Errorf("%d reports, want 1", len(got))
	}
	down := &Gateway{auditURL: "http://127.0.0.1:1"}
	down.recordRunUsage(context.Background(), "plr_x", audit.RunUsage{LLMCalls: 1}) // unreachable: logged, not fatal
}

// The usage of a run can be read back through the gateway, which proxies the audit service.
func TestGetRunUsage_IsProxiedToTheAuditService(t *testing.T) {
	var gotPath string
	aud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		json.NewEncoder(w).Encode(audit.RunUsage{RunID: "plr_q", ModelName: "m", LLMCalls: 2, InputTokens: 9}) //nolint:errcheck
	}))
	defer aud.Close()
	gw := &Gateway{auditURL: aud.URL}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/fleet/playbook-runs/plr_q/usage", nil))
	if rec.Code != http.StatusOK || gotPath != "/v1/fleet/playbook-runs/plr_q/usage" || !strings.Contains(rec.Body.String(), `"input_tokens":9`) {
		t.Errorf("%d %s, audit service asked for %q", rec.Code, rec.Body.String(), gotPath)
	}
}
