package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// umbrellaGateway serves a capture of plr_orig, the original incident with its source facts, a replay incident plr_repl built from
// `replay`, and a drill that licenses clone.internal. drillsFail makes the drill records unreadable.
func umbrellaGateway(t *testing.T, replay scenario, drillsFail bool) *httptest.Server {
	t.Helper()
	orig := basePitr("plr_orig").narrative(t)
	orig.IncidentRecord.SourceFacts = factsOf("16.14", 16, 100<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "100"}, "plpgsql")
	repl := replay.narrative(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			_ = json.NewEncoder(w).Encode(audit.CapturedFault{CaptureID: "cf_u1", EntryRunID: "plr_orig", TargetKey: "prod", FaultImpact: "data"})
		case r.URL.Path == "/api/v1/drills":
			if drillsFail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			d := drillRec("drl_good", "clone-a", audit.DrillVerified, time.Now().Add(-time.Hour))
			d.CloneEndpoint, d.SourceEndpoint = "clone.internal:5432", "prod.internal:5432"
			_ = json.NewEncoder(w).Encode([]audit.DrillRecord{d})
		case r.URL.Path == "/api/v1/exercises":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/v1/incidents/plr_orig":
			_ = json.NewEncoder(w).Encode(orig)
		case r.URL.Path == "/api/v1/incidents/plr_repl":
			_ = json.NewEncoder(w).Encode(repl)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const goodConn = "host=clone.internal dbname=prod user=app password=hunter2"

func sameFacts() *audit.SourceFacts {
	return factsOf("16.14", 16, 100<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "100"}, "plpgsql")
}

func TestFidelityUmbrella_ShowsTheThreeDimensionsAndFlagsNothingWhenNothingIsDecisive(t *testing.T) {
	stubClone(t, "sys1", sameFacts(), nil)
	var out strings.Builder
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), false), "--clone-conn", goodConn, "cf_u1", "plr_repl")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"Clone        like the source on every recorded fact", "the license would accept this connection",
		"Environment  not on record", "Scenario     SAME", "No decisive difference was found", "never allows or refuses a replay", "There is no combined score",
		"── Clone ──", "── Environment ──", "── Scenario ──", "Scenario fidelity: replay plr_repl"} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "!!") || strings.Contains(s, "hunter2") {
		t.Errorf("a flag was raised or the password leaked:\n%s", s)
	}
}

func TestFidelityUmbrella_FlagsOnlyTheTwoDecisiveCases(t *testing.T) {
	void := basePitr("plr_repl")
	void.class = "bloat"
	stubClone(t, "sys1", sameFacts(), nil)
	var out strings.Builder
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, void, false), "--clone-conn", goodConn, "cf_u1", "plr_repl")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "!! THE REPLAY'S RESULT IS VOID") || strings.Contains(out.String(), "No decisive difference") {
		t.Errorf("a void scenario:\n%s", out.String())
	}

	stubClone(t, "sys1", factsOf("15.8", 15, 100<<20, nil), nil)
	out.Reset()
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), false), "--clone-conn", goodConn, "cf_u1", "plr_repl")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "!! A DIFFERENT MAJOR VERSION") || !strings.Contains(out.String(), "DIFFERENT MAJOR VERSIONS") {
		t.Errorf("a different major version:\n%s", out.String())
	}

	// Control: settings that differ, a refused license and a close scenario are shown, and none of them is a flag.
	close := basePitr("plr_repl")
	close.breach = "rto"
	stubClone(t, "sys1", factsOf("16.14", 16, 10<<20, map[string]string{"shared_buffers": "32MB", "max_connections": "20"}), nil)
	out.Reset()
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, close, false), "--clone-conn", "host=elsewhere.internal dbname=prod user=a password=hunter2", "cf_u1", "plr_repl")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, "!!") || !strings.Contains(s, "the license would REFUSE this connection") || !strings.Contains(s, "CLOSE") || !strings.Contains(s, "recorded facts differ") {
		t.Errorf("differences that are not decisive were flagged, or not shown:\n%s", s)
	}
}

func TestFidelityUmbrella_WithNoReplayTheScenarioIsPendingNotMissing(t *testing.T) {
	stubClone(t, "sys1", sameFacts(), nil)
	var out strings.Builder
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), false), "--clone-conn", goodConn, "cf_u1")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "Scenario     pending a replay") || !strings.Contains(s, "There is no replay to compare yet") || strings.Contains(s, "Scenario fidelity: replay") {
		t.Errorf("pending:\n%s", s)
	}
}

func TestFidelityUmbrella_ADimensionThatCannotBeReadIsSaidAndTheRestStillShows(t *testing.T) {
	var out strings.Builder
	if err := runCapturesFidelity(&out, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), true), "cf_u1", "plr_repl")); err != nil {
		t.Fatalf("an unreadable clone dimension must not fail the report: %v", err)
	}
	s := out.String()
	if !strings.Contains(s, "Clone        could not be read") || !strings.Contains(s, "Scenario     SAME") || !strings.Contains(s, "Environment  not on record") {
		t.Errorf("the other dimensions were lost:\n%s", s)
	}
	// A replay that was named and cannot be compared is an error, not a quiet gap.
	if err := runCapturesFidelity(io.Discard, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), false), "cf_u1", "plr_gone")); err == nil || !strings.Contains(err.Error(), "plr_gone") {
		t.Errorf("a replay that cannot be read: %v", err)
	}
	if err := runCapturesFidelity(io.Discard, captureArgs(umbrellaGateway(t, basePitr("plr_repl"), false), "cf_u1", "plr_orig")); err == nil || !strings.Contains(err.Error(), "a replay is a different run") {
		t.Errorf("the original as its own replay: %v", err)
	}
}

func TestFidelityUmbrella_RefusesArgumentsThatAreNotACaptureAndAnOptionalReplayRun(t *testing.T) {
	srv := umbrellaGateway(t, basePitr("plr_repl"), false)
	for _, bad := range [][]string{{}, {"plr_repl"}, {"cf_u1", "inc_x"}, {"cf_u1", "plr_repl", "plr_extra"}, {"plr_orig", "cf_u1"}} {
		if err := runCapturesFidelity(io.Discard, captureArgs(srv, bad...)); err == nil || !strings.Contains(err.Error(), "usage") {
			t.Errorf("arguments %v: %v, want the usage", bad, err)
		}
	}
}

func TestFidelityReportOf_AnEnvironmentThatIsNotOnRecordIsNeverAFlagButIsAlwaysAStatedLimit(t *testing.T) {
	r := fidelityReportOf(audit.CapturedFault{CaptureID: "cf_x", TargetKey: "prod", FaultImpact: "data"}, &cloneFidelity{Impact: "data"}, "", nil, true)
	if len(r.Flags) != 0 {
		t.Errorf("flags = %v", r.Flags)
	}
	found := false
	for _, l := range r.Lines {
		if l.Dimension == "Environment" && strings.HasPrefix(l.Status, "not on record") {
			found = true
		}
	}
	if !found || len(r.Lines) != 3 {
		t.Errorf("lines = %+v: want exactly three dimensions, the environment stated as not on record", r.Lines)
	}
}
