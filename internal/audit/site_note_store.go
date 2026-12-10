package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Site note statuses. Only a confirmed note reaches playbook synthesis.
const (
	NoteProposed  = "proposed"
	NoteConfirmed = "confirmed"
	NoteRetired   = "retired"
)

// Site note sources.
const (
	// NotePreRegistered is knowledge written ahead of time, in daytime.
	NotePreRegistered = "pre-registered"
	// NoteGateFlag is a line flagged at a gate during an incident. It is always
	// born proposed and linked to the run it was flagged on.
	NoteGateFlag = "gate-flag"
	// NotePostmortem is a follow-up filed from a postmortem for a recorded breach (a restore
	// that overran its objective or its plan). Like a gate flag it is always born proposed and
	// linked to the run it was recorded on, and a person with authority confirms it later.
	NotePostmortem = "postmortem"
)

// linkedToRun says a note of this source is born proposed and names the run it came from.
func linkedToRun(source string) bool {
	return source == NoteGateFlag || source == NotePostmortem
}

const (
	maxNoteTextLen      = 2000
	maxNoteAppliesToLen = 500
)

// ErrNoteState is returned when a transition does not apply to a note's current
// status (confirming a note that is not proposed, retiring one already retired).
var ErrNoteState = errors.New("site note: transition not allowed from its current status")

// ErrNoteInvalid is matched (errors.Is) by every refusal that is the caller's to
// fix, as opposed to a database failure, so a handler can answer 400 for one and
// 500 for the other.
var ErrNoteInvalid = errors.New("invalid site note")

type invalidNoteError struct{ msg string }

func (e invalidNoteError) Error() string        { return "site note: " + e.msg }
func (e invalidNoteError) Is(target error) bool { return target == ErrNoteInvalid }

func invalidNote(format string, a ...any) error {
	return invalidNoteError{msg: fmt.Sprintf(format, a...)}
}

// SiteNote is something a named person knows about the system a database serves,
// recorded so it can outlive the incident that surfaced it and reach the next
// playbook version. See docs/SITE_NOTES.md.
//
// Scope is free text in v1: AppliesTo is carried verbatim into the rule a version
// is synthesized with, and nothing evaluates it. The note says what it knows; it
// does not decide where it applies.
type SiteNote struct {
	NoteID        string    `json:"note_id"`
	SeriesID      string    `json:"series_id"`
	Text          string    `json:"text"`
	AppliesTo     string    `json:"applies_to,omitempty"`
	Status        string    `json:"status"`
	Source        string    `json:"source"`
	RunID         string    `json:"run_id,omitempty"` // the run a gate-flag was raised on
	CreatedBy     string    `json:"created_by"`
	CreatedAt     time.Time `json:"created_at"`
	ConfirmedBy   string    `json:"confirmed_by,omitempty"`
	ConfirmedAt   time.Time `json:"confirmed_at,omitzero"`
	ValidUntil    time.Time `json:"valid_until,omitzero"`
	ReviewBy      time.Time `json:"review_by,omitzero"`
	RetiredBy     string    `json:"retired_by,omitempty"`
	RetiredAt     time.Time `json:"retired_at,omitzero"`
	RetiredReason string    `json:"retired_reason,omitempty"`
	// RedactedAt is set when the note's text was removed (see Redact). The row, its status and
	// its links stay; the words do not.
	RedactedBy     string    `json:"redacted_by,omitempty"`
	RedactedAt     time.Time `json:"redacted_at,omitzero"`
	RedactedReason string    `json:"redacted_reason,omitempty"`
}

// Redacted reports whether the note's text has been removed.
func (n *SiteNote) Redacted() bool { return !n.RedactedAt.IsZero() }

// redactedText is what a redacted note's text becomes.
const redactedText = "[redacted]"

// Expired reports whether the note's validity window has closed at now. An expired
// note is not incorporated into new versions; a version that already embeds it
// stays as it is until someone makes the next one.
func (n *SiteNote) Expired(now time.Time) bool {
	return !n.ValidUntil.IsZero() && !n.ValidUntil.After(now)
}

// PastReview reports whether the note's review date has passed at now.
func (n *SiteNote) PastReview(now time.Time) bool {
	return !n.ReviewBy.IsZero() && !n.ReviewBy.After(now)
}

// SiteNoteUse records that a draft playbook was synthesized with a note, which is
// what makes "why does 1.8 say never to kill ldgr_sync" answerable.
type SiteNoteUse struct {
	NoteID     string    `json:"note_id"`
	PlaybookID string    `json:"playbook_id"`
	UsedAt     time.Time `json:"used_at"`
}

// SiteNoteQuery filters List. Empty fields do not filter; Status "" lists every
// status.
type SiteNoteQuery struct {
	SeriesID string
	Status   string
}

// SiteNoteStore persists site notes and their uses. It shares the audit Store's
// database.
type SiteNoteStore struct {
	db         *rebindDB
	isPostgres bool
}

// NewSiteNoteStore creates the site_notes and site_note_uses tables (if absent).
func NewSiteNoteStore(db *rebindDB, isPostgres bool) (*SiteNoteStore, error) {
	s := &SiteNoteStore{db: db, isPostgres: isPostgres}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS site_notes (
    note_id        TEXT PRIMARY KEY,
    series_id      TEXT NOT NULL,
    text           TEXT NOT NULL,
    applies_to     TEXT NOT NULL DEFAULT '',
    status         TEXT NOT NULL,
    source         TEXT NOT NULL,
    run_id         TEXT NOT NULL DEFAULT '',
    created_by     TEXT NOT NULL,
    created_at     TEXT NOT NULL,
    confirmed_by   TEXT NOT NULL DEFAULT '',
    confirmed_at   TEXT NOT NULL DEFAULT '',
    valid_until    TEXT NOT NULL DEFAULT '',
    review_by      TEXT NOT NULL DEFAULT '',
    retired_by     TEXT NOT NULL DEFAULT '',
    retired_at     TEXT NOT NULL DEFAULT '',
    retired_reason TEXT NOT NULL DEFAULT '',
    redacted_by     TEXT NOT NULL DEFAULT '',
    redacted_at     TEXT NOT NULL DEFAULT '',
    redacted_reason TEXT NOT NULL DEFAULT ''
)`,
		`CREATE INDEX IF NOT EXISTS idx_site_notes_series ON site_notes (series_id, status)`,
		`CREATE TABLE IF NOT EXISTS site_note_uses (
    note_id     TEXT NOT NULL,
    playbook_id TEXT NOT NULL,
    used_at     TEXT NOT NULL,
    PRIMARY KEY (note_id, playbook_id)
)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return nil, fmt.Errorf("create site notes schema: %w", err)
		}
	}
	// A database created before redaction existed has the table without these columns, and
	// CREATE TABLE IF NOT EXISTS leaves it as it was.
	for _, col := range []string{"redacted_by", "redacted_at", "redacted_reason"} {
		stmt := `ALTER TABLE site_notes ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`
		if isPostgres {
			stmt = `ALTER TABLE site_notes ADD COLUMN IF NOT EXISTS ` + col + ` TEXT NOT NULL DEFAULT ''`
		}
		if _, err := db.Exec(stmt); err != nil && !containsAny(err.Error(), "duplicate column", "already exists") {
			return nil, fmt.Errorf("site notes migrate: %s: %w", stmt, err)
		}
	}
	return s, nil
}

// Create validates and stores a note. The caller decides the status (a note whose
// author may confirm is born confirmed); Create enforces what no status may break:
// a series, text, a known source, an author, a run for a gate flag, and that a
// gate flag is never born confirmed.
func (s *SiteNoteStore) Create(ctx context.Context, n *SiteNote) error {
	n.SeriesID = strings.TrimSpace(n.SeriesID)
	n.Text = strings.TrimSpace(n.Text)
	n.AppliesTo = strings.TrimSpace(n.AppliesTo)
	switch {
	case n.SeriesID == "":
		return invalidNote("series_id is required")
	case n.Text == "":
		return invalidNote("text is required")
	case len(n.Text) > maxNoteTextLen:
		return invalidNote("text is %d characters, the limit is %d: a note is one thing the system should know, not a document", len(n.Text), maxNoteTextLen)
	case len(n.AppliesTo) > maxNoteAppliesToLen:
		return invalidNote("applies_to is %d characters, the limit is %d", len(n.AppliesTo), maxNoteAppliesToLen)
	case n.CreatedBy == "":
		return invalidNote("created_by is required: there are no anonymous notes")
	case n.Source != NotePreRegistered && !linkedToRun(n.Source):
		return invalidNote("source must be %q, %q or %q, got %q", NotePreRegistered, NoteGateFlag, NotePostmortem, n.Source)
	case linkedToRun(n.Source) && n.RunID == "":
		return invalidNote("a %s note must name the run it was raised on (run_id)", n.Source)
	case linkedToRun(n.Source) && n.Status == NoteConfirmed:
		return invalidNote("a %s note is born proposed; confirming it is a separate, later act", n.Source)
	case n.Status != NoteProposed && n.Status != NoteConfirmed:
		return invalidNote("a new note is %q or %q, got %q", NoteProposed, NoteConfirmed, n.Status)
	}
	now := time.Now().UTC()
	if n.NoteID == "" {
		n.NoteID = "note_" + uuid.New().String()[:8]
	}
	n.CreatedAt = now
	if n.Status == NoteConfirmed {
		n.ConfirmedBy = n.CreatedBy
		n.ConfirmedAt = now
	}
	_, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
INSERT INTO site_notes
    (note_id, series_id, text, applies_to, status, source, run_id, created_by, created_at,
     confirmed_by, confirmed_at, valid_until, review_by)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		n.NoteID, n.SeriesID, n.Text, n.AppliesTo, n.Status, n.Source, n.RunID, n.CreatedBy, fmtNoteTime(n.CreatedAt),
		n.ConfirmedBy, fmtNoteTime(n.ConfirmedAt), fmtNoteTime(n.ValidUntil), fmtNoteTime(n.ReviewBy))
	if err != nil {
		return fmt.Errorf("create site note: %w", err)
	}
	return nil
}

const siteNoteColumns = `note_id, series_id, text, applies_to, status, source, run_id, created_by, created_at,
    confirmed_by, confirmed_at, valid_until, review_by, retired_by, retired_at, retired_reason,
    redacted_by, redacted_at, redacted_reason`

type rowScanner interface{ Scan(dest ...any) error }

func scanSiteNote(r rowScanner) (*SiteNote, error) {
	var n SiteNote
	var created, confirmed, validUntil, reviewBy, retired, redacted string
	if err := r.Scan(&n.NoteID, &n.SeriesID, &n.Text, &n.AppliesTo, &n.Status, &n.Source, &n.RunID, &n.CreatedBy, &created,
		&n.ConfirmedBy, &confirmed, &validUntil, &reviewBy, &n.RetiredBy, &retired, &n.RetiredReason,
		&n.RedactedBy, &redacted, &n.RedactedReason); err != nil {
		return nil, err
	}
	n.CreatedAt = parseNoteTime(created)
	n.ConfirmedAt = parseNoteTime(confirmed)
	n.ValidUntil = parseNoteTime(validUntil)
	n.ReviewBy = parseNoteTime(reviewBy)
	n.RetiredAt = parseNoteTime(retired)
	n.RedactedAt = parseNoteTime(redacted)
	return &n, nil
}

// Get returns one note, or sql.ErrNoRows.
func (s *SiteNoteStore) Get(ctx context.Context, id string) (*SiteNote, error) {
	return scanSiteNote(s.db.QueryRowContext(ctx,
		rebind(s.isPostgres, `SELECT `+siteNoteColumns+` FROM site_notes WHERE note_id = ?`), id))
}

// List returns notes matching q, oldest first (the order they were written is the
// order a reader expects to see them in).
func (s *SiteNoteStore) List(ctx context.Context, q SiteNoteQuery) ([]*SiteNote, error) {
	query := `SELECT ` + siteNoteColumns + ` FROM site_notes WHERE 1=1`
	var args []any
	if q.SeriesID != "" {
		query += ` AND series_id = ?`
		args = append(args, q.SeriesID)
	}
	if q.Status != "" {
		query += ` AND status = ?`
		args = append(args, q.Status)
	}
	query += ` ORDER BY created_at ASC, note_id ASC`
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, query), args...)
	if err != nil {
		return nil, fmt.Errorf("list site notes: %w", err)
	}
	defer rows.Close()
	var out []*SiteNote
	for rows.Next() {
		n, err := scanSiteNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UsedBy returns the notes a playbook version was synthesized with, oldest first. It is the
// answer to "what was this version told", for the judge and for a person reading a diff.
func (s *SiteNoteStore) UsedBy(ctx context.Context, playbookID string) ([]*SiteNote, error) {
	var cols []string
	for _, c := range strings.Split(siteNoteColumns, ",") {
		cols = append(cols, "n."+strings.TrimSpace(c))
	}
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres, `
SELECT `+strings.Join(cols, ", ")+`
FROM site_notes n JOIN site_note_uses u ON u.note_id = n.note_id
WHERE u.playbook_id = ? ORDER BY n.created_at ASC, n.note_id ASC`), playbookID)
	if err != nil {
		return nil, fmt.Errorf("site notes used by %s: %w", playbookID, err)
	}
	defer rows.Close()
	var out []*SiteNote
	for rows.Next() {
		n, err := scanSiteNote(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Eligible returns the notes a new version of a series may be synthesized with:
// confirmed, and not past their validity window at now.
func (s *SiteNoteStore) Eligible(ctx context.Context, seriesID string, now time.Time) ([]*SiteNote, error) {
	confirmed, err := s.List(ctx, SiteNoteQuery{SeriesID: seriesID, Status: NoteConfirmed})
	if err != nil {
		return nil, err
	}
	var out []*SiteNote
	for _, n := range confirmed {
		if !n.Expired(now) {
			out = append(out, n)
		}
	}
	return out, nil
}

// Confirm moves a proposed note to confirmed. It is a deliberate second act: the
// author of a gate flag, in the middle of an incident, has not confirmed anything.
func (s *SiteNoteStore) Confirm(ctx context.Context, id, by string) (*SiteNote, error) {
	if by == "" {
		return nil, invalidNote("confirming needs a named person")
	}
	res, err := s.db.ExecContext(ctx, rebind(s.isPostgres,
		`UPDATE site_notes SET status = ?, confirmed_by = ?, confirmed_at = ? WHERE note_id = ? AND status = ?`),
		NoteConfirmed, by, fmtNoteTime(time.Now().UTC()), id, NoteProposed)
	if err != nil {
		return nil, fmt.Errorf("confirm site note: %w", err)
	}
	return s.afterTransition(ctx, id, res)
}

// Retire ends a note. A reason is required: a rule that was once someone's
// knowledge and is no longer is worth knowing why. Retiring keeps the row, and any
// version that embeds the note keeps its rule until the next version replaces it.
func (s *SiteNoteStore) Retire(ctx context.Context, id, by, reason string) (*SiteNote, error) {
	reason = strings.TrimSpace(reason)
	if by == "" {
		return nil, invalidNote("retiring needs a named person")
	}
	if reason == "" {
		return nil, invalidNote("a reason is required to retire a note")
	}
	res, err := s.db.ExecContext(ctx, rebind(s.isPostgres,
		`UPDATE site_notes SET status = ?, retired_by = ?, retired_at = ?, retired_reason = ?
		 WHERE note_id = ? AND status <> ?`),
		NoteRetired, by, fmtNoteTime(time.Now().UTC()), reason, id, NoteRetired)
	if err != nil {
		return nil, fmt.Errorf("retire site note: %w", err)
	}
	return s.afterTransition(ctx, id, res)
}

// Redact removes a note's text and scope, the one way words leave the system. It is for
// something that should never have been stored (a hostname, a credential, a name): free
// text from people will have some. The row stays, with its status, its dates and its links
// to the drafts built with it, and it is retired if it was not already, because a rule whose
// words are gone cannot be put into a new version. It returns the note as it now is and the
// digest of the content that was removed, which the audit event carries so the trail still
// says which content went.
//
// Redaction does not reach into a version that already embeds the rule: that is a playbook,
// and its text is a version's to replace.
func (s *SiteNoteStore) Redact(ctx context.Context, id, by, reason string) (*SiteNote, string, error) {
	reason = strings.TrimSpace(reason)
	if by == "" {
		return nil, "", invalidNote("redacting needs a named person")
	}
	if reason == "" {
		return nil, "", invalidNote("a reason is required to redact a note (say why, not what: the reason is recorded in the clear)")
	}
	before, err := s.Get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if before.Redacted() {
		return nil, "", ErrNoteState
	}
	digest := before.Digest()
	now := fmtNoteTime(time.Now().UTC())
	// The retire columns are filled only when this redaction is what retires the note.
	res, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
UPDATE site_notes SET
    text = ?, applies_to = '',
    retired_by     = CASE WHEN status = ? THEN retired_by ELSE ? END,
    retired_at     = CASE WHEN status = ? THEN retired_at ELSE ? END,
    retired_reason = CASE WHEN status = ? THEN retired_reason ELSE ? END,
    status = ?,
    redacted_by = ?, redacted_at = ?, redacted_reason = ?
WHERE note_id = ? AND redacted_at = ''`),
		redactedText,
		NoteRetired, by,
		NoteRetired, now,
		NoteRetired, "text redacted: "+reason,
		NoteRetired,
		by, now, reason, id)
	if err != nil {
		return nil, "", fmt.Errorf("redact site note: %w", err)
	}
	after, err := s.afterTransition(ctx, id, res)
	if err != nil {
		return nil, "", err
	}
	return after, digest, nil
}

// afterTransition distinguishes "no such note" from "not in a state this applies
// to" when an UPDATE matched nothing, and returns the updated note otherwise.
func (s *SiteNoteStore) afterTransition(ctx context.Context, id string, res sql.Result) (*SiteNote, error) {
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		if _, gerr := s.Get(ctx, id); gerr != nil {
			return nil, gerr // sql.ErrNoRows when there is no such note
		}
		return nil, ErrNoteState
	}
	return s.Get(ctx, id)
}

// RecordUse notes that a draft was synthesized with a note. Recording the same pair
// twice is not an error.
func (s *SiteNoteStore) RecordUse(ctx context.Context, noteID, playbookID string) error {
	if noteID == "" || playbookID == "" {
		return invalidNote("a use needs note_id and playbook_id")
	}
	_, err := s.db.ExecContext(ctx, rebind(s.isPostgres, `
INSERT INTO site_note_uses (note_id, playbook_id, used_at) VALUES (?, ?, ?)
ON CONFLICT (note_id, playbook_id) DO NOTHING`), noteID, playbookID, fmtNoteTime(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("record site note use: %w", err)
	}
	return nil
}

// Uses returns the drafts a note was synthesized into, oldest first.
func (s *SiteNoteStore) Uses(ctx context.Context, noteID string) ([]*SiteNoteUse, error) {
	rows, err := s.db.QueryContext(ctx, rebind(s.isPostgres,
		`SELECT note_id, playbook_id, used_at FROM site_note_uses WHERE note_id = ? ORDER BY used_at ASC, playbook_id ASC`), noteID)
	if err != nil {
		return nil, fmt.Errorf("site note uses: %w", err)
	}
	defer rows.Close()
	var out []*SiteNoteUse
	for rows.Next() {
		var u SiteNoteUse
		var used string
		if err := rows.Scan(&u.NoteID, &u.PlaybookID, &used); err != nil {
			return nil, err
		}
		u.UsedAt = parseNoteTime(used)
		out = append(out, &u)
	}
	return out, rows.Err()
}

// fmtNoteTime stores a time as RFC3339 text, or "" for the zero time (no date).
func fmtNoteTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// parseNoteTime is the inverse of fmtNoteTime: "" is the zero time.
func parseNoteTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	return parseFlexTime(s)
}
