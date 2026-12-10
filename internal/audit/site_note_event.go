package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// EventTypeSiteNote is emitted for every change to a site note: recorded, confirmed,
// retired, redacted, and used (a draft playbook was synthesized with it). A note changes
// what a playbook says and so what the system does, which makes the record of who put the
// knowledge in, who confirmed it and which draft it shaped part of the governance trail.
const EventTypeSiteNote EventType = "site_note"

// Kinds of site note change (SiteNoteChange.Kind).
const (
	NoteChangeRecorded  = "recorded"
	NoteChangeConfirmed = "confirmed"
	NoteChangeRetired   = "retired"
	NoteChangeRedacted  = "redacted"
	NoteChangeUsed      = "used"
)

const digestPrefix = "sha256:"

// SiteNoteChange is the payload of a site_note event.
//
// It carries a digest of the note's content, not the content. The hash chain covers this
// payload, so if it held the text a redaction (the only way text leaves the system) would
// break chain verification. With a digest the trail still proves "a note with this content
// was confirmed by alice", while the text itself stays in the note row, where it can be
// redacted. A redaction event carries the digest of what was removed.
type SiteNoteChange struct {
	// Kind is one of the NoteChange* constants.
	Kind string `json:"kind"`

	NoteID   string `json:"note_id"`
	SeriesID string `json:"series_id"`

	// Status is the note's status after the change.
	Status string `json:"status"`
	// Source is pre-registered, gate-flag or postmortem, with the run a flag or a follow-up was raised on.
	Source string `json:"source,omitempty"`
	RunID  string `json:"run_id,omitempty"`

	// ContentDigest is SiteNote.Digest at the time of the change ("sha256:..."): the text and
	// applies_to together.
	ContentDigest string `json:"content_digest,omitempty"`

	ValidUntil time.Time `json:"valid_until,omitzero"`
	ReviewBy   time.Time `json:"review_by,omitzero"`

	// PlaybookID is the draft a NoteUsed event says was synthesized with the note.
	PlaybookID string `json:"playbook_id,omitempty"`

	// By is who acted, as the service saw them; Reason is what they gave (retire, redact).
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`

	At time.Time `json:"at"`
}

// Digest is the hash of the content a person wrote: the text and where it applies, so
// changing either changes it. Two notes with the same words and scope have the same digest.
func (n *SiteNote) Digest() string {
	return DigestSiteNoteContent(n.Text, n.AppliesTo)
}

// DigestSiteNoteContent hashes a note's text and applies_to, separated so that moving words
// from one to the other changes the digest.
func DigestSiteNoteContent(text, appliesTo string) string {
	sum := sha256.Sum256([]byte(text + "\x00" + appliesTo))
	return digestPrefix + hex.EncodeToString(sum[:])
}

// NewSiteNoteEvent builds the audit event for a change. The series is the trace, so every
// change to a series' notes reads together.
func NewSiteNoteEvent(c SiteNoteChange) *Event {
	if c.At.IsZero() {
		c.At = time.Now().UTC()
	}
	return &Event{
		EventType:      EventTypeSiteNote,
		TraceID:        "site_notes:" + c.SeriesID,
		Origin:         "gateway",
		ActionClass:    ActionWrite,
		SiteNoteChange: &c,
	}
}
