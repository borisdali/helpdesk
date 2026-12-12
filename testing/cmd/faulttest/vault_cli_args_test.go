package main

import (
	"strings"
	"testing"
)

// The arguments of the commands that sit on loadConfig's shared flags. They are parsed by a
// function that returns an error, so these tests can run the code that panicked at start-up.

func noGatewayEnv(t *testing.T) {
	t.Helper()
	t.Setenv("FAULTTEST_GATEWAY_URL", "")
	t.Setenv("HELPDESK_GATEWAY_URL", "")
}

func TestParsePostmortemArgs_TheInvocationThatPanicked(t *testing.T) {
	noGatewayEnv(t)
	c, err := parsePostmortemArgs([]string{"plr_0fed3955", "--gateway", "http://localhost:8080", "--api-key", "k", "--save", "/tmp/pm.md"})
	if err != nil {
		t.Fatal(err)
	}
	if c.runID != "plr_0fed3955" || c.save != "/tmp/pm.md" || c.cfg.GatewayURL != "http://localhost:8080" || c.fileNotes || c.hypothesize {
		t.Errorf("parsed = %+v", c)
	}
}

func TestParsePostmortemArgs_EveryFlagIncludingTheSharedJudgeOnes(t *testing.T) {
	noGatewayEnv(t)
	c, err := parsePostmortemArgs([]string{"--gateway", "http://g", "--file-notes", "--operator", "alice@example.com", "--hypothesize",
		"--judge-model", "claude-x", "--judge-vendor", "anthropic", "--judge-api-key", "sk-1", "plr_abc"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.fileNotes || !c.hypothesize || c.cfg.OperatorID != "alice@example.com" || c.runID != "plr_abc" {
		t.Errorf("parsed = %+v", c)
	}
	if c.cfg.JudgeModel != "claude-x" || c.cfg.JudgeVendor != "anthropic" || c.cfg.JudgeAPIKey != "sk-1" {
		t.Errorf("the model for --hypothesize is chosen with the shared judge flags, got model %q vendor %q key %q", c.cfg.JudgeModel, c.cfg.JudgeVendor, c.cfg.JudgeAPIKey)
	}
}

func TestParsePostmortemArgs_Refusals(t *testing.T) {
	noGatewayEnv(t)
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no gateway", []string{"plr_abc"}, "--gateway URL is required"},
		{"no run", []string{"--gateway", "http://g"}, "Usage: faulttest vault postmortem"},
		{"not a run id", []string{"--gateway", "http://g", "inc_abc"}, "Usage: faulttest vault postmortem"},
		{"two runs", []string{"--gateway", "http://g", "plr_a", "plr_b"}, "Usage: faulttest vault postmortem"},
	} {
		if _, err := parsePostmortemArgs(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", c.name, err, c.want)
		}
	}
}

func TestParseLearningArgs_EveryForm(t *testing.T) {
	noGatewayEnv(t)
	c, err := parseLearningArgs([]string{"--gateway", "http://g"})
	if err != nil || c.database != "" || c.series != "" || c.origin != "real" || c.limit != learningMaxLimit || c.hypothesize {
		t.Fatalf("no target: %+v, %v", c, err)
	}
	c, err = parseLearningArgs([]string{"prod-orders", "--gateway", "http://g", "--origin", "all", "--limit", "50"})
	if err != nil || c.database != "prod-orders" || c.origin != "all" || c.limit != 50 {
		t.Fatalf("a database: %+v, %v", c, err)
	}
	c, err = parseLearningArgs([]string{"--gateway", "http://g", "--series", "pbs_x", "--hypothesize", "--judge-model", "m"})
	if err != nil || c.series != "pbs_x" || !c.hypothesize || c.cfg.JudgeModel != "m" {
		t.Fatalf("a series with a hypothesis: %+v, %v", c, err)
	}
}

func TestParseLearningArgs_Refusals(t *testing.T) {
	noGatewayEnv(t)
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"no gateway", nil, "--gateway URL is required"},
		{"a database and a series", []string{"--gateway", "http://g", "prod", "--series", "pbs_x"}, "Usage: faulttest vault learning"},
		{"two databases", []string{"--gateway", "http://g", "a", "b"}, "Usage: faulttest vault learning"},
		{"an unknown origin", []string{"--gateway", "http://g", "--origin", "lab"}, "--origin must be real, faulttest or all"},
		{"a limit of zero", []string{"--gateway", "http://g", "--limit", "0"}, "--limit must be from 1 to"},
		{"a limit too large", []string{"--gateway", "http://g", "--limit", "9999"}, "--limit must be from 1 to"},
	} {
		if _, err := parseLearningArgs(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to contain %q", c.name, err, c.want)
		}
	}
}

// With no model configured at all, --hypothesize says so and names what to set, instead of
// "unknown model vendor: " with the vendor blank (what it said on the first real run).
func TestHypothesisOpts_SaysWhenNoModelIsSet(t *testing.T) {
	t.Setenv("HELPDESK_MODEL_VENDOR", "")
	t.Setenv("HELPDESK_MODEL_NAME", "")
	t.Setenv("HELPDESK_API_KEY", "")
	noGatewayEnv(t)
	c, err := parsePostmortemArgs([]string{"plr_a", "--gateway", "http://g", "--hypothesize"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = hypothesisOpts(c.cfg)
	if err == nil || !strings.Contains(err.Error(), "needs a model and none is set") || !strings.Contains(err.Error(), "--judge-vendor") ||
		strings.Contains(err.Error(), "unknown model vendor") {
		t.Errorf("err = %v", err)
	}
	// The environment is enough, so a vendor from it is not called missing.
	t.Setenv("HELPDESK_MODEL_VENDOR", "no-such-vendor")
	if _, err := hypothesisOpts(c.cfg); err == nil || strings.Contains(err.Error(), "needs a model and none is set") {
		t.Errorf("a vendor from the environment was called missing: %v", err)
	}
}

// A vendor the model package does not know is its own error.
func TestHypothesisOpts_SaysWhatToSetWhenTheVendorIsUnknown(t *testing.T) {
	t.Setenv("HELPDESK_MODEL_VENDOR", "")
	t.Setenv("HELPDESK_MODEL_NAME", "")
	t.Setenv("HELPDESK_API_KEY", "")
	noGatewayEnv(t)
	c, err := parsePostmortemArgs([]string{"plr_a", "--gateway", "http://g", "--hypothesize", "--judge-vendor", "no-such-vendor"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = hypothesisOpts(c.cfg)
	if err == nil || !strings.Contains(err.Error(), "could not start the model for --hypothesize") ||
		!strings.Contains(err.Error(), "HELPDESK_MODEL_VENDOR") {
		t.Errorf("err = %v", err)
	}
}
