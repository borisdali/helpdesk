package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

func actCfg(gatewayURL string) *HarnessConfig {
	return &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: gatewayURL}}
}

func activationEvent(a audit.PlaybookActivation) audit.Event {
	return audit.Event{EventType: audit.EventTypePlaybookActivated, Timestamp: a.ActivatedAt, PlaybookActivation: &a}
}

// activationsGateway answers the events route with the given events and remembers the query it was asked.
func activationsGateway(t *testing.T, events []audit.Event) (*httptest.Server, *string) {
	t.Helper()
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/governance/events" {
			http.NotFound(w, r)
			return
		}
		query = r.URL.RawQuery
		json.NewEncoder(w).Encode(events) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv, &query
}

func TestParseActivationsArgs(t *testing.T) {
	c, err := parseActivationsArgs([]string{"--gateway", "http://g", "--series", "pbs_x", "--forced", "--since", "2026-12-01", "--limit", "50", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	if c.series != "pbs_x" || !c.forced || !c.asJSON || c.limit != 50 || c.since.Format("2006-01-02") != "2026-12-01" {
		t.Errorf("parsed = %+v", c)
	}
	for name, args := range map[string][]string{
		"no gateway":   {},
		"a bad since":  {"--gateway", "http://g", "--since", "last tuesday"},
		"a zero limit": {"--gateway", "http://g", "--limit", "0"},
		"too big":      {"--gateway", "http://g", "--limit", "5000"},
		"a stray word": {"--gateway", "http://g", "pbs_x"},
	} {
		if _, err := parseActivationsArgs(args); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestFetchActivations_AsksForTheSeriesAndSinceAndKeepsOnlyWaiversWhenAsked(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 21, 46, 0, 0, time.UTC)
	events := []audit.Event{
		activationEvent(audit.PlaybookActivation{Kind: audit.ActivationPromote, SeriesID: "pbs_x", PlaybookID: "pb_a", Version: "1.1", By: "alice@example.com", JudgeVerdict: "APPROVE", ActivatedAt: t0}),
		activationEvent(audit.PlaybookActivation{Kind: audit.ActivationPromote, SeriesID: "pbs_x", PlaybookID: "pb_b", Version: "1.2", By: "alice@example.com", JudgeVerdict: "NEEDS_REVIEW", Forced: true, Reason: "P1 plumbing test", ActivatedAt: t0.Add(time.Hour)}),
		{EventType: audit.EventTypePlaybookActivated}, // an event with no payload is skipped, not a crash
	}
	srv, query := activationsGateway(t, events)

	all, err := fetchActivations(&activationsCLI{cfg: actCfg(srv.URL), series: "pbs_x", limit: 200, since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"event_type=playbook_activated", "trace_id=playbook%3Apbs_x", "limit=200", "since=2026-12-01T00%3A00%3A00Z"} {
		if !strings.Contains(*query, want) {
			t.Errorf("query %q lacks %q", *query, want)
		}
	}
	if len(all) != 2 || all[0].PlaybookID != "pb_b" {
		t.Errorf("activations = %+v, want the two with a payload, newest first", all)
	}
	waived, err := fetchActivations(&activationsCLI{cfg: actCfg(srv.URL), forced: true, limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(waived) != 1 || !waived[0].Forced || waived[0].PlaybookID != "pb_b" {
		t.Errorf("--forced = %+v, want only the waiver", waived)
	}
}

func TestFormatActivations_ShowsWhoWhatTheJudgeSaidAndWhichWereWaivers(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 21, 46, 0, 0, time.UTC)
	acts := []audit.PlaybookActivation{
		{Kind: audit.ActivationPromote, SeriesID: "pbs_x", PlaybookID: "pb_b", Version: "1.2", By: "alice@example.com", JudgeVerdict: "NEEDS_REVIEW", Forced: true, Reason: "P1 plumbing test", ActivatedAt: t0},
		{Kind: audit.ActivationPromote, SeriesID: "pbs_x", PlaybookID: "pb_a", Version: "1.1", By: "bob", Unverified: true, JudgeVerdict: "APPROVE", Reason: "an ordinary one", ActivatedAt: t0.Add(-time.Hour)},
		{Kind: audit.ActivationRollback, SeriesID: "pbs_x", PlaybookID: "pb_0", By: "oncall@example.com", ActivatedAt: t0.Add(-2 * time.Hour)},
	}
	var b bytes.Buffer
	if err := formatActivations(&b, acts, &activationsCLI{limit: 200}); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"2026-12-16 21:46", "1.2 (pb_b)", "alice@example.com", "NEEDS_REVIEW  WAIVED", "reason given: P1 plumbing test",
		"bob (unverified)", "APPROVE", "rollback", "pb_0", "none", // a version with no label shows its id; no verdict shows "none"
		"3 activation(s) read, 1 waived",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "an ordinary one") {
		t.Errorf("the reason of an ordinary activation is not printed in the table (it is in --json):\n%s", out)
	}
}

func TestFormatActivations_EmptyJSONAndTheLimitNote(t *testing.T) {
	var b bytes.Buffer
	if err := formatActivations(&b, nil, &activationsCLI{series: "pbs_x", forced: true}); err != nil || b.String() != "No waiver on record for pbs_x.\n" {
		t.Errorf("empty with --forced = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := formatActivations(&b, nil, &activationsCLI{}); err != nil || b.String() != "No activation on record.\n" {
		t.Errorf("empty = %q, %v", b.String(), err)
	}
	b.Reset()
	if err := formatActivations(&b, nil, &activationsCLI{asJSON: true}); err != nil || strings.TrimSpace(b.String()) != "[]" {
		t.Errorf("empty JSON = %q, want [] and not null", b.String())
	}
	b.Reset()
	one := []audit.PlaybookActivation{{Kind: audit.ActivationPromote, SeriesID: "pbs_x", PlaybookID: "pb_a", Version: "1.0", ActivatedAt: time.Now()}}
	if err := formatActivations(&b, one, &activationsCLI{limit: 1}); err != nil || !strings.Contains(b.String(), "1 most recent activation events were read") {
		t.Errorf("a read that reached its limit should say so: %q", b.String())
	}
}

func TestFetchActivations_AnUnreachableGatewayIsAnErrorNotAnEmptyList(t *testing.T) {
	srv, _ := activationsGateway(t, nil)
	url := srv.URL
	srv.Close()
	if _, err := fetchActivations(&activationsCLI{cfg: actCfg(url), limit: 10}); err == nil || !strings.Contains(err.Error(), "reading the activation events") {
		t.Errorf("err = %v, want the read named as the thing that failed", err)
	}
}
