package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// ErrCheckpointInvalid is returned when a checkpoint is asked for without a named person or a
// reason. A handler answers it with a 400.
var ErrCheckpointInvalid = errors.New("chain checkpoint: invalid request")

const maxCheckpointReasonLen = 1000

// AcknowledgeForks writes one chain_checkpoint event that accepts every fork in the chain that
// has not been acknowledged yet, in the name of a person and with their reason. It returns the
// forks it acknowledged, and none (writing nothing) when there is nothing to acknowledge, so
// asking twice is harmless.
//
// It changes nothing already recorded. The checkpoint is appended to the chain like any other
// event, so it cannot be backdated or edited without breaking the chain after it. It can only
// acknowledge a fork, which leaves both branches intact. A missing link or a hash that does not
// match is not a fork, is not touched, and keeps the chain reported as broken.
func (s *Store) AcknowledgeForks(ctx context.Context, by, reason string) ([]AcknowledgedFork, error) {
	by, reason = strings.TrimSpace(by), strings.TrimSpace(reason)
	switch {
	case by == "":
		return nil, fmt.Errorf("%w: a checkpoint is made by a named person", ErrCheckpointInvalid)
	case reason == "":
		return nil, fmt.Errorf("%w: say why the fork is accepted (what happened, what was done)", ErrCheckpointInvalid)
	case len(reason) > maxCheckpointReasonLen:
		return nil, fmt.Errorf("%w: the reason is %d characters, the limit is %d", ErrCheckpointInvalid, len(reason), maxCheckpointReasonLen)
	}

	events, err := s.allEventsInOrder(ctx)
	if err != nil {
		return nil, err
	}
	forks := AnalyzeChain(events).UnexplainedForks()
	if len(forks) == 0 {
		return nil, nil
	}
	cp := &ChainCheckpoint{Reason: reason, AcknowledgedBy: by}
	for _, f := range forks {
		cp.Forks = append(cp.Forks, AcknowledgedFork{EventID: f.EventID, PrevHash: f.PrevHash, SiblingID: f.SiblingID})
	}
	ev := &Event{
		EventID:         "ckp_" + uuid.New().String()[:8],
		Timestamp:       time.Now().UTC(),
		EventType:       EventTypeChainCheckpoint,
		Session:         Session{ID: "chain-checkpoint", UserID: by},
		ChainCheckpoint: cp,
	}
	if err := s.Record(ctx, ev); err != nil {
		return nil, fmt.Errorf("record the checkpoint: %w", err)
	}
	return cp.Forks, nil
}
