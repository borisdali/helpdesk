//go:build integration

package integration

import (
	"context"
	"errors"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// Rollback on Postgres: a system version, which Activate refuses, is put back; what was
// active before is reported; the series keeps exactly one active version; and the
// playbook_activated event is stored and verifies in the hash chain. The same behaviour
// the SQLite tests check, on the backend whose placeholder rewriting and boolean columns
// differ.
func TestPlaybookStore_Rollback_Postgres(t *testing.T) {
	dsn := postgresTestDSN(t)
	store, err := audit.NewStore(audit.StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	s, err := audit.NewPlaybookStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("NewPlaybookStore: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	create := func(version string, system, active bool) *audit.Playbook {
		t.Helper()
		pb := &audit.Playbook{Name: "rb " + version, SeriesID: "pbs_pg_rollback", Version: version, IsSystem: system, IsActive: active,
			Source: map[bool]string{true: "system", false: "generated"}[system], ExecutionMode: "agent", ProblemClass: "test"}
		if err := s.Create(ctx, pb); err != nil {
			t.Fatalf("Create %s: %v", version, err)
		}
		time.Sleep(2 * time.Millisecond)
		return pb
	}
	activeVersions := func() []string {
		t.Helper()
		pbs, err := s.List(ctx, audit.PlaybookListQuery{SeriesID: "pbs_pg_rollback", ActiveOnly: true, IncludeSystem: true})
		if err != nil {
			t.Fatal(err)
		}
		var v []string
		for _, p := range pbs {
			v = append(v, p.Version)
		}
		return v
	}

	system := create("1.5", true, false)
	draft := create("1.6", false, false)
	if err := s.Activate(ctx, system.PlaybookID); !errors.Is(err, audit.ErrSystemPlaybook) {
		t.Fatalf("Activate still refuses a system playbook, got %v", err)
	}
	if err := s.Activate(ctx, draft.PlaybookID); err != nil {
		t.Fatal(err)
	}
	if got := activeVersions(); len(got) != 1 || got[0] != "1.6" {
		t.Fatalf("active = %v, want [1.6]", got)
	}

	act, err := s.Rollback(ctx, system.PlaybookID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if act.PreviousPlaybookID != draft.PlaybookID || act.PreviousVersion != "1.6" || act.SeriesID != "pbs_pg_rollback" {
		t.Errorf("activation = %+v", act)
	}
	if got := activeVersions(); len(got) != 1 || got[0] != "1.5" {
		t.Errorf("after the rollback active = %v, want [1.5]", got)
	}
	if _, err := s.Rollback(ctx, system.PlaybookID); !errors.Is(err, audit.ErrAlreadyActive) {
		t.Errorf("rolling back to the active version = %v, want ErrAlreadyActive", err)
	}

	ev := audit.NewPlaybookActivationEvent(audit.PlaybookActivation{
		Kind: audit.ActivationRollback, PlaybookID: system.PlaybookID, SeriesID: "pbs_pg_rollback", Version: "1.5",
		PreviousPlaybookID: draft.PlaybookID, PreviousVersion: "1.6", By: "alice", Reason: "1.6 was slower", ActivatedAt: time.Now().UTC(),
	})
	if err := store.Record(ctx, ev); err != nil {
		t.Fatalf("Record the activation event: %v", err)
	}
	got, err := store.Query(ctx, audit.QueryOptions{EventType: audit.EventTypePlaybookActivated, Limit: 5})
	if err != nil || len(got) != 1 || got[0].PlaybookActivation == nil || got[0].PlaybookActivation.Reason != "1.6 was slower" {
		t.Fatalf("stored activation event: %v %+v", err, got)
	}
	if !audit.VerifyEventHash(&got[0]) {
		t.Error("the stored activation event does not verify")
	}
}
