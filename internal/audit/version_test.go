package audit

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestCompareVersions(t *testing.T) {
	sign := func(n int) int {
		switch {
		case n < 0:
			return -1
		case n > 0:
			return 1
		}
		return 0
	}
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2", "1.10", -1}, // a string comparison puts "1.10" first
		{"1.9", "1.10", -1},
		{"1.10", "1.2", 1},
		{"1.2", "1.2", 0},
		{"1.2", "1.2.1", -1},
		{"1.2.1", "1.2", 1},
		{"2", "1.9", 1},
		{"2.0", "1.10", 1},
		{"", "1.0", -1},
		{"", "", 0},
		{"1.a", "1.b", -1}, // not numbers: as text
	} {
		if got := sign(CompareVersions(c.a, c.b)); got != c.want {
			t.Errorf("CompareVersions(%q, %q) sign = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

// TestPlaybookRunStore_StatsByVersion_ReleaseOrder: the stats come back in release
// order, "1.2" and "1.9" before "1.10", whatever order the query returns them in.
func TestPlaybookRunStore_StatsByVersion_ReleaseOrder(t *testing.T) {
	ctx := context.Background()
	raw, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	runStore, err := NewPlaybookRunStore(raw.DB(), false)
	if err != nil {
		t.Fatalf("NewPlaybookRunStore: %v", err)
	}
	pbStore, err := NewPlaybookStore(raw.DB(), false)
	if err != nil {
		t.Fatalf("NewPlaybookStore: %v", err)
	}
	if _, err := NewPlaybookRunStepStore(raw.DB(), false); err != nil {
		t.Fatalf("NewPlaybookRunStepStore: %v", err)
	}
	if _, err := NewRunEvaluationStore(raw.DB(), false); err != nil {
		t.Fatalf("NewRunEvaluationStore: %v", err)
	}

	const seriesID = "pbs_release_order"
	now := time.Now().UTC()
	// Created in an order that is neither release order nor text order.
	for i, v := range []string{"1.9", "1.10", "1.2"} {
		pb := &Playbook{Name: "Order " + v, SeriesID: seriesID, Version: v, ExecutionMode: "agent", ProblemClass: "test"}
		if err := pbStore.Create(ctx, pb); err != nil {
			t.Fatalf("Create %s: %v", v, err)
		}
		if err := runStore.Record(ctx, &PlaybookRun{
			RunID: "plr_order_" + v, PlaybookID: pb.PlaybookID, SeriesID: seriesID, Outcome: "resolved",
			StartedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("Record %s: %v", v, err)
		}
	}

	versions, err := runStore.StatsByVersion(ctx, seriesID)
	if err != nil {
		t.Fatalf("StatsByVersion: %v", err)
	}
	var got []string
	for _, v := range versions {
		got = append(got, v.Version)
	}
	if len(got) != 3 || got[0] != "1.2" || got[1] != "1.9" || got[2] != "1.10" {
		t.Errorf("versions = %v, want [1.2 1.9 1.10]", got)
	}
}
