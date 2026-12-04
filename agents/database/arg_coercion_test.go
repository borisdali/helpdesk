package main

import (
	"reflect"
	"testing"
)

func TestCoerceListArgs_BareStringBecomesList(t *testing.T) {
	args := map[string]any{"idle_minutes": 0, "exclude_applications": "ldgr_sync"}
	coerceListArgs(args)
	if want := []any{"ldgr_sync"}; !reflect.DeepEqual(args["exclude_applications"], want) {
		t.Errorf("exclude_applications = %#v, want %#v", args["exclude_applications"], want)
	}
}

func TestCoerceListArgs_CommaSeparatedStringIsSplit(t *testing.T) {
	args := map[string]any{"exclude_applications": " ldgr_sync, cdc_slot ,"}
	coerceListArgs(args)
	if want := []any{"ldgr_sync", "cdc_slot"}; !reflect.DeepEqual(args["exclude_applications"], want) {
		t.Errorf("exclude_applications = %#v, want %#v", args["exclude_applications"], want)
	}
}

func TestCoerceListArgs_ArrayAndAbsentAreUntouched(t *testing.T) {
	arr := []any{"ldgr_sync"}
	args := map[string]any{"exclude_applications": arr}
	coerceListArgs(args)
	if !reflect.DeepEqual(args["exclude_applications"], arr) {
		t.Errorf("array was changed: %#v", args["exclude_applications"])
	}
	none := map[string]any{"idle_minutes": 5}
	coerceListArgs(none)
	if _, ok := none["exclude_applications"]; ok {
		t.Errorf("absent key was added: %#v", none)
	}
}

// Only terminate_idle_connections is normalised; another tool's arguments are never touched.
func TestCoerceToolArgsCallback_OnlyForTerminateIdleConnections(t *testing.T) {
	args := map[string]any{"exclude_applications": "x"}
	if res, err := coerceToolArgsCallback(nil, nil, args); res != nil || err != nil {
		t.Fatalf("got (%v, %v), want (nil, nil)", res, err)
	}
	if _, ok := args["exclude_applications"].(string); !ok {
		t.Errorf("nil tool: args changed to %#v", args["exclude_applications"])
	}
}
