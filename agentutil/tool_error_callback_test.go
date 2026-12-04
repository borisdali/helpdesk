package agentutil

import (
	"errors"
	"strings"
	"testing"

	"google.golang.org/adk/tool"
	"google.golang.org/adk/tool/functiontool"
)

type errCallbackArgs struct {
	ConnectionString    string   `json:"connection_string,omitempty" jsonschema:"connection string"`
	IdleMinutes         int      `json:"idle_minutes" jsonschema:"minutes"`
	ExcludeApplications []string `json:"exclude_applications,omitempty" jsonschema:"applications to spare"`
}

type errCallbackResult struct {
	Output string `json:"output"`
}

func newErrCallbackTool(t *testing.T) tool.Tool {
	t.Helper()
	ft, err := functiontool.New(functiontool.Config{Name: "terminate_idle_connections", Description: "d"},
		func(_ tool.Context, _ errCallbackArgs) (errCallbackResult, error) { return errCallbackResult{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	return ft
}

func TestRedactToolArgs(t *testing.T) {
	long := strings.Repeat("x", 800)
	got := redactToolArgs(map[string]any{
		"connection_string": "host=db password=hunter2",
		"idle_minutes":      0,
		"note":              long,
		"db_password":       "p",
	})
	if got["connection_string"] != "[redacted]" || got["db_password"] != "[redacted]" {
		t.Errorf("sensitive values not redacted: %v", got)
	}
	if got["idle_minutes"] != 0 {
		t.Errorf("idle_minutes = %v", got["idle_minutes"])
	}
	if s := got["note"].(string); len(s) > 510 {
		t.Errorf("long value not shortened: %d chars", len(s))
	}
}

func TestToolParameterHint_NamesParametersAndArrayItemType(t *testing.T) {
	hint := toolParameterHint(newErrCallbackTool(t))
	for _, want := range []string{"exclude_applications (array of string)", "idle_minutes (integer)", "connection_string (string)", "do not conclude a parameter does not exist"} {
		if !strings.Contains(hint, want) {
			t.Errorf("hint %q missing %q", hint, want)
		}
	}
}

func TestNewToolErrorCallback_NoErrorLeavesResultAlone(t *testing.T) {
	cb := NewToolErrorCallback(nil)
	res, err := cb(nil, newErrCallbackTool(t), map[string]any{"idle_minutes": 5}, map[string]any{"ok": true}, nil)
	if res != nil || err != nil {
		t.Errorf("got (%v, %v), want (nil, nil)", res, err)
	}
}

// The model must see the valid parameters next to the framework's own message, so a
// rejected argument is not read as "that parameter does not exist".
func TestNewToolErrorCallback_AppendsHintToTheErrorTheModelReads(t *testing.T) {
	cb := NewToolErrorCallback(nil)
	res, err := cb(nil, newErrCallbackTool(t),
		map[string]any{"idle_minutes": 0, "exclude_applications": "ldgr_sync"}, nil,
		errors.New(`type: ldgr_sync has type "string", want "array"`))
	if err != nil {
		t.Fatalf("err = %v, want nil (the model reads the result)", err)
	}
	msg, _ := res["error"].(string)
	if !strings.Contains(msg, `want "array"`) || !strings.Contains(msg, "exclude_applications (array of string)") {
		t.Errorf("error = %q, want the original text plus the parameter list", msg)
	}
}
