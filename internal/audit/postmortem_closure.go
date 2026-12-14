package audit

// The closure of a postmortem's follow-up: the record that a person decided what came of an
// incident's breach, when the answer is not a lesson written into a note.
//
// A breach of an objective is a thing someone must decide about. Most of the time the answer is
// knowledge (a site note, see `vault postmortem --lesson`). Sometimes the answer is that a policy
// or an objective was changed instead, or that nothing will be done and why. Each of those is a
// decision, and a "no" or an "instead" needs a name and a reason as much as a "yes": without a
// record, a breach that nobody acted on is indistinguishable from one nobody saw.
//
// It is an audit event, hash-chained like the rest: who, why, which incident and what was done
// cannot be edited afterwards without breaking the chain after it. There is no table. A later
// closure for the same incident supersedes an earlier one; the earlier stays in the trail.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// EventTypePostmortemClosure is written when a person closes an incident's postmortem follow-up.
const EventTypePostmortemClosure EventType = "postmortem_closure"

// The kinds of closure a person records. A lesson is not among them: filing a lesson note closes
// the loop by itself, and is read from the note.
const (
	// ClosurePolicy: a policy or an objective was changed instead. It names what changed (Ref).
	ClosurePolicy = "policy"
	// ClosureAccepted: nothing will be done, and the reason says why.
	ClosureAccepted = "accepted"
)

const (
	maxClosureReasonLen = 1000
	maxClosureFieldLen  = 200
)

// PostmortemClosure is the payload of a postmortem_closure event.
type PostmortemClosure struct {
	// RunID is the incident's entry run (plr_...), the id `vault postmortem` takes.
	RunID string `json:"run_id"`
	Kind  string `json:"kind"`
	// Reason is the person's own words: why nothing more is done, or what was changed instead.
	Reason string `json:"reason"`
	// ClosedBy is the named person. There are no anonymous closures.
	ClosedBy string `json:"closed_by"`
	// Owner is who now owns whatever remains, when someone does.
	Owner string `json:"owner,omitempty"`
	// Ref points at what was done: a ticket, a change, a commit. Required for a policy change.
	Ref string `json:"ref,omitempty"`
}

// ClosureRecord is a closure as read back from the trail.
type ClosureRecord struct {
	PostmortemClosure
	At      time.Time `json:"at"`
	EventID string    `json:"event_id"`
}

// ErrClosureInvalid is returned for a closure that cannot be recorded. A handler answers it 400.
var ErrClosureInvalid = errors.New("postmortem closure: invalid request")

// Validate says whether a closure can be recorded, with what is wrong in the error.
func (c PostmortemClosure) Validate() error {
	bad := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrClosureInvalid, fmt.Sprintf(format, a...))
	}
	switch {
	case strings.TrimSpace(c.RunID) == "":
		return bad("an incident (its entry run, plr_...) is required")
	case c.Kind != ClosurePolicy && c.Kind != ClosureAccepted:
		return bad("kind must be %q or %q, got %q (a lesson is filed with --lesson, not closed)", ClosurePolicy, ClosureAccepted, c.Kind)
	case strings.TrimSpace(c.ClosedBy) == "":
		return bad("a closure is made by a named person: there are no anonymous closures")
	case strings.TrimSpace(c.Reason) == "":
		return bad("say why (what was changed instead, or why nothing will be done)")
	case len([]rune(c.Reason)) > maxClosureReasonLen:
		return bad("the reason is %d characters, the limit is %d", len([]rune(c.Reason)), maxClosureReasonLen)
	case c.Kind == ClosurePolicy && strings.TrimSpace(c.Ref) == "":
		return bad("a policy change names what changed (a ticket, a change, a commit): give a ref")
	case len([]rune(c.Owner)) > maxClosureFieldLen || len([]rune(c.Ref)) > maxClosureFieldLen:
		return bad("owner and ref are at most %d characters each", maxClosureFieldLen)
	}
	return nil
}

// RecordPostmortemClosure records a closure as one audit event and returns it. The caller has
// checked that the run is an incident.
func (s *Store) RecordPostmortemClosure(ctx context.Context, c PostmortemClosure) (*Event, error) {
	c.RunID, c.Reason, c.ClosedBy = strings.TrimSpace(c.RunID), strings.TrimSpace(c.Reason), strings.TrimSpace(c.ClosedBy)
	c.Owner, c.Ref = strings.TrimSpace(c.Owner), strings.TrimSpace(c.Ref)
	if err := c.Validate(); err != nil {
		return nil, err
	}
	ev := &Event{
		EventID:           "pmc_" + uuid.New().String()[:8],
		Timestamp:         time.Now().UTC(),
		EventType:         EventTypePostmortemClosure,
		TraceID:           c.RunID,
		Session:           Session{ID: "postmortem-closure", UserID: c.ClosedBy},
		PostmortemClosure: &c,
	}
	if err := s.Record(ctx, ev); err != nil {
		return nil, fmt.Errorf("record the closure: %w", err)
	}
	return ev, nil
}

// PostmortemClosures reads the closures on record, oldest first, for one incident when runID is
// given and for all of them when it is empty.
func (s *Store) PostmortemClosures(ctx context.Context, runID string) ([]ClosureRecord, error) {
	evs, err := s.Query(ctx, QueryOptions{EventType: EventTypePostmortemClosure, Limit: 10000})
	if err != nil {
		return nil, err
	}
	var out []ClosureRecord
	for _, e := range evs {
		if e.PostmortemClosure == nil || (runID != "" && e.PostmortemClosure.RunID != runID) {
			continue
		}
		out = append(out, ClosureRecord{PostmortemClosure: *e.PostmortemClosure, At: e.Timestamp, EventID: e.EventID})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}
