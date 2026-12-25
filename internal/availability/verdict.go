package availability

// The availability budget set against a restore about to be approved (v0.35).
//
// A restore stops the database, or is an outage that is already under way, and
// the SLO allows only so much downtime in its window. This says whether what is
// left of the budget covers the restore, and what the person approving it must
// then do. It mirrors the RPO check: the same verdict names where they mean the
// same, the same shape of gate, and the same rule that a configuration problem
// asks and never refuses, so it cannot trap an operator in an outage.
//
// How long the restore will take is not known. Until there is an estimate from
// history, the declared rto stands in for it, as an upper bound. So a restore
// that does not fit in what is left only MAY exceed the budget (a restore can
// beat its rto), and that never refuses; only a budget that is already spent is
// a certain breach.

import (
	"fmt"
	"strings"
	"time"

	"helpdesk/internal/infra"
)

// Budget verdict statuses.
const (
	// BudgetWithin: what is left of the budget covers a restore of up to the rto.
	BudgetWithin = "within"
	// BudgetExceeds: the budget is already spent, so any further downtime breaches
	// the SLO.
	BudgetExceeds = "exceeds"
	// BudgetMayExceed: some budget is left, but less than the rto, so the restore
	// may use more than that.
	BudgetMayExceed = "may_exceed"
	// BudgetNotComparable: there is budget left but no rto to say how long the
	// restore may take.
	BudgetNotComparable = "not_comparable"
	// BudgetNoObjective: no availability SLO is set, or the target is not a
	// configured database.
	BudgetNoObjective = "no_objective"
	// BudgetObjectiveInvalid: the config tried to set the SLO or its window and
	// got it wrong.
	BudgetObjectiveInvalid = "objective_invalid"
	// BudgetLedgerUnavailable: the budget is known, but how much of it has been
	// spent could not be read.
	BudgetLedgerUnavailable = "ledger_unavailable"
)

// What a restore demands of the approver on a breach.
const (
	GateAcknowledge = "acknowledge"
	GateRefuse      = "refuse"
)

// BudgetInputs is what a verdict is made from.
type BudgetInputs struct {
	// Found is false when the target is not a configured database.
	Found  bool
	Budget infra.AvailabilityBudget
	// Invalid says the SLO or its window could not be read; Problems says why.
	Invalid  bool
	Problems []string
	// Ledger is what has been spent; LedgerErr says why it is absent.
	Ledger    *Ledger
	LedgerErr error
	// Enforcement is the effective availability enforcement: warn, acknowledge
	// or refuse.
	Enforcement string
	// Serving says the instance is up and the restore would be what takes it down.
	// Refusing is only coherent then: an instance that is already down is
	// accruing downtime whether or not it is restored.
	Serving bool
	// Estimate is how long this server's restores have taken, from history, or
	// nil. When it is an estimate (enough samples) the restore is taken to last
	// as long as the estimate plans for (its p90 from ten samples, its longest
	// from three to nine); without one, as long as the declared rto, as an upper
	// bound.
	Estimate *RecoveryEstimate
	// IncidentStart is when the incident this restore is for began, when the
	// caller knows it (the approval carries it). The ledger cannot always say: once
	// the gate is approved the triage hop has ended and the incident is marked
	// escalated, so it is no longer an open incident to find there, though it is
	// charged in full when the restore completes. Zero when not known.
	IncidentStart time.Time
}

// What a verdict took a restore's duration to be.
const (
	// DurationFromHistoryP90: the p90 of this server's past restores (ten or more).
	DurationFromHistoryP90 = "history_p90"
	// DurationFromHistoryLongest: the longest of this server's past restores
	// (three to nine, too few for a p90 to mean more than that).
	DurationFromHistoryLongest = "history_longest"
	// DurationFromDrillP90: the p90 of this server's restore drills (ten or more
	// that count), restores demonstrated on a copy and not on this server.
	DurationFromDrillP90 = "drill_p90"
	// DurationFromDrillLongest: the longest of this server's restore drills
	// (three to nine that count).
	DurationFromDrillLongest = "drill_longest"
	// DurationFromExerciseP90 / DurationFromExerciseLongest: this server's test exercises (restore hops measured by a harness on
	// a verified clone), used only where there are too few real restores and too few drills to plan from, and only when
	// HELPDESK_ESTIMATE_USE_EXERCISES is on. A harness's hop is a lower bound, so the wording says what it is.
	DurationFromExerciseP90     = "exercise_p90"
	DurationFromExerciseLongest = "exercise_longest"
	// DurationFromRTO: the declared rto, an upper bound.
	DurationFromRTO = "declared_rto"
)

// BudgetVerdict is the budget set against the restore.
type BudgetVerdict struct {
	Status string `json:"status"`
	// Detail is the comparison in a sentence a person can read at the gate.
	Detail string `json:"detail"`
	// BudgetSeconds, RemainingSeconds and RTOSeconds are the numbers it rests on.
	// RemainingSeconds is negative when the budget is overspent. The worst case
	// also takes off outages whose real length is unknown.
	BudgetSeconds             *int64   `json:"budget_seconds,omitempty"`
	RemainingSeconds          *int64   `json:"remaining_seconds,omitempty"`
	RemainingWorstCaseSeconds *int64   `json:"remaining_worst_case_seconds,omitempty"`
	RTOSeconds                *int64   `json:"rto_seconds,omitempty"`
	WindowSource              string   `json:"window_source,omitempty"`
	Problems                  []string `json:"problems,omitempty"`
	// Enforcement is what the configuration does about a breach.
	Enforcement string `json:"enforcement,omitempty"`
	// Gate is what the restore demands of the approver: "" (nothing beyond the
	// usual), "acknowledge" or "refuse".
	Gate string `json:"gate,omitempty"`
	// GateNote explains a gate that is not what the enforcement alone would say.
	GateNote string `json:"gate_note,omitempty"`
	// PendingIncident and PendingSeconds are the open incident that is not charged
	// to the ledger yet and how long it has been open, when exactly one is: the
	// verdict took its age off what is left, because it is charged in full when
	// the restore runs. RemainingSeconds is still the ledger's own figure; what the
	// restore stood to use is LeftSeconds.
	PendingIncident string `json:"pending_incident,omitempty"`
	PendingSeconds  *int64 `json:"pending_seconds,omitempty"`
	// DurationSeconds is how long the restore was taken to last, and
	// DurationBasis what that rests on: DurationFromHistoryP90,
	// DurationFromHistoryLongest or DurationFromRTO.
	DurationSeconds *int64 `json:"duration_seconds,omitempty"`
	DurationBasis   string `json:"duration_basis,omitempty"`
	// RecoveryEstimate is how long this server's restores have taken, whatever
	// the verdict: it is worth showing even when no SLO is set.
	RecoveryEstimate *RecoveryEstimate `json:"recovery_estimate,omitempty"`
	// Delay is what waiting to decide costs against the budget (delay.go): the
	// estimated latest start that stays within it, or why there is none. Absent
	// when the budget could not be read.
	Delay *BudgetDelay `json:"delay,omitempty"`
}

// LeftSeconds is what was left of the budget for the restore: the ledger's figure
// less the age of the open incident that is about to be charged, when there is one.
// Nil when the budget could not be read.
func (v *BudgetVerdict) LeftSeconds() *int64 {
	if v == nil || v.RemainingSeconds == nil {
		return nil
	}
	left := *v.RemainingSeconds
	if v.PendingSeconds != nil {
		left -= *v.PendingSeconds
	}
	return &left
}

// NeedsAttention says the person approving should be told the restore is, or may
// be, more than the budget allows.
func (v *BudgetVerdict) NeedsAttention() bool {
	return v != nil && (v.Status == BudgetExceeds || v.Status == BudgetMayExceed)
}

// CompareToBudget makes the verdict and the gate it implies.
func CompareToBudget(in BudgetInputs) *BudgetVerdict {
	v := &BudgetVerdict{Enforcement: in.Enforcement, WindowSource: in.Budget.WindowSource, RecoveryEstimate: in.Estimate}
	charging, pending := pendingIncidents(in.Ledger, in.IncidentStart)
	v.Status, v.Detail = verdict(in, v, pending)
	v.Gate, v.GateNote = gateFor(v.Status, in.Enforcement, in.Serving)
	v.Delay = delayFor(v, in.Ledger, in.Serving, charging, pending)
	return v
}

// pendingIncidents says whether an open outage incident is already charged and
// otherwise which incidents are about to be charged in full when the restore runs.
// The ledger's open incidents that are not charged yet are those; when the caller
// knows when the restore's own incident began, that one is it, named by the ledger
// if it is still there as an open incident and by its age alone if it is not (the
// gate's approval marks it escalated, so at the moment of the restore it is not
// open any more).
func pendingIncidents(l *Ledger, start time.Time) (charging bool, pending []Entry) {
	if l == nil {
		return false, nil
	}
	charging, pending = openIncidents(l)
	if charging || start.IsZero() {
		return charging, pending
	}
	age := l.AsOf.Sub(start)
	if age < 0 {
		return false, pending // a start in the future: the clocks disagree, say nothing of it
	}
	e := Entry{DurationSeconds: int64(age.Round(time.Second) / time.Second), DetectedAt: start, Ongoing: true}
	if len(pending) == 1 {
		e.IncidentID = pending[0].IncidentID
	}
	return false, []Entry{e}
}

// openIncidentName is how the open incident is named in a sentence.
func openIncidentName(id string) string {
	if id == "" {
		return "the incident this restore is for"
	}
	return "the open incident " + id
}

func verdict(in BudgetInputs, v *BudgetVerdict, pending []Entry) (status, detail string) {
	switch {
	case !in.Found:
		return BudgetNoObjective, "the target is not a configured database, so there is no availability budget to compare with"
	case in.Invalid:
		v.Problems = in.Problems
		return BudgetObjectiveInvalid, "the availability objective could not be used (" + strings.Join(in.Problems, "; ") +
			"): fix infrastructure.json, and treat the downtime this restore causes as unchecked"
	case !in.Budget.Computed:
		return BudgetNoObjective, "no availability SLO is set for this database, its environment or the fleet: the downtime this restore causes is unchecked"
	}
	allowed := int64(in.Budget.Allowed.Seconds())
	v.BudgetSeconds = &allowed
	if in.Budget.RTOKnown {
		r := int64(in.Budget.RTO.Seconds())
		v.RTOSeconds = &r
	}
	l := in.Ledger
	if l == nil || l.RemainingSeconds == nil {
		reason := "it was not read"
		if in.LedgerErr != nil {
			reason = in.LedgerErr.Error()
		}
		return BudgetLedgerUnavailable, fmt.Sprintf("the budget is %s per window, but how much of it has been spent could not be read (%s): treat the downtime this restore causes as unchecked",
			infra.FormatSpan(in.Budget.Allowed), reason)
	}
	v.RemainingSeconds, v.RemainingWorstCaseSeconds = l.RemainingSeconds, l.RemainingWorstCaseSeconds
	rem := *l.RemainingSeconds
	span := func(s int64) string {
		if s < 0 {
			return "-" + infra.FormatSpan(secondsOf(-s))
		}
		return infra.FormatSpan(secondsOf(s))
	}
	spent := fmt.Sprintf("%s of the %s budget over %s already spent", span(l.ChargedSeconds), span(allowed), infra.FormatSpan(secondsOf(l.WindowSeconds)))
	// An open incident that is not charged to the ledger yet is charged in full,
	// from its start, the moment the restore runs (delay.go says why). So what is
	// left for the restore is what is left less its age: the wait at the gate has
	// already used that much, and a verdict made without it would say "within" of a
	// budget the restore is certain to overspend. Only with exactly one such
	// incident: with several, which is this restore's is not known, and the
	// ledger's figure stands (delay.go says so).
	pendingNow := false
	if len(pending) == 1 {
		age := pending[0].DurationSeconds
		v.PendingIncident, v.PendingSeconds = pending[0].IncidentID, &age
		rem -= age
		pendingNow = true
		spent += fmt.Sprintf(", and %s (open for %s, not charged yet) is charged in full when the restore runs", openIncidentName(pending[0].IncidentID), span(age))
	}
	note := ""
	if len(l.Unconfirmed) > 0 && l.RemainingWorstCaseSeconds != nil {
		note = fmt.Sprintf("; %d outage(s) of unknown length are not counted, and if they count in full %s would be left",
			len(l.Unconfirmed), span(*l.RemainingWorstCaseSeconds))
	}

	// How long the restore is taken to last: what this server's restores have
	// taken when there is enough history (what the estimate plans for: the p90 from
	// ten samples, the longest from three to nine, with the sample size said), and
	// otherwise the declared rto, as an upper bound.
	var dur time.Duration
	haveDur, fromHistory, historyIsP90, fromDrills, fromExercises := false, false, false, false, false
	if e := in.Estimate; e != nil && e.PlanningSeconds != nil {
		dur, haveDur, fromHistory = secondsOf(*e.PlanningSeconds), true, true
		fromDrills = e.PlanningSource == PlanningFromDrills
		fromExercises = e.PlanningSource == PlanningFromExercises
		d, basis := *e.PlanningSeconds, DurationFromHistoryLongest
		switch {
		case fromDrills && e.PlanningBasis == PlanningP90:
			basis, historyIsP90 = DurationFromDrillP90, true
		case fromDrills:
			basis = DurationFromDrillLongest
		case fromExercises && e.PlanningBasis == PlanningP90:
			basis, historyIsP90 = DurationFromExerciseP90, true
		case fromExercises:
			basis = DurationFromExerciseLongest
		case e.PlanningBasis == PlanningP90:
			basis, historyIsP90 = DurationFromHistoryP90, true
		}
		v.DurationSeconds, v.DurationBasis = &d, basis
	} else if in.Budget.RTOKnown {
		dur, haveDur = in.Budget.RTO, true
		d, basis := int64(in.Budget.RTO.Seconds()), DurationFromRTO
		v.DurationSeconds, v.DurationBasis = &d, basis
	}

	switch {
	case rem <= 0:
		if allowed == 0 {
			return BudgetExceeds, "the SLO allows no downtime, so any restore breaches it" + note
		}
		if pendingNow && *l.RemainingSeconds > 0 {
			return BudgetExceeds, fmt.Sprintf("%s: once it is charged the budget is spent (%s left), so the restore breaches the SLO%s", spent, span(rem), note)
		}
		return BudgetExceeds, fmt.Sprintf("%s: the budget is spent (%s left), so any further downtime breaches the SLO%s", spent, span(rem), note)
	case !haveDur:
		return BudgetNotComparable, fmt.Sprintf("%s, %s left, but no rto is declared and there is no history of past restores, so how long this restore may take is not known%s", spent, span(rem), note)
	case fromDrills && rem >= int64(dur.Seconds()):
		return BudgetWithin, fmt.Sprintf("%s, %s left: enough for a restore as long as this server's drills took (%s)%s",
			spent, span(rem), drillPhrase(infra.FormatSpan(dur), in.Estimate.Drills, historyIsP90), note)
	case fromDrills:
		return BudgetMayExceed, fmt.Sprintf("%s, only %s left, and this server's restore drills have taken up to %s: this one may use more than is left%s",
			spent, span(rem), drillPhrase(infra.FormatSpan(dur), in.Estimate.Drills, historyIsP90), note)
	case fromExercises && rem >= int64(dur.Seconds()):
		return BudgetWithin, fmt.Sprintf("%s, %s left: enough for a restore as long as this server's test exercises took (%s)%s",
			spent, span(rem), exercisePhrase(infra.FormatSpan(dur), in.Estimate.Exercises, historyIsP90), note)
	case fromExercises:
		return BudgetMayExceed, fmt.Sprintf("%s, only %s left, and this server's test exercises have taken up to %s: this one may use more than is left%s",
			spent, span(rem), exercisePhrase(infra.FormatSpan(dur), in.Estimate.Exercises, historyIsP90), note)
	case fromHistory && rem >= int64(dur.Seconds()):
		return BudgetWithin, fmt.Sprintf("%s, %s left: enough for a restore as long as this server's have been (%s)%s",
			spent, span(rem), historyPhrase(infra.FormatSpan(dur), in.Estimate.Samples, historyIsP90), note)
	case fromHistory:
		return BudgetMayExceed, fmt.Sprintf("%s, only %s left, and this server's restores have taken up to %s: this one may use more than is left%s",
			spent, span(rem), historyPhrase(infra.FormatSpan(dur), in.Estimate.Samples, historyIsP90), note)
	case rem >= int64(dur.Seconds()):
		return BudgetWithin, fmt.Sprintf("%s, %s left: enough for a restore that takes up to the rto of %s%s", spent, span(rem), infra.FormatSpan(dur), note)
	default:
		return BudgetMayExceed, fmt.Sprintf("%s, only %s left, and this restore may take up to the rto of %s: it may use more than is left (a restore can finish sooner than its rto)%s",
			spent, span(rem), infra.FormatSpan(dur), note)
	}
}

// drillPhrase says what a duration taken from restore drills rests on. A drill
// is a restore on a copy, so it says so: this is not this server's history.
func drillPhrase(span string, d *DrillEstimate, p90 bool) string {
	n := 0
	if d != nil {
		n = d.Samples
	}
	if p90 {
		return fmt.Sprintf("%s at the p90 of %d drills, demonstrated on a copy, not on this server", span, n)
	}
	return fmt.Sprintf("%s, the longest of %d drills, demonstrated on a copy, not on this server", span, n)
}

// exercisePhrase says what a duration taken from test exercises rests on. An exercise is a restore a harness ran on a verified
// clone, and what it timed is a lower bound: it says so, and that it is not this server's history.
func exercisePhrase(span string, x *ExerciseEstimate, p90 bool) string {
	n := 0
	if x != nil {
		n = x.Samples
	}
	if p90 {
		return fmt.Sprintf("%s at the p90 of %d exercises, measured by a test harness on a clone, a lower bound and not this server's history", span, n)
	}
	return fmt.Sprintf("%s, the longest of %d exercises, measured by a test harness on a clone, a lower bound and not this server's history", span, n)
}

// historyPhrase says what a duration taken from history rests on, as a p90 when
// there are enough samples for one and as the longest when there are not.
func historyPhrase(span string, samples int, p90 bool) string {
	if p90 {
		return fmt.Sprintf("%s at the p90 of %d past restores", span, samples)
	}
	return fmt.Sprintf("%s, the longest of %d past restores", span, samples)
}

// gateFor is what a verdict demands under an enforcement.
//
// A budget that is already spent is acknowledged or refused as configured. One
// that only MAY be exceeded cannot be proven a breach, so it is never refused:
// under refuse it needs the acknowledgement. The same goes for an objective that
// could not be read and a spend that could not be read: the check cannot be made,
// which is not the same as there being nothing to check, and a typo or a dead
// audit service must not quietly switch off a strict enforcement. They ask, and
// do not refuse, because nothing is known to be breached.
//
// Refusing is only coherent for an instance that is serving: the restore is then
// what causes the downtime. One that is already down accrues it whether or not it
// is restored, so refusing would leave it down and spend the budget faster. There
// a refuse asks for the acknowledgement instead, and says why.
func gateFor(status, enforcement string, serving bool) (gate, note string) {
	asks := enforcement == infra.EnforceAcknowledge || enforcement == infra.EnforceRefuse
	switch status {
	case BudgetObjectiveInvalid, BudgetLedgerUnavailable, BudgetMayExceed:
		if asks {
			return GateAcknowledge, ""
		}
	case BudgetExceeds:
		switch enforcement {
		case infra.EnforceAcknowledge:
			return GateAcknowledge, ""
		case infra.EnforceRefuse:
			if serving {
				return GateRefuse, ""
			}
			return GateAcknowledge, "availability enforcement is refuse, but the instance is already down, so refusing would leave it down and spend the budget faster: acknowledgement is asked instead"
		}
	}
	return "", ""
}

func secondsOf(s int64) time.Duration { return time.Duration(s) * time.Second }
