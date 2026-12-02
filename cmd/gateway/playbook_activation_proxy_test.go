package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The activate, rollback and cert-cost routes are proxies to auditd. What matters is what
// reaches it (path, body, the caller's X-User, the query string) and what comes back (status
// and body, a refusal included): auditd's refusal is the product's answer, so the gateway
// must not turn it into something else.
type seenRequest struct {
	method, path, query, body, user string
}

func proxyHarness(t *testing.T, status int, reply string) (*http.ServeMux, *seenRequest) {
	t.Helper()
	seen := &seenRequest{}
	auditSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*seen = seenRequest{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, body: string(b), user: r.Header.Get("X-User")}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(reply)) //nolint:errcheck
	}))
	t.Cleanup(auditSrv.Close)
	gw := &Gateway{auditURL: auditSrv.URL}
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	return mux, seen
}

func TestProxy_ActivateForwardsTheReasonAndTheCaller(t *testing.T) {
	mux, seen := proxyHarness(t, http.StatusOK, `{"playbook_id":"pb_new","is_active":true}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/playbooks/pb_new/activate", strings.NewReader(`{"reason":"adds the lock check"}`))
	req.Header.Set("X-User", "alice@example.com")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if seen.method != http.MethodPost || seen.path != "/v1/fleet/playbooks/pb_new/activate" {
		t.Errorf("auditd saw %s %s", seen.method, seen.path)
	}
	if seen.body != `{"reason":"adds the lock check"}` {
		t.Errorf("the reason did not reach auditd: %q", seen.body)
	}
	if seen.user != "alice@example.com" {
		t.Errorf("X-User reaching auditd = %q: the audit event would not say who", seen.user)
	}
}

func TestProxy_RollbackForwardsAndPassesRefusalsThrough(t *testing.T) {
	cases := []struct {
		name   string
		status int
		reply  string
		body   string
	}{
		{"success", http.StatusOK, `{"playbook_id":"pb_sys","is_active":true}`, `{"reason":"1.6 was slower"}`},
		{"already active", http.StatusConflict, "that version is already the active one", `{"reason":"again"}`},
		{"no reason", http.StatusBadRequest, `a reason is required to roll back: {"reason": "..."}`, `{}`},
		{"unknown version", http.StatusNotFound, "playbook not found", `{"reason":"x"}`},
	}
	for _, tc := range cases {
		mux, seen := proxyHarness(t, tc.status, tc.reply)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/fleet/playbooks/pb_sys/rollback", strings.NewReader(tc.body))
		req.Header.Set("X-User", "bob@example.com")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)

		if rec.Code != tc.status {
			t.Errorf("%s: status = %d, want auditd's %d", tc.name, rec.Code, tc.status)
		}
		if !strings.Contains(rec.Body.String(), strings.TrimSpace(tc.reply)[:12]) {
			t.Errorf("%s: body = %q, want auditd's answer %q", tc.name, rec.Body.String(), tc.reply)
		}
		if seen.path != "/v1/fleet/playbooks/pb_sys/rollback" || seen.body != tc.body || seen.user != "bob@example.com" {
			t.Errorf("%s: auditd saw path %q body %q user %q", tc.name, seen.path, seen.body, seen.user)
		}
	}
}

func TestProxy_CertCostForwardsTheModel(t *testing.T) {
	mux, seen := proxyHarness(t, http.StatusOK, `{"costs":[]}`)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/fleet/fault-stability/db-idle-in-transaction::hop:pbs_connection_remediate/cost?diagnosis_model=claude-haiku-4-5&limit=3", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got %d: %s", rec.Code, rec.Body.String())
	}
	if seen.method != http.MethodGet || seen.path != "/v1/fleet/fault-stability/db-idle-in-transaction::hop:pbs_connection_remediate/cost" {
		t.Errorf("auditd saw %s %s: a hop cert's ID must survive the proxy", seen.method, seen.path)
	}
	if seen.query != "diagnosis_model=claude-haiku-4-5&limit=3" {
		t.Errorf("query = %q: without the model auditd answers 400", seen.query)
	}
}
