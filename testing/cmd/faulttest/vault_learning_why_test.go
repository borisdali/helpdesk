package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"helpdesk/internal/audit"
)

// whyGateway serves one series with two versions and one site note.
func whyGateway(t *testing.T, stats []versionStats) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/version-stats"):
			json.NewEncoder(w).Encode(map[string]any{"versions": stats}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbooks":
			json.NewEncoder(w).Encode(map[string]any{"playbooks": []playbookRef{ //nolint:errcheck
				{PlaybookID: "pb_old", SeriesID: "pbs_x", Version: "1.2", Source: "system", CreatedAt: t0},
				{PlaybookID: "pb_new", SeriesID: "pbs_x", Version: "1.10", Source: "system", CreatedAt: t1},
			}})
		case r.URL.Path == "/api/v1/fleet/playbooks/pb_old":
			json.NewEncoder(w).Encode(&diffPlaybook{Guidance: "a"}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/playbooks/pb_new":
			json.NewEncoder(w).Encode(&diffPlaybook{Guidance: "a\nb"}) //nolint:errcheck
		case r.URL.Path == "/api/v1/fleet/site-notes":
			json.NewEncoder(w).Encode([]audit.SiteNote{{NoteID: "note_1", Text: "never kill ldgr_sync", Status: audit.NoteConfirmed, ConfirmedAt: t1}}) //nolint:errcheck
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLearningPlaybook_ShowsRecordedChangesOnlyWhereTheVerdictMoved(t *testing.T) {
	moved := whyGateway(t, []versionStats{version("1.10", 10, 0.9, 4, 30), version("1.2", 10, 0.5, 8, 60)})
	out, err := learningPlaybook(moved.URL, "key", "pbs_x")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Improving.", "What changed, as recorded (pbs_x, 1.2 → 1.10)", "1.10 stored", "guidance: +1 −0 lines", "note_1", "never kill ldgr_sync"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Hypothesis, not a finding") {
		t.Errorf("a hypothesis is printed only when asked for:\n%s", out)
	}

	flat := whyGateway(t, []versionStats{version("1.10", 10, 0.5, 8, 60), version("1.2", 10, 0.5, 8, 60)})
	out, err = learningPlaybook(flat.URL, "key", "pbs_x")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "What changed") {
		t.Errorf("nothing moved, so there is nothing to explain:\n%s", out)
	}
}

func TestLearningPlaybook_HypothesisWhenAskedAndTheVerdictIsUntouched(t *testing.T) {
	moved := whyGateway(t, []versionStats{version("1.10", 10, 0.9, 4, 30), version("1.2", 10, 0.5, 8, 60)})
	var prompt string
	completer := func(_ context.Context, p string) (string, error) {
		prompt = p
		return `{"hypotheses":[{"claim":"the note may have made the agent skip the kill step","cites":["note_1"],"test":"certify 1.2 against 1.10"}]}`, nil
	}
	plain, _ := learningPlaybook(moved.URL, "key", "pbs_x")
	out, err := learningPlaybookWith(moved.URL, "key", "pbs_x", learningOpts{Completer: completer, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, plain) {
		t.Errorf("the loop and the recorded changes must be the same with and without a model:\n--- with:\n%s\n--- without:\n%s", out, plain)
	}
	for _, want := range []string{hypothesisLabel, "may have made the agent skip the kill step", "Rests on: note_1"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if !strings.Contains(prompt, "[note_1]") || !strings.Contains(prompt, "Improving") {
		t.Errorf("the model must be given the record and the loop's own text:\n%s", prompt)
	}
}
