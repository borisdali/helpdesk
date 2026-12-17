package main

// `faulttest vault postmortem list`: where each restore incident's postmortem follow-up stands.
//
// A postmortem is not stored: it is assembled from the record each time it is asked for. What can be
// listed is the loop around it. A breach of an objective is a thing someone must decide about, and the
// decision leaves a trail that is already recorded: a follow-up note (proposed, confirmed, retired), a
// closure ("a policy changed instead", "accepted, because..."), the playbook version a confirmed note
// was built into, and the later occurrences of the failure class. This reads that trail and says which
// step each breached incident has reached, so that "breached and nobody has followed up" can be seen.
//
// It stores nothing, so it cannot go stale, and it never reports a read that failed as "nobody did
// anything": an unreadable record is shown as unknown.

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/availability"
)

// The states of a breached incident's follow-up, from nothing done to a version built and measured.
const (
	loopNoFollowUp = "no follow-up"
	loopProposed   = "proposed"
	loopClosed     = "closed"
	loopDeclined   = "declined"
	loopConfirmed  = "confirmed"
	loopInVersion  = "in a version"
	loopNoBreach   = "no breach"
	// loopUnknown: a record needed to tell could not be read.
	loopUnknown = "unknown"
	// loopUnreadable: the incident itself could not be read.
	loopUnreadable = "unreadable"
)

// loopVersion is a playbook version a confirmed note was built into.
type loopVersion struct {
	Series, Version string
	// PlaybookID is the version's id, which the runs record: two versions of a series can carry one label.
	PlaybookID string
	Active     bool
	StoredAt   time.Time
}

func (v loopVersion) label() string {
	s := v.Series + " " + blankOr(v.Version, "(version not resolved)")
	switch {
	case v.PlaybookID != "" && v.Active:
		s += " (" + v.PlaybookID + ", active)"
	case v.PlaybookID != "":
		s += " (" + v.PlaybookID + ")"
	case v.Active:
		s += " (active)"
	}
	return s
}

// loopInput is what one incident's state is read from.
type loopInput struct {
	Breaches []recoveryBreach
	// Notes are this incident's notes with the source postmortem, of any status and whether
	// generated or written by a person.
	Notes   []audit.SiteNote
	Closure *audit.ClosureRecord
	// Versions are the versions each confirmed note was built into, by note id.
	Versions map[string][]loopVersion
	// Later counts the later occurrences of the incident's class since a version was stored, and the
	// recurrence loop's verdict for the class. A negative count means it could not be told.
	Later func(v loopVersion) (n int, verdict string)
	// Ran counts, among the class's later occurrences, how many recorded which version they ran (known)
	// and how many of those ran this one (used). Nil when that was not read.
	Ran func(v loopVersion) (used, known int)
	// Unknown says what could not be read, which keeps "no follow-up" from being claimed.
	Unknown string
}

// loopState is where the follow-up stands, and a line saying how it is known.
type loopState struct {
	State, Detail string
	// Open is true while the follow-up still needs someone: nothing done, awaiting confirmation, or
	// confirmed but not yet in a version, or not known.
	Open bool
}

// loopStateOf reads the state from the end of the path back: a note built into a version is further
// along than one confirmed, which is further than one proposed. A closure decides the case when no
// note was confirmed. It is pure so that every state can be checked without a gateway.
func loopStateOf(in loopInput) loopState {
	var confirmed, proposed, retired []audit.SiteNote
	for _, n := range in.Notes {
		switch n.Status {
		case audit.NoteConfirmed:
			confirmed = append(confirmed, n)
		case audit.NoteProposed:
			proposed = append(proposed, n)
		case audit.NoteRetired:
			retired = append(retired, n)
		}
	}
	switch {
	case len(confirmed) > 0:
		var best *loopVersion
		for _, n := range confirmed {
			vs := in.Versions[n.NoteID]
			for i := range vs {
				if best == nil || vs[i].StoredAt.After(best.StoredAt) {
					best = &vs[i]
				}
			}
		}
		if best == nil {
			by := confirmed[len(confirmed)-1].ConfirmedBy
			return loopState{State: loopConfirmed, Open: true,
				Detail: fmt.Sprintf("confirmed by %s; not built into a version yet (a new version is generated with `vault suggest-update`)", blankOr(by, "a dba_lead"))}
		}
		detail := best.label()
		if in.Later != nil {
			if n, verdict := in.Later(*best); n >= 0 {
				detail += fmt.Sprintf(": %d later occurrence(s) of the class since it was stored, the loop says %q", n, strings.ReplaceAll(verdict, "_", " "))
				if n > 0 {
					// "with" needs the version each run recorded; where none did, it is only "since".
					switch {
					case in.Ran == nil:
						detail += " (since, not with: which version those runs ran was not read)"
					default:
						used, known := in.Ran(*best)
						if known == 0 {
							detail += " (since, not with: those runs recorded no version)"
						} else {
							detail += fmt.Sprintf("; %d of them ran this version, as each run recorded it (%d recorded a version)", used, known)
						}
					}
				}
			}
		}
		return loopState{State: loopInVersion, Detail: detail}
	case in.Closure != nil:
		c := in.Closure
		detail := fmt.Sprintf("%s by %s on %s: %s", c.Kind, c.ClosedBy, changeStamp(c.At), pmClip(c.Reason, 140))
		if c.Ref != "" {
			detail += " [ref " + c.Ref + "]"
		}
		if c.Owner != "" {
			detail += " [owner " + c.Owner + "]"
		}
		return loopState{State: loopClosed, Detail: detail}
	case len(proposed) > 0:
		return loopState{State: loopProposed, Open: true,
			Detail: fmt.Sprintf("%d note(s) awaiting a dba_lead (`vault note confirm`, or retire with a reason)", len(proposed))}
	case len(retired) > 0:
		sort.SliceStable(retired, func(i, j int) bool { return retired[i].RetiredAt.Before(retired[j].RetiredAt) })
		last := retired[len(retired)-1]
		return loopState{State: loopDeclined,
			Detail: fmt.Sprintf("retired by %s on %s: %s", blankOr(last.RetiredBy, "someone"), changeStamp(last.RetiredAt), pmClip(blankOr(last.RetiredReason, "no reason recorded"), 140))}
	case in.Unknown != "":
		return loopState{State: loopUnknown, Open: true, Detail: in.Unknown + ": this is not the same as nobody having acted"}
	case len(in.Breaches) == 0:
		return loopState{State: loopNoBreach}
	}
	return loopState{State: loopNoFollowUp, Open: true}
}

// loopRow is one incident in the list.
type loopRow struct {
	RunID, Database, Class, Origin string
	At                             time.Time
	Breaches                       []recoveryBreach
	State                          loopState
}

func breachLabels(bs []recoveryBreach) string {
	var out []string
	for _, b := range bs {
		switch b.Kind {
		case breachAcknowledged:
			out = append(out, "ack:"+b.Objective)
		default:
			out = append(out, b.Kind)
		}
	}
	return strings.Join(out, ", ")
}

// formatLoopList prints the rows and what they leave out.
func formatLoopList(rows []loopRow, f loopFooter) string {
	var b strings.Builder
	if len(rows) == 0 {
		b.WriteString("No restore incident to show.\n")
	} else {
		fmt.Fprintf(&b, "%-14s %-16s %-17s %-22s %s\n", "RUN", "DATABASE", "WHEN", "BREACHES", "FOLLOW-UP")
		for _, r := range rows {
			fmt.Fprintf(&b, "%-14s %-16s %-17s %-22s %s\n", r.RunID, pmClip(blankOr(r.Database, "-"), 16), changeStamp(r.At), blankOr(breachLabels(r.Breaches), "-"), r.State.State)
			if r.State.Detail != "" {
				fmt.Fprintf(&b, "%-14s ↳ %s\n", "", r.State.Detail)
			}
		}
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, "%d restore incident(s) read, %d with a breach, %d shown.\n", f.Restores, f.Breached, len(rows))
	if f.Unreadable > 0 {
		fmt.Fprintf(&b, "%d incident(s) could not be read and are listed as unreadable: that is not the same as having no breach.\n", f.Unreadable)
	}
	if f.Truncated {
		fmt.Fprintf(&b, "The listing was full (the most recent %d incidents): older ones may be left out. Raise --limit or narrow with --since.\n", f.Limit)
	}
	switch f.Origin {
	case "real":
		b.WriteString("Real incidents only; --origin all includes the ones raised by fault injection.\n")
	case "faulttest":
		b.WriteString("Fault-injected incidents only.\n")
	}
	if !f.All {
		b.WriteString("Restores with no breach are not listed (--all lists them).\n")
	}
	b.WriteString("To work one: faulttest vault postmortem <run>   ·   a lesson: --lesson \"...\"   ·   decide without one: faulttest vault postmortem close <run> --kind policy|accepted --reason \"...\"\n")
	return b.String()
}

// loopFooter is what the list says about itself.
type loopFooter struct {
	Restores, Breached, Unreadable, Limit int
	Truncated, All                        bool
	Origin                                string
}

// ── gathering ─────────────────────────────────────────────────────────────────────────────

type loopOpts struct {
	Origin   string
	Database string
	Since    time.Time
	Open     bool
	All      bool
	Limit    int
}

// narrativeResult is one incident's narrative, or why it could not be read.
type narrativeResult struct {
	N   *incidentNarrative
	Err error
}

// fetchNarratives reads the narratives of the given runs, a few at a time: each is a request that
// assembles the whole incident, which is why this lists restores only.
func fetchNarratives(cfg *HarnessConfig, runs []string) []narrativeResult {
	out := make([]narrativeResult, len(runs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, r := range runs {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, r string) {
			defer wg.Done()
			defer func() { <-sem }()
			n, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, r)
			out[i] = narrativeResult{N: n, Err: err}
		}(i, r)
	}
	wg.Wait()
	return out
}

// postmortemLoops reads the incidents, the notes and the closures and returns the rows to show.
func postmortemLoops(cfg *HarnessConfig, o loopOpts) ([]loopRow, loopFooter, error) {
	foot := loopFooter{Limit: o.Limit, All: o.All, Origin: o.Origin}
	l, err := fetchIncidentListing(cfg.GatewayURL, cfg.GatewayAPIKey, learningQuery(o.Origin, o.Database, o.Limit, true))
	if err != nil {
		return nil, foot, fmt.Errorf("reading the incidents: %w", err)
	}
	foot.Truncated = l.Truncated

	// Only an incident that ran a restore series can have a restore breach, and the listing already
	// says which did, so only those narratives are read.
	var runs []string
	byRun := map[string]*audit.Incident{}
	for _, inc := range l.Incidents {
		i := inc.Incident
		if i == nil || (!o.Since.IsZero() && i.DetectedAt.Before(o.Since)) {
			continue
		}
		for _, run := range inc.Runs {
			if sliceHas(availability.RestoreSeries, run.SeriesID) {
				runs = append(runs, i.EntryRunID)
				byRun[i.EntryRunID] = i
				break
			}
		}
	}
	foot.Restores = len(runs)
	narr := fetchNarratives(cfg, runs)

	// What people recorded, read once. A failed read is carried into each row's state.
	var notesErr, closuresErr string
	var allNotes []audit.SiteNote
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes", nil, &allNotes); err != nil {
		notesErr = "the site notes could not be read"
	}
	notesByRun := map[string][]audit.SiteNote{}
	for _, n := range allNotes {
		if n.Source == audit.NotePostmortem {
			notesByRun[n.RunID] = append(notesByRun[n.RunID], n)
		}
	}
	closures, cerr := readClosures(cfg, "")
	if cerr != nil {
		closuresErr = "the closures could not be read"
	}
	latest := latestClosures(closures)

	// The versions each confirmed note was built into, and the class's later occurrences.
	cache := seriesCache{}
	versionsOf := map[string][]loopVersion{}
	for _, ns := range notesByRun {
		for _, n := range ns {
			if n.Status != audit.NoteConfirmed {
				continue
			}
			var d noteDetail
			if err := noteAPI(cfg, http.MethodGet, "/api/v1/fleet/site-notes/"+neturl.PathEscape(n.NoteID), nil, &d); err != nil {
				continue
			}
			info := cache.get(cfg, n.SeriesID)
			for _, ev := range resolveEmbedded(cfg, n.SeriesID, d.Uses, cache) {
				versionsOf[n.NoteID] = append(versionsOf[n.NoteID], loopVersion{
					Series: ev.SeriesID, Version: ev.Version, PlaybookID: ev.PlaybookID, Active: ev.Active, StoredAt: info.byID[ev.PlaybookID].CreatedAt})
			}
		}
	}
	groups := classGroups(l)

	var rows []loopRow
	for k, r := range narr {
		run := runs[k]
		inc := byRun[run]
		row := loopRow{RunID: run, Database: inc.TargetKey, Class: inc.Attribution, Origin: inc.Origin, At: inc.DetectedAt}
		if r.Err != nil {
			row.State = loopState{State: loopUnreadable, Open: true, Detail: "the incident could not be read: " + r.Err.Error()}
			foot.Unreadable++
			rows = append(rows, row)
			continue
		}
		row.Breaches = recoveryBreaches(r.N.RecoveryDecisions)
		if len(row.Breaches) > 0 {
			foot.Breached++
		}
		in := loopInput{Breaches: row.Breaches, Notes: notesByRun[run], Versions: versionsOf, Unknown: strings.TrimSpace(notesErr + " " + closuresErr)}
		if c, ok := latest[run]; ok {
			cc := c
			in.Closure = &cc
		}
		g := groups[inc.TargetKey+"|"+strings.TrimSpace(inc.Attribution)]
		in.Later = func(v loopVersion) (int, string) {
			if g == nil {
				return -1, ""
			}
			n := 0
			for _, o := range g.Occurrences {
				if o.At.After(v.StoredAt) {
					n++
				}
			}
			return n, g.Verdict
		}
		in.Ran = func(v loopVersion) (int, int) {
			if g == nil {
				return 0, 0
			}
			used, known := 0, 0
			for _, o := range g.Occurrences {
				if !o.At.After(v.StoredAt) {
					continue
				}
				if id := o.Used[v.Series]; id != "" {
					known++
					if id == v.PlaybookID {
						used++
					}
				}
			}
			return used, known
		}
		row.State = loopStateOf(in)
		// An incident with no breach is listed only when asked for, or when someone acted on it anyway.
		if len(row.Breaches) == 0 && !o.All && row.State.State == loopNoBreach {
			continue
		}
		if o.Open && !row.State.Open {
			continue
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].At.After(rows[j].At) })
	return rows, foot, nil
}

// classGroups groups the listing's resolved incidents into failure classes per database, so that a
// class is compared with its own earlier occurrences on its own database.
func classGroups(l *audit.IncidentListing) map[string]*recurrenceGroup {
	byDB := map[string]*audit.IncidentListing{}
	for _, inc := range l.Incidents {
		if inc.Incident == nil {
			continue
		}
		db := inc.Incident.TargetKey
		if byDB[db] == nil {
			byDB[db] = &audit.IncidentListing{}
		}
		byDB[db].Incidents = append(byDB[db].Incidents, inc)
	}
	out := map[string]*recurrenceGroup{}
	for db, sub := range byDB {
		groups, _ := recurrenceGroups(sub)
		for i := range groups {
			out[db+"|"+groups[i].Attribution] = &groups[i]
		}
	}
	return out
}

func sliceHas(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// ── command ───────────────────────────────────────────────────────────────────────────────

const postmortemListUsage = `Usage: faulttest vault postmortem list [--origin real|faulttest|all] [--since DATE] [--database KEY] [--open] [--all] [--limit N]
  Where each restore incident's follow-up stands: no follow-up, proposed, confirmed, built into a version,
  closed with a decision, or declined. Stores nothing: it reads what is recorded.`

type postmortemListCLI struct {
	cfg  *HarnessConfig
	opts loopOpts
}

func parsePostmortemListArgs(args []string) (*postmortemListCLI, error) {
	fs := flag.NewFlagSet("vault postmortem list", flag.ExitOnError)
	c := &postmortemListCLI{}
	var since string
	fs.StringVar(&c.opts.Origin, "origin", "real", "Which incidents to read: real, faulttest or all")
	fs.StringVar(&since, "since", "", "Only incidents detected on or after this date (YYYY-MM-DD or RFC 3339)")
	fs.StringVar(&c.opts.Database, "database", "", "Only this database (a db_servers key)")
	fs.BoolVar(&c.opts.Open, "open", false, "Only follow-ups that still need someone: nothing done, awaiting confirmation, confirmed but not in a version, or not known")
	fs.BoolVar(&c.opts.All, "all", false, "Also list restores with no breach")
	fs.IntVar(&c.opts.Limit, "limit", learningMaxLimit, "How many of the most recent incidents to look through (1 to 200)")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault postmortem list")
	}
	if len(fs.Args()) != 0 {
		return nil, fmt.Errorf("%s", postmortemListUsage)
	}
	switch c.opts.Origin {
	case "real", "faulttest", "all":
	default:
		return nil, fmt.Errorf("--origin must be real, faulttest or all, not %q", c.opts.Origin)
	}
	if c.opts.Limit < 1 || c.opts.Limit > learningMaxLimit {
		return nil, fmt.Errorf("--limit must be from 1 to %d (the incident list does not return more in a page)", learningMaxLimit)
	}
	if since != "" {
		t, err := time.Parse("2006-01-02", since)
		if err != nil {
			if t, err = time.Parse(time.RFC3339, since); err != nil {
				return nil, fmt.Errorf("--since %q: want YYYY-MM-DD or RFC 3339", since)
			}
		}
		c.opts.Since = t
	}
	return c, nil
}

func runPostmortemList(out io.Writer, c *postmortemListCLI) error {
	rows, foot, err := postmortemLoops(c.cfg, c.opts)
	if err != nil {
		return err
	}
	fmt.Fprint(out, formatLoopList(rows, foot))
	return nil
}

func vaultPostmortemList(args []string) {
	c, err := parsePostmortemListArgs(args)
	if err == nil {
		err = runPostmortemList(os.Stdout, c)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
