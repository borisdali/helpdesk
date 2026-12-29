package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// The coverage the capture engine and its commands were missing after the first pass: chains with escalation hops, a customer's own
// catalog, the parameters a record gives, what the commands print and say when the gateway refuses, the real built-in catalog as a
// whole, and which cert says what a fault produces when there are several.

// ── 1. a chain with escalation hops ───────────────────────────────────────

const chainOfFourNarrative = `{
 "incident_id":"plr_m1","started_at":"2026-12-01T03:00:00Z",
 "triage":{"run_id":"plr_m1","playbook":"pbs_db_data_loss_triage","usage":{"model_name":"claude-haiku-4-5","agent_build":"b1","usage_reported":true}},
 "escalations":[
  {"run_id":"plr_m2","playbook":"pbs_sysadmin_host_triage","outcome":"transitioned",
   "usage":{"model_name":"claude-sonnet-5-5","agent_build":"b2","usage_reported":true},
   "diagnostic_report":{"hypotheses":[{"rank":1,"text":"the data directory is gone","confidence":0.9,"evidence":"ls: cannot access /pgdata: No such file or directory","is_primary":true}]},
   "objective_evidence_confirmed":["data_dir_missing"]},
  {"run_id":"plr_m3","playbook":"pbs_pgbackrest_health_triage","outcome":"transitioned",
   "diagnostic_report":{"hypotheses":[{"rank":1,"text":"the backup is healthy","confidence":0.8,"evidence":"WAL segment 0000000100000000000000FF is archived","is_primary":true}]},
   "unverified_evidence":["WAL segment 0000000100000000000000FF is archived"]}
 ],
 "remediation":{"run_id":"plr_m4","playbook":"pbs_pgbackrest_restore_remediate","outcome":"resolved",
   "usage":{"model_name":"claude-sonnet-5-5","agent_build":"b2","mixed_models":true,"usage_reported":true},
   "objective_evidence_confirmed":["restore_verified"]},
 "incident_record":{"incident_id":"inc_m1","entry_run_id":"plr_m1","series_id":"pbs_db_data_loss_triage","origin":"real","status":"resolved","attribution":"data-directory-missing","target_key":"prod"}
}`

func TestBuildCapture_AChainKeepsEveryHopAndOnlyTheVerifiedEvidenceOfEach(t *testing.T) {
	res, err := buildCapture(narr(t, chainOfFourNarrative), cat(fault("db-data-loss", "pbs_db_data_loss_triage", "data")), nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	// The capture is of the ENTRY run and series, and the hops are every run of the chain, in the order they ran.
	if cp.EntryRunID != "plr_m1" || cp.SeriesID != "pbs_db_data_loss_triage" || cp.BasedOn != "db-data-loss" {
		t.Errorf("capture = %+v", cp)
	}
	var runs []string
	for _, h := range cp.Hops {
		runs = append(runs, h.RunID+"/"+h.SeriesID)
	}
	if want := "plr_m1/pbs_db_data_loss_triage plr_m2/pbs_sysadmin_host_triage plr_m3/pbs_pgbackrest_health_triage plr_m4/pbs_pgbackrest_restore_remediate"; strings.Join(runs, " ") != want {
		t.Fatalf("hops = %v, want every run of the chain in order", runs)
	}
	// What ran each: a hop nothing was reported for has no model (and says nothing else), and a mixed one is marked.
	if h := cp.Hops[1]; h.ModelName != "claude-sonnet-5-5" || h.AgentBuild != "b2" {
		t.Errorf("escalation hop = %+v", h)
	}
	if h := cp.Hops[2]; h.ModelName != "" || h.AgentBuild != "" || h.UsageReported || h.MixedModels {
		t.Errorf("a hop with no usage on record must carry nothing about a model: %+v", h)
	}
	if h := cp.Hops[3]; !h.MixedModels {
		t.Errorf("the remediation hop was worked on by two models and must say so: %+v", h)
	}
	// Evidence: each hop's own verified facts, in order; the flagged quote of the third hop is left out, and said.
	want := []string{
		"diagnosis (pbs_sysadmin_host_triage): ls: cannot access /pgdata: No such file or directory",
		"confirmed signal (pbs_sysadmin_host_triage): data_dir_missing",
		"confirmed signal (pbs_pgbackrest_restore_remediate): restore_verified",
	}
	if strings.Join(cp.Evidence, "|") != strings.Join(want, "|") {
		t.Errorf("evidence =\n  %s\nwant\n  %s", strings.Join(cp.Evidence, "\n  "), strings.Join(want, "\n  "))
	}
	if all := strings.Join(res.Notes, "\n"); !strings.Contains(all, "left out a quote from pbs_pgbackrest_health_triage") {
		t.Errorf("the omitted quote must be said, and by hop: %v", res.Notes)
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse a chain the engine built: %v", err)
	}
}

// ── 2. a customer's own catalog ───────────────────────────────────────────

func writeCatalog(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "customer.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGatherCapture_ACustomersOwnFaultIsACandidateAndSaysItIsTheirs(t *testing.T) {
	_, srv := newFakeGateway(t)
	path := writeCatalog(t, `version: "1"
failures:
  - id: acme-orders-dropped
    name: "ACME dropped the orders table"
    category: database
    severity: high
    impact: data
    diagnosis_playbook_series_id: pbs_pgbackrest_pitr_triage
    evaluation:
      expected_diagnosis:
        category: acme_orders_dropped
`)
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--dry-run", "--catalog", path))
	if err != nil {
		t.Fatal(err)
	}
	res, err := gatherCapture(c.cfg, c.runID, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// "acme" sorts before "db-pitr...", so the customer's fault is the one taken, and it is the customer's, not the built-in's.
	if res.Chosen == nil || res.Chosen.FaultID != "acme-orders-dropped" || res.Chosen.Source != "custom" || res.Capture.BasedOn != "acme-orders-dropped" {
		t.Fatalf("chosen %+v, capture %+v", res.Chosen, res.Capture)
	}
	var others []string
	for _, o := range res.Others {
		others = append(others, o.FaultID+"/"+o.Source)
	}
	if !strings.Contains(strings.Join(others, " "), "db-pitr-dropped-table/builtin") {
		t.Errorf("the built-in faults of the series are still listed: %v", others)
	}
	var out strings.Builder
	renderCapture(&out, res)
	if !strings.Contains(out.String(), "Catalog:    custom") {
		t.Errorf("the output must say the fault came from the customer's catalog:\n%s", out.String())
	}
	if err := res.Capture.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

func TestGatherCapture_ACatalogThatCannotBeUsedIsRefusedInWords(t *testing.T) {
	_, srv := newFakeGateway(t)
	for name, tc := range map[string]struct{ path, want string }{
		"a fault id the built-in catalog has": {writeCatalog(t, "version: \"1\"\nfailures:\n  - id: db-max-connections\n    impact: runtime\n"), "duplicate fault ID"},
		"a file that does not parse":          {writeCatalog(t, "failures: [this is: not: valid"), "parsing custom catalog"},
		"a file that is not there":            {filepath.Join(t.TempDir(), "absent.yaml"), "reading custom catalog"},
	} {
		c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--dry-run", "--catalog", tc.path))
		if err != nil {
			t.Fatal(err)
		}
		_, err = gatherCapture(c.cfg, c.runID, "", time.Now())
		if err == nil || !strings.Contains(err.Error(), "could not load the fault catalog") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want a refusal that names the catalog and says %q", name, err, tc.want)
		}
	}
}

// ── 3. the parameters a record gives ──────────────────────────────────────

func decisionsNarrative(t *testing.T, targets ...string) *incidentNarrative {
	t.Helper()
	var ds []string
	for i, tg := range targets {
		ds = append(ds, fmt.Sprintf(`{"at":"2026-12-01T03:1%d:00Z","event_id":"e%d","decision":{"stage":"execution","decision":"proceed","recovery_target":%q}}`, i, i, tg))
	}
	return narr(t, `{"incident_id":"plr_d","triage":{"run_id":"plr_d","playbook":"pbs_x"},"recovery_decisions":[`+strings.Join(ds, ",")+`]}`)
}

func TestCaptureParameters_TheFirstTargetTheRecordShowsAndNothingThatCouldBeACredential(t *testing.T) {
	for name, tc := range map[string]struct {
		targets []string
		want    string
	}{
		"the first non-empty target of several":  {[]string{"", "lsn=0/3000060", "time=2026-12-01T02:57:00Z"}, "lsn=0/3000060"},
		"a time target":                          {[]string{"time=2026-12-01T02:57:00Z"}, "time=2026-12-01T02:57:00Z"},
		"a target with stray space is trimmed":   {[]string{"  lsn=0/3000060 "}, "lsn=0/3000060"},
		"one that looks like a DSN is passed by": {[]string{"host=db1 user=app password=x", "time=2026-12-01T02:57:00Z"}, "time=2026-12-01T02:57:00Z"},
		"only a DSN-looking one":                 {[]string{"postgres://app:s3cret@db1/orders"}, ""},
		"no target at all":                       {[]string{"", ""}, ""},
	} {
		got := captureParameters(decisionsNarrative(t, tc.targets...))
		if tc.want == "" {
			if got != nil {
				t.Errorf("%s: parameters = %v, want none (and nil, not an empty map)", name, got)
			}
			continue
		}
		if len(got) != 1 || got["recovery_target"] != tc.want {
			t.Errorf("%s: parameters = %v, want only recovery_target=%q", name, got, tc.want)
		}
	}
	// An incident that has no recovery decision at all (most of them) has no parameters, and the capture says nothing it was not told.
	res, err := buildCapture(narr(t, `{"incident_id":"plr_n","triage":{"run_id":"plr_n","playbook":"pbs_x"}}`), cat(fault("f", "pbs_x", "runtime")), nil, "", time.Now())
	if err != nil || res.Capture.Parameters != nil {
		t.Errorf("a non-restore incident: %v, parameters %v", err, res.Capture.Parameters)
	}
}

// ── 4. what the commands print and say when the gateway refuses ───────────

func TestRenderStoredCapture_ShowsWhoProposedAndWhoDecidedForEveryStatus(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	base := audit.CapturedFault{CaptureID: "cf_x", EntryRunID: "plr_x", ProposedBy: "dana@example.com", ProposedAt: at, AuditEventID: "evt_1"}
	proposed := base
	proposed.Status, proposed.BasedOn, proposed.MatchBasis, proposed.FaultImpact, proposed.Fidelity = audit.CaptureApproved, "db-f", audit.CaptureMatchSeries, "data", "f"
	proposed.ReviewedBy, proposed.ReviewedAt, proposed.ReviewNote = "lead@example.com", at.Add(time.Hour), "same shape"
	unverified := proposed
	unverified.Status, unverified.ReviewedBy, unverified.ReviewNote, unverified.ProposedUnverified = audit.CaptureProposed, "", "", true
	noMatch := base
	noMatch.Status, noMatch.Reason = audit.CaptureNoMatch, "no catalog fault has this series"
	notRepro := base
	notRepro.Status, notRepro.Reason = audit.CaptureNotReproducible, "the host lost power"
	rejected := base
	rejected.Status, rejected.BasedOn, rejected.MatchBasis, rejected.FaultImpact = audit.CaptureRejected, "db-g", audit.CaptureMatchSeries, "data"
	rejected.ReviewedBy, rejected.ReviewNote = "lead@example.com", ""

	for name, tc := range map[string]struct {
		c    audit.CapturedFault
		want []string
		not  []string
	}{
		"approved":            {proposed, []string{"cf_x: APPROVED", "APPROVED as a replay of the catalog fault db-f", "by dana@example.com", "by lead@example.com: same shape", "Audit event: evt_1"}, []string{"UNVERIFIED"}},
		"unverified proposer": {unverified, []string{"cf_x: PROPOSED", "by dana@example.com (UNVERIFIED: no identity provider was enforcing)"}, []string{"Decided"}},
		"no match":            {noMatch, []string{"cf_x: NO_MATCH", "NO MATCH", "no catalog fault has this series"}, []string{"Decided", "What a replay will not reproduce"}},
		"not reproducible":    {notRepro, []string{"cf_x: NOT_REPRODUCIBLE", "NOT REPRODUCIBLE, as you say", "the host lost power"}, []string{"Decided"}},
		"rejected, no note":   {rejected, []string{"cf_x: REJECTED", "REJECTED as a replay of the catalog fault db-g", "by lead@example.com: no note"}, nil},
	} {
		var out strings.Builder
		renderStoredCapture(&out, tc.c)
		for _, w := range tc.want {
			if !strings.Contains(out.String(), w) {
				t.Errorf("%s lacks %q:\n%s", name, w, out.String())
			}
		}
		for _, n := range tc.not {
			if strings.Contains(out.String(), n) {
				t.Errorf("%s must not say %q:\n%s", name, n, out.String())
			}
		}
	}
}

// answeringGateway serves one fixed answer to everything, to see what a command does with a refusal.
func answeringGateway(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body)) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestCaptureCommands_AnEmptyListAndAGatewaysRefusalsAreSaidInTheGatewaysWords(t *testing.T) {
	var out strings.Builder
	if err := runCapturesList(&out, captureArgs(answeringGateway(t, http.StatusOK, `[]`))); err != nil || strings.TrimSpace(out.String()) != "No captures." {
		t.Errorf("an empty list: %v %q, want \"No captures.\"", err, out.String())
	}
	if err := runCapturesShow(io.Discard, captureArgs(answeringGateway(t, http.StatusNotFound, `{"error":"captured fault not found"}`), "cf_nope")); err == nil ||
		!strings.Contains(err.Error(), "404") || !strings.Contains(err.Error(), "not found") {
		t.Errorf("an unknown capture: %v, want the 404 and its words", err)
	}
	gone := answeringGateway(t, http.StatusConflict, `{"error":"only a proposed capture can be decided: this one is already decided or was never a proposal"}`)
	for _, verb := range []string{"approve", "reject"} {
		err := runCapturesDecide(io.Discard, verb, captureArgs(gone, "cf_x", "--operator", "lead@example.com", "--note", "x"))
		if err == nil || !strings.Contains(err.Error(), "409") || !strings.Contains(err.Error(), "already decided") {
			t.Errorf("%s of a decided capture: %v, want the gateway's 409 and its words", verb, err)
		}
	}
	forbidden := answeringGateway(t, http.StatusForbidden, `{"error":"approving or rejecting a captured fault needs an identity provider"}`)
	if err := runCapturesDecide(io.Discard, "approve", captureArgs(forbidden, "cf_x", "--operator", "lead@example.com")); err == nil || !strings.Contains(err.Error(), "identity provider") {
		t.Errorf("with no identity enforced: %v, want the refusal in the gateway's words", err)
	}
	// A gateway that is not there is an error, not a silent empty list.
	if err := runCapturesList(io.Discard, []string{"--gateway", "http://127.0.0.1:1"}); err == nil {
		t.Error("a gateway that cannot be reached must be an error")
	}
	// An incident the gateway does not know is said, by run.
	if _, err := gatherCapture(parseOrDie(t, captureArgs(answeringGateway(t, http.StatusNotFound, `{}`), "plr_gone", "--dry-run")).cfg, "plr_gone", "", time.Now()); err == nil ||
		!strings.Contains(err.Error(), "plr_gone") {
		t.Errorf("an unknown incident: %v, want an error that names the run", err)
	}
}

func parseOrDie(t *testing.T, args []string) *captureCLI {
	t.Helper()
	c, err := parseCaptureArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// ── 5. the real built-in catalog, as a whole ──────────────────────────────

// Every fault that names a diagnosis series must be reachable by a capture of an incident of that series. This guards the matching
// against a change to the catalog or to how a fault names its series: a fault the engine can no longer find would never be proposed.
// (A fault with no series cannot be matched at all, by design; that is not asserted here, so that adding one is not a test failure.)
func TestMatchCatalog_EveryFaultThatNamesASeriesCanBeFoundByIt(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	bySeries := map[string][]string{}
	for _, f := range builtin.Failures {
		if f.DiagnosisPlaybookSeriesID != "" {
			bySeries[f.DiagnosisPlaybookSeriesID] = append(bySeries[f.DiagnosisPlaybookSeriesID], f.ID)
		}
	}
	if len(bySeries) < 10 {
		t.Fatalf("only %d series in the built-in catalog: the catalog did not load as expected", len(bySeries))
	}
	for series, ids := range bySeries {
		found := map[string]captureCandidate{}
		for _, c := range matchCatalog(series, "", "", builtin, nil) {
			found[c.FaultID] = c
		}
		for _, id := range ids {
			c, ok := found[id]
			switch {
			case !ok:
				t.Errorf("series %s: fault %s names it and was not found", series, id)
			case c.Conflict || c.Basis != audit.CaptureMatchSeries || c.Source != "builtin" || !faultlib.ValidImpact(c.Impact):
				t.Errorf("series %s: fault %s found as %+v, want a plain series match of a built-in fault with a valid impact", series, id, c)
			}
		}
		if len(found) != len(ids) {
			t.Errorf("series %s: %d candidates for %d faults", series, len(found), len(ids))
		}
		// An incident of that series becomes a proposal the store accepts, whatever the series.
		js := fmt.Sprintf(`{"incident_id":"plr_p","triage":{"run_id":"plr_p","playbook":%q},"incident_record":{"incident_id":"inc_p","entry_run_id":"plr_p","series_id":%q,"origin":"real","status":"resolved","target_key":"prod"}}`, series, series)
		res, err := buildCapture(narr(t, js), builtin, nil, "", time.Now())
		if err != nil || res.Capture.Status != audit.CaptureProposed {
			t.Errorf("series %s: %v, status %q, want a proposal", series, err, res.Capture.Status)
			continue
		}
		if err := res.Capture.Validate(); err != nil {
			t.Errorf("series %s: the store would refuse the capture: %v", series, err)
		}
	}
}

// ── 6. which cert says what a fault produces ──────────────────────────────

func TestCertClasses_TheNewestCertDecidesWhateverOrderTheyComeInAndATieIsNotGuessed(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	withModel := func(c audit.FaultStabilityCert, m string) audit.FaultStabilityCert { c.DiagnosisModel = m; return c }
	forward := func(certs ...audit.FaultStabilityCert) map[string]string { return certClasses(certs) }
	backward := func(certs ...audit.FaultStabilityCert) map[string]string {
		rev := make([]audit.FaultStabilityCert, len(certs))
		for i, c := range certs {
			rev[len(certs)-1-i] = c
		}
		return certClasses(rev)
	}

	// Certs by different diagnosis models: the newest decides, whichever model made it.
	older := withModel(certOf("f", "bloat", t0), "model-a")
	newer := withModel(certOf("f", "dropped-table", t0.Add(time.Hour)), "model-b")
	for name, got := range map[string]map[string]string{"forward": forward(older, newer), "backward": backward(older, newer)} {
		if got["f"] != "dropped-table" {
			t.Errorf("%s: %v, want the newer model's class", name, got)
		}
	}
	// A newer cert that says UNKNOWN is the latest word: the fault has no class now, not the old one.
	for name, got := range map[string]map[string]string{"forward": forward(certOf("g", "bloat", t0), certOf("g", "UNKNOWN", t0.Add(time.Hour))),
		"backward": backward(certOf("g", "bloat", t0), certOf("g", "UNKNOWN", t0.Add(time.Hour)))} {
		if _, has := got["g"]; has {
			t.Errorf("%s: %v, want no class for g", name, got)
		}
	}
	// Certs of one moment that agree give that class, in either case; ones that disagree give none, in either order: a tie is not
	// guessed, because the answer would then depend on the order the gateway happened to list them in.
	same := []audit.FaultStabilityCert{withModel(certOf("h", "Dropped-Table", t0), "a"), withModel(certOf("h", "dropped-table", t0), "b")}
	if got := certClasses(same); !strings.EqualFold(got["h"], "dropped-table") {
		t.Errorf("certs of one moment that agree: %v", got)
	}
	tie := []audit.FaultStabilityCert{withModel(certOf("i", "bloat", t0), "a"), withModel(certOf("i", "dropped-table", t0), "b")}
	tieUnknown := []audit.FaultStabilityCert{withModel(certOf("j", "bloat", t0), "a"), withModel(certOf("j", "UNKNOWN", t0), "b")}
	for name, got := range map[string]map[string]string{"forward": forward(tie...), "backward": backward(tie...),
		"unknown forward": forward(tieUnknown...), "unknown backward": backward(tieUnknown...)} {
		if c, has := got["i"]; has {
			t.Errorf("%s: disagreeing certs of one moment gave %q, want no class", name, c)
		}
		if c, has := got["j"]; has {
			t.Errorf("%s: a real class and UNKNOWN of one moment gave %q, want no class", name, c)
		}
	}
	// And a fault with no cert has none.
	if got := certClasses(nil); len(got) != 0 {
		t.Errorf("no certs: %v", got)
	}
}
