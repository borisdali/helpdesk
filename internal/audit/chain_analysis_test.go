package audit

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// linked returns n events chained one to the next, each with a valid hash.
func linked(n int) []Event {
	var evs []Event
	prev := GenesisHash
	for i := 0; i < n; i++ {
		e := Event{
			EventID:   fmt.Sprintf("evt_%02d", i),
			Timestamp: time.Date(2026, 12, 4, 1, 29, i, 0, time.UTC),
			EventType: EventTypeToolExecution,
			Session:   Session{ID: "s"},
			PrevHash:  prev,
		}
		e.EventHash = ComputeEventHash(&e)
		prev = e.EventHash
		evs = append(evs, e)
	}
	return evs
}

// rechain gives an event a predecessor and a valid hash for it.
func rechain(e Event, prev string) Event {
	e.PrevHash = prev
	e.EventHash = ComputeEventHash(&e)
	return e
}

// forkedAt is a chain in which the event at index 3 names the hash of event 1 as its
// predecessor, as event 2 does: the shape found in the dev audit database on 2026-12-10, where
// two writers appended from the same tip. Everything after it is chained from the later branch.
func forkedAt3() []Event {
	evs := linked(6)
	evs[3] = rechain(evs[3], evs[1].EventHash)
	for i := 4; i < len(evs); i++ {
		evs[i] = rechain(evs[i], evs[i-1].EventHash)
	}
	return evs
}

func TestAnalyzeChain_AHealthyChainHasNoProblems(t *testing.T) {
	a := AnalyzeChain(linked(8))
	if len(a.Problems) != 0 || a.State() != ChainValid {
		t.Errorf("problems = %+v, state = %s", a.Problems, a.State())
	}
	if got := AnalyzeChain(nil); len(got.Problems) != 0 || got.State() != ChainValid {
		t.Errorf("an empty chain is valid, got %+v", got)
	}
}

func TestAnalyzeChain_TwoWritersFromOneTipIsAForkNotATamper(t *testing.T) {
	evs := forkedAt3()
	a := AnalyzeChain(evs)
	if len(a.Problems) != 1 {
		t.Fatalf("problems = %+v, want exactly the one fork", a.Problems)
	}
	p := a.Problems[0]
	if p.Kind != ChainFork || p.Index != 3 || p.EventID != "evt_03" || p.SiblingID != "evt_02" || p.PrevHash != evs[1].EventHash {
		t.Errorf("problem = %+v, want a fork at evt_03 against evt_02 naming evt_01's hash", p)
	}
	if !strings.Contains(p.Detail, "two writers appended from the same tip") || !strings.Contains(p.Detail, "every hash is valid") {
		t.Errorf("the detail must say what a fork is, so nobody reads it as tampering: %q", p.Detail)
	}
	if a.State() != ChainForked {
		t.Errorf("state = %s, want %s", a.State(), ChainForked)
	}
	// And it is the status the rest of the system reads.
	st := VerifyChainStatus(evs)
	if st.Valid || st.State != ChainForked || st.Forks != 1 || st.ExplainedForks != 0 || st.BrokenAt != 3 || !strings.Contains(st.Error, "evt_03") {
		t.Errorf("status = %+v", st)
	}
}

// Verification does not stop at the first problem: the 1,800 events after the fork in the dev
// database were fine and the report has to say so.
func TestAnalyzeChain_KeepsGoingAfterTheFirstProblem(t *testing.T) {
	evs := forkedAt3()
	// Later, one event is altered after it was hashed.
	evs[5].Session.ID = "someone else"
	a := AnalyzeChain(evs)
	var kinds []string
	for _, p := range a.Problems {
		kinds = append(kinds, fmt.Sprintf("%s@%d", p.Kind, p.Index))
	}
	if strings.Join(kinds, ",") != "fork@3,invalid_hash@5" {
		t.Errorf("problems = %v, want the fork at 3 and the altered event at 5", kinds)
	}
	if a.State() != ChainBroken {
		t.Errorf("state = %s: a fork plus an altered event is broken, not merely forked", a.State())
	}
}

func TestAnalyzeChain_ARemovedEventIsABrokenLinkNotAFork(t *testing.T) {
	evs := linked(6)
	evs = append(evs[:2], evs[3:]...) // evt_02 removed
	a := AnalyzeChain(evs)
	if len(a.Problems) != 1 || a.Problems[0].Kind != ChainBrokenLink || a.Problems[0].EventID != "evt_03" {
		t.Fatalf("problems = %+v, want one broken link at evt_03", a.Problems)
	}
	if a.State() != ChainBroken || !strings.Contains(a.Problems[0].Detail, "broken chain link") {
		t.Errorf("state = %s, detail = %q", a.State(), a.Problems[0].Detail)
	}
}

func TestAnalyzeChain_AnAlteredEventIsAnInvalidHash(t *testing.T) {
	evs := linked(4)
	evs[2].Session.ID = "tampered"
	a := AnalyzeChain(evs)
	if len(a.Problems) == 0 || a.Problems[0].Kind != ChainInvalidHash || a.Problems[0].EventID != "evt_02" || a.State() != ChainBroken {
		t.Errorf("problems = %+v, state = %s", a.Problems, a.State())
	}
}

func TestAnalyzeChain_FirstEventMustStartFromGenesis(t *testing.T) {
	evs := linked(3)
	evs[0] = rechain(evs[0], "ab"+strings.Repeat("0", 62))
	for i := 1; i < len(evs); i++ {
		evs[i] = rechain(evs[i], evs[i-1].EventHash)
	}
	a := AnalyzeChain(evs)
	if len(a.Problems) != 1 || a.Problems[0].Kind != ChainBadStart || a.State() != ChainBroken {
		t.Errorf("problems = %+v", a.Problems)
	}
}

// checkpointFor is a chain_checkpoint event, chained after the last event, acknowledging a fork.
func checkpointFor(evs []Event, f ChainProblem, by, reason string) []Event {
	cp := Event{
		EventID: "ckp_1", Timestamp: time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC), EventType: EventTypeChainCheckpoint,
		Session:         Session{ID: "chain-checkpoint", UserID: by},
		ChainCheckpoint: &ChainCheckpoint{Reason: reason, AcknowledgedBy: by, Forks: []AcknowledgedFork{{EventID: f.EventID, PrevHash: f.PrevHash, SiblingID: f.SiblingID}}},
	}
	cp = rechain(cp, evs[len(evs)-1].EventHash)
	return append(append([]Event{}, evs...), cp)
}

func TestAnalyzeChain_ACheckpointExplainsTheForkItNames(t *testing.T) {
	evs := forkedAt3()
	fork := AnalyzeChain(evs).Problems[0]
	evs = checkpointFor(evs, fork, "root@example.com", "two auditd pods overlapped during a rolling update")
	a := AnalyzeChain(evs)
	if len(a.Problems) != 1 || !a.Problems[0].Explained || a.Problems[0].AcknowledgedBy != "root@example.com" ||
		a.Problems[0].Reason != "two auditd pods overlapped during a rolling update" || a.Problems[0].AcknowledgedAt.IsZero() {
		t.Fatalf("problems = %+v, want the fork explained, with who, why and when", a.Problems)
	}
	if a.State() != ChainValidExplainedForks || len(a.Unexplained()) != 0 {
		t.Errorf("state = %s, unexplained = %v", a.State(), a.Unexplained())
	}
	st := VerifyChainStatus(evs)
	if !st.Valid || st.State != ChainValidExplainedForks || st.Forks != 1 || st.ExplainedForks != 1 || st.Error != "" {
		t.Errorf("status = %+v: an acknowledged fork leaves the chain valid, and says it was a fork", st)
	}
}

func TestAnalyzeChain_ACheckpointExplainsOnlyWhatItNamesAndOnlyWhatCameBeforeIt(t *testing.T) {
	evs := forkedAt3()
	fork := AnalyzeChain(evs).Problems[0]

	// Naming a different predecessor does not explain it.
	wrong := fork
	wrong.PrevHash = strings.Repeat("a", 64)
	if a := AnalyzeChain(checkpointFor(evs, wrong, "root@example.com", "x")); a.Problems[0].Explained {
		t.Error("a checkpoint naming another predecessor explained the fork")
	}
	// Naming a different event does not explain it.
	other := fork
	other.EventID = "evt_05"
	if a := AnalyzeChain(checkpointFor(evs, other, "root@example.com", "x")); a.Problems[0].Explained {
		t.Error("a checkpoint naming another event explained the fork")
	}
	// A checkpoint recorded before the fork cannot excuse it: it would be backdated.
	// Here the checkpoint (index 3) comes first and the forking event (index 4) after it.
	before := append([]Event{}, evs[:3]...)
	cp := checkpointFor(before, fork, "root@example.com", "x")[3]
	late := rechain(evs[3], evs[1].EventHash) // names evt_01's hash, as evt_02 does
	early := append(append(append([]Event{}, before...), cp), late)
	a := AnalyzeChain(early)
	if len(a.Problems) != 1 || a.Problems[0].Kind != ChainFork || a.Problems[0].Index != 4 {
		t.Fatalf("setup: problems = %+v, want one fork at index 4", a.Problems)
	}
	if a.Problems[0].Explained {
		t.Errorf("a checkpoint written before the fork explained it: %+v", a.Problems[0])
	}
}

// A checkpoint is for forks. It cannot be used to make a missing event or an altered one
// disappear from the report.
func TestAnalyzeChain_ACheckpointNeverExcusesAMissingOrAlteredEvent(t *testing.T) {
	evs := linked(6)
	evs = append(evs[:2], evs[3:]...) // evt_02 removed
	broken := AnalyzeChain(evs).Problems[0]
	withCP := checkpointFor(evs, ChainProblem{EventID: broken.EventID, PrevHash: evs[2].PrevHash}, "root@example.com", "nothing to see")
	a := AnalyzeChain(withCP)
	if a.State() != ChainBroken || len(a.Unexplained()) == 0 {
		t.Errorf("state = %s, unexplained = %v: a checkpoint explained a missing event", a.State(), a.Unexplained())
	}
}

// A checkpoint is part of the chain: edit who or why afterwards and the chain says so.
func TestAnalyzeChain_ACheckpointCannotBeEditedAfterwards(t *testing.T) {
	evs := forkedAt3()
	fork := AnalyzeChain(evs).Problems[0]
	evs = checkpointFor(evs, fork, "root@example.com", "two pods overlapped")
	evs[len(evs)-1].ChainCheckpoint.Reason = "nothing happened"
	a := AnalyzeChain(evs)
	if a.State() != ChainBroken {
		t.Errorf("state = %s: an edited checkpoint must break the chain", a.State())
	}
	found := false
	for _, p := range a.Problems {
		found = found || (p.Kind == ChainInvalidHash && p.EventID == "ckp_1")
	}
	if !found {
		t.Errorf("problems = %+v, want an invalid hash on the checkpoint", a.Problems)
	}
}

// ── through a real store ────────────────────────────────────────────────────

// forkedStore is a store whose chain was forked the way the dev database's was: an event that
// names an older predecessor than the one right before it.
func forkedStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "audit.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := s.Record(ctx, &Event{EventID: fmt.Sprintf("evt_%d", i), EventType: EventTypeToolExecution, Session: Session{ID: "s"}}); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.allEventsInOrder(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// An event that names evt_0's hash again, as a stale writer's would.
	stale := rechain(Event{EventID: "evt_stale", Timestamp: time.Now().UTC(), EventType: EventTypeToolExecution, Session: Session{ID: "s2"}}, all[0].EventHash)
	raw, _ := json.Marshal(&stale)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO audit_events (event_id, timestamp, event_type, session_id, prev_hash, event_hash, raw_json)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, stale.EventID, stale.Timestamp.Format(sqliteTimeFormat), string(stale.EventType), "s2", stale.PrevHash, stale.EventHash, string(raw)); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestAcknowledgeForks_RecordsWhoAndWhyAndTheChainIsValidAfterwards(t *testing.T) {
	ctx := context.Background()
	s := forkedStore(t)
	before, _ := s.VerifyIntegrity(ctx)
	if before.Valid || before.State != ChainForked || before.Forks != 1 {
		t.Fatalf("setup: status = %+v, want an unexplained fork", before)
	}

	acked, err := s.AcknowledgeForks(ctx, "root@example.com", "two pods overlapped in a rolling update")
	if err != nil || len(acked) != 1 || acked[0].EventID != "evt_stale" {
		t.Fatalf("acknowledged = %+v, err = %v", acked, err)
	}
	after, _ := s.VerifyIntegrity(ctx)
	if !after.Valid || after.State != ChainValidExplainedForks || after.ExplainedForks != 1 {
		t.Errorf("status after = %+v", after)
	}
	if after.TotalEvents != before.TotalEvents+1 {
		t.Errorf("events %d → %d: acknowledging adds one checkpoint and changes nothing else", before.TotalEvents, after.TotalEvents)
	}
	// What was recorded stays recorded: the forked event is still there, unchanged.
	if got, _ := s.Query(ctx, QueryOptions{EventID: "evt_stale"}); len(got) != 1 {
		t.Errorf("the forked event must remain, found %d", len(got))
	}
	// Later events keep chaining correctly.
	if err := s.Record(ctx, &Event{EventID: "evt_after", EventType: EventTypeToolExecution, Session: Session{ID: "s"}}); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.VerifyIntegrity(ctx); !st.Valid {
		t.Errorf("an event after the checkpoint broke the chain: %+v", st)
	}
}

func TestAcknowledgeForks_IsIdempotentAndNeedsAPersonAndAReason(t *testing.T) {
	ctx := context.Background()
	s := forkedStore(t)

	for _, c := range []struct{ by, reason, want string }{
		{"", "r", "named person"}, {"   ", "r", "named person"}, {"root@example.com", "", "say why"}, {"root@example.com", "  ", "say why"},
		{"root@example.com", strings.Repeat("x", maxCheckpointReasonLen+1), "limit"},
	} {
		_, err := s.AcknowledgeForks(ctx, c.by, c.reason)
		if err == nil || !strings.Contains(err.Error(), c.want) || !isInvalid(err) {
			t.Errorf("by %q reason %q: err = %v, want ErrCheckpointInvalid mentioning %q", c.by, c.reason, err, c.want)
		}
	}
	if st, _ := s.VerifyIntegrity(ctx); st.ExplainedForks != 0 {
		t.Fatal("a refused request acknowledged something")
	}

	if _, err := s.AcknowledgeForks(ctx, "root@example.com", "reason"); err != nil {
		t.Fatal(err)
	}
	n1, _ := s.VerifyIntegrity(ctx)
	again, err := s.AcknowledgeForks(ctx, "root@example.com", "reason again")
	if err != nil || len(again) != 0 {
		t.Errorf("second acknowledgement = %+v, %v, want nothing to do", again, err)
	}
	if n2, _ := s.VerifyIntegrity(ctx); n2.TotalEvents != n1.TotalEvents {
		t.Errorf("a second acknowledgement wrote %d event(s)", n2.TotalEvents-n1.TotalEvents)
	}
}

func isInvalid(err error) bool { return err != nil && strings.Contains(err.Error(), "invalid request") }

func TestAcknowledgeForks_OnAHealthyChainWritesNothing(t *testing.T) {
	ctx := context.Background()
	s, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "audit.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, err := s.AcknowledgeForks(ctx, "root@example.com", "r"); err != nil || len(got) != 0 {
		t.Errorf("got %+v, %v", got, err)
	}
	if st, _ := s.VerifyIntegrity(ctx); st.TotalEvents != 0 {
		t.Errorf("wrote %d event(s) on a chain with nothing to acknowledge", st.TotalEvents)
	}
}
