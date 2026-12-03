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

// AsUser returns a copy of the client that acts as another person. The site note rules are
// about who is acting (who may confirm, who may redact), so a test needs more than one.
func (c *GatewayClient) AsUser(id string) *GatewayClient {
	cp := *c
	cp.userID = id
	return &cp
}

// requestStatus makes a request and returns the status and the raw body whatever the status is,
// for tests that assert on a refusal.
func (c *GatewayClient) requestStatus(ctx context.Context, method, path string, payload map[string]any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.userID != "" {
		req.Header.Set("X-User", c.userID)
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, nil
}

// SiteNoteCreate calls POST /api/v1/fleet/site-notes.
func (c *GatewayClient) SiteNoteCreate(ctx context.Context, payload map[string]any) (int, map[string]any, error) {
	code, raw, err := c.requestStatus(ctx, http.MethodPost, "/api/v1/fleet/site-notes", payload)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"_raw": string(raw)}
	}
	return code, out, err
}

// SiteNoteAction calls POST /api/v1/fleet/site-notes/{id}/{action} (confirm, retire, redact).
func (c *GatewayClient) SiteNoteAction(ctx context.Context, id, action string, payload map[string]any) (int, map[string]any, error) {
	code, raw, err := c.requestStatus(ctx, http.MethodPost, "/api/v1/fleet/site-notes/"+id+"/"+action, payload)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"_raw": string(raw)}
	}
	return code, out, err
}

// SiteNoteList calls GET /api/v1/fleet/site-notes with a raw query string.
func (c *GatewayClient) SiteNoteList(ctx context.Context, query string) (int, []map[string]any, error) {
	path := "/api/v1/fleet/site-notes"
	if query != "" {
		path += "?" + query
	}
	code, raw, err := c.requestStatus(ctx, http.MethodGet, path, nil)
	var out []map[string]any
	_ = json.Unmarshal(raw, &out)
	return code, out, err
}
