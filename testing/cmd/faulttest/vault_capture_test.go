package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// narr builds an incident narrative the way the gateway sends it, from JSON, so the decode is exercised with the build.
func narr(t *testing.T, js string) *incidentNarrative {
	t.Helper()
	var n incidentNarrative
	if err := json.Unmarshal([]byte(js), &n); err != nil {
		t.Fatalf("narrative: %v", err)
	}
	return &n
}

const pitrNarrative = `{
 "incident_id":"plr_c1","started_at":"2026-12-01T03:00:00Z",
 "triage":{"run_id":"plr_c1","playbook":"pbs_pgbackrest_pitr_triage",
   "usage":{"model_name":"claude-haiku-4-5","model_vendor":"anthropic","agent_build":"v0.37.0-a","usage_reported":true,"llm_calls":2,"input_tokens":900,"output_tokens":100},
   "diagnostic_report":{"hypotheses":[{"rank":1,"text":"a table was dropped","confidence":0.9,"evidence":"relation \"pitr_orders\" does not exist","is_primary":true}]},
   "objective_evidence_confirmed":["backup_stale"]},
 "remediation":{"run_id":"plr_c1r","playbook":"pbs_pgbackrest_pitr_remediate","outcome":"resolved",
   "usage":{"model_name":"claude-sonnet-5-5","agent_build":"v0.37.0-b","usage_reported":true}},
 "incident_record":{"incident_id":"inc_c1","entry_run_id":"plr_c1","series_id":"pbs_pgbackrest_pitr_triage","origin":"real","status":"resolved",
   "attribution":"dropped-table","target_key":"prod"},
 "recovery_decisions":[{"at":"2026-12-01T03:10:00Z","event_id":"e1","decision":{"stage":"execution","decision":"proceed","recovery_target":"time=2026-12-01T02:57:00Z"}}]
}`

func cat(fs ...faultlib.Failure) *faultlib.Catalog { return &faultlib.Catalog{Failures: fs} }

func fault(id, series, impact string) faultlib.Failure {
	// Like every fault in the real catalog, it says what diagnosis it expects: that is what a replay of a capture is judged by.
	return faultlib.Failure{ID: id, Name: id + " name", Impact: impact, DiagnosisPlaybookSeriesID: series, Source: "builtin",
		Evaluation: faultlib.EvalSpec{ExpectedDiagnosis: faultlib.DiagnosisSpec{Category: "cat_" + id}}}
}

func certOf(fault, class string, at time.Time) audit.FaultStabilityCert {
	return audit.FaultStabilityCert{FaultID: fault, PrimaryAttribution: class, TestedAt: at}
}

func TestMatchCatalog_RanksBySeriesAndClassAndRulesOutWhatCannotBeTheShape(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	c := cat(
		fault("f-b-series", "pbs_x", "data"), fault("f-a-class", "pbs_x", "config"), fault("f-c-conflict", "pbs_x", "host"),
		fault("f-d-unknown", "pbs_x", "runtime"), fault("f-other-series", "pbs_y", "data"),
	)
	certs := []audit.FaultStabilityCert{
		certOf("f-a-class", "Dropped-Table", t0), // the same class, in another case
		certOf("f-c-conflict", "bloat", t0),
		certOf("f-d-unknown", "UNKNOWN", t0), // the classifier could not tell: no class
	}
	got := matchCatalog("pbs_x", "dropped-table", "", c, certs)
	var ids []string
	for _, g := range got {
		ids = append(ids, g.FaultID)
	}
	if want := "f-a-class,f-b-series,f-d-unknown,f-c-conflict"; strings.Join(ids, ",") != want {
		t.Fatalf("order = %v, want %s (class match, then series only by id, a conflict last, other series never)", ids, want)
	}
	if got[0].Basis != audit.CaptureMatchSeriesClass || got[0].Impact != "config" {
		t.Errorf("first = %+v, want series+class and its own impact", got[0])
	}
	if got[1].Basis != audit.CaptureMatchSeries || got[2].Basis != audit.CaptureMatchSeries {
		t.Errorf("no class on record is a series match: %+v %+v", got[1], got[2])
	}
	if !got[3].Conflict || got[3].Basis != "" || !strings.Contains(got[3].Why, `"bloat"`) {
		t.Errorf("a different certified class is a conflict that says why: %+v", got[3])
	}
}

func TestMatchCatalog_TheNewestCertSaysWhatAFaultProduces(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	certs := []audit.FaultStabilityCert{certOf("f", "bloat", t0), certOf("f", "dropped-table", t0.Add(24*time.Hour)), certOf("f", "UNKNOWN", t0.Add(-time.Hour))}
	if got := matchCatalog("pbs_x", "dropped-table", "", cat(fault("f", "pbs_x", "data")), certs); len(got) != 1 || got[0].Basis != audit.CaptureMatchSeriesClass {
		t.Errorf("the newest cert (dropped-table) must decide: %+v", got)
	}
	// An incident with no class, or an unknown one, has nothing to compare: series only, never a conflict.
	for _, cls := range []string{"", "UNKNOWN", "  "} {
		got := matchCatalog("pbs_x", cls, "", cat(fault("f", "pbs_x", "data")), certs)
		if len(got) != 1 || got[0].Conflict || got[0].Basis != audit.CaptureMatchSeries {
			t.Errorf("incident class %q: %+v, want a series match", cls, got)
		}
	}
	if got := matchCatalog("", "x", "", cat(fault("f", "", "data")), nil); got != nil {
		t.Errorf("an incident with no entry series matches nothing: %+v", got)
	}
	if got := matchCatalog("pbs_x", "x", "", nil, nil); got != nil {
		t.Errorf("no catalog: %+v", got)
	}
}

func TestMatchCatalog_AFaultThatRestoresToAnLSNCannotReplayAnIncidentRecoveredToATime(t *testing.T) {
	timeFault, lsnFault := fault("f-time", "pbs_pitr", "data"), fault("f-lsn", "pbs_pitr", "data")
	timeFault.PITR, lsnFault.PITR = &faultlib.PITRSpec{TargetType: "time"}, &faultlib.PITRSpec{TargetType: "lsn"}
	plain := fault("f-nopitr", "pbs_pitr", "data") // a fault that says nothing about a target is not ruled out
	c := cat(lsnFault, timeFault, plain)
	for target, want := range map[string]string{"time=2026-12-01T02:57:00Z": "f-lsn", "lsn=0/3000060": "f-time"} {
		var ruledOut []string
		for _, g := range matchCatalog("pbs_pitr", "", target, c, nil) {
			if g.Conflict {
				ruledOut = append(ruledOut, g.FaultID)
				if !strings.Contains(g.Why, "target") {
					t.Errorf("%s: ruled out without saying why: %+v", target, g)
				}
			}
		}
		if len(ruledOut) != 1 || ruledOut[0] != want {
			t.Errorf("recovery target %s rules out %v, want only %s", target, ruledOut, want)
		}
	}
	for _, target := range []string{"", "garbage", "xid=5"} {
		for _, g := range matchCatalog("pbs_pitr", "", target, c, nil) {
			if g.Conflict {
				t.Errorf("recovery target %q must rule nothing out: %+v", target, g)
			}
		}
	}
}

func TestBuildCapture_AProposalPointsAtTheFaultAndCarriesWhatTheRecordShows(t *testing.T) {
	c := cat(fault("db-dropped", "pbs_pgbackrest_pitr_triage", "data"))
	certs := []audit.FaultStabilityCert{certOf("db-dropped", "dropped-table", time.Now())}
	res, err := buildCapture(narr(t, pitrNarrative), c, certs, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.Status != audit.CaptureProposed || cp.BasedOn != "db-dropped" || cp.MatchBasis != audit.CaptureMatchSeriesClass || cp.FaultImpact != "data" {
		t.Fatalf("capture = %+v", cp)
	}
	if cp.EntryRunID != "plr_c1" || cp.IncidentID != "inc_c1" || cp.TargetKey != "prod" || cp.Attribution != "dropped-table" || cp.Origin != "real" {
		t.Errorf("the incident's own fields were not carried: %+v", cp)
	}
	if cp.Parameters["recovery_target"] != "time=2026-12-01T02:57:00Z" || len(cp.Parameters) != 1 {
		t.Errorf("parameters = %v, want only the recovery target the record shows", cp.Parameters)
	}
	if len(cp.Hops) != 2 || cp.Hops[0].ModelName != "claude-haiku-4-5" || cp.Hops[0].AgentBuild != "v0.37.0-a" || !cp.Hops[0].UsageReported ||
		cp.Hops[1].RunID != "plr_c1r" || cp.Hops[1].ModelName != "claude-sonnet-5-5" || cp.Hops[1].SeriesID != "pbs_pgbackrest_pitr_remediate" {
		t.Errorf("hops = %+v, want each run with what ran it", cp.Hops)
	}
	if len(cp.Evidence) != 2 || !strings.Contains(cp.Evidence[0], `relation "pitr_orders" does not exist`) || !strings.Contains(cp.Evidence[1], "backup_stale") {
		t.Errorf("evidence = %v", cp.Evidence)
	}
	if !strings.Contains(cp.Fidelity, "not reproduced") {
		t.Errorf("a proposal says what a replay will not reproduce: %q", cp.Fidelity)
	}
	// The one note is that no bundle was taken: the fixture has none, and saying so is the point.
	if res.Chosen == nil || res.Chosen.FaultID != "db-dropped" || len(res.Others) != 0 ||
		len(res.Notes) != 1 || !strings.Contains(res.Notes[0], "no diagnostic bundle") || !strings.Contains(res.Notes[0], "HELPDESK_AUTO_INCIDENT_BUNDLE") {
		t.Errorf("chosen %+v others %+v notes %v", res.Chosen, res.Others, res.Notes)
	}
	if cp.BundlePath != "" || cp.DraftPlaybookID != "" {
		t.Errorf("pointers invented for an incident with none: %q %q", cp.BundlePath, cp.DraftPlaybookID)
	}
	// What the engine builds, the store accepts: the contract between the two.
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse what the engine built: %v", err)
	}
}

func TestBuildCapture_CarriesTheBundleAndDraftPointersAndNothingFromInside(t *testing.T) {
	c := cat(fault("db-dropped", "pbs_pgbackrest_pitr_triage", "data"))
	certs := []audit.FaultStabilityCert{certOf("db-dropped", "dropped-table", time.Now())}
	n := narr(t, pitrNarrative)
	n.IncidentRecord.BundlePath = "/var/incidents/incident-x.tar.gz"
	n.IncidentRecord.DraftPlaybookID = "pb_draft01"
	res, err := buildCapture(n, c, certs, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.BundlePath != "/var/incidents/incident-x.tar.gz" || cp.DraftPlaybookID != "pb_draft01" {
		t.Errorf("pointers = %q %q", cp.BundlePath, cp.DraftPlaybookID)
	}
	for _, note := range res.Notes {
		if strings.Contains(note, "no diagnostic bundle") {
			t.Errorf("a capture with a bundle says there is none: %q", note)
		}
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
	var out strings.Builder
	renderCapture(&out, res)
	for _, want := range []string{"Diagnostic bundle: /var/incidents/incident-x.tar.gz", "its contents are not part of the capture", "Playbook draft from this incident: pb_draft01"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the render lacks %q:\n%s", want, out.String())
		}
	}
	// Control: with none taken the render says so, and shows no draft line.
	bare, err := buildCapture(narr(t, pitrNarrative), c, certs, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	renderCapture(&out, bare)
	if !strings.Contains(out.String(), "Diagnostic bundle: none taken") || strings.Contains(out.String(), "Playbook draft from") {
		t.Errorf("the render for an incident with no bundle:\n%s", out.String())
	}
}

func TestBuildCapture_NoMatchIsKeptWithTheReason(t *testing.T) {
	// No fault names the series.
	res, err := buildCapture(narr(t, pitrNarrative), cat(fault("other", "pbs_y", "data")), nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.Status != audit.CaptureNoMatch || cp.BasedOn != "" || cp.FaultImpact != "" || cp.MatchBasis != "" || !strings.Contains(cp.Reason, "pbs_pgbackrest_pitr_triage") {
		t.Errorf("capture = %+v", cp)
	}
	if len(cp.Evidence) == 0 || len(cp.Hops) != 2 {
		t.Errorf("a record that matches nothing still keeps what it rests on: %+v", cp)
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse a no_match the engine built: %v", err)
	}
	// Every fault of the series is ruled out: the reason names each, and they are listed.
	f := fault("only-bloat", "pbs_pgbackrest_pitr_triage", "data")
	res, _ = buildCapture(narr(t, pitrNarrative), cat(f), []audit.FaultStabilityCert{certOf("only-bloat", "bloat", time.Now())}, "", time.Now())
	if res.Capture.Status != audit.CaptureNoMatch || !strings.Contains(res.Capture.Reason, "only-bloat") || !strings.Contains(res.Capture.Reason, `"bloat"`) ||
		len(res.Others) != 1 || !res.Others[0].Conflict {
		t.Errorf("all ruled out: %+v others %+v", res.Capture, res.Others)
	}
	if err := res.Capture.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

func TestBuildCapture_NotReproducibleIsAPersonsWordAndMatchesNothing(t *testing.T) {
	c := cat(fault("db-dropped", "pbs_pgbackrest_pitr_triage", "data")) // a fault that would have matched
	res, err := buildCapture(narr(t, pitrNarrative), c, nil, "the host lost power", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.Status != audit.CaptureNotReproducible || cp.Reason != "the host lost power" || cp.BasedOn != "" || cp.FaultImpact != "" || cp.MatchBasis != "" || res.Chosen != nil {
		t.Errorf("capture = %+v chosen %+v: a declared failure is not matched", cp, res.Chosen)
	}
	if cp.Parameters != nil || len(cp.Hops) != 2 || len(cp.Evidence) == 0 {
		t.Errorf("it keeps what it rests on and invents nothing: %+v", cp)
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

func TestBuildCapture_OnlyVerifiedEvidenceIsQuotedAndNothingThatLooksLikeACredential(t *testing.T) {
	js := strings.Replace(pitrNarrative, `"objective_evidence_confirmed":["backup_stale"]`,
		`"unverified_evidence":["relation \"pitr_orders\" does not exist"],"objective_evidence_confirmed":["backup_stale","connected as postgres://app:s3cret@db1/orders"]`, 1)
	res, err := buildCapture(narr(t, js), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Capture.Evidence) != 1 || !strings.Contains(res.Capture.Evidence[0], "backup_stale") {
		t.Errorf("evidence = %v, want only the confirmed signal: the quote was flagged unverified and the other looks like a DSN", res.Capture.Evidence)
	}
	all := strings.Join(res.Notes, "\n")
	if !strings.Contains(all, "flagged it as not found in any tool output") || !strings.Contains(all, "connection string") {
		t.Errorf("what was left out must be said: %v", res.Notes)
	}
	if strings.Contains(strings.Join(res.Capture.Evidence, " "), "s3cret") {
		t.Error("a credential reached the capture")
	}
	if err := res.Capture.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

func TestBuildCapture_EvidenceIsBoundedAndClippedToWhatTheStoreAccepts(t *testing.T) {
	signals := make([]string, 30)
	for i := range signals {
		signals[i] = fmt.Sprintf("signal_%02d", i)
	}
	sig, _ := json.Marshal(signals)
	long := strings.Repeat("y", 900)
	js := strings.Replace(pitrNarrative, `"objective_evidence_confirmed":["backup_stale"]`, `"objective_evidence_confirmed":`+string(sig), 1)
	js = strings.Replace(js, `relation \"pitr_orders\" does not exist`, long, 1)
	res, err := buildCapture(narr(t, js), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Capture.Evidence) != audit.MaxCaptureEvidence {
		t.Errorf("%d quotes, want the first %d", len(res.Capture.Evidence), audit.MaxCaptureEvidence)
	}
	if !strings.Contains(strings.Join(res.Notes, " "), "kept the first") {
		t.Errorf("a cut must be said: %v", res.Notes)
	}
	if first := res.Capture.Evidence[0]; len([]rune(first)) > audit.MaxCaptureEvidenceLen || !strings.HasSuffix(first, "...") {
		t.Errorf("a long quote must be clipped under the store's limit: %d characters", len([]rune(first)))
	}
	if err := res.Capture.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

func TestBuildCapture_SaysWhatItCouldNotCompareAndWhatKindOfIncidentThisIs(t *testing.T) {
	// No cert says what class the fault produces: matched on the series, and it says so.
	res, _ := buildCapture(narr(t, pitrNarrative), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if res.Capture.MatchBasis != audit.CaptureMatchSeries || !strings.Contains(strings.Join(res.Notes, " "), "no cert says") {
		t.Errorf("basis %q notes %v", res.Capture.MatchBasis, res.Notes)
	}
	// Two faults that match equally: one is taken, the other listed, and the note says the reviewer chooses.
	res, _ = buildCapture(narr(t, pitrNarrative), cat(fault("f-b", "pbs_pgbackrest_pitr_triage", "data"), fault("f-a", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if res.Capture.BasedOn != "f-a" || len(res.Others) != 1 || res.Others[0].FaultID != "f-b" || !strings.Contains(strings.Join(res.Notes, " "), "the reviewer chooses") {
		t.Errorf("based on %q others %+v notes %v", res.Capture.BasedOn, res.Others, res.Notes)
	}
	// A test run's own incident, an unresolved one and one with no record are each said.
	js := strings.Replace(strings.Replace(pitrNarrative, `"origin":"real"`, `"origin":"faulttest"`, 1), `"status":"resolved"`, `"status":"open"`, 1)
	res, _ = buildCapture(narr(t, js), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if all := strings.Join(res.Notes, " "); !strings.Contains(all, "origin faulttest") || !strings.Contains(all, `"open"`) {
		t.Errorf("notes = %v", res.Notes)
	}
	bare := strings.Replace(pitrNarrative, `"incident_record":{"incident_id":"inc_c1","entry_run_id":"plr_c1","series_id":"pbs_pgbackrest_pitr_triage","origin":"real","status":"resolved",
   "attribution":"dropped-table","target_key":"prod"},`, ``, 1)
	res, err := buildCapture(narr(t, bare), cat(fault("f", "pbs_pgbackrest_pitr_triage", "data")), nil, "", time.Now())
	if err != nil || res.Capture.Status != audit.CaptureProposed || !strings.Contains(strings.Join(res.Notes, " "), "no incident record") {
		t.Errorf("an incident with no record: %v %+v %v", err, res.Capture, res.Notes)
	}
	if _, err := buildCapture(&incidentNarrative{}, nil, nil, "", time.Now()); err == nil {
		t.Error("an incident with no entry run cannot be captured")
	}
}

// The design's own test of this slice: the recorded PITR incidents are captured against the REAL built-in catalog, and the proposal
// points at the existing dropped-table fault and says what it could not tell.
func TestBuildCapture_APITRIncidentPointsAtTheBuiltInDroppedTableFault(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	res, err := buildCapture(narr(t, pitrNarrative), builtin, nil, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	cp := res.Capture
	if cp.Status != audit.CaptureProposed || cp.BasedOn != "db-pitr-dropped-table" || cp.FaultImpact != "data" {
		t.Fatalf("capture = %+v, want a proposal based on db-pitr-dropped-table (impact data)", cp)
	}
	// The time target rules out the two LSN variants, and the three deployment variants stay as the reviewer's choice.
	ruledOut, equal := map[string]bool{}, map[string]bool{}
	for _, o := range res.Others {
		if o.Conflict {
			ruledOut[o.FaultID] = true
		} else {
			equal[o.FaultID] = true
		}
	}
	for _, id := range []string{"db-pitr-dropped-table-lsn", "db-pitr-dropped-table-vm-lsn"} {
		if !ruledOut[id] {
			t.Errorf("%s restores to an LSN and cannot replay a time recovery: ruled out %v", id, ruledOut)
		}
	}
	for _, id := range []string{"db-pitr-dropped-table-k8s", "db-pitr-dropped-table-vm"} {
		if !equal[id] {
			t.Errorf("%s is a deployment variant the record cannot rule out: others %v", id, equal)
		}
	}
	if !strings.Contains(strings.Join(res.Notes, " "), "where the database runs") {
		t.Errorf("the ambiguity between deployments must be said: %v", res.Notes)
	}
	// A recovery to an LSN points at an LSN fault instead.
	lsn := strings.Replace(pitrNarrative, "time=2026-12-01T02:57:00Z", "lsn=0/3000060", 1)
	res, _ = buildCapture(narr(t, lsn), builtin, nil, "", time.Now())
	if res.Capture.BasedOn != "db-pitr-dropped-table-lsn" {
		t.Errorf("an LSN recovery is based on %q, want db-pitr-dropped-table-lsn", res.Capture.BasedOn)
	}
	if err := cp.Validate(); err != nil {
		t.Errorf("the store would refuse it: %v", err)
	}
}

// ── the commands, against a fake gateway ──────────────────────────────────

type fakeGateway struct {
	mu       sync.Mutex
	calls    []string
	bodies   []string
	users    []string
	certCode int // 0 means 200
	saved    audit.CapturedFault
	// capturesMissing makes the captures routes answer 404, as a gateway built before this release does.
	capturesMissing bool
}

func (g *fakeGateway) record(r *http.Request, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, r.Method+" "+r.URL.RequestURI())
	g.bodies = append(g.bodies, body)
	g.users = append(g.users, r.Header.Get("X-User"))
}

func (g *fakeGateway) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func newFakeGateway(t *testing.T) (*fakeGateway, *httptest.Server) {
	t.Helper()
	g := &fakeGateway{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		g.record(r, string(b))
		w.Header().Set("Content-Type", "application/json")
		if g.capturesMissing && strings.HasPrefix(r.URL.Path, "/api/v1/captures") {
			http.NotFound(w, r)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/incidents/"):
			w.Write([]byte(pitrNarrative)) //nolint:errcheck
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/fleet/fault-stability":
			if g.certCode != 0 {
				http.Error(w, "boom", g.certCode)
				return
			}
			w.Write([]byte(`{"certs":[]}`)) //nolint:errcheck
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/captures":
			var c audit.CapturedFault
			_ = json.Unmarshal(b, &c)
			c.CaptureID, c.ProposedBy, c.ProposedAt = "cf_test0001", r.Header.Get("X-User"), time.Now()
			c.ProposedUnverified = r.Header.Get("X-Verified") != "yes"
			g.saved = c
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(c) //nolint:errcheck
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/captures":
			json.NewEncoder(w).Encode([]audit.CapturedFault{g.saved}) //nolint:errcheck
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			json.NewEncoder(w).Encode(g.saved) //nolint:errcheck
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/approve"), r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/reject"):
			c := g.saved
			c.Status, c.ReviewedBy = audit.CaptureApproved, r.Header.Get("X-User")
			if strings.HasSuffix(r.URL.Path, "/reject") {
				c.Status = audit.CaptureRejected
			}
			json.NewEncoder(w).Encode(c) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return g, srv
}

func captureArgs(srv *httptest.Server, rest ...string) []string {
	return append([]string{"--gateway", srv.URL}, rest...)
}

func TestRunCapture_ProposesWithTheOperatorAndSaysWhatItDid(t *testing.T) {
	g, srv := newFakeGateway(t)
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--operator", "dana@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	saved, err := runCapture(&out, c, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || saved.CaptureID != "cf_test0001" || saved.BasedOn != "db-pitr-dropped-table" {
		t.Fatalf("saved = %+v", saved)
	}
	calls := g.seen()
	var post string
	for i, call := range calls {
		if call == "POST /api/v1/captures" {
			post = g.bodies[i]
			if g.users[i] != "dana@example.com" {
				t.Errorf("the proposal was sent as %q, want the operator", g.users[i])
			}
		}
	}
	if post == "" || !strings.Contains(post, `"based_on":"db-pitr-dropped-table"`) || !strings.Contains(post, `"fault_impact":"data"`) {
		t.Errorf("calls %v, body %q", calls, post)
	}
	for _, want := range []string{"PROPOSED as a replay of the catalog fault db-pitr-dropped-table", "(a replay must run on a verified clone)",
		"time=2026-12-01T02:57:00Z", "claude-haiku-4-5", "Proposed as cf_test0001 by dana@example.com", "UNVERIFIED", "vault capture approve cf_test0001"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// The live run will meet a gateway that has not been rebuilt: the routes are not there, and "gateway returned 404" alone says nothing.
func TestCaptureCommands_AGatewayThatPredatesTheCapturesAPISaysSoAndAnIdNobodyHasStaysAPlain404(t *testing.T) {
	g, srv := newFakeGateway(t)
	g.capturesMissing = true

	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--operator", "dana@example.com"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runCapture(&strings.Builder{}, c, time.Now()); err == nil ||
		!strings.Contains(err.Error(), "does not have the captures API") || !strings.Contains(err.Error(), "Rebuild and restart the gateway and the audit service") {
		t.Errorf("proposing to an older gateway: %v", err)
	}
	if err := runCapturesList(&strings.Builder{}, captureArgs(srv)); err == nil || !strings.Contains(err.Error(), "does not have the captures API") {
		t.Errorf("listing on an older gateway: %v", err)
	}
	// A dry run reads the incident and the certs, which an older gateway has: it still works, and says nothing about the API.
	d, _ := parseCaptureArgs(captureArgs(srv, "plr_c1", "--dry-run"))
	if _, err := runCapture(&strings.Builder{}, d, time.Now()); err != nil {
		t.Errorf("a dry run on an older gateway: %v", err)
	}
	// For one capture a 404 is the ordinary answer for an id nobody has, and is shown as it is.
	if err := runCapturesShow(&strings.Builder{}, captureArgs(srv, "cf_nobody00")); err == nil || strings.Contains(err.Error(), "does not have the captures API") ||
		!strings.Contains(err.Error(), "404") {
		t.Errorf("show of an unknown id: %v, want the plain 404", err)
	}
	// And any other failure is left as it is.
	if err := capturesAPIMissing(nil); err != nil {
		t.Error("no error must stay no error")
	}
	if err := capturesAPIMissing(http.ErrServerClosed); err != http.ErrServerClosed {
		t.Errorf("an unrelated error was rewritten: %v", err)
	}
}

// Found on the live run: a capture with no --operator was told "a note has a named author". The helper is shared by notes, captures
// and postmortem follow-ups, so what it says must be true of each.
func TestRequireOperator_SaysWhatNeedsAPersonAndNeverAnotherActsWords(t *testing.T) {
	for _, what := range []string{"a capture", "a decision on a capture", "recording a note", "filing a follow-up"} {
		err := requireOperator(&HarnessConfig{}, what)
		if err == nil || !strings.HasPrefix(err.Error(), what+" needs --operator (or HELPDESK_OPERATOR)") {
			t.Errorf("%s: %v, want it to name the act and the flag", what, err)
			continue
		}
		if !strings.Contains(what, "note") && strings.Contains(err.Error(), "note") {
			t.Errorf("%s: the message talks about a note: %v", what, err)
		}
	}
	whole := &HarnessConfig{}
	whole.OperatorID = "dana@example.com"
	if err := requireOperator(whole, "a capture"); err != nil {
		t.Errorf("a whole operator: %v", err)
	}
}

func TestRunCapture_ADryRunSendsNothingAndNeedsNoOperator(t *testing.T) {
	g, srv := newFakeGateway(t)
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--dry-run"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if saved, err := runCapture(&out, c, time.Now()); err != nil || saved != nil {
		t.Fatalf("dry run: %+v, %v", saved, err)
	}
	for _, call := range g.seen() {
		if strings.HasPrefix(call, "POST") {
			t.Errorf("a dry run sent %s", call)
		}
	}
	if !strings.Contains(out.String(), "Dry run: nothing was sent.") {
		t.Errorf("a dry run says so:\n%s", out.String())
	}
}

func TestRunCapture_WithNoWholeOperatorNothingIsReadOrSent(t *testing.T) {
	for _, op := range []string{"", "dana@", "dana example"} {
		g, srv := newFakeGateway(t)
		args := captureArgs(srv, "plr_c1")
		if op != "" {
			args = append(args, "--operator", op)
		}
		c, err := parseCaptureArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		c.cfg.OperatorID = op // the environment may carry one; this is the case under test
		if _, err := runCapture(io.Discard, c, time.Now()); err == nil || !strings.Contains(err.Error(), "operator") {
			t.Errorf("operator %q: %v, want a refusal naming --operator", op, err)
		}
		if calls := g.seen(); len(calls) != 0 {
			t.Errorf("operator %q: %d request(s) made before the refusal: %v", op, len(calls), calls)
		}
	}
}

func TestRunCapture_CertsThatCannotBeReadAreSaidAndTheCaptureStillMade(t *testing.T) {
	g, srv := newFakeGateway(t)
	g.certCode = http.StatusInternalServerError
	c, _ := parseCaptureArgs(captureArgs(srv, "plr_c1", "--dry-run"))
	var out strings.Builder
	if _, err := runCapture(&out, c, time.Now()); err != nil {
		t.Fatalf("a cert listing that fails must not fail the capture: %v", err)
	}
	if !strings.Contains(out.String(), "the certs could not be read") || !strings.Contains(out.String(), "PROPOSED") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRunCapture_NotReproducibleIsSentAsThePersonsReason(t *testing.T) {
	g, srv := newFakeGateway(t)
	c, err := parseCaptureArgs(captureArgs(srv, "plr_c1", "--operator", "dana@example.com", "--not-reproducible", "the host lost power"))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if _, err := runCapture(&out, c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if g.saved.Status != audit.CaptureNotReproducible || g.saved.Reason != "the host lost power" || g.saved.BasedOn != "" {
		t.Errorf("sent %+v", g.saved)
	}
	if !strings.Contains(out.String(), "NOT REPRODUCIBLE, as you say") {
		t.Errorf("output:\n%s", out.String())
	}
}

// One command with subcommands: a word is a subcommand, a run or a flag first is the proposal, and a word that is neither is not
// guessed at (a misspelled subcommand is an error about a run id, never a proposal of something).
func TestCaptureSubcommand_RoutesTheWordsAndLeavesTheRestToTheProposal(t *testing.T) {
	for _, sub := range []string{"list", "show", "approve", "reject"} {
		got, rest, ok := captureSubcommand([]string{sub, "cf_1", "--note", "x"})
		if !ok || got != sub || len(rest) != 3 || rest[0] != "cf_1" {
			t.Errorf("%s: %q %v %v", sub, got, rest, ok)
		}
	}
	for _, args := range [][]string{nil, {}, {"plr_abc"}, {"--dry-run", "plr_abc"}, {"--gateway", "http://x", "plr_abc"}, {"lst"}, {"approved", "cf_1"}, {"LIST"}} {
		if sub, rest, ok := captureSubcommand(args); ok || sub != "" || len(rest) != len(args) {
			t.Errorf("%v routed to subcommand %q (%v): only the four words are subcommands", args, sub, rest)
		}
	}
	// A misspelled subcommand reaches the proposal's own parse and is refused as what it is: not a run.
	_, srv := newFakeGateway(t)
	_, rest, _ := captureSubcommand([]string{"lst"})
	if _, err := parseCaptureArgs(append(rest, "--gateway", srv.URL)); err == nil || !strings.Contains(err.Error(), "list [--status") {
		t.Errorf("a misspelled subcommand: %v, want the usage, which lists the subcommands", err)
	}
}

func TestParseCaptureArgs_RefusesWhatIsNotARunAndAnEmptyReason(t *testing.T) {
	_, srv := newFakeGateway(t)
	for name, args := range map[string][]string{
		"no run":              captureArgs(srv),
		"not a run id":        captureArgs(srv, "inc_abc"),
		"two runs":            captureArgs(srv, "plr_a", "plr_b"),
		"an empty reason":     captureArgs(srv, "plr_a", "--not-reproducible", "  "),
		"flags after the run": nil,
	} {
		if args == nil {
			continue
		}
		if _, err := parseCaptureArgs(args); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if c, err := parseCaptureArgs(captureArgs(srv, "--dry-run", "plr_a")); err != nil || c.runID != "plr_a" || !c.dryRun {
		t.Errorf("flags before the run: %+v, %v", c, err)
	}
}

func TestCaptures_ListShowAndDecideSpeakTheGatewaysRoutes(t *testing.T) {
	g, srv := newFakeGateway(t)
	g.saved = audit.CapturedFault{CaptureID: "cf_test0001", EntryRunID: "plr_c1", Status: audit.CaptureProposed, BasedOn: "db-pitr-dropped-table",
		MatchBasis: audit.CaptureMatchSeries, FaultImpact: "data", ProposedBy: "dana@example.com", ProposedAt: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC),
		Hops: []audit.CaptureHop{{RunID: "plr_c1", ModelName: "claude-haiku-4-5", AgentBuild: "v0.37.0-a"}}, Fidelity: captureFidelity}

	var out strings.Builder
	if err := runCapturesList(&out, captureArgs(srv, "--status", "proposed", "--based-on", "db-pitr-dropped-table")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cf_test0001") || !strings.Contains(out.String(), "dana@example.com") {
		t.Errorf("list:\n%s", out.String())
	}
	if last := g.seen()[len(g.seen())-1]; !strings.Contains(last, "status=proposed") || !strings.Contains(last, "based_on=db-pitr-dropped-table") {
		t.Errorf("the filters did not reach the gateway: %s", last)
	}

	out.Reset()
	if err := runCapturesShow(&out, captureArgs(srv, "cf_test0001")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cf_test0001: PROPOSED", "db-pitr-dropped-table", "Proposed", "by dana@example.com"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("show lacks %q:\n%s", want, out.String())
		}
	}

	// Deciding: a whole operator is needed first, and a rejection needs a reason, each before anything is sent.
	before := len(g.seen())
	if err := runCapturesDecide(io.Discard, "approve", captureArgs(srv, "cf_test0001")); err == nil {
		t.Error("an approval with no operator was accepted")
	}
	if err := runCapturesDecide(io.Discard, "reject", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com")); err == nil || !strings.Contains(err.Error(), "says why") {
		t.Errorf("a rejection with no note: %v", err)
	}
	if err := runCapturesShow(io.Discard, captureArgs(srv, "plr_c1")); err == nil {
		t.Error("show of something that is not a capture id was accepted")
	}
	if n := len(g.seen()); n != before {
		t.Errorf("%d request(s) sent by refused commands", n-before)
	}
	out.Reset()
	if err := runCapturesDecide(&out, "approve", captureArgs(srv, "cf_test0001", "--operator", "lead@example.com", "--note", "same shape")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "cf_test0001 is now approved, decided by lead@example.com.") {
		t.Errorf("approve:\n%s", out.String())
	}
	if last := g.seen()[len(g.seen())-1]; last != "POST /api/v1/captures/cf_test0001/approve" {
		t.Errorf("last call %s", last)
	}
	if body := g.bodies[len(g.bodies)-1]; !strings.Contains(body, `"note":"same shape"`) {
		t.Errorf("the note did not reach the gateway: %s", body)
	}
}

func TestRenderCapture_ARuledOutFaultIsListedWithItsReasonAndAMixedHopIsMarked(t *testing.T) {
	res := &captureResult{
		Capture: audit.CapturedFault{EntryRunID: "plr_x", Status: audit.CaptureProposed, BasedOn: "f-a", MatchBasis: audit.CaptureMatchSeries, FaultImpact: "runtime",
			Hops: []audit.CaptureHop{{RunID: "plr_x", SeriesID: "pbs_x"}, {RunID: "plr_y", ModelName: "m", AgentBuild: "b", MixedModels: true}}, Fidelity: "f"},
		Chosen: &captureCandidate{FaultID: "f-a"},
		Others: []captureCandidate{{FaultID: "f-b", Conflict: true, Why: "it restores to an lsn target"}, {FaultID: "f-c", Basis: audit.CaptureMatchSeries}},
	}
	var out strings.Builder
	renderCapture(&out, res)
	for _, want := range []string{"f-b: ruled out, it restores to an lsn target", "f-c: matched as well", "no model on record", "m b [MIXED]"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("render lacks %q:\n%s", want, out.String())
		}
	}
	// A runtime fault needs no clone, and the render does not say it does.
	if strings.Contains(out.String(), "verified clone") {
		t.Errorf("a runtime fault was said to need a clone:\n%s", out.String())
	}
}
