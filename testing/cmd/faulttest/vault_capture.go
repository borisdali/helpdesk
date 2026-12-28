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
	Basis                              string // audit.CaptureMatchSeries or CaptureMatchSeriesClass; "" for a conflict
	CertClass                          string // the class the fault is certified to produce, "" when no cert says
	Conflict                           bool   // the fault cannot be a replay of this incident: Why says why
	Why                                string // for a conflict: what rules the fault out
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
	classes := certClasses(certs)
	attribution = strings.TrimSpace(attribution)
	known := attribution != "" && !strings.EqualFold(attribution, "UNKNOWN")
	targetType := recoveryTargetType(recoveryTarget)
	var out []captureCandidate
	for _, f := range cat.Failures {
		if f.DiagnosisPlaybookSeriesID != series {
			continue
		}
		cand := captureCandidate{FaultID: f.ID, FaultName: f.Name, Impact: f.EffectiveImpact(), Source: f.Source, CertClass: classes[f.ID]}
		switch {
		case targetType != "" && f.PITR != nil && f.PITR.Type() != targetType:
			cand.Conflict = true
			cand.Why = fmt.Sprintf("it restores to a %s target and this incident was recovered to a %s one", f.PITR.Type(), targetType)
		case known && cand.CertClass != "" && strings.EqualFold(cand.CertClass, attribution):
			cand.Basis = audit.CaptureMatchSeriesClass
		case known && cand.CertClass != "":
			cand.Conflict = true
			cand.Why = fmt.Sprintf("it is certified to produce %q and this incident was %q", cand.CertClass, attribution)
		default:
			cand.Basis = audit.CaptureMatchSeries
		}
		out = append(out, cand)
	}
	rank := func(c captureCandidate) int {
		switch {
		case c.Conflict:
			return 2
		case c.Basis == audit.CaptureMatchSeriesClass:
			return 0
		}
		return 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		if ri, rj := rank(out[i]), rank(out[j]); ri != rj {
			return ri < rj
		}
		return out[i].FaultID < out[j].FaultID // a stable choice among equals
	})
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

// buildCapture builds the capture of an incident. notReproducible, when not empty, is a person's statement that the failure cannot
// be reproduced and why: the capture is kept as that, and no match is made.
func buildCapture(n *incidentNarrative, cat *faultlib.Catalog, certs []audit.FaultStabilityCert, notReproducible string, now time.Time) (*captureResult, error) {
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
	cands := matchCatalog(n.Triage.Playbook, c.Attribution, params["recovery_target"], cat, certs)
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
			c.Reason = fmt.Sprintf("no catalog fault names the entry series %s as its diagnosis playbook", blankOr(n.Triage.Playbook, "(none recorded)"))
		default:
			var parts []string
			for _, cd := range cands {
				parts = append(parts, cd.FaultID+": "+cd.Why)
			}
			c.Reason = fmt.Sprintf("every catalog fault of series %s is ruled out: %s", n.Triage.Playbook, strings.Join(parts, "; "))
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
	if best.Basis == audit.CaptureMatchSeries {
		switch {
		case c.Attribution == "" || strings.EqualFold(c.Attribution, "UNKNOWN"):
			res.Notes = append(res.Notes, "matched on the entry series only: the incident has no root-cause class to compare")
		case best.CertClass == "":
			res.Notes = append(res.Notes, fmt.Sprintf("matched on the entry series only: no cert says what class %s produces, so the incident's class %q could not be compared", best.FaultID, c.Attribution))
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
