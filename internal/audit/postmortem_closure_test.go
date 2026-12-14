package audit

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func closureStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "audit.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestPostmortemClosure_Validate(t *testing.T) {
	ok := PostmortemClosure{RunID: "plr_1", Kind: ClosureAccepted, Reason: "the objective was a lab setting", ClosedBy: "alice@example.com"}
	if err := ok.Validate(); err != nil {
		t.Fatalf("a valid closure was refused: %v", err)
	}
	policy := ok
	policy.Kind, policy.Ref = ClosurePolicy, "CHG-1042"
	if err := policy.Validate(); err != nil {
		t.Fatalf("a valid policy closure was refused: %v", err)
	}

	for _, c := range []struct {
		name   string
		mutate func(*PostmortemClosure)
		want   string
	}{
		{"no run", func(c *PostmortemClosure) { c.RunID = "  " }, "entry run"},
		{"a kind that is a lesson", func(c *PostmortemClosure) { c.Kind = "lesson" }, "a lesson is filed with --lesson"},
		{"an unknown kind", func(c *PostmortemClosure) { c.Kind = "ignored" }, "kind must be"},
		{"anonymous", func(c *PostmortemClosure) { c.ClosedBy = "" }, "no anonymous closures"},
		{"no reason", func(c *PostmortemClosure) { c.Reason = " " }, "say why"},
		{"a reason that is too long", func(c *PostmortemClosure) { c.Reason = strings.Repeat("x", maxClosureReasonLen+1) }, "the limit is 1000"},
		{"a policy change with no ref", func(c *PostmortemClosure) { c.Kind, c.Ref = ClosurePolicy, "" }, "give a ref"},
		{"an owner that is too long", func(c *PostmortemClosure) { c.Owner = strings.Repeat("o", maxClosureFieldLen+1) }, "at most 200"},
	} {
		c2 := ok
		c.mutate(&c2)
		err := c2.Validate()
		if err == nil || !errors.Is(err, ErrClosureInvalid) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want ErrClosureInvalid mentioning %q", c.name, err, c.want)
		}
	}
}

func TestRecordPostmortemClosure_IsOneChainedEventAndReadsBack(t *testing.T) {
	ctx := context.Background()
	s := closureStore(t)
	ev, err := s.RecordPostmortemClosure(ctx, PostmortemClosure{
		RunID: " plr_1 ", Kind: ClosurePolicy, Reason: " moved the rto to 90m ", ClosedBy: "alice@example.com", Owner: "bob@example.com", Ref: "CHG-1042"})
	if err != nil {
		t.Fatal(err)
	}
	if ev.EventType != EventTypePostmortemClosure || ev.EventHash == "" || ev.PostmortemClosure.RunID != "plr_1" || ev.PostmortemClosure.Reason != "moved the rto to 90m" {
		t.Errorf("event = %+v, payload = %+v (the person's words are trimmed and otherwise untouched)", ev, ev.PostmortemClosure)
	}
	got, err := s.PostmortemClosures(ctx, "plr_1")
	if err != nil || len(got) != 1 {
		t.Fatalf("closures = %+v, %v", got, err)
	}
	c := got[0]
	if c.Kind != ClosurePolicy || c.ClosedBy != "alice@example.com" || c.Owner != "bob@example.com" || c.Ref != "CHG-1042" || c.Reason != "moved the rto to 90m" || c.At.IsZero() || c.EventID != ev.EventID {
		t.Errorf("read back = %+v", c)
	}
	if st, _ := s.VerifyIntegrity(ctx); !st.Valid || st.TotalEvents != 1 {
		t.Errorf("status = %+v: a closure is one ordinary event in the chain", st)
	}
}

// It is the record that a named person decided what came of a breach: change who, why or which
// incident afterwards and the chain says so.
func TestPostmortemClosure_CannotBeEditedAfterwards(t *testing.T) {
	var evs []Event
	prev := GenesisHash
	for i, c := range []PostmortemClosure{
		{RunID: "plr_1", Kind: ClosureAccepted, Reason: "a lab objective", ClosedBy: "alice@example.com"},
		{RunID: "plr_2", Kind: ClosureAccepted, Reason: "second", ClosedBy: "alice@example.com"},
	} {
		c := c
		e := Event{EventID: "pmc_" + string(rune('a'+i)), EventType: EventTypePostmortemClosure, Session: Session{ID: "postmortem-closure"}, PostmortemClosure: &c}
		e = rechain(e, prev)
		prev = e.EventHash
		evs = append(evs, e)
	}
	if a := AnalyzeChain(evs); len(a.Problems) != 0 {
		t.Fatalf("setup: %+v", a.Problems)
	}
	for _, edit := range []struct {
		name string
		do   func(*PostmortemClosure)
	}{
		{"the reason", func(c *PostmortemClosure) { c.Reason = "nothing to see" }},
		{"who closed it", func(c *PostmortemClosure) { c.ClosedBy = "someone@example.com" }},
		{"which incident", func(c *PostmortemClosure) { c.RunID = "plr_other" }},
		{"the kind", func(c *PostmortemClosure) { c.Kind = ClosurePolicy }},
	} {
		edited := append([]Event{}, evs...)
		cp := *edited[0].PostmortemClosure
		edit.do(&cp)
		edited[0].PostmortemClosure = &cp
		a := AnalyzeChain(edited)
		found := false
		for _, p := range a.Problems {
			found = found || (p.Kind == ChainInvalidHash && p.EventID == edited[0].EventID)
		}
		if !found || a.State() != ChainBroken {
			t.Errorf("editing %s went unnoticed: state = %s, problems = %+v", edit.name, a.State(), a.Problems)
		}
	}
}

func TestPostmortemClosures_OldestFirstFilteredByRunAndRefusedWhenInvalid(t *testing.T) {
	ctx := context.Background()
	s := closureStore(t)
	rec := func(run, kind, reason string) {
		t.Helper()
		if _, err := s.RecordPostmortemClosure(ctx, PostmortemClosure{RunID: run, Kind: kind, Reason: reason, ClosedBy: "alice@example.com", Ref: "T-1"}); err != nil {
			t.Fatal(err)
		}
	}
	rec("plr_1", ClosureAccepted, "first")
	rec("plr_2", ClosureAccepted, "another incident")
	rec("plr_1", ClosurePolicy, "second, supersedes the first")

	one, _ := s.PostmortemClosures(ctx, "plr_1")
	if len(one) != 2 || one[0].Reason != "first" || one[1].Reason != "second, supersedes the first" {
		t.Errorf("plr_1 = %+v, want both, oldest first: the earlier one stays in the trail", one)
	}
	if all, _ := s.PostmortemClosures(ctx, ""); len(all) != 3 {
		t.Errorf("all = %d, want 3", len(all))
	}
	if none, _ := s.PostmortemClosures(ctx, "plr_none"); len(none) != 0 {
		t.Errorf("none = %+v", none)
	}

	before, _ := s.VerifyIntegrity(ctx)
	if _, err := s.RecordPostmortemClosure(ctx, PostmortemClosure{RunID: "plr_1", Kind: "bogus", Reason: "r", ClosedBy: "a@b.c"}); !errors.Is(err, ErrClosureInvalid) {
		t.Errorf("err = %v, want ErrClosureInvalid", err)
	}
	if after, _ := s.VerifyIntegrity(ctx); after.TotalEvents != before.TotalEvents {
		t.Error("a refused closure wrote an event")
	}
}
