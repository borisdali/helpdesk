package faultlib

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"helpdesk/internal/audit"
)

// The injector the faulttest command builds is a fresh one for every inject and every teardown. What it remembers about a fault
// it has licensed therefore has to live outside it, or the teardown of a licensed fault is checked again from nothing, and a
// target that cannot be re-verified at that moment leaves the fault injected.
func TestLicense_FreshInjectorsSharingMemoryTearDownALicensedFault(t *testing.T) {
	mem := &LicenseMemory{}
	good := &fakeSources{sysID: liveSysID, drills: []audit.DrillRecord{goodDrill()}}
	injector := licensedInjector(t, good, nil)
	injector.UseLicenseMemory(mem)
	f := dataFault()
	if err := injector.Inject(context.Background(), f); err != nil {
		t.Fatal(err)
	}

	// A different Injector, as the next call builds: the target cannot be read now.
	broken := &fakeSources{sysErr: errors.New("the connection string is swapped right now")}
	next := licensedInjector(t, broken, nil)
	next.UseLicenseMemory(mem)
	if err := next.Teardown(context.Background(), f); err != nil {
		t.Errorf("the teardown of a fault licensed by an earlier injector was blocked: %v", err)
	}

	// Control: with no shared memory, the same teardown is refused. This is what the shared memory is for.
	alone := licensedInjector(t, &fakeSources{sysErr: errors.New("unreadable")}, nil)
	if err := alone.Teardown(context.Background(), f); !IsLicenseError(err) {
		t.Errorf("a teardown with no memory of the injection = %v, want a license refusal", err)
	}

	// The memory is per fault: it licenses the teardown of that fault, not of another.
	other := dataFault()
	other.ID = "f-other"
	if err := next.Teardown(context.Background(), other); !IsLicenseError(err) {
		t.Errorf("the teardown of a fault that was never licensed = %v, want a license refusal", err)
	}
}

// The lab exemption is a statement about an address. A real server entered at the same address as a lab one makes the address
// not safely a lab database, and which of the two a map happens to yield first must not decide it.
func TestLicense_LabExemptionNeedsEveryDatabaseAtTheAddressToBeLab(t *testing.T) {
	write := func(t *testing.T, infra string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "infra.json")
		if err := os.WriteFile(p, []byte(infra), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(path, conn string) error {
		s := &fakeSources{sysID: liveSysID} // no drill: only an exemption can let it through
		inj := licensedInjector(t, s, func(c *HarnessConfig) { c.InfraConfigPath = path; c.ConnStr = conn })
		return inj.Inject(context.Background(), dataFault())
	}

	mixed := write(t, `{"db_servers":{
	  "lab-db":{"name":"lab","connection_string":"host=clone.test port=5433 dbname=orders","tags":["chaos","lab"]},
	  "real-db":{"name":"real","connection_string":"host=clone.test port=5433 dbname=orders","tags":["production"]}}}`)
	// Many times, because the old code's answer depended on map order.
	for i := 0; i < 40; i++ {
		if err := run(mixed, cloneDSN); !IsLicenseError(err) {
			t.Fatalf("attempt %d: a lab entry and a real one at one address = %v, want a license refusal every time", i, err)
		}
		if err := run(mixed, "lab-db"); !IsLicenseError(err) {
			t.Fatalf("attempt %d: naming the lab entry by key, with a real one at its address = %v, want a license refusal", i, err)
		}
	}

	both := write(t, `{"db_servers":{
	  "lab-a":{"name":"a","connection_string":"host=clone.test port=5433 dbname=orders","tags":["lab"]},
	  "lab-b":{"name":"b","connection_string":"host=clone.test port=5433 dbname=other","tags":["chaos","lab"]}}}`)
	if err := run(both, cloneDSN); err != nil {
		t.Errorf("two lab entries at one address were refused: %v", err)
	}

	// A lab entry with no connection string at all must not match every address (an empty one reads as localhost:5432).
	empty := write(t, `{"db_servers":{"lab-empty":{"name":"nothing","tags":["lab"]}}}`)
	if err := run(empty, "host=localhost port=5432 dbname=prod"); !IsLicenseError(err) {
		t.Errorf("a lab entry with no connection string exempted localhost:5432: %v", err)
	}
}

// The refusal is printed, logged and written into the report: it must name the target by key or host:port, never by the
// connection string, which can carry a password.
func TestLicense_TheRefusalNeverPrintsAPassword(t *testing.T) {
	for _, conn := range []string{
		"host=clone.test port=5433 dbname=orders user=app password=hunter2",
		"postgres://app:hunter2@clone.test:5433/orders",
	} {
		s := &fakeSources{sysID: liveSysID}
		inj := licensedInjector(t, s, func(c *HarnessConfig) { c.ConnStr = conn })
		err := inj.Inject(context.Background(), dataFault())
		if !IsLicenseError(err) {
			t.Fatalf("%q: err = %v", conn, err)
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the refusal for %q prints the password:\n%v", conn, err)
		}
		if !strings.Contains(err.Error(), "clone.test:5433") {
			t.Errorf("the refusal for %q does not name the target's host:port:\n%v", conn, err)
		}
	}
}

// What the gateway can answer besides a list: an error status, something that is not JSON, nothing at all. Each is an error,
// never an empty list, which the check would read as "no drill is on record" and which would hide that it could not look.
func TestFetchDrillsBySystem_EveryFailureIsAnError(t *testing.T) {
	serve := func(h http.HandlerFunc) string {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	for _, c := range []struct {
		name string
		url  string
		want string
	}{
		{"a server error", serve(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }), "500"},
		{"a forbidden", serve(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no role", http.StatusForbidden) }), "403"},
		{"something that is not JSON", serve(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>login</html>")) }), "reading the drill records"},
		{"nothing listening", "http://127.0.0.1:1", ""},
	} {
		got, err := fetchDrillsBySystem(context.Background(), c.url, "", liveSysID)
		if err == nil || got != nil {
			t.Errorf("%s: drills = %v, err = %v, want an error and no drills", c.name, got, err)
			continue
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to say %q", c.name, err, c.want)
		}
	}
}

// The injector is used from several goroutines when faults run in parallel. Run with -race.
func TestLicense_ConcurrentInjectionsAndTeardowns(t *testing.T) {
	var reads atomic.Int32
	src := LicenseSources{
		SystemID: func(context.Context, string) (string, error) { reads.Add(1); return liveSysID, nil },
		Drills: func(context.Context, string, string, string) ([]audit.DrillRecord, error) {
			return []audit.DrillRecord{goodDrill()}, nil
		},
	}
	inj := NewInjector(&HarnessConfig{ConnStr: cloneDSN, GatewayURL: "http://gateway.test"})
	inj.UseLicenseSources(src)

	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for n := 0; n < 16; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			f := dataFault()
			f.ID = "f-" + string(rune('a'+n))
			if err := inj.Inject(context.Background(), f); err != nil {
				errs <- err
			}
			if err := inj.Teardown(context.Background(), f); err != nil {
				errs <- err
			}
		}(n)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("a licensed concurrent run was refused: %v", err)
	}
	if reads.Load() == 0 {
		t.Error("the target was never read")
	}
}
