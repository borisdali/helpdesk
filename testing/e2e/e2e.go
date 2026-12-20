//go:build e2e

// Package e2e contains end-to-end tests that require the full stack including LLM calls.
//
// Run with: go test -tags e2e -timeout 300s -v ./testing/e2e/...
//
// Prerequisites:
//   - Docker running with full stack deployed
//   - docker compose -f deploy/docker-compose/docker-compose.yaml up -d
//   - HELPDESK_API_KEY environment variable set (or ANTHROPIC_API_KEY)
//   - For Kubernetes tests: kind cluster with test namespace
//
// Environment variables:
//   - E2E_GATEWAY_URL: Gateway REST API URL (default: http://localhost:8080)
//   - E2E_DB_AGENT_URL: Database agent A2A URL (default: http://localhost:1100)
//   - E2E_K8S_AGENT_URL: Kubernetes agent A2A URL (default: http://localhost:1102)
//   - E2E_SYSADMIN_AGENT_URL: Sysadmin agent A2A URL (default: http://localhost:1103)
//   - E2E_RESEARCH_AGENT_URL: Research agent A2A URL (default: http://localhost:1106)
//   - E2E_ORCHESTRATOR_URL: Orchestrator A2A URL (optional)
//   - E2E_CONN_STR: PostgreSQL connection string
//   - E2E_KUBE_CONTEXT: Kubernetes context (optional)
//   - E2E_CATEGORIES: Comma-separated failure categories to test (optional)
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Config holds E2E test configuration from environment.
type Config struct {
	GatewayURL       string
	DBAgentURL       string
	K8sAgentURL      string
	SysadminAgentURL string
	ResearchAgentURL string
	OrchestratorURL  string
	AuditdURL        string
	ConnStr          string
	KubeContext      string
	Categories       []string
	// GatewayUser is the X-User header value sent on every gateway request.
	// When HELPDESK_IDENTITY_PROVIDER=static, this must match a user defined in
	// users.yaml. Set via E2E_USER (default: alice@example.com, which exists in
	// users.example.yaml with dba+sre+operator roles covering all e2e endpoints).
	// When HELPDESK_IDENTITY_PROVIDER=none, the header is still sent but ignored.
	GatewayUser string
}

// LoadConfig reads configuration from environment variables.
func LoadConfig() *Config {
	cfg := &Config{
		GatewayURL:       getEnvDefault("E2E_GATEWAY_URL", "http://localhost:8080"),
		DBAgentURL:       getEnvDefault("E2E_DB_AGENT_URL", "http://localhost:1100"),
		K8sAgentURL:      getEnvDefault("E2E_K8S_AGENT_URL", "http://localhost:1102"),
		SysadminAgentURL: getEnvDefault("E2E_SYSADMIN_AGENT_URL", "http://localhost:1103"),
		ResearchAgentURL: getEnvDefault("E2E_RESEARCH_AGENT_URL", "http://localhost:1106"),
		OrchestratorURL:  os.Getenv("E2E_ORCHESTRATOR_URL"),
		AuditdURL:        getEnvDefault("E2E_AUDITD_URL", "http://localhost:1199"),
		ConnStr:          getEnvDefault("E2E_CONN_STR", "host=localhost port=15432 dbname=testdb user=postgres password=testpass"),
		KubeContext:      os.Getenv("E2E_KUBE_CONTEXT"),
		GatewayUser:      getEnvDefault("E2E_USER", "alice@example.com"),
	}

	if cats := os.Getenv("E2E_CATEGORIES"); cats != "" {
		cfg.Categories = strings.Split(cats, ",")
	}

	return cfg
}

func getEnvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// SkipIfLLMKeyInvalid skips the test when errMsg indicates the LLM API key is
// set but not valid. Provides a clean skip instead of a failure when
// HELPDESK_API_KEY has expired or belongs to a different vendor.
func SkipIfLLMKeyInvalid(t *testing.T, errMsg string) {
	t.Helper()
	if strings.Contains(errMsg, "API_KEY_INVALID") ||
		strings.Contains(errMsg, "API key not valid") ||
		strings.Contains(errMsg, "api_key_invalid") {
		t.Skip("LLM API key is set but rejected by the provider — update HELPDESK_API_KEY")
	}
}

// RequireAPIKey skips the test if HELPDESK_API_KEY is not set.
//
// HELPDESK_API_KEY is the key injected into every agent container via
// docker-compose. It must be a real API key (e.g. sk-ant-...) that works for
// direct calls to api.anthropic.com — not a Claude Code OAuth token.
// Set it explicitly before running E2E tests:
//
//	HELPDESK_API_KEY=sk-ant-... make e2e
func RequireAPIKey(t *testing.T) {
	t.Helper()
	if os.Getenv("HELPDESK_API_KEY") == "" {
		t.Skip("HELPDESK_API_KEY not set — skipping LLM-dependent test")
	}
}

// A2AResponse mirrors the gateway JSON response shape.
type A2AResponse struct {
	Agent     string `json:"agent"`
	TaskID    string `json:"task_id,omitempty"`
	State     string `json:"state,omitempty"`
	Text      string `json:"text,omitempty"`
	Artifacts []any  `json:"artifacts,omitempty"`
	Error     string `json:"error,omitempty"`
}

// GatewayClient provides helpers for calling the gateway REST API.
type GatewayClient struct {
	BaseURL string
	Client  *http.Client
	// userID is sent as X-User on every request so that tests work when
	// HELPDESK_IDENTITY_PROVIDER=static. Set via NewGatewayClient (uses
	// E2E_USER → alice@example.com by default).
	userID string
}

// NewGatewayClient creates a client for the gateway using E2E_USER as the
// authenticated identity (default: alice@example.com).
func NewGatewayClient(baseURL string) *GatewayClient {
	return &GatewayClient{
		BaseURL: strings.TrimSuffix(baseURL, "/"),
		userID:  getEnvDefault("E2E_USER", "alice@example.com"),
		Client: &http.Client{
			Timeout: 120 * time.Second, // LLM calls can be slow
		},
	}
}

// ListAgents calls GET /api/v1/agents.
func (c *GatewayClient) ListAgents(ctx context.Context) ([]map[string]any, error) {
	body, err := c.get(ctx, "/api/v1/agents")
	if err != nil {
		return nil, err
	}

	var agents []map[string]any
	if err := json.Unmarshal(body, &agents); err != nil {
		return nil, fmt.Errorf("decode agents: %w", err)
	}
	return agents, nil
}

// Query sends a message to an agent via POST /api/v1/query.
func (c *GatewayClient) Query(ctx context.Context, agent, message string) (*A2AResponse, error) {
	return c.post(ctx, "/api/v1/query", map[string]any{
		"agent":   agent,
		"message": message,
	})
}

// DBTool calls a database tool via POST /api/v1/db/{tool}.
func (c *GatewayClient) DBTool(ctx context.Context, tool string, args map[string]any) (*A2AResponse, error) {
	return c.post(ctx, "/api/v1/db/"+tool, args)
}

// K8sTool calls a kubernetes tool via POST /api/v1/k8s/{tool}.
func (c *GatewayClient) K8sTool(ctx context.Context, tool string, args map[string]any) (*A2AResponse, error) {
	return c.post(ctx, "/api/v1/k8s/"+tool, args)
}

// CreateIncident calls POST /api/v1/incidents.
func (c *GatewayClient) CreateIncident(ctx context.Context, args map[string]any) (*A2AResponse, error) {
	return c.post(ctx, "/api/v1/incidents", args)
}

// GovernanceInfo calls GET /api/v1/governance.
func (c *GatewayClient) GovernanceInfo(ctx context.Context) (map[string]any, error) {
	body, err := c.get(ctx, "/api/v1/governance")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode governance info: %w", err)
	}
	return result, nil
}

// GovernancePolicies calls GET /api/v1/governance/policies.
func (c *GatewayClient) GovernancePolicies(ctx context.Context) (map[string]any, error) {
	body, err := c.get(ctx, "/api/v1/governance/policies")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode governance policies: %w", err)
	}
	return result, nil
}

// Research calls POST /api/v1/research.
func (c *GatewayClient) Research(ctx context.Context, query string) (*A2AResponse, error) {
	return c.post(ctx, "/api/v1/research", map[string]any{
		"query": query,
	})
}

// PlaybookCreate calls POST /api/v1/fleet/playbooks and returns the created playbook.
func (c *GatewayClient) PlaybookCreate(ctx context.Context, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbooks", body)
}

// PlaybookGet calls GET /api/v1/fleet/playbooks/{id}.
func (c *GatewayClient) PlaybookGet(ctx context.Context, id string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbooks/"+id)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode playbook: %w", err)
	}
	return result, nil
}

// PlaybookList calls GET /api/v1/fleet/playbooks with optional query params (e.g. "active_only=false").
func (c *GatewayClient) PlaybookList(ctx context.Context, query string) ([]map[string]any, error) {
	path := "/api/v1/fleet/playbooks"
	if query != "" {
		path += "?" + query
	}
	raw, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Playbooks []map[string]any `json:"playbooks"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("decode playbook list: %w", err)
	}
	return wrapper.Playbooks, nil
}

// PlaybookActivate calls POST /api/v1/fleet/playbooks/{id}/activate. The server refuses a version the judge has
// not approved (v0.37) and refuses a waiver when no identity is enforced, which is how this stack runs, so it
// first records an APPROVE verdict, as a reviewed activation would have. These lifecycle tests are about
// activation; the judge's gate has its own tests.
func (c *GatewayClient) PlaybookActivate(ctx context.Context, id string) (map[string]any, error) {
	if err := c.approveForActivation(ctx, id); err != nil {
		return nil, err
	}
	return c.postJSON(ctx, "/api/v1/fleet/playbooks/"+id+"/activate", nil)
}

// PlaybookImport calls POST /api/v1/fleet/playbooks/import.
func (c *GatewayClient) PlaybookImport(ctx context.Context, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbooks/import", body)
}

// PlaybookRun calls POST /api/v1/fleet/playbooks/{id}/run with an optional body.
// Returns the raw response map (either a FleetPlanResponse for fleet-mode playbooks
// or an a2aResponse for agent-mode playbooks).
func (c *GatewayClient) PlaybookRun(ctx context.Context, id string, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbooks/"+id+"/run", body)
}

// PlaybookDelete calls DELETE /api/v1/fleet/playbooks/{id} and returns the HTTP status code.
func (c *GatewayClient) PlaybookDelete(ctx context.Context, id string) (int, error) {
	return c.rawDo(ctx, http.MethodDelete, "/api/v1/fleet/playbooks/"+id, nil)
}

// PlaybookUpdate calls PUT /api/v1/fleet/playbooks/{id} and returns the HTTP status code.
func (c *GatewayClient) PlaybookUpdate(ctx context.Context, id string, body map[string]any) (int, error) {
	return c.rawDo(ctx, http.MethodPut, "/api/v1/fleet/playbooks/"+id, body)
}

// PlaybookRuns calls GET /api/v1/fleet/playbooks/{id}/runs and returns the response map.
func (c *GatewayClient) PlaybookRuns(ctx context.Context, id string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbooks/"+id+"/runs")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode playbook runs: %w", err)
	}
	return result, nil
}

// PlaybookRunGet calls GET /api/v1/fleet/playbook-runs/{runID} and returns the run map.
func (c *GatewayClient) PlaybookRunGet(ctx context.Context, runID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbook-runs/"+runID)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode playbook run: %w", err)
	}
	return result, nil
}

// ProceedEscalation calls POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation.
func (c *GatewayClient) ProceedEscalation(ctx context.Context, runID string, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/proceed-escalation", body)
}

// PlaybookStats calls GET /api/v1/fleet/playbooks/{id}/stats and returns the response map.
func (c *GatewayClient) PlaybookStats(ctx context.Context, id string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbooks/"+id+"/stats")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode playbook stats: %w", err)
	}
	return result, nil
}

// SubmitFeedback calls POST /api/v1/fleet/playbook-runs/{runID}/feedback.
func (c *GatewayClient) SubmitFeedback(ctx context.Context, runID string, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/feedback", body)
}

// GetFeedback calls GET /api/v1/fleet/playbook-runs/{runID}/feedback with
// feedback_type=triage&feedback_time=post_incident. Returns a single record or
// an error containing "404" when no such record exists.
func (c *GatewayClient) GetFeedback(ctx context.Context, runID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/feedback?feedback_type=triage&feedback_time=post_incident")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode feedback: %w", err)
	}
	return result, nil
}

// GetFeedbackByType calls GET /api/v1/fleet/playbook-runs/{runID}/feedback
// with ?feedback_type=<feedbackType>&feedback_time=<feedbackTime>.
func (c *GatewayClient) GetFeedbackByType(ctx context.Context, runID, feedbackType, feedbackTime string) (map[string]any, error) {
	path := fmt.Sprintf("/api/v1/fleet/playbook-runs/%s/feedback?feedback_type=%s&feedback_time=%s",
		runID, feedbackType, feedbackTime)
	raw, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode feedback: %w", err)
	}
	return result, nil
}

// RequestFeedback calls POST /api/v1/fleet/playbook-runs/{runID}/request-feedback.
// Returns the response body map which includes "resolve_url".
func (c *GatewayClient) RequestFeedback(ctx context.Context, runID string) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/request-feedback", map[string]any{})
}

// SubmitEvaluation calls POST /api/v1/fleet/playbook-runs/{runID}/evaluation.
// Returns the HTTP status code (204 on success).
func (c *GatewayClient) SubmitEvaluation(ctx context.Context, runID string, body map[string]any) (int, error) {
	path := "/api/v1/fleet/playbook-runs/" + runID + "/evaluation"
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("POST %s: %w", path, err)
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// GetEvaluation calls GET /api/v1/fleet/playbook-runs/{runID}/evaluation.
func (c *GatewayClient) GetEvaluation(ctx context.Context, runID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/evaluation")
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode evaluation: %w", err)
	}
	return result, nil
}

// GetDecisions calls GET /api/v1/decisions with optional query params.
func (c *GatewayClient) GetDecisions(ctx context.Context, params map[string]string) (map[string]any, error) {
	path := "/api/v1/decisions"
	if len(params) > 0 {
		vals := make([]string, 0, len(params))
		for k, v := range params {
			vals = append(vals, k+"="+v)
		}
		path += "?" + strings.Join(vals, "&")
	}
	raw, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode decisions: %w", err)
	}
	return result, nil
}

// ResolveDecision calls POST /api/v1/decisions/{decisionID}/resolve.
func (c *GatewayClient) ResolveDecision(ctx context.Context, decisionID string, body map[string]any) (map[string]any, error) {
	return c.postJSON(ctx, "/api/v1/decisions/"+decisionID+"/resolve", body)
}

// GetRunEvents calls GET /api/v1/fleet/playbook-runs/{runID}/events.
func (c *GatewayClient) GetRunEvents(ctx context.Context, runID string) ([]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/playbook-runs/"+runID+"/events")
	if err != nil {
		return nil, err
	}
	var result []any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode run events: %w", err)
	}
	return result, nil
}

// GetDecision calls GET /api/v1/decisions/{decisionID}.
func (c *GatewayClient) GetDecision(ctx context.Context, decisionID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/decisions/"+decisionID)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode decision: %w", err)
	}
	return result, nil
}

// GetIncident calls GET /api/v1/incidents/{runID}.
func (c *GatewayClient) GetIncident(ctx context.Context, runID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/incidents/"+runID)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode incident: %w", err)
	}
	return result, nil
}

// UploadCreate posts filename/content as multipart/form-data to POST /api/v1/fleet/uploads.
// Returns the decoded Upload metadata map on success.
func (c *GatewayClient) UploadCreate(ctx context.Context, filename, content string) (map[string]any, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		return nil, fmt.Errorf("CreateFormFile: %w", err)
	}
	if _, err := fw.Write([]byte(content)); err != nil {
		return nil, fmt.Errorf("write form file: %w", err)
	}
	mw.Close()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/fleet/uploads", &buf)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST /api/v1/fleet/uploads: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("POST /api/v1/fleet/uploads: HTTP %d: %s", resp.StatusCode, string(body))
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode upload: %w", err)
	}
	return result, nil
}

// UploadGet calls GET /api/v1/fleet/uploads/{id} and returns the upload metadata.
func (c *GatewayClient) UploadGet(ctx context.Context, id string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/uploads/"+id)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode upload: %w", err)
	}
	return result, nil
}

// UploadGetContent calls GET /api/v1/fleet/uploads/{id}/content and returns the raw bytes.
func (c *GatewayClient) UploadGetContent(ctx context.Context, id string) ([]byte, error) {
	return c.get(ctx, "/api/v1/fleet/uploads/"+id+"/content")
}

// FaultStabilityUpsert calls POST /api/v1/fleet/fault-stability and returns the HTTP status code.
func (c *GatewayClient) FaultStabilityUpsert(ctx context.Context, body map[string]any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/fleet/fault-stability", bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("POST /api/v1/fleet/fault-stability: %w", err)
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// FaultStabilityGet calls GET /api/v1/fleet/fault-stability/{faultID}.
func (c *GatewayClient) FaultStabilityGet(ctx context.Context, faultID string) (map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/fault-stability/"+faultID)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("decode fault stability cert: %w", err)
	}
	return result, nil
}

// FaultStabilityList calls GET /api/v1/fleet/fault-stability.
func (c *GatewayClient) FaultStabilityList(ctx context.Context) ([]map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/fault-stability")
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Certs []map[string]any `json:"certs"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("decode fault stability list: %w", err)
	}
	return wrapper.Certs, nil
}

// FaultStabilityUpsertWithBody is FaultStabilityUpsert's sibling that also
// decodes the response body — needed for v0.25.0's "regressed" field, which
// FaultStabilityUpsert's plain (int, error) signature has no way to surface.
// A separate method rather than changing FaultStabilityUpsert's signature:
// additive, doesn't touch the two existing callers that only need the code.
func (c *GatewayClient) FaultStabilityUpsertWithBody(ctx context.Context, body map[string]any) (int, map[string]any, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/v1/fleet/fault-stability", bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("POST /api/v1/fleet/fault-stability: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("read response body: %w", err)
	}
	var result map[string]any
	// A pre-v0.25.0 gateway/auditd returns an empty 204 body — decode
	// failure there is expected, not an error; callers check len(raw)==0
	// or the absence of "regressed" to detect this, same CI-safety pattern
	// as TestGatewayFaultStability_AttributionRoundtrip's schema-not-yet-
	// deployed skip.
	_ = json.Unmarshal(raw, &result) //nolint:errcheck
	return resp.StatusCode, result, nil
}

// FaultStabilityHistory calls GET /api/v1/fleet/fault-stability/{faultID}/history.
func (c *GatewayClient) FaultStabilityHistory(ctx context.Context, faultID, diagnosisModel string, limit int) ([]map[string]any, error) {
	raw, err := c.get(ctx, fmt.Sprintf("/api/v1/fleet/fault-stability/%s/history?diagnosis_model=%s&limit=%d", faultID, diagnosisModel, limit))
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		History []map[string]any `json:"history"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("decode fault stability history: %w", err)
	}
	return wrapper.History, nil
}

// SetJudgeVerdict calls POST /api/v1/fleet/playbooks/{id}/judge-verdict.
// Returns the HTTP status code.
func (c *GatewayClient) SetJudgeVerdict(ctx context.Context, playbookID string, body map[string]any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		c.BaseURL+"/api/v1/fleet/playbooks/"+playbookID+"/judge-verdict", bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("POST judge-verdict: %w", err)
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// rawDo executes an HTTP request and returns the response status code.
// body may be nil (sends no body). The response body is drained and discarded.
func (c *GatewayClient) rawDo(ctx context.Context, method, path string, body map[string]any) (int, error) {
	var reqBody *bytes.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("marshal: %w", err)
		}
		reqBody = bytes.NewReader(data)
	} else {
		reqBody = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
	if err != nil {
		return 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	io.ReadAll(resp.Body) //nolint:errcheck
	return resp.StatusCode, nil
}

// postJSON is like post but returns a raw map[string]any instead of A2AResponse,
// and accepts a nil payload (sends an empty JSON object).
func (c *GatewayClient) postJSON(ctx context.Context, path string, payload map[string]any) (map[string]any, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("POST %s: HTTP %d: %s", path, resp.StatusCode, string(body))
	}
	var result map[string]any
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("POST %s: decode: %w", path, err)
	}
	return result, nil
}

func (c *GatewayClient) get(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, string(body))
	}
	return body, nil
}

func (c *GatewayClient) post(ctx context.Context, path string, payload map[string]any) (*A2AResponse, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}

	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 300 {
		// 422 Unprocessable Entity means the tool ran but returned an error
		// (e.g. DB unreachable, connection refused). Return the error text as
		// the response so tests can inspect errorKeywords without fataling.
		if resp.StatusCode == http.StatusUnprocessableEntity {
			var errBody struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &errBody) == nil && errBody.Error != "" {
				return &A2AResponse{Text: errBody.Error}, nil
			}
		}
		return nil, fmt.Errorf("POST %s: HTTP %d: %s", path, resp.StatusCode, string(body))
	}

	var result A2AResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("POST %s: decode: %w", path, err)
	}
	return &result, nil
}

// ContainsAny returns true if text contains any of the keywords (case-insensitive).
func ContainsAny(text string, keywords []string) bool {
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if strings.Contains(lower, strings.ToLower(kw)) {
			return true
		}
	}
	return false
}

// AssertContainsAny checks that text contains at least one keyword.
func AssertContainsAny(t *testing.T, text string, keywords []string) {
	t.Helper()
	if !ContainsAny(text, keywords) {
		t.Errorf("Response missing expected keywords.\nExpected one of: %v\nGot: %s",
			keywords, truncate(text, 500))
	}
}

// AssertNotContains checks that text does not contain any of the keywords.
func AssertNotContains(t *testing.T, text string, keywords []string) {
	t.Helper()
	lower := strings.ToLower(text)
	for _, kw := range keywords {
		if strings.Contains(lower, strings.ToLower(kw)) {
			t.Errorf("Response unexpectedly contains %q: %s", kw, truncate(text, 500))
		}
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// IsGatewayReachable checks if the gateway is responding.
func IsGatewayReachable(baseURL string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/v1/agents", nil)
	if err != nil {
		return false
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	return resp.StatusCode == http.StatusOK
}
