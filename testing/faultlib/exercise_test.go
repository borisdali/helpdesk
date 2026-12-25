package faultlib

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// fakeRuns serves playbook runs the way auditd does (and the gateway's proxy of it): one run by id, and the runs started from a
// prior run.
type fakeRuns struct {
	mu       sync.Mutex
	runs     map[string]RunInfo
	children map[string]string // prior run id -> the run started from it
	reads    map[string]int
	// finishAfter: a run reads as unfinished until it has been read this many times.
	finishAfter map[string]int
	auth        []string
	paths       []string
}

func newFakeRuns() *fakeRuns {
	return &fakeRuns{runs: map[string]RunInfo{}, children: map[string]string{}, reads: map[string]int{}, finishAfter: map[string]int{}}
}

func (f *fakeRuns) add(prior, id, series string, took time.Duration, outcome string) {
	start := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	r := RunInfo{RunID: id, SeriesID: series, Outcome: outcome, StartedAt: start}
	if took > 0 {
		r.CompletedAt = start.Add(took)
	}
	f.runs[id] = r
	if prior != "" {
		f.children[prior] = id
	}
}

func (f *fakeRuns) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeRuns) handler() http.HandlerFunc {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.paths = append(f.paths, r.URL.Path)
		path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api"), "/v1/fleet/playbook-runs")
		switch {
		case path == "" && r.URL.Query().Get("prior_run_id") != "":
			var runs []map[string]string
			if c := f.children[r.URL.Query().Get("prior_run_id")]; c != "" {
				runs = append(runs, map[string]string{"run_id": c})
			}
			json.NewEncoder(w).Encode(map[string]any{"runs": runs}) //nolint:errcheck
		case strings.HasPrefix(path, "/"):
			id := strings.TrimPrefix(path, "/")
			run, ok := f.runs[id]
			if !ok {
				http.NotFound(w, r)
				return
			}
			f.reads[id]++
			if f.reads[id] <= f.finishAfter[id] {
				run.CompletedAt = time.Time{}
			}
			json.NewEncoder(w).Encode(run) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	})
}

func writeInfraFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "infra.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func fastClient(url string) ExerciseClient {
	return ExerciseClient{AuditURL: url, APIKey: "k", FinishWait: 300 * time.Millisecond, PollEvery: 10 * time.Millisecond}
}

func TestChainHops_TheRemediationRunsThatFollowedTheEntryRun_EachTimedByItsOwnFinish(t *testing.T) {
	f := newFakeRuns()
	f.add("", "plr_entry", "pbs_triage", 5*time.Second, "gate_pending") // the triage that reached the gate: not a hop
	f.add("plr_entry", "plr_one", "pbs_pgbackrest_health_triage", 11*time.Second, "transitioned")
	f.add("plr_one", "plr_two", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")
	srv := f.server(t)

	hops := fastClient(srv.URL).ChainHops(context.Background(), "plr_entry")
	if len(hops) != 2 {
		t.Fatalf("%d hops, want the 2 that followed the entry run: %+v", len(hops), hops)
	}
	if h := hops[0]; h.RunID != "plr_one" || h.SeriesID != "pbs_pgbackrest_health_triage" || h.DurationSeconds != 11 || h.Outcome != "transitioned" {
		t.Errorf("first hop = %+v", h)
	}
	if h := hops[1]; h.RunID != "plr_two" || h.SeriesID != "pbs_pgbackrest_pitr_remediate" || h.DurationSeconds != 37 || h.Outcome != "resolved" {
		t.Errorf("second hop = %+v", h)
	}
	for _, h := range hops {
		if h.DurationSource != audit.DrillDurationObserved {
			t.Errorf("hop %s duration source = %q, want observed", h.RunID, h.DurationSource)
		}
		if err := (audit.ExerciseRecord{Hops: []audit.ExerciseHop{h}, FaultID: "f", Kind: "faulttest", Outcome: "completed",
			License: "exempt", LicenseExemptWhy: "lab-tag"}).Validate(); err != nil {
			t.Errorf("hop %s would be refused by the audit service's own validation: %v", h.RunID, err)
		}
	}
	for _, a := range f.auth {
		if a != "Bearer k" {
			t.Errorf("a read was sent with Authorization %q, want the key", a)
		}
	}
}

// The deepest run is the one the remediator names as RunID; the chain is what shows the runs between. Through the gateway's proxy
// when there is no audit service address, on its own paths.
func TestChainHops_ThroughTheGatewaysProxy(t *testing.T) {
	f := newFakeRuns()
	f.add("", "plr_entry", "pbs_triage", 5*time.Second, "gate_pending")
	f.add("plr_entry", "plr_one", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")
	srv := f.server(t)

	c := ExerciseClient{GatewayURL: srv.URL, FinishWait: 100 * time.Millisecond, PollEvery: 10 * time.Millisecond}
	hops := c.ChainHops(context.Background(), "plr_entry")
	if len(hops) != 1 || hops[0].RunID != "plr_one" {
		t.Fatalf("hops = %+v", hops)
	}
	for _, p := range f.paths {
		if !strings.HasPrefix(p, "/api/v1/fleet/playbook-runs") {
			t.Errorf("read %s, want the gateway's /api/v1 path", p)
		}
	}
}

// The gateway stamps a run's finish from a goroutine after the hop's response has returned, so a run read at the instant it ends can
// look unfinished: wait for it. A run that never finishes is left out, and the walk goes on past it to what it started.
func TestChainHops_WaitsForAFinishAndLeavesOutARunThatNeverHasOne(t *testing.T) {
	f := newFakeRuns()
	f.add("", "plr_entry", "pbs_triage", 5*time.Second, "gate_pending")
	f.add("plr_entry", "plr_late", "pbs_a", 8*time.Second, "resolved")
	f.finishAfter["plr_late"] = 2 // reads as unfinished twice
	f.add("plr_late", "plr_never", "pbs_b", 0, "unknown")
	f.add("plr_never", "plr_last", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")
	srv := f.server(t)

	hops := fastClient(srv.URL).ChainHops(context.Background(), "plr_entry")
	var ids []string
	for _, h := range hops {
		ids = append(ids, h.RunID)
	}
	if got := strings.Join(ids, ","); got != "plr_late,plr_last" {
		t.Errorf("hops = %s, want plr_late (waited for) and plr_last (past the run that never finished), not plr_never", got)
	}
}

func TestChainHops_StopsAtACycleAtTheCapAndAtARunItCannotRead(t *testing.T) {
	// A cycle: the chain points back at the entry run.
	f := newFakeRuns()
	f.add("", "plr_entry", "s", 5*time.Second, "x")
	f.add("plr_entry", "plr_a", "s", 5*time.Second, "x")
	f.children["plr_a"] = "plr_entry"
	if hops := fastClient(f.server(t).URL).ChainHops(context.Background(), "plr_entry"); len(hops) != 1 {
		t.Errorf("a chain that loops back: %d hops, want 1", len(hops))
	}

	// A chain longer than an exercise may carry.
	long := newFakeRuns()
	long.add("", "plr_000", "s", 5*time.Second, "x")
	for i := 1; i <= audit.MaxExerciseHops+5; i++ {
		long.add(fmt.Sprintf("plr_%03d", i-1), fmt.Sprintf("plr_%03d", i), "s", 5*time.Second, "x")
	}
	if hops := fastClient(long.server(t).URL).ChainHops(context.Background(), "plr_000"); len(hops) != audit.MaxExerciseHops {
		t.Errorf("a long chain: %d hops, want the cap of %d", len(hops), audit.MaxExerciseHops)
	}

	// A child that cannot be read is left out; there is nothing under it to follow.
	gone := newFakeRuns()
	gone.add("", "plr_entry", "s", 5*time.Second, "x")
	gone.children["plr_entry"] = "plr_missing"
	if hops := fastClient(gone.server(t).URL).ChainHops(context.Background(), "plr_entry"); len(hops) != 0 {
		t.Errorf("an unreadable child: %+v, want no hops", hops)
	}
	// And an entry run with no children, or no audit service at all, has none.
	if hops := (ExerciseClient{}).ChainHops(context.Background(), "plr_entry"); len(hops) != 0 {
		t.Errorf("no audit service: %+v", hops)
	}
}

func TestExerciseClient_RecordPostsThroughTheGatewayAndExplainsARefusal(t *testing.T) {
	var gotAuth, gotUser, gotPath string
	var gotBody audit.ExerciseRecord
	reply := func(code int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth, gotUser, gotPath = r.Header.Get("Authorization"), r.Header.Get("X-User"), r.URL.Path
			json.NewDecoder(r.Body).Decode(&gotBody) //nolint:errcheck
			w.WriteHeader(code)
			w.Write([]byte(body)) //nolint:errcheck
		}))
	}
	rec := audit.ExerciseRecord{FaultID: "f", Kind: "faulttest", Outcome: "completed", License: "exempt", LicenseExemptWhy: "lab-tag"}

	ok := reply(http.StatusCreated, `{"exercise_id":"exr_abcd1234","fault_id":"f","license":"exempt"}`)
	defer ok.Close()
	saved, err := ExerciseClient{GatewayURL: ok.URL, APIKey: "k", Operator: "alice@example.com"}.Record(context.Background(), rec)
	if err != nil || saved.ExerciseID != "exr_abcd1234" {
		t.Fatalf("Record = %+v, %v", saved, err)
	}
	if gotPath != "/api/v1/exercises" || gotAuth != "Bearer k" || gotUser != "alice@example.com" || gotBody.FaultID != "f" {
		t.Errorf("sent %s auth=%q user=%q body=%+v", gotPath, gotAuth, gotUser, gotBody)
	}

	refused := reply(http.StatusBadRequest, "license_drill_id drl_x: drill not found\n")
	defer refused.Close()
	if _, err := (ExerciseClient{GatewayURL: refused.URL}).Record(context.Background(), rec); err == nil ||
		!strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "drill not found") {
		t.Errorf("a refusal = %v, want an error naming the status and why", err)
	}
	if _, err := (ExerciseClient{}).Record(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "--gateway") {
		t.Errorf("no gateway = %v", err)
	}
	if _, err := (ExerciseClient{GatewayURL: "http://127.0.0.1:1"}).Record(context.Background(), rec); err == nil {
		t.Error("an unreachable gateway recorded nothing and said nothing")
	}
	garbled := reply(http.StatusCreated, "<html>")
	defer garbled.Close()
	if _, err := (ExerciseClient{GatewayURL: garbled.URL}).Record(context.Background(), rec); err == nil {
		t.Error("an unreadable answer was taken as a recorded exercise")
	}
}

func TestBuildExercise(t *testing.T) {
	started := time.Date(2026, 12, 1, 12, 0, 0, 0, time.FixedZone("x", 3600))
	finished := started.Add(2 * time.Minute)
	hops := []audit.ExerciseHop{{SeriesID: "s", RunID: "plr_1", DurationSeconds: 3, DurationSource: audit.DrillDurationObserved}}
	data, runtime := dataFault(), Failure{ID: "f-rt", Category: "database", Impact: ImpactRuntime}

	// A run under a drill.
	rec, ok := BuildExercise(data, License{DrillID: "drl_1", SystemID: "7001", TargetKey: "orders-clone", TargetEndpoint: "clone.test:5433"},
		true, "ftr_1", audit.ExerciseCompleted, started, finished, hops)
	if !ok || rec.License != audit.ExerciseLicenseDrill || rec.LicenseDrillID != "drl_1" || rec.LicenseExemptWhy != "" ||
		rec.TargetSystemID != "7001" || rec.TargetKey != "orders-clone" || rec.TargetEndpoint != "clone.test:5433" ||
		rec.FaultID != "f-data" || rec.FaultImpact != ImpactData || rec.RunID != "ftr_1" || len(rec.Hops) != 1 {
		t.Errorf("drill: ok=%v %+v", ok, rec)
	}
	if rec.StartedAt.Location() != time.UTC || rec.FinishedAt.Sub(rec.StartedAt) != 2*time.Minute {
		t.Errorf("times = %v .. %v, want UTC and two minutes apart", rec.StartedAt, rec.FinishedAt)
	}
	if err := rec.Validate(); err != nil {
		t.Errorf("a drill-licensed record fails the audit service's own validation: %v", err)
	}

	// A run under an exemption.
	rec, ok = BuildExercise(data, License{Exempt: true, Why: audit.ExerciseExemptLabTag, TargetKey: "lab-db", TargetEndpoint: "localhost:5432"},
		true, "ftr_1", audit.ExerciseCompleted, started, finished, nil)
	if !ok || rec.License != audit.ExerciseLicenseExempt || rec.LicenseExemptWhy != "lab-tag" || rec.LicenseDrillID != "" {
		t.Errorf("exempt: ok=%v %+v", ok, rec)
	}
	if err := rec.Validate(); err != nil {
		t.Errorf("an exempt record fails the audit service's own validation: %v", err)
	}

	// Nothing to record: a fault that needs no clone, and a run that ran under no license.
	if _, ok := BuildExercise(runtime, License{Exempt: true, Why: audit.ExerciseExemptLabTag}, true, "r", "completed", started, finished, nil); ok {
		t.Error("an exercise was built for a fault that needs no clone")
	}
	if _, ok := BuildExercise(data, License{}, false, "r", "completed", started, finished, nil); ok {
		t.Error("an exercise was built for a run with no license")
	}
}

// RecordRun is what both harnesses do once a run is over. A gateway that serves the exercise route and the audit trail's runs.
func TestRecordRun_ReadsTheChainAndRecordsUnderTheLicenseTheFaultRanUnder(t *testing.T) {
	runs := newFakeRuns()
	runs.add("", "plr_entry", "pbs_triage", 5*time.Second, "gate_pending")
	runs.add("plr_entry", "plr_restore", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")
	var posted []audit.ExerciseRecord
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/exercises" {
			var rec audit.ExerciseRecord
			json.NewDecoder(r.Body).Decode(&rec) //nolint:errcheck
			mu.Lock()
			posted = append(posted, rec)
			mu.Unlock()
			rec.ExerciseID = "exr_run00001"
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(rec) //nolint:errcheck
			return
		}
		runs.handler()(w, r)
	}))
	defer srv.Close()
	c := ExerciseClient{GatewayURL: srv.URL, FinishWait: 200 * time.Millisecond, PollEvery: 10 * time.Millisecond}

	drill := License{DrillID: "drl_1", SystemID: "7001", TargetKey: "orders-clone", TargetEndpoint: "clone.test:5433"}
	lic := func(id string) (License, bool) { return drill, id == "f-data" }

	saved, recorded, err := c.RecordRun(context.Background(), lic, dataFault(), "ftr_1", time.Now().Add(-time.Minute), audit.ExerciseCompleted, "plr_entry")
	if err != nil || !recorded || saved.ExerciseID != "exr_run00001" {
		t.Fatalf("RecordRun = %+v, %v, %v", saved, recorded, err)
	}
	got := posted[0]
	if got.LicenseDrillID != "drl_1" || got.TargetEndpoint != "clone.test:5433" || len(got.Hops) != 1 || got.Hops[0].SeriesID != "pbs_pgbackrest_pitr_remediate" || got.Hops[0].DurationSeconds != 37 {
		t.Errorf("posted %+v", got)
	}
	if line := DescribeExercise(saved); !strings.Contains(line, "exr_run00001") || !strings.Contains(line, "license drill drl_1") || !strings.Contains(line, "1 hop") {
		t.Errorf("description = %q", line)
	}
	if line := DescribeExercise(audit.ExerciseRecord{ExerciseID: "exr_x", License: audit.ExerciseLicenseExempt, LicenseExemptWhy: "lab-tag", Outcome: "completed"}); !strings.Contains(line, "(lab-tag)") {
		t.Errorf("an exempt exercise's description = %q", line)
	}

	// No entry run (a run with no remediation): recorded, with no hops.
	posted = nil
	if _, recorded, err := c.RecordRun(context.Background(), lic, dataFault(), "ftr_2", time.Now(), audit.ExerciseCompleted, ""); err != nil || !recorded || len(posted[0].Hops) != 0 {
		t.Errorf("no entry run: recorded=%v err=%v hops=%d", recorded, err, len(posted[0].Hops))
	}

	// Nothing to record: no license on record for the fault, or a fault that needs no clone. Nothing is posted and it is no error.
	posted = nil
	other := dataFault()
	other.ID = "f-other"
	if _, recorded, err := c.RecordRun(context.Background(), lic, other, "ftr_3", time.Now(), audit.ExerciseCompleted, ""); recorded || err != nil {
		t.Errorf("a fault with no license: recorded=%v err=%v", recorded, err)
	}
	runtime := Failure{ID: "f-data", Category: "database", Impact: ImpactRuntime}
	if _, recorded, err := c.RecordRun(context.Background(), lic, runtime, "ftr_4", time.Now(), audit.ExerciseCompleted, ""); recorded || err != nil {
		t.Errorf("a fault that needs no clone: recorded=%v err=%v", recorded, err)
	}
	if len(posted) != 0 {
		t.Errorf("%d records posted when there was nothing to record", len(posted))
	}

	// A refusal comes back as an error.
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "superseded", http.StatusBadRequest) }))
	defer refusing.Close()
	if _, recorded, err := (ExerciseClient{GatewayURL: refusing.URL}).RecordRun(context.Background(), lic, dataFault(), "ftr_5", time.Now(), audit.ExerciseCompleted, ""); recorded || err == nil {
		t.Errorf("a refused record: recorded=%v err=%v, want an error", recorded, err)
	}
}

// A run ended when it was handed over. Reading its hops can wait for a finish the gateway has not stamped yet, and that wait is not
// part of the run.
func TestRecordRun_TheRunEndedBeforeItsHopsWereRead(t *testing.T) {
	runs := newFakeRuns()
	runs.add("", "plr_entry", "pbs_triage", 5*time.Second, "gate_pending")
	runs.add("plr_entry", "plr_slow", "pbs_pgbackrest_pitr_remediate", 37*time.Second, "resolved")
	runs.finishAfter["plr_slow"] = 6 // unfinished for six reads: at least 60 ms of waiting at 10 ms a read
	var posted audit.ExerciseRecord
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			json.NewDecoder(r.Body).Decode(&posted) //nolint:errcheck
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(posted) //nolint:errcheck
			return
		}
		runs.handler()(w, r)
	}))
	defer srv.Close()
	c := ExerciseClient{GatewayURL: srv.URL, FinishWait: time.Second, PollEvery: 10 * time.Millisecond}
	lic := func(string) (License, bool) { return License{Exempt: true, Why: audit.ExerciseExemptLabTag}, true }

	before := time.Now()
	if _, recorded, err := c.RecordRun(context.Background(), lic, dataFault(), "ftr_1", before.Add(-time.Minute), audit.ExerciseCompleted, "plr_entry"); err != nil || !recorded {
		t.Fatalf("recorded=%v err=%v", recorded, err)
	}
	took := time.Since(before)
	if took < 50*time.Millisecond {
		t.Fatalf("the hops were read in %s: the test did not make the read wait", took)
	}
	if len(posted.Hops) != 1 {
		t.Fatalf("hops = %+v, want the one that was waited for", posted.Hops)
	}
	if late := posted.FinishedAt.Sub(before); late > 25*time.Millisecond {
		t.Errorf("the run is recorded as finished %s after the hand-over: the wait for its hops (%s) was counted as part of it", late, took)
	}
}

func TestHarnessExerciseOutcome(t *testing.T) {
	for name, c := range map[string]struct {
		agentFailed, remediationRan, failedBefore, failedNow bool
		want                                                 string
	}{
		"a run that passed": {false, true, false, false, audit.ExerciseCompleted},
		"an evaluation that scored low is still a completed run": {false, false, false, true, audit.ExerciseCompleted},
		"a low score, then a remediation that did work":          {false, true, true, true, audit.ExerciseCompleted},
		"the agent call failed":                                  {true, false, false, true, audit.ExerciseAgentFailed},
		"a remediation phase that made the test fail":            {false, true, false, true, audit.ExerciseAgentFailed},
		"a test that failed without a remediation phase":         {false, false, false, true, audit.ExerciseCompleted},
		"the agent failed, whatever else":                        {true, true, true, true, audit.ExerciseAgentFailed},
	} {
		if got := HarnessExerciseOutcome(c.agentFailed, c.remediationRan, c.failedBefore, c.failedNow); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestEnvOn_AndTheClientAHarnessConfigDescribes(t *testing.T) {
	for v, want := range map[string]bool{"1": true, "true": true, " TRUE ": true, "": false, "0": false, "yes": false} {
		t.Setenv("HELPDESK_X_SWITCH", v)
		if got := EnvOn("HELPDESK_X_SWITCH"); got != want {
			t.Errorf("EnvOn(%q) = %v, want %v", v, got, want)
		}
	}
	c := ExerciseClientFor(&HarnessConfig{GatewayURL: "http://g", AuditURL: "http://a", GatewayAPIKey: "k", OperatorID: "alice"})
	if c.GatewayURL != "http://g" || c.AuditURL != "http://a" || c.APIKey != "k" || c.Operator != "alice" {
		t.Errorf("client = %+v", c)
	}
	// The injector says which license a fault ran under.
	inj := licensedInjector(t, &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}, nil)
	if _, ok := inj.LicenseUsed("f-data"); ok {
		t.Error("a fault that has not run has a license")
	}
	if err := inj.Inject(context.Background(), dataFault()); err != nil {
		t.Fatal(err)
	}
	if lic, ok := inj.LicenseUsed("f-data"); !ok || lic.DrillID != "drl_good" {
		t.Errorf("LicenseUsed = %+v, %v", lic, ok)
	}
}

// The injector keeps which license each fault ran under and on what: it is what an exercise records.
func TestLicenseMemory_RemembersWhichLicenseEachFaultRanUnder(t *testing.T) {
	mem := &LicenseMemory{}

	// A drill.
	s := &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}
	inj := licensedInjector(t, s, nil)
	inj.UseLicenseMemory(mem)
	if err := inj.Inject(context.Background(), dataFault()); err != nil {
		t.Fatal(err)
	}
	lic, ok := mem.Used("f-data")
	if !ok || lic.Exempt || lic.DrillID != "drl_good" || lic.SystemID != liveSysID || lic.TargetEndpoint != "clone.test:5433" {
		t.Errorf("a drill license: %v %+v", ok, lic)
	}

	// The lab tag: the key it was found under and the address behind it.
	infraPath := writeInfraFile(t, `{"db_servers":{"lab-db":{"name":"lab","connection_string":"host=lab.test port=5499 dbname=x","tags":["chaos","lab"]}}}`)
	lab := licensedInjector(t, &fakeSources{sysErr: fmt.Errorf("must not be asked")}, func(c *HarnessConfig) { c.InfraConfigPath = infraPath; c.ConnStr = "lab-db" })
	lab.UseLicenseMemory(mem)
	labFault := dataFault()
	labFault.ID = "f-lab"
	if err := lab.Inject(context.Background(), labFault); err != nil {
		t.Fatal(err)
	}
	lic, ok = mem.Used("f-lab")
	if !ok || !lic.Exempt || lic.Why != audit.ExerciseExemptLabTag || lic.TargetKey != "lab-db" || lic.TargetEndpoint != "lab.test:5499" {
		t.Errorf("a lab exemption: %v %+v (the endpoint is the entry's, since a key has no address)", ok, lic)
	}

	// --auto-db.
	auto := licensedInjector(t, &fakeSources{sysErr: fmt.Errorf("must not be asked")}, func(c *HarnessConfig) { c.AutoDB = true })
	auto.UseLicenseMemory(mem)
	autoFault := dataFault()
	autoFault.ID = "f-auto"
	if err := auto.Inject(context.Background(), autoFault); err != nil {
		t.Fatal(err)
	}
	if lic, ok = mem.Used("f-auto"); !ok || !lic.Exempt || lic.Why != audit.ExerciseExemptAutoDB {
		t.Errorf("--auto-db: %v %+v", ok, lic)
	}

	// A fault that needs no clone runs under no license, so there is none to record; a refused one has none either.
	if err := inj.Inject(context.Background(), Failure{ID: "f-rt", Category: "database", Impact: ImpactRuntime}); err != nil {
		t.Fatal(err)
	}
	if _, ok := mem.Used("f-rt"); ok {
		t.Error("a runtime fault has a license on record")
	}
	refused := licensedInjector(t, &fakeSources{sysID: liveSysID}, nil)
	refused.UseLicenseMemory(mem)
	noDrill := dataFault()
	noDrill.ID = "f-refused"
	if err := refused.Inject(context.Background(), noDrill); !IsLicenseError(err) {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if _, ok := mem.Used("f-refused"); ok {
		t.Error("a refused fault has a license on record")
	}
	var nilMem *LicenseMemory
	if _, ok := nilMem.Used("x"); ok {
		t.Error("a nil memory reported a license")
	}
}
