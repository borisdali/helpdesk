package main

import (
	"context"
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

func TestPreviousOccurrence(t *testing.T) {
	g := recurrenceGroup{Attribution: "x", Occurrences: []occurrence{{RunID: "plr_a"}, {RunID: "plr_b"}, {RunID: "plr_c"}}}
	if p, ok := previousOccurrence(g, "plr_c"); !ok || len(p.Occurrences) != 2 || p.Occurrences[0].RunID != "plr_b" || p.Occurrences[1].RunID != "plr_c" {
		t.Errorf("window of plr_c = %+v, %v; want plr_b then plr_c", p, ok)
	}
	if _, ok := previousOccurrence(g, "plr_a"); ok {
		t.Error("the first occurrence has nothing before it")
	}
	if _, ok := previousOccurrence(g, "plr_zzz"); ok {
		t.Error("an incident that is not in the class has no window")
	}
}

// restoreNarrative is a narrative for an incident that ran a restore which overran its rto and
// its plan, with a diagnosis that carries verification flags of three layers.
func restoreNarrative(at time.Time) *incidentNarrative {
	n := &incidentNarrative{IncidentID: "plr_b3", StartedAt: at, Operator: "oncall@example.com", TriggerContext: "alert: database down"}
	resolved := at.Add(5 * time.Hour)
	n.ResolvedAt, n.DurationSec = &resolved, (5 * time.Hour).Seconds()
	n.Triage.RunID, n.Triage.Playbook = "plr_b3", "pbs_triage"
	n.Triage.HasMismatch = true
	n.Triage.UnverifiedEvidence = []string{"walreceiver terminated due to timeout"}
	n.Triage.ObjectiveEvidenceUnconfirmed = []string{"replication_slot_inactive"}
	n.Triage.DiagnosticReport = &narrativeDiagReport{Hypotheses: []narrativeHypothesis{
		{Rank: 1, Text: "the data directory is missing", Confidence: 0.9, Evidence: "No such file or directory", IsPrimary: true},
		{Rank: 2, Text: "the disk is full", Confidence: 0.2, RejectedReason: "df shows 40% used"},
	}}
	n.Remediation = &struct {
		RunID                        string          `json:"run_id"`
		Playbook                     string          `json:"playbook"`
		Usage                        *audit.RunUsage `json:"usage,omitempty"`
		Outcome                      string          `json:"outcome"`
		Findings                     string          `json:"findings,omitempty"`
		Transcript                   string          `json:"transcript,omitempty"`
		Steps                        []narrativeStep `json:"steps,omitempty"`
		TraceID                      string          `json:"trace_id,omitempty"`
		HasMismatch                  bool            `json:"has_mismatch,omitempty"`
		HasTargetDrift               bool            `json:"has_target_drift,omitempty"`
		HasProtocolViolation         bool            `json:"has_protocol_violation,omitempty"`
		HasUnverifiedEvidence        bool            `json:"has_unverified_evidence,omitempty"`
		UnverifiedEvidence           []string        `json:"unverified_evidence,omitempty"`
		UnverifiedEvidenceSecondary  []string        `json:"unverified_evidence_secondary,omitempty"`
		SawSignalLine                bool            `json:"saw_signal_line,omitempty"`
		ObjectiveEvidenceConfirmed   []string        `json:"objective_evidence_confirmed,omitempty"`
		ObjectiveEvidenceUnconfirmed []string        `json:"objective_evidence_unconfirmed,omitempty"`
	}{RunID: "plr_b3r", Playbook: "pbs_restore", Outcome: "resolved", Steps: []narrativeStep{{StepName: "restore"}, {StepName: "verify"}}}
	n.Gate = &struct {
		ApprovedBy     string    `json:"approved_by,omitempty"`
		AcknowledgedAt time.Time `json:"acknowledged_at,omitempty"`
		Resolution     string    `json:"resolution"`
		Reason         string    `json:"reason,omitempty"`
		GateReason     string    `json:"gate_reason,omitempty"`
	}{ApprovedBy: "dana@example.com", AcknowledgedAt: at.Add(90 * time.Minute), Resolution: "approved", Reason: "accepting the loss"}
	ds := withIncident(restoreDecisions(at.Add(4*time.Hour), 1800, "history_p90", 2400, "resolved"), 5*3600, ptr64(3600))
	n.RecoveryDecisions = withGate(ds, audit.RecoveryDecisionApproved, true, "rpo")
	n.IncidentRecord = &audit.Incident{IncidentID: "inc_b3", EntryRunID: "plr_b3", SeriesID: "pbs_x", TargetKey: "prod",
		Status: audit.IncidentStatusResolved, Attribution: "missing-data-directory", Origin: "real"}
	return n
}

func TestPostmortemHead_SaysWhatHappenedWhatWasDecidedAndWhatItWasMeasuredAgainst(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	out, breaches := buildPostmortem(postmortemInput{N: restoreNarrative(at)}, "")
	for _, want := range []string{
		"# Postmortem: plr_b3", "Database: prod", "Failure class: missing-data-directory", "Origin: real",
		"Raised by: oncall@example.com", "Triage: pbs_triage (run plr_b3)", "Remediation: pbs_restore (run plr_b3r), resolved, 2 step(s)",
		"the gate approved by dana@example.com: accepting the loss",
		"Root cause (confidence 90%): the data directory is missing", "Considered: the disk is full (rejected: df shows 40% used)",
		"⚠ [Layer 2]", "⚠ [Layer 3] a quoted fact was found in no tool output: walreceiver terminated due to timeout", "⚠ [Layer 4] not accounted for",
		"In force: rto 1h 00m", "The incident ran 5h 00m", "the figure set against the rto", "the hop alone",
		"Breach: the rpo objective stood in the way and was acknowledged at the gate",
		"Breach: incident time 5h 00m against an rto of 1h 00m",
		"Breach: the recovery hop took 40m 00s against the 30m 00s its plan assumed (the p90 of past restores)",
		"## Follow-ups proposed", "Nothing above is filed", "## For a person to write", "Impact on the business:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if len(breaches) != 3 {
		t.Errorf("breaches = %v, want three", kinds(breaches))
	}
	if strings.Contains(out, "Hypothesis") {
		t.Errorf("a hypothesis is printed only when asked for:\n%s", out)
	}
	// Who approved is a fact the record carries and the timeline shows; no sentence passes a
	// judgment on a person.
	for _, w := range []string{"mistake", "blame", "should have", "negligen"} {
		if strings.Contains(strings.ToLower(out), w) {
			t.Errorf("report contains %q: wording about a person must be blameless", w)
		}
	}
}

func TestPostmortemHead_AnIncidentWithNoRestoreHasNothingToSetAgainstAnObjective(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.RecoveryDecisions, n.Gate, n.Remediation = nil, nil, nil
	out, breaches := buildPostmortem(postmortemInput{N: n}, "")
	if !strings.Contains(out, "no recovery decision on record") || len(breaches) != 0 {
		t.Errorf("breaches = %v, report:\n%s", kinds(breaches), out)
	}
	if !strings.Contains(out, "No recorded breach, so no note is proposed") {
		t.Errorf("no breach, no note:\n%s", out)
	}
}

func TestPostmortemHead_FaultInjectedIsSaidOnTheFirstLines(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	n.IncidentRecord.Origin = audit.IncidentOriginFaulttest
	out, _ := buildPostmortem(postmortemInput{N: n}, "")
	if !strings.Contains(out, "Origin: fault-injected (a lab incident, not a production one)") {
		t.Errorf("a lab incident says so:\n%s", out)
	}
}

func TestPostmortemSameClass_DrawsNothingFromFewerThanThree(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	g := &recurrenceGroup{Attribution: "missing-data-directory", Occurrences: []occurrence{
		{RunID: "plr_b2", IncidentID: "inc_b2", WorkSeconds: 100}, {RunID: "plr_b3", IncidentID: "inc_b3", WorkSeconds: 90}}}
	got := pmSameClass(postmortemInput{N: n, Group: g})
	if !strings.Contains(got, "Fewer than 3 occurrences: no comparison is drawn") || strings.Contains(got, "median") {
		t.Errorf("two occurrences are not a trend:\n%s", got)
	}
	g.Occurrences = append([]occurrence{{RunID: "plr_b1", IncidentID: "inc_b1", WorkSeconds: 120}}, g.Occurrences...)
	g.Verdict = recurrenceFaster
	got = pmSameClass(postmortemInput{N: n, Group: g})
	for _, want := range []string{"Seen 3 time(s)", "this is number 3", "this one 1m 30s", "the 2 earlier ones, median 1m 50s", `"faster"`} {
		if !strings.Contains(got, want) {
			t.Errorf("same-class section lacks %q:\n%s", want, got)
		}
	}
}

// The postmortem of the middle one of three has one earlier run; it read "the 1 earlier ones".
func TestEarlierRuns(t *testing.T) {
	for n, want := range map[int]string{1: "the 1 earlier one", 2: "the 2 earlier ones", 5: "the 5 earlier ones"} {
		if got := earlierRuns(n); got != want {
			t.Errorf("earlierRuns(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestPostmortemHead_AFailedReadOfTheClassIsNotPassedOffAsNoEarlierIncident(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	out, _ := buildPostmortem(postmortemInput{N: n, GroupErr: "gateway returned 500"}, "")
	if !strings.Contains(out, "could not be read (gateway returned 500)") || !strings.Contains(out, "not the same as none having happened") {
		t.Errorf("a failed read is said:\n%s", out)
	}
}

func TestPostmortem_HypothesisSectionIsLabelledAndKeptApart(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	out, _ := buildPostmortem(postmortemInput{N: n}, "\n  "+hypothesisLabel+"\n")
	i, j := strings.Index(out, "## Hypothesis"), strings.Index(out, "## Follow-ups proposed")
	if i < 0 || j < i || !strings.Contains(out[i:j], hypothesisLabel) {
		t.Errorf("the hypothesis has its own labelled section, before the follow-ups:\n%s", out)
	}
}

func TestMatchFiled(t *testing.T) {
	br := recoveryBreach{Kind: breachRTO, ActualSeconds: 4 * 3600, LimitSeconds: 3600}
	text := breachNoteText(br, "prod", "plr_b3")
	notes := []audit.SiteNote{
		{NoteID: "note_other_run", Source: audit.NotePostmortem, RunID: "plr_zzz", Text: text},
		{NoteID: "note_hand_written", Source: audit.NotePreRegistered, RunID: "plr_b3", Text: text},
		{NoteID: "note_retired", Source: audit.NotePostmortem, RunID: "plr_b3", Text: text, Status: audit.NoteRetired},
	}
	got := matchFiled([]recoveryBreach{br, {Kind: breachPlan, ActualSeconds: 2, LimitSeconds: 1, Basis: "history_p90"}}, "prod", "plr_b3", notes)
	if got[br.Key()] != "note_retired" || len(got) != 1 {
		t.Errorf("filed = %v, want only the rto breach, matched to the postmortem note on this run (a retired one still counts: a decision against it is not undone by filing it again)", got)
	}
}

// ── through the gateway ────────────────────────────────────────────────────

// postmortemGateway serves the incident, the listing of its class, the playbook versions and a
// site-note store that records what is filed.
type postmortemGateway struct {
	*httptest.Server
	mu    sync.Mutex
	notes []audit.SiteNote
	posts int
	users []string
}

func newPostmortemGateway(t *testing.T, origin string) *postmortemGateway {
	t.Helper()
	// 120s, 100s, 90s: the class moved too little to be called faster, so a model is not asked.
	return newPostmortemGatewayWithClass(t, origin, 120, 100, 90)
}

// newPostmortemGatewayWithClass is newPostmortemGateway with the work time, in seconds, of the
// three occurrences of the class, for a test that needs the class to have got faster or slower.
func newPostmortemGatewayWithClass(t *testing.T, origin string, first, second, third int) *postmortemGateway {
	t.Helper()
	g := &postmortemGateway{}
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	narrative := restoreNarrative(base.Add(2 * 24 * time.Hour))
	narrative.IncidentRecord.Origin = origin
	listing := audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		withSeries(resolvedIncident("b1", "missing-data-directory", base, first, false), "pbs_x"),
		withSeries(resolvedIncident("b2", "missing-data-directory", base.Add(24*time.Hour), second, false), "pbs_x"),
		withSeries(resolvedIncident("b3", "missing-data-directory", base.Add(2*24*time.Hour), third, false), "pbs_x"),
	}}
	for i := range listing.Incidents {
		listing.Incidents[i].TargetKey = "prod"
		listing.Incidents[i].Incident.TargetKey = "prod"
		listing.Incidents[i].Incident.Origin = origin
	}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/incidents/plr_b3":
			json.NewEncoder(w).Encode(narrative) //nolint:errcheck
		case r.URL.Path == "/api/v1/incidents":
			json.NewEncoder(w).Encode(listing) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbooks":
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []playbookRef{ //nolint:errcheck
				{PlaybookID: "pb_v2", Version: "1.1", Source: "system", CreatedAt: base.Add(36 * time.Hour)},
			}})
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodGet:
			g.mu.Lock()
			defer g.mu.Unlock()
			json.NewEncoder(w).Encode(g.notes) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/site-notes" && r.Method == http.MethodPost:
			var req map[string]string
			raw, _ := io.ReadAll(r.Body)
			json.Unmarshal(raw, &req) //nolint:errcheck
			g.mu.Lock()
			defer g.mu.Unlock()
			g.posts++
			g.users = append(g.users, r.Header.Get("X-User"))
			n := audit.SiteNote{NoteID: "note_" + string(rune('a'+g.posts)), SeriesID: req["series_id"], Text: req["text"],
				Source: req["source"], RunID: req["run_id"], Status: audit.NoteProposed, CreatedBy: r.Header.Get("X-User")}
			g.notes = append(g.notes, n)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(n) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)
	return g
}

func pmCfg(g *postmortemGateway, operator string) *HarnessConfig {
	return &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: g.URL, OperatorID: operator}}
}

func TestPostmortemWith_ComparesWithTheLastOccurrenceAndFilesNothingUnlessAsked(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	var progress strings.Builder
	out, err := postmortemWith(&progress, pmCfg(g, ""), "plr_b3", postmortemOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Seen 3 time(s)", "this is number 3",
		"What changed since the class was last seen", "pbs_x: version 1.1 (pb_v2) stored (source system)", // stored between b2 and b3
		"Nothing above is filed",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if g.posts != 0 || progress.Len() != 0 {
		t.Errorf("a report that was not asked to file filed %d note(s): %s", g.posts, progress.String())
	}
}

func TestPostmortemWith_FileNotesFilesOnceUnderTheOperatorsNameAndIsIdempotent(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	var progress strings.Builder
	out, err := postmortemWith(&progress, pmCfg(g, "alice@example.com"), "plr_b3", postmortemOpts{FileNotes: true})
	if err != nil {
		t.Fatal(err)
	}
	if g.posts != 3 {
		t.Fatalf("filed %d note(s), want 3 (rpo acknowledged, rto, plan)", g.posts)
	}
	for _, u := range g.users {
		if u != "alice@example.com" {
			t.Errorf("a note was filed as %q: a note has a named author, the person who ran the command", u)
		}
	}
	for _, n := range g.notes {
		// Under the series whose run carried out the recovery (pbs_restore), not the incident's own
		// series (pbs_x, the triage run's): the first real run filed them on the triage series.
		if n.Source != audit.NotePostmortem || n.RunID != "plr_b3" || n.SeriesID != "pbs_restore" || n.Status != audit.NoteProposed {
			t.Errorf("note = %+v, want a proposed postmortem note on plr_b3 under pbs_restore", n)
		}
	}
	if !strings.Contains(progress.String(), "Filed 3 proposed follow-up note(s)") || !strings.Contains(out, "Already filed as note_") {
		t.Errorf("progress = %q, report:\n%s", progress.String(), out)
	}

	// The same command again files nothing new.
	progress.Reset()
	if _, err := postmortemWith(&progress, pmCfg(g, "alice@example.com"), "plr_b3", postmortemOpts{FileNotes: true}); err != nil {
		t.Fatal(err)
	}
	if g.posts != 3 || progress.Len() != 0 {
		t.Errorf("a second run filed again: %d post(s), %q", g.posts, progress.String())
	}
}

func TestPostmortemWith_FileNotesNeedsANamedPerson(t *testing.T) {
	g := newPostmortemGateway(t, "real")
	for _, op := range []string{"", "alice@", "alice example"} {
		_, err := postmortemWith(io.Discard, pmCfg(g, op), "plr_b3", postmortemOpts{FileNotes: true})
		if err == nil || !strings.Contains(err.Error(), "--operator") {
			t.Errorf("operator %q: err = %v, want a refusal that names --operator", op, err)
		}
	}
	if g.posts != 0 {
		t.Errorf("%d note(s) filed with no person to name", g.posts)
	}
}

// A lab incident is not blocked from filing: demos and tests need it. What keeps the list clean
// is hiding such notes by default, which `vault note list --origin` does.
func TestPostmortemWith_AFaultInjectedIncidentMayFileItsNotes(t *testing.T) {
	g := newPostmortemGateway(t, audit.IncidentOriginFaulttest)
	var progress strings.Builder
	if _, err := postmortemWith(&progress, pmCfg(g, "alice@example.com"), "plr_b3", postmortemOpts{FileNotes: true}); err != nil {
		t.Fatal(err)
	}
	if g.posts != 3 {
		t.Errorf("filed %d, want 3", g.posts)
	}
	if !strings.Contains(progress.String(), "`vault note list` leaves these notes out unless it is given --origin all") {
		t.Errorf("filing for a lab incident says the notes are not listed by default:\n%s", progress.String())
	}
}

// The real run on plr_9acc1696: a version stored in the window and the class still "same". The
// model was asked and wrote circular causes; it is not asked, though the change is still listed.
func TestPostmortemWith_AChangeOnRecordWithNoMovementAsksNoModel(t *testing.T) {
	g := newPostmortemGateway(t, "real") // 120s, 100s, 90s: the class did not move enough
	asked := false
	completer := func(context.Context, string) (string, error) {
		asked = true
		return `{"hypotheses":[]}`, nil
	}
	out, err := postmortemWith(io.Discard, pmCfg(g, ""), "plr_b3", postmortemOpts{learningOpts: learningOpts{Completer: completer, Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if asked {
		t.Errorf("a model was asked about a class that did not move")
	}
	for _, want := range []string{"No hypothesis asked for", "pbs_x: version 1.1 (pb_v2) stored"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q (the change on record is still listed, and the report says why no model was asked):\n%s", want, out)
		}
	}
	if strings.Contains(out, "Hypothesis, not a finding") {
		t.Errorf("no hypothesis text when none was asked for:\n%s", out)
	}
}

func TestPostmortemWith_HypothesisCitesOnlyWhatIsOnRecord(t *testing.T) {
	g := newPostmortemGatewayWithClass(t, "real", 300, 100, 90) // the class got faster: there is a movement to explain
	var prompt string
	completer := func(_ context.Context, p string) (string, error) {
		prompt = p
		return `{"hypotheses":[
		  {"claim":"version 1.1 stored between the two runs may have added a step","cites":["pb_v2","plr_b3r"],"test":"certify 1.0 against 1.1"},
		  {"claim":"invented","cites":["plr_nope"],"test":"t"}]}`, nil
	}
	out, err := postmortemWith(io.Discard, pmCfg(g, ""), "plr_b3", postmortemOpts{learningOpts: learningOpts{Completer: completer, Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Hypothesis", hypothesisLabel, "may have added a step", "Rests on: pb_v2, plr_b3r", "1 proposed hypothesis(es) were discarded"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "invented") {
		t.Errorf("a hypothesis citing a run that does not exist must be discarded:\n%s", out)
	}
	if !strings.Contains(prompt, "plr_b3") || !strings.Contains(prompt, "pb_v2") {
		t.Errorf("the model is given the incident's runs and the recorded changes it may cite:\n%s", prompt)
	}
}
