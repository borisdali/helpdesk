package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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
		Origin: "real", Status: CaptureProposed, BasedOn: "db-pitr-dropped-table", MatchBasis: CaptureMatchSeriesClass, FaultImpact: "data",
		Parameters: map[string]string{"recovery_target": "2026-12-01 02:57:00+00"}, Evidence: []string{"relation \"orders\" does not exist"},
		Hops:       []CaptureHop{{RunID: run, SeriesID: "pbs_pgbackrest_pitr_triage", ModelName: "claude-haiku-4-5", AgentBuild: "v0.37.0-a", UsageReported: true}},
		ProposedBy: "dana@example.com", ProposedUnverified: true,
		Criteria: []CaptureCriterion{
			{Kind: CriterionDiagnosis, Source: CriterionFromFault, Text: "the diagnosis names the category dropped_table"},
			{Kind: CriterionState, Source: CriterionFromFault, Text: "the recovery check passes: the dropped table is back with its rows"},
		},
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
		len(got.Evidence) != 1 || len(got.Hops) != 1 || got.Hops[0].ModelName != "claude-haiku-4-5" || got.ProposedBy != "dana@example.com" ||
		!got.ProposedUnverified {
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
	nm := CapturedFault{EntryRunID: "plr_c3", Status: CaptureNoMatch, Reason: "no catalog fault has this series"}
	if _, err := cs.Save(nm); err != nil {
		t.Fatal(err)
	}
	nr := CapturedFault{EntryRunID: "plr_c4", Status: CaptureNotReproducible, Reason: "the host lost power"}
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

	// A reused id is not a duplicate incident, and a duplicate incident is not a reused id (the two violations read alike).
	reused := proposal("plr_c6")
	reused.CaptureID = r5.CaptureID
	if _, err := cs.Save(reused); !errors.Is(err, ErrCaptureIDTaken) {
		t.Errorf("a reused id: %v, want ErrCaptureIDTaken", err)
	}
	if _, err := cs.Save(proposal("plr_c5")); !errors.Is(err, ErrCaptureExists) {
		t.Errorf("an incident already captured: %v, want ErrCaptureExists", err)
	}

	// Many writers proposing one incident at once: the database says who got there first, so exactly one is stored.
	var stored, refused, other int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cs.Save(proposal("plr_race"))
			switch {
			case err == nil:
				atomic.AddInt32(&stored, 1)
			case errors.Is(err, ErrCaptureExists):
				atomic.AddInt32(&refused, 1)
			default:
				atomic.AddInt32(&other, 1)
			}
		}()
	}
	wg.Wait()
	if stored != 1 || refused != 7 || other != 0 {
		t.Errorf("concurrent proposals of one incident: %d stored, %d refused, %d other, want 1, 7 and 0", stored, refused, other)
	}
	if l, _ := cs.List(CaptureQuery{IncidentID: "inc_plr_race"}); len(l) != 1 {
		t.Errorf("%d captures of the raced incident, want 1", len(l))
	}

	// Only a proposal is decided: a capture born no_match or not_reproducible is a record, not a question.
	for status, run := range map[string]string{CaptureNoMatch: "plr_c3", CaptureNotReproducible: "plr_c4"} {
		l, _ := cs.List(CaptureQuery{Status: status})
		if len(l) != 1 || l[0].EntryRunID != run {
			t.Fatalf("setup: %s captures = %+v", status, l)
		}
		for _, d := range []string{CaptureApproved, CaptureRejected} {
			if _, err := cs.Review(l[0].CaptureID, d, "lead", "x"); !errors.Is(err, ErrCaptureNotReviewable) {
				t.Errorf("deciding a %s capture (%s): %v, want ErrCaptureNotReviewable", status, d, err)
			}
		}
		if got, _ := cs.Get(l[0].CaptureID); got.Status != status || got.ReviewedBy != "" {
			t.Errorf("a refused decision changed a %s capture: %+v", status, got)
		}
	}

	// A row with no event can be discarded (a request that failed before it finished); one that has an event never is.
	d1, err := cs.Save(proposal("plr_d1"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.SetAuditEventID(d1.CaptureID, "evt_recorded"); err != nil {
		t.Fatal(err)
	}
	if err := cs.Discard(d1.CaptureID); err == nil {
		t.Error("a capture with a recorded event was discarded")
	}
	if got, err := cs.Get(d1.CaptureID); err != nil || got.AuditEventID != "evt_recorded" {
		t.Errorf("the capture with an event must remain: %+v, %v", got, err)
	}
	d2, err := cs.Save(proposal("plr_d2"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.Discard(d2.CaptureID); err != nil {
		t.Errorf("a capture with no event must be discardable: %v", err)
	}
	if _, err := cs.Get(d2.CaptureID); !errors.Is(err, ErrCaptureNotFound) {
		t.Errorf("a discarded capture is still there: %v", err)
	}
	if err := cs.Discard("cf_nope"); err == nil {
		t.Error("discarding a capture that does not exist must say so")
	}
	if _, err := cs.Save(proposal("plr_d2")); err != nil {
		t.Errorf("a discarded capture must free its incident: %v", err)
	}
}

func TestCaptureStore_SQLiteSuite(t *testing.T) { captureSuite(t, newCaptureTestStore(t)) }

func TestCaptureStore_SQLiteStaleTable(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	staleShapeSuite(t, store)
}

// staleShapeSuite: a captured_faults table made by an earlier build of this feature must not make the first capture fail with a raw
// SQL error. An empty one is recreated, one that holds captures is left alone and says what to do, and a current one is never touched.
func staleShapeSuite(t *testing.T, store *Store) {
	t.Helper()
	db, pg := store.DB(), store.IsPostgres()
	reset := func() {
		if _, err := db.Exec(`DROP TABLE IF EXISTS captured_faults`); err != nil {
			t.Fatal(err)
		}
	}
	// The shape of the first build: a `kind` that is gone, and no fault_impact or criteria.
	oldDDL := `CREATE TABLE captured_faults (capture_id TEXT PRIMARY KEY, entry_run_id TEXT NOT NULL, kind TEXT NOT NULL, status TEXT NOT NULL, proposed_at TEXT NOT NULL)`

	// An empty stale table is recreated, and then works.
	reset()
	if _, err := db.Exec(oldDDL); err != nil {
		t.Fatal(err)
	}
	cs, err := NewCaptureStore(db, pg)
	if err != nil {
		t.Fatalf("an empty stale table must be recreated, not refused: %v", err)
	}
	if _, err := cs.Save(proposal("plr_stale1")); err != nil {
		t.Errorf("a capture after the recreation: %v", err)
	}

	// One that holds a capture is left exactly as it is, and the refusal says what to do.
	reset()
	if _, err := db.Exec(oldDDL); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO captured_faults (capture_id, entry_run_id, kind, status, proposed_at) VALUES ('cf_old00001', 'plr_old', 'persistent', 'proposed', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_, err = NewCaptureStore(db, pg)
	for _, want := range []string{"earlier build", "holds 1 capture", "DROP TABLE captured_faults", "kind", "criteria_json"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a stale table with a capture: %v, want it to say %q", err, want)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM captured_faults`).Scan(&n); err != nil || n != 1 {
		t.Errorf("the stale table's capture was lost: %d, %v", n, err)
	}

	// A table with every column but one is stale too (a column added since).
	reset()
	cols := strings.Fields(strings.ReplaceAll(captureCols, ",", " "))
	var parts []string
	for _, c := range cols {
		if c == "criteria_json" {
			continue
		}
		def := c + " TEXT"
		if c == "capture_id" {
			def += " PRIMARY KEY"
		}
		if c == "proposed_unverified" {
			def = c + " INTEGER NOT NULL DEFAULT 0"
		}
		parts = append(parts, def)
	}
	if _, err := db.Exec(`CREATE TABLE captured_faults (` + strings.Join(parts, ", ") + `)`); err != nil {
		t.Fatal(err)
	}
	if cs, err := NewCaptureStore(db, pg); err != nil {
		t.Errorf("a table missing one column, and empty: %v", err)
	} else if _, err := cs.Save(proposal("plr_stale2")); err != nil {
		t.Errorf("a capture after that recreation: %v", err)
	}

	// A table that lacks only the columns added since (bundle_path, draft_playbook_id) is ALTERED, and the capture it holds is kept:
	// that is a real approved capture on a dev stack, which must not have to be dropped by hand.
	reset()
	var olderParts []string
	for _, c := range cols {
		if c == "bundle_path" || c == "draft_playbook_id" {
			continue
		}
		def := c + " TEXT"
		if c == "capture_id" {
			def += " PRIMARY KEY"
		}
		if c == "proposed_unverified" {
			def = c + " INTEGER NOT NULL DEFAULT 0"
		}
		olderParts = append(olderParts, def)
	}
	if _, err := db.Exec(`CREATE TABLE captured_faults (` + strings.Join(olderParts, ", ") + `)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO captured_faults (capture_id, entry_run_id, status, proposed_at) VALUES ('cf_older001', 'plr_older', 'proposed', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	cs, err = NewCaptureStore(db, pg)
	if err != nil {
		t.Fatalf("a table lacking only added columns must be altered, not refused: %v", err)
	}
	if got, err := cs.Get("cf_older001"); err != nil || got.EntryRunID != "plr_older" || got.BundlePath != "" || got.DraftPlaybookID != "" {
		t.Errorf("the capture in the altered table: %+v, %v (it must be kept, with the new fields empty)", got, err)
	}
	withBundle := proposal("plr_newer")
	withBundle.BundlePath, withBundle.DraftPlaybookID = "/var/incidents/incident-x.tar.gz", "pb_draft01"
	if saved, err := cs.Save(withBundle); err != nil {
		t.Errorf("a capture after the alteration: %v", err)
	} else if got, _ := cs.Get(saved.CaptureID); got.BundlePath != withBundle.BundlePath || got.DraftPlaybookID != "pb_draft01" {
		t.Errorf("the bundle pointers did not round-trip: %+v", got)
	}

	// A current table is never touched: what it holds is still there after the store is opened again, and again.
	reset()
	cs, err = NewCaptureStore(db, pg)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := cs.Save(proposal("plr_stale3"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		again, err := NewCaptureStore(db, pg)
		if err != nil {
			t.Fatalf("reopening a current table: %v", err)
		}
		if got, err := again.Get(saved.CaptureID); err != nil || got.EntryRunID != "plr_stale3" {
			t.Errorf("reopening lost or changed a capture: %+v, %v", got, err)
		}
	}
	reset()
}

func TestCapturedFault_BundlePointersAreValidated(t *testing.T) {
	ok := proposal("plr_b1")
	ok.BundlePath = "/var/incidents/incident-x.tar.gz"
	if err := ok.Validate(); err != nil {
		t.Errorf("a plain path: %v", err)
	}
	long := ok
	long.BundlePath = strings.Repeat("a", maxCapturePathLen+1)
	secret := ok
	secret.BundlePath = "postgres://u:hunter2@db/x"
	badDraft := ok
	badDraft.DraftPlaybookID = "pb draft; DROP"
	for name, c := range map[string]CapturedFault{"too long": long, "a connection string": secret, "a draft id with spaces": badDraft} {
		if err := c.Validate(); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestCaptureStore_SQLiteCriteria(t *testing.T) { criteriaSuite(t, newCaptureTestStore(t)) }

func criterion(kind, text string) CaptureCriterion {
	return CaptureCriterion{Kind: kind, Source: CriterionFromPerson, Text: text}
}

// criteriaSuite is what the criteria of a capture must do on any database: they are fixed at the proposal, an approval may add to
// them in the same step as the decision, and nothing else changes them.
func criteriaSuite(t *testing.T, cs *CaptureStore) {
	t.Helper()
	saved, err := cs.Save(proposal("plr_k1"))
	if err != nil {
		t.Fatal(err)
	}
	original := saved.Criteria
	if got, _ := cs.Get(saved.CaptureID); len(got.Criteria) != 2 || got.Criteria[0] != original[0] || got.Criteria[1] != original[1] ||
		got.Criteria[0].Kind != CriterionDiagnosis || got.Criteria[1].Kind != CriterionState {
		t.Fatalf("criteria did not round trip, in order: %+v", got.Criteria)
	}

	// Things that are refused leave the capture exactly as it was, still proposed.
	for name, tc := range map[string]struct {
		decision string
		extra    []CaptureCriterion
	}{
		"a rejection with criteria": {CaptureRejected, []CaptureCriterion{criterion(CriterionObjective, "x")}},
		"an unknown kind":           {CaptureApproved, []CaptureCriterion{criterion("weird", "x")}},
		"no text":                   {CaptureApproved, []CaptureCriterion{criterion(CriterionObjective, "  ")}},
		"a text that is a document": {CaptureApproved, []CaptureCriterion{criterion(CriterionObjective, strings.Repeat("x", MaxCriterionLen+1))}},
		"a connection string":       {CaptureApproved, []CaptureCriterion{criterion(CriterionState, "check on postgres://app:s3cret@db1/orders")}},
		"one bad among good":        {CaptureApproved, []CaptureCriterion{criterion(CriterionObjective, "fine"), criterion("weird", "x")}},
		"too many in all":           {CaptureApproved, manyCriteria(MaxCaptureCriteria)},
	} {
		if _, err := cs.ReviewWith(saved.CaptureID, tc.decision, "lead", "n", tc.extra); !errors.Is(err, ErrCaptureInvalid) {
			t.Errorf("%s: %v, want ErrCaptureInvalid", name, err)
		}
		if got, _ := cs.Get(saved.CaptureID); got.Status != CaptureProposed || len(got.Criteria) != 2 || got.ReviewedBy != "" {
			t.Errorf("%s: a refused review changed the capture: %+v", name, got)
		}
	}
	if _, err := cs.ReviewWith("cf_nope", CaptureApproved, "lead", "", []CaptureCriterion{criterion(CriterionObjective, "x")}); !errors.Is(err, ErrCaptureNotFound) {
		t.Errorf("an unknown capture: %v, want ErrCaptureNotFound", err)
	}

	// An approval adds criteria in the same step as the decision. Whatever Source the caller sent is replaced: they are the person's.
	spoof := CaptureCriterion{Kind: CriterionObjective, Source: CriterionFromFault, Text: "the recovery is within the rto of one hour"}
	rev, err := cs.ReviewWith(saved.CaptureID, CaptureApproved, "lead", "ok", []CaptureCriterion{spoof, criterion(CriterionState, "the row count matches")})
	if err != nil {
		t.Fatal(err)
	}
	if rev.Status != CaptureApproved || len(rev.Criteria) != 4 || rev.Criteria[0] != original[0] || rev.Criteria[1] != original[1] {
		t.Fatalf("approval = %+v: the fixed criteria must come first and unchanged, then the person's", rev.Criteria)
	}
	if rev.Criteria[2].Source != CriterionFromPerson || rev.Criteria[2].Text != spoof.Text || rev.Criteria[3].Source != CriterionFromPerson {
		t.Errorf("added criteria = %+v: they are the person's whatever the caller said", rev.Criteria[2:])
	}
	// A decided capture takes nothing more, and its criteria stay as approved.
	if _, err := cs.ReviewWith(saved.CaptureID, CaptureApproved, "lead2", "", []CaptureCriterion{criterion(CriterionObjective, "late")}); !errors.Is(err, ErrCaptureNotReviewable) {
		t.Errorf("a decided capture: %v, want ErrCaptureNotReviewable", err)
	}
	if got, _ := cs.Get(saved.CaptureID); len(got.Criteria) != 4 {
		t.Errorf("a late review changed the criteria: %+v", got.Criteria)
	}

	// Approvals with no criteria leave the fixed ones alone, and the plain Review is that.
	plain, _ := cs.Save(proposal("plr_k2"))
	if got, err := cs.Review(plain.CaptureID, CaptureApproved, "lead", ""); err != nil || len(got.Criteria) != 2 {
		t.Errorf("a plain approval: %+v, %v", got, err)
	}

	// Many approvers at once, each adding a different criterion: one decision, and only that approver's additions.
	racy, _ := cs.Save(proposal("plr_k3"))
	var wg sync.WaitGroup
	var mu sync.Mutex
	var winners []string
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			text := fmt.Sprintf("added by approver %d", i)
			if _, err := cs.ReviewWith(racy.CaptureID, CaptureApproved, "lead", "", []CaptureCriterion{criterion(CriterionObjective, text)}); err == nil {
				mu.Lock()
				winners = append(winners, text)
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	got, _ := cs.Get(racy.CaptureID)
	if len(winners) != 1 || len(got.Criteria) != 3 || got.Criteria[2].Text != winners[0] {
		t.Errorf("concurrent approvals: winners %v, criteria %+v: want one winner whose criterion is the only addition", winners, got.Criteria)
	}

	// The limit is exact: eight criteria in all are accepted, nine are not, at the proposal and when an approval adds to it.
	withN := func(run string, n int) CapturedFault {
		c := proposal(run)
		c.Criteria = manyCriteria(n)
		for i := range c.Criteria {
			c.Criteria[i].Source = CriterionFromFault
		}
		return c
	}
	if _, err := cs.Save(withN("plr_k8", MaxCaptureCriteria)); err != nil {
		t.Errorf("exactly %d criteria at the proposal: %v", MaxCaptureCriteria, err)
	}
	if _, err := cs.Save(withN("plr_k9", MaxCaptureCriteria+1)); err == nil {
		t.Errorf("%d criteria at the proposal were accepted", MaxCaptureCriteria+1)
	}
	six, _ := cs.Save(withN("plr_k6", MaxCaptureCriteria-2))
	if got, err := cs.ReviewWith(six.CaptureID, CaptureApproved, "lead", "", manyCriteria(2)); err != nil || len(got.Criteria) != MaxCaptureCriteria {
		t.Errorf("an approval that makes exactly %d: %+v, %v", MaxCaptureCriteria, got.Criteria, err)
	}
	six2, _ := cs.Save(withN("plr_k7", MaxCaptureCriteria-2))
	if _, err := cs.ReviewWith(six2.CaptureID, CaptureApproved, "lead", "", manyCriteria(3)); !errors.Is(err, ErrCaptureInvalid) {
		t.Errorf("an approval that would make %d: %v, want ErrCaptureInvalid", MaxCaptureCriteria+1, err)
	}
	if got, _ := cs.Get(six2.CaptureID); got.Status != CaptureProposed || len(got.Criteria) != MaxCaptureCriteria-2 {
		t.Errorf("the refused approval changed the capture: %+v", got)
	}

	// The length is counted in characters, not bytes: 300 two-byte characters are 600 bytes and are fine, 301 are not.
	okText := strings.Repeat("é", MaxCriterionLen)
	multi := proposal("plr_ku")
	multi.Criteria = []CaptureCriterion{{Kind: CriterionObjective, Source: CriterionFromFault, Text: okText}}
	if saved, err := cs.Save(multi); err != nil {
		t.Errorf("%d multi-byte characters: %v", MaxCriterionLen, err)
	} else if got, _ := cs.Get(saved.CaptureID); got.Criteria[0].Text != okText {
		t.Errorf("multi-byte text did not round trip")
	}
	multi2 := proposal("plr_ku2")
	multi2.Criteria = []CaptureCriterion{{Kind: CriterionObjective, Source: CriterionFromFault, Text: okText + "é"}}
	if _, err := cs.Save(multi2); err == nil {
		t.Errorf("%d characters were accepted", MaxCriterionLen+1)
	}

	// A list carries the criteria, in order, as a single read does.
	l, err := cs.List(CaptureQuery{IncidentID: "inc_plr_k1"})
	if err != nil || len(l) != 1 || len(l[0].Criteria) != 4 || l[0].Criteria[0] != original[0] || l[0].Criteria[1] != original[1] || l[0].Criteria[3].Source != CriterionFromPerson {
		t.Errorf("list = %+v, %v: want the capture with its four criteria, the fixed ones first", l, err)
	}
}

// What Validate refuses, Save and the review refuse for themselves: the handler checks first, but the store is the last word and
// other callers exist.
func TestCaptureStore_SaveAndReviewRefuseForThemselvesWhatTheCheckerRefuses(t *testing.T) {
	cs := newCaptureTestStore(t)
	bad := proposal("plr_s1")
	bad.BasedOn = ""
	if _, err := cs.Save(bad); err == nil {
		t.Error("Save accepted a proposal that names no fault")
	}
	if l, _ := cs.List(CaptureQuery{}); len(l) != 0 {
		t.Errorf("a refused Save left %d row(s)", len(l))
	}
	saved, err := cs.Save(proposal("plr_s2"))
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ by, note string }{
		"a note that is a connection string": {"lead", "checked on postgres://app:s3cret@db1/orders"},
		"a note that is too long":            {"lead", strings.Repeat("x", MaxCaptureTextLen+1)},
		"a reviewer name that is too long":   {strings.Repeat("x", maxCaptureIDLen+1), "ok"},
		"no reviewer":                        {"  ", "ok"},
	} {
		if _, err := cs.ReviewWith(saved.CaptureID, CaptureApproved, tc.by, tc.note, nil); !errors.Is(err, ErrCaptureInvalid) {
			t.Errorf("%s: %v, want ErrCaptureInvalid", name, err)
		}
	}
	if got, _ := cs.Get(saved.CaptureID); got.Status != CaptureProposed || got.ReviewedBy != "" {
		t.Errorf("refused reviews changed the capture: %+v", got)
	}
}

func manyCriteria(n int) []CaptureCriterion {
	out := make([]CaptureCriterion, n)
	for i := range out {
		out[i] = criterion(CriterionObjective, fmt.Sprintf("criterion %d", i))
	}
	return out
}

func TestCapturedFault_ValidateRefusesWhatACaptureMustNotBe(t *testing.T) {
	ok := proposal("plr_v")
	if err := ok.Validate(); err != nil {
		t.Fatalf("a good proposal: %v", err)
	}
	cases := map[string]func(c *CapturedFault){
		"no entry run":                           func(c *CapturedFault) { c.EntryRunID = "" },
		"a fault impact that is not one of four": func(c *CapturedFault) { c.FaultImpact = "persistent" },
		"a proposal with no fault impact":        func(c *CapturedFault) { c.FaultImpact = "" },
		"no_match that names an impact":          func(c *CapturedFault) { c.Status, c.BasedOn, c.MatchBasis, c.Reason = CaptureNoMatch, "", "", "why" },
		"not_reproducible that names a match": func(c *CapturedFault) {
			c.Status, c.Reason, c.BasedOn, c.MatchBasis = CaptureNotReproducible, "the host lost power", "", ""
		},
		"proposed with no based_on":           func(c *CapturedFault) { c.BasedOn = "" },
		"proposed with no match basis":        func(c *CapturedFault) { c.MatchBasis = "" },
		"no_match with no reason":             func(c *CapturedFault) { c.Status, c.BasedOn, c.MatchBasis = CaptureNoMatch, "", "" },
		"no_match that is based on something": func(c *CapturedFault) { c.Status, c.Reason = CaptureNoMatch, "why" },
		"not_reproducible with no reason":     func(c *CapturedFault) { c.Status, c.BasedOn, c.MatchBasis = CaptureNotReproducible, "", "" },
		"born approved":                       func(c *CapturedFault) { c.Status = CaptureApproved },
		"born rejected":                       func(c *CapturedFault) { c.Status = CaptureRejected },
		"a postgres url as a parameter":       func(c *CapturedFault) { c.Parameters["dsn"] = "postgres://u:p@h/db" },
		"a keyword dsn as a parameter":        func(c *CapturedFault) { c.Parameters["dsn"] = "host=h user=u password=p" },
		"too many evidence entries":           func(c *CapturedFault) { c.Evidence = make([]string, MaxCaptureEvidence+1) },
		"evidence that is a log":              func(c *CapturedFault) { c.Evidence = []string{strings.Repeat("x", MaxCaptureEvidenceLen+1)} },
		"a hop with no run":                   func(c *CapturedFault) { c.Hops = []CaptureHop{{}} },
		"more hops than allowed":              func(c *CapturedFault) { c.Hops = make([]CaptureHop, MaxCaptureHops+1) },
		"more parameters than allowed": func(c *CapturedFault) {
			c.Parameters = map[string]string{}
			for i := 0; i <= MaxCaptureParams; i++ {
				c.Parameters[fmt.Sprintf("p%d", i)] = "v"
			}
		},
		"a parameter with no name":         func(c *CapturedFault) { c.Parameters[" "] = "v" },
		"a fidelity that is a document":    func(c *CapturedFault) { c.Fidelity = strings.Repeat("x", MaxCaptureTextLen+1) },
		"a proposal with no criteria":      func(c *CapturedFault) { c.Criteria = nil },
		"a criterion of an unknown kind":   func(c *CapturedFault) { c.Criteria[0].Kind = "weird" },
		"a criterion of an unknown source": func(c *CapturedFault) { c.Criteria[0].Source = "guess" },
		"a criterion with no text":         func(c *CapturedFault) { c.Criteria[0].Text = "" },
		"a criterion that is a document":   func(c *CapturedFault) { c.Criteria[0].Text = strings.Repeat("x", MaxCriterionLen+1) },
		"more criteria than allowed":       func(c *CapturedFault) { c.Criteria = manyCriteria(MaxCaptureCriteria + 1) },
		"not_reproducible that has criteria": func(c *CapturedFault) {
			c.Status, c.Reason, c.BasedOn, c.MatchBasis, c.FaultImpact = CaptureNotReproducible, "the host lost power", "", "", ""
		},
		"a parameter that is a document": func(c *CapturedFault) { c.Parameters["note"] = strings.Repeat("x", 201) },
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

// The guard against a leaked DSN: what it refuses, and what a log line may quote without being refused.
func TestLooksLikeConnectionString_RefusesCredentialsAndLetsFactsThrough(t *testing.T) {
	refused := []string{
		"postgres://u:p@h:5432/db", "postgresql://h/db", "POSTGRES://h/db", "mysql://u@h/db", "mongodb+srv://c.example.net/x",
		"jdbc:postgresql://h/db", "https://admin:s3cret@internal.example.com/x",
		"admin:s3cret@db1.internal:5432/orders", "connect as app:hunter2@10.0.0.5",
		"host=h user=u dbname=d", "host=h port=5432", "dbname=d sslmode=disable", "password=hunter2", "x PASSWORD=hunter2", "user=u;passwd=p",
		"?sslmode=require&password=p",
		// Doubtful on purpose: it cannot be told from user:pass@host, and the guard prefers refusing to storing a DSN.
		"ratio 3:4@noon",
	}
	for _, v := range refused {
		if !looksLikeConnectionString(v) {
			t.Errorf("%q must be refused", v)
		}
	}
	allowed := []string{
		"", "relation \"orders\" does not exist", "FATAL: password authentication failed for user \"app\"",
		"could not connect to server: host=db1", "ghost=1", "port=5432", "the recovery target was 2026-12-01 02:57:00+00",
		"restored to pg_wal 000000010000000000000042", "see https://example.com/runbook", "user@example.com approved it",
		"http://example.com:8080/path", "sslmode is a setting", "password was rotated yesterday",
	}
	for _, v := range allowed {
		if looksLikeConnectionString(v) {
			t.Errorf("%q must not be refused: it is a fact, not a way in", v)
		}
	}
}

// A capture is a pointer and quoted facts: every field a person or a log can put text in is checked, not only the parameters.
func TestCapturedFault_NoFieldMayCarryAConnectionString(t *testing.T) {
	const dsn = "postgres://app:s3cret@db1.internal:5432/orders"
	fields := map[string]func(c *CapturedFault){
		"parameter": func(c *CapturedFault) { c.Parameters["target"] = dsn },
		"evidence":  func(c *CapturedFault) { c.Evidence = []string{"the app logged: " + dsn} },
		"reason": func(c *CapturedFault) {
			c.Status, c.BasedOn, c.MatchBasis, c.FaultImpact, c.Reason, c.Criteria = CaptureNoMatch, "", "", "", "tried "+dsn, nil
		},
		"criterion": func(c *CapturedFault) { c.Criteria[0].Text = "the check connects with " + dsn },
		"fidelity":  func(c *CapturedFault) { c.Fidelity = "against " + dsn },
	}
	for name, set := range fields {
		c := proposal("plr_s")
		set(&c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "connection string") {
			t.Errorf("%s: a DSN was accepted (err = %v)", name, err)
		}
	}
	cs := newCaptureTestStore(t)
	saved, err := cs.Save(proposal("plr_s2"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.Review(saved.CaptureID, CaptureApproved, "lead", "checked on "+dsn); err == nil {
		t.Error("a review note that carries a DSN was accepted")
	}
	if got, _ := cs.Get(saved.CaptureID); got.Status != CaptureProposed {
		t.Errorf("a refused review changed the capture: %+v", got)
	}
}

func TestCapturedFault_OriginAndLengthsAreChecked(t *testing.T) {
	for _, origin := range []string{"", "real", "faulttest"} {
		c := proposal("plr_o")
		c.Origin = origin
		if err := c.Validate(); err != nil {
			t.Errorf("origin %q: %v", origin, err)
		}
	}
	c := proposal("plr_o")
	c.Origin = "imaginary"
	if err := c.Validate(); err == nil {
		t.Error("an origin that is neither real nor faulttest was accepted")
	}
	long := strings.Repeat("x", maxCaptureIDLen+1)
	for name, set := range map[string]func(c *CapturedFault){
		"incident_id": func(c *CapturedFault) { c.IncidentID = long }, "series_id": func(c *CapturedFault) { c.SeriesID = long },
		"target_key": func(c *CapturedFault) { c.TargetKey = long }, "attribution": func(c *CapturedFault) { c.Attribution = long },
		"based_on": func(c *CapturedFault) { c.BasedOn = long }, "proposed_by": func(c *CapturedFault) { c.ProposedBy = long },
		"entry_run_id": func(c *CapturedFault) { c.EntryRunID = long },
	} {
		c := proposal("plr_o")
		set(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s of %d characters was accepted", name, len(long))
		}
	}
}

// An id that is already used is not "this incident is already captured": a caller told that would look in the wrong place.
func TestCaptureStore_AReusedIDIsNotReportedAsADuplicateIncident(t *testing.T) {
	cs := newCaptureTestStore(t)
	first := proposal("plr_i1")
	first.CaptureID = "cf_fixed01"
	if _, err := cs.Save(first); err != nil {
		t.Fatal(err)
	}
	other := proposal("plr_i2") // a different incident, the same id
	other.CaptureID = "cf_fixed01"
	if _, err := cs.Save(other); !errors.Is(err, ErrCaptureIDTaken) {
		t.Errorf("a reused id: %v, want ErrCaptureIDTaken", err)
	}
	again := proposal("plr_i1") // the same incident, a fresh id
	if _, err := cs.Save(again); !errors.Is(err, ErrCaptureExists) {
		t.Errorf("the same incident again: %v, want ErrCaptureExists", err)
	}
}

func TestCaptureStore_ListFiltersOrdersAndBounds(t *testing.T) {
	cs := newCaptureTestStore(t)
	for i, run := range []string{"plr_l1", "plr_l2", "plr_l3", "plr_l4"} {
		c := proposal(run)
		c.ProposedAt = time.Date(2026, 12, 1+i, 3, 0, 0, 0, time.UTC)
		if run == "plr_l4" {
			c.SeriesID, c.BasedOn = "pbs_other", "db-other"
		}
		if _, err := cs.Save(c); err != nil {
			t.Fatal(err)
		}
	}
	all, err := cs.List(CaptureQuery{})
	if err != nil || len(all) != 4 {
		t.Fatalf("all: %d, %v", len(all), err)
	}
	if all[0].EntryRunID != "plr_l4" || all[3].EntryRunID != "plr_l1" {
		t.Errorf("not newest first: %s ... %s", all[0].EntryRunID, all[3].EntryRunID)
	}
	if l, _ := cs.List(CaptureQuery{Limit: 2}); len(l) != 2 || l[0].EntryRunID != "plr_l4" {
		t.Errorf("limit 2: %+v", l)
	}
	if l, _ := cs.List(CaptureQuery{Limit: 100000}); len(l) != 4 {
		t.Errorf("an oversized limit must be clamped, not refused: %d", len(l))
	}
	if l, _ := cs.List(CaptureQuery{SeriesID: "pbs_other"}); len(l) != 1 || l[0].EntryRunID != "plr_l4" {
		t.Errorf("series filter: %+v", l)
	}
	if l, _ := cs.List(CaptureQuery{SeriesID: "pbs_pgbackrest_pitr_triage", BasedOn: "db-pitr-dropped-table"}); len(l) != 3 {
		t.Errorf("combined filters: %d, want 3", len(l))
	}
	if l, _ := cs.List(CaptureQuery{IncidentID: "inc_plr_l2"}); len(l) != 1 || l[0].EntryRunID != "plr_l2" {
		t.Errorf("incident filter: %+v", l)
	}
	if l, err := cs.List(CaptureQuery{Status: CaptureApproved}); err != nil || len(l) != 0 {
		t.Errorf("a filter nothing matches: %d, %v", len(l), err)
	}
}

// A capture says which fault a real incident was proposed as and who decided it, so the event that records it is hash-covered.
// Events without a capture keep their hash (TestComputeEventHash_UnchangedForEventsWithoutADrill covers the older ones).
func TestComputeEventHash_CoversTheCapturedFault(t *testing.T) {
	ts := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	mk := func(mutate func(*CapturedFault)) *Event {
		c := proposal("plr_h")
		c.CaptureID, c.ProposedAt = "cf_1", ts
		if mutate != nil {
			mutate(&c)
		}
		return &Event{EventID: "evt_x", Timestamp: ts, EventType: EventTypeCapturedFault, CapturedFault: &c}
	}
	base := ComputeEventHash(mk(nil))
	if base == legacyHash(mk(nil)) {
		t.Error("a capture event hashes like one without a capture")
	}
	for name, mutate := range map[string]func(*CapturedFault){
		"the fault it is based on":      func(c *CapturedFault) { c.BasedOn = "db-other" },
		"the status":                    func(c *CapturedFault) { c.Status = CaptureApproved },
		"the reviewer":                  func(c *CapturedFault) { c.ReviewedBy = "lead@example.com" },
		"a parameter":                   func(c *CapturedFault) { c.Parameters["recovery_target"] = "2026-12-01 01:00:00+00" },
		"the evidence":                  func(c *CapturedFault) { c.Evidence = []string{"something else"} },
		"a hop's model":                 func(c *CapturedFault) { c.Hops[0].ModelName = "claude-sonnet-5-5" },
		"the proposer":                  func(c *CapturedFault) { c.ProposedBy = "someone@example.com" },
		"whether the name was verified": func(c *CapturedFault) { c.ProposedUnverified = !c.ProposedUnverified },
		// What a replay is judged by is pre-registered only if editing it afterwards breaks the chain.
		"a criterion's text":   func(c *CapturedFault) { c.Criteria[0].Text = "the diagnosis names anything at all" },
		"a criterion's source": func(c *CapturedFault) { c.Criteria[0].Source = CriterionFromPerson },
		"a criterion's kind":   func(c *CapturedFault) { c.Criteria[1].Kind = CriterionObjective },
		"an added criterion":   func(c *CapturedFault) { c.Criteria = append(c.Criteria, criterion(CriterionObjective, "added later")) },
		"a removed criterion":  func(c *CapturedFault) { c.Criteria = c.Criteria[:1] },
		"the criteria's order": func(c *CapturedFault) { c.Criteria[0], c.Criteria[1] = c.Criteria[1], c.Criteria[0] },
	} {
		if ComputeEventHash(mk(mutate)) == base {
			t.Errorf("changing %s did not change the hash", name)
		}
	}
	b, _ := json.Marshal(Event{EventType: EventTypeDelegation})
	if strings.Contains(string(b), `"captured_fault"`) {
		t.Errorf("an ordinary event carries a captured_fault key: %s", b)
	}
}

// The point of fixing the criteria at the proposal: someone who edits the stored event to make a replay easier to pass is caught.
func TestStoreChain_CatchesAnEditedCriterionAndARemovedOne(t *testing.T) {
	for name, edit := range map[string]string{
		"a criterion's text edited":   `REPLACE(raw_json, 'is back with its rows', 'is back with some rows')`,
		"a criterion's source edited": `REPLACE(raw_json, '"source":"fault"', '"source":"person"')`,
		"a criterion removed":         `REPLACE(raw_json, ',{"kind":"state","source":"fault","text":"the recovery check passes: the dropped table is back with its rows"}', '')`,
	} {
		store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		c := proposal("plr_crit")
		c.CaptureID, c.ProposedAt = "cf_crit", time.Now().UTC()
		if err := store.Record(ctx, &Event{EventType: EventTypeCapturedFault, TraceID: c.CaptureID, CapturedFault: &c}); err != nil {
			t.Fatal(err)
		}
		if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid {
			t.Fatalf("%s: chain before the edit: %+v (%v)", name, st, err)
		}
		res, err := store.DB().ExecContext(ctx, `UPDATE audit_events SET raw_json = `+edit+` WHERE event_type = 'captured_fault'`)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("%s: the edit touched %d rows", name, n)
		}
		var edited string
		if err := store.DB().QueryRowContext(ctx, `SELECT raw_json FROM audit_events WHERE event_type = 'captured_fault'`).Scan(&edited); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(edited, "is back with its rows") && name == "a criterion's text edited" {
			t.Fatalf("%s: the edit changed nothing in %s", name, edited)
		}
		if st, err := store.VerifyIntegrity(ctx); err != nil {
			t.Fatal(err)
		} else if st.Valid {
			t.Errorf("%s: the edit did not break the chain", name)
		}
		store.Close()
	}
}

func TestStoreChain_CatchesAnEditedCapture(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	c := proposal("plr_e")
	c.CaptureID, c.ProposedAt = "cf_edit", time.Now().UTC()
	if err := store.Record(ctx, &Event{EventType: EventTypeCapturedFault, TraceID: c.CaptureID, CapturedFault: &c}); err != nil {
		t.Fatal(err)
	}
	if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid {
		t.Fatalf("chain with a capture in it: %+v (%v)", st, err)
	}
	// Point the capture at a different fault behind the store's back.
	if _, err := store.DB().ExecContext(ctx,
		`UPDATE audit_events SET raw_json = REPLACE(raw_json, 'db-pitr-dropped-table', 'db-something-else') WHERE event_type = 'captured_fault'`); err != nil {
		t.Fatal(err)
	}
	if st, err := store.VerifyIntegrity(ctx); err != nil {
		t.Fatal(err)
	} else if st.Valid {
		t.Error("editing the fault a capture is based on did not break the chain")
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
