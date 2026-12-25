package main

// `faulttest vault learning <database>`: is what aiHelpDesk learns from a
// server's restores being kept? Today it answers one loop, the recovery estimate:
// each restore's planned time, what it was planned from and what the restore took,
// and whether the plans are getting closer to the restores. It reads the
// recovery_decision events of the incidents the gateway already holds and
// estimates nothing itself. Formatting and the assessment are pure, so they can be
// checked without a gateway.

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	neturl "net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/availability"
	"helpdesk/testing/faultlib"
)

// learningMaxLimit is the most incidents the incident list returns in a page;
// asked for more, it quietly returns its default of 50.
const learningMaxLimit = 200

const (
	// learningMinSamples is how many restores with a plan and an outcome it takes
	// before the command says anything about a trend: half of them are the early
	// ones and half the late ones, three each. With fewer it says so.
	learningMinSamples = 6
	// A later half whose median error is under learningImprovedBelow of the earlier
	// half's is improving, and over learningWorseAbove is worse. In between is flat:
	// with this few restores a smaller change is noise.
	learningImprovedBelow = 0.75
	learningWorseAbove    = 1.33
)

// Verdicts of the recovery-estimate loop.
const (
	learningNotEnough = "not_enough_data"
	learningImproving = "improving"
	learningFlat      = "flat"
	learningWorse     = "worse"
)

// restoreSample is one restore that ended resolved, with the time its plan was made
// with and the time it took.
type restoreSample struct {
	IncidentID string
	// RunID is the incident's entry run (plr_...), what `vault incidents` takes.
	RunID  string
	At     time.Time
	Origin string
	// PlannedSeconds and PlannedBasis are what the budget check assumed and what
	// that was taken from (an empty basis is the declared rto).
	PlannedSeconds int64
	PlannedBasis   string
	// ActualSeconds is how long the remediation hop took.
	ActualSeconds int64
	// RestoreBytes is the size of the cluster in the backup, when it was recorded.
	RestoreBytes *uint64
}

// relativeError is how far the plan was from the restore, as a share of what the
// restore took (so 0 is exact and 1 is off by as much as the restore took).
func (s restoreSample) relativeError() float64 {
	return math.Abs(float64(s.PlannedSeconds-s.ActualSeconds)) / float64(s.ActualSeconds)
}

// restoreSampleFrom is the restore in an incident's recovery decisions, or false
// when there is none to learn from: no plan, a restore that was refused, or one
// that did not end resolved (a failed hop's duration is the time to give up, not to
// recover).
func restoreSampleFrom(inc *audit.Incident, ds []narrativeRecoveryDecision) (restoreSample, bool) {
	s, why := restoreSampleOrReason(inc, ds)
	return s, why == ""
}

// Why an incident gave no restore to learn from.
const (
	skipNoRestore  = "no restore with a plan and an outcome (not a restore, or one that was refused)"
	skipNotResolve = "the restore did not end resolved"
	skipNoDuration = "the plan or the outcome recorded no restore time"
)

// restoreSampleOrReason is restoreSampleFrom with the reason there is no sample,
// which is empty when there is one.
func restoreSampleOrReason(inc *audit.Incident, ds []narrativeRecoveryDecision) (restoreSample, string) {
	st, ok := rdStages(ds)
	if !ok {
		return restoreSample{}, skipNoRestore
	}
	planned, basis := st.plannedDuration()
	out := ds[st.outcomeIdx]
	actual := out.Decision.DurationSeconds
	switch {
	case out.Decision.Decision != "resolved":
		return restoreSample{}, skipNotResolve
	case planned == nil || actual == nil || *actual <= 0:
		return restoreSample{}, skipNoDuration
	}
	s := restoreSample{
		IncidentID:     inc.IncidentID,
		RunID:          inc.EntryRunID,
		At:             out.At,
		Origin:         inc.Origin,
		PlannedSeconds: *planned,
		PlannedBasis:   basis,
		ActualSeconds:  *actual,
	}
	if s.At.IsZero() {
		s.At = inc.DetectedAt
	}
	if st.exec != nil {
		s.RestoreBytes = st.exec.RestoreBytes
	}
	return s, ""
}

// learningRead is what reading one database's incidents gave: the restores to
// learn from, and an account of the incidents that gave none.
type learningRead struct {
	Samples []restoreSample // oldest first
	// Incidents is how many incidents of the database were looked at, Unread how
	// many of those could not be read, and Skipped why each of the others gave no
	// restore.
	Incidents, Unread int
	Skipped           map[string]int
}

// learningSamples reads the restores of one database out of a list of incidents.
// decisions fetches an incident's recovery decisions by its entry run. An incident
// that cannot be read is counted in Unread and left out; it does not stop the rest.
func learningSamples(incs []*audit.Incident, database string, decisions func(runID string) ([]narrativeRecoveryDecision, error)) learningRead {
	r := learningRead{Skipped: map[string]int{}}
	for _, inc := range incs {
		if inc == nil || inc.EntryRunID == "" || !strings.EqualFold(inc.TargetKey, database) {
			continue
		}
		r.Incidents++
		ds, err := decisions(inc.EntryRunID)
		if err != nil {
			r.Unread++
			continue
		}
		s, why := restoreSampleOrReason(inc, ds)
		if why != "" {
			r.Skipped[why]++
			continue
		}
		r.Samples = append(r.Samples, s)
	}
	sort.SliceStable(r.Samples, func(i, j int) bool { return r.Samples[i].At.Before(r.Samples[j].At) })
	return r
}

// formatLearningRead accounts for the incidents that were looked at and gave no
// restore, so that an empty loop says why. It is empty when every incident gave one.
func formatLearningRead(r learningRead, database string) string {
	var b strings.Builder
	if r.Incidents == 0 {
		fmt.Fprintf(&b, "  The gateway holds no incident of %q (matched by the incident's database key).\n", database)
		b.WriteString("  `faulttest vault learning` with no database lists the keys that have a restore on record.\n")
		return b.String()
	}
	if r.Unread > 0 {
		fmt.Fprintf(&b, "  %d incident(s) of this database could not be read and are left out.\n", r.Unread)
	}
	if len(r.Skipped) > 0 {
		fmt.Fprintf(&b, "  Of %d incident(s) of this database, %d gave no restore to learn from:\n", r.Incidents, r.Incidents-r.Unread-len(r.Samples))
		var why []string
		for k := range r.Skipped {
			why = append(why, k)
		}
		sort.Strings(why)
		for _, k := range why {
			fmt.Fprintf(&b, "    %3d  %s\n", r.Skipped[k], k)
		}
	}
	return b.String()
}

// estimateLoop is what the restores say about whether the plans are improving.
type estimateLoop struct {
	Samples []restoreSample // oldest first
	Verdict string
	// EarlyMedian and LateMedian are the median relative errors of the first and
	// last half of the samples. Zero unless the verdict is not learningNotEnough.
	EarlyMedian, LateMedian float64
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// assessEstimateLoop sets the plans of the earlier restores against those of the
// later ones. With fewer than learningMinSamples it makes no claim.
func assessEstimateLoop(samples []restoreSample) estimateLoop {
	l := estimateLoop{Samples: samples, Verdict: learningNotEnough}
	if len(samples) < learningMinSamples {
		return l
	}
	half := len(samples) / 2
	errs := func(ss []restoreSample) []float64 {
		out := make([]float64, 0, len(ss))
		for _, s := range ss {
			out = append(out, s.relativeError())
		}
		return out
	}
	l.EarlyMedian = median(errs(samples[:half]))
	l.LateMedian = median(errs(samples[len(samples)-half:]))
	switch {
	case l.EarlyMedian == 0 && l.LateMedian == 0:
		l.Verdict = learningFlat
	case l.EarlyMedian == 0:
		l.Verdict = learningWorse
	case l.LateMedian/l.EarlyMedian < learningImprovedBelow:
		l.Verdict = learningImproving
	case l.LateMedian/l.EarlyMedian > learningWorseAbove:
		l.Verdict = learningWorse
	default:
		l.Verdict = learningFlat
	}
	return l
}

// learningBasisLabel is the short name of what a plan was made from.
func learningBasisLabel(basis string) string {
	switch basis {
	case "history_p90", "history":
		return "p90 of past restores"
	case "history_longest":
		return "longest past restore"
	case "drill_p90":
		return "p90 of drills"
	case "drill_longest":
		return "longest drill"
	case "exercise_p90":
		return "p90 of test exercises"
	case "exercise_longest":
		return "longest test exercise"
	}
	return "declared rto"
}

func learningPercent(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

func formatEstimateLoop(database, origin string, l estimateLoop) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Recovery-estimate loop: %s\n", database)
	if len(l.Samples) == 0 {
		fmt.Fprintf(&b, "  No restore of this database with a plan and a resolved outcome among the %s incidents.\n", originWords(origin))
		return b.String()
	}
	fmt.Fprintf(&b, "  %d restore(s) with a plan and a resolved outcome (%s incidents)\n\n", len(l.Samples), originWords(origin))
	for i, s := range l.Samples {
		line := fmt.Sprintf("  %2d  %s  %-12s  planned %-9s %-24s took %-9s %s",
			i+1, s.At.UTC().Format("2006-01-02 15:04"), s.RunID, rdSpan(s.PlannedSeconds), "("+learningBasisLabel(s.PlannedBasis)+")",
			rdSpan(s.ActualSeconds), rdDelta(s.ActualSeconds, s.PlannedSeconds, rdSpan, "longer than planned", "shorter than planned"))
		if origin == "all" && s.Origin != "" {
			line += "  [" + s.Origin + "]"
		}
		b.WriteString(line + "\n")
	}

	// By what the plan rested on, in the order each was first used: the evidence
	// the plan had grows from the declared rto to drills to real restores.
	var order []string
	byBasis := map[string][]float64{}
	for _, s := range l.Samples {
		k := learningBasisLabel(s.PlannedBasis)
		if _, seen := byBasis[k]; !seen {
			order = append(order, k)
		}
		byBasis[k] = append(byBasis[k], s.relativeError())
	}
	b.WriteString("\n  Median error by what the plan rested on (as a share of the time the restore took):\n")
	for _, k := range order {
		fmt.Fprintf(&b, "    %-24s %s  (%d restore(s))\n", k, learningPercent(median(byBasis[k])), len(byBasis[k]))
	}

	b.WriteString("\n  ")
	switch l.Verdict {
	case learningNotEnough:
		fmt.Fprintf(&b, "Not enough restores to say whether the estimate is improving: it takes %d with a plan and an outcome, there are %d.\n",
			learningMinSamples, len(l.Samples))
	default:
		half := len(l.Samples) / 2
		fmt.Fprintf(&b, "%s: the median error of the first %d restores was %s, of the last %d %s.\n",
			strings.ToUpper(l.Verdict[:1])+l.Verdict[1:], half, learningPercent(l.EarlyMedian), half, learningPercent(l.LateMedian))
	}
	if origin != "real" {
		b.WriteString("  These include fault-injection restores. They never count toward the estimate itself.\n")
	}
	return b.String()
}

func originWords(origin string) string {
	if origin == "all" {
		return "real and fault-injection"
	}
	return origin
}

// learningDatabase is a database with at least one resolved restore on record.
type learningDatabase struct {
	Key      string // empty: the incident's database could not be resolved
	Restores int
	Latest   time.Time
}

// discoverRestoreDatabases reads which databases have a resolved restore among a
// listing of incidents fetched with include=runs, counting the restore runs
// themselves (the series the recovery estimate is made from). It does not know
// whether a plan was recorded for them: that takes each incident's decisions.
// Databases come sorted by key; the one with no resolved key, if any, comes last.
func discoverRestoreDatabases(l *audit.IncidentListing) []learningDatabase {
	byKey := map[string]*learningDatabase{}
	if l != nil {
		for _, inc := range l.Incidents {
			if inc.Incident == nil {
				continue
			}
			for _, run := range inc.Runs {
				if !slices.Contains(availability.RestoreSeries, run.SeriesID) || run.Outcome != audit.OutcomeResolved || run.CompletedAt.IsZero() {
					continue
				}
				d := byKey[inc.TargetKey]
				if d == nil {
					d = &learningDatabase{Key: inc.TargetKey}
					byKey[inc.TargetKey] = d
				}
				d.Restores++
				if run.CompletedAt.After(d.Latest) {
					d.Latest = run.CompletedAt
				}
			}
		}
	}
	out := make([]learningDatabase, 0, len(byKey))
	for _, d := range byKey {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Key == "") != (out[j].Key == "") {
			return out[j].Key == ""
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func formatLearningDatabases(dbs []learningDatabase, origin string, truncated bool, looked int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Databases with a resolved restore on record (%s incidents)\n", originWords(origin))
	if len(dbs) == 0 {
		b.WriteString("  None.\n")
	} else {
		fmt.Fprintf(&b, "\n  %-28s %8s  %s\n", "DATABASE", "RESTORES", "LATEST")
		for _, d := range dbs {
			key := d.Key
			if key == "" {
				key = "(database not resolved)"
			}
			fmt.Fprintf(&b, "  %-28s %8d  %s\n", key, d.Restores, d.Latest.UTC().Format("2006-01-02 15:04"))
		}
		b.WriteString("\n  A count is of restore runs that ended resolved. Whether each recorded the plan that\n")
		b.WriteString("  the loop compares is shown by `faulttest vault learning <database>`.\n")
		for _, d := range dbs {
			if d.Key == "" {
				b.WriteString("  An incident whose database could not be resolved is not attributed to any database,\n")
				b.WriteString("  so its restores cannot be counted in that database's loop.\n")
				break
			}
		}
	}
	if truncated {
		fmt.Fprintf(&b, "  Only the %d most recent incidents were looked through; older restores are not listed.\n", looked)
	}
	return b.String()
}

// fetchIncidentListing calls GET /api/v1/incidents with the given query and
// returns the listing the way auditd shapes it, including whether the page was
// full (so older incidents may have been left out).
func fetchIncidentListing(gatewayURL, apiKey string, q neturl.Values) (*audit.IncidentListing, error) {
	u := strings.TrimSuffix(gatewayURL, "/") + "/api/v1/incidents"
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("gateway returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var l audit.IncidentListing
	if err := json.NewDecoder(resp.Body).Decode(&l); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	return &l, nil
}

// learningQuery is the incident list's query: the origin when it is not "all", a
// database when one is given, and the page size.
func learningQuery(origin, database string, limit int, withRuns bool) neturl.Values {
	q := neturl.Values{"limit": {strconv.Itoa(limit)}}
	if origin != "all" {
		q.Set("origin", origin)
	}
	if database != "" {
		q.Set("target_key", database)
	}
	if withRuns {
		q.Set("include", "runs")
	}
	return q
}

// learningReport is the loops that belong to one database, as text: the recovery
// estimate and the recurrence of its failures.
func learningReport(gatewayURL, apiKey, database, origin string, limit int) (string, error) {
	return learningReportWith(gatewayURL, apiKey, database, origin, limit, learningOpts{})
}

// learningOpts is what a report may add: a model for the hypothesis section, which is off
// when Completer is nil.
type learningOpts struct {
	Completer faultlib.TextCompleter
	Model     string
}

// gatewayChangeSources reads change sets from the gateway. Version lists are read once per
// series however many classes use it.
func gatewayChangeSources(gatewayURL, apiKey string) changeSources {
	versions := map[string][]playbookRef{}
	return changeSources{
		Versions: func(seriesID string) ([]playbookRef, error) {
			if v, ok := versions[seriesID]; ok {
				return v, nil
			}
			v, err := fetchSeriesVersions(gatewayURL, apiKey, seriesID)
			if err == nil {
				versions[seriesID] = v
			}
			return v, err
		},
		Playbook: func(id string) (*diffPlaybook, error) { return fetchPlaybookByID(gatewayURL, apiKey, id) },
		NotesUsedBy: func(id string) ([]audit.SiteNote, error) {
			return fetchNotesUsedBy(gatewayURL, apiKey, id)
		},
		SeriesNotes: func(seriesID string) ([]audit.SiteNote, error) {
			var notes []audit.SiteNote
			err := getJSON(gatewayURL, apiKey, "/api/v1/fleet/site-notes?series_id="+neturl.QueryEscape(seriesID), &notes)
			return notes, err
		},
	}
}

func learningReportWith(gatewayURL, apiKey, database, origin string, limit int, opts learningOpts) (string, error) {
	// The database is asked for by the server, so an older restore of it is not
	// pushed out of the page by other databases' incidents.
	l, err := fetchIncidentListing(gatewayURL, apiKey, learningQuery(origin, database, limit, true))
	if err != nil {
		return "", err
	}
	incs := make([]*audit.Incident, 0, len(l.Incidents))
	for _, inc := range l.Incidents {
		incs = append(incs, inc.Incident)
	}
	// Only an incident that ran a restore series can have a restore plan, and the
	// listing already says which did. Reading every incident's narrative is one
	// gateway request each: with a database that holds hundreds of fault-injection
	// incidents and no restore, the command looked hung (139 incidents, minutes).
	// An incident skipped here is still counted, as one that gave no restore.
	ranRestore := map[string]bool{}
	for _, inc := range l.Incidents {
		if inc.Incident == nil {
			continue
		}
		for _, run := range inc.Runs {
			if slices.Contains(availability.RestoreSeries, run.SeriesID) {
				ranRestore[inc.EntryRunID] = true
				break
			}
		}
	}
	read := learningSamples(incs, database, func(runID string) ([]narrativeRecoveryDecision, error) {
		if !ranRestore[runID] {
			return nil, nil
		}
		n, err := fetchIncidentNarrative(gatewayURL, apiKey, runID)
		if err != nil {
			return nil, err
		}
		return n.RecoveryDecisions, nil
	})
	out := formatEstimateLoop(database, origin, assessEstimateLoop(read.Samples)) + formatLearningRead(read, database)
	if l.Truncated {
		out += fmt.Sprintf("  Only the %d most recent incidents of this database were looked through; older restores are not included.\n", limit)
	}
	groups, unattributed := recurrenceGroups(l)
	out += "\n" + formatRecurrence(database, origin, groups, unattributed)
	// Where a class's number moved, say what is recorded in that window, and, when asked,
	// what a model makes of it. A class that did not move has nothing to explain.
	src := gatewayChangeSources(gatewayURL, apiKey)
	for _, g := range groups {
		if g.Verdict != recurrenceFaster && g.Verdict != recurrenceSlower {
			continue
		}
		cs := recurrenceChanges(g, src)
		out += fmt.Sprintf("\n  %s: %s\n", g.Attribution, g.Verdict) + formatChangeSet(cs)
		var runIDs []string
		for _, o := range g.Occurrences {
			runIDs = append(runIDs, o.RunID)
		}
		out += hypothesize(context.Background(), opts.Completer, opts.Model, "recurrence of "+g.Attribution,
			formatRecurrence(database, origin, []recurrenceGroup{g}, 0), cs, runIDs)
	}
	out += learningPlaybookHint
	return out, nil
}

// learningPlaybookHint closes the per-database report: the playbook loop is read per
// series, so nothing above says it exists.
const learningPlaybookHint = "\n  For playbook versions: faulttest vault learning --series <series-id>\n" +
	"  (the series ids are in `faulttest vault playbook versions` and `faulttest vault playbook list`).\n"

// learningPlaybook is the playbook loop of one series, as text.
func learningPlaybook(gatewayURL, apiKey, seriesID string) (string, error) {
	return learningPlaybookWith(gatewayURL, apiKey, seriesID, learningOpts{})
}

func learningPlaybookWith(gatewayURL, apiKey, seriesID string, opts learningOpts) (string, error) {
	vs, err := fetchVersionStats(gatewayURL, apiKey, seriesID)
	if err != nil {
		return "", err
	}
	l := assessPlaybookLoop(seriesID, vs)
	out := formatPlaybookLoop(l)
	// A verdict that moved gets the recorded changes beside it, and a model's reading of
	// them when asked. Flat, or too little data, has nothing to explain.
	switch l.Verdict {
	case learningImproving, learningWorse, playbookMixed:
		cs := playbookChanges(l, gatewayChangeSources(gatewayURL, apiKey))
		out += formatChangeSet(cs)
		out += hypothesize(context.Background(), opts.Completer, opts.Model, "playbook loop of "+seriesID, formatPlaybookLoop(l), cs, nil)
	}
	return out, nil
}

// learningDiscover lists the databases that have a resolved restore on record.
func learningDiscover(gatewayURL, apiKey, origin string, limit int) (string, error) {
	l, err := fetchIncidentListing(gatewayURL, apiKey, learningQuery(origin, "", limit, true))
	if err != nil {
		return "", err
	}
	return formatLearningDatabases(discoverRestoreDatabases(l), origin, l.Truncated, limit), nil
}

// learningCLI is what `vault learning`'s arguments say.
type learningCLI struct {
	cfg         *HarnessConfig
	origin      string
	limit       int
	series      string
	database    string
	hypothesize bool
}

const learningUsage = `Usage: faulttest vault learning [<database> | --series <series-id>] [--origin real|faulttest|all] [--limit N] [--hypothesize]
  <database>  a db_servers key: its recovery-estimate and recurrence loops
  --series    a playbook series: its playbook loop
  neither     the databases that have a restore on record`

// parseLearningArgs reads the arguments of `vault learning`. It returns an error for a bad one
// instead of exiting, so a test can run it: this is the code that registers flags beside the
// shared ones loadConfig defines (--judge-model among them), and a flag registered twice is a
// panic at start-up that no test of the report functions beneath it would see.
func parseLearningArgs(args []string) (*learningCLI, error) {
	fs := flag.NewFlagSet("vault learning", flag.ExitOnError)
	c := &learningCLI{}
	fs.StringVar(&c.origin, "origin", "real", "Which incidents to read: real, faulttest or all")
	fs.IntVar(&c.limit, "limit", learningMaxLimit, "How many of the most recent incidents to look through (1 to 200)")
	fs.StringVar(&c.series, "series", "", "A playbook series id (pbs_...): whether it is better in its latest version than in an earlier one")
	fs.BoolVar(&c.hypothesize, "hypothesize", false, "Beside a number that moved, add a model's labelled hypothesis about it (the recorded changes are always shown). The model is chosen with the shared --judge-model, --judge-vendor and --judge-api-key")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault learning")
	}
	if len(fs.Args()) > 1 || (c.series != "" && len(fs.Args()) > 0) {
		return nil, fmt.Errorf("%s", learningUsage)
	}
	if len(fs.Args()) == 1 {
		c.database = fs.Args()[0]
	}
	switch c.origin {
	case "real", "faulttest", "all":
	default:
		return nil, fmt.Errorf("--origin must be real, faulttest or all, not %q", c.origin)
	}
	if c.limit < 1 || c.limit > learningMaxLimit {
		return nil, fmt.Errorf("--limit must be from 1 to %d (the incident list does not return more in a page)", learningMaxLimit)
	}
	return c, nil
}

// hypothesisOpts starts the model for --hypothesize from the shared --judge-* flags, which fall
// back to HELPDESK_MODEL_VENDOR, HELPDESK_MODEL_NAME and HELPDESK_API_KEY.
func hypothesisOpts(cfg *HarnessConfig) (learningOpts, error) {
	if blankOr(cfg.JudgeVendor, os.Getenv("HELPDESK_MODEL_VENDOR")) == "" {
		return learningOpts{}, fmt.Errorf("--hypothesize needs a model and none is set: give --judge-vendor (anthropic or google), --judge-model and --judge-api-key, or set HELPDESK_MODEL_VENDOR, HELPDESK_MODEL_NAME and HELPDESK_API_KEY")
	}
	completer, err := newJudgeCompleter(context.Background(), cfg)
	if err != nil {
		return learningOpts{}, fmt.Errorf("could not start the model for --hypothesize: %w\n  Set HELPDESK_MODEL_VENDOR / HELPDESK_MODEL_NAME / HELPDESK_API_KEY or use --judge-* flags", err)
	}
	return learningOpts{Completer: completer, Model: blankOr(cfg.JudgeModel, os.Getenv("HELPDESK_MODEL_NAME"))}, nil
}

func vaultLearning(args []string) {
	c, err := parseLearningArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	var opts learningOpts
	if c.hypothesize {
		if opts, err = hypothesisOpts(c.cfg); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	}
	var out string
	switch {
	case c.series != "":
		out, err = learningPlaybookWith(c.cfg.GatewayURL, c.cfg.GatewayAPIKey, c.series, opts)
	case c.database != "":
		out, err = learningReportWith(c.cfg.GatewayURL, c.cfg.GatewayAPIKey, c.database, c.origin, c.limit, opts)
	default:
		out, err = learningDiscover(c.cfg.GatewayURL, c.cfg.GatewayAPIKey, c.origin, c.limit)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	fmt.Print(out)
}
