package main

// What a run used and what ran it (v0.37, audit.RunUsage). The agent that runs a hop says, in a structured part at the end of its
// response, which model it is configured with, the build of the agent and what its LLM calls used (agentutil/serve). The gateway
// is the one that knows which run the hop belongs to, so it records that part against the run. Nothing the gateway itself is
// configured with is recorded as the run's model: the agent is what ran it, and the two can differ.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// runUsageWait is how long a hop waits for its usage to be recorded before the response is written. A variable so a test can
// shorten it.
var runUsageWait = 5 * time.Second

// runUsageMetaValue is the helpdesk_type of the part an agent puts its usage in (agentutil/serve.HelpdeskRunUsageMetaValue). It is
// spelled out here because the gateway does not import the server machinery.
const runUsageMetaValue = "run_usage"

// usageFromData reads the data of a run_usage part. nil when it is not one, or carries nothing.
func usageFromData(data map[string]any) *audit.RunUsage {
	if len(data) == 0 {
		return nil
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return nil
	}
	var u audit.RunUsage
	if json.Unmarshal(raw, &u) != nil || u.Validate() != nil {
		return nil
	}
	return &u
}

// addRunUsage adds a second report to a first, as one response can carry more than one final artifact: the counts add, and the
// model, vendor and build are the first non-empty ones.
func addRunUsage(into *audit.RunUsage, more audit.RunUsage) {
	into.LLMCalls += more.LLMCalls
	into.InputTokens += more.InputTokens
	into.OutputTokens += more.OutputTokens
	into.UsageReported = into.UsageReported || more.UsageReported
	if into.ModelVendor == "" {
		into.ModelVendor = more.ModelVendor
	}
	if into.ModelName == "" {
		into.ModelName = more.ModelName
	}
	if into.AgentBuild == "" {
		into.AgentBuild = more.AgentBuild
	}
}

// usageFromBody reads the run_usage an agent response carries in the body the gateway wrote for it (a2aResponse.RunUsage).
func usageFromBody(body []byte) *audit.RunUsage {
	var parsed struct {
		RunUsage *audit.RunUsage `json:"run_usage"`
	}
	if json.Unmarshal(body, &parsed) != nil || parsed.RunUsage == nil || parsed.RunUsage.Validate() != nil {
		return nil
	}
	return parsed.RunUsage
}

// fetchRunUsage reads the usage the audit service has for a run. nil when none was reported, or it cannot be read: a hop with no
// usage on record is shown as such, never as one that used nothing, and a failure to read does not fail what is being assembled.
func (g *Gateway) fetchRunUsage(ctx context.Context, runID string) *audit.RunUsage {
	if g.auditURL == "" || runID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(g.auditURL, "/")+"/v1/fleet/playbook-runs/"+runID+"/usage", nil)
	if err != nil {
		return nil
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("run usage not read", "run_id", runID, "err", err)
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil // 404 is the ordinary answer for a run nothing was reported for
	}
	var u audit.RunUsage
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&u) != nil {
		return nil
	}
	return &u
}

// attachRunUsage puts each hop's own usage on its chapter of the incident narrative.
func (g *Gateway) attachRunUsage(ctx context.Context, n *IncidentNarrative) {
	n.Triage.Usage = g.fetchRunUsage(ctx, n.Triage.RunID)
	for i := range n.Escalations {
		n.Escalations[i].Usage = g.fetchRunUsage(ctx, n.Escalations[i].RunID)
	}
	if n.Remediation != nil {
		n.Remediation.Usage = g.fetchRunUsage(ctx, n.Remediation.RunID)
	}
}

// recordRunUsage reports what a hop used to the audit service, which adds it to the run's usage. Best effort: a run whose usage
// could not be recorded has none on record, which reads as unknown and not as zero, and says so in the log.
func (g *Gateway) recordRunUsage(ctx context.Context, runID string, u audit.RunUsage) {
	if g.auditURL == "" || runID == "" {
		return
	}
	body, err := json.Marshal(u)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(g.auditURL, "/")+"/v1/fleet/playbook-runs/"+runID+"/usage", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("run usage not recorded", "run_id", runID, "err", err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		slog.Warn("run usage not recorded", "run_id", runID, "status", resp.StatusCode, "auditd_error", strings.TrimSpace(string(msg)))
	}
}
