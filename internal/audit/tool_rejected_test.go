package audit

import (
	"context"
	"strings"
	"testing"
)

func TestRecordToolCallRejected_NilAuditorIsNoop(t *testing.T) {
	ta := NewToolAuditor(nil, "db-agent", "sess", "trace")
	ta.RecordToolCallRejected(context.Background(), "terminate_idle_connections", nil, "boom")
}

// A rejected call of a DESTRUCTIVE tool must be recorded as a read that did nothing:
// the auditor raises a critical alert for a destructive tool_execution without an
// approval record, and an "error" outcome would flip a journey the model then
// recovers.
func TestRecordToolCallRejected_RecordsArgsAndErrorWithoutDestructiveClass(t *testing.T) {
	store := newToolAuditTestStore(t)
	ta := NewToolAuditor(store, "db-agent", "sess-rej", "trace-rej")

	ta.RecordToolCallRejected(context.Background(), "terminate_idle_connections",
		map[string]any{"idle_minutes": 0, "exclude_applications": "ldgr_sync"},
		`validating /properties/exclude_applications: type: ldgr_sync has type "string", want "array"`)

	events, err := store.Query(context.Background(), QueryOptions{EventType: EventTypeToolExecution})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("expected 1 event, got %d", len(events))
	}
	e := events[0]
	if ClassifyTool("terminate_idle_connections") != ActionDestructive {
		t.Fatal("test premise: terminate_idle_connections must classify as destructive")
	}
	if e.ActionClass != ActionRead {
		t.Errorf("ActionClass = %q, want read (the call did nothing)", e.ActionClass)
	}
	if e.Outcome == nil || e.Outcome.Status != "rejected" {
		t.Errorf("Outcome = %+v, want status rejected", e.Outcome)
	}
	if e.Tool == nil || e.Tool.Name != "terminate_idle_connections" {
		t.Fatalf("Tool = %+v", e.Tool)
	}
	if got := e.Tool.Parameters["exclude_applications"]; got != "ldgr_sync" {
		t.Errorf("exclude_applications = %v, want the argument as the model sent it", got)
	}
	if !strings.Contains(e.Tool.Error, `has type "string", want "array"`) {
		t.Errorf("Error = %q, want the framework's error text", e.Tool.Error)
	}
}
