package main

// The breach rule of `vault postmortem`: which recorded facts of a recovery count as a
// breach worth a follow-up, and the words a proposed site note would carry for it.
//
// Pure over an incident's recovery decisions, so it is checked without a gateway and the
// postmortem and a later fleet view read the same rule. Nothing here is estimated or
// judged by a model: a breach is a recorded figure set against a recorded limit, and every
// line says which figure it used.
//
// Two durations are kept apart on purpose. IncidentSeconds is what the availability ledger
// charges, it includes the wait for the approval, so it is the one set against the rto.
// DurationSeconds is the remediation hop alone, so it is the one set against what the plan
// assumed. Setting DurationSeconds against the rto would call a restore that met its
// objective a breach, or miss one that did not.

import (
	"fmt"
	"slices"

	"helpdesk/internal/audit"
	"helpdesk/internal/availability"
)

// The kinds of breach.
const (
	// breachAcknowledged: an objective stood in the way and a person acknowledged it at
	// the gate. Objective names which (rpo, availability_budget).
	breachAcknowledged = "acknowledged"
	// breachRTO: the incident ran longer than the rto in force.
	breachRTO = "rto"
	// breachPlan: the restore took longer than the plan assumed it would.
	breachPlan = "plan"
)

// recoveryBreach is one breach found in an incident's recovery decisions.
type recoveryBreach struct {
	Kind string
	// Objective is the objective an acknowledged breach was about; empty otherwise.
	Objective string
	// ActualSeconds and LimitSeconds are the two figures compared, for rto and plan.
	ActualSeconds, LimitSeconds int64
	// Basis is what the plan's figure was taken from, for a plan breach.
	Basis string
	// Path is the option the recovery went ahead with, when one was recorded.
	Path string
}

// Key identifies a breach within an incident, so that filing it twice is one note.
func (b recoveryBreach) Key() string {
	if b.Objective != "" {
		return b.Kind + ":" + b.Objective
	}
	return b.Kind
}

// recoveryBreaches reads the breaches out of an incident's recovery decisions: the ones a
// person acknowledged at the gate, then the incident against the rto, then the restore
// against its plan. It finds nothing for an incident with no recovery decision, and it
// never reports a comparison whose two sides were not both recorded.
func recoveryBreaches(ds []narrativeRecoveryDecision) []recoveryBreach {
	var out []recoveryBreach

	// What a person accepted at the gate, in the order the objectives were named. A denied
	// gate and a refused restore accepted nothing.
	var named []string
	for _, d := range ds {
		rd := d.Decision
		if rd.Stage != audit.RecoveryStageGate && rd.Stage != audit.RecoveryStageExecution {
			continue
		}
		if rd.Decision != audit.RecoveryDecisionApproved && rd.Decision != audit.RecoveryDecisionProceeded {
			continue
		}
		if rd.Approval == nil || !rd.Approval.AcknowledgedBreach {
			continue
		}
		for _, o := range rd.Approval.Breaches {
			if !slices.Contains(named, o) {
				named = append(named, o)
			}
		}
	}
	path := ""
	st, hasRestore := rdStages(ds)
	if hasRestore {
		for _, o := range []*audit.DecisionOption{st.execOpt, st.planOpt} {
			if o != nil && o.Name != "" {
				path = o.Name
				break
			}
		}
	}
	for _, o := range named {
		out = append(out, recoveryBreach{Kind: breachAcknowledged, Objective: o, Path: path})
	}

	// The incident against the rto in force, as the outcome line sets it: the latest
	// objectives any stage recorded.
	var latest *audit.ObjectivesInForce
	var outcome *audit.RecoveryDecision
	for i := range ds {
		if o := ds[i].Decision.Objectives; o != nil {
			latest = o
		}
		if ds[i].Decision.Stage == audit.RecoveryStageOutcome {
			outcome = &ds[i].Decision
		}
	}
	if outcome != nil && outcome.IncidentSeconds != nil && latest != nil && latest.RTOSeconds != nil &&
		*outcome.IncidentSeconds > *latest.RTOSeconds {
		out = append(out, recoveryBreach{
			Kind: breachRTO, ActualSeconds: *outcome.IncidentSeconds, LimitSeconds: *latest.RTOSeconds, Path: path,
		})
	}

	// The restore against what the plan assumed. Only for a restore that ended resolved (a
	// failed hop's duration is the time to give up) and only when the plan's figure came from
	// history or drills: a figure taken from the declared rto is that same limit, and the
	// check above already set the right duration against it. A record names that basis
	// "declared_rto", and an older one leaves it empty; both mean the plan assumed nothing of
	// its own. (Found on the first real incident: the plan breach was reported with "(from the
	// declared rto)" beside it, the rto restated as a plan.)
	if hasRestore {
		planned, basis := st.plannedDuration()
		o := ds[st.outcomeIdx].Decision
		if planned != nil && basis != "" && basis != availability.DurationFromRTO && o.DurationSeconds != nil && o.Decision == "resolved" && *o.DurationSeconds > *planned {
			out = append(out, recoveryBreach{
				Kind: breachPlan, ActualSeconds: *o.DurationSeconds, LimitSeconds: *planned, Basis: basis, Path: path,
			})
		}
	}
	return out
}

// breachNoteText is the words a proposed site note carries for a breach. It is built from
// the recorded figures and names no person: a note is advice about a path on a server, not
// a remark about whoever was on call. target and runID say where it was recorded.
func breachNoteText(b recoveryBreach, target, runID string) string {
	where := "recovery of " + target
	if target == "" {
		where = "a recovery"
	}
	if b.Path != "" {
		where += " by " + b.Path
	}
	var what string
	switch b.Kind {
	case breachAcknowledged:
		what = fmt.Sprintf("was approved with an acknowledged breach of the %s objective", b.Objective)
	case breachRTO:
		what = fmt.Sprintf("took %s of incident time against an rto of %s", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds))
	case breachPlan:
		what = fmt.Sprintf("took %s against the %s its plan assumed (%s)", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds), rdBasisText(b.Basis))
	default:
		return ""
	}
	return fmt.Sprintf("On run %s, %s %s. Consider whether this path should be used again for this server.", runID, where, what)
}
