package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
)

// labGateway serves a capture on a database no drill names, and the exercises recorded for the system "sys-lab" (exempt, as a test
// database's are).
func labGateway(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			_ = json.NewEncoder(w).Encode(audit.CapturedFault{CaptureID: "cf_lab", EntryRunID: "plr_orig", TargetKey: "pgbackrest-db", FaultImpact: "data"})
		case r.URL.Path == "/api/v1/drills":
			_, _ = w.Write([]byte(`[]`))
		case r.URL.Path == "/api/v1/exercises":
			asked = append(asked, r.URL.Query().Get("system_id"))
			if r.URL.Query().Get("system_id") == "sys-lab" {
				_ = json.NewEncoder(w).Encode([]audit.ExerciseRecord{{ExerciseID: "exr_lab", License: audit.ExerciseLicenseExempt, FaultImpact: "data", FinishedAt: time.Now()}})
				return
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

func TestRunCapturesFidelity_TheConnectionsSystemIdFindsTheRunsOnATestDatabaseNoDrillNames(t *testing.T) {
	srv, asked := labGateway(t)
	stubClone(t, "sys-lab", factsOf("16.14", 16, 1, nil), nil)
	t.Setenv("HELPDESK_CLONE_CONN", "")
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(srv, "--clone-conn", secretConn, "cf_lab")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if strings.Contains(s, "NO COUNTED DRILL") || !strings.Contains(s, "a fixture, not a customer's clone") {
		t.Errorf("a test database's exempt runs were not found through the connection:\n%s", s)
	}
	if strings.Join(*asked, ",") != "sys-lab" {
		t.Errorf("exercises asked for %v, want the connection's system id", *asked)
	}
	if strings.Contains(s, "no drill gives this database's system id") {
		t.Errorf("the lookup note is shown although the connection supplied one:\n%s", s)
	}
}

func TestRunCapturesFidelity_WithoutAConnectionTheSameDatabaseHasNoRunsToShowAndSaysHow(t *testing.T) {
	srv, asked := labGateway(t)
	t.Setenv("HELPDESK_CLONE_CONN", "")
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(srv, "cf_lab")); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "NO COUNTED DRILL") || !strings.Contains(s, "give --clone-conn") || len(*asked) != 0 {
		t.Errorf("asked %v:\n%s", *asked, s)
	}
}

func TestRenderCloneFidelity_TheHeadingNamesTheImpactNotAFaultCalledThat(t *testing.T) {
	var out strings.Builder
	renderCloneFidelity(&out, cloneFidelityOf(dataCapture(), nil, nil, fidelityNow))
	if !strings.Contains(out.String(), "its fault (impact: data)") || strings.Contains(out.String(), "the data fault") {
		t.Errorf("heading:\n%s", out.String())
	}
}
