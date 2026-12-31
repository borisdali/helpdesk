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

var fidelityNow = time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

func drillRec(id, clone string, status string, finished time.Time) audit.DrillRecord {
	return audit.DrillRecord{DrillID: id, SourceKey: "prod", CloneKey: clone, SourceSystemID: "sys1", CloneSystemID: "sys1",
		CloneEndpoint: clone + ".example:5432", Status: status, Method: audit.DrillMethodPgBackRest, FinishedAt: finished,
		RestoreBytes: 3 << 30, DurationSeconds: 540, DurationSource: audit.DrillDurationObserved, BackupLabel: "20261201-000000F"}
}

func exercise(id, drill, impact string, finished time.Time) audit.ExerciseRecord {
	return audit.ExerciseRecord{ExerciseID: id, FaultID: "db-pitr-dropped-table", FaultImpact: impact, License: audit.ExerciseLicenseDrill,
		LicenseDrillID: drill, FinishedAt: finished}
}

func dataCapture() audit.CapturedFault {
	return audit.CapturedFault{CaptureID: "cf_f1", TargetKey: "prod", FaultImpact: "data"}
}

func TestCloneFidelity_OnlyAVerifiedDrillCountsAndOnlyItsOwnLaterRunsAreShown(t *testing.T) {
	d0 := fidelityNow.Add(-72 * time.Hour)
	drills := []audit.DrillRecord{
		drillRec("drl_good", "clone-a", audit.DrillVerified, d0),
		drillRec("drl_bad", "clone-b", audit.DrillRefused, d0),
	}
	ex := []audit.ExerciseRecord{
		exercise("exr_after", "drl_good", "data", d0.Add(time.Hour)),      // counts
		exercise("exr_before", "drl_good", "data", d0.Add(-time.Hour)),    // before the drill finished: not "since"
		exercise("exr_runtime", "drl_good", "runtime", d0.Add(time.Hour)), // changes nothing it runs on
		exercise("exr_other", "drl_other", "data", d0.Add(time.Hour)),     // another drill's clone
		{ExerciseID: "exr_lab", License: audit.ExerciseLicenseExempt, FaultImpact: "data", FinishedAt: d0.Add(time.Hour)},
	}
	f := cloneFidelityOf(dataCapture(), drills, ex, fidelityNow)
	if len(f.Drills) != 1 || f.Drills[0].Drill.DrillID != "drl_good" || f.Uncounted != 1 {
		t.Fatalf("drills = %+v uncounted %d: only the verified one counts", f.Drills, f.Uncounted)
	}
	if got := f.Drills[0].DestructiveRun; len(got) != 1 || got[0].ExerciseID != "exr_after" {
		t.Errorf("runs since = %+v, want only exr_after", got)
	}
	if len(f.Exempt) != 1 || f.Exempt[0].ExerciseID != "exr_lab" {
		t.Errorf("exempt = %+v", f.Exempt)
	}
	if !f.Drills[0].SystemMatched || f.Drills[0].Age != 72*time.Hour {
		t.Errorf("system matched %v age %v", f.Drills[0].SystemMatched, f.Drills[0].Age)
	}
}

func TestCloneFidelity_DrillsComeNewestFirstAndAMismatchedSystemIsSaid(t *testing.T) {
	old := drillRec("drl_old", "clone-a", audit.DrillVerified, fidelityNow.Add(-90*24*time.Hour))
	young := drillRec("drl_new", "clone-b", audit.DrillVerifiedWithWarnings, fidelityNow.Add(-time.Hour))
	young.CloneSystemID = "sys-other"
	f := cloneFidelityOf(dataCapture(), []audit.DrillRecord{old, young}, nil, fidelityNow)
	if len(f.Drills) != 2 || f.Drills[0].Drill.DrillID != "drl_new" {
		t.Fatalf("order = %+v", f.Drills)
	}
	var out strings.Builder
	renderCloneFidelity(&out, f)
	s := out.String()
	for _, want := range []string{"Drill of the source, clone clone-b", "Earlier drill, clone clone-a", "NOT shown to match", "recorded the same one for the source and this clone", "verified with warnings"} {
		if !strings.Contains(s, want) {
			t.Errorf("the render lacks %q:\n%s", want, s)
		}
	}
}

func TestRenderCloneFidelity_SaysWhatIsNotOnRecordAndNeverCallsItClose(t *testing.T) {
	cases := map[string]cloneFidelity{
		"a drill": cloneFidelityOf(dataCapture(), []audit.DrillRecord{drillRec("drl_good", "clone-a", audit.DrillVerified, fidelityNow.Add(-time.Hour))},
			[]audit.ExerciseRecord{exercise("exr_1", "drl_good", "data", fidelityNow.Add(-time.Minute))}, fidelityNow),
		"no drill":    cloneFidelityOf(dataCapture(), nil, nil, fidelityNow),
		"only a lab":  cloneFidelityOf(dataCapture(), nil, []audit.ExerciseRecord{{ExerciseID: "exr_lab", License: audit.ExerciseLicenseExempt, FaultImpact: "data"}}, fidelityNow),
		"runtime":     cloneFidelityOf(audit.CapturedFault{CaptureID: "cf_r", TargetKey: "prod", FaultImpact: "runtime"}, nil, nil, fidelityNow),
		"no database": cloneFidelityOf(audit.CapturedFault{CaptureID: "cf_n", FaultImpact: "data"}, nil, nil, fidelityNow),
	}
	for name, f := range cases {
		var out strings.Builder
		renderCloneFidelity(&out, f)
		s := out.String()
		if !strings.Contains(s, "Not on record, so not claimed") || !strings.Contains(s, "the source's size now") {
			t.Errorf("%s: no 'not on record' section:\n%s", name, s)
		}
		for _, banned := range []string{"close enough", "faithful", "representative", "same as production"} {
			if strings.Contains(strings.ToLower(s), banned) {
				t.Errorf("%s: the report makes a claim it cannot support (%q):\n%s", name, banned, s)
			}
		}
	}
	var out strings.Builder
	renderCloneFidelity(&out, cases["no drill"])
	if !strings.Contains(out.String(), "NO COUNTED DRILL for prod") {
		t.Errorf("no drill:\n%s", out.String())
	}
	out.Reset()
	renderCloneFidelity(&out, cases["only a lab"])
	if strings.Contains(out.String(), "NO COUNTED DRILL") || !strings.Contains(out.String(), "a fixture, not a customer's clone") {
		t.Errorf("a lab target is not a missing drill:\n%s", out.String())
	}
	out.Reset()
	renderCloneFidelity(&out, cases["runtime"])
	if !strings.Contains(out.String(), "needs no clone") || strings.Contains(out.String(), "NO COUNTED DRILL") {
		t.Errorf("runtime:\n%s", out.String())
	}
	out.Reset()
	renderCloneFidelity(&out, cases["a drill"])
	if !strings.Contains(out.String(), "the clone is as they left it, not as the drill verified it") {
		t.Errorf("a clone a destructive run has used must say so:\n%s", out.String())
	}
}

func TestRunCapturesFidelity_ReadsTheCaptureThenTheDrillsThenTheExercisesOfTheirSystem(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			_ = json.NewEncoder(w).Encode(dataCapture())
		case r.URL.Path == "/api/v1/drills":
			_ = json.NewEncoder(w).Encode([]audit.DrillRecord{drillRec("drl_good", "clone-a", audit.DrillVerified, time.Now().Add(-time.Hour))})
		case r.URL.Path == "/api/v1/exercises":
			_ = json.NewEncoder(w).Encode([]audit.ExerciseRecord{exercise("exr_after", "drl_good", "data", time.Now())})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(srv, "cf_f1")); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(paths, " ")
	for _, want := range []string{"/api/v1/captures/cf_f1", "/api/v1/drills?current=true&limit=100&source=prod", "/api/v1/exercises?limit=500&system_id=sys1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("requests %v lack %q", paths, want)
		}
	}
	if !strings.Contains(out.String(), "1 run(s) that change what they run on") {
		t.Errorf("the exercise on the clone is not shown:\n%s", out.String())
	}
	if err := runCapturesFidelityClone(&out, captureArgs(srv, "plr_c1")); err == nil {
		t.Error("a run id was taken for a capture")
	}
}

func TestRunCapturesFidelity_ExercisesThatCannotBeReadAreSaidNotHidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/captures/"):
			_ = json.NewEncoder(w).Encode(dataCapture())
		case r.URL.Path == "/api/v1/drills":
			_ = json.NewEncoder(w).Encode([]audit.DrillRecord{drillRec("drl_good", "clone-a", audit.DrillVerified, time.Now().Add(-time.Hour))})
		default:
			http.Error(w, "boom", http.StatusInternalServerError)
		}
	}))
	t.Cleanup(srv.Close)
	var out strings.Builder
	if err := runCapturesFidelityClone(&out, captureArgs(srv, "cf_f1")); err != nil {
		t.Fatalf("a failed exercise read must not fail the report: %v", err)
	}
	if !strings.Contains(out.String(), "could not be read") || !strings.Contains(out.String(), "not shown") {
		t.Errorf("the missing exercises are not mentioned:\n%s", out.String())
	}
}

func TestCaptureSubcommand_KnowsFidelity(t *testing.T) {
	for _, name := range []string{"fidelity", "fidelity-clone"} {
		if sub, _, ok := captureSubcommand([]string{name, "cf_x"}); !ok || sub != name {
			t.Errorf("%s is not a subcommand: %q %v", name, sub, ok)
		}
	}
}
