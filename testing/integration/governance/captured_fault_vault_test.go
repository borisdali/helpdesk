//go:build integration

package governance

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The real faulttest client, the real gateway and the real auditd, for the commands that capture an incident and decide the capture.
// The commands are unit-tested against a fake gateway; what only the real three can show is a route one side spells differently, a
// body that does not round-trip, and a refusal that is not carried back in words.

var captureID = regexp.MustCompile(`cf_[0-9a-f]{8}`)

// seedPitrIncident records what a resolved point-in-time recovery left in auditd: the triage run, the remediation run, the usage each
// reported (item 3), and the incident row with its class. doPost posts to auditd. It returns the entry run.
func seedPitrIncident(t *testing.T, doPost func(path string, body map[string]any) map[string]any) string {
	t.Helper()
	suffix := randHex(t)
	now := time.Now().UTC().Format(time.RFC3339)
	run := func(series string, body map[string]any) string {
		full := map[string]any{"series_id": series, "execution_mode": "agent", "completed_at": now}
		for k, v := range body {
			full[k] = v
		}
		r := doPost("/v1/fleet/playbooks/pb_"+series+"/runs", full)
		id, _ := r["run_id"].(string)
		if id == "" {
			t.Fatalf("recording a run of %s: %v", series, r)
		}
		return id
	}
	entry := run("pbs_pgbackrest_pitr_triage", map[string]any{"outcome": "transitioned", "transitioned_to": "pbs_pgbackrest_pitr_remediate", "trace_id": "trace-cap-" + suffix})
	rem := run("pbs_pgbackrest_pitr_remediate", map[string]any{"outcome": "resolved", "prior_run_id": entry, "trace_id": "trace-cap-" + suffix + "-r"})
	for run, model := range map[string]string{entry: "claude-haiku-4-5", rem: "claude-sonnet-5-5"} {
		doPost("/v1/fleet/playbook-runs/"+run+"/usage", map[string]any{"model_vendor": "anthropic", "model_name": model, "agent_build": "v0.37.0-it",
			"llm_calls": 2, "input_tokens": 900, "output_tokens": 100, "usage_reported": true})
	}
	doPost("/v1/incidents", map[string]any{"trace_id": "trace-cap-" + suffix, "entry_run_id": entry, "series_id": "pbs_pgbackrest_pitr_triage",
		"origin": "real", "status": "resolved", "attribution": "dropped-table", "target_key": "prod-" + suffix,
		"detected_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)})
	return entry
}

func TestIntegration_CaptureCommands_RealClientProposesAndListsAndTheDefaultStackRefusesADecision(t *testing.T) {
	entry := seedPitrIncident(t, func(path string, body map[string]any) map[string]any { return post(t, auditdAddr, path, body) })
	gw := []string{"--gateway", gatewayAddr}

	// A dry run reads and shows, and sends nothing.
	code, out, errs := faulttestVault(t, append([]string{"capture", entry, "--dry-run"}, gw...)...)
	if code != 0 {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{"PROPOSED as a replay of the catalog fault db-pitr-dropped-table", "claude-haiku-4-5", "claude-sonnet-5-5", "Dry run: nothing was sent."} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run lacks %q:\n%s", want, out)
		}
	}
	if code, out, _ := faulttestVault(t, append([]string{"capture", "list", "--based-on", "db-pitr-dropped-table", "--limit", "500"}, gw...)...); code != 0 || strings.Contains(out, entry) {
		t.Errorf("a dry run left a capture behind (exit %d):\n%s", code, out)
	}

	// With no whole operator nothing is proposed.
	if code, _, errs := faulttestVault(t, append([]string{"capture", entry}, gw...)...); code != 1 || !strings.Contains(errs, "--operator") {
		t.Errorf("a capture with no operator: exit %d, stderr %q, want a refusal naming --operator", code, errs)
	}

	// Proposed by a named person. No identity provider is enforcing here, so the name is the caller's word, and it says so.
	code, out, errs = faulttestVault(t, append([]string{"capture", entry, "--operator", "dana@example.com", "--criterion", "state: the orders table has its five rows"}, gw...)...)
	id := captureID.FindString(out)
	if code != 0 || id == "" || !strings.Contains(out, "UNVERIFIED") || !strings.Contains(out, "A replay is judged by") {
		t.Fatalf("capture: exit %d\n%s\n%s", code, out, errs)
	}
	got := get(t, gatewayAddr, "/api/v1/captures/"+id)
	if got["status"] != "proposed" || got["based_on"] != "db-pitr-dropped-table" || got["fault_impact"] != "data" || got["proposed_by"] != "dana@example.com" ||
		got["proposed_unverified"] != true || got["entry_run_id"] != entry {
		t.Errorf("stored capture = %v", got)
	}
	// What a replay is judged by: the fault's own diagnosis first, then the person's, as the real client sent them.
	crit, _ := got["criteria"].([]any)
	if len(crit) < 2 {
		t.Fatalf("criteria = %v, want the fault's and the person's", got["criteria"])
	}
	first, _ := crit[0].(map[string]any)
	last, _ := crit[len(crit)-1].(map[string]any)
	if first["kind"] != "diagnosis" || first["source"] != "fault" || last["kind"] != "state" || last["source"] != "person" ||
		last["text"] != "the orders table has its five rows" {
		t.Errorf("criteria = %v", crit)
	}
	hops, _ := got["hops"].([]any)
	if len(hops) != 2 {
		t.Fatalf("hops = %v, want the triage and the remediation run", got["hops"])
	}
	if h, _ := hops[0].(map[string]any); h["model_name"] != "claude-haiku-4-5" || h["agent_build"] != "v0.37.0-it" {
		t.Errorf("the first hop lost what ran it: %v", h)
	}

	// Read back with the real client, filtered and unfiltered.
	for args, want := range map[string]bool{"--status proposed --based-on db-pitr-dropped-table": true, "--based-on db-some-other-fault": false, "--status approved": false} {
		// The plural is the same command (an alias, as note and notes are).
		code, out, errs := faulttestVault(t, append(append([]string{"captures", "list"}, strings.Fields(args)...), append(gw, "--limit", "500")...)...)
		if code != 0 || strings.Contains(out, id) != want {
			t.Errorf("captures %s: exit %d, contains the capture = %v, want %v\n%s\n%s", args, code, strings.Contains(out, id), want, out, errs)
		}
	}
	if code, out, errs := faulttestVault(t, append([]string{"capture", "show", id}, gw...)...); code != 0 || !strings.Contains(out, id+": PROPOSED") || !strings.Contains(out, "UNVERIFIED") {
		t.Errorf("show: exit %d\n%s\n%s", code, out, errs)
	}

	// The same incident cannot be captured twice, and the refusal comes back in words.
	if code, _, errs := faulttestVault(t, append([]string{"capture", entry, "--operator", "dana@example.com"}, gw...)...); code != 1 || !strings.Contains(errs, "already has a capture") {
		t.Errorf("a second capture: exit %d, stderr %q", code, errs)
	}

	// With no identity provider enforcing, nobody can decide it, and the client says why.
	for _, verb := range []string{"approve", "reject"} {
		code, _, errs := faulttestVault(t, append([]string{"capture", verb, id, "--note", "x", "--operator", "lead@example.com"}, gw...)...)
		if code != 1 || !strings.Contains(errs, "identity provider") {
			t.Errorf("%s with no identity enforced: exit %d, stderr %q, want a refusal naming the identity provider", verb, code, errs)
		}
	}
	if cur := get(t, gatewayAddr, "/api/v1/captures/"+id); cur["status"] != "proposed" {
		t.Errorf("a refused decision changed the capture: %v", cur)
	}

	// A person's word that a failure cannot be reproduced is kept as that, and matches nothing.
	other := seedPitrIncident(t, func(path string, body map[string]any) map[string]any { return post(t, auditdAddr, path, body) })
	code, out, errs = faulttestVault(t, append([]string{"capture", other, "--operator", "dana@example.com", "--not-reproducible", "the host lost power"}, gw...)...)
	nid := captureID.FindString(out)
	if code != 0 || nid == "" || !strings.Contains(out, "NOT REPRODUCIBLE, as you say") {
		t.Fatalf("not reproducible: exit %d\n%s\n%s", code, out, errs)
	}
	if got := get(t, gatewayAddr, "/api/v1/captures/"+nid); got["status"] != "not_reproducible" || got["reason"] != "the host lost power" || got["based_on"] != nil {
		t.Errorf("stored = %v", got)
	}
}

// With identity enforced: the proposer is the verified caller, only a dba_lead decides, and the real chain verifies with all of it.
func TestIntegration_CaptureCommands_UnderEnforcedIdentityADbaLeadDecidesAndADeveloperCannot(t *testing.T) {
	stack := startIdentityStack(t)
	entry := seedPitrIncident(t, func(path string, body map[string]any) map[string]any {
		b, _ := json.Marshal(body)
		req, err := http.NewRequest(http.MethodPost, stack.auditd+path, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+stack.gatewayKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		if resp.StatusCode >= 300 {
			t.Fatalf("POST %s = %d: %s", path, resp.StatusCode, raw)
		}
		return m
	})
	gw := []string{"--gateway", stack.gateway, "--api-key", stack.clientKey}

	code, out, errs := faulttestVault(t, append([]string{"capture", entry, "--operator", "bob@example.com"}, gw...)...)
	id := captureID.FindString(out)
	if code != 0 || id == "" || strings.Contains(out, "UNVERIFIED") || !strings.Contains(out, "by bob@example.com") {
		t.Fatalf("a developer proposing: exit %d\n%s\n%s", code, out, errs)
	}

	// A developer may propose but not decide; the refusal comes back, and nothing changes.
	for _, verb := range []string{"approve", "reject"} {
		code, _, errs := faulttestVault(t, append([]string{"capture", verb, id, "--note", "x", "--operator", "bob@example.com"}, gw...)...)
		if code != 1 || errs == "" {
			t.Errorf("%s by a developer: exit %d, stderr %q, want a refusal", verb, code, errs)
		}
	}
	if code, out, _ := faulttestVault(t, append([]string{"capture", "show", id}, gw...)...); code != 0 || !strings.Contains(out, id+": PROPOSED") {
		t.Errorf("a refused decision changed the capture:\n%s", out)
	}

	// A dba_lead decides it, by name.
	// A rejection takes no criterion, and says so before anything is sent.
	if code, _, errs := faulttestVault(t, append([]string{"capture", "reject", id, "--note", "x", "--criterion", "y", "--operator", "alice@example.com"}, gw...)...); code != 1 || !strings.Contains(errs, "added by an approval") {
		t.Errorf("a rejection with a criterion: exit %d, stderr %q", code, errs)
	}
	code, out, errs = faulttestVault(t, append([]string{"capture", "approve", id, "--note", "same shape as the drill", "--criterion", "diagnosis: names a dropped table",
		"--operator", "alice@example.com"}, gw...)...)
	if code != 0 || !strings.Contains(out, id+" is now approved, decided by alice@example.com.") {
		t.Fatalf("a dba_lead approving: exit %d\n%s\n%s", code, out, errs)
	}
	code, out, errs = faulttestVault(t, append([]string{"capture", "show", id}, gw...)...)
	if code != 0 || !strings.Contains(out, id+": APPROVED") || !strings.Contains(out, "by alice@example.com: same shape as the drill") ||
		!strings.Contains(out, "[person] diagnosis: names a dropped table") || !strings.Contains(out, "[fault] diagnosis:") {
		t.Errorf("show after approval: exit %d\n%s\n%s", code, out, errs)
	}
	if code, _, errs := faulttestVault(t, append([]string{"capture", "reject", id, "--note", "changed my mind", "--operator", "alice@example.com"}, gw...)...); code != 1 || errs == "" {
		t.Errorf("deciding twice: exit %d, stderr %q, want a refusal", code, errs)
	}

	// The chain, with the proposal and the approval in it, verifies on the real auditd.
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
		t.Errorf("chain after the capture events: %d %v", resp.StatusCode, v)
	}
}
