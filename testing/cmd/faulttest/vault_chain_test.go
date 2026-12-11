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

// fakeAuditd serves the verify endpoints with a status the test sets.
type fakeAuditd struct {
	*httptest.Server
	mu     sync.Mutex
	status audit.ChainStatus
	posts  int
	user   string
	reason string
	deny   string // when set, the acknowledge route answers 403 with this
}

func newFakeAuditd(t *testing.T, st audit.ChainStatus) *fakeAuditd {
	t.Helper()
	f := &fakeAuditd{status: st}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/v1/verify" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(f.status) //nolint:errcheck
		case r.URL.Path == "/v1/verify/acknowledge" && r.Method == http.MethodPost:
			if f.deny != "" {
				http.Error(w, f.deny, http.StatusForbidden)
				return
			}
			f.posts++
			f.user = r.Header.Get("X-User")
			var body struct{ Reason string }
			json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
			f.reason = body.Reason
			var acked []audit.AcknowledgedFork
			for i := range f.status.Problems {
				p := &f.status.Problems[i]
				if p.Kind == audit.ChainFork && !p.Explained {
					p.Explained, p.AcknowledgedBy, p.Reason, p.AcknowledgedAt = true, f.user, body.Reason, time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
					acked = append(acked, audit.AcknowledgedFork{EventID: p.EventID, SiblingID: p.SiblingID})
					f.status.ExplainedForks++
				}
			}
			if f.status.State == audit.ChainForked && f.status.ExplainedForks == f.status.Forks {
				f.status.State, f.status.Valid = audit.ChainValidExplainedForks, true
			}
			json.NewEncoder(w).Encode(map[string]any{"acknowledged": acked, "status": f.status}) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func chainCfg(f *fakeAuditd, operator string) *HarnessConfig {
	return &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{AuditURL: f.URL, OperatorID: operator, GatewayAPIKey: "k"}}
}

var forkedStatus = audit.ChainStatus{
	Valid: false, TotalEvents: 8643, State: audit.ChainForked, Forks: 1, BrokenAt: 6845, Error: "event rsn_c9692585 and event pol_07d0efd6 both name b454b9aa07941ecf... as their predecessor",
	Problems: []audit.ChainProblem{{Kind: audit.ChainFork, Index: 6845, EventID: "rsn_c9692585", SiblingID: "pol_07d0efd6", PrevHash: "b454"}},
}

func TestChainStatus_SaysForkNotTamperingAndHowToAcceptIt(t *testing.T) {
	f := newFakeAuditd(t, forkedStatus)
	var out bytes.Buffer
	clean, err := runChain(&out, chainCfg(f, ""), "status", "")
	if err != nil {
		t.Fatal(err)
	}
	if clean {
		t.Error("a fork nobody acknowledged is not clean")
	}
	for _, want := range []string{"8643 event(s)", "State: FORKED, 1 unacknowledged", "this is not tampering",
		"fork at rsn_c9692585 (against pol_07d0efd6): not acknowledged", "faulttest vault chain acknowledge --reason"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestChainStatus_BrokenIsNotCalledAForkAndOffersNoWayToAcceptIt(t *testing.T) {
	f := newFakeAuditd(t, audit.ChainStatus{TotalEvents: 10, State: audit.ChainBroken, BrokenAt: 4,
		Problems: []audit.ChainProblem{{Kind: audit.ChainBrokenLink, Index: 4, EventID: "evt_4", Detail: "event evt_4 has broken chain link"}}})
	var out bytes.Buffer
	clean, err := runChain(&out, chainCfg(f, ""), "", "") // no subcommand is status
	if err != nil || clean {
		t.Fatalf("clean = %v, err = %v", clean, err)
	}
	if !strings.Contains(out.String(), "State: BROKEN") || !strings.Contains(out.String(), "A checkpoint cannot explain it") ||
		!strings.Contains(out.String(), "broken link at evt_4") || strings.Contains(out.String(), "To accept it") {
		t.Errorf("a broken chain is not offered an acknowledgement:\n%s", out.String())
	}
}

func TestChainStatus_ValidAndValidWithExplainedForks(t *testing.T) {
	var out bytes.Buffer
	clean, _ := runChain(&out, chainCfg(newFakeAuditd(t, audit.ChainStatus{Valid: true, State: audit.ChainValid, TotalEvents: 5}), ""), "status", "")
	if !clean || !strings.Contains(out.String(), "State: valid. Every link and every hash holds.") {
		t.Errorf("clean = %v:\n%s", clean, out.String())
	}
	out.Reset()
	explained := audit.ChainStatus{Valid: true, State: audit.ChainValidExplainedForks, TotalEvents: 9, Forks: 1, ExplainedForks: 1,
		Problems: []audit.ChainProblem{{Kind: audit.ChainFork, EventID: "evt_x", SiblingID: "evt_y", Explained: true,
			AcknowledgedBy: "root@example.com", Reason: "rolling update overlap", AcknowledgedAt: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}}}
	clean, _ = runChain(&out, chainCfg(newFakeAuditd(t, explained), ""), "status", "")
	if !clean || !strings.Contains(out.String(), "valid, with 1 explained fork(s)") ||
		!strings.Contains(out.String(), "acknowledged by root@example.com on 2026-12-11 12:00: rolling update overlap") {
		t.Errorf("clean = %v:\n%s", clean, out.String())
	}
}

func TestChainAcknowledge_SendsTheOperatorAndTheReasonAndReportsTheOutcome(t *testing.T) {
	f := newFakeAuditd(t, forkedStatus)
	var out bytes.Buffer
	clean, err := runChain(&out, chainCfg(f, "root@example.com"), "acknowledge", "two auditd pods overlapped in a rolling update")
	if err != nil {
		t.Fatal(err)
	}
	if f.posts != 1 || f.user != "root@example.com" || f.reason != "two auditd pods overlapped in a rolling update" {
		t.Errorf("posts = %d, user = %q, reason = %q", f.posts, f.user, f.reason)
	}
	if !clean {
		t.Error("after acknowledging the only fork the chain is valid")
	}
	for _, want := range []string{"Acknowledged 1 fork(s) as root@example.com", "nothing recorded was changed", "State: valid, with 1 explained fork(s)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
	// Again: nothing to do, and it says so.
	out.Reset()
	if _, err := runChain(&out, chainCfg(f, "root@example.com"), "acknowledge", "again"); err != nil || !strings.Contains(out.String(), "Nothing to acknowledge") {
		t.Errorf("err = %v:\n%s", err, out.String())
	}
}

func TestChainAcknowledge_RefusedBeforeAnythingIsSent(t *testing.T) {
	f := newFakeAuditd(t, forkedStatus)
	for _, c := range []struct{ op, reason, want string }{
		{"", "r", "--operator"}, {"root@", "r", "whole identity"}, {"root example", "r", "whole identity"},
		{"root@example.com", "", "--reason"}, {"root@example.com", "   ", "--reason"},
	} {
		_, err := runChain(&bytes.Buffer{}, chainCfg(f, c.op), "acknowledge", c.reason)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("operator %q reason %q: err = %v, want it to mention %q", c.op, c.reason, err, c.want)
		}
	}
	if f.posts != 0 {
		t.Errorf("%d request(s) sent for refused input", f.posts)
	}
}

func TestChainAcknowledge_SurfacesTheServicesRefusalInItsOwnWords(t *testing.T) {
	f := newFakeAuditd(t, forkedStatus)
	f.deny = "acknowledging a fork in the audit chain takes the admin role"
	_, err := runChain(&bytes.Buffer{}, chainCfg(f, "oncall@example.com"), "acknowledge", "reason")
	if err == nil || !strings.Contains(err.Error(), "403") || !strings.Contains(err.Error(), "takes the admin role") {
		t.Errorf("err = %v", err)
	}
}

func TestChain_NeedsAnAuditURLAndKnowsItsSubcommands(t *testing.T) {
	if _, err := runChain(&bytes.Buffer{}, &HarnessConfig{}, "status", ""); err == nil || !strings.Contains(err.Error(), "--audit-url") {
		t.Errorf("no audit url: err = %v", err)
	}
	if _, err := runChain(&bytes.Buffer{}, &HarnessConfig{}, "repair", ""); err == nil || !strings.Contains(err.Error(), "unknown chain subcommand") {
		t.Errorf("unknown subcommand: err = %v", err)
	}
	f := newFakeAuditd(t, audit.ChainStatus{})
	f.Close()
	if _, err := runChain(&bytes.Buffer{}, chainCfg(f, ""), "status", ""); err == nil || !strings.Contains(err.Error(), "verifying the chain") {
		t.Errorf("an unreachable auditd is an error, not a clean chain: err = %v", err)
	}
}
