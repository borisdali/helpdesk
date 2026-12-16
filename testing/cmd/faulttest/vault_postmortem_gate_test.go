package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// A hypothesis answers "why did this move". On the first real run a model was asked about an
// incident whose class the recurrence loop called "same", with nothing recorded as changed, and it
// accounted for a 6-second difference with the two entries of the "not on record" list. Then, with
// a stored version on record and the class still "same", it wrote circular and ungrounded causes,
// each "resting on" that version. So a model is asked only when the class got faster or slower:
// a change on record is listed, not explained, while the number has not moved.

func TestNothingToExplain(t *testing.T) {
	withChange := changeSet{Items: []changeItem{{Ref: "pb_1", What: "version stored"}}}
	for _, c := range []struct {
		name      string
		in        postmortemInput
		explained bool // true: a model should be asked
	}{
		{"nothing changed and the class is the same", postmortemInput{Group: &recurrenceGroup{Verdict: recurrenceSame}}, false},
		{"nothing changed and there is too little data", postmortemInput{Group: &recurrenceGroup{Verdict: learningNotEnough}}, false},
		{"the first of its class", postmortemInput{}, false},
		// The real run on plr_9acc1696: a version stored in the window, the class "same".
		{"a change is on record but the class is the same", postmortemInput{Changes: withChange, Group: &recurrenceGroup{Verdict: recurrenceSame}}, false},
		{"a change is on record and there is too little data", postmortemInput{Changes: withChange, Group: &recurrenceGroup{Verdict: learningNotEnough}}, false},
		{"a change is on record and it is the first of its class", postmortemInput{Changes: withChange}, false},
		{"the class got slower", postmortemInput{Group: &recurrenceGroup{Verdict: recurrenceSlower}}, true},
		{"the class got faster", postmortemInput{Group: &recurrenceGroup{Verdict: recurrenceFaster}}, true},
		{"slower with a change on record", postmortemInput{Changes: withChange, Group: &recurrenceGroup{Verdict: recurrenceSlower}}, true},
	} {
		got := nothingToExplain(c.in)
		if (got == "") != c.explained {
			t.Errorf("%s: nothingToExplain = %q, want a model asked = %v", c.name, got, c.explained)
		}
	}
}

// pmQuietServer serves an incident whose class has three occurrences of the same length and
// whose series has nothing stored or confirmed in the window: the shape of the first real run.
func pmQuietServer(t *testing.T) (url string) {
	t.Helper()
	base := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	listing := audit.IncidentListing{Incidents: []audit.IncidentWithSeries{
		withSeries(resolvedIncident("b1", "missing-data-directory", base, 100, false), "pbs_x"),
		withSeries(resolvedIncident("b2", "missing-data-directory", base.Add(24*time.Hour), 100, false), "pbs_x"),
		withSeries(resolvedIncident("b3", "missing-data-directory", base.Add(48*time.Hour), 100, false), "pbs_x"),
	}}
	for i := range listing.Incidents {
		listing.Incidents[i].Incident.TargetKey = "prod"
	}
	srv := pmIncidentServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/incidents":
			json.NewEncoder(w).Encode(listing) //nolint:errcheck
		case "/api/v1/fleet/playbooks":
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []playbookRef{}}) //nolint:errcheck
		case "/api/v1/fleet/site-notes":
			w.Write([]byte("[]")) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	})
	return srv.URL
}

func TestPostmortemWith_AsksNoModelWhenNothingMovedAndSaysWhy(t *testing.T) {
	var asked atomic.Int32
	completer := func(_ context.Context, _ string) (string, error) {
		asked.Add(1)
		return `{"hypotheses":[{"claim":"the build changed","cites":["plr_b3"],"test":"compare builds"}]}`, nil
	}
	cfg := &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{GatewayURL: pmQuietServer(t)}}
	out, err := postmortemWith(io.Discard, cfg, "plr_b3", postmortemOpts{learningOpts: learningOpts{Completer: completer, Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if asked.Load() != 0 {
		t.Errorf("a model was asked %d time(s) about an incident with nothing to explain", asked.Load())
	}
	for _, want := range []string{"## Hypothesis", "No hypothesis asked for", "the recurrence loop shows no movement", "Asked anyway, a model explains noise"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "the build changed") || strings.Contains(out, "Hypothesis, not a finding") {
		t.Errorf("no hypothesis text may appear when none was asked for:\n%s", out)
	}
}

// ── what the follow-ups section says about the notes ───────────────────────────

func TestPostmortemTail_SaysWhichFollowUpsAreFiled(t *testing.T) {
	n := restoreNarrative(time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC))
	breaches := recoveryBreaches(n.RecoveryDecisions)
	if len(breaches) < 3 {
		t.Fatalf("fixture has %d breaches, want at least three", len(breaches))
	}
	tail := func(filed map[string]string) string {
		return postmortemTail(postmortemInput{N: n, Filed: filed}, breaches)
	}

	none := tail(nil)
	if !strings.Contains(none, "Nothing above is filed") || !strings.Contains(none, "--file-notes") {
		t.Errorf("none filed:\n%s", none)
	}

	all := map[string]string{}
	for i, b := range breaches {
		all[b.Key()] = "note_" + string(rune('a'+i))
	}
	var awaiting []string
	for _, id := range all {
		awaiting = append(awaiting, id)
	}
	sort.Strings(awaiting)
	allOut := postmortemTail(postmortemInput{N: n, Filed: all, Awaiting: awaiting}, breaches)
	if strings.Contains(allOut, "Nothing above is filed") || strings.Contains(allOut, "--file-notes") {
		t.Errorf("every follow-up is filed, and the report must not say otherwise or offer to file them again:\n%s", allOut)
	}
	for _, want := range []string{"All of the above are filed as site notes", "dba_lead"} {
		if !strings.Contains(allOut, want) {
			t.Errorf("all filed: lacks %q:\n%s", want, allOut)
		}
	}
	// Every note still waiting is named, not the first only: on the real run with two filed, the
	// hint offered one to confirm and the other was left for someone to notice.
	for _, id := range awaiting {
		if !strings.Contains(allOut, "faulttest vault note confirm "+id+" --operator") {
			t.Errorf("no confirm hint for %s:\n%s", id, allOut)
		}
	}
	// A filed note that was confirmed or retired since is not offered for confirmation.
	settled := postmortemTail(postmortemInput{N: n, Filed: all, Awaiting: awaiting[:1]}, breaches)
	if strings.Contains(settled, "vault note confirm "+awaiting[1]) || !strings.Contains(settled, "vault note confirm "+awaiting[0]) {
		t.Errorf("only the note still proposed is offered for confirmation:\n%s", settled)
	}
	if none := postmortemTail(postmortemInput{N: n, Filed: all}, breaches); strings.Contains(none, "vault note confirm") || !strings.Contains(none, "None is waiting for a confirmation") {
		t.Errorf("nothing is waiting, and the report must not tell anyone to confirm:\n%s", none)
	}

	some := tail(map[string]string{breaches[0].Key(): "note_x"})
	if !strings.Contains(some, "1 of the 3 above are filed") || !strings.Contains(some, "--file-notes") || strings.Contains(some, "Nothing above is filed") {
		t.Errorf("one of three filed:\n%s", some)
	}
}
