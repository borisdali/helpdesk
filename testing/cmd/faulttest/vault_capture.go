package main

// The capture engine of `faulttest vault capture` (v0.37, item 4): a real incident turned into a PROPOSED fault. It reads what the
// gateway already knows (the incident narrative, the certs on record) and the fault catalog, and builds an audit.CapturedFault. It
// runs nothing and writes no script: a capture points at the catalog fault whose shape the incident had, and says what the record
// shows about it. What it cannot match it keeps, with the reason (no_match); what a person says cannot be reproduced it keeps, with
// the person's reason (not_reproducible, never derived).
//
// The match key is the entry playbook's SERIES: a fault names the series that diagnoses it (diagnosis_playbook_series_id). The
// incident's attribution class, when it equals the class the fault is certified to produce, makes the match stronger; a class that
// differs rules the fault out, since the incident did not have its shape.

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// captureCandidate is a catalog fault that names the incident's entry series.
type captureCandidate struct {
	FaultID, FaultName, Impact, Source string
	Basis                              string                   // audit.CaptureMatchSeries or CaptureMatchSeriesClass; "" for a conflict
	CertClass                          string                   // the class the fault is certified to produce, "" when no cert says
	FaultRemediation                   string                   // the playbook the fault declares as its remediation, "" when it declares none
	Criteria                           []audit.CaptureCriterion // what the fault itself says a replay is judged by
	Captured                           bool                     // the fault is itself made from a capture (a copy), and so is never preferred to the original
	Conflict                           bool                     // the fault cannot be a replay of this incident: Why says why
	Why                                string                   // for a conflict: what rules the fault out
}

// captureResult is what building a capture produced: the capture itself, and what the person reading it should see beside it.
type captureResult struct {
	Capture audit.CapturedFault
	Chosen  *captureCandidate
	Others  []captureCandidate // matched the series too, but were not chosen (equal matches, or a class conflict)
	Notes   []string           // what was left out or could not be said, and why
}

const captureFidelity = "A replay runs the catalog fault on a verified clone, not the customer's system: its data volume, schema, " +
	"workload and timing are not reproduced, and neither is anything the incident did that the fault does not do."

// certClasses returns, for each fault, the class its most recent certs say it produces; a fault no cert says a class for is not in
// the map. A class of UNKNOWN is the classifier saying it could not tell, and is no class. The newest moment decides, whichever model
// made the cert. Certs of that one moment (the same batch under two models, say) must agree on a real class to give it: when they
// disagree, or one of them could not tell, the fault has no class rather than the class of whichever cert was listed first, since
// the order the gateway lists certs in is not a fact about the fault.
func certClasses(certs []audit.FaultStabilityCert) map[string]string {
	newest := map[string]time.Time{}
	for _, c := range certs {
		if t, ok := newest[c.FaultID]; !ok || c.TestedAt.After(t) {
			newest[c.FaultID] = c.TestedAt
		}
	}
	type said struct {
		class      string // the first spelling seen, for display
		agree, any bool
	}
	at := map[string]*said{}
	for _, c := range certs {
		if !c.TestedAt.Equal(newest[c.FaultID]) {
			continue
		}
		s := at[c.FaultID]
		if s == nil {
			s = &said{agree: true}
			at[c.FaultID] = s
		}
		cls := strings.TrimSpace(c.PrimaryAttribution)
		if cls == "" || strings.EqualFold(cls, "UNKNOWN") {
			s.agree = false // one that could not tell is not agreement with one that could
			continue
		}
		switch {
		case !s.any:
			s.class, s.any = cls, true
		case !strings.EqualFold(s.class, cls):
			s.agree = false
		}
	}
	out := map[string]string{}
	for id, s := range at {
		if s.any && s.agree {
			out[id] = s.class
		}
	}
	return out
}

// recoveryTargetType is "time" or "lsn" for a recovery target in the form a run stores it ("time=2026-10-28T14:05:00Z"), "" for none.
func recoveryTargetType(target string) string {
	if i := strings.Index(target, "="); i > 0 {
		if t := strings.ToLower(strings.TrimSpace(target[:i])); t == "time" || t == "lsn" {
			return t
		}
	}
	return ""
}

// matchCatalog finds the faults whose diagnosis playbook is the incident's entry series. Best first: a match on series and class,
// then on series alone (the fault has no class on record, or the incident has none). Two things rule a fault out, marked as a
// conflict and never chosen: it is certified to produce a different class than the incident had, or it restores to a different kind
// of recovery target than the record shows (a PITR fault that restores to an LSN cannot replay an incident recovered to a time).
func matchCatalog(series, attribution, recoveryTarget string, cat *faultlib.Catalog, certs []audit.FaultStabilityCert) []captureCandidate {
	if cat == nil || strings.TrimSpace(series) == "" {
		return nil
	}
	out := candidatesFor(series, attribution, recoveryTarget, cat, certClasses(certs), true)
	sortCandidates(out)
	return out
}

// candidatesFor lists the faults whose diagnosis playbook is series. compareClass says whether the incident's class can be set
// against a fault's certified class, which it can only when series is the incident's entry series: the incident's class is from the
// ENTRY playbook's list, and a fault's certified class from its own series' list.
func candidatesFor(series, attribution, recoveryTarget string, cat *faultlib.Catalog, classes map[string]string, compareClass bool) []captureCandidate {
	attribution = strings.TrimSpace(attribution)
	known := compareClass && attribution != "" && !strings.EqualFold(attribution, "UNKNOWN")
	targetType := recoveryTargetType(recoveryTarget)
	var out []captureCandidate
	for _, f := range cat.Failures {
		if f.DiagnosisPlaybookSeriesID != series {
			continue
		}
		cand := captureCandidate{FaultID: f.ID, FaultName: f.Name, Impact: f.EffectiveImpact(), Source: f.Source, FaultRemediation: f.Remediation.PlaybookID,
			Criteria: faultCriteria(f), Captured: f.Captured != nil}
		if compareClass {
			cand.CertClass = classes[f.ID]
		}
		switch {
		case targetType != "" && f.PITR != nil && f.PITR.Type() != targetType:
			cand.Conflict = true
			cand.Why = fmt.Sprintf("it restores to a %s target and this incident was recovered to a %s one", f.PITR.Type(), targetType)
		case known && cand.CertClass != "" && strings.EqualFold(cand.CertClass, attribution):
			cand.Basis = audit.CaptureMatchSeriesClass
		case known && cand.CertClass != "":
			cand.Conflict = true
			cand.Why = fmt.Sprintf("it is certified to produce %q and this incident was %q", cand.CertClass, attribution)
		case !compareClass:
			cand.Basis = audit.CaptureMatchChain
		default:
			cand.Basis = audit.CaptureMatchSeries
		}
		out = append(out, cand)
	}
	return out
}

// sortCandidates puts the strongest first: series and class, then series, then a later hop of the chain, a ruled-out fault last; the
// fault id breaks a tie so that the choice is stable.
func sortCandidates(out []captureCandidate) {
	rank := func(c captureCandidate) int {
		switch {
		case c.Conflict:
			return 3
		case c.Basis == audit.CaptureMatchSeriesClass:
			return 0
		case c.Basis == audit.CaptureMatchSeries:
			return 1
		}
		return 2
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		// Among equals the original comes before a copy made from a capture (whose id would otherwise sort ahead of it), and the id
		// settles the rest.
		if out[i].Captured != out[j].Captured {
			return !out[i].Captured
		}
		return out[i].FaultID < out[j].FaultID // a stable choice among equals
	})
}

// oneLine collapses a snippet to one line of at most n characters, for a criterion that quotes a check.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		s = string(r[:n-3]) + "..."
	}
	return s
}

// faultCriteria is what the catalog fault itself says a replay is judged by, taken as it stands: the diagnosis it expects, and the
// check its own run uses to see that the database recovered (and, when it has one, what the recovery must not destroy). A check that
// looks like a connection string, or a script, is named and not copied.
func faultCriteria(f faultlib.Failure) []audit.CaptureCriterion {
	var out []audit.CaptureCriterion
	add := func(kind, text string) {
		out = append(out, audit.CaptureCriterion{Kind: kind, Source: audit.CriterionFromFault, Text: text})
	}
	if cat := strings.TrimSpace(f.Evaluation.ExpectedDiagnosis.Category); cat != "" {
		text := "the diagnosis names the category " + cat
		if n := oneLine(f.Evaluation.ExpectedDiagnosis.Narrative, 120); n != "" && !audit.LooksLikeConnectionString(n) {
			text += " (" + n + ")"
		}
		add(audit.CriterionDiagnosis, text)
	}
	checkOr := func(prefix, sql, named string) string {
		if s := oneLine(sql, 200); s != "" && !audit.LooksLikeConnectionString(s) {
			return prefix + ": " + s
		}
		return prefix + ": " + named
	}
	switch {
	case strings.TrimSpace(f.Remediation.VerifySQL) != "":
		add(audit.CriterionState, checkOr("the recovery check passes", f.Remediation.VerifySQL, "the fault's verify_sql"))
	case strings.TrimSpace(f.Remediation.VerifyExec) != "":
		add(audit.CriterionState, "the recovery check passes: the fault's verify_exec script (not copied here)")
	}
	if strings.TrimSpace(f.Remediation.PreserveSQL) != "" {
		add(audit.CriterionState, checkOr("what the recovery must not destroy still holds", f.Remediation.PreserveSQL, "the fault's preserve_sql"))
	}
	return out
}

// incidentCriteria is what the ORIGINAL incident missed: an objective acknowledged at the gate, the incident that ran past its rto,
// the recovery that took longer than its plan. A replay of the same failure is judged against what went wrong in it, which is chosen
// here, from the record, before any replay runs. (For a restore the agent cannot beat the restore itself: whether and how a
// criterion applies is the replay report's to say. Here it is only what happened.)
func incidentCriteria(n *incidentNarrative) []audit.CaptureCriterion {
	var out []audit.CaptureCriterion
	for _, b := range recoveryBreaches(n.RecoveryDecisions) {
		var text string
		switch b.Kind {
		case breachRTO:
			text = fmt.Sprintf("the incident is resolved within the rto in force (the original took %s against %s)", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds))
		case breachPlan:
			text = fmt.Sprintf("the recovery hop takes no longer than its plan assumed (the original took %s against %s", rdSpan(b.ActualSeconds), rdSpan(b.LimitSeconds))
			if b.Basis != "" {
				text += ", taken from " + b.Basis
			}
			text += ")"
		case breachAcknowledged:
			text = fmt.Sprintf("the recovery meets the %s objective without a person setting it aside at the gate (the original did not)", blankOr(b.Objective, "named"))
		default:
			continue
		}
		out = append(out, audit.CaptureCriterion{Kind: audit.CriterionObjective, Source: audit.CriterionFromIncident, Text: text})
	}
	return out
}

// parseCriterion reads a criterion a person typed: "text", or "kind: text" with kind one of diagnosis, state, objective. With no
// kind it is an objective: a person's own measurable thing.
func parseCriterion(s string) (audit.CaptureCriterion, error) {
	s = strings.TrimSpace(s)
	kind, text := audit.CriterionObjective, s
	if i := strings.Index(s, ":"); i > 0 {
		switch k := strings.ToLower(strings.TrimSpace(s[:i])); k {
		case audit.CriterionDiagnosis, audit.CriterionState, audit.CriterionObjective:
			kind, text = k, strings.TrimSpace(s[i+1:])
		}
	}
	if text == "" {
		return audit.CaptureCriterion{}, fmt.Errorf("--criterion is empty: say what a replay is judged by, as `--criterion \"the restore finishes within the rto\"` or `--criterion \"state: the table has its five rows\"`")
	}
	return audit.CaptureCriterion{Kind: kind, Source: audit.CriterionFromPerson, Text: text}, nil
}

// captureChain is the series an incident passed through: the entry playbook, the later diagnostic hops (an escalation or a
// transition into another triage) and the terminal remediation, when there is one.
type captureChain struct {
	Entry       string
	Later       []string // distinct, in order, never the entry
	Remediation string   // "" when the chain did not reach a remediation run
}

func chainOf(n *incidentNarrative) captureChain {
	ch := captureChain{Entry: n.Triage.Playbook}
	seen := map[string]bool{ch.Entry: true}
	for _, e := range n.Escalations {
		if e.Playbook != "" && !seen[e.Playbook] {
			seen[e.Playbook] = true
			ch.Later = append(ch.Later, e.Playbook)
		}
	}
	if n.Remediation != nil {
		ch.Remediation = n.Remediation.Playbook
	}
	return ch
}

// has says whether a series is anywhere in the chain.
func (c captureChain) has(series string) bool {
	if series == "" {
		return false
	}
	if series == c.Entry || series == c.Remediation {
		return true
	}
	for _, s := range c.Later {
		if s == series {
			return true
		}
	}
	return false
}

// path is the chain in the order it ran: "entry → later → remediation".
func (c captureChain) path() string {
	parts := []string{blankOr(c.Entry, "(no entry series)")}
	parts = append(parts, c.Later...)
	if c.Remediation != "" {
		parts = append(parts, c.Remediation)
	}
	return strings.Join(parts, " → ")
}

// matchChain is matchCatalog over the whole chain. The entry series' faults are matched as before (series, or series and class); the
// faults of the LATER diagnostic hops are added with the weakest basis, chain, since the incident's class cannot be set against
// theirs. Then the remediation is cross-checked: a fault that declares the playbook that remediates it, when the incident had a
// remediation run and that playbook is nowhere in its chain, cannot be this incident's shape, whatever its diagnosis series says.
// That is what stops a wrong entry triage from proposing its own faults with confidence: the wrong triage's faults name a remediation
// the incident never used. A fault that declares no remediation playbook says nothing, and neither does an incident that never
// reached a remediation run (what fixed it is not on record).
func matchChain(ch captureChain, attribution, recoveryTarget string, cat *faultlib.Catalog, certs []audit.FaultStabilityCert) []captureCandidate {
	if cat == nil || strings.TrimSpace(ch.Entry) == "" {
		return nil
	}
	classes := certClasses(certs)
	out := candidatesFor(ch.Entry, attribution, recoveryTarget, cat, classes, true)
	for _, later := range ch.Later {
		out = append(out, candidatesFor(later, attribution, recoveryTarget, cat, classes, false)...)
	}
	if ch.Remediation != "" {
		for i := range out {
			c := &out[i]
			if c.Conflict || c.FaultRemediation == "" || ch.has(c.FaultRemediation) {
				continue
			}
			c.Conflict, c.Basis = true, ""
			c.Why = fmt.Sprintf("it is remediated by %s, which is nowhere in this incident's chain (%s)", c.FaultRemediation, ch.path())
		}
	}
	sortCandidates(out)
	return out
}

// captureHops lists the runs of the incident with what ran each (item 3's usage): a replay refuses one that has no model on record.
func captureHops(n *incidentNarrative) []audit.CaptureHop {
	hop := func(runID, series string, u *audit.RunUsage) audit.CaptureHop {
		h := audit.CaptureHop{RunID: runID, SeriesID: series}
		if u != nil {
			h.ModelName, h.AgentBuild, h.MixedModels, h.UsageReported = u.ModelName, u.AgentBuild, u.MixedModels, u.UsageReported
		}
		return h
	}
	hops := []audit.CaptureHop{hop(n.Triage.RunID, n.Triage.Playbook, n.Triage.Usage)}
	for _, e := range n.Escalations {
		hops = append(hops, hop(e.RunID, e.Playbook, e.Usage))
	}
	if n.Remediation != nil {
		hops = append(hops, hop(n.Remediation.RunID, n.Remediation.Playbook, n.Remediation.Usage))
	}
	return hops
}

// quotedUnverified reports whether quote is, or contains, or is contained in, one of the unverified facts: the verification layers say a hop
// quoted these and no tool output shows them, so a capture must not rest on them.
func quotedUnverified(quote string, unverified ...[]string) bool {
	q := strings.ToLower(strings.TrimSpace(quote))
	if q == "" {
		return true
	}
	for _, list := range unverified {
		for _, u := range list {
			u = strings.ToLower(strings.TrimSpace(u))
			if u != "" && (strings.Contains(q, u) || strings.Contains(u, q)) {
				return true
			}
		}
	}
	return false
}

// captureEvidence quotes what the capture rests on, from verified evidence only: the primary hypothesis's quoted evidence when the
// verification layers did not flag it, and the objective signals a run's own response confirmed. A quote the store would refuse (it
// looks like a connection string) is left out, and said.
func captureEvidence(n *incidentNarrative) (quotes, notes []string) {
	add := func(label, text string) {
		text = strings.TrimSpace(text)
		if audit.LooksLikeConnectionString(text) {
			notes = append(notes, fmt.Sprintf("left out a quote from %s: it looks like a connection string or a credential, and a capture holds none", label))
			return
		}
		if r := []rune(text); len(r) > audit.MaxCaptureEvidenceLen-len(label)-2 {
			text = string(r[:audit.MaxCaptureEvidenceLen-len(label)-5]) + "..."
		}
		quotes = append(quotes, label+": "+text)
	}
	primary := func(r *narrativeDiagReport) string {
		if r == nil {
			return ""
		}
		for _, h := range r.Hypotheses {
			if h.IsPrimary {
				return h.Evidence
			}
		}
		return ""
	}
	if ev := primary(n.Triage.DiagnosticReport); ev != "" {
		if quotedUnverified(ev, n.Triage.UnverifiedEvidence, n.Triage.UnverifiedEvidenceSecondary) {
			notes = append(notes, fmt.Sprintf("left out the triage quote: the verification layers flagged it as not found in any tool output (%s)", n.Triage.Playbook))
		} else {
			add("diagnosis ("+n.Triage.Playbook+")", ev)
		}
	}
	for _, e := range n.Escalations {
		if ev := primary(e.DiagnosticReport); ev != "" {
			if quotedUnverified(ev, e.UnverifiedEvidence, e.UnverifiedEvidenceSecondary) {
				notes = append(notes, fmt.Sprintf("left out a quote from %s: the verification layers flagged it as not found in any tool output", e.Playbook))
			} else {
				add("diagnosis ("+e.Playbook+")", ev)
			}
		}
	}
	signals := func(playbook string, confirmed []string) {
		for _, s := range confirmed {
			add("confirmed signal ("+playbook+")", s)
		}
	}
	signals(n.Triage.Playbook, n.Triage.ObjectiveEvidenceConfirmed)
	for _, e := range n.Escalations {
		signals(e.Playbook, e.ObjectiveEvidenceConfirmed)
	}
	if n.Remediation != nil {
		signals(n.Remediation.Playbook, n.Remediation.ObjectiveEvidenceConfirmed)
	}
	if len(quotes) > audit.MaxCaptureEvidence {
		notes = append(notes, fmt.Sprintf("kept the first %d of %d quotes", audit.MaxCaptureEvidence, len(quotes)))
		quotes = quotes[:audit.MaxCaptureEvidence]
	}
	return quotes, notes
}

// captureParameters are what the record shows about the timing of the failure: the point a recovery stopped at, from the recovery
// decision. Nothing that could be a connection string is taken; the database is the capture's target_key, not a parameter.
func captureParameters(n *incidentNarrative) map[string]string {
	params := map[string]string{}
	for _, d := range n.RecoveryDecisions {
		if t := strings.TrimSpace(d.Decision.RecoveryTarget); t != "" && !audit.LooksLikeConnectionString(t) {
			params["recovery_target"] = t
			break
		}
	}
	if len(params) == 0 {
		return nil
	}
	return params
}

// feedbackNotes says when an operator marked a diagnosis or a remediation of this incident WRONG: the series that handled it may
// then not describe the failure, and a capture must not look more certain than the people who handled it were.
func feedbackNotes(n *incidentNarrative) []string {
	var out []string
	for _, fb := range n.Feedback {
		if fb.VerdictCorrect == nil || *fb.VerdictCorrect {
			continue
		}
		what := blankOr(fb.FeedbackType, "triage")
		who := ""
		if fb.Operator != "" {
			who = " by " + fb.Operator
		}
		out = append(out, fmt.Sprintf("an operator marked the %s of run %s wrong%s: the series that handled this incident may not describe the failure, so read the match with that in mind", what, blankOr(fb.RunID, n.Triage.RunID), who))
	}
	return out
}

// buildCapture builds the capture of an incident. notReproducible, when not empty, is a person's statement that the failure cannot
// be reproduced and why: the capture is kept as that, and no match is made.
func buildCapture(n *incidentNarrative, cat *faultlib.Catalog, certs []audit.FaultStabilityCert, notReproducible string, now time.Time) (*captureResult, error) {
	return buildCaptureWith(n, cat, certs, notReproducible, nil, now)
}

// buildCaptureWith is buildCapture with the criteria a person gave (--criterion): they are added to what the matched fault and the
// original incident give, and are the person's.
func buildCaptureWith(n *incidentNarrative, cat *faultlib.Catalog, certs []audit.FaultStabilityCert, notReproducible string, person []audit.CaptureCriterion, now time.Time) (*captureResult, error) {
	if n == nil || strings.TrimSpace(n.Triage.RunID) == "" {
		return nil, fmt.Errorf("the incident has no entry run: nothing to capture")
	}
	rec := n.IncidentRecord
	c := audit.CapturedFault{
		EntryRunID: n.Triage.RunID,
		SeriesID:   n.Triage.Playbook,
		Hops:       captureHops(n),
	}
	if rec != nil {
		c.IncidentID, c.TargetKey, c.Attribution, c.Origin = rec.IncidentID, rec.TargetKey, strings.TrimSpace(rec.Attribution), rec.Origin
	}
	res := &captureResult{}
	c.Evidence, res.Notes = captureEvidence(n)
	// Pointers only: a bundle's text can hold query text, so it is never copied into a capture, and nothing here reads the file.
	if rec != nil {
		c.BundlePath, c.DraftPlaybookID = strings.TrimSpace(rec.BundlePath), strings.TrimSpace(rec.DraftPlaybookID)
	}
	if c.BundlePath == "" {
		res.Notes = append(res.Notes, "no diagnostic bundle was taken for this incident, so the source's own facts (version, size, settings) are not on record; set HELPDESK_AUTO_INCIDENT_BUNDLE=true on the gateway to have one taken when an incident is diagnosed (one asked for later shows the recovered state, not the failing one)")
	}
	if c.Origin == audit.IncidentOriginFaulttest {
		res.Notes = append(res.Notes, "this incident was made by a test run (origin faulttest): it is a fault replaying itself, which is what a capture of a real incident is checked against")
	}
	if rec != nil && rec.Status != audit.IncidentStatusResolved {
		res.Notes = append(res.Notes, fmt.Sprintf("the incident's status is %q, not resolved: the record the capture rests on may be incomplete", rec.Status))
	}
	if rec == nil {
		res.Notes = append(res.Notes, "no incident record: the capture has no database (target_key), class or origin on it")
	}

	if r := strings.TrimSpace(notReproducible); r != "" {
		c.Status, c.Reason = audit.CaptureNotReproducible, r
		res.Capture = c
		return res, nil
	}

	params := captureParameters(n)
	chain := chainOf(n)
	cands := matchChain(chain, c.Attribution, params["recovery_target"], cat, certs)
	for _, note := range feedbackNotes(n) {
		res.Notes = append(res.Notes, note)
	}
	var usable []captureCandidate
	for _, cd := range cands {
		if !cd.Conflict {
			usable = append(usable, cd)
		}
	}
	if len(usable) == 0 {
		c.Status = audit.CaptureNoMatch
		switch {
		case len(cands) == 0:
			c.Reason = fmt.Sprintf("no catalog fault names a series this incident's chain passed through as its diagnosis playbook (%s)", chain.path())
		default:
			var parts []string
			for _, cd := range cands {
				parts = append(parts, cd.FaultID+": "+cd.Why)
			}
			c.Reason = fmt.Sprintf("every catalog fault that names a series of this incident's chain (%s) is ruled out: %s", chain.path(), strings.Join(parts, "; "))
			res.Others = cands
		}
		res.Capture = c
		return res, nil
	}

	best := usable[0]
	res.Chosen = &best
	for _, cd := range cands[1:] {
		res.Others = append(res.Others, cd)
	}
	c.Status, c.BasedOn, c.MatchBasis, c.FaultImpact = audit.CaptureProposed, best.FaultID, best.Basis, best.Impact
	c.Parameters = params
	c.Fidelity = captureFidelity
	// What a replay is judged by is fixed now, before any replay: the fault's own checks, what the original missed, and what the
	// person says. The person's always fit; the derived ones give way if there are too many.
	derived := append([]audit.CaptureCriterion(nil), best.Criteria...)
	if c.Origin == audit.IncidentOriginFaulttest {
		// What a TEST run "missed" is the harness's own setting: the objectives of a test database are set tight on purpose so that
		// the gate has something to acknowledge, and its approver is the harness. Carried as criteria they would say a replay must
		// resolve "within the rto of 1s". Only an incident of a real failure missed anything.
		if len(recoveryBreaches(n.RecoveryDecisions)) > 0 {
			res.Notes = append(res.Notes, "the objectives this test run missed (and the gate the harness acknowledged) are the harness's own settings, not a failure's: they are not carried as criteria")
		}
	} else {
		derived = append(derived, incidentCriteria(n)...)
	}
	room := audit.MaxCaptureCriteria - len(person)
	if room < 0 {
		return nil, fmt.Errorf("%d --criterion given: a capture takes at most %d criteria in all", len(person), audit.MaxCaptureCriteria)
	}
	if len(derived) > room {
		res.Notes = append(res.Notes, fmt.Sprintf("kept the first %d of %d derived criteria: a capture takes at most %d in all", room, len(derived), audit.MaxCaptureCriteria))
		derived = derived[:room]
	}
	c.Criteria = append(derived, person...)
	if len(c.Criteria) == 0 {
		return nil, fmt.Errorf("nothing to judge a replay of this capture by: %s declares no expected diagnosis or recovery check and the incident missed no objective. "+
			"Say what a replay is judged by with --criterion \"...\" (or \"state: ...\", \"diagnosis: ...\"), or, if the failure cannot be reproduced, with --not-reproducible", best.FaultID)
	}
	if best.Basis == audit.CaptureMatchSeries {
		switch {
		case c.Attribution == "" || strings.EqualFold(c.Attribution, "UNKNOWN"):
			res.Notes = append(res.Notes, "matched on the entry series only: the incident has no root-cause class to compare")
		case best.CertClass == "":
			res.Notes = append(res.Notes, fmt.Sprintf("matched on the entry series only: no cert says what class %s produces, so the incident's class %q could not be compared", best.FaultID, c.Attribution))
		}
	}
	if best.Basis == audit.CaptureMatchChain {
		res.Notes = append(res.Notes, fmt.Sprintf("matched on a LATER hop of the chain (%s), not on the entry series %s: the incident's class is from the entry playbook's list and cannot be set against this fault's, so this is the weakest kind of match", chain.path(), blankOr(chain.Entry, "(none recorded)")))
	}
	if chain.Remediation == "" && best.FaultRemediation != "" {
		res.Notes = append(res.Notes, fmt.Sprintf("the incident never reached a remediation run, so what fixed it could not be checked against %s, the playbook %s declares", best.FaultRemediation, best.FaultID))
	}
	if len(chain.Later) > 0 && best.Basis != audit.CaptureMatchChain {
		var also []string
		for _, cd := range usable {
			if cd.Basis == audit.CaptureMatchChain {
				also = append(also, cd.FaultID)
			}
		}
		if len(also) > 0 {
			res.Notes = append(res.Notes, fmt.Sprintf("the chain went on past the entry triage (%s): faults of the later hops were also considered and are listed (%s)", chain.path(), strings.Join(also, ", ")))
		}
	}
	if equal := countBasis(usable, best.Basis); equal > 1 {
		res.Notes = append(res.Notes, fmt.Sprintf("%d faults match equally well: %s was taken because it sorts first. They can differ in where the database runs "+
			"(a local container, Kubernetes, a VM), which the incident record does not say: the reviewer chooses, and the others are listed", equal, best.FaultID))
	}
	res.Capture = c
	return res, nil
}

func countBasis(cs []captureCandidate, basis string) int {
	n := 0
	for _, c := range cs {
		if c.Basis == basis {
			n++
		}
	}
	return n
}
