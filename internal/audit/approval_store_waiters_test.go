package audit

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// An approval gates a destructive action, and an agent waits for it on one auditd instance while
// the approver's request may land on another (several pods behind one Service, or the old and the
// new pod of a rolling update). A waiter woken only through its own process's memory would never
// hear of an approval made elsewhere and would sit there until it timed out.

// twoApprovalInstances is two auditd instances (two stores) on one database.
func twoApprovalInstances(t *testing.T) (a, b *ApprovalStore) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.db")
	mk := func() *ApprovalStore {
		s, err := NewStore(StoreConfig{DBPath: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		as, err := NewApprovalStore(s.DB(), s.IsPostgres())
		if err != nil {
			t.Fatal(err)
		}
		return as
	}
	return mk(), mk()
}

func pendingApproval(t *testing.T, s *ApprovalStore, id string) {
	t.Helper()
	if err := s.CreateRequest(context.Background(), &StoredApproval{
		ApprovalID: id, ActionClass: "destructive", RequestedBy: "agent", ToolName: "restore_to_point_in_time",
	}); err != nil {
		t.Fatal(err)
	}
}

// fastPolling shortens the poll so a test does not wait seconds, and restores it.
func fastPolling(t *testing.T, d time.Duration) {
	t.Helper()
	old := waitPollInterval
	waitPollInterval = d
	t.Cleanup(func() { waitPollInterval = old })
}

// waitIn starts a waiter and returns where its answer will arrive.
func waitIn(s *ApprovalStore, id string, timeout time.Duration) <-chan struct {
	req *StoredApproval
	err error
} {
	out := make(chan struct {
		req *StoredApproval
		err error
	}, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		req, err := s.WaitForResolution(ctx, id)
		out <- struct {
			req *StoredApproval
			err error
		}{req, err}
	}()
	return out
}

func TestWaitForResolution_HearsOfAnApprovalMadeOnAnotherInstance(t *testing.T) {
	fastPolling(t, 20*time.Millisecond)
	a, b := twoApprovalInstances(t)
	pendingApproval(t, a, "apr_1")

	got := waitIn(a, "apr_1", 5*time.Second)
	time.Sleep(100 * time.Millisecond) // let the waiter register on instance A
	if err := b.Approve(context.Background(), "apr_1", "alice@example.com", "reviewed", time.Hour); err != nil {
		t.Fatal(err)
	}

	select {
	case r := <-got:
		if r.err != nil || r.req.Status != "approved" || r.req.ResolvedBy != "alice@example.com" {
			t.Errorf("waiter got %+v, %v, want the approval made on the other instance", r.req, r.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a waiter on one instance never heard of an approval made on another: it would hang until its timeout")
	}
}

func TestWaitForResolution_HearsOfADenialAndAnExpiryOnAnotherInstance(t *testing.T) {
	fastPolling(t, 20*time.Millisecond)
	a, b := twoApprovalInstances(t)

	pendingApproval(t, a, "apr_deny")
	denied := waitIn(a, "apr_deny", 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	if err := b.Deny(context.Background(), "apr_deny", "alice@example.com", "not now"); err != nil {
		t.Fatal(err)
	}
	if r := <-denied; r.err != nil || r.req.Status != "denied" {
		t.Errorf("denial: %+v, %v", r.req, r.err)
	}

	// An expiry swept by the other instance's worker.
	if err := a.CreateRequest(context.Background(), &StoredApproval{
		ApprovalID: "apr_exp", ActionClass: "destructive", RequestedBy: "agent", ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	expired := waitIn(a, "apr_exp", 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	if n, err := b.ExpireRequests(context.Background()); err != nil || n != 1 {
		t.Fatalf("expired %d, %v", n, err)
	}
	if r := <-expired; r.err != nil || r.req.Status != "expired" {
		t.Errorf("expiry: %+v, %v", r.req, r.err)
	}
}

// The wake-up through memory stays: on one instance an approval is heard at once, not at the
// next poll.
func TestWaitForResolution_OnTheSameInstanceIsStillImmediate(t *testing.T) {
	fastPolling(t, time.Hour)
	a, _ := twoApprovalInstances(t)
	pendingApproval(t, a, "apr_same")
	got := waitIn(a, "apr_same", 5*time.Second)
	time.Sleep(100 * time.Millisecond)
	if err := a.Approve(context.Background(), "apr_same", "alice@example.com", "ok", time.Hour); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-got:
		if r.err != nil || r.req.Status != "approved" {
			t.Errorf("got %+v, %v", r.req, r.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("an approval on the waiter's own instance waited for the poll")
	}
}

func TestWaitForResolution_AlreadyResolvedReturnsAtOnceAndACancelledWaitReturnsItsError(t *testing.T) {
	fastPolling(t, time.Hour)
	a, b := twoApprovalInstances(t)
	pendingApproval(t, a, "apr_done")
	if err := b.Approve(context.Background(), "apr_done", "alice@example.com", "ok", time.Hour); err != nil {
		t.Fatal(err)
	}
	if r := <-waitIn(a, "apr_done", time.Second); r.err != nil || r.req.Status != "approved" {
		t.Errorf("already approved: %+v, %v", r.req, r.err)
	}

	pendingApproval(t, a, "apr_never")
	r := <-waitIn(a, "apr_never", 100*time.Millisecond)
	if !errors.Is(r.err, context.DeadlineExceeded) {
		t.Errorf("an unresolved wait ends with its context's error, got %v", r.err)
	}
	if _, err := a.WaitForResolution(context.Background(), "apr_missing"); err == nil {
		t.Error("waiting on an approval that does not exist is an error")
	}
}
