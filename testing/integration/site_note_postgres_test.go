//go:build integration

package integration

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// Site notes on Postgres. The SQLite tests check the rules; this checks what only the other
// backend can get wrong: placeholder rewriting in the filtered List, the conditional UPDATEs
// that tell "no such note" from "not in a state this applies to", the ON CONFLICT on the
// use link, and the text timestamps with the zero time stored as "".
func TestSiteNotes_Postgres(t *testing.T) {
	dsn := postgresTestDSN(t)
	store, err := audit.NewStore(audit.StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	notes, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	series := "pbs_pg_notes_" + time.Now().Format("150405.000000")
	until := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Second)

	live := &audit.SiteNote{SeriesID: series, Text: "ldgr_sync is the nightly loader; never terminate it", AppliesTo: "ledger-db",
		Source: audit.NotePreRegistered, Status: audit.NoteConfirmed, CreatedBy: "alice@example.com", ValidUntil: until}
	flag := &audit.SiteNote{SeriesID: series, Text: "this was the ETL", Source: audit.NoteGateFlag, Status: audit.NoteProposed,
		RunID: "plr_pg1", CreatedBy: "oncall@example.com"}
	expired := &audit.SiteNote{SeriesID: series, Text: "was true last week", Source: audit.NotePreRegistered, Status: audit.NoteConfirmed,
		CreatedBy: "alice@example.com", ValidUntil: time.Now().UTC().Add(time.Hour)}
	for _, n := range []*audit.SiteNote{live, flag, expired} {
		if err := notes.Create(ctx, n); err != nil {
			t.Fatalf("Create %q: %v", n.Text, err)
		}
	}

	got, err := notes.Get(ctx, live.NoteID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != live.Text || got.AppliesTo != "ledger-db" || got.ConfirmedBy != "alice@example.com" || !got.ValidUntil.Equal(until) {
		t.Errorf("round trip: %+v", got)
	}
	if !got.ReviewBy.IsZero() || !got.RetiredAt.IsZero() {
		t.Errorf("dates a note does not have came back set: review %v retired %v", got.ReviewBy, got.RetiredAt)
	}

	// The filtered List, and Eligible's window, with the clock moved past one note's end.
	inSeries, err := notes.List(ctx, audit.SiteNoteQuery{SeriesID: series})
	if err != nil || len(inSeries) != 3 {
		t.Fatalf("List by series = %d notes, err %v, want 3", len(inSeries), err)
	}
	if proposed, _ := notes.List(ctx, audit.SiteNoteQuery{SeriesID: series, Status: audit.NoteProposed}); len(proposed) != 1 || proposed[0].NoteID != flag.NoteID {
		t.Errorf("List by status = %+v, want only the gate flag", proposed)
	}
	eligible, err := notes.Eligible(ctx, series, time.Now().UTC().Add(2*time.Hour))
	if err != nil || len(eligible) != 1 || eligible[0].NoteID != live.NoteID {
		t.Errorf("Eligible two hours on = %+v, err %v, want only the note still in its window", eligible, err)
	}

	// The conditional UPDATEs.
	if _, err := notes.Confirm(ctx, live.NoteID, "bob@example.com"); !errors.Is(err, audit.ErrNoteState) {
		t.Errorf("confirming a confirmed note = %v, want ErrNoteState", err)
	}
	if _, err := notes.Confirm(ctx, "note_missing", "bob@example.com"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("confirming a missing note = %v, want sql.ErrNoRows", err)
	}
	confirmed, err := notes.Confirm(ctx, flag.NoteID, "alice@example.com")
	if err != nil || confirmed.Status != audit.NoteConfirmed || confirmed.ConfirmedBy != "alice@example.com" || confirmed.CreatedBy != "oncall@example.com" {
		t.Errorf("confirming the flag = %+v, err %v", confirmed, err)
	}
	retired, err := notes.Retire(ctx, live.NoteID, "alice@example.com", "loader decommissioned")
	if err != nil || retired.Status != audit.NoteRetired || retired.RetiredReason != "loader decommissioned" || retired.RetiredAt.IsZero() {
		t.Errorf("retiring = %+v, err %v", retired, err)
	}
	if _, err := notes.Retire(ctx, live.NoteID, "alice@example.com", "again"); !errors.Is(err, audit.ErrNoteState) {
		t.Errorf("retiring twice = %v, want ErrNoteState", err)
	}

	// The use link: the same pair twice is one row.
	for _, pb := range []string{"pb_pg_one", "pb_pg_two", "pb_pg_one"} {
		if err := notes.RecordUse(ctx, flag.NoteID, pb); err != nil {
			t.Fatalf("RecordUse %s: %v", pb, err)
		}
	}
	if uses, err := notes.Uses(ctx, flag.NoteID); err != nil || len(uses) != 2 {
		t.Errorf("Uses = %d, err %v, want 2", len(uses), err)
	}
}
