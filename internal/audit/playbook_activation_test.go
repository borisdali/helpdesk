package audit

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func createSystemVersion(t *testing.T, s *PlaybookStore, series, version string, active bool) *Playbook {
	t.Helper()
	pb := &Playbook{
		Name: "System " + version, SeriesID: series, Version: version, Source: "system", IsSystem: true, IsActive: active,
		ExecutionMode: "agent", ProblemClass: "test",
	}
	if err := s.Create(context.Background(), pb); err != nil {
		t.Fatalf("Create system %s: %v", version, err)
	}
	time.Sleep(2 * time.Millisecond)
	return pb
}

func activeVersionOf(t *testing.T, s *PlaybookStore, series string) string {
	t.Helper()
	pbs, err := s.List(context.Background(), PlaybookListQuery{SeriesID: series, ActiveOnly: true, IncludeSystem: true})
	if err != nil || len(pbs) != 1 {
		t.Fatalf("the series must have exactly one active version: %v %d", err, len(pbs))
	}
	return pbs[0].Version
}

// A system version, which Activate refuses, can be put back with Rollback: that is how a
// version that turned out worse is undone. What was active before is reported, and the
// series still has exactly one active version.
func TestRollback_PutsBackASystemVersion(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	ctx := context.Background()
	system := createSystemVersion(t, s, "pbs_rb", "1.5", true)
	draft := createVersion(t, s, "pbs_rb", "1.6", "generated", false, nil)

	if err := s.Activate(ctx, system.PlaybookID); !errors.Is(err, ErrSystemPlaybook) {
		t.Fatalf("Activate still refuses a system playbook, got %v", err)
	}
	if err := s.Activate(ctx, draft.PlaybookID); err != nil {
		t.Fatal(err)
	}
	if got := activeVersionOf(t, s, "pbs_rb"); got != "1.6" {
		t.Fatalf("active = %s, want 1.6", got)
	}

	act, err := s.Rollback(ctx, system.PlaybookID)
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if act.SeriesID != "pbs_rb" || act.PreviousPlaybookID != draft.PlaybookID || act.PreviousVersion != "1.6" {
		t.Errorf("activation = %+v, want previous 1.6 (%s)", act, draft.PlaybookID)
	}
	if got := activeVersionOf(t, s, "pbs_rb"); got != "1.5" {
		t.Errorf("after the rollback active = %s, want 1.5", got)
	}
}

// A non-system earlier version is rolled back to the same way.
func TestRollback_PutsBackAGeneratedVersion(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	ctx := context.Background()
	createSystemVersion(t, s, "pbs_rb2", "1.0", false)
	older := createVersion(t, s, "pbs_rb2", "1.1", "generated", true, nil)
	newer := createVersion(t, s, "pbs_rb2", "1.2", "generated", false, nil)
	if err := s.Activate(ctx, newer.PlaybookID); err != nil {
		t.Fatal(err)
	}
	act, err := s.Rollback(ctx, older.PlaybookID)
	if err != nil {
		t.Fatal(err)
	}
	if act.PreviousVersion != "1.2" || activeVersionOf(t, s, "pbs_rb2") != "1.1" {
		t.Errorf("rollback to 1.1: previous %q, active %s", act.PreviousVersion, activeVersionOf(t, s, "pbs_rb2"))
	}
}

func TestRollback_Refusals(t *testing.T) {
	s, setRaw := newTaxonomyTestStore(t)
	ctx := context.Background()
	active := createVersion(t, s, "pbs_rb3", "1.0", "generated", true, nil)

	if _, err := s.Rollback(ctx, active.PlaybookID); !errors.Is(err, ErrAlreadyActive) {
		t.Errorf("rolling back to the active version = %v, want ErrAlreadyActive", err)
	}
	if _, err := s.Rollback(ctx, "pb_no_such"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("rolling back to a missing version = %v, want ErrNoRows", err)
	}
	draft := createVersion(t, s, "pbs_rb3", "1.1", "generated", false, nil)
	setRaw(draft.PlaybookID, "{}")
	if _, err := s.db.ExecContext(ctx, `UPDATE playbooks SET version = '' WHERE playbook_id = ?`, draft.PlaybookID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Rollback(ctx, draft.PlaybookID); !errors.Is(err, ErrNotARollbackTarget) {
		t.Errorf("a draft with no version = %v, want ErrNotARollbackTarget", err)
	}
	if got := activeVersionOf(t, s, "pbs_rb3"); got != "1.0" {
		t.Errorf("a refused rollback changed the active version to %s", got)
	}
}

// Going back to a version that has no taxonomy takes the series' own, as Activate does:
// classification reads the active version, so a version without one would stop it.
func TestRollback_KeepsTheSeriesTaxonomy(t *testing.T) {
	s, setRaw := newTaxonomyTestStore(t)
	ctx := context.Background()
	want := taxonomy("1.1", "a", "b")
	old := createVersion(t, s, "pbs_rb4", "1.0", "generated", false, nil)
	setRaw(old.PlaybookID, "{}")
	cur := createVersion(t, s, "pbs_rb4", "1.1", "generated", true, want)
	_ = cur
	if _, err := s.Rollback(ctx, old.PlaybookID); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, old.PlaybookID)
	if err != nil || got.RootCauseClasses == nil || got.RootCauseClasses.Version != "1.1" {
		t.Errorf("the rolled-back version must carry the series' taxonomy: %v %+v", err, got.RootCauseClasses)
	}
}

// The event is covered by the hash, and an event without one hashes exactly as before.
func TestComputeEventHash_CoversThePlaybookActivation(t *testing.T) {
	ts := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	mk := func(reason string) *Event {
		e := NewPlaybookActivationEvent(PlaybookActivation{
			Kind: ActivationRollback, PlaybookID: "pb_1", SeriesID: "pbs_x", Version: "1.5",
			PreviousPlaybookID: "pb_2", PreviousVersion: "1.6", By: "alice", Reason: reason, ActivatedAt: ts,
		})
		e.EventID, e.Timestamp = "evt_a", ts
		return e
	}
	if ComputeEventHash(mk("slower")) == ComputeEventHash(mk("a different reason")) {
		t.Error("the reason is not part of the hash: it could be edited afterwards")
	}
	if ComputeEventHash(mk("x")) == legacyHash(mk("x")) {
		t.Error("an activation event hashes like one without a payload")
	}
	plain := &Event{EventID: "evt_p", Timestamp: ts, EventType: EventTypeDelegation, PrevHash: GenesisHash,
		Session: Session{ID: "s"}, Input: Input{UserQuery: "q"}}
	if ComputeEventHash(plain) != legacyHash(plain) {
		t.Error("an event without an activation must hash as it always did")
	}
}

// Through the store: a chain with activation events in it verifies, and a reason edited
// afterwards behind the store's back breaks it. This is what the hash coverage is for.
func TestStoreChain_VerifiesWithActivationEventsInIt(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	rec := func(e *Event) {
		t.Helper()
		if err := store.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	rec(&Event{EventType: EventTypeDelegation, Session: Session{ID: "s"}, Input: Input{UserQuery: "one"}})
	rec(NewPlaybookActivationEvent(PlaybookActivation{Kind: ActivationPromote, PlaybookID: "pb_2", SeriesID: "pbs_x", Version: "1.6",
		PreviousPlaybookID: "pb_1", PreviousVersion: "1.5", By: "alice", JudgeVerdict: "APPROVE", ActivatedAt: time.Now().UTC()}))
	rec(NewPlaybookActivationEvent(PlaybookActivation{Kind: ActivationRollback, PlaybookID: "pb_1", SeriesID: "pbs_x", Version: "1.5",
		PreviousPlaybookID: "pb_2", PreviousVersion: "1.6", By: "bob", Reason: "1.6 added a step", ActivatedAt: time.Now().UTC()}))
	rec(&Event{EventType: EventTypeDelegation, Session: Session{ID: "s"}, Input: Input{UserQuery: "four"}})

	st, err := store.VerifyIntegrity(ctx)
	if err != nil || !st.Valid || st.TotalEvents != 4 {
		t.Fatalf("chain with activations in it: %+v (%v)", st, err)
	}

	if _, err := store.DB().ExecContext(ctx,
		`UPDATE audit_events SET raw_json = REPLACE(raw_json, '1.6 added a step', 'looked fine') WHERE event_type = 'playbook_activated'`); err != nil {
		t.Fatal(err)
	}
	st, err = store.VerifyIntegrity(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Valid {
		t.Error("editing the reason of a recorded activation did not break the chain")
	}
}
