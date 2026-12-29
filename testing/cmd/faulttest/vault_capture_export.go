package main

// `faulttest vault capture export` (Phase A, item 4): an approved capture as an entry for a customer's catalog file, with its OWN
// fault id. Why its own id: stability certs and every other result are keyed by fault id, and a replay of a capture that ran under
// the catalog fault's id would write into that fault's history and mix with it.
//
// What is exported is a COPY of the catalog fault the capture is based on, with a new id, a name and description that say where it
// came from, and a `captured:` block (faultlib.CapturedFrom) holding the provenance and what a replay is judged by. Nothing about
// how it runs changes: its inject and teardown are the base fault's, byte for byte. That is checked here, before anything is
// written, because those scripts run against infrastructure and a lossy export would change what runs without a sign.

import (
	"bytes"
	"fmt"
	"time"

	"gopkg.in/yaml.v3"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// capturedFaultPrefix starts the id of every fault made from a capture, so that one is recognisable as such by its id alone.
const capturedFaultPrefix = "captured-"

// capturedFaultID is the id the fault made from a capture has.
func capturedFaultID(captureID string) string { return capturedFaultPrefix + captureID }

// exportableFault says why a capture cannot be exported, or "" when it can. Only an approved capture is: a person decided it is the
// shape of the incident, and the audit trail has the decision.
func exportableFault(c audit.CapturedFault) string {
	switch c.Status {
	case audit.CaptureApproved:
		return ""
	case audit.CaptureProposed:
		return fmt.Sprintf("%s is only proposed: a dba_lead decides it first (faulttest vault capture approve %s)", c.CaptureID, c.CaptureID)
	case audit.CaptureRejected:
		return fmt.Sprintf("%s was rejected (%s): a rejected capture is not a fault to run", c.CaptureID, blankOr(c.ReviewNote, "no reason recorded"))
	case audit.CaptureNoMatch:
		return fmt.Sprintf("%s matched no catalog fault (%s): there is nothing to copy", c.CaptureID, c.Reason)
	case audit.CaptureNotReproducible:
		return fmt.Sprintf("%s was declared not reproducible (%s): there is nothing to run", c.CaptureID, c.Reason)
	}
	return fmt.Sprintf("%s has status %q", c.CaptureID, c.Status)
}

// findFault returns the catalog fault with an id.
func findFault(cat *faultlib.Catalog, id string) (faultlib.Failure, bool) {
	if cat != nil {
		for _, f := range cat.Failures {
			if f.ID == id {
				return f, true
			}
		}
	}
	return faultlib.Failure{}, false
}

// buildCapturedFault makes the fault of an approved capture: a copy of the fault it is based on, with its own id and its provenance.
func buildCapturedFault(c audit.CapturedFault, cat *faultlib.Catalog) (faultlib.Failure, error) {
	if why := exportableFault(c); why != "" {
		return faultlib.Failure{}, fmt.Errorf("%s", why)
	}
	base, ok := findFault(cat, c.BasedOn)
	if !ok {
		return faultlib.Failure{}, fmt.Errorf("%s is based on %q, which is not in the catalog loaded here: if it is in your own catalog file, give it with --catalog", c.CaptureID, c.BasedOn)
	}
	f := base // a copy of the struct: only its own top-level fields are set below, and what it shares with the base is not touched
	f.ID = capturedFaultID(c.CaptureID)
	f.Name = fmt.Sprintf("Captured (%s): %s", c.CaptureID, base.Name)
	f.Description = fmt.Sprintf("Made from incident %s (entry run %s) on %s, as a copy of the catalog fault %s, approved by %s. It runs exactly as that fault does.\n\n%s",
		blankOr(c.IncidentID, "(no incident record)"), c.EntryRunID, blankOr(c.TargetKey, "an unrecorded database"), base.ID, blankOr(c.ReviewedBy, "(unrecorded)"), base.Description)
	prov := &faultlib.CapturedFrom{
		CaptureID: c.CaptureID, IncidentID: c.IncidentID, EntryRunID: c.EntryRunID, BasedOn: base.ID, MatchBasis: c.MatchBasis,
		TargetKey: c.TargetKey, Attribution: c.Attribution, ApprovedBy: c.ReviewedBy, ApprovedAt: c.ReviewedAt.UTC().Format(time.RFC3339),
		ReviewNote: c.ReviewNote, AuditEventID: c.AuditEventID, Criteria: []faultlib.CapturedCriterion{},
	}
	if len(c.Parameters) > 0 {
		prov.Parameters = map[string]string{}
		for k, v := range c.Parameters {
			prov.Parameters[k] = v
		}
	}
	for _, cr := range c.Criteria {
		prov.Criteria = append(prov.Criteria, faultlib.CapturedCriterion{Kind: cr.Kind, Source: cr.Source, Text: cr.Text})
	}
	f.Captured = prov
	return f, nil
}

// renderCapturedCatalog writes the fault as a catalog file, and checks the file BEFORE it is given to anyone: that it loads as a
// catalog, and that the fault in it runs exactly as the fault it was copied from (the code it runs, what it checks, what it asks).
func renderCapturedCatalog(f, base faultlib.Failure) ([]byte, error) {
	var body bytes.Buffer
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(faultlib.Catalog{Version: "1", Failures: []faultlib.Failure{f}}); err != nil {
		return nil, fmt.Errorf("could not write the fault as YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	loaded, err := faultlib.LoadCatalogFromBytes(body.Bytes(), "custom")
	if err != nil || len(loaded.Failures) != 1 {
		return nil, fmt.Errorf("the exported fault does not load as a catalog (%v): nothing was written", err)
	}
	if err := sameAsBase(loaded.Failures[0], base); err != nil {
		return nil, err
	}
	header := fmt.Sprintf("# Made by `faulttest vault capture export` from capture %s. It is a copy of the catalog fault %s with its own id, so that results\n"+
		"# for it are its own. How it runs is unchanged: its scripts are the same, and are found the same way (a `script:` is a path under the\n"+
		"# testing directory). The `captured:` block says where it came from and what a replay is judged by. Use it with:\n"+
		"#   faulttest run --catalog <this file> --ids %s    (on a verified clone: it changes what it runs on)\n", f.Captured.CaptureID, base.ID, f.ID)
	return append([]byte(header), body.Bytes()...), nil
}

// sameAsBase checks that a fault read back from the exported file runs exactly as the base: everything but the identity (id, name,
// description) and the provenance is the same. The comparison is of the YAML each marshals to, which treats an absent list and an
// empty one alike, and every field that is code, a check or a prompt is also compared as the string it is.
func sameAsBase(got, base faultlib.Failure) error {
	// An ordered list, so that the first difference reported is always the same one.
	for _, c := range []struct{ name, got, want string }{
		{"inject script (inline)", got.Inject.ScriptInline, base.Inject.ScriptInline},
		{"inject script (file)", got.Inject.Script, base.Inject.Script},
		{"teardown script (inline)", got.Teardown.ScriptInline, base.Teardown.ScriptInline},
		{"teardown script (file)", got.Teardown.Script, base.Teardown.Script},
		{"external inject (inline)", got.ExternalInject.ScriptInline, base.ExternalInject.ScriptInline},
		{"external teardown (inline)", got.ExternalTeardown.ScriptInline, base.ExternalTeardown.ScriptInline},
		{"prompt", got.Prompt, base.Prompt},
		{"recovery check (verify_sql)", got.Remediation.VerifySQL, base.Remediation.VerifySQL},
		{"recovery check (verify_exec)", got.Remediation.VerifyExec, base.Remediation.VerifyExec},
		{"what must survive (preserve_sql)", got.Remediation.PreserveSQL, base.Remediation.PreserveSQL},
		{"remediation playbook", got.Remediation.PlaybookID, base.Remediation.PlaybookID},
		{"diagnosis series", got.DiagnosisPlaybookSeriesID, base.DiagnosisPlaybookSeriesID},
		{"impact", got.Impact, base.Impact},
		{"expected diagnosis", got.Evaluation.ExpectedDiagnosis.Category, base.Evaluation.ExpectedDiagnosis.Category},
	} {
		if c.got != c.want {
			return fmt.Errorf("the exported fault is not faithful to %s: its %s differs. Nothing was written, because these run against infrastructure", base.ID, c.name)
		}
	}
	a, b := got, base
	for _, f := range []*faultlib.Failure{&a, &b} {
		f.ID, f.Name, f.Description, f.Captured, f.Source = "", "", "", nil, ""
	}
	ya, errA := yaml.Marshal(a)
	yb, errB := yaml.Marshal(b)
	if errA != nil || errB != nil || !bytes.Equal(ya, yb) {
		return fmt.Errorf("the exported fault is not faithful to %s: it does not read back the same. Nothing was written, because these run against infrastructure", base.ID)
	}
	return nil
}

// exportCaptured is the whole of the export: the capture, the catalog it is based on, and the file's bytes.
func exportCaptured(c audit.CapturedFault, cat *faultlib.Catalog) (faultlib.Failure, []byte, error) {
	f, err := buildCapturedFault(c, cat)
	if err != nil {
		return faultlib.Failure{}, nil, err
	}
	base, _ := findFault(cat, c.BasedOn)
	out, err := renderCapturedCatalog(f, base)
	if err != nil {
		return faultlib.Failure{}, nil, err
	}
	return f, out, nil
}
