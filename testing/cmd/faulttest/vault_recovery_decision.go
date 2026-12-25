package main

// The RECOVERY DECISION section of `vault incidents <run>`: the incident's
// recovery decision read back from its recovery_decision audit events, stage by
// stage. Pure formatting, so it can be checked without a gateway.

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/infra"
)

var (
	rdSpanHead = regexp.MustCompile(`\d+[dhm]$`)
	rdSpanTail = regexp.MustCompile(`^\d+[hms]`)
)

// rdWrap wraps text at width characters, continuing under indent, like wordWrap,
// but never between the parts of a duration: "1m 29s" stays on one line.
func rdWrap(text string, width int, indent string) string {
	const glue = " "
	var words []string
	for _, w := range strings.Fields(text) {
		if n := len(words); n > 0 && rdSpanHead.MatchString(words[n-1]) && rdSpanTail.MatchString(w) {
			words[n-1] += glue + w
			continue
		}
		words = append(words, w)
	}
	var lines []string
	cur := ""
	for _, w := range words {
		switch {
		case cur == "":
			cur = w
		case len([]rune(cur))+1+len([]rune(w)) <= width:
			cur += " " + w
		default:
			lines = append(lines, cur)
			cur = w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return strings.ReplaceAll(strings.Join(lines, "\n"+indent), glue, " ")
}

// narrativeRecoveryDecision mirrors the gateway's RecoveryDecisionRecord.
type narrativeRecoveryDecision struct {
	At       time.Time              `json:"at"`
	EventID  string                 `json:"event_id"`
	Decision audit.RecoveryDecision `json:"decision"`
}

func rdSpan(s int64) string {
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm %02ds", s/60, s%60)
	case s < 86400:
		return fmt.Sprintf("%dh %02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd %02dh %02dm", s/86400, s%86400/3600, s%3600/60)
}

func rdBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// recoverySummaryLine is the journey header's one-line form: what the trace
// decided and how that stood against the objective.
func recoverySummaryLine(decision, verdict string) string {
	if verdict == "" {
		return decision
	}
	return decision + " (" + verdict + " the recovery objective)"
}

// recoveryDecisionsFromEvents picks the recovery_decision events out of a run's
// events, in order, for formatRecoveryDecisions.
func recoveryDecisionsFromEvents(events []journeyEvent) []narrativeRecoveryDecision {
	var out []narrativeRecoveryDecision
	for _, ev := range events {
		if ev.EventType != string(audit.EventTypeRecoveryDecision) || ev.RecoveryDecision == nil {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, ev.Timestamp)
		out = append(out, narrativeRecoveryDecision{At: at, EventID: ev.EventID, Decision: *ev.RecoveryDecision})
	}
	return out
}

// rdBudget states the availability budget that was in force, from the numbers
// the event recorded (the same wording the config check uses). An event
// recorded without a window (before v0.35, or when no budget could be
// computed) gets no line: the default is not assumed after the fact.
func rdBudget(o *audit.ObjectivesInForce) string {
	if o.AvailabilitySLO == nil || o.AvailabilityWindowSeconds == nil {
		return ""
	}
	var rto time.Duration
	if o.RTOSeconds != nil {
		rto = time.Duration(*o.RTOSeconds) * time.Second
	}
	b := infra.ComputeBudget(*o.AvailabilitySLO, time.Duration(*o.AvailabilityWindowSeconds)*time.Second,
		o.AvailabilityWindowSource, rto, o.RTOSeconds != nil)
	if !b.Computed {
		return ""
	}
	prefix := "  budget: "
	if b.Contradictory {
		prefix = "  ⚠ budget: "
	}
	// A long detail continues under itself, not under the label.
	return prefix + rdWrap(b.Detail, 80, strings.Repeat(" ", len([]rune(prefix))))
}

// rdObjectives renders the objectives that were in force, with where each came
// from. Nothing is shown for an objective that was not set.
func rdObjectives(o *audit.ObjectivesInForce) []string {
	var lines []string
	head := "Objectives in force"
	if o.Environment != "" {
		head += " (environment " + o.Environment + ")"
	}
	if o.ConfigDigest != "" {
		head += ", config " + o.ConfigDigest
	}
	lines = append(lines, head+":")
	var parts []string
	if o.RPOSeconds != nil {
		parts = append(parts, fmt.Sprintf("rpo %s [%s]", rdSpan(*o.RPOSeconds), o.RPOSource))
	}
	if o.RTOSeconds != nil {
		parts = append(parts, fmt.Sprintf("rto %s [%s]", rdSpan(*o.RTOSeconds), o.RTOSource))
	}
	if o.AvailabilitySLO != nil {
		parts = append(parts, fmt.Sprintf("availability %v%% [%s]", *o.AvailabilitySLO, o.AvailabilitySource))
	}
	if len(parts) == 0 {
		parts = append(parts, "no objective set")
	}
	lines = append(lines, "  "+strings.Join(parts, "   "))
	if line := rdBudget(o); line != "" {
		lines = append(lines, line)
	}
	policy := []string{}
	if o.RecoveryPreference != "" {
		policy = append(policy, fmt.Sprintf("preference %s [%s]", o.RecoveryPreference, o.PreferenceSource))
	}
	enf := "enforcement " + o.Enforcement
	if o.EnforcementSource != "" {
		enf += " [" + o.EnforcementSource + "]"
	}
	policy = append(policy, enf)
	// The budget has its own enforcement. Shown with an availability objective, so the
	// block does not read "enforcement warn" over a database that refuses on its budget.
	if o.AvailabilitySLO != nil && o.AvailabilityEnforcement != "" {
		aenf := "availability enforcement " + o.AvailabilityEnforcement
		if o.AvailabilityEnforcementSource != "" {
			aenf += " [" + o.AvailabilityEnforcementSource + "]"
		}
		policy = append(policy, aenf)
	}
	lines = append(lines, "  "+strings.Join(policy, "   "))
	for _, p := range o.Problems {
		lines = append(lines, "  ⚠ config problem: "+p)
	}
	return lines
}

// rdBasisText says what a restore's assumed duration rested on.
func rdBasisText(basis string) string {
	switch basis {
	case "history_p90", "history": // "history" is a record from before the p90 needed ten samples
		return "the p90 of past restores"
	case "history_longest":
		return "the longest past restore (too few for a p90)"
	case "drill_p90":
		return "the p90 of restore drills, demonstrated on a copy"
	case "drill_longest":
		return "the longest restore drill, demonstrated on a copy (too few for a p90)"
	case "exercise_p90":
		return "the p90 of test exercises, measured by a harness on a verified clone (a lower bound)"
	case "exercise_longest":
		return "the longest test exercise, measured by a harness on a verified clone (a lower bound; too few for a p90)"
	}
	return "from the declared rto"
}

func rdOption(opt audit.DecisionOption) string {
	var b strings.Builder
	b.WriteString(opt.Name)
	if opt.Chosen {
		b.WriteString(" (chosen)")
	}
	var loss []string
	if opt.LossSeconds != nil {
		loss = append(loss, rdSpan(*opt.LossSeconds))
	}
	if opt.LossBytes != nil {
		loss = append(loss, rdBytes(*opt.LossBytes)+" of WAL")
	}
	if len(loss) > 0 {
		exact := "exact"
		if opt.LossUpperBound {
			exact = "at most"
		}
		fmt.Fprintf(&b, ": loss %s (%s, %s)", strings.Join(loss, ", "), opt.LossBasis, exact)
	}
	// A lower bound is not exact whatever the basis of the other figures is, so
	// it is said apart from them, in its own words.
	if opt.LossAtLeastSeconds != nil {
		sep := "; "
		if len(loss) == 0 {
			sep = ": loss "
		}
		fmt.Fprintf(&b, "%sat least %s of history", sep, rdSpan(*opt.LossAtLeastSeconds))
	}
	// The transactions counted from the WAL, in the same honesty: a lower bound is
	// said to be one, and a count that could not be made says why.
	switch {
	case opt.LossCommitsStatus == "measured" && opt.LossCommits != nil:
		lead := ""
		if opt.LossCommitsAtLeast {
			lead = "at least "
		}
		fmt.Fprintf(&b, "; %s%d transaction(s) discarded (counted from the WAL)", lead, *opt.LossCommits)
	case opt.LossCommitsStatus == "unavailable":
		fmt.Fprintf(&b, "; transactions not counted (%s)", opt.LossCommitsReason)
	}
	if opt.Verdict != "" {
		fmt.Fprintf(&b, " → %s", opt.Verdict)
	}
	switch opt.Gate {
	case "acknowledge":
		b.WriteString("; needed the breach acknowledged")
	case "refuse":
		b.WriteString("; enforcement refuses it")
	}
	// The same restore set against the downtime budget, said apart from the loss
	// verdict above so the two are never read as one.
	if opt.BudgetVerdict != "" {
		fmt.Fprintf(&b, "; budget → %s", opt.BudgetVerdict)
		if opt.BudgetRemainingSeconds != nil {
			taken := ""
			if opt.BudgetDurationSeconds != nil {
				taken = fmt.Sprintf("; restore taken as %s, %s", rdSpan(*opt.BudgetDurationSeconds), rdBasisText(opt.BudgetDurationBasis))
			}
			// An open incident that was not charged yet was already using the budget: the
			// figure is what was left after it.
			pending := ""
			if opt.BudgetPendingSeconds != nil {
				pending = fmt.Sprintf(" after the %s the open incident had used, charged when the restore runs", rdSpan(*opt.BudgetPendingSeconds))
			}
			fmt.Fprintf(&b, " (%s left%s%s)", ledgerSpan(*opt.BudgetRemainingSeconds), pending, taken)
		}
		switch opt.BudgetGate {
		case "acknowledge":
			b.WriteString("; the budget needed the breach acknowledged")
		case "refuse":
			b.WriteString("; budget enforcement refuses it")
		}
	}
	// What this database's past restores have taken, when that was known.
	if opt.EstimateStatus == "estimated" && opt.EstimateSamples != nil && (opt.EstimateP90Seconds != nil || opt.EstimateMaxSeconds != nil) {
		if opt.EstimateP90Seconds != nil {
			fmt.Fprintf(&b, "; history: p90 %s over %d past restores", rdSpan(*opt.EstimateP90Seconds), *opt.EstimateSamples)
		} else {
			fmt.Fprintf(&b, "; history: longest %s of %d past restores (too few for a p90)", rdSpan(*opt.EstimateMaxSeconds), *opt.EstimateSamples)
		}
		if opt.EstimateVsRTO == "exceeds" && opt.EstimateOverRTO != nil {
			fmt.Fprintf(&b, ", %d took longer than the rto", *opt.EstimateOverRTO)
		}
	} else if opt.EstimateStatus != "" && opt.EstimateStatus != "estimated" {
		fmt.Fprintf(&b, "; history: %s", opt.EstimateStatus)
	}
	return b.String()
}

// formatRecoveryDecisions renders the section's body, oldest stage first.
func formatRecoveryDecisions(ds []narrativeRecoveryDecision) string {
	if len(ds) == 0 {
		return ""
	}
	var b strings.Builder

	// The objectives, once: from the latest stage that recorded them. If the
	// configuration changed between stages, say so: the stages were not all
	// made against the same requirements.
	var latest *audit.ObjectivesInForce
	digests := map[string]bool{}
	for _, d := range ds {
		if o := d.Decision.Objectives; o != nil {
			latest = o
			if o.ConfigDigest != "" {
				digests[o.ConfigDigest] = true
			}
		}
	}
	if latest != nil {
		for _, l := range rdObjectives(latest) {
			b.WriteString(l + "\n")
		}
		if len(digests) > 1 {
			b.WriteString("  ⚠ the configuration changed between stages: they were not all made against the same objectives\n")
		}
		b.WriteString("\n")
	}

	sawOutcome := false
	for _, d := range ds {
		rd := d.Decision
		stamp := "      –"
		if !d.At.IsZero() {
			stamp = d.At.UTC().Format("15:04:05")
		}
		lineStart := b.Len()
		fmt.Fprintf(&b, "%s  %-9s %-9s", stamp, rd.Stage, rd.Decision)
		textStart := b.Len()
		switch rd.Stage {
		case audit.RecoveryStageGate:
			who := rd.DecidedBy
			if who == "" {
				who = "unknown"
			}
			fmt.Fprintf(&b, " by %s", who)
			if a := rd.Approval; a != nil {
				var acks []string
				if a.AcknowledgedDataLoss {
					acks = append(acks, "data loss")
				}
				if a.AllowedStopServing {
					acks = append(acks, "stopping the instance")
				}
				if a.AcknowledgedBreach {
					// The gate cannot know whether an objective will be exceeded (only the
					// restore, at the moment before it stops the instance, does), so this
					// is the approver's consent in advance, not a finding.
					acks = append(acks, "exceeding an objective if it comes to that")
				}
				if len(acks) == 0 {
					acks = append(acks, "nothing beyond approving")
				}
				fmt.Fprintf(&b, "; acknowledged: %s", strings.Join(acks, ", "))
				if a.Ticket != "" {
					fmt.Fprintf(&b, "; ticket %s", a.Ticket)
				}
			}
		case audit.RecoveryStageExecution:
			if a := rd.Approval; a != nil && a.ApprovedBy != "" {
				fmt.Fprintf(&b, " on %s's approval", a.ApprovedBy)
			}
			// Which objectives demanded the acknowledgement: one acknowledgement
			// covers them all, and this says what it covered.
			if a := rd.Approval; a != nil && len(a.Breaches) > 0 {
				fmt.Fprintf(&b, "; objectives in the way: %s", strings.Join(a.Breaches, ", "))
			}
		case audit.RecoveryStageOutcome:
			sawOutcome = true
			if rd.DurationSeconds == nil {
				b.WriteString(" recovery duration unknown")
			} else {
				fmt.Fprintf(&b, " recovery duration %s%s", rdSpan(*rd.DurationSeconds), rdRTOVerdict(*rd.DurationSeconds, latest))
			}
		}
		if rd.RecoveryTarget != "" && rd.Stage != audit.RecoveryStageExecution {
			fmt.Fprintf(&b, "  [%s]", rd.RecoveryTarget)
		}
		// The stage line continues under its own text, not under the stamp.
		if all := b.String(); strings.TrimSpace(all[textStart:]) != "" {
			head, text := all[:textStart], strings.TrimSpace(all[textStart:])
			b.Reset()
			b.WriteString(head + " ")
			b.WriteString(rdWrap(text, 80, strings.Repeat(" ", len([]rune(all[lineStart:textStart]))+1)))
		}
		b.WriteString("\n")
		// Detail lines sit under the decision column (stamp, stage, decision).
		const under = "                    "
		for _, opt := range rd.Options {
			b.WriteString(under + rdWrap(rdOption(opt), 80, under+"  ") + "\n")
		}
		if rd.Reason != "" {
			b.WriteString(under + "reason: " + wordWrap(rd.Reason, 60, under+"        ") + "\n")
		}
		// What the operator said about why they approved, in their words. It is
		// their statement, recorded as given; the system did not verify it.
		if a := rd.Approval; a != nil && a.Justification != "" && rd.Stage == audit.RecoveryStageGate {
			b.WriteString(under + "justification (the approver's words): " + wordWrap(a.Justification, 60, under+"    ") + "\n")
		}
	}
	if sawOutcome {
		// Said once, so the figure is not mistaken for downtime.
		b.WriteString("\n  recovery duration is the remediation hop after the approval (restore, restart, verify);\n" +
			"  it is not the downtime, which began earlier and also includes the wait for the approval\n")
		if lines := rdPlanVsActual(ds); len(lines) > 0 {
			b.WriteString("\n" + strings.Join(rdWrapRows(lines), "\n") + "\n")
		}
	}
	return b.String()
}

// rdDelta says how an actual figure stands against the planned one.
func rdDelta(actual, planned int64, show func(int64) string, more, less string) string {
	switch {
	case actual > planned:
		return show(actual-planned) + " " + more
	case actual < planned:
		return show(planned-actual) + " " + less
	}
	return "as planned"
}

func rdCount(n int64) string { return fmt.Sprintf("%d", n) }

// rdStageSet is the plan, the execution and the outcome of one restore, picked
// out of an incident's recovery decisions.
type rdStageSet struct {
	// planOpt is the option of the last plan made before the execution, the one an
	// approver would have seen. execOpt is the option the execution went ahead with;
	// nil when no execution was recorded.
	planOpt, execOpt *audit.DecisionOption
	// exec is the execution stage itself (it carries what the restore wrote back);
	// nil when none was recorded.
	exec *audit.RecoveryDecision
	// outcomeIdx is the index of the outcome stage in the decisions.
	outcomeIdx int
	// planAt is when the plan was made.
	planAt time.Time
}

// rdStages picks the plan, the execution and the outcome out of an incident's
// recovery decisions. It is false when there is no outcome, when the restore was
// refused (it never stopped anything, so there is no "at the stop" and the
// outcome's duration is not a restore time) and when no plan preceded it.
func rdStages(ds []narrativeRecoveryDecision) (rdStageSet, bool) {
	execIdx, outcomeIdx := -1, -1
	for i, d := range ds {
		switch d.Decision.Stage {
		case audit.RecoveryStageExecution:
			execIdx = i
		case audit.RecoveryStageOutcome:
			outcomeIdx = i
		}
	}
	if outcomeIdx < 0 {
		return rdStageSet{}, false
	}
	if execIdx >= 0 && ds[execIdx].Decision.Decision != audit.RecoveryDecisionProceeded {
		return rdStageSet{}, false
	}
	planIdx := -1
	for i, d := range ds {
		if d.Decision.Stage == audit.RecoveryStagePlan && (execIdx < 0 || i < execIdx) {
			planIdx = i
		}
	}
	if planIdx < 0 {
		return rdStageSet{}, false
	}
	pick := func(rd audit.RecoveryDecision) *audit.DecisionOption {
		for i := range rd.Options {
			if rd.Options[i].Chosen {
				return &rd.Options[i]
			}
		}
		if len(rd.Options) > 0 {
			return &rd.Options[0]
		}
		return nil
	}
	st := rdStageSet{planOpt: pick(ds[planIdx].Decision), outcomeIdx: outcomeIdx, planAt: ds[planIdx].At}
	if execIdx >= 0 {
		st.execOpt = pick(ds[execIdx].Decision)
		st.exec = &ds[execIdx].Decision
	}
	return st, true
}

// plannedDuration is the restore time the budget check was made with and what it
// was taken from (an empty basis is the declared rto): the execution's own figure
// when it recorded one, otherwise the plan's. Nil when neither did.
func (s rdStageSet) plannedDuration() (*int64, string) {
	for _, o := range []*audit.DecisionOption{s.execOpt, s.planOpt} {
		if o != nil && o.BudgetDurationSeconds != nil {
			return o.BudgetDurationSeconds, o.BudgetDurationBasis
		}
	}
	return nil, ""
}

// rdPlanVsActual sets what the plan said against what happened, for a restore
// that has an outcome: the recovery time the budget was checked with against the
// time the remediation took, and the loss and transactions the plan counted
// against the ones measured immediately before the stop. The plan is the last one
// made before the execution, the one an approver would have seen. A line appears
// only when both sides were recorded on the same basis; nothing is estimated here.
func rdPlanVsActual(ds []narrativeRecoveryDecision) []string {
	st, ok := rdStages(ds)
	if !ok {
		return nil
	}
	planOpt, execOpt, outcomeIdx := st.planOpt, st.execOpt, st.outcomeIdx
	var lines []string

	// Recovery time: what the budget check assumed, against what the hop took.
	// Both are the remediation hop after the approval, so they are comparable.
	planned, basis := st.plannedDuration()
	// Only a restore that ended resolved has a restore time: the estimate itself is
	// built from resolved restores, and a failed or escalated hop's duration is the
	// time to give up, not to recover.
	if actual := ds[outcomeIdx].Decision.DurationSeconds; planned != nil && actual != nil && ds[outcomeIdx].Decision.Decision == "resolved" {
		// The verdict is against the rto in force, as the outcome line gives it.
		var latest *audit.ObjectivesInForce
		for _, d := range ds {
			if o := d.Decision.Objectives; o != nil {
				latest = o
			}
		}
		lines = append(lines, fmt.Sprintf("  recovery time  planned %s (%s); took %s (%s)%s",
			rdSpan(*planned), rdBasisText(basis), rdSpan(*actual), rdDelta(*actual, *planned, rdSpan, "over", "under"),
			rdRTONote(*actual, latest)))
	}

	if planOpt != nil && execOpt != nil {
		if planOpt.LossSeconds != nil && execOpt.LossSeconds != nil && planOpt.LossBasis == execOpt.LossBasis {
			// The verdict against the rpo, as each stage recorded it: a loss that grew
			// while the approval waited can turn a plan that was within into one that
			// exceeds, and that is the thing worth seeing.
			verdict := func(o *audit.DecisionOption) string {
				if o.Verdict == "" {
					return ""
				}
				return " → " + o.Verdict
			}
			note := rdDelta(*execOpt.LossSeconds, *planOpt.LossSeconds, rdSpan, "more", "less")
			if planOpt.Verdict != "" && execOpt.Verdict != "" && planOpt.Verdict != execOpt.Verdict {
				note += "; the verdict changed"
			}
			lines = append(lines, fmt.Sprintf("  data loss      planned %s%s; at the stop %s%s (%s)",
				rdSpan(*planOpt.LossSeconds), verdict(planOpt), rdSpan(*execOpt.LossSeconds), verdict(execOpt), note))
		}
		if planOpt.LossCommitsStatus == "measured" && planOpt.LossCommits != nil &&
			execOpt.LossCommitsStatus == "measured" && execOpt.LossCommits != nil {
			atLeast := func(o *audit.DecisionOption) string {
				if o.LossCommitsAtLeast {
					return "at least "
				}
				return ""
			}
			line := fmt.Sprintf("  transactions   planned %s%d; at the stop %s%d",
				atLeast(planOpt), *planOpt.LossCommits, atLeast(execOpt), *execOpt.LossCommits)
			if !planOpt.LossCommitsAtLeast && !execOpt.LossCommitsAtLeast {
				line += " (" + rdDelta(int64(*execOpt.LossCommits), int64(*planOpt.LossCommits), rdCount, "more", "fewer") + ")"
			}
			lines = append(lines, line)
		}
	}
	// The downtime budget: what the plan said was left against what the incident
	// came to once it was charged. The ledger charges an incident from the start of
	// its entry run to the end of its last, so a wait at the gate is in it; a plan
	// that said "within" can end overspent, and that is the thing worth seeing. The
	// figure is the plan's own, the ledger's as it stood then, with the incident
	// taken off it; other incidents that were charged since are not counted.
	if execOpt != nil && planOpt != nil && planOpt.BudgetRemainingSeconds != nil && ds[outcomeIdx].Decision.IncidentSeconds != nil &&
		(planOpt.BudgetVerdict == "within" || planOpt.BudgetVerdict == "may_exceed" || planOpt.BudgetVerdict == "exceeds") {
		atPlan := *planOpt.BudgetRemainingSeconds
		if planOpt.BudgetPendingSeconds != nil {
			atPlan += *planOpt.BudgetPendingSeconds // the ledger's own figure, before the incident
		}
		charged := *ds[outcomeIdx].Decision.IncidentSeconds
		after := atPlan - charged
		result := fmt.Sprintf("%s left", rdSpan(after))
		verdict := "within"
		if after < 0 {
			result, verdict = fmt.Sprintf("overspent by %s", rdSpan(-after)), "exceeds"
		} else if after == 0 {
			result, verdict = "none left", "exceeds"
		}
		note := ""
		if planOpt.BudgetVerdict != verdict && (planOpt.BudgetVerdict != "may_exceed" || verdict != "within") {
			note = "; the verdict changed"
		}
		// "before this incident" because that is what the figure is: the ledger's
		// own, without this incident's charge. It is not a forecast of what is left
		// after the restore.
		lines = append(lines, fmt.Sprintf("  budget         %s left before this incident (the plan said %s); the incident was charged %s, so %s → %s%s",
			ledgerSpan(atPlan), planOpt.BudgetVerdict, rdSpan(charged), result, verdict, note))
	}
	if len(lines) == 0 {
		return nil
	}
	head := "  ═══ PLAN VS ACTUAL ═══  the plan"
	if at := st.planAt; !at.IsZero() {
		head += " of " + at.UTC().Format("15:04:05")
	}
	head += " against what happened"
	// The note sits under the rows' text, not under their labels.
	note := rdRowIndent + rdWrap("\"at the stop\" is measured immediately before the restore stops the instance; "+
		"what was discarded is not counted afterwards", 70, rdRowIndent)
	return append(append([]string{head}, lines...), note)
}

// rdRowIndent is where a row's text starts: two spaces and a label of 13.
const rdRowIndent = "                 "

// rdWrapRows wraps the plan-vs-actual rows that are a label and a text, so a long
// text continues under itself and not under the label. The header and the
// footnote lines have no label column and are left as they are.
func rdWrapRows(lines []string) []string {
	var out []string
	for _, l := range lines {
		// A row has its label in columns 2-14 and two spaces before the text.
		n := len(rdRowIndent)
		if len(l) > n && strings.HasPrefix(l, "  ") && l[2] != ' ' && l[n-2:n] == "  " && !strings.HasPrefix(l, "  ═") {
			out = append(out, l[:len(rdRowIndent)]+rdWrap(l[len(rdRowIndent):], 70, rdRowIndent))
			continue
		}
		out = append(out, l)
	}
	return out
}

// rdRTONote is the recovery time row's verdict: the time the restore took against
// the rto in force, in the words of the other rows. Nothing when no objectives were
// recorded; the outcome line says the same with the source of the rto.
func rdRTONote(durationSeconds int64, o *audit.ObjectivesInForce) string {
	if o == nil {
		return ""
	}
	if o.RTOSeconds == nil {
		return "; no rto set"
	}
	if rto := *o.RTOSeconds; durationSeconds > rto {
		return fmt.Sprintf("; over the rto of %s by %s", rdSpan(rto), rdSpan(durationSeconds-rto))
	}
	return fmt.Sprintf("; within the rto of %s", rdSpan(*o.RTOSeconds))
}

// rdRTOVerdict sets a recovery duration against the rto that was in force, for
// the outcome line. The comparison is made here, when it is shown, from the
// objectives recorded with the decision; the stored outcome is just the facts.
func rdRTOVerdict(durationSeconds int64, o *audit.ObjectivesInForce) string {
	if o == nil {
		return ""
	}
	if o.RTOSeconds == nil {
		return " (no rto set)"
	}
	rto := *o.RTOSeconds
	src := fmt.Sprintf("rto %s [%s]", rdSpan(rto), o.RTOSource)
	if durationSeconds <= rto {
		return fmt.Sprintf(" (%s: within)", src)
	}
	return fmt.Sprintf(" (%s: exceeded by %s)", src, rdSpan(durationSeconds-rto))
}
