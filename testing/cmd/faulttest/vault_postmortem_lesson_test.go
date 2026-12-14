package main

import (
	"encoding/json"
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

// A lesson is what a person now knows, in their own words: the first thing the postmortem records
// that a machine did not write.

const lessonText = "On this server never restore the full backup: take the incremental from the night before, it needs a third of the time."

func TestPostmortemWith_LessonFilesThePersonsWordsAndTheGeneratedFlagsAsSeparateNotes(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	var progress strings.Builder
	out, err := postmortemWith(&progress, pmCfg(g, "alice@example.com"), "plr_b3", postmortemOpts{Lesson: "  " + lessonText + "  "})
	if err != nil {
		t.Fatal(err)
	}
	if g.posts != 4 {
		t.Fatalf("filed %d note(s), want 3 generated follow-ups and the lesson", g.posts)
	}
	var lesson *audit.SiteNote
	for i, n := range g.notes {
		if n.Text == lessonText {
			lesson = &g.notes[i]
		}
		if n.Source != audit.NotePostmortem || n.RunID != "plr_b3" || n.CreatedBy != "alice@example.com" || n.Status != audit.NoteProposed {
			t.Errorf("note = %+v, want a proposed postmortem note on plr_b3 by alice", n)
		}
	}
	if lesson == nil {
		t.Fatalf("the person's words, trimmed and otherwise untouched, were not filed: %+v", g.notes)
	}
	if lesson.SeriesID != "pbs_restore" {
		t.Errorf("the lesson is on %q, want the series that carried out the recovery, pbs_restore", lesson.SeriesID)
	}
	for _, want := range []string{"Filed 3 proposed follow-up note(s)", "Filed the lesson as ", "under pbs_restore"} {
		if !strings.Contains(progress.String(), want) {
			t.Errorf("progress lacks %q:\n%s", want, progress.String())
		}
	}
	// The report shows the lesson, as a lesson, and does not list the generated follow-ups as one.
	if !strings.Contains(out, "Lessons people recorded from this incident, in their own words") || !strings.Contains(out, lessonText) {
		t.Errorf("the report does not show the lesson:\n%s", out)
	}
	if n := strings.Count(out, "(proposed, by alice@example.com, on pbs_restore)"); n != 1 {
		t.Errorf("%d lesson line(s) in the report, want exactly the one lesson (the generated follow-ups are not lessons):\n%s", n, out)
	}
}

func TestPostmortemWith_LessonIsIdempotent(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	cfg := pmCfg(g, "alice@example.com")
	if _, err := postmortemWith(io.Discard, cfg, "plr_b3", postmortemOpts{Lesson: lessonText}); err != nil {
		t.Fatal(err)
	}
	var progress strings.Builder
	if _, err := postmortemWith(&progress, cfg, "plr_b3", postmortemOpts{Lesson: lessonText}); err != nil {
		t.Fatal(err)
	}
	if g.posts != 4 {
		t.Errorf("%d notes after asking twice, want 4: the same words on the same run are one note", g.posts)
	}
	if !strings.Contains(progress.String(), "The lesson is already filed as ") {
		t.Errorf("progress = %q", progress.String())
	}
	// A different lesson on the same run is another note.
	if _, err := postmortemWith(io.Discard, cfg, "plr_b3", postmortemOpts{Lesson: lessonText + " Also check the archive first."}); err != nil {
		t.Fatal(err)
	}
	if g.posts != 5 {
		t.Errorf("%d notes after a second, different lesson, want 5", g.posts)
	}
}

// A lesson about the diagnosis belongs on the triage series; the generated follow-ups, which are
// about the restore, stay on the remediation series.
func TestPostmortemWith_LessonSeriesOverride(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	if _, err := postmortemWith(io.Discard, pmCfg(g, "alice@example.com"), "plr_b3",
		postmortemOpts{Lesson: "The triage should also look at the archive age.", LessonSeries: "pbs_triage"}); err != nil {
		t.Fatal(err)
	}
	by := map[string]int{}
	for _, n := range g.notes {
		by[n.SeriesID]++
	}
	if by["pbs_triage"] != 1 || by["pbs_restore"] != 3 {
		t.Errorf("notes by series = %v, want the lesson on pbs_triage and the three follow-ups on pbs_restore", by)
	}
}

func TestPostmortemWith_LessonRefusals(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	for _, c := range []struct {
		name string
		cfg  *HarnessConfig
		opts postmortemOpts
		want string
	}{
		{"too long", pmCfg(g, "alice@example.com"), postmortemOpts{Lesson: strings.Repeat("x", maxLessonLen+1)}, "the limit is 2000"},
		{"no operator", pmCfg(g, ""), postmortemOpts{Lesson: "a lesson"}, "--operator"},
		{"an operator that is not a whole identity", pmCfg(g, "alice@"), postmortemOpts{Lesson: "a lesson"}, "whole identity"},
	} {
		if _, err := postmortemWith(io.Discard, c.cfg, "plr_b3", c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.want)
		}
	}
	if g.posts != 0 {
		t.Errorf("%d note(s) filed for refused input", g.posts)
	}
}

// ── an incident with nothing breached, and one with no series to put a lesson on ──────────────

type quietNotesGateway struct {
	*httptest.Server
	mu    sync.Mutex
	notes []audit.SiteNote
}

func newQuietNotesGateway(t *testing.T, mutate func(*incidentNarrative)) *quietNotesGateway {
	t.Helper()
	g := &quietNotesGateway{}
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	mutate(n)
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/incidents/plr_b3":
			json.NewEncoder(w).Encode(n) //nolint:errcheck
		case r.URL.Path == "/api/v1/incidents":
			json.NewEncoder(w).Encode(audit.IncidentListing{}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(g.notes) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodPost:
			var req map[string]string
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &req) //nolint:errcheck
			note := audit.SiteNote{NoteID: "note_q", SeriesID: req["series_id"], Text: req["text"], Source: req["source"],
				RunID: req["run_id"], Status: audit.NoteProposed, CreatedBy: r.Header.Get("X-User")}
			g.notes = append(g.notes, note)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(note) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *quietNotesGateway) cfg(op string) *HarnessConfig {
	return &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: g.URL, OperatorID: op}}
}

// A postmortem teaches more than breaches do: a lesson may be filed on an incident that breached
// nothing, and then only the lesson is filed.
func TestPostmortemWith_ALessonNeedsNoBreach(t *testing.T) {
	g := newQuietNotesGateway(t, func(n *incidentNarrative) { n.RecoveryDecisions = nil })
	out, err := postmortemWith(io.Discard, g.cfg("alice@example.com"), "plr_b3", postmortemOpts{Lesson: "The first query to run is the replication check."})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.notes) != 1 || g.notes[0].Text != "The first query to run is the replication check." || g.notes[0].SeriesID != "pbs_restore" {
		t.Errorf("notes = %+v, want only the lesson, on the remediation series", g.notes)
	}
	if !strings.Contains(out, "No recorded breach, so no note is proposed.") || !strings.Contains(out, "Lessons people recorded") {
		t.Errorf("report:\n%s", out)
	}
}

func TestPostmortemWith_ALessonNeedsASeriesToGoOn(t *testing.T) {
	g := newQuietNotesGateway(t, func(n *incidentNarrative) { n.Remediation, n.IncidentRecord.SeriesID = nil, "" })
	_, err := postmortemWith(io.Discard, g.cfg("alice@example.com"), "plr_b3", postmortemOpts{Lesson: "a lesson"})
	if err == nil || !strings.Contains(err.Error(), "--series") {
		t.Errorf("err = %v, want it to say to give --series", err)
	}
	if len(g.notes) != 0 {
		t.Errorf("filed %d note(s) with nowhere to put them", len(g.notes))
	}
	// With --series the lesson can be filed. The generated follow-ups have no series to go on, so
	// they are not filed, and the output says so rather than failing the lesson.
	var progress strings.Builder
	if _, err := postmortemWith(&progress, g.cfg("alice@example.com"), "plr_b3", postmortemOpts{Lesson: "a lesson", LessonSeries: "pbs_other"}); err != nil {
		t.Fatal(err)
	}
	if len(g.notes) != 1 || g.notes[0].SeriesID != "pbs_other" {
		t.Errorf("notes = %+v, want only the lesson, on pbs_other", g.notes)
	}
	if !strings.Contains(progress.String(), "The generated follow-ups were not filed") || !strings.Contains(progress.String(), "Filed the lesson as") {
		t.Errorf("progress = %q", progress.String())
	}
	// Asking for the follow-ups explicitly is still an error: that request cannot be met.
	if _, err := postmortemWith(io.Discard, g.cfg("alice@example.com"), "plr_b3", postmortemOpts{FileNotes: true}); err == nil ||
		!strings.Contains(err.Error(), "no playbook series") {
		t.Errorf("--file-notes with no series: err = %v", err)
	}
}

func TestLessonsOn(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	mk := func(id, run, source, text string, at time.Duration) audit.SiteNote {
		return audit.SiteNote{NoteID: id, RunID: run, Source: source, Text: text, CreatedAt: t0.Add(at)}
	}
	notes := map[string][]audit.SiteNote{
		"pbs_a": {
			mk("n_late", "plr_1", audit.NotePostmortem, "second thing", time.Hour),
			mk("n_gen", "plr_1", audit.NotePostmortem, "GENERATED", 0),
			mk("n_other_run", "plr_2", audit.NotePostmortem, "another incident's", 0),
			mk("n_gate", "plr_1", audit.NoteGateFlag, "flagged at the gate", 0),
		},
		"pbs_b": {
			mk("n_early", "plr_1", audit.NotePostmortem, "first thing", 0),
			mk("n_late", "plr_1", audit.NotePostmortem, "second thing", time.Hour), // the same note read under a second series
		},
	}
	got := lessonsOn(notes, "plr_1", []string{"GENERATED"})
	var ids []string
	for _, n := range got {
		ids = append(ids, n.NoteID)
	}
	if strings.Join(ids, ",") != "n_early,n_late" {
		t.Errorf("lessons = %v, want n_early then n_late: this run's postmortem notes that are not generated, once each, oldest first", ids)
	}
}

func TestParsePostmortemArgs_LessonAndSeries(t *testing.T) {
	noGatewayEnv(t)
	c, err := parsePostmortemArgs([]string{"plr_a", "--gateway", "http://g", "--operator", "alice@example.com", "--lesson", "  never restore the full backup  ", "--series", "pbs_triage"})
	if err != nil || c.lesson != "never restore the full backup" || c.series != "pbs_triage" {
		t.Fatalf("parsed = %+v, %v", c, err)
	}
	for _, x := range []struct {
		name string
		args []string
		want string
	}{
		{"an empty lesson", []string{"plr_a", "--gateway", "http://g", "--lesson", "  "}, "--lesson is empty"},
		{"a lesson that is too long", []string{"plr_a", "--gateway", "http://g", "--lesson", strings.Repeat("y", maxLessonLen+1)}, "the limit is 2000"},
		{"a series with no lesson", []string{"plr_a", "--gateway", "http://g", "--series", "pbs_x"}, "--series says where a --lesson goes"},
	} {
		if _, err := parsePostmortemArgs(x.args); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: err = %v, want it to contain %q", x.name, err, x.want)
		}
	}
}

func TestPostmortemTail_PointsAtLessonSoTheBlankSectionCanBeKept(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	tail := postmortemTail(postmortemInput{N: n}, recoveryBreaches(n.RecoveryDecisions))
	for _, want := range []string{"None of this is recorded anywhere until you file it", `--lesson "<what we now know>"`, "add --series"} {
		if !strings.Contains(tail, want) {
			t.Errorf("tail lacks %q:\n%s", want, tail)
		}
	}
}
