//go:build integration

package governance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

// What a run used and what ran it, against the real auditd and the real gateway: reports add up on a real recorded run, are read
// back through the gateway, and cannot be made by a person or for a run that does not exist.

func TestIntegration_RunUsage_ReportsAddUpOnARealRunAndAreReadThroughTheGateway(t *testing.T) {
	suffix := randHex(t)
	run := recordRun(t, "pbs_usage_"+suffix, map[string]any{"outcome": "resolved"})
	path := "/v1/fleet/playbook-runs/" + run + "/usage"

	// Nothing reported yet: no record, and that is not a run that used nothing.
	if code, _ := getStatus(t, gatewayAddr, "/api/v1/fleet/playbook-runs/"+run+"/usage"); code != http.StatusNotFound {
		t.Errorf("usage of a run nothing was reported for: %d, want 404", code)
	}

	report := func(model string, calls, in, out int) map[string]any {
		return post(t, auditdAddr, path, map[string]any{"model_vendor": "anthropic", "model_name": model, "agent_build": "v0.37.0-it",
			"llm_calls": calls, "input_tokens": in, "output_tokens": out, "usage_reported": true})
	}
	report("claude-haiku-4-5", 3, 1200, 340)
	got := report("claude-haiku-4-5", 2, 800, 60)
	if got["llm_calls"] != float64(5) || got["input_tokens"] != float64(2000) || got["output_tokens"] != float64(400) {
		t.Errorf("two reports for one run: %v", got)
	}

	// Read back through the gateway, which is where a person or a script asks.
	read := get(t, gatewayAddr, "/api/v1/fleet/playbook-runs/"+run+"/usage")
	for k, want := range map[string]any{"run_id": run, "model_name": "claude-haiku-4-5", "model_vendor": "anthropic",
		"agent_build": "v0.37.0-it", "llm_calls": float64(5), "input_tokens": float64(2000), "usage_reported": true} {
		if read[k] != want {
			t.Errorf("%s = %v, want %v (%v)", k, read[k], want, read)
		}
	}
	if read["mixed_models"] != nil {
		t.Errorf("one model, and the run is said to be mixed: %v", read)
	}

	// A second model on the same run is kept as mixed, with the first one's name.
	got = report("claude-sonnet-5-5", 1, 10, 1)
	if got["mixed_models"] != true || got["model_name"] != "claude-haiku-4-5" {
		t.Errorf("a run two models worked on: %v", got)
	}

	// A run that is not on record cannot be given usage, and a negative count is refused.
	if code, body := postStatus(t, auditdAddr, "/v1/fleet/playbook-runs/plr_nope"+suffix+"/usage", map[string]any{"llm_calls": 1}); code != http.StatusNotFound {
		t.Errorf("usage for a run that is not on record: %d %s, want 404", code, body)
	}
	if code, body := postStatus(t, auditdAddr, path, map[string]any{"input_tokens": -4}); code != http.StatusBadRequest {
		t.Errorf("a negative count: %d %s, want 400", code, body)
	}
	if after := get(t, gatewayAddr, "/api/v1/fleet/playbook-runs/"+run+"/usage"); after["input_tokens"] != float64(2010) {
		t.Errorf("a refused report changed the record: %v", after)
	}
}

// With identity enforced, only a service may report: a person's own credentials, or none, are turned away before anything is
// looked at, so usage cannot be made up by hand.
func TestIntegration_RunUsage_UnderEnforcedIdentityOnlyAServiceMayReport(t *testing.T) {
	stack := startIdentityStack(t)
	body, _ := json.Marshal(map[string]any{"model_name": "forged", "llm_calls": 99, "input_tokens": 999999})
	for name, setup := range map[string]func(*http.Request){
		"no credentials":       func(r *http.Request) {},
		"only a person's name": func(r *http.Request) { r.Header.Set("X-User", "alice@example.com") },
		"a key that is no key": func(r *http.Request) { r.Header.Set("Authorization", "Bearer not-a-key") },
		"a person through a key": func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer not-a-key")
			r.Header.Set("X-User", "alice@example.com")
		},
	} {
		req, err := http.NewRequest(http.MethodPost, stack.auditd+"/v1/fleet/playbook-runs/plr_forged/usage", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		setup(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Errorf("a report with %s: %d, want 401 or 403", name, resp.StatusCode)
		}
	}
	// And reading it needs a credential too.
	if code, _ := stack.do(t, http.MethodGet, "/api/v1/fleet/playbook-runs/plr_forged/usage", "alice@example.com", nil); code == http.StatusOK {
		t.Error("usage of a run that does not exist was served")
	}
}
