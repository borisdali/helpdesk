package audit

import "time"

// EventTypePlaybookActivated is emitted each time a playbook version becomes the
// active one of its series: a draft promoted (activate) or an earlier version put
// back (rollback). It is the record of who changed what the system runs, and why.
const EventTypePlaybookActivated EventType = "playbook_activated"

// Kinds of activation.
const (
	// ActivationPromote is a draft made active.
	ActivationPromote = "activate"
	// ActivationRollback is an earlier version made active again, a system version
	// included. A reason is required.
	ActivationRollback = "rollback"
)

// PlaybookActivation is the payload of a playbook_activated event.
type PlaybookActivation struct {
	// Kind is ActivationPromote or ActivationRollback.
	Kind string `json:"kind"`

	PlaybookID string `json:"playbook_id"`
	SeriesID   string `json:"series_id"`
	Version    string `json:"version"`
	Name       string `json:"name,omitempty"`
	Source     string `json:"source,omitempty"` // system | generated | imported | manual

	// PreviousPlaybookID and PreviousVersion are what was active before; empty when
	// the series had no active version.
	PreviousPlaybookID string `json:"previous_playbook_id,omitempty"`
	PreviousVersion    string `json:"previous_version,omitempty"`

	// By is the caller's identity as the service saw it; Reason is what they gave.
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`

	// JudgeVerdict is the verdict stored on the version when it was activated
	// (APPROVE, NEEDS_REVIEW, REJECT), empty when it had none. Recorded so a
	// later look at a version that did not improve can see what was said then.
	JudgeVerdict string `json:"judge_verdict,omitempty"`

	ActivatedAt time.Time `json:"activated_at"`
}

// NewPlaybookActivationEvent builds the audit event for an activation. The series
// is the trace, so every activation of a series reads together.
func NewPlaybookActivationEvent(a PlaybookActivation) *Event {
	return &Event{
		EventType:          EventTypePlaybookActivated,
		TraceID:            "playbook:" + a.SeriesID,
		Origin:             "gateway",
		ActionClass:        ActionWrite,
		PlaybookActivation: &a,
	}
}
