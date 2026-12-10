package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func siteNoteTestStore(t *testing.T) *SiteNoteStore {
	t.Helper()
	raw, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "test.db")})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { raw.Close() })
	s, err := NewSiteNoteStore(raw.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func preRegistered(series, text string) *SiteNote {
	return &SiteNote{SeriesID: series, Text: text, Source: NotePreRegistered, Status: NoteConfirmed, CreatedBy: "alice@example.com"}
}

func TestSiteNote_CreateAndGetRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	until := time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)
	review := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	n := preRegistered("pbs_connection_remediate", "ldgr_sync is the nightly ledger loader; never terminate its sessions")
	n.AppliesTo = "ledger-db, nightly 01:00-03:00"
	n.ValidUntil, n.ReviewBy = until, review
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(n.NoteID, "note_") {
		t.Errorf("NoteID = %q, want a note_ id", n.NoteID)
	}
	got, err := s.Get(ctx, n.NoteID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != n.Text || got.AppliesTo != n.AppliesTo || got.Status != NoteConfirmed || got.Source != NotePreRegistered {
		t.Errorf("round trip lost fields: %+v", got)
	}
	if !got.ValidUntil.Equal(until) || !got.ReviewBy.Equal(review) {
		t.Errorf("dates = %v / %v, want %v / %v", got.ValidUntil, got.ReviewBy, until, review)
	}
	if got.ConfirmedBy != "alice@example.com" || got.ConfirmedAt.IsZero() {
		t.Errorf("a note born confirmed records who confirmed it and when: %+v", got)
	}
}

// What no status may break, and the message names the rule.
func TestSiteNote_CreateRefusesWhatABoundedNoteNeeds(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	cases := []struct {
		name   string
		mutate func(*SiteNote)
		want   string
	}{
		{"no series", func(n *SiteNote) { n.SeriesID = "  " }, "series_id"},
		{"no text", func(n *SiteNote) { n.Text = "" }, "text is required"},
		{"text too long", func(n *SiteNote) { n.Text = strings.Repeat("x", maxNoteTextLen+1) }, "limit"},
		{"applies_to too long", func(n *SiteNote) { n.AppliesTo = strings.Repeat("x", maxNoteAppliesToLen+1) }, "applies_to"},
		{"anonymous", func(n *SiteNote) { n.CreatedBy = "" }, "no anonymous notes"},
		{"unknown source", func(n *SiteNote) { n.Source = "hearsay" }, "source"},
		{"gate flag without a run", func(n *SiteNote) { n.Source = NoteGateFlag; n.Status = NoteProposed }, "run_id"},
		{"gate flag born confirmed", func(n *SiteNote) { n.Source = NoteGateFlag; n.RunID = "plr_1" }, "born proposed"},
		{"postmortem note without a run", func(n *SiteNote) { n.Source = NotePostmortem; n.Status = NoteProposed }, "run_id"},
		{"postmortem note born confirmed", func(n *SiteNote) { n.Source = NotePostmortem; n.RunID = "plr_1" }, "born proposed"},
		{"born retired", func(n *SiteNote) { n.Status = NoteRetired }, "new note is"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			n := preRegistered("pbs_x", "a thing worth knowing")
			c.mutate(n)
			err := s.Create(ctx, n)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("Create = %v, want an error containing %q", err, c.want)
			}
			if !errors.Is(err, ErrNoteInvalid) {
				t.Errorf("Create = %v, want it to match ErrNoteInvalid so a handler can answer 400", err)
			}
		})
	}
	if all, _ := s.List(ctx, SiteNoteQuery{}); len(all) != 0 {
		t.Errorf("%d note(s) stored by refused creates, want 0", len(all))
	}
}

// A gate flag is a proposal until someone deliberately confirms it.
func TestSiteNote_GateFlagIsProposedUntilConfirmed(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := &SiteNote{SeriesID: "pbs_x", Text: "this was the ETL, don't kill it", Source: NoteGateFlag, Status: NoteProposed,
		RunID: "plr_abc", CreatedBy: "oncall@example.com"}
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if el, _ := s.Eligible(ctx, "pbs_x", now); len(el) != 0 {
		t.Fatalf("a proposed note is eligible for synthesis: %v", el)
	}
	got, err := s.Confirm(ctx, n.NoteID, "alice@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != NoteConfirmed || got.ConfirmedBy != "alice@example.com" || got.CreatedBy != "oncall@example.com" {
		t.Errorf("after confirm: %+v (the confirmer and the author are different people and both are recorded)", got)
	}
	if el, _ := s.Eligible(ctx, "pbs_x", now); len(el) != 1 {
		t.Errorf("eligible after confirm = %d, want 1", len(el))
	}
}

// A follow-up filed from a postmortem is a proposal too: it names the run it came from, is not
// eligible for synthesis, and is confirmed by someone other than whoever filed it.
func TestSiteNote_PostmortemNoteIsProposedUntilConfirmed(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := &SiteNote{SeriesID: "pbs_x", Text: "On run plr_abc, recovery of prod took 4h 00m of incident time against an rto of 1h 00m.",
		Source: NotePostmortem, Status: NoteProposed, RunID: "plr_abc", CreatedBy: "oncall@example.com"}
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get(ctx, n.NoteID); got.Source != NotePostmortem || got.RunID != "plr_abc" || got.Status != NoteProposed {
		t.Errorf("stored note = %+v, want a proposed postmortem note linked to plr_abc", got)
	}
	if el, _ := s.Eligible(ctx, "pbs_x", time.Now()); len(el) != 0 {
		t.Fatalf("a proposed note is eligible for synthesis: %v", el)
	}
	if _, err := s.Confirm(ctx, n.NoteID, "alice@example.com"); err != nil {
		t.Fatal(err)
	}
	if el, _ := s.Eligible(ctx, "pbs_x", time.Now()); len(el) != 1 {
		t.Errorf("eligible after confirm = %d, want 1", len(el))
	}
}

func TestSiteNote_TransitionsAreStrict(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := preRegistered("pbs_x", "k")
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, n.NoteID, "bob@example.com"); !errors.Is(err, ErrNoteState) {
		t.Errorf("confirming an already confirmed note = %v, want ErrNoteState", err)
	}
	if _, err := s.Confirm(ctx, "note_nope", "bob@example.com"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("confirming a missing note = %v, want sql.ErrNoRows", err)
	}
	if _, err := s.Retire(ctx, n.NoteID, "bob@example.com", ""); err == nil || !strings.Contains(err.Error(), "reason") {
		t.Errorf("retiring without a reason = %v, want a reason error", err)
	}
	got, err := s.Retire(ctx, n.NoteID, "bob@example.com", "loader decommissioned")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != NoteRetired || got.RetiredBy != "bob@example.com" || got.RetiredReason != "loader decommissioned" || got.RetiredAt.IsZero() {
		t.Errorf("after retire: %+v", got)
	}
	if _, err := s.Retire(ctx, n.NoteID, "bob@example.com", "again"); !errors.Is(err, ErrNoteState) {
		t.Errorf("retiring twice = %v, want ErrNoteState", err)
	}
	if _, err := s.Confirm(ctx, n.NoteID, "bob@example.com"); !errors.Is(err, ErrNoteState) {
		t.Errorf("confirming a retired note = %v, want ErrNoteState", err)
	}
}

// Confirming and retiring are acts of a person: with nobody named they are refused as the
// caller's to fix, and nothing changes.
func TestSiteNote_ConfirmAndRetireNeedANamedPerson(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := &SiteNote{SeriesID: "pbs_x", Text: "k", Source: NoteGateFlag, Status: NoteProposed, RunID: "plr_1", CreatedBy: "oncall@example.com"}
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Confirm(ctx, n.NoteID, ""); !errors.Is(err, ErrNoteInvalid) {
		t.Errorf("confirm by nobody = %v, want ErrNoteInvalid", err)
	}
	if _, err := s.Retire(ctx, n.NoteID, "", "a reason"); !errors.Is(err, ErrNoteInvalid) {
		t.Errorf("retire by nobody = %v, want ErrNoteInvalid", err)
	}
	if got, _ := s.Get(ctx, n.NoteID); got.Status != NoteProposed {
		t.Errorf("status = %q after refused transitions, want proposed", got.Status)
	}
}

// A proposal can be turned down without ever having been confirmed.
func TestSiteNote_AProposalCanBeRetired(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := &SiteNote{SeriesID: "pbs_x", Text: "k", Source: NoteGateFlag, Status: NoteProposed, RunID: "plr_1", CreatedBy: "oncall@example.com"}
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	got, err := s.Retire(ctx, n.NoteID, "alice@example.com", "wrong: that was a different loader")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != NoteRetired || !got.ConfirmedAt.IsZero() {
		t.Errorf("a turned-down proposal: %+v, want retired and never confirmed", got)
	}
}

// Only confirmed, unexpired notes of the right series reach synthesis.
func TestSiteNote_EligibleIsConfirmedUnexpiredAndOfTheSeries(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

	live := preRegistered("pbs_a", "live")
	open := preRegistered("pbs_a", "open-ended")
	expired := preRegistered("pbs_a", "expired")
	expired.ValidUntil = now.Add(-time.Hour)
	future := preRegistered("pbs_a", "not yet expired")
	future.ValidUntil = now.Add(time.Hour)
	other := preRegistered("pbs_b", "another series")
	proposed := preRegistered("pbs_a", "proposed")
	proposed.Status = NoteProposed
	retired := preRegistered("pbs_a", "retired")
	for _, n := range []*SiteNote{live, open, expired, future, other, proposed, retired} {
		if err := s.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Retire(ctx, retired.NoteID, "alice@example.com", "gone"); err != nil {
		t.Fatal(err)
	}

	got, err := s.Eligible(ctx, "pbs_a", now)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, n := range got {
		texts = append(texts, n.Text)
	}
	if want := "live,open-ended,not yet expired"; strings.Join(texts, ",") != want {
		t.Errorf("eligible = %q, want %q", strings.Join(texts, ","), want)
	}
}

func TestSiteNote_ExpiredAndPastReview(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name            string
		until, review   time.Time
		expired, pastRv bool
	}{
		{"no dates", time.Time{}, time.Time{}, false, false},
		{"future dates", now.Add(time.Hour), now.Add(time.Hour), false, false},
		{"exactly now counts as closed", now, now, true, true},
		{"past dates", now.Add(-time.Hour), now.Add(-time.Hour), true, true},
		{"review passed, still valid", now.Add(time.Hour), now.Add(-time.Hour), false, true},
	}
	for _, c := range cases {
		n := &SiteNote{ValidUntil: c.until, ReviewBy: c.review}
		if n.Expired(now) != c.expired || n.PastReview(now) != c.pastRv {
			t.Errorf("%s: Expired=%v PastReview=%v, want %v %v", c.name, n.Expired(now), n.PastReview(now), c.expired, c.pastRv)
		}
	}
}

func TestSiteNote_ListFiltersAndOrders(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	a := preRegistered("pbs_a", "first")
	b := preRegistered("pbs_b", "second")
	c := preRegistered("pbs_a", "third")
	c.Status = NoteProposed
	for _, n := range []*SiteNote{a, b, c} {
		if err := s.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond) // created_at orders the list
	}
	got, _ := s.List(ctx, SiteNoteQuery{SeriesID: "pbs_a"})
	if len(got) != 2 || got[0].Text != "first" || got[1].Text != "third" {
		t.Errorf("series filter = %+v, want first then third", got)
	}
	got, _ = s.List(ctx, SiteNoteQuery{Status: NoteProposed})
	if len(got) != 1 || got[0].Text != "third" {
		t.Errorf("status filter = %+v, want only the proposed one", got)
	}
	if got, _ = s.List(ctx, SiteNoteQuery{}); len(got) != 3 {
		t.Errorf("no filter = %d notes, want 3", len(got))
	}
}

// The link from a note to the drafts built with it.
func TestSiteNote_RecordUse(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := preRegistered("pbs_x", "k")
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	for _, pb := range []string{"pb_one", "pb_two", "pb_one"} { // pb_one twice: not an error, not a duplicate
		if err := s.RecordUse(ctx, n.NoteID, pb); err != nil {
			t.Fatalf("RecordUse(%s): %v", pb, err)
		}
	}
	uses, err := s.Uses(ctx, n.NoteID)
	if err != nil {
		t.Fatal(err)
	}
	if len(uses) != 2 {
		t.Fatalf("uses = %d, want 2 (pb_one once, pb_two)", len(uses))
	}
	if err := s.RecordUse(ctx, "", "pb_one"); err == nil {
		t.Error("RecordUse without a note id = nil, want an error")
	}
}

// "What was this version told": the notes a draft was built with, whatever their status now.
func TestSiteNote_UsedBy(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	a, b, c := preRegistered("pbs_x", "first"), preRegistered("pbs_x", "second"), preRegistered("pbs_x", "never used")
	for _, n := range []*SiteNote{a, b, c} {
		if err := s.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	for _, u := range [][2]string{{a.NoteID, "pb_1"}, {b.NoteID, "pb_1"}, {a.NoteID, "pb_2"}} {
		if err := s.RecordUse(ctx, u[0], u[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Retire(ctx, a.NoteID, "alice@example.com", "gone"); err != nil {
		t.Fatal(err)
	}

	got, err := s.UsedBy(ctx, "pb_1")
	if err != nil || len(got) != 2 || got[0].Text != "first" || got[1].Text != "second" {
		t.Fatalf("UsedBy(pb_1) = %+v, err %v, want first and second in the order written", got, err)
	}
	if got[0].Status != NoteRetired {
		t.Errorf("UsedBy reports the note's status now (%q), not when it was used: a retired note is still what the version was told", got[0].Status)
	}
	if got, _ := s.UsedBy(ctx, "pb_2"); len(got) != 1 || got[0].Text != "first" {
		t.Errorf("UsedBy(pb_2) = %+v, want only the first note", got)
	}
	if got, err := s.UsedBy(ctx, "pb_none"); err != nil || len(got) != 0 {
		t.Errorf("UsedBy of a version built with no notes = %+v, err %v, want none", got, err)
	}
}

// Dates a note does not have must not appear in its JSON as year 1.
func TestSiteNote_JSONOmitsUnsetDates(t *testing.T) {
	b, err := json.Marshal(&SiteNote{NoteID: "note_1", SeriesID: "s", Text: "t", Status: NoteProposed, Source: NoteGateFlag, CreatedBy: "u", CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"confirmed_at", "valid_until", "review_by", "retired_at"} {
		if strings.Contains(string(b), key) {
			t.Errorf("JSON %s contains %q for a note that has none", b, key)
		}
	}
}
