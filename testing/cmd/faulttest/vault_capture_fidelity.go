package main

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
	"time"

	"helpdesk/internal/audit"
)

// ── vault capture fidelity: how close is the clone a replay would run on? ──
//
// This is the clone half of the replay report, and it only READS what was recorded: the restore drills of the capture's database
// and the exercises that ran on it since. It says what is on record about the clone and, as plainly, what is not. It does not say
// the clone is "close enough": a verdict on closeness needs a replay to compare, and the report that does that comes later.

// cloneDrill is one verified drill of the capture's database, with what ran on its clone since.
type cloneDrill struct {
	Drill          audit.DrillRecord
	When           time.Time
	Age            time.Duration
	SystemMatched  bool
	DestructiveRun []audit.ExerciseRecord // runs of a fault that changes what it runs on, on this clone, after the drill
}

// cloneFidelity is what is on record about the clones a replay of a capture could use.
type cloneFidelity struct {
	CaptureID string
	Source    string // the capture's database
	Impact    string
	Drills    []cloneDrill // counted drills, newest first
	Uncounted int          // drills on record that did not verify
	Exempt    []audit.ExerciseRecord
	Notes     []string

	// Facts is the source's database facts set beside the clone's, when both were read. FactsNote says why not.
	Facts     *factsComparison
	FactsNote string
	// ConnTie says whether the connection the clone was read through is a restore of the source: the system id it answers with, set
	// against the one the drills recorded for the source ("matches", "differs", or "" when there was nothing to compare).
	ConnTie string
}

// destructiveImpact says whether a fault of that impact changes what it runs against, so that a clone it ran on is no longer as the
// drill left it.
func destructiveImpact(impact string) bool { return impact != "" && impact != "runtime" }

func exerciseWhen(e audit.ExerciseRecord) time.Time {
	if !e.FinishedAt.IsZero() {
		return e.FinishedAt
	}
	return e.RecordedAt
}

// cloneFidelityOf puts the drills and the exercises on record beside the capture. drills are those of the capture's source; the
// exercises are those on its system, whichever way they were licensed.
func cloneFidelityOf(c audit.CapturedFault, drills []audit.DrillRecord, exercises []audit.ExerciseRecord, now time.Time) cloneFidelity {
	f := cloneFidelity{CaptureID: c.CaptureID, Source: c.TargetKey, Impact: c.FaultImpact}
	for _, d := range drills {
		if !d.Counted() {
			f.Uncounted++
			continue
		}
		cd := cloneDrill{Drill: d, When: drillWhenOf(d), SystemMatched: d.SourceSystemID != "" && d.SourceSystemID == d.CloneSystemID}
		if !cd.When.IsZero() {
			cd.Age = now.Sub(cd.When)
		}
		for _, e := range exercises {
			if e.License == audit.ExerciseLicenseDrill && e.LicenseDrillID == d.DrillID && destructiveImpact(e.FaultImpact) && exerciseWhen(e).After(cd.When) {
				cd.DestructiveRun = append(cd.DestructiveRun, e)
			}
		}
		sort.Slice(cd.DestructiveRun, func(i, j int) bool {
			return exerciseWhen(cd.DestructiveRun[i]).Before(exerciseWhen(cd.DestructiveRun[j]))
		})
		f.Drills = append(f.Drills, cd)
	}
	sort.SliceStable(f.Drills, func(i, j int) bool { return f.Drills[i].When.After(f.Drills[j].When) })
	for _, e := range exercises {
		if e.License == audit.ExerciseLicenseExempt {
			f.Exempt = append(f.Exempt, e)
		}
	}
	return f
}

// renderCloneFidelity says what is on record, then what is not.
func renderCloneFidelity(w io.Writer, f cloneFidelity) {
	fmt.Fprintf(w, "Clone fidelity for %s: a replay of the %s fault on a clone of %s\n\n", f.CaptureID, blankOr(f.Impact, "unknown-impact"), blankOr(f.Source, "(no database recorded)"))
	switch {
	case f.Impact == "runtime":
		fmt.Fprintln(w, "This fault only changes what is running, so it needs no clone. The drill and clone facts below apply to a fault that changes data, configuration or the host.")
	case f.Source == "":
		fmt.Fprintln(w, "The capture records no database, so no drill can be looked up for it.")
	case len(f.Drills) == 0 && len(f.Exempt) == 0:
		fmt.Fprintf(w, "NO COUNTED DRILL for %s: the license refuses to run a fault that changes data on it, and there is no clone on record to run it on.\n", f.Source)
		if f.Uncounted > 0 {
			fmt.Fprintf(w, "(%d drill(s) are on record but did not verify.)\n", f.Uncounted)
		}
	}
	for i, d := range f.Drills {
		rec := d.Drill
		label := "Verified clone"
		if i > 0 {
			label = "Earlier clone"
		}
		fmt.Fprintf(w, "\n%s %s (drill %s, %s)\n", label, blankOr(rec.CloneKey, "(unnamed)"), rec.DrillID, drillWord(rec.Status))
		if rec.CloneEndpoint != "" {
			fmt.Fprintf(w, "  Endpoint:        %s\n", rec.CloneEndpoint)
		}
		if d.When.IsZero() {
			fmt.Fprintln(w, "  Verified:        time not recorded")
		} else {
			fmt.Fprintf(w, "  Verified:        %s, %s ago\n", d.When.UTC().Format("2006-01-02 15:04 UTC"), drillAgo(d.Age))
		}
		if d.SystemMatched {
			fmt.Fprintln(w, "  System id:       matches the source's (it is a restore of it)")
		} else {
			fmt.Fprintln(w, "  System id:       NOT shown to match the source's")
		}
		if rec.RestoreBytes > 0 {
			fmt.Fprintf(w, "  Restored size:   %s\n", drillSizeText(rec.RestoreBytes))
		}
		if rec.DurationSeconds > 0 {
			fmt.Fprintf(w, "  Restore took:    %s (%s)\n", drillDuration(rec.DurationSeconds), blankOr(rec.DurationSource, "source not recorded"))
		}
		if rec.BackupLabel != "" {
			fmt.Fprintf(w, "  From backup:     %s\n", rec.BackupLabel)
		}
		switch n := len(d.DestructiveRun); {
		case n == 0:
			fmt.Fprintln(w, "  Since then:      nothing that changes data has run on it under this drill")
		default:
			last := d.DestructiveRun[n-1]
			fmt.Fprintf(w, "  Since then:      %d run(s) that change what they run on, the last %s (%s): the clone is as they left it, not as the drill verified it\n",
				n, exerciseWhen(last).UTC().Format("2006-01-02 15:04 UTC"), last.FaultID)
		}
	}
	if len(f.Exempt) > 0 {
		fmt.Fprintf(w, "\n%d exercise(s) on this database ran under an exemption, not a drill (the target is tagged as one of aiHelpDesk's own test databases): that is a fixture, not a customer's clone.\n", len(f.Exempt))
	}
	if f.Uncounted > 0 && len(f.Drills) > 0 {
		fmt.Fprintf(w, "\n%d other drill(s) on record did not verify and are not counted.\n", f.Uncounted)
	}
	switch f.ConnTie {
	case "matches":
		fmt.Fprintln(w, "\nThe connection the clone was read through answers with the source's system id: it is a restore of the source.")
	case "differs":
		fmt.Fprintln(w, "\nTHE CONNECTION THE CLONE WAS READ THROUGH ANSWERS WITH A DIFFERENT SYSTEM ID THAN THE SOURCE'S: it is not a restore of the source, and what follows compares two unrelated databases.")
	}
	if f.Facts != nil {
		renderFactsComparison(w, *f.Facts)
	} else if f.FactsNote != "" {
		fmt.Fprintf(w, "\nDatabase facts: %s\n", f.FactsNote)
	}
	fmt.Fprintln(w, "\nNot on record, so not claimed:")
	for _, line := range []string{
		"the source's size now (the facts are as of the incident; a drill records what was restored, not what the source has grown to since)",
		"the host the database runs on: its CPU, memory and disk, and any container or pod limits (a restore's duration depends on them)",
		"the source's load, and its settings beyond the ones compared",
		"how closely the data on the clone matches the source today",
	} {
		fmt.Fprintf(w, "  - %s\n", line)
	}
	for _, n := range f.Notes {
		fmt.Fprintf(w, "Note: %s\n", n)
	}
}

// runCapturesFidelity is `vault capture fidelity <cf_id>`.
func runCapturesFidelity(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture fidelity", flag.ExitOnError)
	var cloneConn string
	fs.StringVar(&cloneConn, "clone-conn", os.Getenv("HELPDESK_CLONE_CONN"),
		"A connection string for the clone to compare with the source's facts (or HELPDESK_CLONE_CONN). It is used for read-only queries and never shown or stored")
	cfg := loadConfig(fs, args)
	id, err := captureID(fs)
	if err != nil {
		return err
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(id), nil, &c); err != nil {
		return err
	}
	var drills []audit.DrillRecord
	var exercises []audit.ExerciseRecord
	var notes []string
	if c.TargetKey != "" {
		q := neturl.Values{}
		q.Set("source", c.TargetKey)
		q.Set("current", "true")
		q.Set("limit", "100")
		if err := noteAPI(cfg, http.MethodGet, "/api/v1/drills?"+q.Encode(), nil, &drills); err != nil {
			return fmt.Errorf("could not read the drills of %s: %w", c.TargetKey, err)
		}
	}
	systems := map[string]bool{}
	for _, d := range drills {
		if d.SourceSystemID != "" {
			systems[d.SourceSystemID] = true
		}
	}
	for sys := range systems {
		var got []audit.ExerciseRecord
		q := neturl.Values{}
		q.Set("system_id", sys)
		q.Set("limit", "500")
		if err := noteAPI(cfg, http.MethodGet, "/api/v1/exercises?"+q.Encode(), nil, &got); err != nil {
			notes = append(notes, fmt.Sprintf("the exercises on system %s could not be read (%v): what ran on the clone since its drill is not shown", sys, err))
			continue
		}
		exercises = append(exercises, got...)
	}
	f := cloneFidelityOf(c, drills, exercises, time.Now().UTC())
	f.Notes = append(f.Notes, notes...)
	if len(systems) == 0 && c.TargetKey != "" {
		f.Notes = append(f.Notes, "no drill gives this database's system id, so the exercises on it cannot be looked up (exercises are kept by system id)")
	}
	if strings.TrimSpace(c.TargetKey) == "" {
		f.Notes = append(f.Notes, "the capture has no target key: it predates the incident record or the record did not carry one")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f.Facts, f.FactsNote, f.ConnTie = factsSection(ctx, cfg, c, cloneConn, systems)
	renderCloneFidelity(out, f)
	return nil
}

// factsSection reads the source's facts from the incident and the clone's through the connection given, and compares them. When it
// cannot, it says why and compares nothing: a missing side is never read as a match.
func factsSection(ctx context.Context, cfg *HarnessConfig, c audit.CapturedFault, cloneConn string, systems map[string]bool) (*factsComparison, string, string) {
	n, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, c.EntryRunID)
	if err != nil {
		return nil, fmt.Sprintf("the incident %s could not be read, so the source's facts are not known (%v)", c.EntryRunID, err), ""
	}
	if n.IncidentRecord == nil || n.IncidentRecord.SourceFacts == nil {
		return nil, "the incident has no facts about its database: no bundle was taken with a connection to it. " +
			"Set HELPDESK_AUTO_INCIDENT_BUNDLE=true on the gateway so that one is taken when an incident is diagnosed (an incident from before this release has none).", ""
	}
	if strings.TrimSpace(cloneConn) == "" {
		return nil, "the clone was not read. Give --clone-conn (or HELPDESK_CLONE_CONN) to compare it with the source's facts.", ""
	}
	tie := ""
	if id, err := readCloneSystemID(ctx, cloneConn); err != nil {
		return nil, "the clone could not be read: " + scrub(err, cloneConn), ""
	} else if len(systems) > 0 {
		tie = "differs"
		if systems[strings.TrimSpace(id)] {
			tie = "matches"
		}
	}
	clone, err := readCloneFacts(ctx, cloneConn)
	if err != nil {
		return nil, "the clone's facts could not be read: " + scrub(err, cloneConn), tie
	}
	cmp := compareFacts(n.IncidentRecord.SourceFacts, clone)
	return &cmp, "", tie
}
