package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"helpdesk/internal/audit"
	"helpdesk/testing/faultlib"
)

// An approved capture as a catalog entry with its own fault id (Phase A, item 4). What matters most is what does NOT change: the
// fault's scripts, checks and prompt run against infrastructure, so the copy must run exactly as the original does.

func approvedCapture(basedOn string) audit.CapturedFault {
	return audit.CapturedFault{
		CaptureID: "cf_1a2b3c4d", IncidentID: "inc_c1", EntryRunID: "plr_c1", SeriesID: "pbs_pgbackrest_pitr_triage", TargetKey: "prod",
		Attribution: "dropped-table", Origin: "real", Status: audit.CaptureApproved, BasedOn: basedOn, MatchBasis: audit.CaptureMatchSeries, FaultImpact: "data",
		Parameters: map[string]string{"recovery_target": "time=2026-12-01T02:57:00Z"},
		Criteria: []audit.CaptureCriterion{
			{Kind: audit.CriterionDiagnosis, Source: audit.CriterionFromFault, Text: "the diagnosis names the category x"},
			{Kind: audit.CriterionObjective, Source: audit.CriterionFromIncident, Text: "the incident is resolved within the rto in force"},
			{Kind: audit.CriterionState, Source: audit.CriterionFromPerson, Text: "the orders table has five rows"},
		},
		ProposedBy: "dana@example.com", ProposedAt: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC),
		ReviewedBy: "lead@example.com", ReviewedAt: time.Date(2026, 12, 1, 4, 0, 0, 0, time.UTC), ReviewNote: "same shape as the drill", AuditEventID: "evt_9",
	}
}

func TestBuildCapturedFault_ACopyWithItsOwnIdAndItsProvenanceAndNothingElseChanged(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	base, _ := findFault(builtin, "db-pitr-dropped-table")
	before, _ := yaml.Marshal(base)
	f, err := buildCapturedFault(approvedCapture("db-pitr-dropped-table"), builtin)
	if err != nil {
		t.Fatal(err)
	}
	if f.ID != "captured-cf_1a2b3c4d" || !strings.HasPrefix(f.Name, "Captured (cf_1a2b3c4d): ") || !strings.Contains(f.Name, base.Name) {
		t.Errorf("identity = %q / %q", f.ID, f.Name)
	}
	if !strings.Contains(f.Description, "incident inc_c1 (entry run plr_c1) on prod") || !strings.Contains(f.Description, "approved by lead@example.com") ||
		!strings.HasSuffix(f.Description, base.Description) {
		t.Errorf("the description must say where it came from and then keep the base's:\n%s", f.Description)
	}
	// Everything that decides how it runs is the base's.
	if !reflect.DeepEqual(f.Inject, base.Inject) || !reflect.DeepEqual(f.Teardown, base.Teardown) || f.Prompt != base.Prompt || f.Impact != base.Impact ||
		f.DiagnosisPlaybookSeriesID != base.DiagnosisPlaybookSeriesID || !reflect.DeepEqual(f.Remediation, base.Remediation) || !reflect.DeepEqual(f.PITR, base.PITR) ||
		!reflect.DeepEqual(f.Evaluation, base.Evaluation) || f.Timeout != base.Timeout {
		t.Errorf("the copy runs differently from %s", base.ID)
	}
	p := f.Captured
	if p == nil || p.CaptureID != "cf_1a2b3c4d" || p.BasedOn != "db-pitr-dropped-table" || p.ApprovedBy != "lead@example.com" || p.ApprovedAt != "2026-12-01T04:00:00Z" ||
		p.AuditEventID != "evt_9" || p.EntryRunID != "plr_c1" || p.IncidentID != "inc_c1" || p.TargetKey != "prod" || p.ReviewNote != "same shape as the drill" ||
		p.Parameters["recovery_target"] != "time=2026-12-01T02:57:00Z" {
		t.Fatalf("provenance = %+v", p)
	}
	if len(p.Criteria) != 3 || p.Criteria[0].Source != "fault" || p.Criteria[1].Source != "incident" || p.Criteria[2].Source != "person" || p.Criteria[2].Kind != "state" {
		t.Errorf("criteria = %+v, want the three, in order, with their sources", p.Criteria)
	}
	// The catalog it was copied from is untouched: a copy that shared structure and edited it would change the original in memory.
	if after, _ := yaml.Marshal(base); !bytes.Equal(before, after) {
		t.Error("building the copy changed the catalog fault it was made from")
	}
	again, _ := findFault(builtin, "db-pitr-dropped-table")
	if again.ID != "db-pitr-dropped-table" || again.Captured != nil {
		t.Errorf("the original in the catalog is now %q (captured: %v)", again.ID, again.Captured)
	}
}

func TestBuildCapturedFault_OnlyAnApprovedCaptureWithItsFaultInTheCatalogCanBeExported(t *testing.T) {
	builtin, _ := faultlib.LoadBuiltinCatalog()
	for status, want := range map[string]string{
		audit.CaptureProposed:        "dba_lead decides it first",
		audit.CaptureRejected:        "was rejected",
		audit.CaptureNoMatch:         "matched no catalog fault",
		audit.CaptureNotReproducible: "declared not reproducible",
		"surprise":                   `has status "surprise"`,
	} {
		c := approvedCapture("db-pitr-dropped-table")
		c.Status = status
		if _, err := buildCapturedFault(c, builtin); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("status %s: %v, want a refusal saying %q", status, err, want)
		}
	}
	c := approvedCapture("acme-no-such-fault")
	if _, err := buildCapturedFault(c, builtin); err == nil || !strings.Contains(err.Error(), "--catalog") || !strings.Contains(err.Error(), "acme-no-such-fault") {
		t.Errorf("a base that is not in the catalog: %v, want a refusal that names it and says --catalog", err)
	}
}

func TestRenderCapturedCatalog_TheFileLoadsAsACatalogAndSaysHowToRunIt(t *testing.T) {
	builtin, _ := faultlib.LoadBuiltinCatalog()
	f, data, err := exportCaptured(approvedCapture("db-pitr-dropped-table"), builtin)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	for _, want := range []string{"# Made by `faulttest vault capture export` from capture cf_1a2b3c4d", "copy of the catalog fault db-pitr-dropped-table",
		"faulttest run --catalog <this file> --ids captured-cf_1a2b3c4d", "on a verified clone", "captured:", "approved_by: lead@example.com", "audit_event_id: evt_9"} {
		if !strings.Contains(text, want) {
			t.Errorf("the file lacks %q:\n%.600s", want, text)
		}
	}
	loaded, err := faultlib.LoadCatalogFromBytes(data, "custom")
	if err != nil || len(loaded.Failures) != 1 || loaded.Failures[0].ID != f.ID {
		t.Fatalf("the file does not load as a catalog: %v %+v", err, loaded)
	}
	if got := loaded.Failures[0].Captured; got == nil || len(got.Criteria) != 3 || got.Criteria[2].Text != "the orders table has five rows" || got.ApprovedAt != "2026-12-01T04:00:00Z" {
		t.Errorf("the provenance did not survive the file: %+v", got)
	}
	// It joins the built-in catalog the way a customer's own file does: no clash of ids, and the original is still there.
	path := filepath.Join(t.TempDir(), "captured.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	merged, err := faultlib.LoadAndMergeCatalogs([]string{path})
	if err != nil {
		t.Fatalf("merging with the built-in catalog: %v", err)
	}
	if _, ok := findFault(merged, "db-pitr-dropped-table"); !ok {
		t.Error("the original is gone from the merged catalog")
	}
	if got, ok := findFault(merged, f.ID); !ok || got.Source != "custom" {
		t.Errorf("the exported fault in the merged catalog: %+v %v", got, ok)
	}
}

// The property that matters: for EVERY fault in the real catalog, the copy runs exactly as the original. These scripts run against
// infrastructure, and a lossy export (a quote, a tab, a template, a list, a duration) would change what runs without a sign.
func TestExportCaptured_EveryFaultInTheBuiltInCatalogIsCopiedFaithfully(t *testing.T) {
	builtin, err := faultlib.LoadBuiltinCatalog()
	if err != nil {
		t.Fatal(err)
	}
	if len(builtin.Failures) < 40 {
		t.Fatalf("only %d faults: the catalog did not load as expected", len(builtin.Failures))
	}
	for _, base := range builtin.Failures {
		f, data, err := exportCaptured(approvedCapture(base.ID), builtin)
		if err != nil {
			t.Errorf("fault %s: %v", base.ID, err)
			continue
		}
		loaded, err := faultlib.LoadCatalogFromBytes(data, "custom")
		if err != nil || len(loaded.Failures) != 1 {
			t.Errorf("fault %s: the export does not load: %v", base.ID, err)
			continue
		}
		got := loaded.Failures[0]
		for name, pair := range map[string][2]string{
			"inject script": {got.Inject.ScriptInline, base.Inject.ScriptInline}, "inject file": {got.Inject.Script, base.Inject.Script},
			"teardown script": {got.Teardown.ScriptInline, base.Teardown.ScriptInline}, "teardown file": {got.Teardown.Script, base.Teardown.Script},
			"external inject": {got.ExternalInject.ScriptInline, base.ExternalInject.ScriptInline}, "prompt": {got.Prompt, base.Prompt},
			"verify_sql": {got.Remediation.VerifySQL, base.Remediation.VerifySQL}, "verify_exec": {got.Remediation.VerifyExec, base.Remediation.VerifyExec},
			"preserve_sql": {got.Remediation.PreserveSQL, base.Remediation.PreserveSQL},
		} {
			if pair[0] != pair[1] {
				t.Errorf("fault %s: its %s changed in the export:\n got %q\nwant %q", base.ID, name, pair[0], pair[1])
			}
		}
		if got.ID != f.ID || got.Captured == nil || got.Captured.BasedOn != base.ID {
			t.Errorf("fault %s: identity or provenance lost: %q %+v", base.ID, got.ID, got.Captured)
		}
		if got.Impact != base.Impact || got.DiagnosisPlaybookSeriesID != base.DiagnosisPlaybookSeriesID || got.Timeout != base.Timeout {
			t.Errorf("fault %s: impact, series or timeout changed in the export", base.ID)
		}
	}
}

// The guard itself: an export that does not read back the same is refused, and nothing is produced.
func TestRenderCapturedCatalog_ARefusesAFaultThatDoesNotReadBackTheSameAndWritesNothing(t *testing.T) {
	builtin, _ := faultlib.LoadBuiltinCatalog()
	base, _ := findFault(builtin, "db-pitr-dropped-table")
	f, err := buildCapturedFault(approvedCapture(base.ID), builtin)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := renderCapturedCatalog(f, base); err != nil || len(data) == 0 {
		t.Fatalf("a faithful copy: %v", err)
	}
	for name, mutate := range map[string]func(*faultlib.Failure){
		"the inject script":      func(b *faultlib.Failure) { b.Inject.ScriptInline += "\nrm -rf /" },
		"the teardown script":    func(b *faultlib.Failure) { b.Teardown.ScriptInline += " " },
		"the recovery check":     func(b *faultlib.Failure) { b.Remediation.VerifySQL = "SELECT true" },
		"the prompt":             func(b *faultlib.Failure) { b.Prompt += "." },
		"the impact":             func(b *faultlib.Failure) { b.Impact = "runtime" },
		"something not listed":   func(b *faultlib.Failure) { b.Timeout = "7s" },
		"the diagnosis series":   func(b *faultlib.Failure) { b.DiagnosisPlaybookSeriesID = "pbs_other" },
		"the expected diagnosis": func(b *faultlib.Failure) { b.Evaluation.ExpectedDiagnosis.Category = "other" },
	} {
		different := base
		mutate(&different)
		data, err := renderCapturedCatalog(f, different)
		if err == nil || !strings.Contains(err.Error(), "not faithful") || !strings.Contains(err.Error(), "Nothing was written") || data != nil {
			t.Errorf("%s: %v (%d bytes): want a refusal that says nothing was written", name, err, len(data))
		}
	}
}

// Once a catalog holds copies, a new capture of the same shape must not prefer a copy to the original because "captured-" sorts first.
func TestMatchChain_TheOriginalIsPreferredToACapturedCopyOfIt(t *testing.T) {
	orig := fault("f-original", "pbs_e", "data")
	copyOf := fault("captured-cf_1", "pbs_e", "data")
	copyOf.Captured = &faultlib.CapturedFrom{CaptureID: "cf_1", BasedOn: "f-original"}
	for name, c := range map[string]*faultlib.Catalog{"copy listed first": cat(copyOf, orig), "original listed first": cat(orig, copyOf)} {
		got := matchChain(captureChain{Entry: "pbs_e"}, "", "", c, nil)
		if len(got) != 2 || got[0].FaultID != "f-original" || got[0].Captured || got[1].FaultID != "captured-cf_1" || !got[1].Captured {
			t.Errorf("%s: %+v, want the original first and the copy listed after it", name, got)
		}
	}
	res, err := buildCapture(narr(t, strings.Replace(pitrNarrative, "pbs_pgbackrest_pitr_triage", "pbs_e", -1)), cat(copyOf, orig), nil, "", time.Now())
	if err != nil || res.Capture.BasedOn != "f-original" || len(res.Others) != 1 || res.Others[0].FaultID != "captured-cf_1" {
		t.Errorf("a new capture: %v based on %q, others %+v", err, res.Capture.BasedOn, res.Others)
	}
}

// The real command prints a banner before every vault subcommand. A command that writes a document to the standard output, to be piped
// or saved, must not have it there: the first run against the real binary found `export > file.yaml` starting with "Gateway: ...".
func TestVaultWritesADocument_OnlyAnExportToTheStandardOutputKeepsTheBannerOffIt(t *testing.T) {
	for args, want := range map[string]bool{
		"capture export cf_1":                   true,
		"captures export cf_1":                  true,
		"capture export cf_1 --catalog my.yaml": true,
		"capture export cf_1 --out f.yaml":      false,
		"capture export cf_1 -out f.yaml":       false,
		"capture export cf_1 --out=f.yaml":      false,
		"capture list":                          false,
		"capture show cf_1":                     false,
		"capture plr_1 --dry-run":               false,
		"capture":                               false,
		"postmortem plr_1":                      false,
		"note list":                             false,
	} {
		if got := vaultWritesADocument(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
	var w strings.Builder
	printGatewayBannerTo(&w, "http://127.0.0.1:1", "") // nothing answers: the plain form
	if w.String() != "Gateway: http://127.0.0.1:1\n\n" {
		t.Errorf("the banner went to the writer it was given as %q", w.String())
	}
}

func TestCaptureSubcommand_ExportIsOneOfTheWords(t *testing.T) {
	if sub, rest, ok := captureSubcommand([]string{"export", "cf_1", "--out", "f.yaml"}); !ok || sub != "export" || len(rest) != 3 {
		t.Errorf("export: %q %v %v", sub, rest, ok)
	}
}

// ── the command ───────────────────────────────────────────────────────────

func TestRunCapturesExport_WritesYAMLToTheOutputOrToAFileThatItWillNotOverwrite(t *testing.T) {
	g, srv := newFakeGateway(t)
	g.saved = approvedCapture("db-pitr-dropped-table")

	var out, info strings.Builder
	if err := runCapturesExport(&out, &info, captureArgs(srv, "cf_1a2b3c4d")); err != nil {
		t.Fatal(err)
	}
	if loaded, err := faultlib.LoadCatalogFromBytes([]byte(out.String()), "custom"); err != nil || len(loaded.Failures) != 1 || loaded.Failures[0].ID != "captured-cf_1a2b3c4d" {
		t.Fatalf("the standard output is not the catalog alone: %v\n%.300s", err, out.String())
	}
	if strings.Contains(out.String(), "Exported cf_") || !strings.Contains(info.String(), "Exported cf_1a2b3c4d as the fault captured-cf_1a2b3c4d") ||
		!strings.Contains(info.String(), "approved by lead@example.com") {
		t.Errorf("the summary belongs on the other stream: out has it %v; info:\n%s", strings.Contains(out.String(), "Exported"), info.String())
	}

	// To a file: written once, never over something that is there.
	path := filepath.Join(t.TempDir(), "mine.yaml")
	out.Reset()
	if err := runCapturesExport(&out, &info, captureArgs(srv, "cf_1a2b3c4d", "--out", path)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Written to "+path) || !strings.Contains(out.String(), "faulttest run --catalog "+path+" --ids captured-cf_1a2b3c4d") {
		t.Errorf("the message must say where it went and how to run it:\n%s", out.String())
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), "id: captured-cf_1a2b3c4d") {
		t.Errorf("the file: %v", err)
	}
	if err := os.WriteFile(path, []byte("# the customer's own catalog\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCapturesExport(&out, &info, captureArgs(srv, "cf_1a2b3c4d", "--out", path)); err == nil || !strings.Contains(err.Error(), "not overwritten") {
		t.Errorf("an existing file: %v, want a refusal that says it was not overwritten", err)
	}
	if data, _ := os.ReadFile(path); string(data) != "# the customer's own catalog\n" {
		t.Errorf("the existing file was changed: %q", data)
	}
}

func TestRunCapturesExport_RefusesWhatCannotBeExportedAndWritesNothing(t *testing.T) {
	g, srv := newFakeGateway(t)
	dir := t.TempDir()
	for name, mutate := range map[string]func(*audit.CapturedFault){
		"a proposed capture":                func(c *audit.CapturedFault) { c.Status = audit.CaptureProposed },
		"a rejected one":                    func(c *audit.CapturedFault) { c.Status = audit.CaptureRejected },
		"a base that is not in the catalog": func(c *audit.CapturedFault) { c.BasedOn = "acme-private-fault" },
	} {
		g.saved = approvedCapture("db-pitr-dropped-table")
		mutate(&g.saved)
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".yaml")
		var out strings.Builder
		if err := runCapturesExport(&out, &strings.Builder{}, captureArgs(srv, "cf_1a2b3c4d", "--out", path)); err == nil {
			t.Errorf("%s: exported", name)
		}
		if _, err := os.Stat(path); err == nil {
			t.Errorf("%s: a file was written", name)
		}
		if out.Len() != 0 {
			t.Errorf("%s: wrote to the output: %q", name, out.String())
		}
	}
	// A customer's own catalog supplies the base that the built-in one does not have.
	custom := filepath.Join(dir, "acme.yaml")
	if err := os.WriteFile(custom, []byte("version: \"1\"\nfailures:\n  - id: acme-private-fault\n    name: ACME\n    category: database\n    severity: high\n    impact: data\n"+
		"    inject:\n      type: shell_exec\n      script_inline: |\n        echo \"it's a \\\"quote\\\" and\\ta tab: $((1+1))\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.saved = approvedCapture("acme-private-fault")
	var out strings.Builder
	if err := runCapturesExport(&out, &strings.Builder{}, captureArgs(srv, "cf_1a2b3c4d", "--catalog", custom)); err != nil {
		t.Fatalf("with --catalog: %v", err)
	}
	loaded, err := faultlib.LoadCatalogFromBytes([]byte(out.String()), "custom")
	if err != nil || loaded.Failures[0].Inject.ScriptInline != "echo \"it's a \\\"quote\\\" and\\ta tab: $((1+1))\"\n" {
		t.Errorf("a script with quotes, a tab escape and shell arithmetic did not survive: %v %q", err, loaded.Failures[0].Inject.ScriptInline)
	}
	// An unknown capture is the gateway's 404, in its words.
	if err := runCapturesExport(&strings.Builder{}, &strings.Builder{}, captureArgs(answeringGateway(t, 404, `{"error":"captured fault not found"}`), "cf_nope0000")); err == nil ||
		!strings.Contains(err.Error(), "404") {
		t.Errorf("an unknown capture: %v", err)
	}
	if err := runCapturesExport(&strings.Builder{}, &strings.Builder{}, captureArgs(srv, "plr_notacapture")); err == nil {
		t.Error("something that is not a capture id was accepted")
	}
}
