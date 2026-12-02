package playbooks_test

import (
	"context"
	"testing"

	"helpdesk/internal/audit"
	"helpdesk/playbooks"
)

// A rollback to the shipped version is not undone by the next start. The seeder skips a
// (series, version) that already exists and active, and re-activates an inactive system
// version only when nothing in its series is active; neither can fire after a rollback.
// docs/VAULT.md says so, so it is pinned here.
func TestSeedSystemPlaybooks_DoesNotUndoARollback(t *testing.T) {
	ps := newTestStore(t)
	ctx := context.Background()
	if err := playbooks.SeedSystemPlaybooks(ctx, ps); err != nil {
		t.Fatal(err)
	}

	const series = "pbs_connection_remediate"
	system, err := ps.List(ctx, audit.PlaybookListQuery{SeriesID: series, ActiveOnly: true, IncludeSystem: true})
	if err != nil || len(system) != 1 {
		t.Fatalf("the shipped version of %s: %v %d", series, err, len(system))
	}
	shipped := system[0]

	// A person promotes a generated draft over it, then puts the shipped version back.
	draft := &audit.Playbook{Name: "generated", SeriesID: series, Version: "9.9", Source: "generated",
		ExecutionMode: "agent", ProblemClass: "availability"}
	if err := ps.Create(ctx, draft); err != nil {
		t.Fatal(err)
	}
	if err := ps.Activate(ctx, draft.PlaybookID); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.Rollback(ctx, shipped.PlaybookID); err != nil {
		t.Fatalf("Rollback: %v", err)
	}

	// The next start seeds again.
	if err := playbooks.SeedSystemPlaybooks(ctx, ps); err != nil {
		t.Fatalf("seed after the rollback: %v", err)
	}
	active, err := ps.List(ctx, audit.PlaybookListQuery{SeriesID: series, ActiveOnly: true, IncludeSystem: true})
	if err != nil || len(active) != 1 || active[0].PlaybookID != shipped.PlaybookID {
		t.Fatalf("after the rollback and a reseed the active version must still be the shipped one: %v %+v", err, active)
	}
	// And the draft that was rolled away from is still there, inactive, to be activated again.
	got, err := ps.Get(ctx, draft.PlaybookID)
	if err != nil || got.IsActive {
		t.Errorf("the rolled-away version must remain, inactive: %v %+v", err, got)
	}
}
