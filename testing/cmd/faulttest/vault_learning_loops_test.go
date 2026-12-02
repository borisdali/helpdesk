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

func version(v string, runs int, success, steps, secs float64) versionStats {
	return versionStats{Version: v, TotalRuns: runs, ResolutionRate: success, AvgStepCount: steps, AvgRecoverySecs: secs}
}

func TestAssessPlaybookLoop_Verdicts(t *testing.T) {
	cases := []struct {
		name     string
		versions []versionStats
		verdict  string
	}{
		{"no versions", nil, learningNotEnough},
		{"one version", []versionStats{version("1.0", 20, 0.9, 5, 30)}, learningNotEnough},
		{"the later version has too few runs", []versionStats{version("1.0", 20, 0.5, 8, 60), version("1.1", 4, 0.9, 4, 20)}, learningNotEnough},
		{"better on every measure", []versionStats{version("1.0", 10, 0.5, 8, 60), version("1.1", 10, 0.9, 4, 30)}, learningImproving},
		{"worse on every measure", []versionStats{version("1.0", 10, 0.9, 4, 30), version("1.1", 10, 0.5, 8, 60)}, learningWorse},
		{"better and worse", []versionStats{version("1.0", 10, 0.5, 4, 30), version("1.1", 10, 0.9, 8, 30)}, playbookMixed},
		{"within noise", []versionStats{version("1.0", 10, 0.9, 5, 30), version("1.1", 10, 0.92, 5.4, 31)}, learningFlat},
	}
	for _, c := range cases {
		if got := assessPlaybookLoop("pbs_x", c.versions); got.Verdict != c.verdict {
			t.Errorf("%s: verdict = %s, want %s (changes %+v)", c.name, got.Verdict, c.verdict, got.Changes)
		}
	}
}

func TestAssessPlaybookLoop_ThresholdsAndOrdering(t *testing.T) {
	steps := func(to float64) string {
		l := assessPlaybookLoop("pbs_x", []versionStats{version("1.0", 10, 0.9, 10, 0), version("1.1", 10, 0.9, to, 0)})
		for _, c := range l.Changes {
			if c.Name == "steps" {
				return c.Direction
			}
		}
		return "missing"
	}
	for to, want := range map[float64]string{7.9: "better", 8.5: "same", 11.5: "same", 12.1: "worse"} {
		if got := steps(to); got != want {
			t.Errorf("steps 10 -> %.1f = %s, want %s", to, got, want)
		}
	}
	success := func(to float64) string {
		l := assessPlaybookLoop("pbs_x", []versionStats{version("1.0", 10, 0.5, 0, 0), version("1.1", 10, to, 0, 0)})
		return l.Changes[0].Direction
	}
	for to, want := range map[float64]string{0.61: "better", 0.55: "same", 0.39: "worse"} {
		if got := success(to); got != want {
			t.Errorf("success 0.50 -> %.2f = %s, want %s", to, got, want)
		}
	}

	// The stats arrive in string order, so 1.10 comes before 1.2: the baseline is
	// still the earlier release and the latest is 1.10.
	l := assessPlaybookLoop("pbs_x", []versionStats{
		version("1.10", 10, 0.9, 4, 30), version("1.2", 10, 0.5, 8, 60), version("1.9", 10, 0.7, 6, 45),
	})
	if l.Baseline == nil || l.Baseline.Version != "1.2" || l.Latest.Version != "1.10" {
		t.Fatalf("baseline/latest = %+v / %+v, want 1.2 / 1.10", l.Baseline, l.Latest)
	}
	if got := []string{l.Versions[0].Version, l.Versions[1].Version, l.Versions[2].Version}; got[0] != "1.2" || got[1] != "1.9" || got[2] != "1.10" {
		t.Errorf("versions are listed oldest first: %v", got)
	}
	if l.Verdict != learningImproving {
		t.Errorf("verdict = %s", l.Verdict)
	}
}

func TestAssessPlaybookLoop_ScoresNeedEnoughEvaluations(t *testing.T) {
	a, b := version("1.0", 10, 0.9, 5, 30), version("1.1", 10, 0.9, 5, 30)
	a.AvgDiagnosisScore, a.DiagEvalCount = 0.4, 10
	b.AvgDiagnosisScore, b.DiagEvalCount = 0.9, 2 // too few evaluations to trust
	for _, c := range assessPlaybookLoop("pbs_x", []versionStats{a, b}).Changes {
		if c.Name == "diagnosis score" {
			t.Errorf("a score from %d evaluations is not compared", b.DiagEvalCount)
		}
	}
	b.DiagEvalCount = 10
	var found bool
	for _, c := range assessPlaybookLoop("pbs_x", []versionStats{a, b}).Changes {
		if c.Name == "diagnosis score" {
			found = true
			if c.Direction != "better" || c.From != "40%" || c.To != "90%" {
				t.Errorf("diagnosis score change = %+v", c)
			}
		}
	}
	if !found {
		t.Error("with enough evaluations on both sides the score is compared")
	}
}

func TestFormatPlaybookLoop(t *testing.T) {
	vs := []versionStats{version("1.10", 10, 0.9, 4, 30), version("1.2", 10, 0.5, 8, 60), version("1.5", 3, 0.7, 6, 45)}
	vs[0].IsActive = true
	out := formatPlaybookLoop(assessPlaybookLoop("pbs_connection_remediate", vs))
	for _, want := range []string{
		"Playbook loop: pbs_connection_remediate",
		"1.10 *", "← baseline", "← latest judged", "(under 5 runs, not judged)",
		"1.2 (10 runs) against 1.10 (10 runs):",
		"success", "50% →", "90%", "steps", "8.0", "4.0", "better",
		"Improving.",
		"fault-injection runs",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if i, j := strings.Index(out, "\n  1.2 "), strings.Index(out, "\n  1.5 "); i < 0 || j < 0 || i > j {
		t.Errorf("versions are listed in release order:\n%s", out)
	}

	short := formatPlaybookLoop(assessPlaybookLoop("pbs_x", []versionStats{version("1.0", 20, 0.9, 5, 30)}))
	if !strings.Contains(short, "Not enough versions to say whether this playbook is improving: it takes two with at least 5 runs each.") {
		t.Errorf("one version:\n%s", short)
	}
	if empty := formatPlaybookLoop(assessPlaybookLoop("pbs_x", nil)); !strings.Contains(empty, "No run history for this series.") {
		t.Errorf("none:\n%s", empty)
	}
}

// resolvedIncident is a resolved incident of a failure class whose runs worked for
// the given seconds, in two runs with a wait between them.
func resolvedIncident(id, class string, at time.Time, work int, draft bool) audit.IncidentWithSeries {
	half := time.Duration(work) * time.Second / 2
	inc := &audit.Incident{
		IncidentID: id, EntryRunID: "plr_" + id, Status: audit.IncidentStatusResolved, Attribution: class, Origin: "real",
		DetectedAt: at, ResolvedAt: at.Add(time.Duration(work)*time.Second + 90*time.Second),
	}
	if draft {
		inc.DraftPlaybookID = "pb_draft"
	}
	return audit.IncidentWithSeries{Incident: inc, Runs: []audit.RunSpan{
		{StartedAt: at, CompletedAt: at.Add(half)},
		{StartedAt: at.Add(half + 90*time.Second), CompletedAt: at.Add(half + 90*time.Second + half)},
	}}
}

func TestWorkSecondsLeavesOutTheWait(t *testing.T) {
	inc := resolvedIncident("a", "x", time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), 100, false)
	if got := workSeconds(inc.Runs); got != 100 {
		t.Errorf("work = %d, want 100 (the 90s wait between the runs is not work)", got)
	}
	if got := workSeconds([]audit.RunSpan{{StartedAt: time.Now()}, {CompletedAt: time.Now()}}); got != 0 {
		t.Errorf("a run with no start or no end has no work time, got %d", got)
	}
}

func TestRecurrenceGroups(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return t0.Add(time.Duration(n) * 24 * time.Hour) }
	l := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		// Four of one class, later ones faster; listed out of order.
		resolvedIncident("c3", "missing-data-directory", day(3), 100, true),
		resolvedIncident("c1", "missing-data-directory", day(0), 400, false),
		resolvedIncident("c4", "missing-data-directory", day(4), 120, false),
		resolvedIncident("c2", "missing-data-directory", day(1), 200, true),
		// Three of another, no faster.
		resolvedIncident("o1", "oom-kill", day(0), 100, false),
		resolvedIncident("o2", "oom-kill", day(1), 110, false),
		resolvedIncident("o3", "oom-kill", day(2), 95, false),
		// Three, slower.
		resolvedIncident("w1", "wal-disk-full", day(0), 100, false),
		resolvedIncident("w2", "wal-disk-full", day(1), 200, false),
		resolvedIncident("w3", "wal-disk-full", day(2), 220, false),
		// Seen twice: too few to judge. Seen once.
		resolvedIncident("p1", "pg-hba", day(0), 100, false),
		resolvedIncident("p2", "pg-hba", day(1), 50, false),
		resolvedIncident("s1", "single", day(0), 100, false),
		// Left out or counted apart.
		resolvedIncident("u1", "", day(0), 100, false),
		resolvedIncident("u2", "UNKNOWN", day(0), 100, false),
		{Incident: &audit.Incident{IncidentID: "open", Status: audit.IncidentStatusOpen, Attribution: "oom-kill"}},
		{Incident: &audit.Incident{IncidentID: "nowork", Status: audit.IncidentStatusResolved, Attribution: "oom-kill", DetectedAt: day(5)}},
		{Incident: nil},
	}}
	groups, unattributed := recurrenceGroups(l)
	if unattributed != 2 {
		t.Errorf("unattributed = %d, want 2", unattributed)
	}
	byClass := map[string]recurrenceGroup{}
	var order []string
	for _, g := range groups {
		byClass[g.Attribution] = g
		order = append(order, g.Attribution)
	}
	if strings.Join(order, ",") != "missing-data-directory,oom-kill,pg-hba,single,wal-disk-full" {
		t.Errorf("groups are sorted by class: %v", order)
	}

	m := byClass["missing-data-directory"]
	if len(m.Occurrences) != 4 || m.Occurrences[0].IncidentID != "c1" || m.Occurrences[3].IncidentID != "c4" {
		t.Fatalf("occurrences are oldest first: %+v", m.Occurrences)
	}
	if m.Verdict != recurrenceFaster || m.FirstSeconds != 400 || m.LaterMedian != 120 {
		t.Errorf("missing-data-directory: %s, first %d, later median %.0f; want faster, 400, 120", m.Verdict, m.FirstSeconds, m.LaterMedian)
	}
	if !m.Occurrences[1].DraftCaptured || m.Occurrences[0].DraftCaptured {
		t.Error("an occurrence that produced a draft says so")
	}
	if got := m.Occurrences[0].WallSeconds; got != 490 {
		t.Errorf("wall = %d, want 490 (work 400 + the 90s wait)", got)
	}
	for class, want := range map[string]string{
		"oom-kill": recurrenceSame, "wal-disk-full": recurrenceSlower, "pg-hba": learningNotEnough, "single": learningNotEnough,
	} {
		if got := byClass[class].Verdict; got != want {
			t.Errorf("%s: verdict = %s, want %s", class, got, want)
		}
	}
	if n := len(byClass["oom-kill"].Occurrences); n != 3 {
		t.Errorf("oom-kill: an open incident and one with no work time are not occurrences, got %d", n)
	}
}

func TestRecurrenceGroups_Boundaries(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	verdict := func(first, later int) string {
		l := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
			resolvedIncident("a", "c", t0, first, false),
			resolvedIncident("b", "c", t0.Add(time.Hour), later, false),
			resolvedIncident("d", "c", t0.Add(2*time.Hour), later, false),
		}}
		g, _ := recurrenceGroups(l)
		return g[0].Verdict
	}
	for _, c := range []struct {
		later int
		want  string
	}{{74, recurrenceFaster}, {75, recurrenceSame}, {133, recurrenceSame}, {134, recurrenceSlower}} {
		if got := verdict(100, c.later); got != c.want {
			t.Errorf("first 100, later %d: %s, want %s", c.later, got, c.want)
		}
	}
	if g, n := recurrenceGroups(nil); len(g) != 0 || n != 0 {
		t.Error("no listing, no groups")
	}
}

func TestFormatRecurrence(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	l := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		resolvedIncident("a", "missing-data-directory", t0, 400, false),
		resolvedIncident("b", "missing-data-directory", t0.Add(24*time.Hour), 200, true),
		resolvedIncident("c", "missing-data-directory", t0.Add(48*time.Hour), 100, false),
		resolvedIncident("s", "oom-kill", t0, 60, false),
		resolvedIncident("u", "", t0, 60, false),
	}}
	groups, un := recurrenceGroups(l)
	out := formatRecurrence("prod", "all", groups, un)
	for _, want := range []string{
		"Recurrence loop: prod",
		"4 resolved incident(s) in 2 failure class(es) (real and fault-injection incidents)",
		"missing-data-directory", "6m 40s", "2m 30s", "faster",
		"seen once",
		"worked 6m 40s", "draft captured", "[real]",
		// each occurrence names its entry run, the id `vault incidents` takes
		"plr_a", "plr_b", "plr_c",
		"1 resolved incident(s) have no root-cause class and cannot be grouped.",
		"not shown to be the work of",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	two := &audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		resolvedIncident("a", "pg-hba", t0, 100, false), resolvedIncident("b", "pg-hba", t0.Add(time.Hour), 50, false),
	}}
	g, _ := recurrenceGroups(two)
	if got := formatRecurrence("prod", "real", g, 0); !strings.Contains(got, "seen 2 times: it takes 3 to say") {
		t.Errorf("two occurrences make no claim:\n%s", got)
	}
	if got := formatRecurrence("prod", "real", nil, 0); !strings.Contains(got, "No resolved incident with a root-cause class among the real incidents.") {
		t.Errorf("none:\n%s", got)
	}
}

func TestLearningPlaybook(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/version-stats"):
			json.NewEncoder(w).Encode(map[string]any{"versions": []versionStats{ //nolint:errcheck
				version("1.10", 10, 0.9, 4, 30), version("1.2", 10, 0.5, 8, 60),
			}})
		default:
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []any{}}) //nolint:errcheck
		}
	}))
	defer srv.Close()
	out, err := learningPlaybook(srv.URL, "key", "pbs_connection_remediate")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Playbook loop: pbs_connection_remediate") || !strings.Contains(out, "Improving.") {
		t.Errorf("output:\n%s", out)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusNotFound) }))
	defer bad.Close()
	if _, err := learningPlaybook(bad.URL, "key", "pbs_nope"); err == nil {
		t.Error("a gateway error is returned")
	}
}

func TestLearningReport_IncludesTheRecurrenceLoop(t *testing.T) {
	t0 := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	gw := newFakeIncidentGateway(t)
	gw.listing = audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		resolvedIncident("a", "oom-kill", t0, 100, false),
		resolvedIncident("b", "oom-kill", t0.Add(time.Hour), 50, false),
	}}
	for i := range gw.listing.Incidents {
		gw.listing.Incidents[i].EntryRunID = "plr_" + gw.listing.Incidents[i].IncidentID
		gw.listing.Incidents[i].TargetKey = "prod"
	}
	out, err := learningReport(gw.srv.URL, "key", "prod", "real", 200)
	if err != nil {
		t.Fatal(err)
	}
	if gw.lastQuery.Get("include") != "runs" {
		t.Errorf("the runs are asked for, the recurrence loop is made from them: %v", gw.lastQuery)
	}
	// The third loop is read per series, so the report points to it.
	for _, want := range []string{"Recovery-estimate loop: prod", "Recurrence loop: prod", "oom-kill", "seen 2 times", "vault learning --series <series-id>"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// A rate and an average read the same wherever a version's stats are shown: the
// versions table, the list sub-rows' helper and the playbook loop all round to the
// nearest, none truncates (76.9% was 76% in one and 77% in another).
func TestVersionStatsFormattingAgrees(t *testing.T) {
	if got := pctText(0.769); got != "77%" {
		t.Errorf("pctText(0.769) = %q, want 77%%", got)
	}
	if got := pctText(1); got != "100%" {
		t.Errorf("pctText(1) = %q", got)
	}
	if got := formatDuration(28.6); got != "29s" {
		t.Errorf("formatDuration(28.6) = %q, want 29s (rounded, not truncated)", got)
	}
	if got := formatDuration(59.6); got != "1m0s" {
		t.Errorf("formatDuration(59.6) = %q, want 1m0s", got)
	}

	vs := []versionStats{
		{Version: "1.5", TotalRuns: 13, ResolutionRate: 0.769, AvgStepCount: 5, AvgRecoverySecs: 28.6},
		{Version: "1.6", TotalRuns: 6, ResolutionRate: 1, AvgStepCount: 5.5, AvgRecoverySecs: 33.6, IsActive: true},
	}
	table := captureStdout(func() { printVersionTable("", vs) })
	loop := formatPlaybookLoop(assessPlaybookLoop("pbs_x", vs))
	for _, want := range []string{"77%", "29s", "34s"} {
		if !strings.Contains(table, want) {
			t.Errorf("the versions table lacks %q:\n%s", want, table)
		}
		if !strings.Contains(loop, want) {
			t.Errorf("the playbook loop lacks %q:\n%s", want, loop)
		}
	}
	if strings.Contains(table, "76%") || strings.Contains(table, "28s") {
		t.Errorf("the versions table truncates:\n%s", table)
	}
}

// The verdict is followed by what it rests on, so "Improving" from one rate while the
// steps and the time did not move cannot be read as more than it is.
func TestFormatPlaybookLoop_SaysWhatTheVerdictRestsOn(t *testing.T) {
	base := version("1.0", 13, 0.77, 5.0, 29)
	next := version("1.1", 6, 1.0, 5.5, 34)
	out := formatPlaybookLoop(assessPlaybookLoop("pbs_x", []versionStats{base, next}))
	for _, want := range []string{"Improving.", "Better: success. Same: steps, run time.", "a version's figures are only as clean as its runs"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if got := changeSummary(nil); got != "" {
		t.Errorf("no changes, no summary, got %q", got)
	}
	if got := changeSummary([]metricChange{{Name: "steps", Direction: "worse"}, {Name: "success", Direction: "better"}}); got != "Better: success. Worse: steps." {
		t.Errorf("changeSummary = %q", got)
	}
}
