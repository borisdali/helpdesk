package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// The real `list` said "(since, not with: the runs do not record the version)" after the runs had
// recorded it. With what each later run recorded, it says how many ran the version.
func TestLoopStateOf_SaysHowManyLaterRunsRanTheVersion(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	confirmed := audit.SiteNote{NoteID: "n_c", Status: audit.NoteConfirmed, Source: audit.NotePostmortem, ConfirmedBy: "alice@example.com"}
	base := func(ran func(loopVersion) (int, int)) loopInput {
		return loopInput{
			Breaches: []recoveryBreach{{Kind: breachRTO}}, Notes: []audit.SiteNote{confirmed},
			Versions: map[string][]loopVersion{"n_c": {{Series: "pbs_r", Version: "1.2", PlaybookID: "pb_two", Active: true, StoredAt: t0}}},
			Later:    func(loopVersion) (int, string) { return 3, recurrenceSame },
			Ran:      ran,
		}
	}
	s := loopStateOf(base(func(loopVersion) (int, int) { return 3, 3 }))
	for _, want := range []string{"pbs_r 1.2 (pb_two, active)", "3 later occurrence(s)", "3 of them ran this version", "(3 recorded a version)"} {
		if !strings.Contains(s.Detail, want) {
			t.Errorf("detail lacks %q: %q", want, s.Detail)
		}
	}
	if strings.Contains(s.Detail, "do not record") {
		t.Errorf("the runs DO record the version now: %q", s.Detail)
	}
	// Some ran another version: said so, and not counted as running this one.
	if s := loopStateOf(base(func(loopVersion) (int, int) { return 1, 3 })); !strings.Contains(s.Detail, "1 of them ran this version") {
		t.Errorf("detail = %q, want 1 of the later runs to have run it", s.Detail)
	}
	// None recorded a version: only "since", and says why.
	if s := loopStateOf(base(func(loopVersion) (int, int) { return 0, 0 })); !strings.Contains(s.Detail, "since, not with: those runs recorded no version") {
		t.Errorf("detail = %q, want the gap named", s.Detail)
	}
}

func TestLoopStateOf(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	breached := []recoveryBreach{{Kind: breachRTO}}
	note := func(id, status string) audit.SiteNote {
		return audit.SiteNote{NoteID: id, Status: status, Source: audit.NotePostmortem}
	}
	ver := func(series, version string, active bool, at time.Time) loopVersion {
		return loopVersion{Series: series, Version: version, Active: active, StoredAt: at}
	}
	closure := &audit.ClosureRecord{PostmortemClosure: audit.PostmortemClosure{
		Kind: audit.ClosurePolicy, ClosedBy: "alice@example.com", Reason: "moved the rto to 90m", Ref: "CHG-7", Owner: "bob@example.com"}, At: t0}
	later := func(n int, verdict string) func(loopVersion) (int, string) {
		return func(loopVersion) (int, string) { return n, verdict }
	}
	retired := note("n_r", audit.NoteRetired)
	retired.RetiredBy, retired.RetiredAt, retired.RetiredReason = "carol@example.com", t0, "the path is the only one we have"
	confirmed := note("n_c", audit.NoteConfirmed)
	confirmed.ConfirmedBy = "alice@example.com"

	for _, c := range []struct {
		name   string
		in     loopInput
		state  string
		open   bool
		detail []string
		not    []string
	}{
		{"nothing recorded", loopInput{Breaches: breached}, loopNoFollowUp, true, nil, nil},
		{"a read failed and nothing else shows", loopInput{Breaches: breached, Unknown: "the closures could not be read"}, loopUnknown, true,
			[]string{"the closures could not be read", "not the same as nobody having acted"}, nil},
		{"no breach and nothing recorded", loopInput{}, loopNoBreach, false, nil, nil},
		{"proposed notes", loopInput{Breaches: breached, Notes: []audit.SiteNote{note("a", audit.NoteProposed), note("b", audit.NoteProposed)}}, loopProposed, true,
			[]string{"2 note(s) awaiting a dba_lead"}, nil},
		{"only retired notes: a decision against", loopInput{Breaches: breached, Notes: []audit.SiteNote{retired}}, loopDeclined, false,
			[]string{"retired by carol@example.com", "the path is the only one we have"}, nil},
		{"a closure", loopInput{Breaches: breached, Closure: closure}, loopClosed, false,
			[]string{"policy by alice@example.com", "moved the rto to 90m", "[ref CHG-7]", "[owner bob@example.com]"}, nil},
		{"a closure beats proposed notes", loopInput{Breaches: breached, Closure: closure, Notes: []audit.SiteNote{note("a", audit.NoteProposed)}}, loopClosed, false, nil, nil},
		{"a confirmed note not yet in a version", loopInput{Breaches: breached, Notes: []audit.SiteNote{confirmed}}, loopConfirmed, true,
			[]string{"confirmed by alice@example.com", "not built into a version yet"}, nil},
		{"a confirmed note beats a closure", loopInput{Breaches: breached, Closure: closure, Notes: []audit.SiteNote{confirmed}}, loopConfirmed, true, nil, nil},
		{"built into a version, none later", loopInput{Breaches: breached, Notes: []audit.SiteNote{confirmed},
			Versions: map[string][]loopVersion{"n_c": {ver("pbs_r", "1.8", true, t0)}}, Later: later(0, learningNotEnough)}, loopInVersion, false,
			[]string{"pbs_r 1.8 (active)", "0 later occurrence(s)", "not enough data"}, []string{"since, not with"}},
		{"built into a version, some later", loopInput{Breaches: breached, Notes: []audit.SiteNote{confirmed},
			Versions: map[string][]loopVersion{"n_c": {ver("pbs_r", "1.7", false, t0.Add(-time.Hour)), ver("pbs_r", "1.8", false, t0)}}, Later: later(2, recurrenceFaster)}, loopInVersion, false,
			[]string{"pbs_r 1.8", "2 later occurrence(s)", `"faster"`, "since, not with: which version those runs ran was not read"}, []string{"1.7"}},
		{"built into a version, later occurrences unknown", loopInput{Breaches: breached, Notes: []audit.SiteNote{confirmed},
			Versions: map[string][]loopVersion{"n_c": {ver("pbs_r", "1.8", false, t0)}}, Later: later(-1, "")}, loopInVersion, false,
			[]string{"pbs_r 1.8"}, []string{"later occurrence"}},
		{"a note on an incident that breached nothing is still a follow-up", loopInput{Notes: []audit.SiteNote{note("a", audit.NoteProposed)}}, loopProposed, true, nil, nil},
	} {
		got := loopStateOf(c.in)
		if got.State != c.state || got.Open != c.open {
			t.Errorf("%s: state = %q open = %v, want %q open = %v", c.name, got.State, got.Open, c.state, c.open)
		}
		for _, w := range c.detail {
			if !strings.Contains(got.Detail, w) {
				t.Errorf("%s: detail %q lacks %q", c.name, got.Detail, w)
			}
		}
		for _, w := range c.not {
			if strings.Contains(got.Detail, w) {
				t.Errorf("%s: detail %q must not contain %q", c.name, got.Detail, w)
			}
		}
	}
}

func TestFormatLoopList(t *testing.T) {
	rows := []loopRow{{RunID: "plr_1", Database: "prod", At: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC),
		Breaches: []recoveryBreach{{Kind: breachAcknowledged, Objective: "rpo"}, {Kind: breachRTO}},
		State:    loopState{State: loopProposed, Detail: "2 note(s) awaiting a dba_lead"}}}
	out := formatLoopList(rows, loopFooter{Restores: 4, Breached: 1, Unreadable: 1, Truncated: true, Limit: 200, Origin: "real"})
	for _, want := range []string{"plr_1", "ack:rpo, rto", "proposed", "↳ 2 note(s) awaiting a dba_lead",
		"4 restore incident(s) read, 1 with a breach, 1 shown", "1 incident(s) could not be read", "not the same as having no breach",
		"The listing was full", "Real incidents only; --origin all", "Restores with no breach are not listed"} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q:\n%s", want, out)
		}
	}
	empty := formatLoopList(nil, loopFooter{All: true, Origin: "all"})
	if !strings.Contains(empty, "No restore incident to show.") || strings.Contains(empty, "Real incidents only") || strings.Contains(empty, "no breach are not listed") {
		t.Errorf("empty:\n%s", empty)
	}
}

// ── through a gateway ──────────────────────────────────────────────────────────────────────

// loopGateway serves five incidents of one class on one database: A has no follow-up, B has a
// proposed note, C a confirmed one built into a version, D ran no restore, E restored within its
// objectives. It can be told to fail a read.
type loopGateway struct {
	*httptest.Server
	badNotes, badClosures bool
	missing               map[string]bool // runs whose narrative answers 404
	closures              []audit.ClosureRecord
}

const restoreSeriesName = "pbs_pgbackrest_pitr_remediate"

func newLoopGateway(t *testing.T) *loopGateway {
	t.Helper()
	g := &loopGateway{missing: map[string]bool{}}
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	mk := func(id, class string, day int, restore bool) audit.IncidentWithSeries {
		at := base.Add(time.Duration(day) * 24 * time.Hour)
		inc := resolvedIncident(id, class, at, 100, false)
		inc.Incident.TargetKey = "prod"
		series := "pbs_triage"
		if restore {
			series = restoreSeriesName
		}
		for i := range inc.Runs {
			inc.Runs[i].SeriesID = series
		}
		return inc
	}
	listing := audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		mk("e", "c1", 4, true), mk("d", "c1", 3, false), mk("c", "c1", 2, true), mk("b", "c1", 1, true), mk("a", "c1", 0, true),
	}}
	breach := func(run string, at time.Time) *incidentNarrative {
		n := restoreNarrative(at)
		n.IncidentID = run
		return n
	}
	clean := func(run string, at time.Time) *incidentNarrative {
		n := breach(run, at)
		n.RecoveryDecisions = withIncident(restoreDecisions(at, 1800, "history_p90", 1500, "resolved"), 900, ptr64(3600))
		return n
	}
	narratives := map[string]*incidentNarrative{
		"plr_a": breach("plr_a", base), "plr_b": breach("plr_b", base), "plr_c": breach("plr_c", base), "plr_e": clean("plr_e", base),
	}
	storedAt := base.Add(60 * time.Hour) // version 1.8 was stored after c (day 2) and before d (day 3) and e (day 4)
	notes := []audit.SiteNote{
		{NoteID: "n_b", Source: audit.NotePostmortem, RunID: "plr_b", SeriesID: restoreSeriesName, Status: audit.NoteProposed, Text: "x"},
		{NoteID: "n_c", Source: audit.NotePostmortem, RunID: "plr_c", SeriesID: restoreSeriesName, Status: audit.NoteConfirmed, ConfirmedBy: "alice@example.com", Text: "y"},
		{NoteID: "n_hand", Source: audit.NotePreRegistered, RunID: "", SeriesID: restoreSeriesName, Status: audit.NoteConfirmed, Text: "a note nobody raised from a postmortem"},
	}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/incidents":
			json.NewEncoder(w).Encode(listing) //nolint:errcheck
		case strings.HasPrefix(r.URL.Path, "/api/v1/incidents/plr_"):
			run := strings.TrimPrefix(r.URL.Path, "/api/v1/incidents/")
			if n, ok := narratives[run]; ok && !g.missing[run] {
				json.NewEncoder(w).Encode(n) //nolint:errcheck
				return
			}
			http.NotFound(w, r)
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodGet:
			if g.badNotes {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			json.NewEncoder(w).Encode(notes) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/site-notes/n_c":
			json.NewEncoder(w).Encode(noteDetail{SiteNote: notes[1], Uses: []audit.SiteNoteUse{{NoteID: "n_c", PlaybookID: "pb_18"}}}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbooks":
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []playbookRef{ //nolint:errcheck
				{PlaybookID: "pb_18", SeriesID: restoreSeriesName, Version: "1.8", IsActive: true, CreatedAt: storedAt}}})
		case r.URL.Path == "/api/v1/postmortem/closures":
			if g.badClosures {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			out := g.closures
			if out == nil {
				out = []audit.ClosureRecord{}
			}
			json.NewEncoder(w).Encode(out) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func (g *loopGateway) cfg() *HarnessConfig {
	return &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: g.URL}}
}

func rowsByRun(rows []loopRow) map[string]loopRow {
	m := map[string]loopRow{}
	for _, r := range rows {
		m[r.RunID] = r
	}
	return m
}

func TestPostmortemLoops_EachIncidentWhereItsFollowUpStands(t *testing.T) {
	g := newLoopGateway(t)
	g.closures = []audit.ClosureRecord{{PostmortemClosure: audit.PostmortemClosure{RunID: "plr_a", Kind: audit.ClosureAccepted, ClosedBy: "alice@example.com", Reason: "a lab objective"},
		At: time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)}}
	rows, foot, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	by := rowsByRun(rows)
	if len(rows) != 3 || by["plr_a"].RunID == "" || by["plr_b"].RunID == "" || by["plr_c"].RunID == "" {
		t.Fatalf("rows = %+v, want the three breached restores: D ran no restore, E breached nothing", rows)
	}
	if foot.Restores != 4 || foot.Breached != 3 {
		t.Errorf("footer = %+v, want 4 restores read (D is not one), 3 breached", foot)
	}
	if s := by["plr_a"].State; s.State != loopClosed || !strings.Contains(s.Detail, "accepted by alice@example.com") {
		t.Errorf("A = %+v, want closed (accepted)", s)
	}
	if s := by["plr_b"].State; s.State != loopProposed {
		t.Errorf("B = %+v, want proposed", s)
	}
	c := by["plr_c"].State
	if c.State != loopInVersion || !strings.Contains(c.Detail, "pbs_pgbackrest_pitr_remediate 1.8 (pb_18, active)") {
		t.Errorf("C = %+v, want in a version, 1.8 with its id, active", c)
	}
	// Version 1.8 was stored after C and before D and E: of the class's incidents, D and E are later.
	if !strings.Contains(c.Detail, "2 later occurrence(s)") {
		t.Errorf("C's detail = %q, want 2 later occurrences of the class (d and e)", c.Detail)
	}
	if rows[0].RunID != "plr_c" || rows[2].RunID != "plr_a" {
		t.Errorf("order = %s, %s, %s, want newest first", rows[0].RunID, rows[1].RunID, rows[2].RunID)
	}
}

func TestPostmortemLoops_OpenAllAndSince(t *testing.T) {
	g := newLoopGateway(t)
	g.closures = []audit.ClosureRecord{{PostmortemClosure: audit.PostmortemClosure{RunID: "plr_a", Kind: audit.ClosureAccepted, ClosedBy: "alice@example.com", Reason: "r"}}}

	open, _, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200, Open: true})
	if err != nil || len(open) != 1 || open[0].RunID != "plr_b" {
		t.Errorf("--open = %+v, %v, want only B: A is closed and C is already in a version", open, err)
	}
	all, foot, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200, All: true})
	if err != nil || len(all) != 4 || rowsByRun(all)["plr_e"].State.State != loopNoBreach {
		t.Errorf("--all = %+v, %v, want E listed as no breach", all, err)
	}
	if foot.Breached != 3 {
		t.Errorf("breached = %d, want 3 whatever is listed", foot.Breached)
	}
	// A day-3 cutoff leaves only the incidents detected on or after it: E (day 4) among restores.
	since, _, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200, All: true, Since: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)})
	if err != nil || len(since) != 1 || since[0].RunID != "plr_e" {
		t.Errorf("--since = %+v, %v", since, err)
	}
}

// A read that fails must never read as "nobody did anything".
func TestPostmortemLoops_AFailedReadIsUnknownNotNoFollowUp(t *testing.T) {
	for _, c := range []struct {
		name string
		set  func(*loopGateway)
	}{
		{"the notes", func(g *loopGateway) { g.badNotes = true }},
		{"the closures", func(g *loopGateway) { g.badClosures = true }},
	} {
		g := newLoopGateway(t)
		c.set(g)
		rows, _, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200})
		if err != nil {
			t.Fatal(err)
		}
		by := rowsByRun(rows)
		if s := by["plr_a"].State; s.State != loopUnknown || strings.Contains(s.State, "no follow-up") || !strings.Contains(s.Detail, "could not be read") {
			t.Errorf("%s unreadable: A = %+v, want unknown", c.name, s)
		}
	}
	// With the notes unreadable, what is known from elsewhere still shows: B's and C's notes are
	// not known, but a closure is.
	g := newLoopGateway(t)
	g.badNotes = true
	g.closures = []audit.ClosureRecord{{PostmortemClosure: audit.PostmortemClosure{RunID: "plr_a", Kind: audit.ClosureAccepted, ClosedBy: "alice@example.com", Reason: "r"}}}
	rows, _, _ := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200})
	if s := rowsByRun(rows)["plr_a"].State.State; s != loopClosed {
		t.Errorf("a closure that was read still counts: A = %q", s)
	}
}

func TestPostmortemLoops_AnIncidentThatCannotBeReadIsListedAsUnreadable(t *testing.T) {
	g := newLoopGateway(t)
	g.missing["plr_a"] = true
	rows, foot, err := postmortemLoops(g.cfg(), loopOpts{Origin: "all", Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	if s := rowsByRun(rows)["plr_a"].State; s.State != loopUnreadable || !strings.Contains(s.Detail, "could not be read") {
		t.Errorf("A = %+v, want unreadable", s)
	}
	if foot.Unreadable != 1 || foot.Breached != 2 {
		t.Errorf("footer = %+v, want 1 unreadable and the 2 breaches that could be read", foot)
	}
}

func TestRunPostmortemList_PrintsTheListAndRefusesWhatItCannotRead(t *testing.T) {
	g := newLoopGateway(t)
	var out bytes.Buffer
	if err := runPostmortemList(&out, &postmortemListCLI{cfg: g.cfg(), opts: loopOpts{Origin: "all", Limit: 200}}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "plr_b") || !strings.Contains(out.String(), "3 restore incident(s) read") && !strings.Contains(out.String(), "4 restore incident(s) read") {
		t.Errorf("output:\n%s", out.String())
	}
	g.Close()
	if err := runPostmortemList(&bytes.Buffer{}, &postmortemListCLI{cfg: g.cfg(), opts: loopOpts{Origin: "all", Limit: 200}}); err == nil ||
		!strings.Contains(err.Error(), "reading the incidents") {
		t.Errorf("an unreachable gateway is an error, not an empty list: %v", err)
	}
}

func TestParsePostmortemListArgs(t *testing.T) {
	noGatewayEnv(t)
	c, err := parsePostmortemListArgs([]string{"--gateway", "http://g", "--origin", "all", "--since", "2026-12-01", "--database", "prod", "--open", "--all", "--limit", "20"})
	if err != nil || c.opts.Origin != "all" || c.opts.Database != "prod" || !c.opts.Open || !c.opts.All || c.opts.Limit != 20 ||
		!c.opts.Since.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("parsed = %+v, %v", c, err)
	}
	if d, err := parsePostmortemListArgs([]string{"--gateway", "http://g"}); err != nil || d.opts.Origin != "real" || d.opts.Limit != learningMaxLimit {
		t.Errorf("defaults = %+v, %v, want real origin and the full limit", d, err)
	}
	for _, x := range []struct {
		name string
		args []string
		want string
	}{
		{"no gateway", nil, "--gateway URL is required"},
		{"a stray argument", []string{"--gateway", "http://g", "plr_1"}, "Usage: faulttest vault postmortem list"},
		{"an unknown origin", []string{"--gateway", "http://g", "--origin", "lab"}, "--origin must be real, faulttest or all"},
		{"a bad limit", []string{"--gateway", "http://g", "--limit", "0"}, "--limit must be from 1 to"},
		{"a bad date", []string{"--gateway", "http://g", "--since", "yesterday"}, "want YYYY-MM-DD or RFC 3339"},
	} {
		if _, err := parsePostmortemListArgs(x.args); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s: err = %v, want it to contain %q", x.name, err, x.want)
		}
	}
}
