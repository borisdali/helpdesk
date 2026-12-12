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

// noteSeries is the playbook series a follow-up note is filed under: the one whose run carried out
// the recovery, since the breach is about what that run did and a note is baked into a version of
// the series it is on. It is not the incident's own series, which is the triage run's: a rule
// about the restore filed there would sit in diagnosis guidance, where it cannot affect the
// restore (VAULT.md: "a rule about what a fix should not do belongs on the remediation series,
// not the triage one"). Found on the first real run, where both notes landed on
// pbs_pgbackrest_pitr_triage. An incident with no remediation hop falls back to its own series.
func noteSeries(n *incidentNarrative) string {
	if n.Remediation != nil && n.Remediation.Playbook != "" {
		return n.Remediation.Playbook
	}
	if n.IncidentRecord != nil {
		return n.IncidentRecord.SeriesID
	}
	return ""
}

// nothingToExplain is why a model is not asked for a hypothesis, or empty when it should be. A
// hypothesis answers "why did this move": it is asked for when something is recorded as changed
// since the class was last seen, or when the recurrence loop says the class got faster or slower.
// Otherwise there is nothing for it to explain, and a model asked anyway explains noise: on the
// first real run it accounted for a 6-second difference in a class the loop calls "same", with
// causes that were only the entries of the "not on record" list. `vault learning` follows the
// same rule: a number that did not move gets no hypothesis.
func nothingToExplain(in postmortemInput) string {
	if len(in.Changes.Items) > 0 {
		return ""
	}
	if g := in.Group; g != nil && (g.Verdict == recurrenceFaster || g.Verdict == recurrenceSlower) {
		return ""
	}
	return "No hypothesis asked for: nothing is recorded as changed since the class was last seen and the recurrence loop shows no movement, " +
		"so there is nothing for a model to explain. Asked anyway, a model explains noise."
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
	series := noteSeries(in.N)
	if series != "" && len(breaches) > 0 {
		notes, nerr := seriesNotes(cfg, series)
		switch {
		case nerr != nil && opts.FileNotes:
			return "", fmt.Errorf("reading the notes of %s before filing (nothing was filed, so as not to file one twice): %w", series, nerr)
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
		if series != "" {
			if notes, nerr := seriesNotes(cfg, series); nerr == nil {
				in.Filed = matchFiled(breaches, target, entry, notes)
			}
		}
	}

	head := postmortemHead(in)
	hyp := ""
	if opts.Completer != nil {
		if why := nothingToExplain(in); why != "" {
			hyp = "\n  " + why + "\n"
		} else {
			hyp = hypothesize(context.Background(), opts.Completer, opts.Model, "incident "+entry, head, in.Changes, postmortemRunIDs(in.N))
		}
	}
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
	series := noteSeries(in.N)
	switch {
	case in.N.IncidentRecord == nil:
		return nil, fmt.Errorf("incident %s has no incident record, so there is no series to file a note under", in.N.IncidentID)
	case series == "":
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
			"series_id": series, "text": breachNoteText(br, target, entry), "source": audit.NotePostmortem, "run_id": entry,
		}, &n)
		if err != nil {
			return ids, fmt.Errorf("filing the %s follow-up (%d filed before it): %w", br.Key(), len(ids), err)
		}
		ids = append(ids, n.NoteID)
	}
	return ids, nil
}

// postmortemCLI is what `vault postmortem`'s arguments say.
type postmortemCLI struct {
	cfg         *HarnessConfig
	runID       string
	save        string
	fileNotes   bool
	hypothesize bool
}

const postmortemUsage = `Usage: faulttest vault postmortem <run-id> [--save file.md] [--file-notes --operator <you>] [--hypothesize]
  <run-id>  the incident's entry run (plr_...), as ` + "`vault incidents`" + ` lists it`

// parsePostmortemArgs reads the arguments of `vault postmortem`, returning an error for a bad
// one instead of exiting so that a test can run it. The model for --hypothesize is chosen with
// the shared --judge-model, --judge-vendor and --judge-api-key that loadConfig defines.
func parsePostmortemArgs(args []string) (*postmortemCLI, error) {
	fs := flag.NewFlagSet("vault postmortem", flag.ExitOnError)
	c := &postmortemCLI{}
	fs.StringVar(&c.save, "save", "", "Also write the report, as markdown, to this file")
	fs.BoolVar(&c.fileNotes, "file-notes", false, "File the proposed follow-ups as proposed site notes under --operator (a dba_lead confirms them later)")
	fs.BoolVar(&c.hypothesize, "hypothesize", false, "Add a model's labelled hypothesis about what changed (the recorded sections are always shown). The model is chosen with the shared --judge-model, --judge-vendor and --judge-api-key")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault postmortem")
	}
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "plr_") {
		return nil, fmt.Errorf("%s", postmortemUsage)
	}
	c.runID = fs.Args()[0]
	return c, nil
}

func vaultPostmortem(args []string) {
	c, err := parsePostmortemArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	opts := postmortemOpts{FileNotes: c.fileNotes}
	if c.hypothesize {
		if opts.learningOpts, err = hypothesisOpts(c.cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	}
	report, err := postmortemWith(os.Stdout, c.cfg, c.runID, opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(report)
	if c.save != "" {
		if werr := os.WriteFile(c.save, []byte(report), 0o644); werr != nil {
			fmt.Fprintf(os.Stderr, "Error: the report was printed but not saved: %v\n", werr)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "Saved to %s\n", c.save)
	}
}
