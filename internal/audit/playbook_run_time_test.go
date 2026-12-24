package audit

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func newRunTimeStore(t *testing.T) *PlaybookRunStore {
	t.Helper()
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	rs, err := NewPlaybookRunStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

// A run's duration is read from its start and finish, by the estimate and by the exercise record. The finish is written in UTC, so
// the start has to be too, whatever zone the caller's time is in: a start written as local wall time and read back as UTC puts the
// two hours apart, and every duration off by the zone's offset.
func TestPlaybookRunStore_AStartInAnotherZoneKeepsItsInstant(t *testing.T) {
	rs := newRunTimeStore(t)
	ctx := context.Background()
	zone := time.FixedZone("UTC+5", 5*3600)
	start := time.Date(2026, 12, 1, 17, 0, 0, 0, zone) // 12:00:00 UTC
	r := &PlaybookRun{RunID: "plr_zone0001", SeriesID: "s", StartedAt: start, CompletedAt: start.Add(37 * time.Second)}
	if err := rs.Record(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, err := rs.GetByRunID(ctx, "plr_zone0001")
	if err != nil {
		t.Fatal(err)
	}
	if !got.StartedAt.Equal(start) {
		t.Errorf("started_at = %s, want the instant %s", got.StartedAt.UTC().Format(time.RFC3339), start.UTC().Format(time.RFC3339))
	}
	if d := got.CompletedAt.Sub(got.StartedAt); d != 37*time.Second {
		t.Errorf("duration = %s, want 37s", d)
	}
}

// The real path: a run is recorded when it starts and finished by Update, which stamps the finish itself.
func TestPlaybookRunStore_AStartedThenUpdatedRunHasTheDurationBetweenThem(t *testing.T) {
	rs := newRunTimeStore(t)
	ctx := context.Background()
	start := time.Now().UTC().Add(-40 * time.Second).Truncate(time.Second)
	if err := rs.Record(ctx, &PlaybookRun{RunID: "plr_life0001", SeriesID: "s", StartedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := rs.Update(ctx, "plr_life0001", OutcomeResolved, "", "", "", "", "", nil, false, ""); err != nil {
		t.Fatal(err)
	}
	got, err := rs.GetByRunID(ctx, "plr_life0001")
	if err != nil {
		t.Fatal(err)
	}
	if d := got.CompletedAt.Sub(got.StartedAt); d < 39*time.Second || d > 42*time.Second {
		t.Errorf("duration = %s, want about 40s", d)
	}
}
