package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// The capture routes are proxied to the audit service, which names the proposer and enforces the deciding role. What the gateway
// owns is that the right request reaches it, and nothing else does.

type auditCall struct {
	method, escapedPath, rawQuery, body string
}

func capturesFakeAuditd(t *testing.T) (*httptest.Server, func() []auditCall) {
	t.Helper()
	var mu sync.Mutex
	var seen []auditCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, auditCall{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(b)})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv, func() []auditCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]auditCall(nil), seen...)
	}
}

func serveGateway(gw *Gateway, method, path, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestCaptureRoutes_ReachTheAuditServiceWithTheMethodPathQueryAndBody(t *testing.T) {
	srv, seen := capturesFakeAuditd(t)
	gw := &Gateway{auditURL: srv.URL}
	for _, c := range []struct{ method, path, body, wantMethod, wantPath, wantQuery string }{
		{"POST", "/api/v1/captures", `{"entry_run_id":"plr_x"}`, "POST", "/v1/captures", ""},
		{"GET", "/api/v1/captures?based_on=db-other&status=proposed&limit=5", "", "GET", "/v1/captures", "based_on=db-other&status=proposed&limit=5"},
		{"GET", "/api/v1/captures/cf_abc123", "", "GET", "/v1/captures/cf_abc123", ""},
		{"POST", "/api/v1/captures/cf_abc123/approve", `{"note":"ok"}`, "POST", "/v1/captures/cf_abc123/approve", ""},
		{"POST", "/api/v1/captures/cf_abc123/reject", `{"note":"no"}`, "POST", "/v1/captures/cf_abc123/reject", ""},
	} {
		before := len(seen())
		if rec := serveGateway(gw, c.method, c.path, c.body); rec.Code != http.StatusOK {
			t.Errorf("%s %s = %d: %s", c.method, c.path, rec.Code, rec.Body.String())
			continue
		}
		got := seen()
		if len(got) != before+1 {
			t.Errorf("%s %s reached the audit service %d times, want once", c.method, c.path, len(got)-before)
			continue
		}
		r := got[len(got)-1]
		if r.method != c.wantMethod || r.escapedPath != c.wantPath || r.rawQuery != c.wantQuery || r.body != c.body {
			t.Errorf("%s %s reached auditd as %+v, want %s %s ?%s with the body", c.method, c.path, r, c.wantMethod, c.wantPath, c.wantQuery)
		}
	}
}

// With no audit service configured the routes say so, and nothing else happens: a clear 503, never a panic or a silent 200.
func TestCaptureRoutes_WithNoAuditServiceAre503(t *testing.T) {
	gw := &Gateway{}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/v1/captures"}, {"GET", "/api/v1/captures"}, {"GET", "/api/v1/captures/cf_x"},
		{"POST", "/api/v1/captures/cf_x/approve"}, {"POST", "/api/v1/captures/cf_x/reject"},
	} {
		rec := serveGateway(gw, c.method, c.path, `{}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s with no audit service = %d, want 503", c.method, c.path, rec.Code)
		}
	}
}

// The same holds for every route that proxies a path value to the audit service, not only the capture routes: an id that carries a
// dot-dot is refused at the gateway, before anything is sent with the gateway's own credential. (Found while testing the capture
// routes; the site-note and fault-stability routes had it too.)
func TestProxyToAuditd_RefusesADotSegmentOnEveryRoute(t *testing.T) {
	srv, seen := capturesFakeAuditd(t)
	gw := &Gateway{auditURL: srv.URL}
	for _, path := range []string{
		"/api/v1/fleet/site-notes/..%2F..%2Fv1%2Fevents", "/api/v1/fleet/site-notes/..%2F..%2Fv1%2Fevents/confirm",
		"/api/v1/fleet/fault-stability/..%2F..%2F..%2Fv1%2Fevents", "/api/v1/fleet/fault-stability/..%2Fx/history",
		"/api/v1/fleet/site-notes/%2E%2E", "/api/v1/fleet/site-notes/%2E",
	} {
		method := http.MethodGet
		if strings.HasSuffix(path, "/confirm") {
			method = http.MethodPost
		}
		before := len(seen())
		rec := serveGateway(gw, method, path, `{}`)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s %s = %d, want 400", method, path, rec.Code)
		}
		if n := len(seen()) - before; n != 0 {
			t.Errorf("%s %s sent %d request(s) to the audit service, want none: %+v", method, path, n, seen()[before:])
		}
	}
	// An ordinary id still goes through.
	if rec := serveGateway(gw, http.MethodGet, "/api/v1/fleet/site-notes/note_abc123", ""); rec.Code != http.StatusOK {
		t.Errorf("an ordinary note id = %d, want 200", rec.Code)
	}
	if last := seen(); len(last) == 0 || last[len(last)-1].escapedPath != "/v1/fleet/site-notes/note_abc123" {
		t.Errorf("an ordinary id did not reach auditd intact: %+v", last)
	}
}

// A capture id is one path segment. One that carries a slash or a dot-dot must not be able to reach another audit route with the
// gateway's own credential: it is escaped, so auditd sees a single segment (and answers 404 for an id nobody has).
func TestCaptureRoutes_AnIDIsOneSegmentAndCannotReachAnotherAuditRoute(t *testing.T) {
	srv, seen := capturesFakeAuditd(t)
	gw := &Gateway{auditURL: srv.URL}
	type route struct{ method, suffix string }
	for _, id := range []string{"cf_x%2Fapprove", "cf_x%2Freject", "a%2Fb%2Fc", "..%2Fsite-notes"} {
		for _, rt := range []route{{http.MethodGet, ""}, {http.MethodPost, "/approve"}, {http.MethodPost, "/reject"}} {
			before := len(seen())
			serveGateway(gw, rt.method, "/api/v1/captures/"+id+rt.suffix, `{}`)
			for _, r := range seen()[before:] {
				// "/v1/captures/<id>" is three slashes, and the action adds one: an id with a slash in it that was not escaped adds more.
				want := 3 + strings.Count(rt.suffix, "/")
				if got := strings.Count(r.escapedPath, "/"); got != want || !strings.HasPrefix(r.escapedPath, "/v1/captures/") {
					t.Errorf("%s /api/v1/captures/%s%s reached auditd as %q: the id was not kept to one segment (%d slashes, want %d)",
						rt.method, id, rt.suffix, r.escapedPath, got, want)
				}
			}
		}
	}
}
