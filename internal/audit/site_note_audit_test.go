package audit

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSiteNote_DigestCoversTextAndScope(t *testing.T) {
	a := DigestSiteNoteContent("never terminate ldgr_sync", "ledger-db")
	if a != DigestSiteNoteContent("never terminate ldgr_sync", "ledger-db") {
		t.Error("the same words and scope must have the same digest")
	}
	if !strings.HasPrefix(a, "sha256:") {
		t.Errorf("digest = %q, want a sha256: prefix", a)
	}
	for name, other := range map[string]string{
		"different text":                   DigestSiteNoteContent("never terminate ldgr_syn", "ledger-db"),
		"different scope":                  DigestSiteNoteContent("never terminate ldgr_sync", "other-db"),
		"words moved from text into scope": DigestSiteNoteContent("never terminate", "ldgr_sync ledger-db"),
		"scope moved into the end of text": DigestSiteNoteContent("never terminate ldgr_syncledger-db", ""),
	} {
		if other == a {
			t.Errorf("%s has the same digest as the original", name)
		}
	}
}

func TestSiteNote_RedactRemovesTheWordsAndKeepsTheRest(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := preRegistered("pbs_x", "connect with postgres://svc:hunter2@ledger-db to see it")
	n.AppliesTo = "ledger-db"
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordUse(ctx, n.NoteID, "pb_draft"); err != nil {
		t.Fatal(err)
	}
	original := n.Digest()

	got, digest, err := s.Redact(ctx, n.NoteID, "admin@example.com", "a password was pasted into the text")
	if err != nil {
		t.Fatal(err)
	}
	if digest != original {
		t.Errorf("digest of what was removed = %q, want %q: the audit trail must say which content went", digest, original)
	}
	if got.Text != "[redacted]" || got.AppliesTo != "" || strings.Contains(got.Text, "hunter2") {
		t.Errorf("text/scope after redaction = %q / %q", got.Text, got.AppliesTo)
	}
	if !got.Redacted() || got.RedactedBy != "admin@example.com" || got.RedactedReason != "a password was pasted into the text" {
		t.Errorf("redaction not recorded: %+v", got)
	}
	// A note whose words are gone cannot go into a version, so redacting retires it.
	if got.Status != NoteRetired || got.RetiredBy != "admin@example.com" || !strings.HasPrefix(got.RetiredReason, "text redacted: ") {
		t.Errorf("redaction should retire the note and say why: %+v", got)
	}
	if el, _ := s.Eligible(ctx, "pbs_x", time.Now()); len(el) != 0 {
		t.Errorf("a redacted note is eligible for synthesis: %v", el)
	}
	// The row and its links stay.
	if uses, _ := s.Uses(ctx, n.NoteID); len(uses) != 1 {
		t.Errorf("uses = %d, want the link to the draft kept", len(uses))
	}
	if g, err := s.Get(ctx, n.NoteID); err != nil || g.Text != "[redacted]" || g.CreatedBy != "alice@example.com" {
		t.Errorf("stored row: %+v %v, want the redacted text and the original author", g, err)
	}
}

// A note that was already retired keeps who retired it and why: redacting it must not
// rewrite that history.
func TestSiteNote_RedactKeepsAnEarlierRetirement(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := preRegistered("pbs_x", "k")
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Retire(ctx, n.NoteID, "bob@example.com", "loader decommissioned"); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.Redact(ctx, n.NoteID, "admin@example.com", "oops")
	if err != nil {
		t.Fatal(err)
	}
	if got.RetiredBy != "bob@example.com" || got.RetiredReason != "loader decommissioned" {
		t.Errorf("retirement rewritten by the redaction: %+v", got)
	}
	if got.RedactedBy != "admin@example.com" {
		t.Errorf("redaction not recorded: %+v", got)
	}
}

func TestSiteNote_RedactIsStrict(t *testing.T) {
	ctx := context.Background()
	s := siteNoteTestStore(t)
	n := preRegistered("pbs_x", "k")
	if err := s.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Redact(ctx, n.NoteID, "", "r"); !errors.Is(err, ErrNoteInvalid) {
		t.Errorf("redact without a person = %v, want ErrNoteInvalid", err)
	}
	if _, _, err := s.Redact(ctx, n.NoteID, "admin@example.com", "  "); !errors.Is(err, ErrNoteInvalid) {
		t.Errorf("redact without a reason = %v, want ErrNoteInvalid", err)
	}
	if _, _, err := s.Redact(ctx, "note_missing", "admin@example.com", "r"); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("redact a missing note = %v, want sql.ErrNoRows", err)
	}
	if _, _, err := s.Redact(ctx, n.NoteID, "admin@example.com", "r"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Redact(ctx, n.NoteID, "admin@example.com", "again"); !errors.Is(err, ErrNoteState) {
		t.Errorf("redacting twice = %v, want ErrNoteState: the words are already gone", err)
	}
}

// A database created before redaction existed has the table without its columns, and the
// store must bring it forward without losing the notes in it.
func TestSiteNoteStore_MigratesATableWithoutTheRedactionColumns(t *testing.T) {
	raw, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "old.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, stmt := range []string{
		`CREATE TABLE site_notes (
    note_id TEXT PRIMARY KEY, series_id TEXT NOT NULL, text TEXT NOT NULL, applies_to TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL, source TEXT NOT NULL, run_id TEXT NOT NULL DEFAULT '', created_by TEXT NOT NULL,
    created_at TEXT NOT NULL, confirmed_by TEXT NOT NULL DEFAULT '', confirmed_at TEXT NOT NULL DEFAULT '',
    valid_until TEXT NOT NULL DEFAULT '', review_by TEXT NOT NULL DEFAULT '', retired_by TEXT NOT NULL DEFAULT '',
    retired_at TEXT NOT NULL DEFAULT '', retired_reason TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO site_notes (note_id, series_id, text, status, source, created_by, created_at)
     VALUES ('note_old', 'pbs_x', 'written before redaction existed', 'confirmed', 'pre-registered', 'alice@example.com', '2026-12-03T09:00:00Z')`,
	} {
		if _, err := raw.DB().Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewSiteNoteStore(raw.DB(), false)
	if err != nil {
		t.Fatalf("migrating: %v", err)
	}
	if _, err := NewSiteNoteStore(raw.DB(), false); err != nil {
		t.Fatalf("migrating twice must be harmless: %v", err)
	}
	ctx := context.Background()
	got, err := s.Get(ctx, "note_old")
	if err != nil || got.Text != "written before redaction existed" || got.Redacted() {
		t.Fatalf("the old note after migration: %+v %v", got, err)
	}
	if red, _, err := s.Redact(ctx, "note_old", "admin@example.com", "test"); err != nil || !red.Redacted() {
		t.Errorf("redacting a migrated note: %+v %v", red, err)
	}
}

func siteNoteEvent(reason string) *Event {
	ts := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	e := NewSiteNoteEvent(SiteNoteChange{
		Kind: NoteChangeRetired, NoteID: "note_1", SeriesID: "pbs_x", Status: NoteRetired, Source: NotePreRegistered,
		ContentDigest: DigestSiteNoteContent("t", ""), By: "alice", Reason: reason, At: ts,
	})
	e.EventID, e.Timestamp = "evt_n", ts
	return e
}

// The event is covered by the hash, and an event without one hashes exactly as before.
func TestComputeEventHash_CoversTheSiteNoteChange(t *testing.T) {
	if ComputeEventHash(siteNoteEvent("a")) == ComputeEventHash(siteNoteEvent("b")) {
		t.Error("the reason is not part of the hash: it could be edited afterwards")
	}
	other := siteNoteEvent("a")
	other.SiteNoteChange.ContentDigest = DigestSiteNoteContent("different", "")
	if ComputeEventHash(siteNoteEvent("a")) == ComputeEventHash(other) {
		t.Error("the content digest is not part of the hash: the note could be swapped afterwards")
	}
	if ComputeEventHash(siteNoteEvent("a")) == legacyHash(siteNoteEvent("a")) {
		t.Error("a site note event hashes like one without a payload")
	}
	plain := &Event{EventID: "evt_p", Timestamp: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), EventType: EventTypeDelegation,
		PrevHash: GenesisHash, Session: Session{ID: "s"}, Input: Input{UserQuery: "q"}}
	if ComputeEventHash(plain) != legacyHash(plain) {
		t.Error("an event without a site note change must hash as it always did")
	}
}

// Through the store: a chain with note events in it verifies, a reason edited afterwards
// behind the store's back breaks it, and a redaction, which never touches an event, does not.
func TestStoreChain_VerifiesWithSiteNoteEventsAndSurvivesRedaction(t *testing.T) {
	store, err := NewStore(StoreConfig{DBPath: filepath.Join(t.TempDir(), "t.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	notes, err := NewSiteNoteStore(store.DB(), false)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rec := func(e *Event) {
		t.Helper()
		if err := store.Record(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	n := preRegistered("pbs_x", "a password: hunter2")
	if err := notes.Create(ctx, n); err != nil {
		t.Fatal(err)
	}
	rec(NewSiteNoteEvent(SiteNoteChange{Kind: NoteChangeRecorded, NoteID: n.NoteID, SeriesID: "pbs_x", Status: n.Status,
		Source: n.Source, ContentDigest: n.Digest(), By: "alice@example.com"}))
	rec(NewSiteNoteEvent(SiteNoteChange{Kind: NoteChangeRetired, NoteID: n.NoteID, SeriesID: "pbs_x", Status: NoteRetired,
		ContentDigest: n.Digest(), By: "bob@example.com", Reason: "loader decommissioned"}))
	rec(&Event{EventType: EventTypeDelegation, Session: Session{ID: "s"}, Input: Input{UserQuery: "after"}})

	if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid || st.TotalEvents != 3 {
		t.Fatalf("chain with note events in it: %+v (%v)", st, err)
	}

	// Redaction removes the words from the note row. The events hold a digest, so the chain holds.
	redacted, digest, err := notes.Redact(ctx, n.NoteID, "admin@example.com", "a password was pasted")
	if err != nil {
		t.Fatal(err)
	}
	rec(NewSiteNoteEvent(SiteNoteChange{Kind: NoteChangeRedacted, NoteID: n.NoteID, SeriesID: "pbs_x", Status: redacted.Status,
		ContentDigest: digest, By: "admin@example.com", Reason: "a password was pasted"}))
	if st, err := store.VerifyIntegrity(ctx); err != nil || !st.Valid || st.TotalEvents != 4 {
		t.Fatalf("chain after a redaction: %+v (%v)", st, err)
	}
	var raw string
	if err := store.DB().QueryRowContext(ctx, `SELECT group_concat(raw_json) FROM audit_events WHERE event_type = 'site_note'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "hunter2") {
		t.Error("the note's text is in the audit chain: a redaction could never remove it")
	}

	if _, err := store.DB().ExecContext(ctx,
		`UPDATE audit_events SET raw_json = REPLACE(raw_json, 'loader decommissioned', 'looked fine') WHERE event_type = 'site_note'`); err != nil {
		t.Fatal(err)
	}
	if st, err := store.VerifyIntegrity(ctx); err != nil || st.Valid {
		t.Errorf("editing the reason of a recorded note change did not break the chain: %+v (%v)", st, err)
	}
}
