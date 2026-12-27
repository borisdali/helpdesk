package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"helpdesk/internal/audit"
)

// pgThrowawayDSN makes a database of its own on the disposable PostgreSQL server (never the dev audit database) and drops it
// afterwards. It skips when none is configured, unless HELPDESK_REQUIRE_INFRA says a skip is a failure (make test-auditd-pg).
func pgThrowawayDSN(t *testing.T) string {
	t.Helper()
	admin := os.Getenv("HELPDESK_TEST_PG_ADMIN_DSN")
	if admin == "" {
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN is not set and HELPDESK_REQUIRE_INFRA is: this test needs a disposable PostgreSQL")
		}
		t.Skip("HELPDESK_TEST_PG_ADMIN_DSN is not set: no PostgreSQL to create a throwaway database on")
	}
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatalf("HELPDESK_TEST_PG_ADMIN_DSN: %v", err)
	}
	if strings.Contains(u.Host, ":15440") {
		t.Fatal("HELPDESK_TEST_PG_ADMIN_DSN points at the dev audit database (15440), which holds history: use a disposable server")
	}
	db, err := sql.Open("pgx", admin)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		if os.Getenv("HELPDESK_REQUIRE_INFRA") != "" {
			t.Fatalf("PostgreSQL not reachable and HELPDESK_REQUIRE_INFRA is set: %v", err)
		}
		t.Skipf("PostgreSQL not reachable: %v", err)
	}
	name := "auditd_cap_" + strings.ReplaceAll(uuid.New().String()[:12], "-", "")
	if _, err := db.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		db.Close()
		t.Fatalf("create throwaway database: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name))
		db.Close()
	})
	u.Path = "/" + name
	return u.String()
}

// The capture handlers on PostgreSQL, where the dev and production auditd run: the partial unique index, the conditional review
// update, the rollback of a capture whose event failed and the events in the hash chain, driven through the real handlers.
func TestCaptureHandlers_OnPostgreSQL(t *testing.T) {
	store, err := audit.NewStore(audit.StoreConfig{DSN: pgThrowawayDSN(t)})
	if err != nil {
		t.Fatal(err)
	}
	if !store.IsPostgres() {
		t.Fatal("the store is not on PostgreSQL")
	}
	rig := newCaptureRigOn(t, store)

	// A proposal and its event, named by the verified caller.
	w, c := propose(t, rig, goodProposal, verifiedDana)
	if w.Code != http.StatusCreated || c.ProposedBy != "dana@example.com" || c.AuditEventID == "" {
		t.Fatalf("propose: %d %s", w.Code, w.Body.String())
	}
	if got, err := rig.srv.store.Get(c.CaptureID); err != nil || got.AuditEventID != c.AuditEventID || got.Hops[0].ModelName != "claude-haiku-4-5" {
		t.Errorf("read back: %+v, %v", got, err)
	}

	// Many writers proposing one incident at once: one 201, the rest 409, and one event.
	racy := strings.Replace(goodProposal, "plr_h1", "plr_pgrace", -1)
	var created, conflict, other int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, _ := propose(t, rig, racy, verifiedDana)
			switch w.Code {
			case http.StatusCreated:
				atomic.AddInt32(&created, 1)
			case http.StatusConflict:
				atomic.AddInt32(&conflict, 1)
			default:
				atomic.AddInt32(&other, 1)
			}
		}()
	}
	wg.Wait()
	if created != 1 || conflict != 7 || other != 0 {
		t.Errorf("concurrent proposals: %d created, %d conflict, %d other, want 1, 7, 0", created, conflict, other)
	}
	n := 0
	for _, e := range captureEvents(t, rig.store) {
		if e.EntryRunID == "plr_pgrace" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d events for the raced incident, want 1: a refused proposal must leave none", n)
	}

	// Many reviewers deciding at once: one wins, and the decision has one event.
	var won, lost, bad int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch decide(t, rig, "approve", c.CaptureID, ``, verifiedLead).Code {
			case http.StatusOK:
				atomic.AddInt32(&won, 1)
			case http.StatusConflict:
				atomic.AddInt32(&lost, 1)
			default:
				atomic.AddInt32(&bad, 1)
			}
		}()
	}
	wg.Wait()
	if won != 1 || lost != 7 || bad != 0 {
		t.Errorf("concurrent decisions: %d won, %d lost, %d other, want 1, 7, 0", won, lost, bad)
	}
	approvals := 0
	for _, e := range captureEvents(t, rig.store) {
		if e.CaptureID == c.CaptureID && e.Status == audit.CaptureApproved {
			approvals++
		}
	}
	if approvals != 1 {
		t.Errorf("%d approval events, want 1", approvals)
	}

	// An event that cannot be written rolls the row back, and the incident stays free.
	rig.srv.recordEvent = func(context.Context, *audit.Event) error { return errors.New("disk full") }
	failing := strings.Replace(goodProposal, "plr_h1", "plr_pgfail", -1)
	if w, _ := propose(t, rig, failing, verifiedDana); w.Code != http.StatusInternalServerError {
		t.Errorf("a proposal whose event failed: %d, want 500", w.Code)
	}
	rig.srv.recordEvent = nil
	if l, _ := rig.srv.store.List(audit.CaptureQuery{IncidentID: "inc_plr_pgfail"}); len(l) != 0 {
		t.Errorf("%d row(s) left without an event", len(l))
	}
	if w, _ := propose(t, rig, failing, verifiedDana); w.Code != http.StatusCreated {
		t.Errorf("after the failure: %d, want 201", w.Code)
	}

	// The chain verifies with every one of those events in it.
	if st, err := rig.store.VerifyIntegrity(context.Background()); err != nil || !st.Valid {
		t.Errorf("chain on PostgreSQL after the capture events: %+v (%v)", st, err)
	}
}
