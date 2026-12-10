package main

// The command side of `faulttest vault postmortem`: reading the incident, the class it belongs
// to and what changed from the gateway, building the report (vault_postmortem.go), optionally
// adding a labelled hypothesis, and filing the proposed notes when asked.

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"strings"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// postmortemOpts is what a postmortem may add to the recorded report.
type postmortemOpts struct {
	// learningOpts holds the model for the hypothesis; it is off when Completer is nil.
	learningOpts
	// FileNotes files the proposed follow-ups as proposed site notes under the operator's name.
	FileNotes bool
}

// gatherPostmortem reads what the report is built from. An earlier-incidents read that fails
// does not fail the report: it is said in the report.
func gatherPostmortem(gatewayURL, apiKey, runID string) (postmortemInput, error) {
	n, err := fetchIncidentNarrative(gatewayURL, apiKey, runID)
	if err != nil {
		return postmortemInput{}, err
	}
	in := postmortemInput{N: n}
	rec := n.IncidentRecord
	if rec == nil || rec.TargetKey == "" || strings.TrimSpace(rec.Attribution) == "" || rec.Status != audit.IncidentStatusResolved {
		return in, nil
	}
	l, err := fetchIncidentListing(gatewayURL, apiKey, learningQuery(rec.Origin, rec.TargetKey, learningMaxLimit, true))
	if err != nil {
		in.GroupErr = err.Error()
		return in, nil
	}
	groups, _ := recurrenceGroups(l)
	for i := range groups {
		if groups[i].Attribution == strings.TrimSpace(rec.Attribution) {
			in.Group = &groups[i]
			break
		}
	}
	if in.Group != nil {
		if pair, ok := previousOccurrence(*in.Group, rec.EntryRunID); ok {
			in.Changes = recurrenceChanges(pair, gatewayChangeSources(gatewayURL, apiKey))
		}
	}
	return in, nil
}

// matchFiled finds, among a series' notes, the ones that already carry a breach of this run: a
// postmortem note on the run whose words are the ones the breach would be filed with. A note
// that was retired or redacted since still counts, so that a decision against it is not undone by
// filing it again.
func matchFiled(breaches []recoveryBreach, target, runID string, notes []audit.SiteNote) map[string]string {
	filed := map[string]string{}
	for _, br := range breaches {
		want := breachNoteText(br, target, runID)
		for _, n := range notes {
			if n.Source == audit.NotePostmortem && n.RunID == runID && n.Text == want {
				filed[br.Key()] = n.NoteID
				break
			}
		}
	}
	return filed
}

// seriesNotes lists every note of a series, whatever its status.
func seriesNotes(cfg *HarnessConfig, series string) ([]audit.SiteNote, error) {
	var notes []audit.SiteNote
	err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes?series_id="+neturl.QueryEscape(series), nil, &notes)
	return notes, err
}

// postmortemWith builds the report for an incident, and files its proposed notes when asked.
func postmortemWith(out io.Writer, cfg *HarnessConfig, runID string, opts postmortemOpts) (string, error) {
	in, err := gatherPostmortem(cfg.GatewayURL, cfg.GatewayAPIKey, runID)
	if err != nil {
		return "", err
	}
	rec := in.N.IncidentRecord
	target, entry := "", in.N.IncidentID
	if rec != nil {
		target, entry = rec.TargetKey, blankOr(rec.EntryRunID, entry)
	}
	breaches := recoveryBreaches(in.N.RecoveryDecisions)

	// What is already filed, whether or not this call files more.
	var filedNow []string
	if rec != nil && rec.SeriesID != "" && len(breaches) > 0 {
		notes, nerr := seriesNotes(cfg, rec.SeriesID)
		switch {
		case nerr != nil && opts.FileNotes:
			return "", fmt.Errorf("reading the notes of %s before filing (nothing was filed, so as not to file one twice): %w", rec.SeriesID, nerr)
		case nerr == nil:
			in.Filed = matchFiled(breaches, target, entry, notes)
		}
	}
	if opts.FileNotes {
		ids, ferr := filePostmortemNotes(cfg, in, breaches, target, entry)
		filedNow = ids
		if ferr != nil {
			return "", ferr
		}
		// Show the notes as filed in the report itself.
		if rec != nil && rec.SeriesID != "" {
			if notes, nerr := seriesNotes(cfg, rec.SeriesID); nerr == nil {
				in.Filed = matchFiled(breaches, target, entry, notes)
			}
		}
	}

	head := postmortemHead(in)
	hyp := hypothesize(context.Background(), opts.Completer, opts.Model, "incident "+entry, head, in.Changes, postmortemRunIDs(in.N))
	report, _ := buildPostmortem(in, hyp)
	if len(filedNow) > 0 {
		fmt.Fprintf(out, "Filed %d proposed note(s): %s\n", len(filedNow), strings.Join(filedNow, ", "))
		if rec != nil && rec.Origin == audit.IncidentOriginFaulttest {
			fmt.Fprintln(out, "The incident is fault-injected, so `vault note list` leaves these notes out unless it is given --origin all.")
		}
	}
	return report, nil
}

// filePostmortemNotes files each breach that is not filed yet as a proposed site note, under the
// operator's name, and returns the ids of the ones it filed. It files nothing when it cannot name
// a person, a series or a run.
func filePostmortemNotes(cfg *HarnessConfig, in postmortemInput, breaches []recoveryBreach, target, entry string) ([]string, error) {
	if err := requireOperator(cfg, "filing a follow-up"); err != nil {
		return nil, err
	}
	rec := in.N.IncidentRecord
	switch {
	case rec == nil:
		return nil, fmt.Errorf("incident %s has no incident record, so there is no series to file a note under", in.N.IncidentID)
	case rec.SeriesID == "":
		return nil, fmt.Errorf("incident %s used no playbook series, so there is none to file a note under", in.N.IncidentID)
	case len(breaches) == 0:
		return nil, nil
	}
	var ids []string
	for _, br := range breaches {
		if in.Filed[br.Key()] != "" {
			continue
		}
		var n noteCreated
		err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes", map[string]string{
			"series_id": rec.SeriesID, "text": breachNoteText(br, target, entry), "source": audit.NotePostmortem, "run_id": entry,
		}, &n)
		if err != nil {
			return ids, fmt.Errorf("filing the %s follow-up (%d filed before it): %w", br.Key(), len(ids), err)
		}
		ids = append(ids, n.NoteID)
	}
	return ids, nil
}

func vaultPostmortem(args []string) {
	fs := flag.NewFlagSet("vault postmortem", flag.ExitOnError)
	save := fs.String("save", "", "Also write the report, as markdown, to this file")
	fileNotes := fs.Bool("file-notes", false, "File the proposed follow-ups as proposed site notes under --operator (a dba_lead confirms them later)")
	hypothesizeFlag := fs.Bool("hypothesize", false, "Add a model's labelled hypothesis about what changed (the recorded sections are always shown)")
	judgeModel := fs.String("judge-model", "", "Model name for --hypothesize (default: HELPDESK_MODEL_NAME)")
	judgeVendor := fs.String("judge-vendor", "", "Model vendor for --hypothesize: anthropic or google (default: HELPDESK_MODEL_VENDOR)")
	judgeAPIKey := fs.String("judge-api-key", os.Getenv("HELPDESK_API_KEY"), "API key for --hypothesize")
	cfg := loadConfig(fs, args)
	if cfg.GatewayURL == "" {
		fmt.Fprintln(os.Stderr, "Error: --gateway URL is required for vault postmortem")
		os.Exit(1)
	}
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "plr_") {
		fmt.Fprintln(os.Stderr, "Usage: faulttest vault postmortem <run-id> [--save file.md] [--file-notes --operator <you>] [--hypothesize]")
		fmt.Fprintln(os.Stderr, "  <run-id>  the incident's entry run (plr_...), as `vault incidents` lists it")
		os.Exit(1)
	}
	var opts postmortemOpts
	opts.FileNotes = *fileNotes
	if *hypothesizeFlag {
		completer, cerr := newJudgeCompleter(context.Background(), &HarnessConfig{HarnessConfig: faultlib.HarnessConfig{
			JudgeVendor: *judgeVendor, JudgeModel: *judgeModel, JudgeAPIKey: *judgeAPIKey,
		}})
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "Error: could not start the model for --hypothesize: %v\n", cerr)
			fmt.Fprintln(os.Stderr, "  Set HELPDESK_MODEL_VENDOR / HELPDESK_MODEL_NAME / HELPDESK_API_KEY or use --judge-* flags.")
			os.Exit(1)
		}
		opts.learningOpts = learningOpts{Completer: completer, Model: blankOr(*judgeModel, os.Getenv("HELPDESK_MODEL_NAME"))}
	}
	report, err := postmortemWith(os.Stdout, cfg, fs.Args()[0], opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(report)
	if *save != "" {
		if werr := os.WriteFile(*save, []byte(report), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "Error: the report was printed but not saved: %v\n", werr)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Saved to %s\n", *save)
	}
}
