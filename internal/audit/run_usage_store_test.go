package audit

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func newRunUsageTestStore(t *testing.T) *RunUsageStore {
	t.Helper()
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	us, err := NewRunUsageStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return us
}

func report(calls, in, out int64) RunUsage {
	return RunUsage{ModelVendor: "anthropic", ModelName: "claude-haiku-4-5", AgentBuild: "v0.37.0-abc1234",
		LLMCalls: calls, InputTokens: in, OutputTokens: out, UsageReported: true}
}

// runUsageSuite is what the record must do on any database.
func runUsageSuite(t *testing.T, us *RunUsageStore) {
	t.Helper()
	ctx := context.Background()

	// Nothing reported: not an empty record, no record.
	if _, err := us.Get(ctx, "plr_none"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("a run nothing was reported for: %v, want sql.ErrNoRows", err)
	}

	// The first report, and reports that add to it.
	first := report(3, 1200, 340)
	first.RunID = "plr_a"
	got, err := us.Add(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if got.ModelName != "claude-haiku-4-5" || got.AgentBuild != "v0.37.0-abc1234" || got.LLMCalls != 3 || got.InputTokens != 1200 ||
		got.OutputTokens != 340 || got.TotalTokens() != 1540 || !got.UsageReported || got.MixedModels || got.UpdatedAt.IsZero() {
		t.Fatalf("first report: %+v", got)
	}
	second := report(2, 800, 60)
	second.RunID = "plr_a"
	got, err = us.Add(ctx, second)
	if err != nil {
		t.Fatal(err)
	}
	if got.LLMCalls != 5 || got.InputTokens != 2000 || got.OutputTokens != 400 || got.MixedModels {
		t.Errorf("two reports for one run must add up, and the same model is not mixed: %+v", got)
	}

	// Another run's usage is its own.
	other := report(1, 10, 5)
	other.RunID = "plr_b"
	if g, _ := us.Add(ctx, other); g.LLMCalls != 1 || g.InputTokens != 10 {
		t.Errorf("another run: %+v", g)
	}
	if g, _ := us.Get(ctx, "plr_a"); g.LLMCalls != 5 {
		t.Errorf("a report for another run changed this one: %+v", g)
	}

	// A different model, vendor or build within one run: the first stays, and it is said to be mixed.
	for name, mutate := range map[string]func(*RunUsage){
		"another model":  func(u *RunUsage) { u.ModelName = "claude-sonnet-5-5" },
		"another vendor": func(u *RunUsage) { u.ModelVendor = "google" },
		"another build":  func(u *RunUsage) { u.AgentBuild = "v0.36.0-ffff000" },
	} {
		id := "plr_mixed_" + name
		a := report(1, 1, 1)
		a.RunID = id
		if _, err := us.Add(ctx, a); err != nil {
			t.Fatal(err)
		}
		b := report(1, 1, 1)
		b.RunID = id
		mutate(&b)
		g, err := us.Add(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		if !g.MixedModels || g.ModelName != "claude-haiku-4-5" || g.ModelVendor != "anthropic" || g.AgentBuild != "v0.37.0-abc1234" {
			t.Errorf("%s: %+v, want mixed, with the first report's model, vendor and build kept", name, g)
		}
		// And it stays mixed.
		c := report(1, 1, 1)
		c.RunID = id
		if g, _ := us.Add(ctx, c); !g.MixedModels {
			t.Errorf("%s: a later report with the first model cleared the flag", name)
		}
	}

	// A report that names no model (an agent that could not) does not make the run mixed, and does not erase what is known.
	blank := RunUsage{RunID: "plr_a", LLMCalls: 1}
	if g, _ := us.Add(ctx, blank); g.MixedModels || g.ModelName != "claude-haiku-4-5" || g.LLMCalls != 6 {
		t.Errorf("a report with no model: %+v", g)
	}

	// Tokens unknown are not tokens of zero: a run whose responses carried no usage says so.
	unknown := RunUsage{RunID: "plr_unknown", ModelVendor: "x", ModelName: "m", LLMCalls: 4}
	g, err := us.Add(ctx, unknown)
	if err != nil || g.UsageReported || g.LLMCalls != 4 || g.TotalTokens() != 0 {
		t.Errorf("a run with no usage reported: %+v, %v", g, err)
	}
	// ...until one report carries it, and then it is reported.
	if g, _ := us.Add(ctx, RunUsage{RunID: "plr_unknown", LLMCalls: 1, InputTokens: 7, OutputTokens: 1, UsageReported: true}); !g.UsageReported || g.InputTokens != 7 {
		t.Errorf("after a report with usage: %+v", g)
	}

	// Refused: no run, negative counts.
	if _, err := us.Add(ctx, RunUsage{LLMCalls: 1}); err == nil {
		t.Error("a report with no run id was accepted")
	}
	for _, bad := range []RunUsage{{RunID: "plr_x", LLMCalls: -1}, {RunID: "plr_x", InputTokens: -1}, {RunID: "plr_x", OutputTokens: -5}} {
		if _, err := us.Add(ctx, bad); err == nil {
			t.Errorf("a negative count was accepted: %+v", bad)
		}
	}
	if _, err := us.Get(ctx, "plr_x"); !errors.Is(err, sql.ErrNoRows) {
		t.Error("a refused report left a record")
	}

	// Twenty reports at once for one run: every one counts. This is why the add is one statement and not a read and a write.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			u := report(1, 10, 5)
			u.RunID = "plr_race"
			if _, err := us.Add(ctx, u); err != nil {
				t.Errorf("concurrent report: %v", err)
			}
		}()
	}
	wg.Wait()
	if g, _ := us.Get(ctx, "plr_race"); g.LLMCalls != 20 || g.InputTokens != 200 || g.OutputTokens != 100 || g.MixedModels {
		t.Errorf("20 concurrent reports of 1 call, 10 in, 5 out: %+v, want 20, 200, 100", g)
	}
}

func TestRunUsageStore_Suite(t *testing.T) { runUsageSuite(t, newRunUsageTestStore(t)) }

func TestRunUsage_TotalTokens(t *testing.T) {
	if got := (RunUsage{InputTokens: 7, OutputTokens: 3}).TotalTokens(); got != 10 {
		t.Errorf("TotalTokens = %d", got)
	}
}
