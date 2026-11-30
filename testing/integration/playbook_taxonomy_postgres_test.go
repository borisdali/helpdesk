//go:build integration

package integration

import (
	"context"
	"reflect"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func pgTaxonomy(version string, classes ...string) *audit.RootCauseClassification {
	return &audit.RootCauseClassification{
		Version:      version,
		Classes:      classes,
		Descriptions: map[string]string{classes[0]: "what " + classes[0] + " means"},
	}
}

// A new version of a series takes the series' root-cause taxonomy when it has none
// (at creation, and at activation for a draft made before drafts did), keeps its
// own when it has one, and the series' active version still carries one after the
// swap. The same behaviour the SQLite unit tests check, on the Postgres backend:
// the lookup orders by is_active and created_at and compares the stored JSON text.
func TestPlaybookStore_TaxonomyInheritance_Postgres(t *testing.T) {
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

	create := func(version, source string, active bool, rcc *audit.RootCauseClassification) *audit.Playbook {
		t.Helper()
		pb := &audit.Playbook{
			Name: "pg taxonomy " + version, SeriesID: "pbs_pg_taxonomy", Version: version, Source: source,
			IsActive: active, ExecutionMode: "agent", ProblemClass: "test", RootCauseClasses: rcc,
		}
		if err := s.Create(ctx, pb); err != nil {
			t.Fatalf("Create %s: %v", version, err)
		}
		time.Sleep(2 * time.Millisecond) // created_at orders the versions
		return pb
	}
	taxonomyOf := func(id string) *audit.RootCauseClassification {
		t.Helper()
		got, err := s.Get(ctx, id)
		if err != nil {
			t.Fatalf("Get %s: %v", id, err)
		}
		return got.RootCauseClasses
	}

	want := pgTaxonomy("1.2", "oom-kill", "disk-full", "bad-config")
	create("1.0", "manual", true, want)

	inherited := create("1.1", "generated", false, nil)
	if got := taxonomyOf(inherited.PlaybookID); !reflect.DeepEqual(got, want) {
		t.Errorf("a draft takes the series' taxonomy, version and descriptions included:\n got  %+v\n want %+v", got, want)
	}

	own := pgTaxonomy("2.0", "x", "y")
	kept := create("1.2", "generated", false, own)
	if got := taxonomyOf(kept.PlaybookID); !reflect.DeepEqual(got, own) {
		t.Errorf("a draft with its own taxonomy keeps it, got %+v", got)
	}

	// A draft stored before drafts inherited one: it takes the series' on activation.
	old := create("1.3", "generated", false, nil)
	if _, err := store.DB().ExecContext(ctx, `UPDATE playbooks SET root_cause_classes = ? WHERE playbook_id = ?`, "{}", old.PlaybookID); err != nil {
		t.Fatalf("clear the taxonomy: %v", err)
	}
	if got := taxonomyOf(old.PlaybookID); got != nil {
		t.Fatalf("the test needs a draft with none, got %+v", got)
	}
	if err := s.Activate(ctx, old.PlaybookID); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	got, err := s.Get(ctx, old.PlaybookID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsActive || !reflect.DeepEqual(got.RootCauseClasses, want) {
		t.Errorf("activating takes the taxonomy of the version it replaces: active=%v taxonomy=%+v", got.IsActive, got.RootCauseClasses)
	}
	active, err := s.List(ctx, audit.PlaybookListQuery{ActiveOnly: true, SeriesID: "pbs_pg_taxonomy"})
	if err != nil || len(active) != 1 || active[0].RootCauseClasses == nil {
		t.Errorf("the active version of the series must carry a taxonomy: %v %+v", err, active)
	}
}

// The per-version stats come back in release order on Postgres, whatever order the
// query returns the versions in: "1.2" and "1.9" before "1.10".
func TestPlaybookRunStore_StatsByVersionReleaseOrder_Postgres(t *testing.T) {
	dsn := postgresTestDSN(t)
	store, err := audit.NewStore(audit.StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	pbs, err := audit.NewPlaybookStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("NewPlaybookStore: %v", err)
	}
	runs, err := audit.NewPlaybookRunStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("NewPlaybookRunStore: %v", err)
	}
	// StatsByVersion joins the step and evaluation tables, so they must exist.
	if _, err := audit.NewPlaybookRunStepStore(store.DB(), store.IsPostgres()); err != nil {
		t.Fatalf("NewPlaybookRunStepStore: %v", err)
	}
	if _, err := audit.NewRunEvaluationStore(store.DB(), store.IsPostgres()); err != nil {
		t.Fatalf("NewRunEvaluationStore: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	const series = "pbs_pg_release_order"
	now := time.Now().UTC()
	for i, v := range []string{"1.9", "1.10", "1.2"} {
		pb := &audit.Playbook{Name: "order " + v, SeriesID: series, Version: v, ExecutionMode: "agent", ProblemClass: "test"}
		if err := pbs.Create(ctx, pb); err != nil {
			t.Fatalf("Create %s: %v", v, err)
		}
		if err := runs.Record(ctx, &audit.PlaybookRun{
			RunID: "plr_pg_order_" + v, PlaybookID: pb.PlaybookID, SeriesID: series, Outcome: "resolved",
			StartedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("Record %s: %v", v, err)
		}
	}
	stats, err := runs.StatsByVersion(ctx, series)
	if err != nil {
		t.Fatalf("StatsByVersion: %v", err)
	}
	var got []string
	for _, v := range stats {
		got = append(got, v.Version)
	}
	if len(got) != 3 || got[0] != "1.2" || got[1] != "1.9" || got[2] != "1.10" {
		t.Errorf("versions = %v, want [1.2 1.9 1.10]", got)
	}
}
