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

	// "What was this draft told": the join from a draft back to its notes, with the status the
	// note has now. The column list is prefixed because note_id is in both tables.
	if err := notes.RecordUse(ctx, live.NoteID, "pb_pg_one"); err != nil {
		t.Fatal(err)
	}
	usedBy, err := notes.UsedBy(ctx, "pb_pg_one")
	if err != nil || len(usedBy) != 2 {
		t.Fatalf("UsedBy(pb_pg_one) = %d notes, err %v, want 2", len(usedBy), err)
	}
	statuses := map[string]string{}
	for _, n := range usedBy {
		statuses[n.NoteID] = n.Status
	}
	if statuses[live.NoteID] != audit.NoteRetired || statuses[flag.NoteID] != audit.NoteConfirmed {
		t.Errorf("UsedBy statuses = %v, want the retired note shown as retired and the flag as confirmed", statuses)
	}
	if got, err := notes.UsedBy(ctx, "pb_pg_two"); err != nil || len(got) != 1 || got[0].NoteID != flag.NoteID {
		t.Errorf("UsedBy(pb_pg_two) = %+v, err %v, want only the flag", got, err)
	}
}

// Redaction, the migration that adds its columns to a table created without them, and the
// hash chain with site_note events in it, on Postgres. The redaction is one UPDATE whose CASE
// expressions keep an earlier retirement and fill the retire columns only when the redaction
// is what retires the note: parameter typing in CASE is the part only Postgres can get wrong.
func TestSiteNotesRedactionAndAudit_Postgres(t *testing.T) {
	dsn := postgresTestDSN(t)
	store, err := audit.NewStore(audit.StoreConfig{DSN: dsn})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer store.Close()
	if _, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// A database from before redaction existed: take the columns away, then open the store.
	for _, col := range []string{"redacted_by", "redacted_at", "redacted_reason"} {
		if _, err := store.DB().ExecContext(ctx, `ALTER TABLE site_notes DROP COLUMN IF EXISTS `+col); err != nil {
			t.Fatalf("drop %s: %v", col, err)
		}
	}
	notes, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres())
	if err != nil {
		t.Fatalf("migrating a table without the redaction columns: %v", err)
	}
	if _, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres()); err != nil {
		t.Fatalf("migrating twice: %v", err)
	}

	series := "pbs_pg_redact_" + time.Now().Format("150405.000000")
	live := &audit.SiteNote{SeriesID: series, Text: "connect with postgres://svc:hunter2@ledger-db", AppliesTo: "ledger-db",
		Source: audit.NotePreRegistered, Status: audit.NoteConfirmed, CreatedBy: "alice@example.com"}
	already := &audit.SiteNote{SeriesID: series, Text: "retired first", Source: audit.NotePreRegistered, Status: audit.NoteConfirmed, CreatedBy: "alice@example.com"}
	for _, n := range []*audit.SiteNote{live, already} {
		if err := notes.Create(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := notes.Retire(ctx, already.NoteID, "bob@example.com", "loader decommissioned"); err != nil {
		t.Fatal(err)
	}
	liveDigest := live.Digest()

	// A confirmed note: the redaction retires it and says why.
	got, digest, err := notes.Redact(ctx, live.NoteID, "root@example.com", "a password was pasted")
	if err != nil {
		t.Fatal(err)
	}
	if digest != liveDigest || got.Text != "[redacted]" || got.AppliesTo != "" || got.Status != audit.NoteRetired || !got.Redacted() ||
		got.RetiredBy != "root@example.com" || got.RetiredReason != "text redacted: a password was pasted" {
		t.Errorf("redacting a confirmed note: digest %q, %+v", digest, got)
	}
	// A note already retired keeps who retired it and why.
	got, _, err = notes.Redact(ctx, already.NoteID, "root@example.com", "oops")
	if err != nil {
		t.Fatal(err)
	}
	if got.RetiredBy != "bob@example.com" || got.RetiredReason != "loader decommissioned" || got.RedactedBy != "root@example.com" {
		t.Errorf("redacting a retired note rewrote its retirement: %+v", got)
	}
	if _, _, err := notes.Redact(ctx, live.NoteID, "root@example.com", "again"); !errors.Is(err, audit.ErrNoteState) {
		t.Errorf("redacting twice = %v, want ErrNoteState", err)
	}
	if el, err := notes.Eligible(ctx, series, time.Now().UTC()); err != nil || len(el) != 0 {
		t.Errorf("Eligible after redaction = %v, err %v, want none", el, err)
	}

	// The chain, with site_note events recorded around a redaction, still verifies, and the
	// text is nowhere in it.
	for _, e := range []*audit.Event{
		audit.NewSiteNoteEvent(audit.SiteNoteChange{Kind: audit.NoteChangeRecorded, NoteID: live.NoteID, SeriesID: series, Status: audit.NoteConfirmed,
			Source: audit.NotePreRegistered, ContentDigest: liveDigest, By: "alice@example.com"}),
		audit.NewSiteNoteEvent(audit.SiteNoteChange{Kind: audit.NoteChangeRedacted, NoteID: live.NoteID, SeriesID: series, Status: audit.NoteRetired,
			ContentDigest: digest, By: "root@example.com", Reason: "a password was pasted"}),
	} {
		if err := store.Record(ctx, e); err != nil {
			t.Fatalf("Record %s: %v", e.SiteNoteChange.Kind, err)
		}
	}
	if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid {
		t.Errorf("chain with site_note events on Postgres: %+v (%v)", st, err)
	}
	evs, err := store.Query(ctx, audit.QueryOptions{EventType: audit.EventTypeSiteNote, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, ev := range evs {
		if ev.SiteNoteChange != nil && ev.SiteNoteChange.SeriesID == series {
			found++
			if ev.SiteNoteChange.ContentDigest != liveDigest {
				t.Errorf("event digest = %q, want %q", ev.SiteNoteChange.ContentDigest, liveDigest)
			}
		}
	}
	if found != 2 {
		t.Errorf("read back %d site_note events for the series, want 2", found)
	}
}
