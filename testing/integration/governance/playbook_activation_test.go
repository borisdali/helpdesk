//go:build integration

package governance

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/identity"
)

// Activating a playbook version is a decision with consequences, and until v0.37 nothing on the server checked who made it or
// whether the judge had approved: the role checks and the verdict check were exercised only with a principal injected into a
// handler. These tests run the real gateway and the real auditd, in two stacks: one with a static identity provider enforcing
// (users, roles, API keys, as in production) and the default one with none. The properties that matter are only true end to end.

func randHex(t *testing.T) string {
	t.Helper()
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatalf("find free port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// identityStack is a gateway and an auditd with HELPDESK_IDENTITY_PROVIDER=static.
type identityStack struct {
	gateway, auditd string
	clientKey       string // a service account's key, as a script or a CLI presents
	gatewayKey      string // the gateway's own key to auditd, which only a service may record a drill with
}

func startIdentityStack(t *testing.T) *identityStack {
	t.Helper()
	gwKey, clientKey := "gw-"+randHex(t), "client-"+randHex(t)
	gwHash, err := identity.HashAPIKey(gwKey)
	if err != nil {
		t.Fatal(err)
	}
	clientHash, err := identity.HashAPIKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	users := filepath.Join(t.TempDir(), "users.yaml")
	yaml := fmt.Sprintf(`users:
  - id: alice@example.com
    roles: [dba_lead]
  - id: bob@example.com
    roles: [developer]
  - id: oncall@example.com
    roles: [oncall]
service_accounts:
  - id: gateway
    roles: [sre-automation]
    api_key_hash: %q
  - id: tester
    roles: [sre-automation]
    api_key_hash: %q
`, gwHash, clientHash)
	if err := os.WriteFile(users, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	strip := []string{"HELPDESK_IDENTITY_PROVIDER", "HELPDESK_USERS_FILE", "HELPDESK_JWT_JWKS_URL", "HELPDESK_JWT_ISSUER",
		"HELPDESK_JWT_AUDIENCE", "HELPDESK_JWT_ROLES_CLAIM", "HELPDESK_JWT_CACHE_TTL", "HELPDESK_MODEL_VENDOR", "HELPDESK_MODEL_NAME",
		"HELPDESK_API_KEY", "HELPDESK_AUDIT_URL", "HELPDESK_AUDIT_API_KEY", "HELPDESK_CLIENT_API_KEY"}

	auditdPort, gwPort := freePort(t), freePort(t)
	ad := exec.Command(auditdBin, "-listen", fmt.Sprintf(":%d", auditdPort), "-db", filepath.Join(t.TempDir(), "audit.db"),
		"-socket", fmt.Sprintf("/tmp/idstack-%s.sock", randHex(t)))
	ad.Env = append(envWithout(os.Environ(), strip...), "HELPDESK_IDENTITY_PROVIDER=static", "HELPDESK_USERS_FILE="+users)
	ad.Stderr = os.Stderr
	if err := ad.Start(); err != nil {
		t.Fatalf("start auditd: %v", err)
	}
	t.Cleanup(func() { ad.Process.Kill(); ad.Wait() }) //nolint:errcheck
	auditdURL := fmt.Sprintf("http://localhost:%d", auditdPort)
	if !waitForReady(auditdURL+"/health", 10*time.Second) {
		t.Fatal("auditd (static identity) did not become ready")
	}

	stub := newStubAgentServer()
	gw := exec.Command(gatewayBin)
	gw.Env = append(envWithout(os.Environ(), strip...),
		"HELPDESK_IDENTITY_PROVIDER=static", "HELPDESK_USERS_FILE="+users,
		fmt.Sprintf("HELPDESK_GATEWAY_ADDR=localhost:%d", gwPort), "HELPDESK_AGENT_URLS="+stub.URL,
		"HELPDESK_DISCOVERY_TIMEOUT=5s", "HELPDESK_AUDIT_URL="+auditdURL, "HELPDESK_AUDIT_API_KEY="+gwKey)
	gw.Stderr = os.Stderr
	if err := gw.Start(); err != nil {
		stub.Close()
		t.Fatalf("start gateway: %v", err)
	}
	t.Cleanup(func() { gw.Process.Kill(); gw.Wait() }) //nolint:errcheck
	gwURL := fmt.Sprintf("http://localhost:%d", gwPort)
	ready := waitForReady(gwURL+"/health", 15*time.Second)
	stub.Close() // discovery happens once, at start
	if !ready {
		t.Fatal("gateway (static identity) did not become ready")
	}
	return &identityStack{gateway: gwURL, auditd: auditdURL, clientKey: clientKey, gatewayKey: gwKey}
}

// do sends a request the way a client does: an API key, and X-User naming the person acting.
func (s *identityStack) do(t *testing.T, method, path, user string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, s.gateway+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+s.clientKey)
	if user != "" {
		req.Header.Set("X-User", user)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func (s *identityStack) newVersion(t *testing.T, series string) (id, seriesID string) {
	t.Helper()
	body := map[string]any{"name": "activation test " + randHex(t), "description": "d"}
	if series != "" {
		body["series_id"] = series
	}
	code, raw := s.do(t, http.MethodPost, "/api/v1/fleet/playbooks", "alice@example.com", body)
	if code != http.StatusCreated {
		t.Fatalf("create playbook = %d: %s", code, raw)
	}
	var pb audit.Playbook
	if err := json.Unmarshal(raw, &pb); err != nil {
		t.Fatal(err)
	}
	return pb.PlaybookID, pb.SeriesID
}

func activationEvents(t *testing.T, get func(path string) (int, []byte)) []audit.PlaybookActivation {
	t.Helper()
	code, raw := get("/api/v1/governance/events?event_type=playbook_activated&limit=100")
	if code != http.StatusOK {
		t.Fatalf("events = %d: %s", code, raw)
	}
	var evs []audit.Event
	if err := json.Unmarshal(raw, &evs); err != nil {
		t.Fatal(err)
	}
	var out []audit.PlaybookActivation
	for i := len(evs) - 1; i >= 0; i-- { // oldest first
		if evs[i].PlaybookActivation != nil {
			out = append(out, *evs[i].PlaybookActivation)
		}
	}
	return out
}

func TestIntegration_PlaybookActivation_WithAnIdentityProviderEnforcing(t *testing.T) {
	s := startIdentityStack(t)
	events := func() []audit.PlaybookActivation {
		return activationEvents(t, func(p string) (int, []byte) { return s.do(t, http.MethodGet, p, "alice@example.com", nil) })
	}
	_, series := s.newVersion(t, "") // the series' first version, which has no version number
	v2, _ := s.newVersion(t, series)
	v3, _ := s.newVersion(t, series)
	act := func(user, id string, body any) (int, string) {
		code, raw := s.do(t, http.MethodPost, "/api/v1/fleet/playbooks/"+id+"/activate", user, body)
		return code, string(raw)
	}

	// 1. A role is needed: a developer may not put a version live. Nothing is recorded.
	if code, body := act("bob@example.com", v2, map[string]any{"reason": "x"}); code != http.StatusForbidden {
		t.Errorf("a developer activating = %d %q, want 403", code, body)
	}
	// 2. A dba_lead may, but not a version nobody reviewed: the server says why.
	if code, body := act("alice@example.com", v2, map[string]any{"reason": "x"}); code != http.StatusConflict || !strings.Contains(body, "no judge verdict") {
		t.Errorf("an unreviewed version = %d %q, want 409 saying it has no judge verdict", code, body)
	}
	// 3. A name that is not a user is not a person: refused, and nothing activates.
	if code, body := act("nobody@example.com", v2, map[string]any{"reason": "x"}); code != http.StatusForbidden && code != http.StatusBadRequest {
		t.Errorf("an unknown name = %d %q, want a refusal", code, body)
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("%d activation event(s) after only refusals", len(got))
	}

	// 4. The waiver: on purpose, by a named dba_lead, and recorded as one.
	if code, body := act("alice@example.com", v2, map[string]any{"reason": "integration waiver", "force": true}); code != http.StatusOK {
		t.Fatalf("a waiver by a dba_lead = %d %q, want 200", code, body)
	}
	// 5. A version the judge approves goes with no waiver.
	if code, raw := s.do(t, http.MethodPost, "/api/v1/fleet/playbooks/"+v3+"/judge-verdict", "alice@example.com",
		map[string]any{"verdict": "APPROVE", "judge_model": "integration"}); code != http.StatusNoContent && code != http.StatusOK {
		t.Fatalf("recording a verdict = %d %s", code, raw)
	}
	if code, body := act("alice@example.com", v3, map[string]any{"reason": "reviewed"}); code != http.StatusOK {
		t.Fatalf("an approved version = %d %q", code, body)
	}

	got := events()
	if len(got) != 2 {
		t.Fatalf("%d activation event(s), want 2: %+v", len(got), got)
	}
	if w := got[0]; !w.Forced || w.By != "alice@example.com" || w.Unverified || w.PlaybookID != v2 || w.Reason != "integration waiver" || w.JudgeVerdict != "" {
		t.Errorf("the waiver's event = %+v, want forced, by alice (verified), with the reason and no verdict", w)
	}
	if a := got[1]; a.Forced || a.By != "alice@example.com" || a.Unverified || a.JudgeVerdict != "APPROVE" {
		t.Errorf("the reviewed activation's event = %+v, want not forced and by alice", a)
	}

	// 6. A rollback is open to oncall and not to a developer. (To v2: a rollback target needs a version number, and v1,
	// created with no series, has none.)
	rollback := func(user string) int {
		code, _ := s.do(t, http.MethodPost, "/api/v1/fleet/playbooks/"+v2+"/rollback", user, map[string]any{"reason": "back"})
		return code
	}
	if code := rollback("bob@example.com"); code != http.StatusForbidden {
		t.Errorf("a developer rolling back = %d, want 403", code)
	}
	if code := rollback("oncall@example.com"); code != http.StatusOK {
		t.Errorf("oncall rolling back = %d, want 200", code)
	}

	// 7. A customer can list them, and the waiver, through the command line.
	code, out, errs := faulttestVault(t, "playbook", "history", "--forced", "--gateway", s.gateway, "--api-key", s.clientKey)
	if code != 0 || !strings.Contains(out, "WAIVED") || !strings.Contains(out, "alice@example.com") || !strings.Contains(out, "integration waiver") ||
		strings.Contains(out, "reviewed") {
		t.Errorf("vault playbook history --forced: exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}
	// The older name does the same: it is one code path.
	code, out, errs = faulttestVault(t, "activations", "--gateway", s.gateway, "--api-key", s.clientKey)
	if code != 0 || !strings.Contains(out, "3 activation(s) read, 1 waived") || !strings.Contains(out, "rollback") {
		t.Errorf("vault activations (the older name): exit %d\nstdout: %s\nstderr: %s", code, out, errs)
	}

	// 8. The rest of the group reads the real playbooks, and each older name prints exactly what its verb does.
	for _, c := range []struct {
		what     string
		new, old []string
		want     []string // ids the output must contain
	}{
		// `list` shows series and versions, not ids; a version that was once live (v3) is no longer a draft.
		{"the active versions", []string{"playbook", "list"}, []string{"active"}, []string{series}},
		{"the drafts", []string{"playbook", "list", "--drafts"}, []string{"drafts"}, nil},
		{"a series' stored versions", []string{"playbook", "list", series}, []string{"history", series}, []string{v2, v3}},
	} {
		flags := []string{"--gateway", s.gateway, "--api-key", s.clientKey}
		cn, outN, errN := faulttestVault(t, append(append([]string{}, c.new...), flags...)...)
		co, outO, errO := faulttestVault(t, append(append([]string{}, c.old...), flags...)...)
		if cn != 0 || co != 0 || outN != outO {
			t.Errorf("%s: new exit %d, old exit %d, same output=%v\nnew: %s%s\nold: %s%s", c.what, cn, co, outN == outO, outN, errN, outO, errO)
			continue
		}
		for _, id := range c.want {
			if !strings.Contains(outN, id) {
				t.Errorf("%s: the output lacks %s:\n%s", c.what, id, outN)
			}
		}
	}
}

// With no identity provider enforcing, which is the default, a name is the caller's own word: a waiver is refused,
// and an activation of an approved version still works and is marked unverified.
func TestIntegration_PlaybookActivation_WithNoIdentityProviderAWaiverIsRefused(t *testing.T) {
	create := func(series string) (id, seriesID string) {
		body := map[string]any{"name": "activation none " + randHex(t), "description": "d"}
		if series != "" {
			body["series_id"] = series
		}
		resp := post(t, gatewayAddr, "/api/v1/fleet/playbooks", body)
		return resp["playbook_id"].(string), resp["series_id"].(string)
	}
	_, series := create("")
	draft, _ := create(series)
	code, body := postStatus(t, gatewayAddr, "/api/v1/fleet/playbooks/"+draft+"/activate", map[string]any{"reason": "x", "force": true})
	if code != http.StatusForbidden || !strings.Contains(body, "identity provider") {
		t.Errorf("a waiver with none enforcing = %d %q, want 403 saying an identity provider is needed", code, body)
	}
	post(t, gatewayAddr, "/api/v1/fleet/playbooks/"+draft+"/judge-verdict", map[string]any{"verdict": "APPROVE", "judge_model": "integration"})
	if code, body := postStatus(t, gatewayAddr, "/api/v1/fleet/playbooks/"+draft+"/activate", map[string]any{"reason": "reviewed"}); code != http.StatusOK {
		t.Fatalf("an approved version with none enforcing = %d %q", code, body)
	}
	var mine *audit.PlaybookActivation
	for _, a := range activationEvents(t, func(p string) (int, []byte) {
		resp, err := http.Get(gatewayAddr + p)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}) {
		if a.PlaybookID == draft {
			a := a
			mine = &a
		}
	}
	if mine == nil || !mine.Unverified || mine.Forced {
		t.Errorf("event = %+v, want one for the draft, unverified and not forced", mine)
	}
}
