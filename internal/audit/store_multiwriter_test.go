package audit

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Several auditd instances (containers, VMs, pods) can share one database: during a rolling
// update two pods overlap, and a customer may run more than one for availability. Each holds its
// own Store, so the chain cannot depend on anything in a process's memory. These tests are the
// contract: however many writers, one chain, no fork.

// writeConcurrently records perWriter events from each store, all at once, and returns how many
// were recorded.
func writeConcurrently(t *testing.T, stores []*Store, perWriter int) int {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, len(stores)*perWriter)
	for si, s := range stores {
		wg.Add(1)
		go func(si int, s *Store) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				ev := &Event{
					EventID:   fmt.Sprintf("evt_w%d_%03d", si, i),
					Timestamp: time.Now().UTC(),
					EventType: EventTypeToolExecution,
					Session:   Session{ID: fmt.Sprintf("sess_w%d", si)},
				}
				if err := s.Record(context.Background(), ev); err != nil {
					errs <- fmt.Errorf("writer %d event %d: %w", si, i, err)
					return
				}
			}
		}(si, s)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	return len(stores) * perWriter
}

func TestStore_TwoWritersOnOneSQLiteDatabaseKeepOneChain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	var stores []*Store
	for i := 0; i < 3; i++ {
		s, err := NewStore(StoreConfig{DBPath: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		stores = append(stores, s)
	}
	total := writeConcurrently(t, stores, 40)

	status, err := stores[0].VerifyIntegrity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status.TotalEvents != total {
		t.Fatalf("recorded %d events, the database holds %d", total, status.TotalEvents)
	}
	if !status.Valid {
		t.Fatalf("three writers on one database forked the chain: %s", status.Error)
	}
}

// A writer that opened its store long before the others wrote must still chain to what is in the
// database now, not to what was there when it started.
func TestStore_AWriterThatStartedEarlierChainsToWhatIsThereNow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.db")
	old, err := NewStore(StoreConfig{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	fresh, err := NewStore(StoreConfig{DBPath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()

	ctx := context.Background()
	rec := func(s *Store, id string) {
		t.Helper()
		if err := s.Record(ctx, &Event{EventID: id, EventType: EventTypeToolExecution, Session: Session{ID: "s"}}); err != nil {
			t.Fatal(err)
		}
	}
	rec(old, "evt_1")
	rec(fresh, "evt_2") // the fresh instance writes while the old one is still up
	rec(old, "evt_3")   // the old instance's cached tip is now stale

	if status, _ := old.VerifyIntegrity(ctx); !status.Valid {
		t.Errorf("a stale writer forked the chain: %s", status.Error)
	}
}
