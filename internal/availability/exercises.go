package availability

// Test exercises in the recovery-time estimate (v0.37).
//
// An exercise (internal/audit/exercise_store.go) is what a faulttest run on a verified clone left behind, and its timed hops are
// the remediation runs of that run. A restore hop is measured the way a real restore is (its own start to its own finish), so it
// can stand beside the real restores and the restore drills as a third, weaker, set of samples. The rules that keep it honest:
//
//   - OFF by default (HELPDESK_ESTIMATE_USE_EXERCISES=1 turns it on): a harness's hop is a lower bound, not the restore at its
//     busiest, so it is opt-in;
//   - never pooled with real restores or with drills. Three sets, three counts. Real restores win at MinEstimateSamples, drills
//     fill in below that, and exercises only where neither plans;
//   - only an exercise licensed by a DRILL. An exempt exercise (the lab tag, --auto-db) names no drill and cannot be checked
//     against one: it stays on record and is never counted;
//   - only while its licensing drill is still current and counted for this server, of any age: a drill vouches that the target is
//     a clone and does not expire (the license has no age limit either), so only the hop is held to the window. A re-verification
//     that fails supersedes the drill, and the exercises it licensed stop counting with it;
//   - only restore hops (by series, availability.RestoreSeries) that ended resolved, in the window, within the size tolerance of
//     the restore being planned (the size is the licensing drill's);
//   - never the RTO check of the exposure assessment: a drill may say the rto is not met, a harness's lower bound may not say it is.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/infra"
)

const (
	// UseExercisesEnv turns the exercises on in the estimate. Off by default.
	UseExercisesEnv = "HELPDESK_ESTIMATE_USE_EXERCISES"
	// UseDrillsEnv turns the restore drills in the estimate off ("0", "false", "off", "no"). On by default.
	UseDrillsEnv = "HELPDESK_ESTIMATE_USE_DRILLS"

	// PlanningFromExercises: the restore is planned from test exercises, because there were too few real restores and too few
	// drills to plan from.
	PlanningFromExercises = "exercises"

	// exerciseListLimit is how many exercises one read of a drill's exercises asks for; maxExerciseDrills is how many of a
	// server's drills are asked about (the newest).
	exerciseListLimit = 200
	maxExerciseDrills = 50

	notCountedExempt      = "exempt"
	notCountedLicenseGone = "license_gone"
	notCountedHopOutcome  = "hop_outcome"
)

// ExercisesEnabled says whether exercises are used in the estimate: only when HELPDESK_ESTIMATE_USE_EXERCISES is "1" or "true".
func ExercisesEnabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(UseExercisesEnv)))
	return v == "1" || v == "true"
}

// DrillsEnabled says whether restore drills are used in the estimate: on, unless HELPDESK_ESTIMATE_USE_DRILLS says no.
func DrillsEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(UseDrillsEnv))) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// ExerciseEstimate summarises the test exercises of this server that count. It sits beside the real restores and the drills and is
// never mixed with either.
type ExerciseEstimate struct {
	Status string `json:"status"` // estimated | insufficient_history | no_history | unavailable
	// Recorded is how many restore hops of this server's drill-licensed exercises there are in the window, whatever came of them.
	// Samples is how many of them count.
	Recorded int `json:"recorded"`
	Samples  int `json:"samples"`
	// NotCounted says, per reason, how many were left out.
	NotCounted map[string]int `json:"not_counted,omitempty"`

	P50Seconds      *int64 `json:"p50_seconds,omitempty"`
	P90Seconds      *int64 `json:"p90_seconds,omitempty"`
	MinSeconds      *int64 `json:"min_seconds,omitempty"`
	MaxSeconds      *int64 `json:"max_seconds,omitempty"`
	PlanningSeconds *int64 `json:"planning_seconds,omitempty"`
	PlanningBasis   string `json:"planning_basis,omitempty"` // p90 | longest

	// MatchedBy is how an exercise was tied to this server: "system_identifier" when the server's was known, "name" when only the
	// key of the drills was.
	MatchedBy string `json:"matched_by"`
	// LastMeasuredAt is when the newest exercise that counts finished.
	LastMeasuredAt *time.Time `json:"last_measured_at,omitempty"`
	// ExerciseIDs are the exercises that count, so a plan made from them can be traced to the records it rests on.
	ExerciseIDs []string `json:"exercise_ids,omitempty"`
	// Truncated says the exercises were read up to a limit (a drill's list came back full, or there are more drills than are
	// asked about), so older ones may be missing.
	Truncated bool `json:"truncated,omitempty"`

	// Against the declared rto. Reported; it does not change the RTO check of the exposure assessment (see the package comment).
	RTOSeconds  *int64 `json:"rto_seconds,omitempty"`
	OverRTO     *int   `json:"over_rto,omitempty"`
	VsRTO       string `json:"vs_rto,omitempty"`
	VsRTODetail string `json:"vs_rto_detail,omitempty"`

	SizeTolerancePercent int    `json:"size_tolerance_percent"`
	Basis                string `json:"basis"`
}

// UnavailableExercises is what is reported when the exercises could not be read: not "no exercises".
func UnavailableExercises(err error) *ExerciseEstimate {
	return &ExerciseEstimate{
		Status: EstimateUnavailable, SizeTolerancePercent: int(DrillSizeTolerance * 100),
		Basis: "the recorded test exercises could not be read (" + err.Error() + "), so none is counted",
	}
}

func exerciseWhen(x audit.ExerciseRecord) time.Time {
	if !x.FinishedAt.IsZero() {
		return x.FinishedAt
	}
	return x.RecordedAt
}

// AddExercises sets the test exercises of a server beside the estimate from its real restores and its drills. drills are the
// server's (as Client.Drills lists them): they are what licenses an exercise, so an exercise counts only while its drill does.
// It fills e.Exercises and, only when neither the real restores nor the drills plan the restore, the planning duration (with
// PlanningSource "exercises"). Nothing the real restores or the drills established is changed.
func AddExercises(e *RecoveryEstimate, drills []audit.DrillRecord, exercises []audit.ExerciseRecord, in DrillInputs, now time.Time, rto *time.Duration) {
	x := &ExerciseEstimate{SizeTolerancePercent: int(DrillSizeTolerance * 100), NotCounted: map[string]int{}}
	e.Exercises = x
	from := now.Add(-DrillWindow)

	drills = audit.Current(drills)
	byID := map[string]audit.DrillRecord{}
	for _, d := range drills {
		byID[d.DrillID] = d
	}

	// Which system is "this one", as for the drills: the caller's when it could read it, else the newest verified drill's.
	if in.SystemID == "" && in.ReadSystemID != nil && len(exercises) > 0 {
		in.SystemID = in.ReadSystemID()
	}
	target := in.SystemID
	x.MatchedBy = "name"
	if target != "" {
		x.MatchedBy = "system_identifier"
	} else {
		var newest time.Time
		for _, d := range drills {
			if d.Counted() && d.SourceSystemID != "" && !drillWhen(d).Before(newest) {
				newest, target = drillWhen(d), d.SourceSystemID
			}
		}
	}

	size := in.RestoreBytes
	sizedBy := ""
	if size <= 0 && in.SizeFromNewestDrill {
		if b := newestDrillSize(drills, target, from); b > 0 {
			size = b
			sizedBy = "; sized against the newest drill, as there is no restore in view"
		}
	}

	var took []time.Duration
	var last time.Time
	counted := map[string]bool{}
	for _, ex := range exercises {
		switch {
		case ex.License != audit.ExerciseLicenseDrill:
			// Nothing to check an exemption against, so it is never counted, and it is not a restore the server can be held to.
			x.NotCounted[notCountedExempt]++
			continue
		case exerciseWhen(ex).Before(from):
			x.NotCounted[notCountedOld]++
			continue
		}
		d, ok := byID[ex.LicenseDrillID]
		if !ok || !d.Counted() {
			x.NotCounted[notCountedLicenseGone]++
			continue
		}
		if target != "" && d.SourceSystemID != target {
			x.NotCounted[notCountedOtherSystem]++
			continue
		}
		for _, h := range ex.Hops {
			if !slices.Contains(RestoreSeries, h.SeriesID) {
				continue // a hop that is not a restore says nothing about one
			}
			x.Recorded++
			switch {
			case h.Outcome != audit.OutcomeResolved:
				x.NotCounted[notCountedHopOutcome]++
			case h.DurationSeconds <= 0:
				x.NotCounted[notCountedNoDuration]++
			case size <= 0 || d.RestoreBytes <= 0:
				x.NotCounted[notCountedSizeUnknown]++
			case sizeDiffers(d.RestoreBytes, size):
				x.NotCounted[notCountedSize]++
			default:
				took = append(took, time.Duration(h.DurationSeconds)*time.Second)
				if !counted[ex.ExerciseID] {
					counted[ex.ExerciseID] = true
					x.ExerciseIDs = append(x.ExerciseIDs, ex.ExerciseID)
				}
				if exerciseWhen(ex).After(last) {
					last = exerciseWhen(ex)
				}
			}
		}
	}
	x.Samples = len(took)
	left := exerciseNotCountedText(x.NotCounted)
	span := infra.FormatSpan(DrillWindow)
	matched := ""
	if x.MatchedBy == "name" {
		matched = "; matched by name, the server's system identifier was not checked"
	}
	matched += sizedBy
	const measured = "restore hops measured by a test harness on a verified clone of this server"
	if rto != nil {
		r := int64(rto.Round(time.Second) / time.Second)
		x.RTOSeconds = &r
	}

	switch {
	case x.Samples == 0 && x.Recorded == 0 && left == "":
		x.Status = EstimateNone
		x.Basis = fmt.Sprintf("no test exercise of this server on a verified clone recorded in the last %s", span)
	case x.Samples == 0:
		x.Status = EstimateNone
		x.Basis = fmt.Sprintf("no test exercise of this server that counts in the last %s%s%s", span, left, matched)
	case x.Samples < MinEstimateSamples:
		x.Status = EstimateTooFew
		x.Basis = fmt.Sprintf("only %d %s count (last %s): %d are needed for an estimate%s%s", x.Samples, measured, span, MinEstimateSamples, left, matched)
	default:
		sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
		secs := func(d time.Duration) *int64 { v := int64(d.Round(time.Second) / time.Second); return &v }
		x.Status = EstimateEstimated
		x.P50Seconds = secs(percentile(took, 0.50))
		x.MinSeconds, x.MaxSeconds = secs(took[0]), secs(took[len(took)-1])
		longest := took[len(took)-1]
		l := last
		x.LastMeasuredAt = &l
		if x.Samples >= MinP90Samples {
			p90 := percentile(took, 0.90)
			x.P90Seconds, x.PlanningSeconds, x.PlanningBasis = secs(p90), secs(p90), PlanningP90
			x.Basis = fmt.Sprintf("%d %s count (last %s, pgBackRest, comparable size): p50 %s, p90 %s, longest %s%s%s",
				x.Samples, measured, span, infra.FormatSpan(percentile(took, 0.50)), infra.FormatSpan(p90), infra.FormatSpan(longest), left, matched)
		} else {
			x.PlanningSeconds, x.PlanningBasis = secs(longest), PlanningLongest
			x.Basis = fmt.Sprintf("%d %s count (last %s, pgBackRest, comparable size): median %s, longest %s (too few for a p90, which needs %d)%s%s",
				x.Samples, measured, span, infra.FormatSpan(percentile(took, 0.50)), infra.FormatSpan(longest), MinP90Samples, left, matched)
		}
		if rto != nil {
			over := 0
			for _, t := range took {
				if t > *rto {
					over++
				}
			}
			x.OverRTO = &over
			if over == 0 {
				x.VsRTO = "within"
				x.VsRTODetail = fmt.Sprintf("none of the %d exercises took longer than the rto of %s (the longest took %s)", x.Samples, infra.FormatSpan(*rto), infra.FormatSpan(longest))
			} else {
				x.VsRTO = "exceeds"
				x.VsRTODetail = fmt.Sprintf("%d of the %d exercises took longer than the rto of %s (the longest took %s)", over, x.Samples, infra.FormatSpan(*rto), infra.FormatSpan(longest))
			}
		}
	}
	if len(x.NotCounted) == 0 {
		x.NotCounted = nil
	}

	// Exercises plan the restore only where the real restores and the drills do not, and what that rests on is never presented
	// as this server's history.
	if e.PlanningSeconds == nil && x.Status == EstimateEstimated {
		e.PlanningSeconds, e.PlanningBasis, e.PlanningSource = x.PlanningSeconds, x.PlanningBasis, PlanningFromExercises
	}
}

// exerciseNotCountedText names what was left out and why, in a stable order.
func exerciseNotCountedText(m map[string]int) string {
	order := []struct{ key, text string }{
		{notCountedExempt, "run on a database exempted from the clone license, which no drill vouches for"},
		{notCountedLicenseGone, "licensed by a drill that is superseded, refused or too old"},
		{notCountedOtherSystem, "of an earlier system (the server was rebuilt)"},
		{notCountedHopOutcome, "of a restore that did not end resolved"},
		{notCountedSize, "outside the size that counts as comparable"},
		{notCountedSizeUnknown, "of a size that could not be compared"},
		{notCountedNoDuration, "with no duration recorded"},
		{notCountedOld, "older than the window"},
	}
	var parts []string
	for _, o := range order {
		if n := m[o.key]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, o.text))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "; not counted: " + strings.Join(parts, ", ")
}

// Exercises reads the drill-licensed exercises of one drill from auditd.
func (c *Client) Exercises(ctx context.Context, drillID string, since time.Time) ([]audit.ExerciseRecord, error) {
	if c == nil || c.URL == "" {
		return nil, ErrNoAudit
	}
	q := url.Values{}
	q.Set("drill", drillID)
	q.Set("license", audit.ExerciseLicenseDrill)
	q.Set("since", since.UTC().Format(time.RFC3339))
	q.Set("limit", fmt.Sprint(exerciseListLimit))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.URL, "/")+"/v1/exercises?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("auditd returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out []audit.ExerciseRecord
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

// exercisesOf reads the exercises licensed by a server's current, counted drills: the newest maxExerciseDrills of them. An
// exercise is asked for by the drill that licenses it, so no other server's are read and no list is cut off at a fleet-wide limit.
// It says when what it read may be incomplete: a drill's list that came back at its limit, or more drills than it asks about.
func (c *Client) exercisesOf(ctx context.Context, drills []audit.DrillRecord, since time.Time) (out []audit.ExerciseRecord, truncated bool, err error) {
	asked := 0
	for _, d := range audit.Current(drills) {
		if !d.Counted() {
			continue
		}
		if asked == maxExerciseDrills {
			truncated = true
			break
		}
		asked++
		xs, err := c.Exercises(ctx, d.DrillID, since)
		if err != nil {
			return nil, false, err
		}
		if len(xs) >= exerciseListLimit {
			truncated = true
		}
		out = append(out, xs...)
	}
	return out, truncated, nil
}

// markTruncated says the exercises were read up to a limit, so older ones may be missing: the same honesty the estimate from real
// restores has about a listing that was cut off.
func (x *ExerciseEstimate) markTruncated() {
	x.Truncated = true
	x.Basis += "; the exercises were read up to a limit and older ones may be missing"
}

// newestDrillSize is the restore size of the newest counted pgBackRest drill of the system in the window: what a caller with no
// restore in view compares drills and exercises with. 0 when there is none.
func newestDrillSize(drills []audit.DrillRecord, target string, from time.Time) int64 {
	var newest time.Time
	var size int64
	for _, r := range drills {
		if r.Counted() && r.Method == audit.DrillMethodPgBackRest && r.RestoreBytes > 0 && !drillWhen(r).Before(from) &&
			(target == "" || r.SourceSystemID == target) && !drillWhen(r).Before(newest) {
			newest, size = drillWhen(r), r.RestoreBytes
		}
	}
	return size
}
