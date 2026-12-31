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
	"helpdesk/testing/faultlib"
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
	// LicenseSaid is what the license itself says about the connection the clone was read through: the injector's own drill check,
	// run here, so that this report and the license cannot disagree. Empty when no connection was given.
	LicenseSaid string
	// LicenseOutcome is "licensed" or "refused" when the license was asked, "" when it was not (no connection given, or not readable).
	LicenseOutcome string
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
	fmt.Fprintf(w, "Clone fidelity for %s: a replay of its fault (impact: %s) on a clone of %s\n\n", f.CaptureID, blankOr(f.Impact, "not recorded"), blankOr(f.Source, "(no database recorded)"))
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
		label := "Drill of the source, clone"
		if i > 0 {
			label = "Earlier drill, clone"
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
			fmt.Fprintln(w, "  System id:       the drill recorded the same one for the source and this clone")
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
	if f.LicenseSaid != "" {
		fmt.Fprintf(w, "\n%s\n", f.LicenseSaid)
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
func runCapturesFidelityClone(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture fidelity-clone", flag.ExitOnError)
	cloneConn := registerCloneConnFlag(fs)
	cfg := loadConfig(fs, args)
	id, err := captureID(fs)
	if err != nil {
		return err
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(id), nil, &c); err != nil {
		return err
	}
	f, err := gatherCloneFidelity(cfg, c, *cloneConn)
	if err != nil {
		return err
	}
	renderCloneFidelity(out, f)
	return nil
}

// registerCloneConnFlag adds --clone-conn, which the clone check and the umbrella share.
func registerCloneConnFlag(fs *flag.FlagSet) *string {
	var cloneConn string
	fs.StringVar(&cloneConn, "clone-conn", os.Getenv("HELPDESK_CLONE_CONN"),
		"A connection string for the clone to compare with the source's facts (or HELPDESK_CLONE_CONN). It is used for read-only queries and never shown or stored")
	return &cloneConn
}

// gatherCloneFidelity reads everything the clone check reports on: the drills and exercises on record, the source's facts and the
// clone's, and the license's answer for the connection. It prints nothing.
func gatherCloneFidelity(cfg *HarnessConfig, c audit.CapturedFault, cloneConn string) (cloneFidelity, error) {
	var drills []audit.DrillRecord
	var exercises []audit.ExerciseRecord
	var notes []string
	if c.TargetKey != "" {
		q := neturl.Values{}
		q.Set("source", c.TargetKey)
		q.Set("current", "true")
		q.Set("limit", "100")
		if err := noteAPI(cfg, http.MethodGet, "/api/v1/drills?"+q.Encode(), nil, &drills); err != nil {
			return cloneFidelity{}, fmt.Errorf("could not read the drills of %s: %w", c.TargetKey, err)
		}
	}
	systems := map[string]bool{}
	for _, d := range drills {
		if d.SourceSystemID != "" {
			systems[d.SourceSystemID] = true
		}
	}
	// Exercises are kept by system id. The drills give the source's; the connection given for the clone answers with its own, which
	// finds the runs on a database that no drill names (a test database, exempt from the license).
	lookup := map[string]bool{}
	for sys := range systems {
		lookup[sys] = true
	}
	if strings.TrimSpace(cloneConn) != "" {
		idCtx, cancelID := context.WithTimeout(context.Background(), 30*time.Second)
		if id, err := readCloneSystemID(idCtx, cloneConn); err == nil && strings.TrimSpace(id) != "" {
			lookup[strings.TrimSpace(id)] = true
		}
		cancelID()
	}
	for sys := range lookup {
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
	if len(lookup) == 0 && c.TargetKey != "" {
		f.Notes = append(f.Notes, "no drill gives this database's system id, so the exercises on it cannot be looked up (exercises are kept by system id); give --clone-conn and the connection's own system id is used")
	}
	if strings.TrimSpace(c.TargetKey) == "" {
		f.Notes = append(f.Notes, "the capture has no target key: it predates the incident record or the record did not carry one")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	f.Facts, f.FactsNote = factsSection(ctx, cfg, c, cloneConn)
	f.LicenseSaid, f.LicenseOutcome = licenseSaid(ctx, cfg, cloneConn, systems)
	return f, nil
}

// licenseSaid asks the license's own drill check what it would say about the connection, and says so. Identity is the license's to
// decide: this report prints its answer and decides nothing itself.
func licenseSaid(ctx context.Context, cfg *HarnessConfig, cloneConn string, sourceSystems map[string]bool) (said, outcome string) {
	if strings.TrimSpace(cloneConn) == "" {
		return "", ""
	}
	live, err := readCloneSystemID(ctx, cloneConn)
	live = strings.TrimSpace(live)
	if err != nil || live == "" {
		return "License: not checked, the connection's system id could not be read.", ""
	}
	var drills []audit.DrillRecord
	q := neturl.Values{}
	q.Set("system_id", live)
	q.Set("current", "true")
	q.Set("limit", "500")
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/drills?"+q.Encode(), nil, &drills); err != nil {
		return fmt.Sprintf("License: not checked, the drill records could not be read (%v).", err), ""
	}
	var b strings.Builder
	if len(sourceSystems) > 0 && !sourceSystems[live] {
		b.WriteString("THE CONNECTION ANSWERS WITH A DIFFERENT SYSTEM ID THAN THE SOURCE'S DRILLS RECORDED: it is not a restore of the source, and the facts below compare two unrelated databases.\n")
	}
	if lic, why := faultlib.MatchLicense(drills, live, cloneConn, nil); lic != nil {
		outcome = "licensed"
		fmt.Fprintf(&b, "License: this connection WOULD BE LICENSED as a verified clone, under drill %s (clone %s, verified %s). This is the license's own check, the one faulttest makes before it injects.",
			lic.DrillID, blankOr(lic.CloneKey, "(unnamed)"), lic.VerifiedAt.UTC().Format("2006-01-02 15:04 UTC"))
	} else {
		outcome = "refused"
		fmt.Fprintf(&b, "License: this connection WOULD BE REFUSED: %s. (A database tagged lab in infrastructure.json is exempt from the license; this report does not read that file.)", why)
	}
	return b.String(), outcome
}

// factsSection reads the source's facts from the incident and the clone's through the connection given, and compares them. When it
// cannot, it says why and compares nothing: a missing side is never read as a match.
func factsSection(ctx context.Context, cfg *HarnessConfig, c audit.CapturedFault, cloneConn string) (*factsComparison, string) {
	n, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, c.EntryRunID)
	if err != nil {
		return nil, fmt.Sprintf("the incident %s could not be read, so the source's facts are not known (%v)", c.EntryRunID, err)
	}
	if n.IncidentRecord == nil || n.IncidentRecord.SourceFacts == nil {
		return nil, "the incident has no facts about its database: no bundle was taken with a connection to it. " +
			"Set HELPDESK_AUTO_INCIDENT_BUNDLE=true on the gateway so that one is taken when an incident is diagnosed (an incident from before this release has none)."
	}
	if strings.TrimSpace(cloneConn) == "" {
		return nil, "the clone was not read. Give --clone-conn (or HELPDESK_CLONE_CONN) to compare it with the source's facts."
	}
	clone, err := readCloneFacts(ctx, cloneConn)
	if err != nil {
		return nil, "the clone's facts could not be read: " + scrub(err, cloneConn)
	}
	cmp := compareFacts(n.IncidentRecord.SourceFacts, clone)
	return &cmp, ""
}
