package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

func TestActivationRefusal(t *testing.T) {
	cases := []struct {
		name, verdict, model string
		force                bool
		wantRefused          bool
		wantIn               string
	}{
		{"an approved version goes", "APPROVE", "m", false, false, ""},
		{"no verdict is held back", "", "", false, true, "no judge verdict"},
		{"a rejected one is held back and says by whom", "REJECT", "claude-haiku", false, true, "REJECT (claude-haiku)"},
		{"needs review is held back", "NEEDS_REVIEW", "m", false, true, "NEEDS_REVIEW"},
		{"force overrides a rejection", "REJECT", "m", true, false, ""},
		{"force overrides no verdict", "", "", true, false, ""},
	}
	for _, c := range cases {
		got := activationRefusal("pb_x", c.verdict, c.model, c.force)
		if (got != "") != c.wantRefused {
			t.Errorf("%s: refusal = %q, want refused=%v", c.name, got, c.wantRefused)
		}
		if c.wantIn != "" && !strings.Contains(got, c.wantIn) {
			t.Errorf("%s: refusal %q lacks %q", c.name, got, c.wantIn)
		}
		if c.wantRefused && !strings.Contains(got, "--force") {
			t.Errorf("%s: the refusal must say how to go on: %q", c.name, got)
		}
	}
}

// A person who forces an activation is told whether it was a waiver. It is decided by the verdict the version carried, not by
// whether --force was typed: forcing a version the judge approved is not a waiver, and forcing one it did not is, whatever the
// person meant by the flag. A version that was already live is not described, because nothing changed.
func TestDoActivate_SaysWhetherTheActivationWasAWaiver(t *testing.T) {
	approved := playbookRef{PlaybookID: "pb_ok", SeriesID: "pbs_s", Version: "1.6", Name: "N", JudgeVerdict: "APPROVE", JudgeModel: "haiku"}
	review := playbookRef{PlaybookID: "pb_nr", SeriesID: "pbs_s", Version: "1.7", Name: "N", JudgeVerdict: "NEEDS_REVIEW", JudgeModel: "haiku"}
	unreviewed := playbookRef{PlaybookID: "pb_un", SeriesID: "pbs_s", Version: "1.8", Name: "N"}
	live := playbookRef{PlaybookID: "pb_live", SeriesID: "pbs_s", Version: "1.5", Name: "N", IsActive: true}
	run := func(id string, force bool) string {
		// A fresh gateway for each case: the fake really activates a version and deactivates the rest of its series,
		// so an earlier case would change what a later one reads.
		gw := newFakeActivationGateway(t, approved, review, unreviewed, live)
		var out bytes.Buffer
		if err := doActivate(&out, activationOptions{GatewayURL: gw.srv.URL, APIKey: "k", PlaybookID: id, Reason: "r", Operator: "alice", Force: force}); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return out.String()
	}
	if out := run("pb_ok", false); !strings.Contains(out, "Judge:     APPROVE (haiku). Not a waiver.") || strings.Contains(out, "WAIVER") {
		t.Errorf("approved:\n%s", out)
	}
	// --force over a version the judge approved is not a waiver, and the output says so.
	if out := run("pb_ok", true); !strings.Contains(out, "Not a waiver.") || strings.Contains(out, "WAIVER") {
		t.Errorf("--force over an approved version:\n%s", out)
	}
	for _, id := range []string{"pb_nr", "pb_un"} {
		out := run(id, true)
		if !strings.Contains(out, "THIS ACTIVATION IS A WAIVER") || !strings.Contains(out, "vault playbook history --forced") {
			t.Errorf("%s forced:\n%s", id, out)
		}
	}
	if out := run("pb_nr", true); !strings.Contains(out, "NEEDS_REVIEW (haiku)") {
		t.Errorf("the verdict that was waived should be named:\n%s", out)
	}
	if out := run("pb_un", true); !strings.Contains(out, "no verdict") {
		t.Errorf("a version nobody reviewed should say so:\n%s", out)
	}
	if out := run("pb_live", true); strings.Contains(out, "Judge:") {
		t.Errorf("the version that was already live is not described:\n%s", out)
	}
}

// A waiver needs a reason, and the command says so before sending anything. Forcing a version the judge approved is not a
// waiver, so it needs none.
func TestDoActivate_AWaiverNeedsAReason(t *testing.T) {
	approved := playbookRef{PlaybookID: "pb_ok", SeriesID: "pbs_s", Version: "1.6", Name: "N", JudgeVerdict: "APPROVE"}
	review := playbookRef{PlaybookID: "pb_nr", SeriesID: "pbs_s", Version: "1.7", Name: "N", JudgeVerdict: "NEEDS_REVIEW"}
	gw := newFakeActivationGateway(t, approved, review)
	var out bytes.Buffer
	err := doActivate(&out, activationOptions{GatewayURL: gw.srv.URL, APIKey: "k", PlaybookID: "pb_nr", Force: true, Operator: "alice"})
	if err == nil || !strings.Contains(err.Error(), "waiver needs a reason") || !strings.Contains(err.Error(), "--reason") {
		t.Errorf("a waiver with no reason = %v, want a refusal naming --reason", err)
	}
	if len(gw.posted) != 0 {
		t.Errorf("a refused waiver reached the gateway: %v", gw.posted)
	}
	if err := doActivate(&out, activationOptions{GatewayURL: gw.srv.URL, APIKey: "k", PlaybookID: "pb_ok", Force: true, Operator: "alice"}); err != nil {
		t.Errorf("--force over an approved version needs no reason: %v", err)
	}
}

// The server now checks the judge's verdict itself, so the client must tell it when --force was given: an
// activation sends force, a rollback never does (it has no verdict to wave through).
func TestPostActivation_SendsForceOnlyWithAnActivation(t *testing.T) {
	var got map[string]any
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		got = map[string]any{}
		json.NewDecoder(r.Body).Decode(&got)                                       //nolint:errcheck
		json.NewEncoder(w).Encode(playbookRef{PlaybookID: "pb_x", Version: "1.1"}) //nolint:errcheck
	}))
	defer srv.Close()

	for _, c := range []struct {
		route string
		force bool
		want  bool
	}{
		{"activate", true, true}, {"activate", false, false}, {"rollback", true, false},
	} {
		if _, err := postActivation(activationOptions{GatewayURL: srv.URL, PlaybookID: "pb_x", Reason: "why", Force: c.force}, c.route); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(path, "/"+c.route) || got["force"] != c.want || got["reason"] != "why" {
			t.Errorf("%s with force=%v: sent %v to %s, want force=%v and the reason", c.route, c.force, got, path, c.want)
		}
	}
}

// A refusal from the server (the judge has not approved; the caller lacks the role) reaches the person in the server's words.
func TestPostActivation_CarriesTheServersRefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "the judge's verdict on version pb_x is NEEDS_REVIEW, not APPROVE", http.StatusConflict)
	}))
	defer srv.Close()
	_, err := postActivation(activationOptions{GatewayURL: srv.URL, PlaybookID: "pb_x"}, "activate")
	if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "NEEDS_REVIEW") {
		t.Errorf("err = %v, want the 409 and the server's reason", err)
	}
}

func TestCertNoticeLines(t *testing.T) {
	cert := func(fault, series, version string) audit.FaultStabilityCert {
		return audit.FaultStabilityCert{FaultID: fault, PlaybookSeriesID: series, DiagnosisModel: "m", PlaybookVersion: version}
	}
	if got := certNoticeLines(nil, "pbs_x", "1.6"); len(got) != 1 || !strings.Contains(got[0], "no stability cert is on record for pbs_x") {
		t.Errorf("no certs = %v", got)
	}
	if got := certNoticeLines([]audit.FaultStabilityCert{cert("f", "pbs_other", "1.6")}, "pbs_x", "1.6"); len(got) != 1 {
		t.Errorf("a cert on another series does not cover this one: %v", got)
	}
	if got := certNoticeLines([]audit.FaultStabilityCert{cert("f", "pbs_x", "1.6")}, "pbs_x", "1.6"); len(got) != 0 {
		t.Errorf("a cert earned on the active version says nothing, got %v", got)
	}
	got := certNoticeLines([]audit.FaultStabilityCert{cert("f1", "pbs_x", "1.5"), cert("f2", "pbs_x", ""), cert("f3", "pbs_x", "1.6")}, "pbs_x", "1.6")
	if len(got) != 2 || !strings.Contains(got[0], "f1") || !strings.Contains(got[0], "earned on version 1.5") ||
		!strings.Contains(got[1], "f2") || !strings.Contains(got[1], "predates version tracking") {
		t.Errorf("stale and unknown-version certs = %v", got)
	}
}

func TestResolveRollbackTarget(t *testing.T) {
	vs := []playbookRef{
		{PlaybookID: "pb_a", Version: "1.5", Source: "system"},
		{PlaybookID: "pb_b", Version: "1.6", Source: "generated", IsActive: true},
	}
	if got, err := resolveRollbackTarget(vs, "1.5"); err != nil || got.PlaybookID != "pb_a" {
		t.Errorf("by version: %+v %v", got, err)
	}
	if got, err := resolveRollbackTarget(vs, "pb_a"); err != nil || got.Version != "1.5" {
		t.Errorf("by id: %+v %v", got, err)
	}
	if _, err := resolveRollbackTarget(vs, "1.6"); err == nil || !strings.Contains(err.Error(), "already the active one") {
		t.Errorf("the active version = %v", err)
	}
	if _, err := resolveRollbackTarget(vs, "9.9"); err == nil || !strings.Contains(err.Error(), "1.5 (pb_a, system)") || !strings.Contains(err.Error(), "1.6 * (pb_b, generated)") {
		t.Errorf("an unknown version must list what is stored: %v", err)
	}
	if _, err := resolveRollbackTarget(nil, "1.5"); err == nil {
		t.Error("an empty series is an error")
	}
}

// fakeActivationGateway serves the routes the activation commands call and records what
// was posted.
type fakeActivationGateway struct {
	srv       *httptest.Server
	playbooks map[string]playbookRef
	certs     []audit.FaultStabilityCert
	posted    []string // "route id reason user"
}

func newFakeActivationGateway(t *testing.T, pbs ...playbookRef) *fakeActivationGateway {
	t.Helper()
	f := &fakeActivationGateway{playbooks: map[string]playbookRef{}}
	for _, p := range pbs {
		f.playbooks[p.PlaybookID] = p
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/fleet/playbooks/{id}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := f.playbooks[r.PathValue("id")]
		if !ok {
			http.Error(w, "playbook not found", http.StatusNotFound)
			return
		}
		json.NewEncoder(w).Encode(p) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/playbooks", func(w http.ResponseWriter, r *http.Request) {
		var out []playbookRef
		for _, p := range f.playbooks {
			if p.SeriesID == r.URL.Query().Get("series_id") {
				out = append(out, p)
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"playbooks": out}) //nolint:errcheck
	})
	mux.HandleFunc("GET /api/v1/fleet/fault-stability", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"certs": f.certs}) //nolint:errcheck
	})
	post := func(route string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var body struct{ Reason string }
			json.NewDecoder(r.Body).Decode(&body) //nolint:errcheck
			id := r.PathValue("id")
			f.posted = append(f.posted, strings.Join([]string{route, id, body.Reason, r.Header.Get("X-User")}, "|"))
			p := f.playbooks[id]
			for k, other := range f.playbooks {
				if other.SeriesID == p.SeriesID {
					other.IsActive = k == id
					f.playbooks[k] = other
				}
			}
			p.IsActive = true
			json.NewEncoder(w).Encode(p) //nolint:errcheck
		}
	}
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{id}/activate", post("activate"))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{id}/rollback", post("rollback"))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func TestDoActivate(t *testing.T) {
	approved := playbookRef{PlaybookID: "pb_ok", SeriesID: "pbs_s", Version: "1.6", Name: "N", JudgeVerdict: "APPROVE"}
	unreviewed := playbookRef{PlaybookID: "pb_new", SeriesID: "pbs_s", Version: "1.7", Name: "N"}
	rejected := playbookRef{PlaybookID: "pb_no", SeriesID: "pbs_s", Version: "1.8", Name: "N", JudgeVerdict: "REJECT", JudgeModel: "haiku"}
	gw := newFakeActivationGateway(t, approved, unreviewed, rejected)
	opts := func(id string) activationOptions {
		return activationOptions{GatewayURL: gw.srv.URL, APIKey: "k", PlaybookID: id, Reason: "because", Operator: "alice"}
	}

	var out bytes.Buffer
	if err := doActivate(&out, opts("pb_ok")); err != nil {
		t.Fatalf("an approved version: %v", err)
	}
	if len(gw.posted) != 1 || gw.posted[0] != "activate|pb_ok|because|alice" {
		t.Errorf("posted = %v: the reason and the operator must reach the gateway", gw.posted)
	}
	for _, want := range []string{"Activated: pb_ok", "Uncertified: no stability cert is on record for pbs_s", "vault certify pbs_s", "vault playbook rollback pbs_s"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}

	for _, id := range []string{"pb_new", "pb_no"} {
		gw.posted = nil
		out.Reset()
		err := doActivate(&out, opts(id))
		if err == nil || !strings.Contains(err.Error(), "--force") {
			t.Errorf("%s: want a refusal that names --force, got %v", id, err)
		}
		if len(gw.posted) != 0 {
			t.Errorf("%s: a refused activation must not reach the gateway: %v", id, gw.posted)
		}
	}

	forced := opts("pb_no")
	forced.Force = true
	if err := doActivate(&out, forced); err != nil {
		t.Errorf("--force: %v", err)
	}
	if err := doActivate(&out, opts("pb_missing")); err == nil || !strings.Contains(err.Error(), "reading version pb_missing") {
		t.Errorf("an unknown version = %v", err)
	}
}

func TestDoActivate_CertCurrentSaysNothing(t *testing.T) {
	gw := newFakeActivationGateway(t, playbookRef{PlaybookID: "pb_ok", SeriesID: "pbs_s", Version: "1.6", Name: "N", JudgeVerdict: "APPROVE"})
	gw.certs = []audit.FaultStabilityCert{{FaultID: "f", PlaybookSeriesID: "pbs_s", PlaybookVersion: "1.6", DiagnosisModel: "m"}}
	var out bytes.Buffer
	if err := doActivate(&out, activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_ok"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "Uncertified") || strings.Contains(out.String(), "vault certify") {
		t.Errorf("a version certified on this version needs no notice:\n%s", out.String())
	}
}

func TestDoRollback(t *testing.T) {
	gw := newFakeActivationGateway(t,
		playbookRef{PlaybookID: "pb_sys", SeriesID: "pbs_s", Version: "1.5", Source: "system", Name: "N"},
		playbookRef{PlaybookID: "pb_gen", SeriesID: "pbs_s", Version: "1.6", Source: "generated", Name: "N", IsActive: true})
	opts := activationOptions{GatewayURL: gw.srv.URL, Reason: "1.6 added a step and no gain", Operator: "bob"}

	var out bytes.Buffer
	noReason := opts
	noReason.Reason = "  "
	if err := doRollback(&out, "pbs_s", "1.5", noReason); err == nil || !strings.Contains(err.Error(), "--reason is required") {
		t.Errorf("no reason = %v", err)
	}
	if len(gw.posted) != 0 {
		t.Fatalf("a refused rollback reached the gateway: %v", gw.posted)
	}
	if err := doRollback(&out, "pbs_s", "1.6", opts); err == nil || !strings.Contains(err.Error(), "already the active one") {
		t.Errorf("the active version = %v", err)
	}
	if err := doRollback(&out, "pbs_s", "1.5", opts); err != nil {
		t.Fatalf("rollback to the system version: %v", err)
	}
	if len(gw.posted) != 1 || gw.posted[0] != "rollback|pb_sys|1.6 added a step and no gain|bob" {
		t.Errorf("posted = %v", gw.posted)
	}
	for _, want := range []string{"Rolled back: pb_sys  v1.5", "(system)", "Reason:      1.6 added a step and no gain"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}
