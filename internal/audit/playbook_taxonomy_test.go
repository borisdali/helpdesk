package audit

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func newTaxonomyTestStore(t *testing.T) (*PlaybookStore, func(id, rcc string)) {
	t.Helper()
	raw, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	s, err := NewPlaybookStore(raw.DB(), false)
	if err != nil {
		t.Fatalf("NewPlaybookStore: %v", err)
	}
	// setRaw writes a stored root_cause_classes value directly, to make a draft as it
	// was before drafts inherited a taxonomy.
	setRaw := func(id, rcc string) {
		t.Helper()
		if _, err := raw.DB().Exec(`UPDATE playbooks SET root_cause_classes = ? WHERE playbook_id = ?`, rcc, id); err != nil {
			t.Fatalf("set root_cause_classes: %v", err)
		}
	}
	return s, setRaw
}

func taxonomy(version string, classes ...string) *RootCauseClassification {
	return &RootCauseClassification{
		Version:      version,
		Classes:      classes,
		Descriptions: map[string]string{classes[0]: "what " + classes[0] + " means"},
	}
}

func createVersion(t *testing.T, s *PlaybookStore, series, version, source string, active bool, rcc *RootCauseClassification) *Playbook {
	t.Helper()
	pb := &Playbook{
		Name: "Test " + version, SeriesID: series, Version: version, Source: source, IsActive: active,
		ExecutionMode: "agent", ProblemClass: "test", RootCauseClasses: rcc,
	}
	if err := s.Create(context.Background(), pb); err != nil {
		t.Fatalf("Create %s: %v", version, err)
	}
	time.Sleep(2 * time.Millisecond) // created_at orders the versions
	return pb
}

func stored(t *testing.T, s *PlaybookStore, id string) *RootCauseClassification {
	t.Helper()
	got, err := s.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get %s: %v", id, err)
	}
	return got.RootCauseClasses
}

func TestPlaybookStore_Create_InheritsTheSeriesTaxonomy(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	want := taxonomy("1.2", "oom-kill", "disk-full", "bad-config")
	createVersion(t, s, "pbs_inherit", "1.0", "manual", true, want)

	draft := createVersion(t, s, "pbs_inherit", "1.1", "generated", false, nil)
	got := stored(t, s, draft.PlaybookID)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a draft takes the taxonomy of the series, its version and descriptions included:\n got  %+v\n want %+v", got, want)
	}
}

func TestPlaybookStore_Create_KeepsItsOwnTaxonomy(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_own", "1.0", "manual", true, taxonomy("1.0", "a", "b", "c"))

	own := taxonomy("2.0", "x", "y")
	draft := createVersion(t, s, "pbs_own", "1.1", "generated", false, own)
	if got := stored(t, s, draft.PlaybookID); !reflect.DeepEqual(got, own) {
		t.Errorf("a draft that carries a taxonomy keeps it, got %+v", got)
	}
}

func TestPlaybookStore_Create_NothingToInherit(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_none", "1.0", "manual", true, nil)
	draft := createVersion(t, s, "pbs_none", "1.1", "generated", false, nil)
	if got := stored(t, s, draft.PlaybookID); got != nil {
		t.Errorf("a series with no taxonomy gives none, got %+v", got)
	}

	// A taxonomy in another series is not this series'.
	createVersion(t, s, "pbs_other", "1.0", "manual", true, taxonomy("1.0", "a", "b", "c"))
	if got := stored(t, s, createVersion(t, s, "pbs_none", "1.2", "generated", false, nil).PlaybookID); got != nil {
		t.Errorf("another series' taxonomy was taken: %+v", got)
	}

	// A brand-new series (no series id given) has nothing to inherit either.
	fresh := &Playbook{Name: "Fresh", Source: "generated", ExecutionMode: "agent", ProblemClass: "test"}
	if err := s.Create(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, s, fresh.PlaybookID); got != nil {
		t.Errorf("a new series has no taxonomy, got %+v", got)
	}
}

func TestPlaybookStore_Create_FallsBackToTheMostRecentWhenNoneIsActive(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_fallback", "1.0", "manual", false, taxonomy("1.0", "old-a", "old-b"))
	newer := taxonomy("1.1", "new-a", "new-b")
	createVersion(t, s, "pbs_fallback", "1.1", "manual", false, newer)

	draft := createVersion(t, s, "pbs_fallback", "1.2", "generated", false, nil)
	if got := stored(t, s, draft.PlaybookID); !reflect.DeepEqual(got, newer) {
		t.Errorf("with no active version the most recent taxonomy is taken, got %+v", got)
	}
}

func TestPlaybookStore_Create_PrefersTheActiveVersionsTaxonomy(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	active := taxonomy("1.0", "active-a", "active-b")
	createVersion(t, s, "pbs_prefer", "1.0", "manual", true, active)
	createVersion(t, s, "pbs_prefer", "1.1", "manual", false, taxonomy("9.9", "newer-a", "newer-b")) // newer, inactive

	draft := createVersion(t, s, "pbs_prefer", "1.2", "generated", false, nil)
	if got := stored(t, s, draft.PlaybookID); !reflect.DeepEqual(got, active) {
		t.Errorf("the active version's taxonomy wins over a newer inactive one, got %+v", got)
	}
}

func TestPlaybookStore_Create_ASystemPlaybookIsLeftAsItIs(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_sys", "1.0", "manual", true, taxonomy("1.0", "a", "b", "c"))

	sys := &Playbook{Name: "System", SeriesID: "pbs_sys", Version: "1.1", Source: "system", IsSystem: true, ExecutionMode: "agent", ProblemClass: "test"}
	if err := s.Create(context.Background(), sys); err != nil {
		t.Fatal(err)
	}
	if got := stored(t, s, sys.PlaybookID); got != nil {
		t.Errorf("what the seeder writes is what ships, got %+v", got)
	}
}

func TestPlaybookStore_Activate_InheritsForADraftMadeBeforeDraftsDid(t *testing.T) {
	s, setRaw := newTaxonomyTestStore(t)
	want := taxonomy("1.0", "oom-kill", "disk-full", "bad-config")
	createVersion(t, s, "pbs_act", "1.0", "manual", true, want)
	draft := createVersion(t, s, "pbs_act", "1.1", "generated", false, nil)
	setRaw(draft.PlaybookID, "{}") // as it was stored before drafts inherited a taxonomy
	if got := stored(t, s, draft.PlaybookID); got != nil {
		t.Fatalf("the test needs a draft with none, got %+v", got)
	}

	if err := s.Activate(context.Background(), draft.PlaybookID); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	got, err := s.Get(context.Background(), draft.PlaybookID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsActive || !reflect.DeepEqual(got.RootCauseClasses, want) {
		t.Errorf("activating takes the taxonomy of the version it replaces: active=%v taxonomy=%+v", got.IsActive, got.RootCauseClasses)
	}
	// The series can still classify its incidents: the active version has a taxonomy.
	active, err := s.List(context.Background(), PlaybookListQuery{ActiveOnly: true, SeriesID: "pbs_act"})
	if err != nil || len(active) != 1 || active[0].RootCauseClasses == nil {
		t.Errorf("the active version of the series must carry a taxonomy: %v %+v", err, active)
	}
}

func TestPlaybookStore_Activate_KeepsItsOwnTaxonomy(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_actown", "1.0", "manual", true, taxonomy("1.0", "a", "b", "c"))
	own := taxonomy("2.0", "x", "y")
	draft := createVersion(t, s, "pbs_actown", "1.1", "generated", false, own)

	if err := s.Activate(context.Background(), draft.PlaybookID); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if got := stored(t, s, draft.PlaybookID); !reflect.DeepEqual(got, own) {
		t.Errorf("a draft with its own taxonomy keeps it when activated, got %+v", got)
	}
}

func TestPlaybookStore_Activate_WithNothingToInherit(t *testing.T) {
	s, _ := newTaxonomyTestStore(t)
	createVersion(t, s, "pbs_actnone", "1.0", "manual", true, nil)
	draft := createVersion(t, s, "pbs_actnone", "1.1", "generated", false, nil)

	if err := s.Activate(context.Background(), draft.PlaybookID); err != nil {
		t.Fatalf("Activate must still succeed: %v", err)
	}
	got, err := s.Get(context.Background(), draft.PlaybookID)
	if err != nil || !got.IsActive || got.RootCauseClasses != nil {
		t.Errorf("active=%v taxonomy=%+v err=%v", got.IsActive, got.RootCauseClasses, err)
	}
}

func TestParseTaxonomy(t *testing.T) {
	for _, raw := range []string{"", "{}", "null", "not json", `{"version":"1.0","classes":[]}`} {
		if got := parseTaxonomy(raw); got != nil {
			t.Errorf("parseTaxonomy(%q) = %+v, want nil", raw, got)
		}
	}
	got := parseTaxonomy(`{"version":"1.3","classes":["a","b"],"descriptions":{"a":"x"}}`)
	if got == nil || got.Version != "1.3" || len(got.Classes) != 2 || got.Descriptions["a"] != "x" {
		t.Errorf("parseTaxonomy = %+v", got)
	}
}
