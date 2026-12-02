package main

import (
	"strings"
	"testing"
)

// infraWithEnvironments is an infrastructure.json with a prod database, a staging one
// and one without an environment, plus two entries that share a host.
func infraWithEnvironments(t *testing.T) string {
	t.Helper()
	return writeInfraConfig(t, map[string]any{
		"environments": map[string]any{"prod": map[string]any{}, "staging": map[string]any{}, "Production": map[string]any{}},
		"db_servers": map[string]any{
			"orders":  map[string]any{"connection_string": "host=orders.prod port=5432 dbname=orders", "environment": "prod", "tags": []string{"test"}},
			"stage":   map[string]any{"connection_string": "host=stage.local port=5432 dbname=app", "environment": "staging", "tags": []string{"test"}},
			"scratch": map[string]any{"connection_string": "host=scratch.local port=5432 dbname=app", "tags": []string{"test"}},
			"shared-a": map[string]any{"connection_string": "host=shared.local port=5432 dbname=a",
				"environment": "staging", "tags": []string{"test"}},
			"shared-b": map[string]any{"connection_string": "host=shared.local port=5433 dbname=b",
				"environment": "Production", "tags": []string{"test"}},
		},
	})
}

func TestCheckTargetEnvironment(t *testing.T) {
	path := infraWithEnvironments(t)
	cases := []struct {
		name      string
		conn      string
		allowProd bool
		wantErr   string // substring, "" for none
	}{
		{"a prod database by its key is refused", "orders", false, `orders (environment "prod")`},
		{"a prod database by its connection string is refused", "host=orders.prod port=5432 dbname=orders user=x", false, "production environment"},
		{"the override lets it through", "orders", true, ""},
		{"staging passes", "stage", false, ""},
		{"a database with no environment passes", "scratch", false, ""},
		{"the name is matched without regard to case", "shared-b", false, "Production"},
		{"a host shared with a prod entry is refused", "host=shared.local port=5999 dbname=zzz", false, "shared-b"},
		{"an unknown host is not this check's to refuse (the tag check does)", "host=elsewhere port=5432", false, ""},
	}
	for _, tc := range cases {
		err := checkTargetEnvironment(path, tc.conn, tc.allowProd)
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: error = %v, want it to contain %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestCheckTargetEnvironment_SkippedWithoutConfig(t *testing.T) {
	if err := checkTargetEnvironment("", "orders", false); err != nil {
		t.Errorf("no infra config path skips the check, got %v", err)
	}
	if err := checkTargetEnvironment(infraWithEnvironments(t), "", false); err != nil {
		t.Errorf("no connection string skips the check, got %v", err)
	}
	if err := checkTargetEnvironment("/no/such/infrastructure.json", "orders", false); err == nil {
		t.Error("an unreadable infra config is an error, not a pass")
	}
}

func TestIsProdEnvironment(t *testing.T) {
	for name, want := range map[string]bool{"prod": true, "PROD": true, " production ": true, "prd": true, "staging": false, "dev": false, "": false, "preprod": false} {
		if got := isProdEnvironment(name); got != want {
			t.Errorf("isProdEnvironment(%q) = %v, want %v", name, got, want)
		}
	}
}
