package audit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// HashAlgorithm identifies the hashing algorithm used.
const HashAlgorithm = "sha256"

// GenesisHash is the hash used for the first event in the chain.
const GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

// ComputeEventHash computes the hash of an event.
// The hash is computed over the canonical JSON representation of the event,
// excluding the EventHash field itself (to avoid circular dependency).
func ComputeEventHash(event *Event) string {
	// Create a copy without the hash field for consistent hashing
	hashInput := struct {
		EventID     string         `json:"event_id"`
		Timestamp   string         `json:"timestamp"`
		EventType   EventType      `json:"event_type"`
		TraceID     string         `json:"trace_id,omitempty"`
		ParentID    string         `json:"parent_id,omitempty"`
		ActionClass ActionClass    `json:"action_class,omitempty"`
		PrevHash    string         `json:"prev_hash,omitempty"`
		Session     Session        `json:"session"`
		Input       Input          `json:"input"`
		Output      *Output        `json:"output,omitempty"`
		Tool        *ToolExecution `json:"tool,omitempty"`
		Approval    *Approval      `json:"approval,omitempty"`
		Decision    *Decision      `json:"decision,omitempty"`
		Outcome     *Outcome       `json:"outcome,omitempty"`
		// RecoveryDecision is the one typed payload the hash covers: it is the
		// record that someone accepted a loss knowingly, so editing it after the
		// fact must break the chain. Omitted when nil, so every other event
		// (and every event recorded before this field existed) hashes exactly as
		// it always did. The other typed payloads added since the hash was
		// defined are not covered; adding them now would invalidate the chain
		// for events already recorded with them.
		RecoveryDecision *RecoveryDecision `json:"recovery_decision,omitempty"`
		// RestoreDrill is covered for the same reason: the table row is the
		// query path, this event is the authority on what was verified.
		// Omitted when nil, so no existing event's hash changes.
		RestoreDrill *DrillRecord `json:"restore_drill,omitempty"`
		// PlaybookActivation is covered because it is the record of who changed which
		// playbook version was live, and why: editing it afterwards must break the
		// chain. Omitted when nil, so no existing event's hash changes.
		PlaybookActivation *PlaybookActivation `json:"playbook_activation,omitempty"`
		// SiteNoteChange is covered because a site note changes what a playbook says: who put
		// the knowledge in, who confirmed it and which draft it shaped must not be editable
		// afterwards. It holds a digest of the note's content, not the text, so a redaction
		// does not break the chain. Omitted when nil, so no existing event's hash changes.
		SiteNoteChange *SiteNoteChange `json:"site_note_change,omitempty"`
		// ChainCheckpoint is covered because it is the record that a named administrator
		// accepted a fork in the chain as explained: editing who, why or which fork afterwards
		// must break the chain. Omitted when nil, so no existing event's hash changes.
		ChainCheckpoint *ChainCheckpoint `json:"chain_checkpoint,omitempty"`
		// PostmortemClosure is covered because it is the record that a named person decided what
		// came of a breach (a policy change, or that nothing would be done and why): editing who,
		// why or which incident afterwards must break the chain. Omitted when nil, so no existing
		// event's hash changes.
		PostmortemClosure *PostmortemClosure `json:"postmortem_closure,omitempty"`
		// Exercise is covered because it is the record of what a test run on a clone did and under which
		// license: editing the license, the outcome or a hop's duration afterwards must break the chain. The
		// estimator can read the durations, so they must not be editable. Omitted when nil, so no existing
		// event's hash changes.
		Exercise *ExerciseRecord `json:"exercise,omitempty"`
		// CapturedFault is covered because it is the record that a real incident was proposed as a fault and that a named
		// person approved or rejected it: editing the fault it is based on, the parameters or who decided afterwards must
		// break the chain. Omitted when nil, so no existing event's hash changes.
		CapturedFault *CapturedFault `json:"captured_fault,omitempty"`
	}{
		EventID:     event.EventID,
		Timestamp:   event.Timestamp.Format("2006-01-02T15:04:05.999999999Z07:00"),
		EventType:   event.EventType,
		TraceID:     event.TraceID,
		ParentID:    event.ParentID,
		ActionClass: event.ActionClass,
		PrevHash:    event.PrevHash,
		Session:     event.Session,
		Input:       event.Input,
		Output:      event.Output,
		Tool:        event.Tool,
		Approval:    event.Approval,
		Decision:    event.Decision,
		Outcome:     event.Outcome,

		RecoveryDecision:   event.RecoveryDecision,
		RestoreDrill:       event.RestoreDrill,
		PlaybookActivation: event.PlaybookActivation,
		SiteNoteChange:     event.SiteNoteChange,
		ChainCheckpoint:    event.ChainCheckpoint,
		PostmortemClosure:  event.PostmortemClosure,
		Exercise:           event.Exercise,
		CapturedFault:      event.CapturedFault,
	}

	data, err := json.Marshal(hashInput)
	if err != nil {
		// Fallback to event ID if marshaling fails
		data = []byte(event.EventID)
	}

	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}

// VerifyEventHash verifies that an event's hash is correct.
func VerifyEventHash(event *Event) bool {
	if event.EventHash == "" {
		return true // No hash to verify (legacy event)
	}
	computed := ComputeEventHash(event)
	return computed == event.EventHash
}

// VerifyChain verifies the integrity of a chain of events.
// Events must be in chronological order.
// Returns the index of the first broken link, or -1 if chain is valid.
func VerifyChain(events []Event) (int, error) {
	if len(events) == 0 {
		return -1, nil
	}

	for i, event := range events {
		// Verify event's own hash
		if event.EventHash != "" && !VerifyEventHash(&event) {
			return i, fmt.Errorf("event %s has invalid hash", event.EventID)
		}

		// Verify chain link (PrevHash matches previous event's hash)
		if i > 0 {
			prevEvent := events[i-1]
			expectedPrevHash := prevEvent.EventHash
			if expectedPrevHash == "" {
				// Compute hash for legacy events
				expectedPrevHash = ComputeEventHash(&prevEvent)
			}

			if event.PrevHash != "" && event.PrevHash != expectedPrevHash {
				return i, fmt.Errorf("event %s has broken chain link: prev_hash=%s, expected=%s",
					event.EventID, event.PrevHash[:16]+"...", expectedPrevHash[:16]+"...")
			}
		} else {
			// First event should have genesis hash or empty
			if event.PrevHash != "" && event.PrevHash != GenesisHash {
				return i, fmt.Errorf("first event %s has invalid prev_hash (expected genesis or empty)",
					event.EventID)
			}
		}
	}

	return -1, nil
}

// ChainStatus represents the integrity status of the audit chain.
type ChainStatus struct {
	// Valid is true when nothing is wrong that nobody has accounted for: the chain is intact,
	// or its only forks have been acknowledged (State says which).
	Valid        bool   `json:"valid"`
	TotalEvents  int    `json:"total_events"`
	HashedEvents int    `json:"hashed_events"`       // Events with hash chains
	LegacyEvents int    `json:"legacy_events"`       // Events without hashes
	BrokenAt     int    `json:"broken_at,omitempty"` // Index of the first unexplained problem (-1 if none)
	Error        string `json:"error,omitempty"`     // What that problem is
	FirstEventID string `json:"first_event_id,omitempty"`
	LastEventID  string `json:"last_event_id,omitempty"`
	LastHash     string `json:"last_hash,omitempty"`

	// State is valid, valid_with_explained_forks, fork or broken. A fork is two writers that
	// appended from the same tip (both branches present, every hash valid); broken is a missing
	// link or a hash that does not match, which no checkpoint can explain.
	State string `json:"state"`
	// Forks counts the forks found and ExplainedForks the ones an administrator acknowledged.
	Forks          int `json:"forks"`
	ExplainedForks int `json:"explained_forks"`
	// Problems lists everything found. Verification does not stop at the first.
	Problems []ChainProblem `json:"problems,omitempty"`
}

// VerifyChainStatus performs a full chain verification and returns status.
func VerifyChainStatus(events []Event) ChainStatus {
	status := ChainStatus{
		TotalEvents: len(events),
		BrokenAt:    -1,
	}

	if len(events) == 0 {
		status.Valid = true
		status.State = ChainValid
		return status
	}

	status.FirstEventID = events[0].EventID
	status.LastEventID = events[len(events)-1].EventID

	// Count hashed vs legacy events
	for _, e := range events {
		if e.EventHash != "" {
			status.HashedEvents++
		} else {
			status.LegacyEvents++
		}
	}

	// Get last hash
	lastEvent := events[len(events)-1]
	if lastEvent.EventHash != "" {
		status.LastHash = lastEvent.EventHash
	} else {
		status.LastHash = ComputeEventHash(&lastEvent)
	}

	// Verify the whole chain, not only up to the first problem.
	analysis := AnalyzeChain(events)
	status.Problems = analysis.Problems
	status.State = analysis.State()
	for _, p := range analysis.Problems {
		if p.Kind == ChainFork {
			status.Forks++
			if p.Explained {
				status.ExplainedForks++
			}
		}
	}
	if unexplained := analysis.Unexplained(); len(unexplained) > 0 {
		status.Valid = false
		status.BrokenAt = unexplained[0].Index
		status.Error = unexplained[0].Detail
	} else {
		status.Valid = true
	}

	return status
}
