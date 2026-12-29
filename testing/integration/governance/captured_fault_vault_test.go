//go:build integration

package governance

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"helpdesk/testing/faultlib"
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

// seedWrongTriageChain records an incident whose ENTRY triage was the wrong playbook: connection triage escalated to point-in-time
// triage, which handed on to its remediation (when remediate is true) or stopped at a diagnosis (when it is false). The real
// gateway classifies the runs into the chapters of the narrative, and that classification is what the capture reads.
func seedWrongTriageChain(t *testing.T, remediate bool) (entry string) {
	t.Helper()
	suffix := randHex(t)
	now := time.Now().UTC().Format(time.RFC3339)
	entry = recordRun(t, "pbs_connection_triage", map[string]any{"outcome": "escalated", "escalated_to": "pbs_pgbackrest_pitr_triage",
		"trace_id": "trace-wt-" + suffix, "completed_at": now})
	mid := map[string]any{"prior_run_id": entry, "outcome": "diagnosed", "trace_id": "trace-wt-" + suffix + "-m", "completed_at": now}
	if remediate {
		mid["outcome"], mid["transitioned_to"] = "transitioned", "pbs_pgbackrest_pitr_remediate"
	}
	midRun := recordRun(t, "pbs_pgbackrest_pitr_triage", mid)
	runs := map[string]string{entry: "claude-haiku-4-5", midRun: "claude-haiku-4-5"}
	if remediate {
		rem := recordRun(t, "pbs_pgbackrest_pitr_remediate", map[string]any{"prior_run_id": midRun, "outcome": "resolved",
			"trace_id": "trace-wt-" + suffix + "-r", "completed_at": now})
		runs[rem] = "claude-sonnet-5-5"
	}
	for run, model := range runs {
		post(t, auditdAddr, "/v1/fleet/playbook-runs/"+run+"/usage", map[string]any{"model_vendor": "anthropic", "model_name": model,
			"agent_build": "v0.37.0-it", "llm_calls": 2, "input_tokens": 900, "output_tokens": 100, "usage_reported": true})
	}
	post(t, auditdAddr, "/v1/incidents", map[string]any{"trace_id": "trace-wt-" + suffix, "entry_run_id": entry, "series_id": "pbs_connection_triage",
		"origin": "real", "status": "resolved", "target_key": "prod-wt-" + suffix, "detected_at": time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)})
	return entry
}

// The chain-aware matching against the REAL gateway's reading of a chain: an entry triage that was the wrong playbook proposes the
// fault of the playbook that found it, when what remediated the incident says so, and the entry's own faults are shown as ruled out.
func TestIntegration_CaptureCommands_AWrongEntryTriageIsReadThroughTheRealGatewaysChain(t *testing.T) {
	entry := seedWrongTriageChain(t, true)
	gw := []string{"--gateway", gatewayAddr}

	code, out, errs := faulttestVault(t, append([]string{"capture", entry, "--dry-run"}, gw...)...)
	if code != 0 {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{
		"Path:       pbs_connection_triage → pbs_pgbackrest_pitr_triage → pbs_pgbackrest_pitr_remediate",
		"PROPOSED as a replay of the catalog fault db-pitr-dropped-table",
		"chain: the fault's diagnosis playbook is a LATER hop of the chain",
		"db-max-connections: ruled out, it is remediated by pbs_connection_remediate, which is nowhere in this incident's chain",
		"[fault] diagnosis: the diagnosis names the category",
		"claude-sonnet-5-5", // the remediation hop, from the real usage records
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run lacks %q:\n%s", want, out)
		}
	}

	// Proposed for real, it is stored as a chain-basis capture of the later hop's fault, with every hop of the chain.
	code, out, errs = faulttestVault(t, append([]string{"capture", entry, "--operator", "dana@example.com"}, gw...)...)
	id := captureID.FindString(out)
	if code != 0 || id == "" {
		t.Fatalf("capture: exit %d\n%s\n%s", code, out, errs)
	}
	got := get(t, gatewayAddr, "/api/v1/captures/"+id)
	if got["match_basis"] != "chain" || got["based_on"] != "db-pitr-dropped-table" || got["series_id"] != "pbs_connection_triage" || got["status"] != "proposed" {
		t.Errorf("stored capture = %v", got)
	}
	if hops, _ := got["hops"].([]any); len(hops) != 3 {
		t.Errorf("hops = %v, want the three runs of the chain", got["hops"])
	}
}

// With no remediation run there is nothing to check the entry's faults against, so they stand, and the output says so and lists
// the later hop's faults for the reviewer.
func TestIntegration_CaptureCommands_AChainThatNeverRemediatedCannotRuleTheEntrysFaultsOut(t *testing.T) {
	entry := seedWrongTriageChain(t, false)
	code, out, errs := faulttestVault(t, "capture", entry, "--dry-run", "--gateway", gatewayAddr)
	if code != 0 {
		t.Fatalf("dry run: exit %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{"Path:       pbs_connection_triage → pbs_pgbackrest_pitr_triage", "series: the fault's diagnosis playbook is the series that handled the incident",
		"never reached a remediation run", "went on past the entry triage", "db-pitr-dropped-table: matched as well (chain), not chosen"} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "ruled out, it is remediated by") {
		t.Errorf("nothing may be ruled out by a remediation that did not run:\n%s", out)
	}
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

	// Only a decided capture is exported: a proposal says who has to decide it first, and nothing is written.
	exportPath := filepath.Join(t.TempDir(), "proposed.yaml")
	if code, _, errs := faulttestVault(t, append([]string{"capture", "export", id, "--out", exportPath}, gw...)...); code != 1 || !strings.Contains(errs, "dba_lead decides it first") {
		t.Errorf("exporting a proposal: exit %d, stderr %q", code, errs)
	}
	if _, err := os.Stat(exportPath); err == nil {
		t.Error("a file was written for a capture that is only proposed")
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

	// An approved capture is exported with its own fault id and the approval's provenance, as a catalog the harness loads.
	code, out, errs = faulttestVault(t, append([]string{"capture", "export", id}, gw...)...)
	if code != 0 {
		t.Fatalf("export: exit %d\n%s\n%s", code, out, errs)
	}
	loaded, err := faultlib.LoadCatalogFromBytes([]byte(out), "custom")
	if err != nil || len(loaded.Failures) != 1 {
		t.Fatalf("the export is not a catalog the harness loads: %v\n%.400s", err, out)
	}
	f := loaded.Failures[0]
	if f.ID != "captured-"+id || f.Captured == nil || f.Captured.CaptureID != id || f.Captured.ApprovedBy != "alice@example.com" ||
		f.Captured.BasedOn != "db-pitr-dropped-table" || f.Captured.AuditEventID == "" || f.Captured.EntryRunID != entry || f.Impact != "data" {
		t.Errorf("exported fault = %+v / %+v", f, f.Captured)
	}
	var kinds []string
	for _, c := range f.Captured.Criteria {
		kinds = append(kinds, c.Source+":"+c.Kind)
	}
	if got := strings.Join(kinds, " "); !strings.Contains(got, "fault:diagnosis") || !strings.HasSuffix(got, "person:diagnosis") {
		t.Errorf("criteria = %s, want the fault's first and the approver's last", got)
	}
	// Written to a file, it merges with the built-in catalog the way a customer's own file does, and is never written over.
	path := filepath.Join(t.TempDir(), "captured.yaml")
	if code, outp, errs := faulttestVault(t, append([]string{"capture", "export", id, "--out", path}, gw...)...); code != 0 || !strings.Contains(outp, "--ids captured-"+id) {
		t.Fatalf("export --out: exit %d\n%s\n%s", code, outp, errs)
	}
	if merged, err := faultlib.LoadAndMergeCatalogs([]string{path}); err != nil {
		t.Errorf("the file does not merge with the built-in catalog: %v", err)
	} else {
		found := false
		for _, mf := range merged.Failures {
			found = found || (mf.ID == "captured-"+id && mf.Source == "custom")
		}
		if !found {
			t.Errorf("the exported fault is not in the merged catalog")
		}
	}
	if code, _, errs := faulttestVault(t, append([]string{"capture", "export", id, "--out", path}, gw...)...); code != 1 || !strings.Contains(errs, "not overwritten") {
		t.Errorf("exporting over an existing file: exit %d, stderr %q", code, errs)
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
