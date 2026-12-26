package audit

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func newCaptureTestStore(t *testing.T) *CaptureStore {
	t.Helper()
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	cs, err := NewCaptureStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func proposal(run string) CapturedFault {
	return CapturedFault{
		EntryRunID: run, IncidentID: "inc_" + run, SeriesID: "pbs_pgbackrest_pitr_triage", TargetKey: "prod", Attribution: "dropped-table",
		Origin: "real", Kind: CaptureKindPersistent, Status: CaptureProposed, BasedOn: "db-pitr-dropped-table", MatchBasis: CaptureMatchSeriesClass,
		Parameters: map[string]string{"recovery_target": "2026-12-01 02:57:00+00"}, Evidence: []string{"relation \"orders\" does not exist"},
		Hops:       []CaptureHop{{RunID: run, SeriesID: "pbs_pgbackrest_pitr_triage", ModelName: "claude-haiku-4-5", AgentBuild: "v0.37.0-a", UsageReported: true}},
		ProposedBy: "dana@example.com",
	}
}

// captureSuite is what the record must do on any database.
func captureSuite(t *testing.T, cs *CaptureStore) {
	t.Helper()
	saved, err := cs.Save(proposal("plr_c1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(saved.CaptureID, "cf_") || saved.ProposedAt.IsZero() || saved.Status != CaptureProposed {
		t.Fatalf("saved: %+v", saved)
	}
	got, err := cs.Get(saved.CaptureID)
	if err != nil {
		t.Fatal(err)
	}
	if got.BasedOn != "db-pitr-dropped-table" || got.Parameters["recovery_target"] != "2026-12-01 02:57:00+00" ||
		len(got.Evidence) != 1 || len(got.Hops) != 1 || got.Hops[0].ModelName != "claude-haiku-4-5" || got.ProposedBy != "dana@example.com" {
		t.Errorf("round trip lost something: %+v", got)
	}
	if _, err := cs.Get("cf_nope"); !errors.Is(err, ErrCaptureNotFound) {
		t.Errorf("unknown id: %v", err)
	}

	// One live capture per incident: the database says who got there first.
	if _, err := cs.Save(proposal("plr_c1")); !errors.Is(err, ErrCaptureExists) {
		t.Errorf("a second capture of the same incident: %v, want ErrCaptureExists", err)
	}

	// A review is the one change, by a named person, and only of a proposal.
	if _, err := cs.Review(saved.CaptureID, CaptureApproved, "", ""); err == nil {
		t.Error("a review with no name must be refused")
	}
	if _, err := cs.Review(saved.CaptureID, "maybe", "lead", ""); err == nil {
		t.Error("a decision that is neither approved nor rejected must be refused")
	}
	rev, err := cs.Review(saved.CaptureID, CaptureApproved, "lead@example.com", "matches the dropped-table drill")
	if err != nil {
		t.Fatal(err)
	}
	if rev.Status != CaptureApproved || rev.ReviewedBy != "lead@example.com" || rev.ReviewedAt.IsZero() || rev.ReviewNote == "" {
		t.Errorf("review: %+v", rev)
	}
	if rev.BasedOn != saved.BasedOn || rev.Parameters["recovery_target"] == "" {
		t.Errorf("a review changed what was captured: %+v", rev)
	}
	if _, err := cs.Review(saved.CaptureID, CaptureRejected, "other", ""); !errors.Is(err, ErrCaptureNotReviewable) {
		t.Errorf("reviewing a decided capture: %v, want ErrCaptureNotReviewable", err)
	}
	if _, err := cs.Review("cf_nope", CaptureApproved, "lead", ""); !errors.Is(err, ErrCaptureNotFound) {
		t.Errorf("reviewing an unknown capture: %v, want ErrCaptureNotFound", err)
	}
	// An approved capture still holds the incident.
	if _, err := cs.Save(proposal("plr_c1")); !errors.Is(err, ErrCaptureExists) {
		t.Errorf("an approved incident captured again: %v", err)
	}

	// A rejected capture frees the incident to be captured again.
	r2, err := cs.Save(proposal("plr_c2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Review(r2.CaptureID, CaptureRejected, "lead", "wrong fault"); err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Save(proposal("plr_c2")); err != nil {
		t.Errorf("a rejected incident must be capturable again: %v", err)
	}

	// no_match and not_reproducible are kept, with why; and filtered by status.
	nm := CapturedFault{EntryRunID: "plr_c3", Kind: CaptureKindRuntime, Status: CaptureNoMatch, Reason: "no catalog fault has this series"}
	if _, err := cs.Save(nm); err != nil {
		t.Fatal(err)
	}
	nr := CapturedFault{EntryRunID: "plr_c4", Kind: CaptureKindEnvironmental, Status: CaptureNotReproducible, Reason: "the host lost power"}
	if _, err := cs.Save(nr); err != nil {
		t.Fatal(err)
	}
	for status, want := range map[string]int{CaptureNoMatch: 1, CaptureNotReproducible: 1, CaptureApproved: 1, CaptureRejected: 1, CaptureProposed: 1} {
		l, err := cs.List(CaptureQuery{Status: status})
		if err != nil {
			t.Fatal(err)
		}
		if len(l) != want {
			t.Errorf("status %s: %d captures, want %d", status, len(l), want)
		}
	}
	if l, _ := cs.List(CaptureQuery{BasedOn: "db-pitr-dropped-table"}); len(l) != 3 {
		t.Errorf("based_on filter: %d, want 3 (approved, rejected, proposed)", len(l))
	}
	if l, _ := cs.List(CaptureQuery{}); len(l) != 5 {
		t.Errorf("all: %d, want 5", len(l))
	}

	// Exactly one of many reviewers decides a proposal.
	r5, err := cs.Save(proposal("plr_c5"))
	if err != nil {
		t.Fatal(err)
	}
	var won, lost int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cs.Review(r5.CaptureID, CaptureApproved, "lead", ""); err == nil {
				atomic.AddInt32(&won, 1)
			} else if errors.Is(err, ErrCaptureNotReviewable) {
				atomic.AddInt32(&lost, 1)
			}
		}()
	}
	wg.Wait()
	if won != 1 || lost != 7 {
		t.Errorf("concurrent reviews: %d won, %d lost, want 1 and 7", won, lost)
	}
}

func TestCaptureStore_SQLiteSuite(t *testing.T) { captureSuite(t, newCaptureTestStore(t)) }

func TestCapturedFault_ValidateRefusesWhatACaptureMustNotBe(t *testing.T) {
	ok := proposal("plr_v")
	if err := ok.Validate(); err != nil {
		t.Fatalf("a good proposal: %v", err)
	}
	cases := map[string]func(c *CapturedFault){
		"no entry run":                           func(c *CapturedFault) { c.EntryRunID = "" },
		"unknown kind":                           func(c *CapturedFault) { c.Kind = "weird" },
		"proposed with no based_on":              func(c *CapturedFault) { c.BasedOn = "" },
		"proposed with no match basis":           func(c *CapturedFault) { c.MatchBasis = "" },
		"an environmental failure as a proposal": func(c *CapturedFault) { c.Kind = CaptureKindEnvironmental },
		"no_match with no reason":                func(c *CapturedFault) { c.Status, c.BasedOn, c.MatchBasis = CaptureNoMatch, "", "" },
		"no_match that is based on something":    func(c *CapturedFault) { c.Status, c.Reason = CaptureNoMatch, "why" },
		"not_reproducible with no reason":        func(c *CapturedFault) { c.Status, c.BasedOn, c.MatchBasis = CaptureNotReproducible, "", "" },
		"born approved":                          func(c *CapturedFault) { c.Status = CaptureApproved },
		"born rejected":                          func(c *CapturedFault) { c.Status = CaptureRejected },
		"a postgres url as a parameter":          func(c *CapturedFault) { c.Parameters["dsn"] = "postgres://u:p@h/db" },
		"a keyword dsn as a parameter":           func(c *CapturedFault) { c.Parameters["dsn"] = "host=h user=u password=p" },
		"too many evidence entries":              func(c *CapturedFault) { c.Evidence = make([]string, MaxCaptureEvidence+1) },
		"evidence that is a log":                 func(c *CapturedFault) { c.Evidence = []string{strings.Repeat("x", MaxCaptureEvidenceLen+1)} },
		"a hop with no run":                      func(c *CapturedFault) { c.Hops = []CaptureHop{{}} },
		"a parameter that is a document":         func(c *CapturedFault) { c.Parameters["note"] = strings.Repeat("x", 201) },
	}
	for name, mutate := range cases {
		c := proposal("plr_v")
		c.Parameters = map[string]string{"recovery_target": "t"}
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: want a refusal, got none", name)
		}
	}
}

// Whatever a caller says about a review when it saves is dropped: a review is its own act, with its own rights, and a capture is
// stored as born.
func TestCaptureStore_SaveDropsAReviewTheCallerSent(t *testing.T) {
	cs := newCaptureTestStore(t)
	c := proposal("plr_d")
	c.ReviewedBy, c.ReviewNote, c.Status = "lead@example.com", "approved already", CaptureProposed
	saved, err := cs.Save(c)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := cs.Get(saved.CaptureID)
	if got.ReviewedBy != "" || got.ReviewNote != "" || !got.ReviewedAt.IsZero() || got.Status != CaptureProposed {
		t.Errorf("a review sent with the capture was stored: %+v", got)
	}
}
