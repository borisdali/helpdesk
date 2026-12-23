package faultlib

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/testutil"
)

// ── the classification ─────────────────────────────────────────────────────────

func TestNeedsClone(t *testing.T) {
	for _, c := range []struct {
		name string
		f    Failure
		want bool
	}{
		{"a runtime fault on a database needs none", Failure{Category: "database", Impact: ImpactRuntime}, false},
		{"config on a database", Failure{Category: "database", Impact: ImpactConfig}, true},
		{"data on a database", Failure{Category: "database", Impact: ImpactData}, true},
		{"host, on the host category", Failure{Category: "host", Impact: ImpactHost}, true},
		// A drill names a database clone: it cannot license a Kubernetes workload. Those keep the tag and environment checks.
		{"host on a kubernetes fault is out of the rule", Failure{Category: "kubernetes", Impact: ImpactHost}, false},
		{"a compound fault is out of the rule", Failure{Category: "compound", Impact: ImpactHost}, false},
		// An unclassified fault is read as the strict value, so leaving the field out cannot dodge the gate.
		{"no impact reads as data", Failure{Category: "database"}, true},
		{"an invalid impact reads as data", Failure{Category: "database", Impact: "harmless"}, true},
	} {
		if got := c.f.NeedsClone(); got != c.want {
			t.Errorf("%s: NeedsClone = %v, want %v", c.name, got, c.want)
		}
	}
	if (Failure{Impact: "harmless"}).ImpactProblem() == "" || (Failure{}).ImpactProblem() == "" || (Failure{Impact: ImpactData}).ImpactProblem() != "" {
		t.Error("ImpactProblem: an empty or invalid impact is a problem and a valid one is not")
	}
}

// Every fault of the built-in catalog says what it does, and the ones that need no clone are exactly the ones reviewed. A new
// fault classified `runtime` by mistake is the dangerous direction (it would skip the gate), so the set is pinned here: adding
// one means editing this list on purpose.
func TestBuiltinCatalog_EveryFaultDeclaresAnImpact_AndTheRuntimeOnesArePinned(t *testing.T) {
	cat, err := LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	wantRuntime := map[string]bool{
		"db-max-connections": true, "db-max-connections-protected-session": true, "db-long-running-query": true,
		"db-lock-contention": true, "db-idle-in-transaction": true, "db-tx-lock-chain-blocker": true, "db-terminate-direct-command": true,
	}
	counts := map[string]int{}
	for _, f := range cat.Failures {
		if p := f.ImpactProblem(); p != "" {
			t.Errorf("%s: %s", f.ID, p)
			continue
		}
		counts[f.Impact]++
		if (f.Impact == ImpactRuntime) != wantRuntime[f.ID] {
			t.Errorf("%s: impact %q, but the reviewed set of runtime faults says %v: change the classification on purpose, in both places", f.ID, f.Impact, wantRuntime[f.ID])
		}
	}
	if counts[ImpactRuntime] != len(wantRuntime) {
		t.Errorf("runtime faults = %d, want %d", counts[ImpactRuntime], len(wantRuntime))
	}
}

// ── endpoints ──────────────────────────────────────────────────────────────────

func TestEndpointOf_AndNormalize(t *testing.T) {
	for in, want := range map[string]string{
		"host=clone.test port=5433 dbname=x user=u password=p": "clone.test:5433",
		"host=Clone.Test dbname=x":                             "clone.test:5432",
		"host=127.0.0.1 port=15435":                            "localhost:15435",
		"host=localhost port=15435":                            "localhost:15435",
		"postgres://u:p@clone.test:6543/db":                    "clone.test:6543",
		"postgres://u:p@clone.test/db":                         "clone.test:5432",
		"host=::1 port=5432":                                   "localhost:5432",
	} {
		if got := EndpointOf(in); got != want {
			t.Errorf("EndpointOf(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"clone.test:5433": "clone.test:5433", "CLONE.test:5433/orders": "clone.test:5433", "127.0.0.1:15435": "localhost:15435",
		"clone.test": "clone.test:5432",
	} {
		if got := NormalizeEndpoint(in); got != want {
			t.Errorf("NormalizeEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

// ── the gate ───────────────────────────────────────────────────────────────────

const (
	cloneDSN  = "host=clone.test port=5433 dbname=orders user=u password=p"
	liveSysID = "7436120000000000001"
)

// goodDrill is a verified drill of prod.test:5432 onto clone.test:5433.
func goodDrill() audit.DrillRecord {
	return audit.DrillRecord{
		DrillID: "drl_good", SourceKey: "prod-orders", CloneKey: "orders-clone",
		SourceSystemID: liveSysID, CloneSystemID: liveSysID,
		SourceEndpoint: "prod.test:5432", CloneEndpoint: "clone.test:5433",
		Method: audit.DrillMethodPgBackRest, Status: audit.DrillVerified,
		FinishedAt: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC), RecordedAt: time.Date(2026, 12, 1, 3, 5, 0, 0, time.UTC),
	}
}

// sources counts what the check reads, so a test can say that it was not asked at all.
type fakeSources struct {
	sysID   string
	sysErr  error
	drills  []audit.DrillRecord
	drErr   error
	idCalls atomic.Int32
	drCalls atomic.Int32
	gotArgs struct{ url, key, sys string }
}

func (s *fakeSources) sources() LicenseSources {
	return LicenseSources{
		SystemID: func(ctx context.Context, connStr string) (string, error) {
			s.idCalls.Add(1)
			return s.sysID, s.sysErr
		},
		Drills: func(ctx context.Context, url, key, sys string) ([]audit.DrillRecord, error) {
			s.drCalls.Add(1)
			s.gotArgs.url, s.gotArgs.key, s.gotArgs.sys = url, key, sys
			return s.drills, s.drErr
		},
	}
}

func licensedInjector(t *testing.T, s *fakeSources, mutate func(*HarnessConfig)) *Injector {
	t.Helper()
	cfg := &HarnessConfig{ConnStr: cloneDSN, GatewayURL: "http://gateway.test", GatewayAPIKey: "k"}
	if mutate != nil {
		mutate(cfg)
	}
	inj := NewInjector(cfg)
	inj.UseLicenseSources(s.sources())
	return inj
}

// A fault with a no-op injection: only the gate is under test.
func dataFault() Failure { return Failure{ID: "f-data", Category: "database", Impact: ImpactData} }

func TestLicense_AVerifiedCloneIsLicensed(t *testing.T) {
	s := &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}
	inj := licensedInjector(t, s, nil)
	if err := inj.Inject(context.Background(), dataFault()); err != nil {
		t.Fatalf("a verified clone was refused: %v", err)
	}
	// What it asked for: the live identifier, and the drills of that system, with the caller's key.
	if s.gotArgs.sys != liveSysID || s.gotArgs.url != "http://gateway.test" || s.gotArgs.key != "k" {
		t.Errorf("drills were asked for with %+v", s.gotArgs)
	}
}

func TestLicense_ARuntimeFaultNeedsNoCloneAndNothingIsRead(t *testing.T) {
	s := &fakeSources{sysErr: errors.New("must not be asked")}
	inj := licensedInjector(t, s, nil)
	if err := inj.Inject(context.Background(), Failure{ID: "f-rt", Category: "database", Impact: ImpactRuntime}); err != nil {
		t.Fatalf("a runtime fault was refused: %v", err)
	}
	if s.idCalls.Load() != 0 || s.drCalls.Load() != 0 {
		t.Errorf("a runtime fault read the target (%d) or the drills (%d)", s.idCalls.Load(), s.drCalls.Load())
	}
}

func TestLicense_Refusals(t *testing.T) {
	other := goodDrill()
	other.CloneEndpoint = "elsewhere.test:5433"
	refused := goodDrill()
	refused.Status = audit.DrillRefused
	wrongID := goodDrill()
	wrongID.CloneSystemID = "999"
	sameEP := goodDrill()
	sameEP.SourceEndpoint = sameEP.CloneEndpoint
	noEP := goodDrill()
	noEP.SourceEndpoint = ""

	for _, c := range []struct {
		name   string
		s      *fakeSources
		mutate func(*HarnessConfig)
		want   string // in the refusal
	}{
		{"no drill at all", &fakeSources{sysID: liveSysID}, nil, "no restore drill is on record"},
		{"a drill of a clone elsewhere", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{other}}, nil, "a clone at elsewhere.test:5433"},
		{"a refused drill", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{refused}}, nil, "not verified (refused)"},
		{"a drill whose identifier is not the live one", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{wrongID}}, nil, "a different system identifier"},
		{"a drill with source and clone at one endpoint", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{sameEP}}, nil, "one endpoint"},
		{"a drill with no source endpoint recorded", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{noEP}}, nil, "no endpoints recorded"},
		// Fail closed: not being able to look is not permission.
		{"the target's identifier cannot be read", &fakeSources{sysErr: errors.New("connection refused")}, nil, "system identifier could not be read"},
		{"the drills cannot be read", &fakeSources{sysID: liveSysID, drErr: errors.New("gateway answered 401")}, nil, "drill records could not be read"},
		{"no gateway configured", &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}, func(c *HarnessConfig) { c.GatewayURL = "" }, "no gateway is configured"},
		{"no target at all", &fakeSources{sysID: liveSysID}, func(c *HarnessConfig) { c.ConnStr = "" }, "no target connection string"},
	} {
		inj := licensedInjector(t, c.s, c.mutate)
		err := inj.Inject(context.Background(), dataFault())
		if err == nil || !IsLicenseError(err) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a license refusal saying %q", c.name, err, c.want)
			continue
		}
		// The refusal names the way out in both directions.
		if !strings.Contains(err.Error(), "--drill-record") || !strings.Contains(err.Error(), `"lab"`) {
			t.Errorf("%s: the refusal should say how to get a license:\n%v", c.name, err)
		}
	}
}

// The newest of several drills licenses the target, and a stale one does not outweigh it.
func TestLicense_TheNewestMatchingDrillIsUsed(t *testing.T) {
	old := goodDrill()
	old.DrillID, old.RecordedAt = "drl_old", old.RecordedAt.Add(-48*time.Hour)
	elsewhere := goodDrill()
	elsewhere.DrillID, elsewhere.CloneEndpoint, elsewhere.RecordedAt = "drl_elsewhere", "elsewhere.test:5433", elsewhere.RecordedAt.Add(24*time.Hour)
	lic, why := matchLicense([]audit.DrillRecord{old, goodDrill(), elsewhere}, liveSysID, cloneDSN, nil)
	if lic == nil || lic.DrillID != "drl_good" {
		t.Errorf("license = %+v (%s), want drl_good: the newest drill that names THIS endpoint", lic, why)
	}
}

// A clone's key repointed at the real server: the source, as infrastructure.json has it today, sits at the target's endpoint.
func TestLicense_TheSourceNowAtTheTargetIsRefused(t *testing.T) {
	dir := t.TempDir()
	infraPath := filepath.Join(dir, "infra.json")
	// prod-orders (the drill's source) now points at clone.test:5433, where the "clone" is being injected.
	infra := `{"db_servers":{"prod-orders":{"name":"orders","connection_string":"host=clone.test port=5433 dbname=orders","tags":["production"]}}}`
	if err := os.WriteFile(infraPath, []byte(infra), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}
	inj := licensedInjector(t, s, func(c *HarnessConfig) { c.InfraConfigPath = infraPath })
	err := inj.Inject(context.Background(), dataFault())
	if !IsLicenseError(err) || !strings.Contains(err.Error(), "the source prod-orders is now at this endpoint") {
		t.Errorf("err = %v, want a refusal because the source now answers at the target's endpoint", err)
	}
}

func TestLicense_TheLabTagAndAutoDBAreExempt(t *testing.T) {
	dir := t.TempDir()
	infraPath := filepath.Join(dir, "infra.json")
	infra := `{"db_servers":{"lab-db":{"name":"lab","connection_string":"host=clone.test port=5433 dbname=orders","tags":["chaos","lab"]},
	  "plain-db":{"name":"plain","connection_string":"host=plain.test port=5432 dbname=x","tags":["chaos"]}}}`
	if err := os.WriteFile(infraPath, []byte(infra), 0o600); err != nil {
		t.Fatal(err)
	}
	// Tagged lab: no read of the target or the drills, and a note in the log (checked by it not asking).
	s := &fakeSources{sysErr: errors.New("must not be asked")}
	inj := licensedInjector(t, s, func(c *HarnessConfig) { c.InfraConfigPath = infraPath; c.ConnStr = "lab-db" })
	if err := inj.Inject(context.Background(), dataFault()); err != nil {
		t.Fatalf("a database tagged lab was refused: %v", err)
	}
	if s.idCalls.Load()+s.drCalls.Load() != 0 {
		t.Error("an exempt target was read")
	}
	// Tagged chaos but not lab: the tag that lets the harness inject is not the license.
	s2 := &fakeSources{sysID: liveSysID}
	inj2 := licensedInjector(t, s2, func(c *HarnessConfig) { c.InfraConfigPath = infraPath; c.ConnStr = "plain-db" })
	if err := inj2.Inject(context.Background(), dataFault()); !IsLicenseError(err) {
		t.Errorf("a chaos-tagged database with no drill = %v, want a license refusal", err)
	}
	// --auto-db: the throwaway container the harness created.
	s3 := &fakeSources{sysErr: errors.New("must not be asked")}
	inj3 := licensedInjector(t, s3, func(c *HarnessConfig) { c.AutoDB = true })
	if err := inj3.Inject(context.Background(), dataFault()); err != nil {
		t.Errorf("--auto-db was refused: %v", err)
	}
}

// The lab's own infrastructure file: every database in it is aiHelpDesk's disposable test database and carries the lab tag, or
// `make faulttest*` would be refused for want of a drill. This reads the real file, and runs a destructive fault's gate on each
// entry through the same path the harness takes.
func TestLabInfraFile_EveryDatabaseIsExempt(t *testing.T) {
	path := filepath.Join("..", "testing.infra.json")
	var file struct {
		DBServers map[string]struct {
			ConnectionString string   `json:"connection_string"`
			Tags             []string `json:"tags"`
		} `json:"db_servers"`
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.DBServers) == 0 {
		t.Fatal("the lab infra file has no databases")
	}
	for key, db := range file.DBServers {
		if !hasTag(db.Tags, LabTag) {
			t.Errorf("%s has no %q tag: a destructive lab fault on it would be refused for want of a drill", key, LabTag)
			continue
		}
		s := &fakeSources{sysErr: errors.New("a lab database must not be read")}
		inj := NewInjector(&HarnessConfig{ConnStr: db.ConnectionString, InfraConfigPath: path})
		inj.UseLicenseSources(s.sources())
		if err := inj.Inject(context.Background(), dataFault()); err != nil {
			t.Errorf("%s: a destructive fault was refused on a lab database: %v", key, err)
		}
		if s.idCalls.Load() != 0 {
			t.Errorf("%s: an exempt database was read", key)
		}
	}
}

// A teardown after an injection this injector licensed must go through even if the target cannot be re-verified a moment later
// (a config fault swaps the connection string and puts it back): leaving the fault injected would be worse. A teardown with no
// injection of its own is checked like one.
func TestLicense_TeardownFollowsALicensedInjectionButNotAStrangersWithNoDrill(t *testing.T) {
	s := &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}
	inj := licensedInjector(t, s, nil)
	f := dataFault()
	if err := inj.Inject(context.Background(), f); err != nil {
		t.Fatal(err)
	}
	s.sysErr = errors.New("the connection string is swapped right now")
	if err := inj.Teardown(context.Background(), f); err != nil {
		t.Errorf("the teardown of a licensed injection was blocked: %v", err)
	}
	// A different injector (a manual teardown, a fresh process) has injected nothing: it has to show the target is a clone.
	stranger := licensedInjector(t, &fakeSources{sysID: liveSysID}, nil)
	if err := stranger.Teardown(context.Background(), f); !IsLicenseError(err) {
		t.Errorf("a teardown with no injection and no drill = %v, want a license refusal", err)
	}
}

// The cycle: a license refusal is not followed by the fault's teardown, which would run against a server that may be real.
type recordingInjector struct {
	injectErr error
	teardowns int
}

func (r *recordingInjector) Inject(context.Context, Failure) error   { return r.injectErr }
func (r *recordingInjector) Teardown(context.Context, Failure) error { r.teardowns++; return nil }

type noRun struct{}

func (noRun) Run(context.Context, Failure) testutil.AgentResponse { return testutil.AgentResponse{} }

func TestRunFaultCycle_ALicenseRefusalIsNotFollowedByATeardown(t *testing.T) {
	refusal := &LicenseError{FaultID: "f", Impact: ImpactData, Target: "t", Reason: "no drill"}
	inj := &recordingInjector{injectErr: refusal}
	res := RunFaultCycle(context.Background(), inj, noRun{}, dataFault(), "", func() { t.Error("beforeTeardown ran after a refusal") })
	if !IsLicenseError(res.InjectErr) || inj.teardowns != 0 {
		t.Errorf("InjectErr = %v, teardowns = %d: a refused fault was torn down", res.InjectErr, inj.teardowns)
	}
	// Any other injection failure still tears down, as before.
	inj2 := &recordingInjector{injectErr: errors.New("psql failed")}
	RunFaultCycle(context.Background(), inj2, noRun{}, dataFault(), "", nil)
	if inj2.teardowns != 1 {
		t.Errorf("an ordinary injection failure ran %d teardowns, want 1", inj2.teardowns)
	}
}

// ── what is read from the gateway ──────────────────────────────────────────────

func TestFetchDrillsBySystem_AsksForTheSystemsCurrentDrillsWithTheKey(t *testing.T) {
	var gotQuery, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery, gotAuth = r.URL.RawQuery, r.Header.Get("Authorization")
		if r.URL.Path != "/api/v1/drills" {
			http.NotFound(w, r)
			return
		}
		json.NewEncoder(w).Encode([]audit.DrillRecord{goodDrill()}) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	got, err := fetchDrillsBySystem(context.Background(), srv.URL, "secret", liveSysID)
	if err != nil || len(got) != 1 || got[0].DrillID != "drl_good" {
		t.Fatalf("drills = %v, err = %v", got, err)
	}
	for _, want := range []string{"system_id=" + liveSysID, "current=true", "limit=500"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q lacks %q", gotQuery, want)
		}
	}
	if gotAuth != "Bearer secret" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	// A refusal from the gateway is an error, not an empty list that would read as "no drill".
	denied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusUnauthorized) }))
	t.Cleanup(denied.Close)
	if _, err := fetchDrillsBySystem(context.Background(), denied.URL, "", liveSysID); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a 401 = %v, want an error naming it", err)
	}
}
