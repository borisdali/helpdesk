//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// These run the activation, rollback and certification-cost routes through the real
// gateway and auditd: the proxying, the X-User header reaching the audit event, and the
// stores behind them. No LLM is involved. They need the compose stack (make e2e).

// activationEvents returns the playbook_activation payloads of the playbook_activated
// events auditd holds for a playbook since a time, oldest first.
func activationEvents(t *testing.T, cfg *Config, since time.Time, playbookID string) []map[string]any {
	t.Helper()
	path := fmt.Sprintf("/v1/events?event_type=playbook_activated&since=%s", url.QueryEscape(since.UTC().Format(time.RFC3339)))
	events := auditdGetList(t, cfg.AuditdURL, path)
	var out []map[string]any
	for i := len(events) - 1; i >= 0; i-- { // the query is newest first
		a, _ := events[i]["playbook_activation"].(map[string]any)
		if a != nil && a["playbook_id"] == playbookID {
			out = append(out, a)
		}
	}
	return out
}

func requireStack(t *testing.T) (*Config, *GatewayClient) {
	t.Helper()
	cfg := LoadConfig()
	if !IsGatewayReachable(cfg.GatewayURL) {
		t.Skipf("gateway not reachable at %s", cfg.GatewayURL)
	}
	if !isAuditdReachable(cfg.AuditdURL) {
		t.Skipf("auditd not reachable at %s", cfg.AuditdURL)
	}
	return cfg, NewGatewayClient(cfg.GatewayURL)
}

func createVersion(t *testing.T, client *GatewayClient, series, version string, active bool) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pb, err := client.PlaybookCreate(ctx, map[string]any{
		"name": "e2e activation " + version, "description": "created by the activation e2e test",
		"series_id": series, "version": version, "is_active": active, "source": "manual", "execution_mode": "agent",
	})
	if err != nil {
		t.Fatalf("create %s %s: %v", series, version, err)
	}
	id, _ := pb["playbook_id"].(string)
	if id == "" {
		t.Fatalf("create %s %s: no playbook_id in %v", series, version, pb)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		client.PlaybookDelete(c, id) //nolint:errcheck // best effort: an active or already removed version is not an error here
	})
	return id
}

// Activating a draft through the gateway leaves a playbook_activated event that says who,
// why, and which version it replaced: the X-User header must survive the proxy.
func TestPlaybookActivation_RecordsWhoWhyAndWhatItReplaced(t *testing.T) {
	cfg, client := requireStack(t)
	series := fmt.Sprintf("pbs_e2e_activation_%d", time.Now().UnixNano())
	since := time.Now().UTC().Add(-2 * time.Second)

	a := createVersion(t, client, series, "1.0", true)
	b := createVersion(t, client, series, "1.1", false)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code, _, body, err := client.PlaybookActivateReason(ctx, b, "adds the lock check")
	if err != nil || code != http.StatusOK {
		t.Fatalf("activate: status %d, %v: %s", code, err, body)
	}

	events := activationEvents(t, cfg, since, b)
	if len(events) != 1 {
		t.Fatalf("playbook_activated events for %s = %d, want 1", b, len(events))
	}
	e := events[0]
	if e["kind"] != "activate" || e["series_id"] != series || e["version"] != "1.1" ||
		e["previous_playbook_id"] != a || e["previous_version"] != "1.0" || e["reason"] != "adds the lock check" {
		t.Errorf("activation event = %v", e)
	}
	if cfg.GatewayUser != "" && e["by"] != cfg.GatewayUser {
		t.Errorf("by = %v, want the caller %q: the X-User header did not reach the audit event", e["by"], cfg.GatewayUser)
	}
}

// Rollback puts the shipped version back, which activate refuses; it needs a reason, is a
// conflict when the version is already active, and records itself. A system series is
// used (one no other e2e test touches) and restored whatever happens.
func TestPlaybookRollback_PutsBackTheSystemVersion(t *testing.T) {
	cfg, client := requireStack(t)
	const series = "pbs_cache_miss_triage"
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	since := time.Now().UTC().Add(-2 * time.Second)

	versions, err := client.PlaybookList(ctx, "series_id="+series+"&active_only=false&include_system=true")
	if err != nil {
		t.Fatalf("list %s: %v", series, err)
	}
	var system string
	for _, v := range versions {
		if sys, _ := v["is_system"].(bool); sys {
			if active, _ := v["is_active"].(bool); active || system == "" {
				system, _ = v["playbook_id"].(string)
			}
		}
	}
	if system == "" {
		t.Skipf("no system version of %s on this stack", series)
	}
	// Whatever happens, leave the series on its shipped version.
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		client.PlaybookRollback(c, system, "e2e cleanup") //nolint:errcheck
	})

	draft := createVersion(t, client, series, "99.1", false)
	if code, _, body, err := client.PlaybookActivateReason(ctx, draft, "e2e: move the series off its shipped version"); err != nil || code != http.StatusOK {
		t.Fatalf("activate the draft: %d %v %s", code, err, body)
	}

	// activate still refuses a system version, and says what to use instead.
	code, _, body, err := client.PlaybookActivateReason(ctx, system, "")
	if err != nil {
		t.Fatal(err)
	}
	if code != http.StatusBadRequest || !strings.Contains(body, "rollback") {
		t.Errorf("activate of a system version = %d %q, want 400 pointing to rollback", code, body)
	}

	// A rollback needs a reason.
	if code, _, body, _ := client.PlaybookRollback(ctx, system, ""); code != http.StatusBadRequest || !strings.Contains(body, "reason") {
		t.Errorf("rollback with no reason = %d %q, want 400 asking for one", code, body)
	}

	code, got, body, err := client.PlaybookRollback(ctx, system, "99.1 added a step and no gain")
	if err != nil || code != http.StatusOK {
		t.Fatalf("rollback: %d %v %s", code, err, body)
	}
	if active, _ := got["is_active"].(bool); !active || got["playbook_id"] != system {
		t.Errorf("rollback returned %v, want the system version active", got)
	}

	// Already active: a conflict, not a second event.
	if code, _, body, _ := client.PlaybookRollback(ctx, system, "again"); code != http.StatusConflict {
		t.Errorf("rollback to the active version = %d %q, want 409", code, body)
	}

	events := activationEvents(t, cfg, since, system)
	if len(events) != 1 {
		t.Fatalf("playbook_activated events for the system version = %d, want 1", len(events))
	}
	e := events[0]
	if e["kind"] != "rollback" || e["source"] != "system" || e["previous_playbook_id"] != draft || e["previous_version"] != "99.1" ||
		e["reason"] != "99.1 added a step and no gain" {
		t.Errorf("rollback event = %v", e)
	}
	if cfg.GatewayUser != "" && e["by"] != cfg.GatewayUser {
		t.Errorf("by = %v, want %q", e["by"], cfg.GatewayUser)
	}
}

// A cert posted through the gateway is followed by what its batch cost, measured on the
// runs of the cert's playbook version, and the cost is read back through the gateway.
func TestFaultStabilityCost_ThroughTheGateway(t *testing.T) {
	cfg, client := requireStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	series := fmt.Sprintf("pbs_e2e_cost_%d", time.Now().UnixNano())
	pb := createVersion(t, client, series, "1.0", true)
	base := time.Now().UTC().Add(-10 * time.Minute)

	// Two runs of the version: 4 steps in 40s, 6 steps in 60s.
	for i, spec := range []struct {
		steps int
		took  time.Duration
	}{{4, 40 * time.Second}, {6, 60 * time.Second}} {
		runID := fmt.Sprintf("plr_e2ecost_%d_%d", time.Now().UnixNano(), i)
		started := base.Add(time.Duration(i) * time.Minute)
		if _, code := auditdPostStatus(t, cfg.AuditdURL, "/v1/fleet/playbooks/"+pb+"/runs", map[string]any{
			"run_id": runID, "series_id": series, "outcome": "resolved", "operator": "e2e",
			"started_at": started.Format(time.RFC3339Nano), "completed_at": started.Add(spec.took).Format(time.RFC3339Nano),
		}); code != http.StatusCreated {
			t.Fatalf("record run: HTTP %d", code)
		}
		for s := 0; s < spec.steps; s++ {
			if _, code := auditdPostStatus(t, cfg.AuditdURL, "/v1/fleet/playbook-runs/"+runID+"/steps", map[string]any{
				"agent": "e2e", "tool": "get_active_connections",
			}); code != http.StatusCreated && code != http.StatusOK {
				t.Fatalf("record step: HTTP %d", code)
			}
		}
	}

	faultID := fmt.Sprintf("e2e-cost-fault-%d", time.Now().UnixNano())
	model := "e2e-model"
	code, err := client.FaultStabilityUpsert(ctx, map[string]any{
		"fault_id": faultID, "diagnosis_model": model, "playbook_series_id": series, "n_runs": 2,
		"pass_rate": 1.0, "is_stable": true, "playbook_id": pb, "playbook_version": "1.0",
	})
	if err != nil || code != http.StatusOK {
		t.Fatalf("upsert cert: %d %v", code, err)
	}

	costs, err := client.FaultStabilityCost(ctx, faultID, model)
	if err != nil {
		t.Fatalf("cost: %v", err)
	}
	if len(costs) != 1 {
		t.Fatalf("cost rows = %d, want 1: %v", len(costs), costs)
	}
	c := costs[0]
	if c["playbook_version"] != "1.0" || c["playbook_series_id"] != series || c["runs"] != float64(2) {
		t.Errorf("cost row = %v", c)
	}
	if steps, _ := c["avg_steps"].(float64); steps != 5 {
		t.Errorf("avg_steps = %v, want 5", c["avg_steps"])
	}
	if secs, _ := c["avg_work_secs"].(float64); secs < 49 || secs > 51 {
		t.Errorf("avg_work_secs = %v, want 50", c["avg_work_secs"])
	}

	// A cert with no playbook id (an older client) is stored and records no cost.
	other := faultID + "-nover"
	if code, err := client.FaultStabilityUpsert(ctx, map[string]any{"fault_id": other, "diagnosis_model": model, "n_runs": 1}); err != nil || code != http.StatusOK {
		t.Fatalf("upsert cert without a version: %d %v", code, err)
	}
	if none, err := client.FaultStabilityCost(ctx, other, model); err != nil || len(none) != 0 {
		t.Errorf("a cert with no playbook id recorded a cost: %v %v", none, err)
	}
}
