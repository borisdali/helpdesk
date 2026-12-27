package authz

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/identity"
)

// ── helpers ───────────────────────────────────────────────────────────────────

func anonPrincipal() identity.ResolvedPrincipal {
	return identity.ResolvedPrincipal{AuthMethod: "header", UserID: "anon"}
}

func authedPrincipal(roles ...string) identity.ResolvedPrincipal {
	return identity.ResolvedPrincipal{AuthMethod: "api_key", UserID: "alice@example.com", Roles: roles}
}

func servicePrincipal(name string, roles ...string) identity.ResolvedPrincipal {
	return identity.ResolvedPrincipal{AuthMethod: "api_key", Service: name, Roles: roles}
}

func adminPrincipal() identity.ResolvedPrincipal {
	return authedPrincipal("admin")
}

// ── Authorize() ───────────────────────────────────────────────────────────────

func TestAuthorize_NonEnforcing(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, false)

	cases := []struct {
		pattern   string
		principal identity.ResolvedPrincipal
	}{
		{"POST /api/v1/fleet/jobs", anonPrincipal()},
		{"POST /api/v1/db/{tool}", anonPrincipal()},
		{"GET /api/v1/query", anonPrincipal()},
		{"totally unknown", anonPrincipal()},
	}
	for _, tc := range cases {
		if err := a.Authorize(tc.pattern, tc.principal); err != nil {
			t.Errorf("non-enforcing Authorize(%q) = %v, want nil", tc.pattern, err)
		}
	}
}

func TestAuthorize_AllowAnonymous(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	routes := []string{
		"GET /health",
		"GET /api/v1/agents",
		"GET /api/v1/tools",
		"GET /api/v1/tools/{toolName}",
	}
	for _, pattern := range routes {
		if err := a.Authorize(pattern, anonPrincipal()); err != nil {
			t.Errorf("AllowAnonymous Authorize(%q, anon) = %v, want nil", pattern, err)
		}
		if err := a.Authorize(pattern, authedPrincipal("dba")); err != nil {
			t.Errorf("AllowAnonymous Authorize(%q, authed) = %v, want nil", pattern, err)
		}
	}
}

func TestAuthorize_RequireAuth_Anonymous(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	routes := []string{
		"POST /api/v1/query",
		"GET /api/v1/governance",
		"GET /api/v1/fleet/jobs",
	}
	for _, pattern := range routes {
		err := a.Authorize(pattern, anonPrincipal())
		if !errors.Is(err, ErrUnauthorized) {
			t.Errorf("Authorize(%q, anon) = %v, want ErrUnauthorized", pattern, err)
		}
	}
}

func TestAuthorize_RequireAuth_AnyRole(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	for _, p := range []identity.ResolvedPrincipal{
		authedPrincipal(),           // no roles
		authedPrincipal("readonly"), // arbitrary role
		authedPrincipal("dba"),
	} {
		if err := a.Authorize("POST /api/v1/query", p); err != nil {
			t.Errorf("Authorize(query, %v) = %v, want nil", p.Roles, err)
		}
	}
}

func TestAuthorize_RequireRoles_WrongRole(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	cases := []struct {
		pattern string
		p       identity.ResolvedPrincipal
	}{
		{"POST /api/v1/db/{tool}", authedPrincipal("readonly")},
		{"POST /api/v1/db/{tool}", authedPrincipal("fleet-operator")},
		{"POST /api/v1/k8s/{tool}", authedPrincipal("dba")},
		{"POST /api/v1/fleet/jobs", authedPrincipal("dba", "sre")},
	}
	for _, tc := range cases {
		err := a.Authorize(tc.pattern, tc.p)
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("Authorize(%q, roles=%v) = %v, want ErrForbidden", tc.pattern, tc.p.Roles, err)
		}
	}
}

func TestAuthorize_RequireRoles_MatchingRole(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	cases := []struct {
		pattern string
		p       identity.ResolvedPrincipal
	}{
		{"POST /api/v1/db/{tool}", authedPrincipal("dba")},
		{"POST /api/v1/db/{tool}", authedPrincipal("sre")},
		{"POST /api/v1/db/{tool}", authedPrincipal("oncall")},
		{"POST /api/v1/db/{tool}", servicePrincipal("srebot", "sre-automation")},
		{"POST /api/v1/k8s/{tool}", authedPrincipal("sre")},
		{"POST /api/v1/fleet/jobs", authedPrincipal("fleet-operator")},
	}
	for _, tc := range cases {
		if err := a.Authorize(tc.pattern, tc.p); err != nil {
			t.Errorf("Authorize(%q, roles=%v) = %v, want nil", tc.pattern, tc.p.Roles, err)
		}
	}
}

func TestAuthorize_AdminBypass(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	// Admin passes all role-required routes.
	for _, pattern := range []string{
		"POST /api/v1/db/{tool}",
		"POST /api/v1/k8s/{tool}",
		"POST /api/v1/fleet/jobs",
		"POST /api/v1/query",
	} {
		if err := a.Authorize(pattern, adminPrincipal()); err != nil {
			t.Errorf("admin Authorize(%q) = %v, want nil", pattern, err)
		}
	}
}

func TestAuthorize_AdminBypass_Disabled(t *testing.T) {
	// Custom table with AdminBypass: false.
	perms := map[string]Permission{
		"POST /secret": {RequireRoles: []string{"superuser"}, AdminBypass: false},
	}
	a := NewAuthorizer(perms, true)
	err := a.Authorize("POST /secret", adminPrincipal())
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("admin with AdminBypass=false should get ErrForbidden, got %v", err)
	}
}

func TestAuthorize_ServiceOnly_HumanRejected(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	for _, p := range []identity.ResolvedPrincipal{
		authedPrincipal("dba"),
		authedPrincipal("sre"),
		authedPrincipal(),
	} {
		err := a.Authorize("POST /v1/events", p)
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("ServiceOnly Authorize(POST /v1/events, human %v) = %v, want ErrForbidden", p.Roles, err)
		}
	}
}

func TestAuthorize_ServiceOnly_ServicePasses(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	serviceRoutes := []string{
		"POST /v1/events",
		"POST /v1/approvals",
		"POST /v1/governance/check",
		"POST /v1/fleet/jobs",
	}
	svc := servicePrincipal("srebot")
	for _, pattern := range serviceRoutes {
		if err := a.Authorize(pattern, svc); err != nil {
			t.Errorf("ServiceOnly Authorize(%q, service) = %v, want nil", pattern, err)
		}
	}
}

func TestAuthorize_ServiceOnly_AdminHumanBypasses(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)
	// Human with admin role and AdminBypass=true on service-only route.
	if err := a.Authorize("POST /v1/events", adminPrincipal()); err != nil {
		t.Errorf("admin human on ServiceOnly route = %v, want nil (AdminBypass)", err)
	}
}

func TestAuthorize_Incidents_CreateIsServiceOnly(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	for _, p := range []identity.ResolvedPrincipal{
		authedPrincipal("dba"),
		authedPrincipal("sre"),
		authedPrincipal(),
	} {
		err := a.Authorize("POST /v1/incidents", p)
		if !errors.Is(err, ErrForbidden) {
			t.Errorf("Authorize(POST /v1/incidents, human %v) = %v, want ErrForbidden", p.Roles, err)
		}
	}

	if err := a.Authorize("POST /v1/incidents", servicePrincipal("gateway")); err != nil {
		t.Errorf("Authorize(POST /v1/incidents, service) = %v, want nil", err)
	}
	if err := a.Authorize("POST /v1/incidents", adminPrincipal()); err != nil {
		t.Errorf("Authorize(POST /v1/incidents, admin human) = %v, want nil (AdminBypass)", err)
	}
}

// Anyone who is authenticated may propose a capture and read them; deciding one takes dba_lead (or admin), on the gateway and on
// auditd alike, so a caller without the role is turned away at both doors.
func TestAuthorize_Captures_ProposeAndReadAreOpenButDecidingTakesDbaLead(t *testing.T) {
	for name, perms := range map[string]map[string]Permission{"auditd": DefaultAuditdPermissions, "gateway": DefaultGatewayPermissions} {
		prefix := "/v1"
		if name == "gateway" {
			prefix = "/api/v1"
		}
		a := NewAuthorizer(perms, true)
		for _, route := range []string{"POST " + prefix + "/captures", "GET " + prefix + "/captures", "GET " + prefix + "/captures/{captureID}"} {
			for _, p := range []identity.ResolvedPrincipal{authedPrincipal(), authedPrincipal("sre"), authedPrincipal("dba_lead")} {
				if err := a.Authorize(route, p); err != nil {
					t.Errorf("%s: Authorize(%s, %v) = %v, want nil", name, route, p.Roles, err)
				}
			}
			if err := a.Authorize(route, anonPrincipal()); err == nil {
				t.Errorf("%s: Authorize(%s, anonymous) = nil, want a refusal", name, route)
			}
		}
		for _, verb := range []string{"approve", "reject"} {
			route := "POST " + prefix + "/captures/{captureID}/" + verb
			for _, p := range []identity.ResolvedPrincipal{authedPrincipal(), authedPrincipal("dba"), authedPrincipal("sre"), authedPrincipal("oncall")} {
				if err := a.Authorize(route, p); !errors.Is(err, ErrForbidden) {
					t.Errorf("%s: Authorize(%s, %v) = %v, want ErrForbidden: only dba_lead decides", name, route, p.Roles, err)
				}
			}
			for _, p := range []identity.ResolvedPrincipal{authedPrincipal("dba_lead"), adminPrincipal()} {
				if err := a.Authorize(route, p); err != nil {
					t.Errorf("%s: Authorize(%s, %v) = %v, want nil", name, route, p.Roles, err)
				}
			}
		}
	}
}

// An exercise is recorded by the gateway's service account on behalf of the caller, never by a person straight at auditd: the
// recorder named on it is the one the gateway verified. Reads are open to any authenticated user.
func TestAuthorize_Exercises_RecordIsServiceOnlyAndReadsAreOpen(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	for _, p := range []identity.ResolvedPrincipal{authedPrincipal("dba"), authedPrincipal("sre"), authedPrincipal()} {
		if err := a.Authorize("POST /v1/exercises", p); !errors.Is(err, ErrForbidden) {
			t.Errorf("Authorize(POST /v1/exercises, human %v) = %v, want ErrForbidden", p.Roles, err)
		}
		for _, read := range []string{"GET /v1/exercises", "GET /v1/exercises/{exerciseID}"} {
			if err := a.Authorize(read, p); err != nil {
				t.Errorf("Authorize(%s, human %v) = %v, want nil", read, p.Roles, err)
			}
		}
	}
	if err := a.Authorize("POST /v1/exercises", servicePrincipal("gateway")); err != nil {
		t.Errorf("Authorize(POST /v1/exercises, service) = %v, want nil", err)
	}

	// The gateway side is open to any authenticated user, and to nobody who is not.
	g := NewAuthorizer(DefaultGatewayPermissions, true)
	for _, route := range []string{"POST /api/v1/exercises", "GET /api/v1/exercises", "GET /api/v1/exercises/{id}"} {
		if err := g.Authorize(route, authedPrincipal()); err != nil {
			t.Errorf("Authorize(%s, authenticated) = %v, want nil", route, err)
		}
		if err := g.Authorize(route, anonPrincipal()); err == nil {
			t.Errorf("Authorize(%s, anonymous) = nil, want a refusal", route)
		}
	}
}

// What a run used and what ran it is reported by the gateway's service account for the hop an agent ran, never by a person at
// auditd: nobody can put a model or a token count on a run by hand. Reads are open to any authenticated user.
func TestAuthorize_RunUsage_ReportIsServiceOnlyAndReadsAreOpen(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)
	for _, p := range []identity.ResolvedPrincipal{authedPrincipal("dba"), authedPrincipal("sre"), authedPrincipal()} {
		if err := a.Authorize("POST /v1/fleet/playbook-runs/{runID}/usage", p); !errors.Is(err, ErrForbidden) {
			t.Errorf("Authorize(POST usage, human %v) = %v, want ErrForbidden", p.Roles, err)
		}
		if err := a.Authorize("GET /v1/fleet/playbook-runs/{runID}/usage", p); err != nil {
			t.Errorf("Authorize(GET usage, human %v) = %v, want nil", p.Roles, err)
		}
	}
	if err := a.Authorize("POST /v1/fleet/playbook-runs/{runID}/usage", servicePrincipal("gateway")); err != nil {
		t.Errorf("Authorize(POST usage, service) = %v, want nil", err)
	}
	g := NewAuthorizer(DefaultGatewayPermissions, true)
	if err := g.Authorize("GET /api/v1/fleet/playbook-runs/{runID}/usage", authedPrincipal()); err != nil {
		t.Errorf("gateway GET usage, authenticated = %v", err)
	}
	if err := g.Authorize("GET /api/v1/fleet/playbook-runs/{runID}/usage", anonPrincipal()); err == nil {
		t.Error("gateway GET usage, anonymous = nil, want a refusal")
	}
}

func TestAuthorize_Incidents_ReadsAndUpdatesOpenToAnyAuthenticatedUser(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	routes := []string{
		"PATCH /v1/incidents/{incidentID}",
		"GET /v1/incidents/{incidentID}",
		"GET /v1/incidents/by-run/{runID}",
		"GET /v1/incidents/by-trace/{traceID}",
		"GET /v1/incidents",
	}
	for _, pattern := range routes {
		if err := a.Authorize(pattern, authedPrincipal()); err != nil {
			t.Errorf("Authorize(%q, authenticated no-role human) = %v, want nil", pattern, err)
		}
		if err := a.Authorize(pattern, anonPrincipal()); !errors.Is(err, ErrUnauthorized) {
			t.Errorf("Authorize(%q, anonymous) = %v, want ErrUnauthorized", pattern, err)
		}
	}
}

func TestAuthorize_UnknownRoute_Anonymous(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	err := a.Authorize("GET /not-a-real-route", anonPrincipal())
	if !errors.Is(err, ErrUnauthorized) {
		t.Errorf("unknown route + anon = %v, want ErrUnauthorized (fail-closed)", err)
	}
}

func TestAuthorize_UnknownRoute_Authenticated(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	// Authenticated users pass unknown routes; the mux returns 404.
	if err := a.Authorize("GET /not-a-real-route", authedPrincipal("dba")); err != nil {
		t.Errorf("unknown route + authed = %v, want nil", err)
	}
}

// ── Require() ─────────────────────────────────────────────────────────────────

func TestRequire_NonEnforcing(t *testing.T) {
	a := NewAuthorizer(nil, false)
	if err := a.Require(anonPrincipal(), "dba"); err != nil {
		t.Errorf("non-enforcing Require = %v, want nil", err)
	}
}

func TestRequire_Admin(t *testing.T) {
	a := NewAuthorizer(nil, true)
	if err := a.Require(adminPrincipal(), "dba", "sre"); err != nil {
		t.Errorf("admin Require = %v, want nil", err)
	}
}

func TestRequire_MatchingRole(t *testing.T) {
	a := NewAuthorizer(nil, true)
	if err := a.Require(authedPrincipal("dba"), "dba", "sre"); err != nil {
		t.Errorf("Require(dba) with roles=[dba,sre] = %v, want nil", err)
	}
}

func TestRequire_WrongRole(t *testing.T) {
	a := NewAuthorizer(nil, true)
	err := a.Require(authedPrincipal("developer"), "dba", "sre")
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("Require(developer) with roles=[dba,sre] = %v, want ErrForbidden", err)
	}
}

func TestRequire_EmptyRoles(t *testing.T) {
	a := NewAuthorizer(nil, true)
	err := a.Require(authedPrincipal("dba"))
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("Require with empty roles list = %v, want ErrForbidden", err)
	}
}

// ── Middleware ─────────────────────────────────────────────────────────────────

// fakeProvider is a test identity provider that always returns the given principal.
type fakeProvider struct {
	principal identity.ResolvedPrincipal
	err       error
}

func (f *fakeProvider) Resolve(_ *http.Request) (identity.ResolvedPrincipal, error) {
	return f.principal, f.err
}

// makeTestRequest builds a fake request whose Pattern field is set (simulating
// Go 1.22 ServeMux matched pattern).
func makeTestRequest(method, path, pattern string) *http.Request {
	r := httptest.NewRequest(method, path, nil)
	// Set r.Pattern by routing through a real ServeMux.
	mux := http.NewServeMux()
	var captured *http.Request
	mux.HandleFunc(pattern, func(_ http.ResponseWriter, req *http.Request) {
		captured = req
	})
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if captured == nil {
		// Pattern didn't match; return the original request with empty Pattern.
		return r
	}
	return captured
}

func TestMiddleware_ProviderError_ProtectedRoute_Returns401(t *testing.T) {
	// Bad credential on a protected route → 401 (from Authorize, not from Resolve).
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	provider := &fakeProvider{err: errors.New("bad token")}

	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { nextCalled = true })

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("POST", "/api/v1/query", "POST /api/v1/query")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if nextCalled {
		t.Error("next should not be called when auth fails on a protected route")
	}
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestMiddleware_ProviderError_PublicRoute_PassesThrough(t *testing.T) {
	// Bad credential on an AllowAnonymous route → falls through as anonymous → 200.
	// This is the probe-startup scenario: agent sends a wrong API key to
	// GET /v1/governance/info (AllowAnonymous) and should still get a valid response.
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	provider := &fakeProvider{err: errors.New("invalid API key")}

	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { nextCalled = true })

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("GET", "/health", "GET /health")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if !nextCalled {
		t.Error("next should be called: bad credential on AllowAnonymous route should fall through as anonymous")
	}
	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
}

func TestMiddleware_Unauthorized(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	provider := &fakeProvider{principal: anonPrincipal()}

	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { nextCalled = true })

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("POST", "/api/v1/query", "POST /api/v1/query")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if nextCalled {
		t.Error("next should not be called for anonymous on auth-required route")
	}
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", w.Code)
	}
}

func TestMiddleware_Forbidden(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	// User with "developer" role trying fleet-operator endpoint.
	provider := &fakeProvider{principal: authedPrincipal("developer")}

	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { nextCalled = true })

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("POST", "/api/v1/fleet/jobs", "POST /api/v1/fleet/jobs")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if nextCalled {
		t.Error("next should not be called when role check fails")
	}
	if w.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", w.Code)
	}
}

func TestMiddleware_Pass_PrincipalInContext(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	p := authedPrincipal("fleet-operator")
	provider := &fakeProvider{principal: p}

	var gotPrincipal identity.ResolvedPrincipal
	next := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		gotPrincipal = PrincipalFromContext(r.Context())
	})

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("POST", "/api/v1/fleet/jobs", "POST /api/v1/fleet/jobs")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if w.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", w.Code)
	}
	if gotPrincipal.UserID != p.UserID {
		t.Errorf("principal in context: UserID=%q, want %q", gotPrincipal.UserID, p.UserID)
	}
}

func TestMiddleware_PublicRoute_PassesAnonymous(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	provider := &fakeProvider{principal: anonPrincipal()}

	nextCalled := false
	next := http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) { nextCalled = true })

	handler := a.Middleware(provider)(next)
	r := makeTestRequest("GET", "/health", "GET /health")
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)

	if !nextCalled {
		t.Error("next should be called for public route with anonymous caller")
	}
}

// ── Completeness tests ─────────────────────────────────────────────────────────
// These verify that every registered route pattern has an entry in the
// permission table and vice-versa. Catches drift when routes are added or
// removed without updating the tables.

// gatewayRoutes is the authoritative list of patterns registered in
// Gateway.RegisterRoutes (cmd/gateway/gateway.go).
var gatewayRoutes = []string{
	"GET /health",
	"GET /api/v1/agents",
	"GET /api/v1/tools",
	"GET /api/v1/tools/{toolName}",
	"POST /api/v1/query",
	"POST /api/v1/incidents",
	"GET /api/v1/incidents",
	"GET /api/v1/incidents/{runID}",
	"POST /api/v1/db/{tool}",
	"POST /api/v1/k8s/{tool}",
	"POST /api/v1/research",
	"GET /api/v1/infrastructure",
	"GET /api/v1/databases",
	"GET /api/v1/availability-ledger",
	"POST /api/v1/drills",
	"GET /api/v1/drills",
	"GET /api/v1/drills/{id}",
	"POST /api/v1/exercises",
	"GET /api/v1/exercises",
	"GET /api/v1/exercises/{id}",
	"POST /api/v1/captures",
	"GET /api/v1/captures",
	"GET /api/v1/captures/{captureID}",
	"POST /api/v1/captures/{captureID}/approve",
	"POST /api/v1/captures/{captureID}/reject",
	"POST /api/v1/admin/infra/register-db",
	"GET /api/v1/governance",
	"GET /api/v1/governance/policies",
	"GET /api/v1/governance/explain",
	"GET /api/v1/governance/events",
	"GET /api/v1/governance/events/{eventID}",
	"GET /api/v1/governance/approvals/pending",
	"GET /api/v1/governance/approvals",
	"GET /api/v1/governance/verify",
	"GET /api/v1/governance/journeys",
	"GET /api/v1/governance/govbot/runs",
	"POST /api/v1/fleet/plan",
	"POST /api/v1/fleet/snapshot",
	"POST /api/v1/fleet/review",
	"POST /api/v1/fleet/uploads",
	"GET /api/v1/fleet/uploads/{uploadID}",
	"GET /api/v1/fleet/uploads/{uploadID}/content",
	"POST /api/v1/fleet/jobs",
	"GET /api/v1/fleet/jobs",
	"GET /api/v1/fleet/jobs/{jobID}",
	"GET /api/v1/fleet/jobs/{jobID}/servers",
	"GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}",
	"GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}/steps",
	"GET /api/v1/fleet/jobs/{jobID}/approval/{approvalID}",
	"POST /api/v1/fleet/playbooks",
	"GET /api/v1/fleet/playbooks",
	"GET /api/v1/fleet/playbooks/{playbookID}",
	"PUT /api/v1/fleet/playbooks/{playbookID}",
	"DELETE /api/v1/fleet/playbooks/{playbookID}",
	"POST /api/v1/fleet/playbooks/from-trace",
	"POST /api/v1/fleet/playbooks/import",
	"POST /api/v1/fleet/playbooks/{playbookID}/activate",
	"POST /api/v1/fleet/playbooks/{playbookID}/rollback",
	"POST /api/v1/fleet/site-notes",
	"GET /api/v1/fleet/site-notes",
	"GET /api/v1/fleet/site-notes/{noteID}",
	"POST /api/v1/fleet/site-notes/{noteID}/confirm",
	"POST /api/v1/fleet/site-notes/{noteID}/retire",
	"POST /api/v1/fleet/site-notes/{noteID}/redact",
	"POST /api/v1/postmortem/closures",
	"GET /api/v1/postmortem/closures",
	"POST /api/v1/fleet/playbooks/{playbookID}/run",
	"GET /api/v1/fleet/playbooks/{playbookID}/runs",
	"GET /api/v1/fleet/playbooks/{playbookID}/stats",
	"GET /api/v1/fleet/playbook-runs",
	"PATCH /api/v1/fleet/playbook-runs/{runID}",
	"GET /api/v1/fleet/playbook-runs/{runID}",
	"GET /api/v1/fleet/playbook-runs/{runID}/events",
	"GET /api/v1/fleet/playbook-runs/{runID}/feedback",
	"POST /api/v1/fleet/playbook-runs/{runID}/feedback",
	"POST /api/v1/fleet/playbook-runs/{runID}/request-feedback",
	"GET /api/v1/fleet/playbook-runs/{runID}/evaluation",
	"POST /api/v1/fleet/playbook-runs/{runID}/evaluation",
	"GET /api/v1/fleet/playbook-runs/{runID}/usage",
	"GET /api/v1/fleet/series/{seriesID}/version-stats",
	"GET /api/v1/fleet/calibration",
	"GET /api/v1/fleet/fault-run-history",
	"GET /api/v1/tool-results",
	"GET /api/v1/roles",
	// Prometheus metrics (unauthenticated)
	"GET /metrics",
	// Governance approval actions
	"POST /api/v1/governance/approvals/{approvalID}/approve",
	"POST /api/v1/governance/approvals/{approvalID}/deny",
	// Playbook-run interactive steps
	"GET /api/v1/fleet/playbook-runs/{runID}/steps",
	"GET /api/v1/fleet/playbook-runs/{runID}/pending-step",
	"POST /api/v1/fleet/playbook-runs/{runID}/proceed",
	"POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation",
	// Decision Hub
	"GET /api/v1/decisions",
	"GET /api/v1/decisions/{id}",
	"POST /api/v1/decisions/{id}/resolve",
	// Git webhook (HMAC-validated, anonymous)
	"POST /api/v1/webhooks/git",
}

// auditdRoutes is the authoritative list of patterns registered in
// cmd/auditd/main.go.
var auditdRoutes = []string{
	"POST /v1/events",
	"POST /v1/events/{eventID}/outcome",
	"GET /v1/events",
	"GET /v1/verify",
	"POST /v1/verify/acknowledge",
	"POST /v1/postmortem/closures",
	"GET /v1/postmortem/closures",
	"POST /v1/approvals",
	"GET /v1/approvals",
	"GET /v1/approvals/pending",
	"GET /v1/approvals/{approvalID}",
	"GET /v1/approvals/{approvalID}/wait",
	"POST /v1/approvals/{approvalID}/approve",
	"POST /v1/approvals/{approvalID}/deny",
	"POST /v1/approvals/{approvalID}/cancel",
	"GET /v1/governance/info",
	"GET /v1/governance/policies",
	"GET /v1/governance/explain",
	"POST /v1/governance/check",
	"GET /v1/events/{eventID}",
	"GET /v1/journeys",
	"POST /v1/govbot/runs",
	"GET /v1/govbot/runs",
	"POST /v1/fleet/jobs",
	"GET /v1/fleet/jobs",
	"GET /v1/fleet/jobs/{jobID}",
	"PATCH /v1/fleet/jobs/{jobID}/status",
	"POST /v1/fleet/jobs/{jobID}/servers",
	"PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}",
	"GET /v1/fleet/jobs/{jobID}/servers",
	"GET /v1/fleet/jobs/{jobID}/servers/{serverName}",
	"POST /v1/fleet/jobs/{jobID}/servers/{serverName}/steps",
	"PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}/steps/{stepIndex}",
	"GET /v1/fleet/jobs/{jobID}/servers/{serverName}/steps",
	"POST /v1/fleet/jobs/{jobID}/approval",
	"GET /v1/fleet/jobs/{jobID}/approval/{approvalID}",
	"POST /v1/fleet/playbooks",
	"GET /v1/fleet/playbooks",
	"GET /v1/fleet/playbooks/{playbookID}",
	"PUT /v1/fleet/playbooks/{playbookID}",
	"DELETE /v1/fleet/playbooks/{playbookID}",
	"POST /v1/fleet/playbooks/{playbookID}/activate",
	"POST /v1/fleet/playbooks/{playbookID}/rollback",
	"POST /v1/fleet/site-notes",
	"GET /v1/fleet/site-notes",
	"GET /v1/fleet/site-notes/{noteID}",
	"POST /v1/fleet/site-notes/{noteID}/confirm",
	"POST /v1/fleet/site-notes/{noteID}/retire",
	"POST /v1/fleet/site-notes/{noteID}/redact",
	"POST /v1/fleet/site-notes/{noteID}/uses",
	"POST /v1/fleet/playbooks/{playbookID}/runs",
	"GET /v1/fleet/playbooks/{playbookID}/runs",
	"GET /v1/fleet/playbooks/{playbookID}/stats",
	"PATCH /v1/fleet/playbook-runs/{runID}",
	"POST /v1/fleet/playbook-runs/{runID}/usage",
	"GET /v1/fleet/playbook-runs/{runID}/usage",
	"GET /v1/fleet/playbook-runs/{runID}",
	"GET /v1/fleet/fault-stability/{faultID}/cost",
	"POST /v1/incidents",
	"PATCH /v1/incidents/{incidentID}",
	"GET /v1/incidents/{incidentID}",
	"GET /v1/incidents/by-run/{runID}",
	"GET /v1/incidents/by-trace/{traceID}",
	"GET /v1/incidents",
	"POST /v1/drills",
	"GET /v1/drills",
	"GET /v1/drills/{drillID}",
	"POST /v1/exercises",
	"GET /v1/exercises",
	"GET /v1/exercises/{exerciseID}",
	"POST /v1/captures",
	"GET /v1/captures",
	"GET /v1/captures/{captureID}",
	"POST /v1/captures/{captureID}/approve",
	"POST /v1/captures/{captureID}/reject",
	"POST /v1/uploads",
	"GET /v1/uploads/{uploadID}",
	"GET /v1/uploads/{uploadID}/content",
	"POST /v1/tool-results",
	"GET /v1/tool-results",
	"GET /health",
	"GET /ready",
	// Rollback & Undo
	"POST /v1/rollbacks",
	"GET /v1/rollbacks",
	"GET /v1/rollbacks/{rollbackID}",
	"POST /v1/rollbacks/{rollbackID}/cancel",
	"POST /v1/events/{eventID}/rollback-plan",
	"POST /v1/fleet/jobs/{jobID}/rollback",
	"GET /v1/fleet/jobs/{jobID}/rollback",
}

func TestDefaultGatewayPermissions_Completeness(t *testing.T) {
	for _, route := range gatewayRoutes {
		if _, ok := DefaultGatewayPermissions[route]; !ok {
			t.Errorf("route %q is registered in the gateway but missing from DefaultGatewayPermissions", route)
		}
	}
	for pattern := range DefaultGatewayPermissions {
		found := false
		for _, route := range gatewayRoutes {
			if route == pattern {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("pattern %q is in DefaultGatewayPermissions but not registered in the gateway", pattern)
		}
	}
}

func TestDefaultAuditdPermissions_Completeness(t *testing.T) {
	for _, route := range auditdRoutes {
		if _, ok := DefaultAuditdPermissions[route]; !ok {
			t.Errorf("route %q is registered in auditd but missing from DefaultAuditdPermissions", route)
		}
	}
	for pattern := range DefaultAuditdPermissions {
		found := false
		for _, route := range auditdRoutes {
			if route == pattern {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("pattern %q is in DefaultAuditdPermissions but not registered in auditd", pattern)
		}
	}
}

// ── PrincipalFromContext zero value ────────────────────────────────────────────

func TestPrincipalFromContext_ZeroValue(t *testing.T) {
	ctx := t.Context()
	p := PrincipalFromContext(ctx)
	if !p.IsAnonymous() && p.UserID != "" {
		t.Errorf("PrincipalFromContext on empty context = %+v, want zero value", p)
	}
}

// ── Auditd approve/deny role routing ──────────────────────────────────────────

func TestAuditdPermissions_ApproveRequiresRole(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	// Neither dba nor fleet-approver → 403
	err := a.Authorize("POST /v1/approvals/{approvalID}/approve", authedPrincipal("developer"))
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("developer on approve = %v, want ErrForbidden", err)
	}

	// dba → allowed
	if err := a.Authorize("POST /v1/approvals/{approvalID}/approve", authedPrincipal("dba")); err != nil {
		t.Errorf("dba on approve = %v, want nil", err)
	}

	// fleet-approver → allowed
	if err := a.Authorize("POST /v1/approvals/{approvalID}/approve", authedPrincipal("fleet-approver")); err != nil {
		t.Errorf("fleet-approver on approve = %v, want nil", err)
	}
}

// Putting a playbook version live took no role at all until v0.37: any authenticated user could, with the judge's verdict
// checked only by the command-line client. Activation takes dba_lead; a rollback, which is protective and urgent, also takes
// oncall and sre. This holds at the gateway and at auditd, and for an admin by bypass.
func TestPlaybookActivationAndRollbackTakeARole_AtTheGatewayAndAtAuditd(t *testing.T) {
	for _, tc := range []struct {
		name    string
		perms   map[string]Permission
		pattern string
		allowed []string
		denied  []string
	}{
		{"gateway activate", DefaultGatewayPermissions, "POST /api/v1/fleet/playbooks/{playbookID}/activate",
			[]string{"dba_lead", "admin"}, []string{"dba", "sre", "oncall", "developer", "fleet-operator"}},
		{"gateway rollback", DefaultGatewayPermissions, "POST /api/v1/fleet/playbooks/{playbookID}/rollback",
			[]string{"dba_lead", "oncall", "sre", "admin"}, []string{"dba", "developer", "fleet-operator"}},
		{"auditd activate", DefaultAuditdPermissions, "POST /v1/fleet/playbooks/{playbookID}/activate",
			[]string{"dba_lead", "admin"}, []string{"dba", "sre", "oncall", "developer"}},
		{"auditd rollback", DefaultAuditdPermissions, "POST /v1/fleet/playbooks/{playbookID}/rollback",
			[]string{"dba_lead", "oncall", "sre", "admin"}, []string{"dba", "developer"}},
	} {
		a := NewAuthorizer(tc.perms, true)
		for _, role := range tc.allowed {
			if err := a.Authorize(tc.pattern, authedPrincipal(role)); err != nil {
				t.Errorf("%s: %s refused: %v, want allowed", tc.name, role, err)
			}
		}
		for _, role := range tc.denied {
			if err := a.Authorize(tc.pattern, authedPrincipal(role)); !errors.Is(err, ErrForbidden) {
				t.Errorf("%s: %s = %v, want ErrForbidden", tc.name, role, err)
			}
		}
	}
	// Not enforcing, as with the identity provider "none": nothing is refused. That is why the acts that need a person are refused
	// elsewhere when no identity is enforced.
	if err := NewAuthorizer(DefaultGatewayPermissions, false).Authorize("POST /api/v1/fleet/playbooks/{playbookID}/activate", authedPrincipal("developer")); err != nil {
		t.Errorf("non-enforcing: %v, want nil", err)
	}
}

func TestRequire_DynamicApprovalRole(t *testing.T) {
	a := NewAuthorizer(DefaultAuditdPermissions, true)

	// Simulate handler fine-grained check: fleet approval requires fleet-approver.
	dba := authedPrincipal("dba")
	if err := a.Require(dba, "fleet-approver"); !errors.Is(err, ErrForbidden) {
		t.Errorf("dba Require(fleet-approver) = %v, want ErrForbidden", err)
	}

	fleetApprover := authedPrincipal("fleet-approver")
	if err := a.Require(fleetApprover, "fleet-approver"); err != nil {
		t.Errorf("fleet-approver Require(fleet-approver) = %v, want nil", err)
	}
}

// ── Error message sanity ───────────────────────────────────────────────────────

func TestAuthorize_ErrorMessages(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)

	err := a.Authorize("POST /api/v1/db/{tool}", anonPrincipal())
	if err == nil || !strings.Contains(err.Error(), "authentication") {
		t.Errorf("anon error message = %q, want to contain 'authentication'", err)
	}

	err = a.Authorize("POST /api/v1/db/{tool}", authedPrincipal("developer"))
	if err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Errorf("forbidden error message = %q, want to contain 'forbidden'", err)
	}
}

// ── AdminRole / SetAdminRole ───────────────────────────────────────────────────

func TestAuthorizer_AdminRole_Default(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	if got := a.AdminRole(); got != "admin" {
		t.Errorf("AdminRole() = %q, want %q", got, "admin")
	}
}

func TestAuthorizer_SetAdminRole(t *testing.T) {
	perms := map[string]Permission{
		"POST /secret": {RequireRoles: []string{"engineer"}, AdminBypass: true},
	}
	a := NewAuthorizer(perms, true)
	a.SetAdminRole("superuser")

	// superuser now bypasses RequireRoles
	if err := a.Authorize("POST /secret", authedPrincipal("superuser")); err != nil {
		t.Errorf("superuser bypass should succeed, got %v", err)
	}

	// original "admin" role no longer bypasses
	err := a.Authorize("POST /secret", authedPrincipal("admin"))
	if !errors.Is(err, ErrForbidden) {
		t.Errorf("'admin' role after SetAdminRole('superuser') = %v, want ErrForbidden", err)
	}
}

// ── RoleGrants ────────────────────────────────────────────────────────────────

func TestAuthorizer_RoleGrants(t *testing.T) {
	a := NewAuthorizer(DefaultGatewayPermissions, true)
	grants := a.RoleGrants()

	// "dba" should grant DB tools and governance approve/deny.
	dbaGrants, ok := grants["dba"]
	if !ok {
		t.Fatal("RoleGrants missing 'dba' key")
	}
	wantDBA := map[string]bool{
		"POST /api/v1/db/{tool}":                                 true,
		"POST /api/v1/governance/approvals/{approvalID}/approve": true,
		"POST /api/v1/governance/approvals/{approvalID}/deny":    true,
	}
	if len(dbaGrants) != len(wantDBA) {
		t.Errorf("dba grants = %v, want %v", dbaGrants, wantDBA)
	}
	for _, g := range dbaGrants {
		if !wantDBA[g] {
			t.Errorf("unexpected dba grant: %q", g)
		}
	}

	// "fleet-operator" should only grant POST /api/v1/fleet/jobs
	foGrants, ok := grants["fleet-operator"]
	if !ok {
		t.Fatal("RoleGrants missing 'fleet-operator' key")
	}
	if len(foGrants) != 1 || foGrants[0] != "POST /api/v1/fleet/jobs" {
		t.Errorf("fleet-operator grants = %v, want [POST /api/v1/fleet/jobs]", foGrants)
	}
}
