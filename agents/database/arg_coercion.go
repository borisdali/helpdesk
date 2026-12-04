package main

import (
	"strings"

	"google.golang.org/adk/agent"
	"google.golang.org/adk/tool"
)

// coerceListArgs turns a bare string into a one-element list (comma-separated
// names split) for list-typed arguments the model tends to pass as a string. The
// framework validates arguments against the tool schema before the tool runs, so
// exclude_applications: "ldgr_sync" would be rejected, and in scenario A attempt 3
// the model read that rejection as "no such parameter", retried without it and
// terminated the protected loader. Normalising the shape is safe here: the value
// still goes through applicationExcludeFilter's name check.
func coerceListArgs(args map[string]any) {
	v, ok := args["exclude_applications"]
	if !ok {
		return
	}
	s, isString := v.(string)
	if !isString {
		return
	}
	var list []any
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			list = append(list, n)
		}
	}
	args["exclude_applications"] = list
}

// coerceToolArgsCallback is a BeforeToolCallback that normalises argument shapes
// in place and lets the tool run (returns nil, nil).
func coerceToolArgsCallback(_ agent.ToolContext, t tool.Tool, args map[string]any) (map[string]any, error) {
	if t != nil && t.Name() == "terminate_idle_connections" {
		coerceListArgs(args)
	}
	return nil, nil
}
