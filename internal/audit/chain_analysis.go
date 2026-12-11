package audit

// Verification of the audit chain, and the checkpoint that explains a fork.
//
// Each event names the hash of the event before it. Verification used to stop at the first event
// whose link did not hold and call it a "broken chain link", which is what tampering looks like
// too. They are different things and an auditor must be able to tell them apart:
//
//   - a FORK: an event names an earlier event as its predecessor while another event, written
//     in between, names the same one. Both branches are present and every hash is valid; two
//     writers appended from the same tip. Nothing was changed or removed. It is a deployment
//     event (two auditd instances that did not coordinate), not an attack.
//   - a BROKEN LINK: an event names a predecessor that is not in the chain: an event was
//     removed, or the one before it was altered.
//   - an INVALID HASH: an event's own content no longer matches its hash.
//
// Verification keeps going after a problem, so a report says "1 fork, the rest intact" and not
// "broken at 6844".
//
// A fork cannot be repaired without rewriting history, which would defeat a tamper-evident log.
// It can be acknowledged: an administrator writes a chain_checkpoint event, itself part of the
// chain, naming the fork, who accepted it and why. Verification then reports it as explained.
// A checkpoint covers forks and nothing else: it cannot excuse a broken link or an invalid hash.

import (
	"fmt"
	"time"
)

// EventTypeChainCheckpoint is written when an administrator acknowledges forks in the chain.
const EventTypeChainCheckpoint EventType = "chain_checkpoint"

// Kinds of problem found in a chain.
const (
	// ChainFork: two events name the same predecessor and both are present.
	ChainFork = "fork"
	// ChainBrokenLink: an event names a predecessor that is not in the chain.
	ChainBrokenLink = "broken_link"
	// ChainInvalidHash: an event's content does not match its own hash.
	ChainInvalidHash = "invalid_hash"
	// ChainBadStart: the first event does not start from genesis.
	ChainBadStart = "bad_start"
)

// Overall states of a chain.
const (
	// ChainValid: every link and every hash holds, with no fork.
	ChainValid = "valid"
	// ChainValidExplainedForks: every fork found has been acknowledged by an administrator.
	ChainValidExplainedForks = "valid_with_explained_forks"
	// ChainForked: there is a fork nobody has acknowledged, and nothing worse.
	ChainForked = "fork"
	// ChainBroken: a link is missing or a hash does not match. Not explainable.
	ChainBroken = "broken"
)

// AcknowledgedFork names one fork a checkpoint accepts.
type AcknowledgedFork struct {
	// EventID is the event that continues the chain after the fork: the one that names the
	// older predecessor.
	EventID string `json:"event_id"`
	// PrevHash is the hash both branches name as their predecessor.
	PrevHash string `json:"prev_hash"`
	// SiblingID is the event on the other branch.
	SiblingID string `json:"sibling_id,omitempty"`
}

// ChainCheckpoint is the payload of a chain_checkpoint event.
type ChainCheckpoint struct {
	Forks []AcknowledgedFork `json:"forks"`
	// Reason is what the administrator said about the fork (why it happened, what was done).
	Reason string `json:"reason"`
	// AcknowledgedBy is the named person who accepted it. There are no anonymous checkpoints.
	AcknowledgedBy string `json:"acknowledged_by"`
}

// ChainProblem is one thing wrong with a chain.
type ChainProblem struct {
	Kind    string `json:"kind"`
	Index   int    `json:"index"`
	EventID string `json:"event_id"`
	Detail  string `json:"detail"`
	// SiblingID and PrevHash are set for a fork: the other event naming the same predecessor,
	// and the predecessor's hash.
	SiblingID string `json:"sibling_id,omitempty"`
	PrevHash  string `json:"prev_hash,omitempty"`
	// Explained is true for a fork an administrator has acknowledged, with who, why and when.
	Explained      bool      `json:"explained,omitempty"`
	AcknowledgedBy string    `json:"acknowledged_by,omitempty"`
	Reason         string    `json:"reason,omitempty"`
	AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
}

// ChainAnalysis is what verifying a chain found.
type ChainAnalysis struct {
	Problems []ChainProblem
}

// hashForLink is the hash an event's successor must name: its stored hash, or for a legacy event
// without one, the hash it would have.
func hashForLink(e *Event) string {
	if e.EventHash != "" {
		return e.EventHash
	}
	return ComputeEventHash(e)
}

// AnalyzeChain checks every link and every hash of a chain, in the order the events were
// inserted, and does not stop at the first problem. A fork acknowledged by a later checkpoint
// event is marked explained.
func AnalyzeChain(events []Event) ChainAnalysis {
	var a ChainAnalysis
	if len(events) == 0 {
		return a
	}

	// Where each hash is, and the first event that names each hash as its predecessor.
	indexOf := make(map[string]int, len(events))
	firstNaming := make(map[string]int, len(events))
	for i := range events {
		h := hashForLink(&events[i])
		if _, dup := indexOf[h]; !dup {
			indexOf[h] = i
		}
		if p := events[i].PrevHash; p != "" {
			if _, seen := firstNaming[p]; !seen {
				firstNaming[p] = i
			}
		}
	}

	for i := range events {
		e := &events[i]
		if e.EventHash != "" && !VerifyEventHash(e) {
			a.Problems = append(a.Problems, ChainProblem{
				Kind: ChainInvalidHash, Index: i, EventID: e.EventID,
				Detail: fmt.Sprintf("event %s has invalid hash: its content does not match it", e.EventID),
			})
		}
		if i == 0 {
			if e.PrevHash != "" && e.PrevHash != GenesisHash {
				a.Problems = append(a.Problems, ChainProblem{
					Kind: ChainBadStart, Index: i, EventID: e.EventID,
					Detail: fmt.Sprintf("first event %s has invalid prev_hash (expected genesis or empty)", e.EventID),
				})
			}
			continue
		}
		expected := hashForLink(&events[i-1])
		if e.PrevHash == "" || e.PrevHash == expected {
			continue
		}
		// The link does not hold. If the hash it names belongs to an earlier event, and another
		// event between the two names the same one, the chain forked there.
		if j, found := indexOf[e.PrevHash]; found && j < i-1 {
			if sib := firstNaming[e.PrevHash]; sib < i {
				a.Problems = append(a.Problems, ChainProblem{
					Kind: ChainFork, Index: i, EventID: e.EventID,
					SiblingID: events[sib].EventID, PrevHash: e.PrevHash,
					Detail: fmt.Sprintf("event %s and event %s both name %s as their predecessor: two writers appended from the same tip; both branches are present and every hash is valid",
						e.EventID, events[sib].EventID, short(e.PrevHash)),
				})
				continue
			}
		}
		a.Problems = append(a.Problems, ChainProblem{
			Kind: ChainBrokenLink, Index: i, EventID: e.EventID,
			Detail: fmt.Sprintf("event %s has broken chain link: prev_hash=%s, expected=%s",
				e.EventID, short(e.PrevHash), short(expected)),
		})
	}

	a.explainForks(events)
	return a
}

// short is the first 16 characters of a hash, for messages.
func short(h string) string {
	if len(h) > 16 {
		return h[:16] + "..."
	}
	return h
}

// explainForks marks each fork that a later checkpoint event acknowledges. A checkpoint is only
// believed for the fork it names (the event and the predecessor hash) and only when it comes
// after that fork in the chain, so it cannot be backdated over something that happened later.
func (a *ChainAnalysis) explainForks(events []Event) {
	type ack struct {
		at     int
		by     string
		reason string
		when   time.Time
	}
	acked := map[string]ack{}
	for i := range events {
		cp := events[i].ChainCheckpoint
		if cp == nil || events[i].EventType != EventTypeChainCheckpoint {
			continue
		}
		for _, f := range cp.Forks {
			key := f.EventID + "|" + f.PrevHash
			if _, seen := acked[key]; !seen {
				acked[key] = ack{at: i, by: cp.AcknowledgedBy, reason: cp.Reason, when: events[i].Timestamp}
			}
		}
	}
	for k := range a.Problems {
		p := &a.Problems[k]
		if p.Kind != ChainFork {
			continue
		}
		if ak, ok := acked[p.EventID+"|"+p.PrevHash]; ok && ak.at > p.Index {
			p.Explained, p.AcknowledgedBy, p.Reason, p.AcknowledgedAt = true, ak.by, ak.reason, ak.when
		}
	}
}

// Unexplained are the problems nobody has accounted for.
func (a ChainAnalysis) Unexplained() []ChainProblem {
	var out []ChainProblem
	for _, p := range a.Problems {
		if !(p.Kind == ChainFork && p.Explained) {
			out = append(out, p)
		}
	}
	return out
}

// State is the one-word state of the chain.
func (a ChainAnalysis) State() string {
	if len(a.Problems) == 0 {
		return ChainValid
	}
	forks, explained := 0, 0
	for _, p := range a.Problems {
		switch {
		case p.Kind != ChainFork:
			return ChainBroken
		case p.Explained:
			explained++
		default:
			forks++
		}
	}
	if forks > 0 {
		return ChainForked
	}
	return ChainValidExplainedForks
}

// UnexplainedForks are the forks a checkpoint could acknowledge.
func (a ChainAnalysis) UnexplainedForks() []ChainProblem {
	var out []ChainProblem
	for _, p := range a.Problems {
		if p.Kind == ChainFork && !p.Explained {
			out = append(out, p)
		}
	}
	return out
}
