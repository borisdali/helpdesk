package main

import (
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func TestPostmortemTail_ShowsHowTheFollowUpWasClosedOrHowToClose(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	breaches := recoveryBreaches(n.RecoveryDecisions)

	open := postmortemTail(postmortemInput{N: n}, breaches)
	if !strings.Contains(open, "To close it without a lesson, as a decision with a name and a reason") || !strings.Contains(open, "vault postmortem close plr_b3 --kind policy|accepted") ||
		strings.Contains(open, "Closed:") {
		t.Errorf("open:\n%s", open)
	}

	closed := postmortemTail(postmortemInput{N: n, Closure: &audit.ClosureRecord{
		PostmortemClosure: audit.PostmortemClosure{RunID: "plr_b3", Kind: audit.ClosurePolicy, Reason: "moved the rto to 90m", ClosedBy: "alice@example.com", Ref: "CHG-7", Owner: "bob@example.com"},
		At:                time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC),
	}}, breaches)
	for _, want := range []string{"Closed: policy by alice@example.com on 2026-12-14 12:00: moved the rto to 90m", "ref: CHG-7", "owner: bob@example.com"} {
		if !strings.Contains(closed, want) {
			t.Errorf("closed lacks %q:\n%s", want, closed)
		}
	}
	if strings.Contains(closed, "To close it without a lesson") {
		t.Errorf("a closed follow-up is not offered a way to close:\n%s", closed)
	}

	// An incident with no breach has nothing to close.
	n.RecoveryDecisions = nil
	if none := postmortemTail(postmortemInput{N: n}, nil); strings.Contains(none, "To close it without a lesson") {
		t.Errorf("nothing breached, so nothing to close:\n%s", none)
	}
}
