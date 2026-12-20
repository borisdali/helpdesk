//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// postStatus POSTs a JSON payload and returns the status code and the decoded body whatever
// the status is, for tests that assert on a refusal (postJSON turns any 3xx+ into an error).
func (c *GatewayClient) postStatus(ctx context.Context, path string, payload map[string]any) (int, map[string]any, string, error) {
	if payload == nil {
		payload = map[string]any{}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return resp.StatusCode, out, string(raw), nil
}

// approveForActivation records an APPROVE judge verdict on a draft, so that activating it is a reviewed
// activation. A system version has none to record and is skipped: the server refuses it in its own words.
func (c *GatewayClient) approveForActivation(ctx context.Context, id string) error {
	code, _, body, err := c.postStatus(ctx, "/api/v1/fleet/playbooks/"+id+"/judge-verdict",
		map[string]any{"verdict": "APPROVE", "judge_model": "e2e"})
	if err != nil {
		return err
	}
	if code != http.StatusNoContent && code != http.StatusOK && code != http.StatusNotFound {
		return fmt.Errorf("recording a judge verdict on %s: %d %s", id, code, body)
	}
	return nil
}

// PlaybookActivateReason calls POST /api/v1/fleet/playbooks/{id}/activate with a reason and
// returns the status, whatever it is. It records an APPROVE verdict first, for the reason PlaybookActivate does.
func (c *GatewayClient) PlaybookActivateReason(ctx context.Context, id, reason string) (int, map[string]any, string, error) {
	if err := c.approveForActivation(ctx, id); err != nil {
		return 0, nil, "", err
	}
	return c.postStatus(ctx, "/api/v1/fleet/playbooks/"+id+"/activate", map[string]any{"reason": reason})
}

// PlaybookRollback calls POST /api/v1/fleet/playbooks/{id}/rollback and returns the status,
// whatever it is. An empty reason sends an empty body.
func (c *GatewayClient) PlaybookRollback(ctx context.Context, id, reason string) (int, map[string]any, string, error) {
	payload := map[string]any{}
	if reason != "" {
		payload["reason"] = reason
	}
	return c.postStatus(ctx, "/api/v1/fleet/playbooks/"+id+"/rollback", payload)
}

// FaultStabilityCost calls GET /api/v1/fleet/fault-stability/{faultID}/cost: what each
// certification batch of the fault cost, newest first.
func (c *GatewayClient) FaultStabilityCost(ctx context.Context, faultID, model string) ([]map[string]any, error) {
	raw, err := c.get(ctx, "/api/v1/fleet/fault-stability/"+faultID+"/cost?diagnosis_model="+model)
	if err != nil {
		return nil, err
	}
	var wrapper struct {
		Costs []map[string]any `json:"costs"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, fmt.Errorf("decode cost: %w", err)
	}
	return wrapper.Costs, nil
}
