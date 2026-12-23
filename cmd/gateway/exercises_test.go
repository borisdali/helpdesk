package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
	"helpdesk/internal/identity"
)

// exerciseFakes stands in for auditd's exercise routes and remembers what it was sent.
type exerciseFakes struct {
	mu        sync.Mutex
	posted    []audit.ExerciseRecord
	auth      []string
	listQuery []url.Values
	code      int // non-zero: POST answers with this status
	body      string
}

func (f *exerciseFakes) gateway(t *testing.T) *Gateway {
	t.Helper()
	aud := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/exercises":
			var rec audit.ExerciseRecord
			json.NewDecoder(r.Body).Decode(&rec) //nolint:errcheck
			f.mu.Lock()
			f.posted = append(f.posted, rec)
			f.mu.Unlock()
			if f.code != 0 {
				http.Error(w, f.body, f.code)
				return
			}
			rec.ExerciseID, rec.AuditEventID = "exr_fake0001", "evt_fake0001"
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(rec) //nolint:errcheck
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/exercises"):
			f.mu.Lock()
			f.listQuery = append(f.listQuery, r.URL.Query())
			f.mu.Unlock()
			if r.URL.Path == "/v1/exercises/exr_missing" {
				http.Error(w, "exercise not found", http.StatusNotFound)
				return
			}
			w.Write([]byte(`[]`)) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(aud.Close)
	return &Gateway{auditURL: aud.URL, auditAPIKey: "svc-key"}
}

func exerciseCall(gw *Gateway, h http.HandlerFunc, method, path string, body any, p *identity.ResolvedPrincipal) *httptest.ResponseRecorder {
	var rdr *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = strings.NewReader(string(b))
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if p != nil {
		req = req.WithContext(authz.WithPrincipal(context.Background(), *p))
	}
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

func goodExerciseBody() map[string]any {
	return map[string]any{
		"kind": "faulttest", "fault_id": "db-pitr-dropped-table", "outcome": "completed",
		"license": "drill", "license_drill_id": "drl_good",
		"target_endpoint": "clone.test:5433", "target_system_id": "7001",
	}
}

// Who recorded an exercise is the caller the gateway verified, whatever the body says: a record cannot be made to look as if
// someone else wrote it.
func TestRecordExercise_TheRecorderIsTheVerifiedCallerNotTheBody(t *testing.T) {
	f := &exerciseFakes{}
	gw := f.gateway(t)
	body := goodExerciseBody()
	body["recorded_by"] = "someone-else@example.com"
	p := identity.ResolvedPrincipal{UserID: "tester", Service: "tester", OperatorID: "alice@example.com", AuthMethod: "api_key"}
	rec := exerciseCall(gw, gw.handleRecordExercise, http.MethodPost, "/api/v1/exercises", body, &p)
	if rec.Code != http.StatusCreated {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if len(f.posted) != 1 || f.posted[0].RecordedBy != "alice@example.com" {
		t.Fatalf("auditd was sent %+v, want recorded_by the verified operator", f.posted)
	}
	// The record goes through unchanged otherwise, with the gateway's own key, not the caller's.
	if f.posted[0].LicenseDrillID != "drl_good" || f.posted[0].TargetEndpoint != "clone.test:5433" {
		t.Errorf("the record was altered on the way: %+v", f.posted[0])
	}
	if f.auth[0] != "Bearer svc-key" {
		t.Errorf("auditd was called with %q, want the gateway's own key", f.auth[0])
	}
	if !strings.Contains(rec.Body.String(), "exr_fake0001") {
		t.Errorf("the saved record is not returned: %s", rec.Body.String())
	}

	// Anonymous: nobody is named, and the body's name is still not believed.
	f2 := &exerciseFakes{}
	gw2 := f2.gateway(t)
	body2 := goodExerciseBody()
	body2["recorded_by"] = "someone-else@example.com"
	exerciseCall(gw2, gw2.handleRecordExercise, http.MethodPost, "/api/v1/exercises", body2, nil)
	if len(f2.posted) != 1 || f2.posted[0].RecordedBy != "" {
		t.Errorf("an anonymous caller's record carries %q, want no name", f2.posted[0].RecordedBy)
	}
}

func TestRecordExercise_AuditdsAnswersAreSurfaced(t *testing.T) {
	for _, c := range []struct {
		name       string
		code       int
		body       string
		want       int
		wantInBody string
	}{
		{"a refused license", http.StatusBadRequest, "license_drill_id drl_x: drill not found", http.StatusBadRequest, "drill not found"},
		{"a duplicate", http.StatusConflict, "already recorded", http.StatusConflict, "already recorded"},
		{"auditd failing", http.StatusInternalServerError, "database is locked", http.StatusBadGateway, "database is locked"},
	} {
		f := &exerciseFakes{code: c.code, body: c.body}
		gw := f.gateway(t)
		rec := exerciseCall(gw, gw.handleRecordExercise, http.MethodPost, "/api/v1/exercises", goodExerciseBody(), nil)
		if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.wantInBody) {
			t.Errorf("%s: %d %q, want %d saying %q", c.name, rec.Code, rec.Body.String(), c.want, c.wantInBody)
		}
	}
}

func TestRecordExercise_NeedsAnAuditServiceAndAReadableBody(t *testing.T) {
	gw := &Gateway{}
	if rec := exerciseCall(gw, gw.handleRecordExercise, http.MethodPost, "/api/v1/exercises", goodExerciseBody(), nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no audit service: %d, want 503", rec.Code)
	}
	f := &exerciseFakes{}
	gw = f.gateway(t)
	if rec := exerciseCall(gw, gw.handleRecordExercise, http.MethodPost, "/api/v1/exercises", "{not json", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("an unreadable body: %d, want 400", rec.Code)
	}
	if len(f.posted) != 0 {
		t.Error("an unreadable body reached the audit service")
	}
	down := &Gateway{auditURL: "http://127.0.0.1:1"}
	if rec := exerciseCall(down, down.handleRecordExercise, http.MethodPost, "/api/v1/exercises", goodExerciseBody(), nil); rec.Code != http.StatusBadGateway {
		t.Errorf("an unreachable audit service: %d, want 502", rec.Code)
	}
}

func TestListExercises_ForwardsTheFiltersAndOnlyThose(t *testing.T) {
	f := &exerciseFakes{}
	gw := f.gateway(t)
	rec := exerciseCall(gw, gw.handleListExercises, http.MethodGet,
		"/api/v1/exercises?fault_id=db-x&system_id=7001&kind=faulttest&outcome=completed&license=drill&drill=drl_1&since=2026-10-01T00:00:00Z&limit=5&evil=1", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	q := f.listQuery[0]
	for k, want := range map[string]string{"fault_id": "db-x", "system_id": "7001", "kind": "faulttest", "outcome": "completed",
		"license": "drill", "drill": "drl_1", "since": "2026-10-01T00:00:00Z", "limit": "5"} {
		if q.Get(k) != want {
			t.Errorf("auditd was asked %s=%q, want %q (%v)", k, q.Get(k), want, q)
		}
	}
	if q.Get("evil") != "" {
		t.Errorf("an unknown parameter was forwarded: %v", q)
	}
	if f.auth[0] != "Bearer svc-key" {
		t.Errorf("auditd was called with %q", f.auth[0])
	}
}

func TestGetExercise_PassesTheIDAndTheStatus(t *testing.T) {
	f := &exerciseFakes{}
	gw := f.gateway(t)
	mux := http.NewServeMux()
	gw.RegisterRoutes(mux)
	for path, want := range map[string]int{"/api/v1/exercises/exr_missing": http.StatusNotFound, "/api/v1/exercises": http.StatusOK} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("GET %s: %d, want %d (the routes are registered)", path, rec.Code, want)
		}
	}
	// And the POST route exists too: an unreadable body reaches the handler and is refused there, not a 404/405 from the mux.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/exercises", strings.NewReader("{")))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("POST /api/v1/exercises: %d, want 400 from the handler", rec.Code)
	}
	noAudit := &Gateway{}
	if rec := exerciseCall(noAudit, noAudit.handleGetExercise, http.MethodGet, "/api/v1/exercises/x", nil, nil); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("no audit service: %d, want 503", rec.Code)
	}
}
