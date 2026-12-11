package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
)

// forkedServer is an auditd server whose chain has a fork: an event that names an older
// predecessor than the one before it, the shape two uncoordinated writers leave.
func forkedServer(t *testing.T, enforcing bool) *server {
	t.Helper()
	store, err := audit.NewStore(audit.StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := store.Record(ctx, &audit.Event{EventID: fmt.Sprintf("evt_%d", i), EventType: audit.EventTypeToolExecution, Session: audit.Session{ID: "s"}}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := store.Query(ctx, audit.QueryOptions{EventID: "evt_0"})
	if err != nil || len(first) != 1 {
		t.Fatalf("query evt_0: %v %v", first, err)
	}
	stale := audit.Event{EventID: "evt_stale", Timestamp: time.Now().UTC(), EventType: audit.EventTypeToolExecution, Session: audit.Session{ID: "s2"}, PrevHash: first[0].EventHash}
	stale.EventHash = audit.ComputeEventHash(&stale)
	raw, _ := json.Marshal(&stale)
	if _, err := store.DB().ExecContext(ctx, `INSERT INTO audit_events (event_id, timestamp, event_type, session_id, prev_hash, event_hash, raw_json)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, stale.EventID, stale.Timestamp.Format("2006-01-02T15:04:05.000000000Z"), string(stale.EventType), "s2", stale.PrevHash, stale.EventHash, string(raw)); err != nil {
		t.Fatal(err)
	}
	return &server{store: store, authorizer: authz.NewAuthorizer(authz.DefaultAuditdPermissions, enforcing)}
}

func statusOf(t *testing.T, s *server) audit.ChainStatus {
	t.Helper()
	w := noteCall(t, s.handleVerifyChain, "GET", "/v1/verify", "", root)
	var st audit.ChainStatus
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode verify: %v: %s", err, w.Body)
	}
	return st
}

func TestVerify_ReportsAForkAsAForkNotAsAnUnexplainedBreak(t *testing.T) {
	s := forkedServer(t, true)
	st := statusOf(t, s)
	if st.Valid || st.State != audit.ChainForked || st.Forks != 1 || len(st.Problems) != 1 {
		t.Fatalf("status = %+v", st)
	}
	p := st.Problems[0]
	// evt_stale names evt_0's hash, and so does evt_1 (the event that really followed it).
	if p.Kind != audit.ChainFork || p.EventID != "evt_stale" || p.SiblingID != "evt_1" || p.Explained {
		t.Errorf("problem = %+v, want an unexplained fork of evt_stale against evt_1", p)
	}
}

func TestAcknowledgeForks_TakesTheAdminRole(t *testing.T) {
	s := forkedServer(t, true)
	body := `{"reason":"two auditd pods overlapped in a rolling update"}`
	for _, c := range []struct {
		name string
		call func() int
	}{
		{"a dba_lead", func() int { return noteCall(t, s.handleAcknowledgeForks, "POST", "/x", body, alice).Code }},
		{"an on-call", func() int { return noteCall(t, s.handleAcknowledgeForks, "POST", "/x", body, oncall).Code }},
	} {
		if got := c.call(); got != http.StatusForbidden {
			t.Errorf("%s acknowledging a fork: %d, want 403 (it takes admin)", c.name, got)
		}
	}
	if st := statusOf(t, s); st.ExplainedForks != 0 {
		t.Errorf("a refused request acknowledged a fork: %+v", st)
	}
	w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", body, root)
	if w.Code != http.StatusOK {
		t.Fatalf("admin: %d %s", w.Code, w.Body)
	}
}

func TestAcknowledgeForks_RecordsTheCallerAndTheReasonAndLeavesTheChainValid(t *testing.T) {
	s := forkedServer(t, true)
	w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `{"reason":"rolling update overlap"}`, root)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var resp struct {
		Acknowledged []audit.AcknowledgedFork `json:"acknowledged"`
		Status       audit.ChainStatus        `json:"status"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Acknowledged) != 1 || resp.Acknowledged[0].EventID != "evt_stale" {
		t.Errorf("acknowledged = %+v", resp.Acknowledged)
	}
	if !resp.Status.Valid || resp.Status.State != audit.ChainValidExplainedForks || resp.Status.ExplainedForks != 1 {
		t.Errorf("status = %+v, want valid with one explained fork", resp.Status)
	}
	p := resp.Status.Problems[0]
	if !p.Explained || p.AcknowledgedBy != "root@example.com" || p.Reason != "rolling update overlap" {
		t.Errorf("the fork is explained by %q for %q, want root@example.com and the reason given", p.AcknowledgedBy, p.Reason)
	}
}

func TestAcknowledgeForks_NeedsAReasonAndANamedPerson(t *testing.T) {
	s := forkedServer(t, true)
	if w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `{"reason":"  "}`, root); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "say why") {
		t.Errorf("no reason: %d %q, want 400", w.Code, w.Body)
	}
	if w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `not json`, root); w.Code != http.StatusBadRequest {
		t.Errorf("not json: %d, want 400", w.Code)
	}
	// A service account acting for nobody the service knows is not a person.
	nobody := who("")
	nobody.OperatorRoles = []string{"admin"}
	if w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `{"reason":"r"}`, nobody); w.Code != http.StatusBadRequest {
		t.Errorf("no named person: %d %q, want 400", w.Code, w.Body)
	}
	if st := statusOf(t, s); st.ExplainedForks != 0 {
		t.Errorf("a refused request acknowledged a fork: %+v", st)
	}
}

func TestAcknowledgeForks_IsIdempotent(t *testing.T) {
	s := forkedServer(t, true)
	noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `{"reason":"first"}`, root)
	before := statusOf(t, s)
	w := noteCall(t, s.handleAcknowledgeForks, "POST", "/x", `{"reason":"second"}`, root)
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var resp struct {
		Acknowledged []audit.AcknowledgedFork `json:"acknowledged"`
	}
	json.Unmarshal(w.Body.Bytes(), &resp) //nolint:errcheck
	if len(resp.Acknowledged) != 0 {
		t.Errorf("a second call acknowledged %+v, want nothing", resp.Acknowledged)
	}
	if after := statusOf(t, s); after.TotalEvents != before.TotalEvents {
		t.Errorf("a second call wrote %d event(s)", after.TotalEvents-before.TotalEvents)
	}
}
