package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

func factsOf(version string, major int, bytes int64, settings map[string]string, ext ...string) *audit.SourceFacts {
	return &audit.SourceFacts{CollectedAt: time.Date(2026, 12, 29, 17, 59, 0, 0, time.UTC), ServerVersion: version, ServerMajor: major,
		DatabaseBytes: bytes, Settings: settings, Extensions: ext}
}

func TestCompareFacts_ReportsEachDifferenceWithBothValuesAndOnlyAMajorVersionIsDecisive(t *testing.T) {
	src := factsOf("16.14", 16, 100<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "100", "wal_level": "replica", "work_mem": "4MB"}, "plpgsql", "pg_stat_statements")
	clone := factsOf("16.13", 16, 90<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "20", "wal_level": "replica", "random_page_cost": "4"}, "plpgsql")
	c := compareFacts(src, clone)
	if !c.MajorSame {
		t.Error("16.14 and 16.13 are the same major version: a minor release is not decisive")
	}
	got := map[string]factRow{}
	for _, r := range c.Rows {
		got[r.Name] = r
	}
	for name, want := range map[string]string{"shared_buffers": factSame, "wal_level": factSame, "max_connections": factDiffers, "work_mem": factOnlySource,
		"random_page_cost": factOnlyClone, "extensions": factDiffers} {
		if got[name].Result != want {
			t.Errorf("%s = %+v, want %q", name, got[name], want)
		}
	}
	if r := got["max_connections"]; r.Source != "100" || r.Clone != "20" {
		t.Errorf("a difference must carry both values: %+v", r)
	}
	if _, listed := got["block_size"]; listed {
		t.Error("a setting neither side has was listed")
	}
	var out strings.Builder
	renderFactsComparison(&out, c)
	s := out.String()
	for _, want := range []string{"the same major version", "0.90×", "max_connections", "source 100", "clone 20", "only on the source", "2 the same, 4 not"} {
		if !strings.Contains(s, want) {
			t.Errorf("the render lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "shared_buffers") {
		t.Errorf("a setting that matches is listed among the differences:\n%s", s)
	}
}

func TestCompareFacts_ADifferentMajorVersionIsSaidInWordsAndASizeNotRecordedIsNotCompared(t *testing.T) {
	src := factsOf("16.14", 16, 0, nil)
	clone := factsOf("15.8", 15, 5<<20, nil)
	c := compareFacts(src, clone)
	var out strings.Builder
	renderFactsComparison(&out, c)
	if c.MajorSame || !strings.Contains(out.String(), "DIFFERENT MAJOR VERSIONS") || !strings.Contains(out.String(), "not the same failure") {
		t.Errorf("major differs:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "not compared (one side did not record it)") {
		t.Errorf("a size of zero is treated as a size:\n%s", out.String())
	}
	for _, banned := range []string{"close enough", "representative", "faithful"} {
		if strings.Contains(strings.ToLower(out.String()), banned) {
			t.Errorf("the report makes a claim it cannot support: %q", banned)
		}
	}
}

// factsGateway serves a capture, one verified drill of the source (system id sys1), and the original incident with or without facts.
func factsGateway(t *testing.T, withFacts bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			_ = json.NewEncoder(w).Encode(audit.CapturedFault{CaptureID: "cf_f1", EntryRunID: "plr_orig", TargetKey: "prod", FaultImpact: "data"})
		case r.URL.Path == "/api/v1/drills":
			// The source is at prod.internal and its drilled clone at clone.internal, both of system "sys1".
			d := drillRec("drl_good", "clone-a", audit.DrillVerified, time.Now().Add(-time.Hour))
			d.CloneEndpoint, d.SourceEndpoint = "clone.internal:5432", "prod.internal:5432"
			_ = json.NewEncoder(w).Encode([]audit.DrillRecord{d})
		case r.URL.Path == "/api/v1/exercises":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/v1/incidents/plr_orig":
			inc := &audit.Incident{IncidentID: "inc_o", EntryRunID: "plr_orig", TargetKey: "prod"}
			if withFacts {
				inc.SourceFacts = factsOf("16.14", 16, 100<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "100"}, "plpgsql")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"incident_id": "inc_o", "triage": map[string]any{"run_id": "plr_orig", "playbook": "pbs_x"}, "incident_record": inc})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func stubClone(t *testing.T, sysID string, facts *audit.SourceFacts, err error) {
	t.Helper()
	oldF, oldS := readCloneFacts, readCloneSystemID
	t.Cleanup(func() { readCloneFacts, readCloneSystemID = oldF, oldS })
	readCloneFacts = func(ctx context.Context, conn string) (*audit.SourceFacts, error) { return facts, err }
	readCloneSystemID = func(ctx context.Context, conn string) (string, error) { return sysID, err }
}

const secretConn = "host=clone.internal dbname=prod user=app password=hunter2"

func TestRunCapturesFidelity_ComparesTheCloneWithTheSourceFactsAndTiesItToTheSource(t *testing.T) {
	stubClone(t, "sys1", factsOf("16.14", 16, 90<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "20"}, "plpgsql"), nil)
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(factsGateway(t, true), "--clone-conn", secretConn, "cf_f1")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	for _, want := range []string{"WOULD BE LICENSED as a verified clone, under drill drl_good", "the license's own check", "Database facts:", "the same major version",
		"max_connections", "source 100", "clone 20", "the host the database runs on"} {
		if !strings.Contains(s, want) {
			t.Errorf("lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "hunter2") || strings.Contains(s, "password") {
		t.Errorf("the connection string is in the output:\n%s", s)
	}
}

// What the license refuses, the report must not call a clone: the source itself answers with the source's system id and is no clone.
func TestRunCapturesFidelity_TheSourceItselfAndAClonePointedAtElsewhereAreRefusedAsTheLicenseWouldRefuseThem(t *testing.T) {
	stubClone(t, "sys1", factsOf("16.14", 16, 100<<20, map[string]string{"shared_buffers": "128MB", "max_connections": "100"}, "plpgsql"), nil)
	for name, conn := range map[string]string{
		"the source itself":                   "host=prod.internal dbname=prod user=app password=hunter2",
		"another database of the same system": "host=elsewhere.internal dbname=prod user=app password=hunter2",
	} {
		var out strings.Builder
		if err := runCapturesFidelityClone(&out, captureArgs(factsGateway(t, true), "--clone-conn", conn, "cf_f1")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s := out.String()
		if !strings.Contains(s, "WOULD BE REFUSED") || strings.Contains(s, "WOULD BE LICENSED") || strings.Contains(s, "restore of the source") {
			t.Errorf("%s was not refused:\n%s", name, s)
		}
		if strings.Contains(s, "hunter2") {
			t.Errorf("%s: the password is in the output:\n%s", name, s)
		}
	}
}

func TestRunCapturesFidelity_ACloneThatIsNotARestoreOfTheSourceIsShoutedNotCompared(t *testing.T) {
	stubClone(t, "some-other-system", factsOf("16.14", 16, 90<<20, nil), nil)
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(factsGateway(t, true), "--clone-conn", secretConn, "cf_f1")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "DIFFERENT SYSTEM ID") || !strings.Contains(out.String(), "WOULD BE REFUSED") || strings.Contains(out.String(), "WOULD BE LICENSED") {
		t.Errorf("a different system was read as the clone:\n%s", out.String())
	}
}

func TestRunCapturesFidelity_WhatCannotBeComparedIsSaidWhyAndNothingIsCompared(t *testing.T) {
	stubClone(t, "sys1", factsOf("16.14", 16, 1, nil), nil)
	cases := map[string]struct {
		srv  *httptest.Server
		args []string
		want string
	}{
		"the incident has no facts": {factsGateway(t, false), []string{"--clone-conn", secretConn, "cf_f1"}, "HELPDESK_AUTO_INCIDENT_BUNDLE=true"},
		"no clone connection given": {factsGateway(t, true), []string{"cf_f1"}, "--clone-conn"},
	}
	for name, tc := range cases {
		t.Setenv("HELPDESK_CLONE_CONN", "")
		var out strings.Builder
		if err := runCapturesFidelityClone(&out, captureArgs(tc.srv, tc.args...)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "the same major version") {
			t.Errorf("%s: want %q and no comparison:\n%s", name, tc.want, out.String())
		}
	}
}

func TestRunCapturesFidelity_AnUnreadableCloneIsSaidWithoutTheConnectionString(t *testing.T) {
	stubClone(t, "", nil, fmt.Errorf("psql: could not connect using %s: connection refused", secretConn))
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(factsGateway(t, true), "--clone-conn", secretConn, "cf_f1")); err != nil {
		t.Fatalf("an unreadable clone must not fail the report: %v", err)
	}
	if !strings.Contains(out.String(), "could not be read") || !strings.Contains(out.String(), "connection refused") {
		t.Errorf("the failure is not said:\n%s", out.String())
	}
	if strings.Contains(out.String(), "hunter2") || strings.Contains(out.String(), "password=") {
		t.Errorf("the connection string leaked through the error:\n%s", out.String())
	}
}

func TestRunCapturesFidelity_TheCloneConnectionComesFromTheEnvironmentToo(t *testing.T) {
	stubClone(t, "sys1", factsOf("16.14", 16, 90<<20, map[string]string{"shared_buffers": "128MB"}, "plpgsql"), nil)
	t.Setenv("HELPDESK_CLONE_CONN", secretConn)
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(factsGateway(t, true), "cf_f1")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "the same major version") {
		t.Errorf("the environment's connection was not used:\n%s", out.String())
	}
}
