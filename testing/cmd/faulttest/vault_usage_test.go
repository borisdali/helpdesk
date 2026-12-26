package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func haiku() *audit.RunUsage {
	return &audit.RunUsage{ModelVendor: "anthropic", ModelName: "claude-haiku-4-5", AgentBuild: "v0.37.0-abc1234",
		LLMCalls: 3, InputTokens: 1200, OutputTokens: 340, UsageReported: true}
}

func sonnet() *audit.RunUsage {
	return &audit.RunUsage{ModelVendor: "anthropic", ModelName: "claude-sonnet-5-5", AgentBuild: "v0.37.0-abc1234",
		LLMCalls: 1, InputTokens: 800, OutputTokens: 100, UsageReported: true}
}

func TestUsageText_SaysWhatRanTheHopAndNeverInventsWhatItDoesNotKnow(t *testing.T) {
	cases := []struct {
		name string
		u    *audit.RunUsage
		want []string
		not  []string
	}{
		{"full", haiku(), []string{"claude-haiku-4-5 (anthropic)", "agent v0.37.0-abc1234", "3 LLM calls", "1,540 tokens (1,200 in, 340 out)"}, nil},
		{"nothing on record", nil, []string{"not recorded"}, []string{"0 tokens", "0 LLM"}},
		{"tokens the model did not report are not zero",
			&audit.RunUsage{ModelName: "m", AgentBuild: "b", LLMCalls: 2},
			[]string{"tokens not reported by the model"}, []string{"0 tokens", "0 in"}},
		{"mixed", &audit.RunUsage{ModelName: "m", UsageReported: true, InputTokens: 1, MixedModels: true}, []string{"MIXED"}, nil},
		{"one call is singular", &audit.RunUsage{ModelName: "m", LLMCalls: 1, UsageReported: true}, []string{"1 LLM call "}, []string{"1 LLM calls"}},
		{"no model name", &audit.RunUsage{AgentBuild: "b"}, []string{"model not named"}, nil},
	}
	for _, c := range cases {
		got := usageText(c.u)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q lacks %q", c.name, got, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(got, w) {
				t.Errorf("%s: %q must not contain %q", c.name, got, w)
			}
		}
	}
}

func TestUsageTotals_CountsOnlyWhatWasReportedAndSaysSo(t *testing.T) {
	// Two reported hops: the total is theirs, across 2 hops, with the models that ran them.
	got := usageTotals([]*audit.RunUsage{haiku(), sonnet()})
	for _, w := range []string{"2,440 tokens (2,000 in, 440 out) across 2 hops", "claude-haiku-4-5 ×1", "claude-sonnet-5-5 ×1"} {
		if !strings.Contains(got, w) {
			t.Errorf("totals %q lacks %q", got, w)
		}
	}
	// A hop nothing was reported for is not a hop that used nothing: the total says it is of the others only.
	got = usageTotals([]*audit.RunUsage{haiku(), nil, sonnet()})
	if !strings.Contains(got, "of 2 of 3 hops: the others did not report") {
		t.Errorf("a missing hop was not declared: %q", got)
	}
	// A hop that reported no token counts is not counted as zero either.
	got = usageTotals([]*audit.RunUsage{haiku(), {ModelName: "m", LLMCalls: 1}})
	if !strings.Contains(got, "of 1 of 2 hops") || !strings.Contains(got, "1,540 tokens") {
		t.Errorf("an unreported hop was pooled: %q", got)
	}
	if got = usageTotals([]*audit.RunUsage{nil, nil}); !strings.Contains(got, "not recorded for any of the 2 hops") || strings.Contains(got, "0 tokens") {
		t.Errorf("no hop recorded: %q", got)
	}
	if got = usageTotals([]*audit.RunUsage{{ModelName: "m"}}); !strings.Contains(got, "tokens not reported by any hop") {
		t.Errorf("no tokens reported: %q", got)
	}
	m := haiku()
	m.MixedModels = true
	if got = usageTotals([]*audit.RunUsage{m}); !strings.Contains(got, "more than one model or build") {
		t.Errorf("a mixed hop was not flagged: %q", got)
	}
	if usageTotals(nil) != "" {
		t.Error("no hops, no totals")
	}
}

func TestThousands(t *testing.T) {
	for in, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1540: "1,540", 1234567: "1,234,567", -4321: "-4,321"} {
		if got := thousands(in); got != want {
			t.Errorf("thousands(%d) = %q, want %q", in, got, want)
		}
	}
}

// usageServer serves an incident whose triage and escalation hops reported usage and whose remediation hop did not.
func usageServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_u1",
			"started_at":  time.Now().UTC().Format(time.RFC3339),
			"triage":      map[string]any{"run_id": "plr_u1", "playbook": "pbs_triage", "usage": haiku()},
			"escalations": []map[string]any{{"run_id": "plr_u2", "playbook": "pbs_host_triage", "outcome": "transitioned", "usage": sonnet()}},
			"remediation": map[string]any{"run_id": "plr_u3", "playbook": "pbs_restore", "outcome": "resolved"},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestPrintIncidentJourney_ShowsWhatEachHopRanOnAndSaysWhenNothingWasRecorded(t *testing.T) {
	srv := usageServer(t)
	out := captureStdout(func() { printIncidentJourney(srv.URL, "", "plr_u1", false) })
	for _, want := range []string{
		"claude-haiku-4-5 (anthropic)", "1,540 tokens (1,200 in, 340 out)", // the triage hop
		"claude-sonnet-5-5",                    // the escalation hop
		"Ran on:    not recorded",              // the remediation hop, said and not left silent
		"of 2 of 3 hops", "the others did not", // the total says what it covers
	} {
		if !strings.Contains(out, want) {
			t.Errorf("deep-dive lacks %q:\n%s", want, out)
		}
	}
}

func TestPrintIncidentJourney_Summary_ShowsUsageOnTheHopsThatHaveItAndATotalLine(t *testing.T) {
	srv := usageServer(t)
	out := captureStdout(func() { printIncidentJourney(srv.URL, "", "plr_u1", true) })
	if !strings.Contains(out, "ran on claude-haiku-4-5 v0.37.0-abc1234, 1,540 tokens") {
		t.Errorf("summary lacks the triage hop's usage:\n%s", out)
	}
	if !strings.Contains(out, "Used: 2,440 tokens") || !strings.Contains(out, "of 2 of 3 hops") {
		t.Errorf("summary lacks the total:\n%s", out)
	}
	if strings.Count(out, "ran on ") != 2 {
		t.Errorf("only the two hops that reported get a line, got:\n%s", out)
	}
}

func TestPrintIncidentJourney_AnOldIncidentWithNoUsageSaysSoInsteadOfShowingZero(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{ //nolint:errcheck
			"incident_id": "plr_old", "started_at": time.Now().UTC().Format(time.RFC3339),
			"triage": map[string]any{"run_id": "plr_old", "playbook": "pbs_triage"},
		})
	}))
	defer srv.Close()
	for _, summary := range []bool{false, true} {
		out := captureStdout(func() { printIncidentJourney(srv.URL, "", "plr_old", summary) })
		if !strings.Contains(out, "not recorded") {
			t.Errorf("summary=%v: an incident with no usage must say so:\n%s", summary, out)
		}
		if strings.Contains(out, "0 tokens") {
			t.Errorf("summary=%v: no usage must never read as zero tokens:\n%s", summary, out)
		}
	}
}

func TestPostmortemTimeline_NamesTheModelAndBuildThatRanEachHop(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	n := restoreNarrative(at)
	n.Triage.Usage = haiku()
	n.Remediation.Usage = sonnet()
	out, _ := buildPostmortem(postmortemInput{N: n}, "")
	for _, want := range []string{
		"Triage: pbs_triage (run plr_b3), ran on claude-haiku-4-5 v0.37.0-abc1234, 1,540 tokens",
		"Remediation: pbs_restore (run plr_b3r), resolved, 2 step(s), ran on claude-sonnet-5-5 v0.37.0-abc1234, 900 tokens",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("postmortem timeline lacks %q:\n%s", want, out)
		}
	}
	// A hop nothing was reported for gets no claim at all in the timeline.
	n.Remediation.Usage = nil
	out, _ = buildPostmortem(postmortemInput{N: n}, "")
	if strings.Contains(out, "Remediation: pbs_restore (run plr_b3r), resolved, 2 step(s), ran on") {
		t.Errorf("a hop with no usage on record must not claim a model:\n%s", out)
	}
}
