package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// fakeClosures serves the closure routes of the gateway.
type fakeClosures struct {
	*httptest.Server
	mu    sync.Mutex
	recs  []audit.ClosureRecord
	posts int
	user  string
	deny  string // when set, a POST is refused with 404 and this text
}

func newFakeClosures(t *testing.T) *fakeClosures {
	t.Helper()
	f := &fakeClosures{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/postmortem/closures" && r.Method == http.MethodGet:
			out := []audit.ClosureRecord{}
			for _, c := range f.recs {
				if run := r.URL.Query().Get("run_id"); run == "" || c.RunID == run {
					out = append(out, c)
				}
			}
			json.NewEncoder(w).Encode(out) //nolint:errcheck
		case r.URL.Path == "/api/v1/postmortem/closures" && r.Method == http.MethodPost:
			if f.deny != "" {
				http.Error(w, f.deny, http.StatusNotFound)
				return
			}
			f.posts++
			f.user = r.Header.Get("X-User")
			var b map[string]string
			json.NewDecoder(r.Body).Decode(&b) //nolint:errcheck
			rec := audit.ClosureRecord{
				PostmortemClosure: audit.PostmortemClosure{RunID: b["run_id"], Kind: b["kind"], Reason: b["reason"], ClosedBy: f.user, Owner: b["owner"], Ref: b["ref"]},
				At:                time.Date(2026, 12, 14, 12, f.posts, 0, 0, time.UTC), EventID: "pmc_x",
			}
			f.recs = append(f.recs, rec)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(rec) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func closeCLI(f *fakeClosures, op string, mutate func(*postmortemCloseCLI)) *postmortemCloseCLI {
	c := &postmortemCloseCLI{
		cfg:   &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: f.URL, OperatorID: op}},
		runID: "plr_1", kind: audit.ClosureAccepted, reason: "the objective was a lab setting",
	}
	if mutate != nil {
		mutate(c)
	}
	return c
}

func TestParsePostmortemCloseArgs(t *testing.T) {
	noGatewayEnv(t)
	c, err := parsePostmortemCloseArgs([]string{"plr_9", "--gateway", "http://g", "--kind", "policy", "--reason", "moved the rto to 90m", "--ref", "CHG-7", "--owner", "bob@example.com"})
	if err != nil || c.runID != "plr_9" || c.kind != "policy" || c.reason != "moved the rto to 90m" || c.ref != "CHG-7" || c.owner != "bob@example.com" {
		t.Fatalf("parsed = %+v, %v", c, err)
	}
	for _, x := range []struct {
		name string
		args []string
		want string
	}{
		{"no gateway", []string{"plr_9", "--kind", "accepted", "--reason", "r"}, "--gateway URL is required"},
		{"no run", []string{"--gateway", "http://g", "--kind", "accepted", "--reason", "r"}, "Usage: faulttest vault postmortem close"},
		{"not a run", []string{"inc_9", "--gateway", "http://g", "--kind", "accepted", "--reason", "r"}, "Usage: faulttest vault postmortem close"},
		{"no kind", []string{"plr_9", "--gateway", "http://g", "--reason", "r"}, "kind must be"},
		{"a lesson is not a closure", []string{"plr_9", "--gateway", "http://g", "--kind", "lesson", "--reason", "r"}, "--lesson"},
		{"no reason", []string{"plr_9", "--gateway", "http://g", "--kind", "accepted"}, "say why"},
		{"a policy change with no ref", []string{"plr_9", "--gateway", "http://g", "--kind", "policy", "--reason", "r"}, "give a ref"},
	} {
		if _, err := parsePostmortemCloseArgs(x.args); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: err = %v, want it to contain %q", x.name, err, x.want)
		}
	}
}

func TestRunPostmortemClose_RecordsUnderTheOperatorAndSaysWhatItDid(t *testing.T) {
	f := newFakeClosures(t)
	var out bytes.Buffer
	c := closeCLI(f, "alice@example.com", func(c *postmortemCloseCLI) { c.kind, c.ref, c.owner = audit.ClosurePolicy, "CHG-7", "bob@example.com" })
	if err := runPostmortemClose(&out, c); err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.user != "alice@example.com" {
		t.Errorf("posts = %d as %q", f.posts, f.user)
	}
	for _, want := range []string{"Closed plr_1 as policy by alice@example.com: the objective was a lab setting", "ref: CHG-7", "owner: bob@example.com"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "supersedes") {
		t.Errorf("the first closure supersedes nothing:\n%s", out.String())
	}

	// A later closure says what it supersedes, and the earlier stays.
	out.Reset()
	if err := runPostmortemClose(&out, closeCLI(f, "carol@example.com", func(c *postmortemCloseCLI) { c.reason = "after review, nothing more" })); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "This supersedes the closure of 2026-12-14 12:01 by alice@example.com (policy:") ||
		!strings.Contains(out.String(), "That one stays in the audit trail") {
		t.Errorf("output:\n%s", out.String())
	}
	if len(f.recs) != 2 {
		t.Errorf("%d closures on record, want both", len(f.recs))
	}
}

func TestRunPostmortemClose_RefusalsAreMadeBeforeAnythingIsSent(t *testing.T) {
	f := newFakeClosures(t)
	for _, op := range []string{"", "alice@", "alice example"} {
		if err := runPostmortemClose(&bytes.Buffer{}, closeCLI(f, op, nil)); err == nil || !strings.Contains(err.Error(), "--operator") {
			t.Errorf("operator %q: err = %v", op, err)
		}
	}
	if f.posts != 0 {
		t.Errorf("%d closure(s) sent without a named person", f.posts)
	}
	f.deny = "run plr_1 is not the entry run of an incident"
	err := runPostmortemClose(&bytes.Buffer{}, closeCLI(f, "alice@example.com", nil))
	if err == nil || !strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "is not the entry run of an incident") {
		t.Errorf("the service's refusal must come through in its own words: %v", err)
	}
}

func TestLatestClosures(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	mk := func(run, reason string, d time.Duration) audit.ClosureRecord {
		return audit.ClosureRecord{PostmortemClosure: audit.PostmortemClosure{RunID: run, Reason: reason}, At: t0.Add(d)}
	}
	got := latestClosures([]audit.ClosureRecord{mk("plr_1", "old", 0), mk("plr_2", "only", time.Hour), mk("plr_1", "new", 2*time.Hour)})
	if len(got) != 2 || got["plr_1"].Reason != "new" || got["plr_2"].Reason != "only" {
		t.Errorf("latest = %+v, want the last closure of each incident", got)
	}
}
