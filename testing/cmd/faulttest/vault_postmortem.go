package main

// `faulttest vault postmortem <run-id>`: an incident's postmortem, assembled from what the
// audit trail and the run history recorded, for a person to review and add to.
//
// Nothing here is written by a model except the optional hypothesis, which is labelled and
// kept apart, and the proposed follow-up notes are built from recorded figures. The report is
// the same every time it is asked for on the same record, so it is not stored: ask again.
//
// This file is the pure part: it turns an incident's narrative, the class it belongs to and the
// changes recorded since the class was last seen into text. The command that fetches them and
// the filing of notes are in vault_postmortem_cmd.go.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// postmortemInput is everything the report is built from.
type postmortemInput struct {
	N *incidentNarrative
	// Group is the failure class the incident belongs to, among the resolved incidents of its
	// database and origin, or nil when it has none (not attributed, or not resolved).
	Group *recurrenceGroup
	// Changes is what is recorded between the previous occurrence of the class and this one.
	Changes changeSet
	// GroupErr says why the class could not be read, when it could not: the report says so
	// instead of passing a failed read off as "no earlier incident".
	GroupErr string
	// Filed maps a breach's Key to the note that already carries it.
	Filed map[string]string
	// Ran maps each playbook series the incident's runs used to the version it started with, shown as
	// "label (id)", as the runs recorded it. It is what lets the timeline say which version carried out
	// each hop: the "what changed" section lists only a CHANGE since the class was last seen, so on the
	// second run of a new version it said "no change on record" and nothing said which version ran.
	Ran map[string]string
	// Awaiting are the ids, in order, of the Filed notes that are still proposed: the ones a
	// dba_lead has yet to confirm. A filed note that was confirmed or retired since is not one.
	Awaiting []string
	// Lessons are the notes people put on this run through the postmortem, in their own words.
	Lessons []audit.SiteNote
	// Closure is how a person closed the follow-up without a lesson (the latest, when there are
	// several), or nil.
	Closure *audit.ClosureRecord
}

// earlierRuns says how many earlier occurrences there were, in the singular for one: it once read
// "the 1 earlier ones".
func earlierRuns(n int) string {
	if n == 1 {
		return "the 1 earlier one"
	}
	return fmt.Sprintf("the %d earlier ones", n)
}

// awaitingOf lists, sorted, the filed notes that are still proposed.
func awaitingOf(filed map[string]string, notes []audit.SiteNote) []string {
	var out []string
	for _, id := range filed {
		for _, n := range notes {
			if n.NoteID == id && n.Status == audit.NoteProposed {
				out = append(out, id)
			}
		}
	}
	sort.Strings(out)
	return out
}

// pmClip shortens text to n characters on one line.
func pmClip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// postmortemRunIDs are the runs of the incident, which a hypothesis may cite.
func postmortemRunIDs(n *incidentNarrative) []string {
	var ids []string
	add := func(id string) {
		if id != "" {
			ids = append(ids, id)
		}
	}
	add(n.Triage.RunID)
	for _, e := range n.Escalations {
		add(e.RunID)
	}
	if n.Remediation != nil {
		add(n.Remediation.RunID)
	}
	return ids
}

// previousOccurrence narrows a failure class to the incident before this one and this one, which
// is the window of "what changed since last time". It is false when this incident is the first of
// its class on record, or is not in the class.
func previousOccurrence(g recurrenceGroup, entryRunID string) (recurrenceGroup, bool) {
	for i, o := range g.Occurrences {
		if o.RunID != entryRunID {
			continue
		}
		if i == 0 {
			return recurrenceGroup{}, false
		}
		return recurrenceGroup{Attribution: g.Attribution, Occurrences: []occurrence{g.Occurrences[i-1], o}}, true
	}
	return recurrenceGroup{}, false
}

// verification is what the audit trail says about a hop's account of itself.
type verification struct {
	Mismatch, TargetDrift, ProtocolViolation bool
	Unverified, UnverifiedSecondary          []string
	Confirmed, Unconfirmed                   []string
}

// pmLayer is the label every surface prints for a layer.
func pmLayer(l string) string { return "[" + l + "]" }

// lines are the verification flags as lines, each tagged with the layer that raised it.
func (v verification) lines() []string {
	var out []string
	if v.Mismatch {
		out = append(out, "⚠ "+pmLayer(audit.LayerDelegationVerification)+" an action or a tool call the model reported was not confirmed in the audit trail")
	}
	if v.TargetDrift {
		out = append(out, "⚠ "+pmLayer(audit.LayerDelegationVerification)+" a tool ran against a different target than the run was started with")
	}
	if v.ProtocolViolation {
		out = append(out, "⚠ the response did not follow the diagnosis protocol")
	}
	for _, q := range v.Unverified {
		out = append(out, "⚠ "+pmLayer(audit.LayerContentProvenance)+" a quoted fact was found in no tool output: "+pmClip(q, 140))
	}
	for _, q := range v.UnverifiedSecondary {
		out = append(out, "· "+pmLayer(audit.LayerContentProvenance)+" on a rejected hypothesis, a quoted fact was found in no tool output: "+pmClip(q, 140))
	}
	for _, c := range v.Confirmed {
		out = append(out, "✓ "+pmLayer(audit.LayerObjectiveEvidence)+" confirmed: "+pmClip(c, 140))
	}
	for _, c := range v.Unconfirmed {
		out = append(out, "⚠ "+pmLayer(audit.LayerObjectiveEvidence)+" not accounted for in the conclusion: "+pmClip(c, 140))
	}
	return out
}

// pmHop is one diagnosing or repairing run, for the chapters and the diagnosis.
type pmHop struct {
	Label, Playbook, RunID, Outcome string
	Usage                           *audit.RunUsage
	Report                          *narrativeDiagReport
	Steps                           int
	V                               verification
}

func pmHops(n *incidentNarrative) []pmHop {
	hops := []pmHop{{
		Label: "Triage", Playbook: n.Triage.Playbook, RunID: n.Triage.RunID, Report: n.Triage.DiagnosticReport, Usage: n.Triage.Usage,
		V: verification{n.Triage.HasMismatch, n.Triage.HasTargetDrift, n.Triage.HasProtocolViolation,
			n.Triage.UnverifiedEvidence, n.Triage.UnverifiedEvidenceSecondary, n.Triage.ObjectiveEvidenceConfirmed, n.Triage.ObjectiveEvidenceUnconfirmed},
	}}
	for i, e := range n.Escalations {
		label := fmt.Sprintf("Hop %d", i+2)
		switch {
		case e.EscalatedTo != "":
			label += " (escalated to " + e.EscalatedTo + ")"
		case e.TransitionedTo != "":
			label += " (transitioned to " + e.TransitionedTo + ")"
		}
		hops = append(hops, pmHop{Label: label, Playbook: e.Playbook, RunID: e.RunID, Outcome: e.Outcome, Report: e.DiagnosticReport, Steps: len(e.Steps), Usage: e.Usage,
			V: verification{e.HasMismatch, e.HasTargetDrift, e.HasProtocolViolation,
				e.UnverifiedEvidence, e.UnverifiedEvidenceSecondary, e.ObjectiveEvidenceConfirmed, e.ObjectiveEvidenceUnconfirmed}})
	}
	if r := n.Remediation; r != nil {
		hops = append(hops, pmHop{Label: "Remediation", Playbook: r.Playbook, RunID: r.RunID, Outcome: r.Outcome, Steps: len(r.Steps), Usage: r.Usage,
			V: verification{r.HasMismatch, r.HasTargetDrift, r.HasProtocolViolation,
				r.UnverifiedEvidence, r.UnverifiedEvidenceSecondary, r.ObjectiveEvidenceConfirmed, r.ObjectiveEvidenceUnconfirmed}})
	}
	return hops
}

func pmOrigin(rec *audit.Incident) string {
	switch {
	case rec == nil:
		return "not recorded"
	case rec.Origin == audit.IncidentOriginFaulttest:
		return "fault-injected (a lab incident, not a production one)"
	default:
		return rec.Origin
	}
}

// postmortemHead is the first six sections: what happened, what was decided, what it was
// measured against, what changed since the class was last seen and how it compares.
func postmortemHead(in postmortemInput) string {
	n := in.N
	rec := n.IncidentRecord
	var b strings.Builder

	// 1. Summary.
	fmt.Fprintf(&b, "# Postmortem: %s\n\n", n.IncidentID)
	b.WriteString("## Summary\n\n")
	if rec != nil {
		fmt.Fprintf(&b, "- Incident: %s (entry run %s)\n", rec.IncidentID, rec.EntryRunID)
		fmt.Fprintf(&b, "- Database: %s\n", blankOr(rec.TargetKey, "not recorded"))
		fmt.Fprintf(&b, "- Failure class: %s\n", blankOr(rec.Attribution, "not attributed"))
		fmt.Fprintf(&b, "- Status: %s\n", blankOr(rec.Status, "not recorded"))
	}
	fmt.Fprintf(&b, "- Origin: %s\n", pmOrigin(rec))
	fmt.Fprintf(&b, "- Started: %s\n", changeStamp(n.StartedAt))
	if n.ResolvedAt != nil {
		fmt.Fprintf(&b, "- Resolved: %s (%s)\n", changeStamp(*n.ResolvedAt), rdSpan(int64(n.DurationSec+0.5)))
	} else {
		b.WriteString("- Resolved: not resolved\n")
	}
	fmt.Fprintf(&b, "- Raised by: %s\n", blankOr(n.Operator, "not recorded"))
	if n.TriggerContext != "" {
		fmt.Fprintf(&b, "- Trigger: %s\n", pmClip(n.TriggerContext, 200))
	}

	// 2. Timeline: the chapters in the order they ran, then the events that carry a time.
	b.WriteString("\n## Timeline\n\n")
	for _, h := range pmHops(n) {
		ran := ""
		if v := in.Ran[h.Playbook]; v != "" {
			ran = " version " + v
		}
		line := fmt.Sprintf("- %s: %s%s (run %s)", h.Label, blankOr(h.Playbook, "no playbook recorded"), ran, blankOr(h.RunID, "none"))
		if h.Outcome != "" {
			line += ", " + h.Outcome
		}
		if h.Steps > 0 {
			line += fmt.Sprintf(", %d step(s)", h.Steps)
		}
		if s := usageShort(h.Usage); s != "" {
			line += ", ran on " + s
		}
		b.WriteString(line + "\n")
	}
	type event struct {
		At   time.Time
		Text string
	}
	events := []event{{n.StartedAt, "detected"}}
	if g := n.Gate; g != nil {
		text := "the gate " + blankOr(g.Resolution, "was acknowledged")
		if g.ApprovedBy != "" {
			text += " by " + g.ApprovedBy
		}
		if g.Reason != "" {
			text += ": " + pmClip(g.Reason, 160)
		}
		events = append(events, event{g.AcknowledgedAt, text})
	}
	for _, d := range n.RecoveryDecisions {
		text := fmt.Sprintf("recovery decision, %s stage: %s", d.Decision.Stage, d.Decision.Decision)
		if d.Decision.DecidedBy != "" {
			text += " by " + d.Decision.DecidedBy
		}
		if d.Decision.Reason != "" {
			text += " (" + pmClip(d.Decision.Reason, 120) + ")"
		}
		events = append(events, event{d.At, text})
	}
	if n.ResolvedAt != nil {
		events = append(events, event{*n.ResolvedAt, "resolved"})
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].At.Before(events[j].At) })
	b.WriteString("\n")
	for _, e := range events {
		fmt.Fprintf(&b, "- %s  %s\n", changeStamp(e.At), e.Text)
	}

	// 3. Diagnosis.
	b.WriteString("\n## Diagnosis\n\n")
	shown := false
	for _, h := range pmHops(n) {
		var rows []string
		if h.Report != nil {
			for _, hy := range h.Report.Hypotheses {
				switch {
				case hy.IsPrimary:
					rows = append(rows, fmt.Sprintf("Root cause (confidence %.0f%%): %s", hy.Confidence*100, pmClip(hy.Text, 240)))
					if hy.Evidence != "" {
						rows = append(rows, "Evidence quoted: "+pmClip(hy.Evidence, 200))
					}
				default:
					reason := ""
					if hy.RejectedReason != "" {
						reason = " (rejected: " + pmClip(hy.RejectedReason, 120) + ")"
					}
					rows = append(rows, fmt.Sprintf("Considered: %s%s", pmClip(hy.Text, 200), reason))
				}
			}
		}
		for _, l := range h.V.lines() {
			rows = append(rows, l)
		}
		if len(rows) == 0 {
			continue
		}
		shown = true
		fmt.Fprintf(&b, "**%s** (%s)\n\n", h.Label, blankOr(h.Playbook, "no playbook recorded"))
		for _, r := range rows {
			b.WriteString("- " + r + "\n")
		}
		b.WriteString("\n")
	}
	if !shown {
		b.WriteString("No diagnostic report or verification result is recorded for this incident.\n\n")
	}

	// 4. Objectives.
	b.WriteString("## Objectives\n\n")
	b.WriteString(pmObjectives(n.RecoveryDecisions))

	// 5. What changed.
	b.WriteString("\n## What changed since the class was last seen\n")
	switch {
	case in.Changes.Scope != "":
		b.WriteString(formatChangeSet(in.Changes))
	case in.GroupErr != "":
		fmt.Fprintf(&b, "\nThe earlier incidents of this class could not be read (%s), so nothing is compared. That is not the same as none having happened.\n", in.GroupErr)
		b.WriteString(pmGaps(nil))
	case in.Group == nil:
		b.WriteString("\nThis incident has no failure class on record, or has not resolved, so there is nothing to compare it with.\n")
		b.WriteString(pmGaps(nil))
	default:
		b.WriteString("\nThis is the first occurrence of its class on record, so there is nothing to compare it with.\n")
		b.WriteString(pmGaps(nil))
	}

	// 6. The same class before.
	b.WriteString("\n## The same class before\n\n")
	b.WriteString(pmSameClass(in))
	return b.String()
}

// pmGaps prints the standing gaps in the record, for a section with no change set to carry them.
func pmGaps(extra []string) string {
	gaps := append([]string{notRecordedVersion, notRecordedModel, notRecordedLive, notRecordedTarget}, extra...)
	var b strings.Builder
	b.WriteString("\nNot on record, so not shown:\n")
	for _, g := range gaps {
		b.WriteString("  - " + g + "\n")
	}
	return b.String()
}

// pmObjectives sets the recovery against the objectives in force, with the figure each line used.
func pmObjectives(ds []narrativeRecoveryDecision) string {
	if len(ds) == 0 {
		return "This incident had no recovery decision on record (it was not a restore), so there is no objective to set it against.\n"
	}
	var b strings.Builder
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
	if latest == nil {
		b.WriteString("No objective was recorded as in force when the recovery was decided.\n")
	} else {
		span := func(p *int64) string {
			if p == nil {
				return "not set"
			}
			return rdSpan(*p)
		}
		fmt.Fprintf(&b, "- In force: rto %s (%s), rpo %s (%s)\n", span(latest.RTOSeconds), blankOr(latest.RTOSource, "no source"),
			span(latest.RPOSeconds), blankOr(latest.RPOSource, "no source"))
		if latest.AvailabilitySLO != nil {
			fmt.Fprintf(&b, "- Availability objective: %g%% over the window, a downtime budget of %s\n", *latest.AvailabilitySLO, span(latest.AvailabilityBudgetSeconds))
		}
	}
	if outcome != nil {
		if outcome.IncidentSeconds != nil {
			fmt.Fprintf(&b, "- The incident ran %s when the recovery finished (this includes the wait for approval; it is the figure set against the rto)\n", rdSpan(*outcome.IncidentSeconds))
		}
		if outcome.DurationSeconds != nil {
			fmt.Fprintf(&b, "- The recovery hop took %s, outcome %s (the hop alone; it is the figure set against the plan)\n", rdSpan(*outcome.DurationSeconds), blankOr(outcome.Decision, "not recorded"))
		}
	}
	if lines := rdPlanVsActual(ds); len(lines) > 0 {
		// Kept as the vault prints it, in a block: its columns and its wrapped note are laid out
		// for a fixed-width reader, and trimming each line took that layout away.
		b.WriteString("- Plan against what happened:\n\n```\n")
		for _, l := range lines {
			b.WriteString(strings.TrimRight(l, "\n") + "\n")
		}
		b.WriteString("```\n\n")
	}
	breaches := recoveryBreaches(ds)
	if len(breaches) == 0 {
		b.WriteString("- No breach on record.\n")
	}
	for _, br := range breaches {
		b.WriteString("- Breach: " + pmBreachLine(br) + "\n")
	}
	return b.String()
}

func pmBreachLine(b recoveryBreach) string {
	switch b.Kind {
	case breachAcknowledged:
		return fmt.Sprintf("the %s objective stood in the way and was acknowledged at the gate", b.Objective)
	case breachRTO:
		return fmt.Sprintf("incident time %s against an rto of %s", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds))
	case breachPlan:
		return fmt.Sprintf("the recovery hop took %s against the %s its plan assumed (%s)", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds), rdBasisText(b.Basis))
	}
	return b.Kind
}

// pmSameClass says how often the class was seen and how this one compared, or that there is
// too little to say. It never draws a comparison from fewer than recurrenceMinSeen.
func pmSameClass(in postmortemInput) string {
	g := in.Group
	if in.GroupErr != "" {
		return "The earlier incidents could not be read: " + in.GroupErr + ".\n"
	}
	if g == nil {
		return "No failure class on record for this incident, or it has not resolved: no comparison.\n"
	}
	rec := in.N.IncidentRecord
	pos, this := 0, occurrence{}
	for i, o := range g.Occurrences {
		if rec != nil && (o.RunID == rec.EntryRunID || o.IncidentID == rec.IncidentID) {
			pos, this = i+1, o
		}
	}
	if pos == 0 {
		return "This incident is not among the resolved incidents of its class, so it is not compared.\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Seen %d time(s) as %q on this database; this is number %d.\n", len(g.Occurrences), g.Attribution, pos)
	if len(g.Occurrences) < recurrenceMinSeen {
		fmt.Fprintf(&b, "Fewer than %d occurrences: no comparison is drawn, because a trend from so few is a coincidence that can be narrated.\n", recurrenceMinSeen)
		return b.String()
	}
	var earlier []float64
	for _, o := range g.Occurrences[:pos-1] {
		earlier = append(earlier, float64(o.WorkSeconds))
	}
	if len(earlier) == 0 {
		fmt.Fprintf(&b, "This is the first on record, so it is the baseline: %s of work (the runs added up, without the waits between them).\n", rdSpan(this.WorkSeconds))
		return b.String()
	}
	fmt.Fprintf(&b, "Work time (the runs added up, without the waits): this one %s; %s, median %s.\n",
		rdSpan(this.WorkSeconds), earlierRuns(len(earlier)), rdSpan(int64(median(earlier)+0.5)))
	fmt.Fprintf(&b, "Across the class the loop's verdict is %q.\n", strings.ReplaceAll(g.Verdict, "_", " "))
	return b.String()
}

// postmortemTail is the last two sections: what is proposed from the breaches, and what only a
// person can write.
func postmortemTail(in postmortemInput, breaches []recoveryBreach) string {
	var b strings.Builder
	b.WriteString("\n## Follow-ups proposed\n\n")
	rec := in.N.IncidentRecord
	if len(breaches) == 0 {
		b.WriteString("No recorded breach, so no note is proposed.\n")
	} else {
		target, run := "", in.N.IncidentID
		if rec != nil {
			target, run = rec.TargetKey, blankOr(rec.EntryRunID, run)
		}
		if series := noteSeries(in.N); series != "" {
			fmt.Fprintf(&b, "These are filed under %s, the series that carried out the recovery: a note is built into a version of the series it is on.\n\n", series)
		}
		filed := 0
		var ids []string
		for _, br := range breaches {
			fmt.Fprintf(&b, "- %s\n", breachNoteText(br, target, run))
			if id := in.Filed[br.Key()]; id != "" {
				fmt.Fprintf(&b, "  Already filed as %s.\n", id)
				filed++
				ids = append(ids, id)
			}
		}
		switch {
		case filed == len(breaches) && len(in.Awaiting) > 0:
			// Said on the first real run, where the notes were filed and the report still read
			// "Nothing above is filed". Every note still waiting is named: with two filed, the
			// hint once offered the first only.
			b.WriteString("\nAll of the above are filed as site notes. A proposed one changes nothing until a person with the dba_lead role confirms it:\n")
			for _, id := range in.Awaiting {
				fmt.Fprintf(&b, "  faulttest vault note confirm %s --operator <a dba_lead>\n", id)
			}
		case filed == len(breaches):
			b.WriteString("\nAll of the above are filed as site notes. None is waiting for a confirmation (each was confirmed or retired).\n")
		case filed > 0:
			fmt.Fprintf(&b, "\n%d of the %d above are filed. To file the rest as proposed site notes under your name, for a person with the dba_lead role to confirm:\n", filed, len(breaches))
			fmt.Fprintf(&b, "  faulttest vault postmortem %s --file-notes --operator <you>\n", run)
		default:
			b.WriteString("\nNothing above is filed. To file them as proposed site notes under your name, for a person with the dba_lead role to confirm:\n")
			fmt.Fprintf(&b, "  faulttest vault postmortem %s --file-notes --operator <you>\n", run)
		}
		b.WriteString("A note is advice the agent weighs. A path that must never be taken belongs in policy, where a model's memory is not what holds it.\n")
	}
	if len(in.Lessons) > 0 {
		b.WriteString("\nLessons people recorded from this incident, in their own words:\n\n")
		for _, n := range in.Lessons {
			text := n.Text
			if n.Redacted() {
				text = "[text removed]"
			}
			fmt.Fprintf(&b, "- %s (%s, by %s, on %s): %s\n", n.NoteID, n.Status, n.CreatedBy, n.SeriesID, pmClip(text, 400))
		}
		for _, n := range in.Lessons {
			if n.Status == audit.NoteProposed {
				fmt.Fprintf(&b, "\nA proposed lesson waits for a person with the dba_lead role:\n  faulttest vault note confirm %s --operator <a dba_lead>\n", n.NoteID)
			}
		}
	}
	run := in.N.IncidentID
	if rec != nil {
		run = blankOr(rec.EntryRunID, run)
	}
	if c := in.Closure; c != nil {
		fmt.Fprintf(&b, "\nClosed: %s by %s on %s: %s\n", c.Kind, c.ClosedBy, changeStamp(c.At), c.Reason)
		if c.Ref != "" {
			fmt.Fprintf(&b, "  ref: %s\n", c.Ref)
		}
		if c.Owner != "" {
			fmt.Fprintf(&b, "  owner: %s\n", c.Owner)
		}
	} else if len(breaches) > 0 && len(in.Lessons) == 0 {
		// Not offered once a person has recorded a lesson: it would no longer be "without one".
		fmt.Fprintf(&b, "\nTo close it without a lesson, as a decision with a name and a reason:\n  faulttest vault postmortem close %s --kind policy|accepted --reason \"...\" --operator <you>\n", run)
	}
	b.WriteString("\n## For a person to write\n\n")
	b.WriteString("None of this is recorded anywhere until you file it. What you write below is the knowledge; the figures above are only the evidence.\n\n")
	b.WriteString("- Impact on the business:\n- Contributing factors:\n- What went well:\n- What to change, and who owns it:\n\n")
	fmt.Fprintf(&b, "To record what you now know, as a proposed note a dba_lead can confirm:\n  faulttest vault postmortem %s --lesson \"<what we now know>\" --operator <you>\n", run)
	b.WriteString("(One thing a system should know, not a document. A lesson about the diagnosis belongs on the triage series: add --series.)\n")
	return b.String()
}

// buildPostmortem assembles the report. hypothesis is the optional, labelled section (empty when
// not asked for) and goes after the recorded sections it is about.
func buildPostmortem(in postmortemInput, hypothesis string) (string, []recoveryBreach) {
	breaches := recoveryBreaches(in.N.RecoveryDecisions)
	out := postmortemHead(in)
	if hypothesis != "" {
		out += "\n## Hypothesis\n" + hypothesis
	}
	out += postmortemTail(in, breaches)
	return out, breaches
}
