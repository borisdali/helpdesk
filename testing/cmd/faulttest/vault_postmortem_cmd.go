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
	"sort"
	"strings"

	"helpdesk/internal/audit"
)

// postmortemOpts is what a postmortem may add to the recorded report.
type postmortemOpts struct {
	// learningOpts holds the model for the hypothesis; it is off when Completer is nil.
	learningOpts
	// FileNotes files the proposed follow-ups as proposed site notes under the operator's name.
	FileNotes bool
	// Lesson is what a person now knows, in their own words. Filing it also files the generated
	// follow-ups (the evidence beside the knowledge), as separate notes: each is proposed and
	// confirmed on its own, so a dba_lead may confirm the lesson and retire a flag.
	Lesson string
	// LessonSeries is the series the lesson goes on; the default is the one that carried out the
	// recovery. A lesson about the diagnosis belongs on the triage series.
	LessonSeries string
}

// maxLessonLen is the store's limit for a note: one thing the system should know, not a document.
const maxLessonLen = 2000

// cleanLesson trims a lesson and refuses one that cannot be filed. An empty string is "no lesson".
func cleanLesson(s string) (string, error) {
	s = strings.TrimSpace(s)
	if n := len([]rune(s)); n > maxLessonLen {
		return "", fmt.Errorf("the lesson is %d characters, the limit is %d: a note is one thing the system should know, not a document", n, maxLessonLen)
	}
	return s, nil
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
		src := gatewayChangeSources(gatewayURL, apiKey)
		if pair, ok := previousOccurrence(*in.Group, rec.EntryRunID); ok {
			in.Changes = recurrenceChanges(pair, src)
		}
		for _, o := range in.Group.Occurrences {
			if o.RunID == rec.EntryRunID {
				in.Ran = ranVersions(o, src)
				break
			}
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
// hypothesis answers "why did this move": it is asked for only when the recurrence loop says the
// class got faster or slower. A change on record is not a reason by itself: it is listed under
// "what changed" either way, but when the number did not move there is nothing for it to have
// caused. A model asked anyway explains noise. Twice on real runs: it accounted for a 6-second
// difference in a class the loop calls "same", and, with a stored version on record and the class
// still "same", it wrote that the version may have changed the classification of an incident that
// is in that class, then two causes copied from the "not on record" list, each "resting on" the
// version. `vault learning` follows the same rule: a number that did not move gets no hypothesis.
func nothingToExplain(in postmortemInput) string {
	if g := in.Group; g != nil && (g.Verdict == recurrenceFaster || g.Verdict == recurrenceSlower) {
		return ""
	}
	return "No hypothesis asked for: the recurrence loop shows no movement in this class (faster or slower), " +
		"so there is nothing for a model to explain. What is on record as changed is listed above either way. Asked anyway, a model explains noise."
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

// readNotesOf reads the notes of each distinct, non-empty series. A series that cannot be read is
// left out of the map and named in the error; the others are still returned.
func readNotesOf(cfg *HarnessConfig, series ...string) (map[string][]audit.SiteNote, error) {
	out := map[string][]audit.SiteNote{}
	var failed []string
	var first error
	for _, s := range series {
		if s == "" {
			continue
		}
		if _, done := out[s]; done {
			continue
		}
		notes, err := seriesNotes(cfg, s)
		if err != nil {
			failed, first = append(failed, s), err
			continue
		}
		out[s] = notes
	}
	if len(failed) > 0 {
		return out, fmt.Errorf("reading the notes of %s: %w", strings.Join(failed, ", "), first)
	}
	return out, nil
}

// lessonsOn are the notes people put on this run through the postmortem: its notes with the source
// `postmortem` whose words are not one of the generated follow-ups (those are the evidence, and the
// lessons are the knowledge).
func lessonsOn(notes map[string][]audit.SiteNote, runID string, generated []string) []audit.SiteNote {
	gen := map[string]bool{}
	for _, g := range generated {
		gen[g] = true
	}
	var out []audit.SiteNote
	seen := map[string]bool{}
	for _, ns := range notes {
		for _, n := range ns {
			if n.Source == audit.NotePostmortem && n.RunID == runID && !gen[n.Text] && !seen[n.NoteID] {
				seen[n.NoteID] = true
				out = append(out, n)
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// fileLesson files a person's words as one proposed note on the run, or says it is already there:
// the same words on the same run and series are one note, so asking twice files once.
func fileLesson(cfg *HarnessConfig, series, entry, text string, existing []audit.SiteNote) (id string, already bool, err error) {
	for _, n := range existing {
		if n.Source == audit.NotePostmortem && n.RunID == entry && n.Text == text {
			return n.NoteID, true, nil
		}
	}
	var n noteCreated
	if err := noteAPI(cfg, http.MethodPost, "/api/v1/fleet/site-notes", map[string]string{
		"series_id": series, "text": text, "source": audit.NotePostmortem, "run_id": entry,
	}, &n); err != nil {
		return "", false, fmt.Errorf("filing the lesson: %w", err)
	}
	return n.NoteID, false, nil
}

// postmortemWith builds the report for an incident, and files its proposed notes when asked.
func postmortemWith(out io.Writer, cfg *HarnessConfig, runID string, opts postmortemOpts) (string, error) {
	lesson, err := cleanLesson(opts.Lesson)
	if err != nil {
		return "", err
	}
	// A lesson is filed together with the generated follow-ups: the evidence beside the knowledge.
	filing := opts.FileNotes || lesson != ""
	if filing {
		if err := requireOperator(cfg, "filing a follow-up"); err != nil {
			return "", err
		}
	}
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
	var generated []string
	for _, br := range breaches {
		generated = append(generated, breachNoteText(br, target, entry))
	}
	series := noteSeries(in.N)
	lessonSeries := blankOr(opts.LessonSeries, series)
	if lesson != "" {
		switch {
		case rec == nil:
			return "", fmt.Errorf("incident %s has no incident record, so there is no series to file a lesson under", in.N.IncidentID)
		case lessonSeries == "":
			return "", fmt.Errorf("incident %s used no playbook series: say which to file the lesson under with --series", in.N.IncidentID)
		}
	}

	// What is already filed, whether or not this call files more. A failed read is fatal only when
	// filing, because filing blind could file a note twice; a report can do without.
	notes, rerr := readNotesOf(cfg, series, lessonSeries)
	if rerr != nil && filing {
		return "", fmt.Errorf("%w (nothing was filed, so as not to file one twice)", rerr)
	}
	in.Filed = matchFiled(breaches, target, entry, notes[series])

	var filedNow []string
	var lessonLine string
	var lessonFiled bool
	if filing {
		if series == "" && !opts.FileNotes && len(breaches) > 0 {
			// Only a lesson was asked for and the follow-ups have no series to go on: the lesson,
			// which was given one, is still filed, and the report says what was not.
			lessonLine = "The generated follow-ups were not filed: this incident used no playbook series for them to go on.\n"
		} else {
			ids, ferr := filePostmortemNotes(cfg, in, breaches, target, entry)
			filedNow = ids
			if ferr != nil {
				return "", ferr
			}
		}
		if lesson != "" {
			id, already, lerr := fileLesson(cfg, lessonSeries, entry, lesson, notes[lessonSeries])
			if lerr != nil {
				return "", lerr
			}
			if already {
				lessonLine += fmt.Sprintf("The lesson is already filed as %s.\n", id)
			} else {
				lessonLine += fmt.Sprintf("Filed the lesson as %s (proposed, under %s).\n", id, lessonSeries)
				lessonFiled = true
			}
		}
		if len(filedNow) > 0 || lessonFiled {
			// Read again so the report shows what is filed now.
			if again, err := readNotesOf(cfg, series, lessonSeries); err == nil {
				notes = again
				in.Filed = matchFiled(breaches, target, entry, notes[series])
			}
		}
	}
	in.Lessons = lessonsOn(notes, entry, generated)
	in.Awaiting = awaitingOf(in.Filed, notes[series])
	// How a person closed the follow-up, if one did. A failed read leaves it out: the report is
	// still worth having, and a closure is only ever added to it, never needed to build it.
	if recs, cerr := readClosures(cfg, entry); cerr == nil && len(recs) > 0 {
		last := recs[len(recs)-1]
		in.Closure = &last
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
		fmt.Fprintf(out, "Filed %d proposed follow-up note(s): %s\n", len(filedNow), strings.Join(filedNow, ", "))
	}
	fmt.Fprint(out, lessonLine)
	if len(filedNow) > 0 || lessonFiled {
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
	case len(breaches) == 0:
		return nil, nil
	case in.N.IncidentRecord == nil:
		return nil, fmt.Errorf("incident %s has no incident record, so there is no series to file a note under", in.N.IncidentID)
	case series == "":
		return nil, fmt.Errorf("incident %s used no playbook series, so there is none to file a note under", in.N.IncidentID)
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
	lesson      string
	series      string
}

const postmortemUsage = `Usage: faulttest vault postmortem <run-id> [--save file.md] [--file-notes | --lesson "..." [--series pbs_...]] --operator <you> [--hypothesize]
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
	fs.StringVar(&c.lesson, "lesson", "", "What you now know, in your own words: filed as one proposed note (with the generated follow-ups beside it as separate notes) under --operator")
	fs.StringVar(&c.series, "series", "", "The series a --lesson is filed under (default: the series that carried out the recovery; a lesson about the diagnosis belongs on the triage series)")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault postmortem")
	}
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "plr_") {
		return nil, fmt.Errorf("%s", postmortemUsage)
	}
	c.runID = fs.Args()[0]
	lessonGiven := false
	fs.Visit(func(f *flag.Flag) { lessonGiven = lessonGiven || f.Name == "lesson" })
	if lessonGiven {
		l, err := cleanLesson(c.lesson)
		switch {
		case err != nil:
			return nil, err
		case l == "":
			return nil, fmt.Errorf("--lesson is empty: say what you now know")
		}
		c.lesson = l
	}
	if c.series != "" && !lessonGiven {
		return nil, fmt.Errorf("--series says where a --lesson goes: give the lesson, or leave --series out")
	}
	return c, nil
}

func vaultPostmortem(args []string) {
	// `close` and `list` are subcommands; anything else is the run of an incident.
	if len(args) > 0 {
		switch args[0] {
		case "close":
			vaultPostmortemClose(args[1:])
			return
		case "list":
			vaultPostmortemList(args[1:])
			return
		}
	}
	c, err := parsePostmortemArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	opts := postmortemOpts{FileNotes: c.fileNotes, Lesson: c.lesson, LessonSeries: c.series}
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
