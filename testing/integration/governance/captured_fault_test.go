//go:build integration

package governance

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A real incident proposed as a fault, against the real gateway and auditd: who may propose, who may decide, what the record says
// about the names on it, and that the audit chain still verifies with the capture events in it.

func captureBody(run string) map[string]any {
	return map[string]any{
		"entry_run_id": run, "incident_id": "inc_" + run, "series_id": "pbs_pgbackrest_pitr_triage", "target_key": "prod",
		"attribution": "dropped-table", "origin": "real", "kind": "persistent", "status": "proposed",
		"based_on": "db-pitr-dropped-table", "match_basis": "series+class",
		"parameters": map[string]string{"recovery_target": "2026-12-01 02:57:00+00"},
		"evidence":   []string{"relation \"orders\" does not exist"},
		"hops":       []map[string]any{{"run_id": run, "model_name": "claude-haiku-4-5", "agent_build": "v0.37.0-it", "usage_reported": true}},
	}
}

func decodeCapture(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("not JSON: %v: %s", err, raw)
	}
	return m
}

// With identity enforced the proposer is the verified caller whatever the body says, only a dba_lead decides, and the decision is
// by a named, verified person.
func TestIntegration_CapturedFault_UnderEnforcedIdentityOnlyADbaLeadDecidesAndNamesAreVerified(t *testing.T) {
	stack := startIdentityStack(t)
	run := "plr_cap_" + randHex(t)
	body := captureBody(run)
	body["proposed_by"] = "mallory@example.com" // a name the body carries is not believed
	code, raw := stack.do(t, http.MethodPost, "/api/v1/captures", "bob@example.com", body)
	if code != http.StatusCreated {
		t.Fatalf("propose = %d: %s", code, raw)
	}
	c := decodeCapture(t, raw)
	id, _ := c["capture_id"].(string)
	if c["proposed_by"] != "bob@example.com" || c["proposed_unverified"] != nil || c["status"] != "proposed" || c["audit_event_id"] == "" {
		t.Errorf("proposal = %v, want proposed by the verified bob, not unverified, with an event", c)
	}

	// The same incident twice is a conflict.
	if code, raw := stack.do(t, http.MethodPost, "/api/v1/captures", "bob@example.com", captureBody(run)); code != http.StatusConflict {
		t.Errorf("a second capture of one incident = %d %s, want 409", code, raw)
	}

	// Anyone authenticated reads; only a dba_lead decides, and a person without the role is turned away at the gateway.
	if code, _ := stack.do(t, http.MethodGet, "/api/v1/captures/"+id, "bob@example.com", nil); code != http.StatusOK {
		t.Errorf("read = %d, want 200", code)
	}
	if code, raw := stack.do(t, http.MethodGet, "/api/v1/captures?based_on=db-pitr-dropped-table", "oncall@example.com", nil); code != http.StatusOK || !strings.Contains(string(raw), id) {
		t.Errorf("list = %d %s", code, raw)
	}
	for _, user := range []string{"bob@example.com", "oncall@example.com"} {
		if code, raw := stack.do(t, http.MethodPost, "/api/v1/captures/"+id+"/approve", user, map[string]string{"note": "x"}); code != http.StatusForbidden {
			t.Errorf("%s approving = %d %s, want 403", user, code, raw)
		}
	}
	if code, raw := stack.do(t, http.MethodPost, "/api/v1/captures/"+id+"/reject", "alice@example.com", map[string]string{}); code != http.StatusBadRequest {
		t.Errorf("a rejection with no reason = %d %s, want 400", code, raw)
	}
	if cur := decodeCapture(t, mustGet(t, stack, "/api/v1/captures/"+id)); cur["status"] != "proposed" {
		t.Errorf("refused decisions changed the capture: %v", cur)
	}

	code, raw = stack.do(t, http.MethodPost, "/api/v1/captures/"+id+"/approve", "alice@example.com", map[string]string{"note": "the dropped-table shape"})
	if code != http.StatusOK {
		t.Fatalf("a dba_lead approving = %d: %s", code, raw)
	}
	if d := decodeCapture(t, raw); d["status"] != "approved" || d["reviewed_by"] != "alice@example.com" {
		t.Errorf("approval = %v, want approved by alice", d)
	}
	if code, _ := stack.do(t, http.MethodPost, "/api/v1/captures/"+id+"/reject", "alice@example.com", map[string]string{"note": "changed my mind"}); code != http.StatusConflict {
		t.Errorf("deciding twice = %d, want 409", code)
	}

	// The audit chain has the proposal and the approval in it and still verifies on the real auditd.
	req, _ := http.NewRequest(http.MethodGet, stack.auditd+"/v1/verify", nil)
	req.Header.Set("Authorization", "Bearer "+stack.gatewayKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&v)
	if resp.StatusCode != http.StatusOK || v["valid"] != true {
		t.Errorf("chain after capture events: %d %v", resp.StatusCode, v)
	}
}

func mustGet(t *testing.T, s *identityStack, path string) []byte {
	t.Helper()
	code, raw := s.do(t, http.MethodGet, path, "alice@example.com", nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, code, raw)
	}
	return raw
}

// With no identity provider enforcing (the default), a capture can be proposed but its name says it is unverified, and nobody can
// decide one: the name on a decision would be the caller's own word.
func TestIntegration_CapturedFault_WithNoIdentityEnforcedProposingWorksButIsMarkedAndDecidingIsRefused(t *testing.T) {
	run := "plr_capn_" + randHex(t)
	// Nobody can be named: refused, since a capture says who proposed it.
	if code, body := postStatus(t, gatewayAddr, "/api/v1/captures", captureBody(run)); code != http.StatusForbidden {
		t.Errorf("a proposal from nobody = %d %s, want 403", code, body)
	}
	asUser := func(method, path, user string, body any) (int, string) {
		b, _ := json.Marshal(body)
		req, err := http.NewRequest(method, gatewayAddr+path, strings.NewReader(string(b)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User", user) // all the "none" provider has: the name the caller gives
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}
	code, raw := asUser(http.MethodPost, "/api/v1/captures", "dana@example.com", captureBody(run))
	created := decodeCapture(t, []byte(raw))
	id, _ := created["capture_id"].(string)
	if code != http.StatusCreated || id == "" || created["proposed_by"] != "dana@example.com" || created["proposed_unverified"] != true {
		t.Fatalf("proposal with no identity enforced = %d %v, want recorded, by dana, marked unverified", code, created)
	}
	for _, verb := range []string{"approve", "reject"} {
		code, body := asUser(http.MethodPost, "/api/v1/captures/"+id+"/"+verb, "lead@example.com", map[string]string{"note": "x"})
		if code != http.StatusForbidden || !strings.Contains(body, "identity provider") {
			t.Errorf("%s with no identity enforced = %d %s, want 403 saying an identity provider is needed", verb, code, body)
		}
	}
	if cur := get(t, gatewayAddr, "/api/v1/captures/"+id); cur["status"] != "proposed" {
		t.Errorf("a refused decision changed the capture: %v", cur)
	}
}
