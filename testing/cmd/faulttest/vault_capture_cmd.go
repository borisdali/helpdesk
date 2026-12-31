package main

// The command side of `faulttest vault capture` (v0.37, item 4): reading the incident, the certs and the catalog, building the
// capture (vault_capture.go), showing it and, unless it is a dry run, proposing it to the gateway; and, as subcommands of the same
// noun, listing, showing and deciding the captures on record (`captures` is an alias, as `notes` is for `note`). A run is the
// default action and a subcommand is a word, so the two never collide: a run id starts with plr_. A capture runs nothing:
// deciding one is the dba_lead's act, and the gateway refuses it unless an identity provider has verified who is asking.

import (
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

const captureUsage = `Usage: faulttest vault capture <run-id> [--not-reproducible "why"] [--criterion "..."]... [--dry-run] [--catalog file.yaml]... --operator <you>
       faulttest vault capture list [--status proposed|approved|rejected|no_match|not_reproducible] [--based-on fault-id]
       faulttest vault capture show <cf_id>
       faulttest vault capture fidelity <cf_id> [<replay-run>] [--clone-conn <conn>]   (all three dimensions: clone, environment, scenario)
       faulttest vault capture fidelity-clone <cf_id> [--clone-conn <conn>]   (is the database like the original, and what is on record about it)
       faulttest vault capture fidelity-scenario <cf_id> <replay-run>   (did the replay play out like the original: same, close, or void)
       faulttest vault capture approve <cf_id> [--note "..."] [--criterion "..."]... --operator <you>   (a dba_lead, with an identity provider enforcing)
       faulttest vault capture reject <cf_id> --note "why" --operator <you>
       faulttest vault capture export <cf_id> [--out file.yaml] [--catalog file.yaml]...   (an approved capture, as a catalog entry with its own fault id)
  <run-id>            the incident's entry run (plr_...), as ` + "`vault incidents`" + ` lists it
  --not-reproducible  you say the failure cannot be reproduced (a host, a network, a provider) and why; it is kept, never counted as a pass
  --criterion         something a replay is judged by, besides the matched fault's checks and what the incident missed: "text", "state: text" or "diagnosis: text" (repeatable)
  --dry-run           show what would be proposed and send nothing
  --catalog           a customer catalog file to match against, besides the built-in one (repeatable)`

type captureCLI struct {
	cfg             *HarnessConfig
	runID           string
	notReproducible string
	dryRun          bool
	criteria        []audit.CaptureCriterion // what the person says a replay is judged by, besides what the record gives
}

// parseCriteria reads the --criterion values of a command.
func parseCriteria(raw []string) ([]audit.CaptureCriterion, error) {
	var out []audit.CaptureCriterion
	for _, r := range raw {
		c, err := parseCriterion(r)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, nil
}

// parseCaptureArgs reads the arguments of `vault capture`, returning an error for a bad one instead of exiting so that a test can
// run it.
func parseCaptureArgs(args []string) (*captureCLI, error) {
	fs := flag.NewFlagSet("vault capture", flag.ExitOnError)
	c := &captureCLI{}
	fs.StringVar(&c.notReproducible, "not-reproducible", "", "You say the failure cannot be reproduced, and why: kept as not_reproducible, never derived")
	fs.BoolVar(&c.dryRun, "dry-run", false, "Show what would be proposed and send nothing")
	var rawCriteria stringSliceFlag
	fs.Var(&rawCriteria, "criterion", "Something a replay is judged by, besides what the matched fault and the incident give (repeatable): \"text\", or \"state: text\", \"diagnosis: text\"")
	c.cfg = loadConfig(fs, args)
	if c.cfg.GatewayURL == "" {
		return nil, fmt.Errorf("--gateway URL is required for vault capture")
	}
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "plr_") {
		return nil, fmt.Errorf("%s", captureUsage)
	}
	c.runID = fs.Args()[0]
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "not-reproducible" })
	if given && strings.TrimSpace(c.notReproducible) == "" {
		return nil, fmt.Errorf("--not-reproducible is empty: say why the failure cannot be reproduced")
	}
	var err error
	if c.criteria, err = parseCriteria(rawCriteria); err != nil {
		return nil, err
	}
	if len(c.criteria) > 0 && strings.TrimSpace(c.notReproducible) != "" {
		return nil, fmt.Errorf("--criterion says what a replay is judged by, and a failure that cannot be reproduced is not replayed: use one or the other")
	}
	return c, nil
}

// capturesAPIMissing says what a 404 or 405 from the route that PROPOSES or LISTS captures means: a gateway (or an audit service behind
// it) that predates this release has no such route, and the bare "gateway returned 404" would leave a person guessing. It is not used
// for a single capture, where a 404 is the ordinary answer for an id nobody has.
func capturesAPIMissing(err error) error {
	if err == nil {
		return nil
	}
	if m := err.Error(); strings.Contains(m, "gateway returned 404") || strings.Contains(m, "gateway returned 405") {
		return fmt.Errorf("the gateway does not have the captures API (%s): it, or the audit service behind it, predates this release. "+
			"Rebuild and restart the gateway and the audit service, then try again", strings.TrimSpace(m))
	}
	return err
}

// gatherCapture reads what a capture is built from and builds it. The certs are context: when they cannot be read the capture is
// still built, on the series alone, and says so.
func gatherCapture(cfg *HarnessConfig, runID, notReproducible string, now time.Time) (*captureResult, error) {
	return gatherCaptureWith(cfg, runID, notReproducible, nil, now)
}

// gatherCaptureWith is gatherCapture with the criteria a person gave on the command line.
func gatherCaptureWith(cfg *HarnessConfig, runID, notReproducible string, person []audit.CaptureCriterion, now time.Time) (*captureResult, error) {
	n, err := fetchIncidentNarrative(cfg.GatewayURL, cfg.GatewayAPIKey, runID)
	if err != nil {
		return nil, err
	}
	cat, err := loadActiveCatalog(cfg)
	if err != nil {
		return nil, fmt.Errorf("could not load the fault catalog: %w", err)
	}
	certs, cerr := fetchAllCerts(cfg.GatewayURL, cfg.GatewayAPIKey)
	res, err := buildCaptureWith(n, cat, certs, notReproducible, person, now)
	if err != nil {
		return nil, err
	}
	if cerr != nil {
		res.Notes = append(res.Notes, fmt.Sprintf("the certs could not be read (%v): faults were matched on the entry series alone", cerr))
	}
	return res, nil
}

// renderCapture says what a capture is, in the words a reviewer needs: what it points at and why, what it rests on, and what it
// does not say.
func renderCapture(w io.Writer, res *captureResult) {
	c := res.Capture
	fmt.Fprintf(w, "Capture of incident %s (entry run %s)\n", blankOr(c.IncidentID, "no incident record"), c.EntryRunID)
	fmt.Fprintf(w, "  Database:   %s\n", blankOr(c.TargetKey, "not recorded"))
	fmt.Fprintf(w, "  Series:     %s\n", blankOr(c.SeriesID, "not recorded"))
	if p := hopPath(c.Hops); strings.Contains(p, "→") {
		fmt.Fprintf(w, "  Path:       %s\n", p) // entry triage → later hops → what resolved it
	}
	fmt.Fprintf(w, "  Class:      %s\n", blankOr(c.Attribution, "not attributed"))
	fmt.Fprintf(w, "  Origin:     %s\n", blankOr(c.Origin, "not recorded"))
	fmt.Fprintln(w)
	switch c.Status {
	case audit.CaptureProposed, audit.CaptureApproved, audit.CaptureRejected:
		// A decided capture was a proposal, and what it proposed is what the decision is about: it is shown the same way.
		fmt.Fprintf(w, "%s as a replay of the catalog fault %s", strings.ToUpper(c.Status), c.BasedOn)
		if res.Chosen != nil && res.Chosen.FaultName != "" {
			fmt.Fprintf(w, " (%s)", res.Chosen.FaultName)
		}
		fmt.Fprintln(w)
		basis := "the fault's diagnosis playbook is the series that handled the incident"
		switch c.MatchBasis {
		case audit.CaptureMatchSeriesClass:
			basis += ", and the incident's class is the one the fault is certified to produce"
		case audit.CaptureMatchChain:
			basis = "the fault's diagnosis playbook is a LATER hop of the chain, not the entry series (the weakest match: the incident's class cannot be compared)"
		}
		fmt.Fprintf(w, "  Matched on: %s: %s\n", c.MatchBasis, basis)
		fmt.Fprintf(w, "  Impact:     %s", c.FaultImpact)
		if c.FaultImpact != "runtime" {
			fmt.Fprint(w, " (a replay must run on a verified clone)")
		}
		fmt.Fprintln(w)
		if res.Chosen != nil && res.Chosen.Source != "" {
			fmt.Fprintf(w, "  Catalog:    %s\n", res.Chosen.Source)
		}
		for _, k := range sortedKeys(c.Parameters) {
			fmt.Fprintf(w, "  %-11s %s\n", k+":", c.Parameters[k])
		}
	case audit.CaptureNoMatch:
		fmt.Fprintln(w, "NO MATCH: no catalog fault fits, and the record is kept")
		fmt.Fprintf(w, "  Why:        %s\n", c.Reason)
	case audit.CaptureNotReproducible:
		fmt.Fprintln(w, "NOT REPRODUCIBLE, as you say: kept as a record, and never counted as a pass")
		fmt.Fprintf(w, "  Because:    %s\n", c.Reason)
	}
	if len(res.Others) > 0 {
		fmt.Fprintln(w, "\nOther faults of this series:")
		for _, o := range res.Others {
			if o.Conflict {
				fmt.Fprintf(w, "  %s: ruled out, %s\n", o.FaultID, o.Why)
			} else {
				fmt.Fprintf(w, "  %s: matched as well (%s), not chosen\n", o.FaultID, o.Basis)
			}
		}
	}
	if len(c.Evidence) > 0 {
		fmt.Fprintln(w, "\nIt rests on (verified evidence only):")
		for _, e := range c.Evidence {
			fmt.Fprintf(w, "  - %s\n", e)
		}
	}
	if len(c.Criteria) > 0 {
		fmt.Fprintln(w, "\nA replay is judged by (fixed when this was proposed; an approval may add, nothing removes):")
		for _, cr := range c.Criteria {
			fmt.Fprintf(w, "  - [%s] %s: %s\n", cr.Source, cr.Kind, cr.Text)
		}
	}
	if c.BundlePath != "" {
		fmt.Fprintf(w, "\nDiagnostic bundle: %s (on the incident agent's host; its contents are not part of the capture)\n", c.BundlePath)
	} else {
		fmt.Fprintln(w, "\nDiagnostic bundle: none taken (the source's own facts are not on record)")
	}
	if c.DraftPlaybookID != "" {
		fmt.Fprintf(w, "Playbook draft from this incident: %s (a candidate version for a replay to set against the active one)\n", c.DraftPlaybookID)
	}
	fmt.Fprintln(w, "\nRuns, and what ran them:")
	for _, h := range c.Hops {
		model := "no model on record"
		if h.ModelName != "" {
			model = h.ModelName + " " + h.AgentBuild
		}
		if h.MixedModels {
			model += " [MIXED]"
		}
		fmt.Fprintf(w, "  %s  %s  %s\n", h.RunID, blankOr(h.SeriesID, "-"), model)
	}
	if c.BasedOn != "" && c.Fidelity != "" {
		fmt.Fprintf(w, "\nWhat a replay will not reproduce: %s\n", c.Fidelity)
	}
	for _, n := range res.Notes {
		fmt.Fprintf(w, "Note: %s\n", n)
	}
}

// hopPath is the series the runs of an incident went through, in order, without repeating one that follows itself:
// "entry triage → later triage → remediation". One series long it is just that series, and the render says nothing of a path.
func hopPath(hops []audit.CaptureHop) string {
	var parts []string
	for _, h := range hops {
		if h.SeriesID == "" || (len(parts) > 0 && parts[len(parts)-1] == h.SeriesID) {
			continue
		}
		parts = append(parts, h.SeriesID)
	}
	return strings.Join(parts, " → ")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	// a handful of keys: an insertion sort keeps the dependency out
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}

// runCapture builds a capture, shows it and, unless it is a dry run, proposes it. It returns the stored record, nil for a dry run.
func runCapture(out io.Writer, c *captureCLI, now time.Time) (*audit.CapturedFault, error) {
	if !c.dryRun {
		// The name on a proposal is the caller the gateway verified; asking for a whole identity first spares a request that
		// would be refused for naming nobody.
		if err := requireOperator(c.cfg, "a capture"); err != nil {
			return nil, err
		}
	}
	res, err := gatherCaptureWith(c.cfg, c.runID, c.notReproducible, c.criteria, now)
	if err != nil {
		return nil, err
	}
	renderCapture(out, res)
	if c.dryRun {
		fmt.Fprintln(out, "\nDry run: nothing was sent.")
		return nil, nil
	}
	var saved audit.CapturedFault
	if err := noteAPI(c.cfg, http.MethodPost, "/api/v1/captures", res.Capture, &saved); err != nil {
		return nil, capturesAPIMissing(err)
	}
	fmt.Fprintf(out, "\nProposed as %s by %s", saved.CaptureID, saved.ProposedBy)
	if saved.ProposedUnverified {
		fmt.Fprint(out, " (the name is UNVERIFIED: no identity provider is enforcing)")
	}
	fmt.Fprintln(out, ".")
	if saved.Status == audit.CaptureProposed {
		fmt.Fprintf(out, "A dba_lead decides it: faulttest vault capture approve %s --operator <them>  (or reject, with --note)\n", saved.CaptureID)
	}
	return &saved, nil
}

// captureSubcommand says whether the arguments of `vault capture` start with one of its subcommands, and returns the rest. Anything
// else, a run or a flag first (--dry-run plr_...), is the command that proposes: a word that is not a subcommand is not guessed at,
// and parsing it as a run says what is wrong (it is not a plr_ id).
func captureSubcommand(args []string) (sub string, rest []string, ok bool) {
	if len(args) > 0 {
		switch args[0] {
		case "list", "show", "fidelity", "fidelity-clone", "fidelity-scenario", "approve", "reject", "export":
			return args[0], args[1:], true
		}
	}
	return "", args, false
}

// vaultCapture is `vault capture`: a subcommand when the first argument is one of the words, a run to propose otherwise.
func vaultCapture(args []string) {
	if sub, rest, ok := captureSubcommand(args); ok {
		vaultCaptureSub(sub, rest)
		return
	}
	c, err := parseCaptureArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
	if _, err := runCapture(os.Stdout, c, time.Now().UTC()); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// ── vault capture list, show, approve, reject ─────────────────────────────

func vaultCaptureSub(sub string, args []string) {
	var err error
	switch sub {
	case "list":
		err = runCapturesList(os.Stdout, args)
	case "show":
		err = runCapturesShow(os.Stdout, args)
	case "fidelity":
		err = runCapturesFidelity(os.Stdout, args)
	case "fidelity-clone":
		err = runCapturesFidelityClone(os.Stdout, args)
	case "fidelity-scenario":
		err = runCapturesFidelityScenario(os.Stdout, args)
	case "approve", "reject":
		err = runCapturesDecide(os.Stdout, sub, args)
	case "export":
		err = runCapturesExport(os.Stdout, os.Stderr, args)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runCapturesList(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture list", flag.ExitOnError)
	var status, basedOn string
	var limit int
	fs.StringVar(&status, "status", "", "Only captures with this status")
	fs.StringVar(&basedOn, "based-on", "", "Only captures based on this catalog fault")
	fs.IntVar(&limit, "limit", 0, "At most this many (default 100)")
	cfg := loadConfig(fs, args)
	q := neturl.Values{}
	for k, v := range map[string]string{"status": status, "based_on": basedOn} {
		if v != "" {
			q.Set(k, v)
		}
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	var list []audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures?"+q.Encode(), nil, &list); err != nil {
		return capturesAPIMissing(err)
	}
	if len(list) == 0 {
		fmt.Fprintln(out, "No captures.")
		return nil
	}
	fmt.Fprintf(out, "%-12s %-17s %-26s %-13s %-14s %s\n", "CAPTURE", "STATUS", "BASED ON", "MATCH", "ENTRY RUN", "PROPOSED")
	for _, c := range list {
		fmt.Fprintf(out, "%-12s %-17s %-26s %-13s %-14s %s by %s\n", c.CaptureID, c.Status, blankOr(c.BasedOn, "-"), blankOr(c.MatchBasis, "-"),
			c.EntryRunID, c.ProposedAt.UTC().Format("2006-01-02"), blankOr(c.ProposedBy, "?"))
	}
	return nil
}

func captureID(fs *flag.FlagSet) (string, error) {
	if len(fs.Args()) != 1 || !strings.HasPrefix(fs.Args()[0], "cf_") {
		return "", fmt.Errorf("%s", captureUsage)
	}
	return fs.Args()[0], nil
}

func runCapturesShow(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture show", flag.ExitOnError)
	cfg := loadConfig(fs, args)
	id, err := captureID(fs)
	if err != nil {
		return err
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(id), nil, &c); err != nil {
		return err
	}
	renderStoredCapture(out, c)
	return nil
}

// runCapturesExport writes an approved capture as a catalog file with its own fault id. The file goes to out (or to --out, which it
// refuses to overwrite, since a catalog file may be the customer's own) and what was done goes to info, so that the YAML on stdout
// can be piped as it is.
func runCapturesExport(out, info io.Writer, args []string) error {
	fs := flag.NewFlagSet("vault capture export", flag.ExitOnError)
	var path string
	fs.StringVar(&path, "out", "", "Write the catalog file here (it must not exist), instead of to the standard output")
	cfg := loadConfig(fs, args)
	id, err := captureID(fs)
	if err != nil {
		return err
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodGet, "/api/v1/captures/"+neturl.PathEscape(id), nil, &c); err != nil {
		return err
	}
	cat, err := loadActiveCatalog(cfg)
	if err != nil {
		return fmt.Errorf("could not load the fault catalog: %w", err)
	}
	f, data, err := exportCaptured(c, cat)
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("Exported %s as the fault %s, a copy of %s approved by %s. Its results are its own; it runs exactly as %s does, so on a verified clone.",
		c.CaptureID, f.ID, c.BasedOn, blankOr(c.ReviewedBy, "(unrecorded)"), c.BasedOn)
	if path == "" {
		if _, err := out.Write(data); err != nil {
			return err
		}
		fmt.Fprintln(info, summary)
		return nil
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("%s exists: not overwritten (a catalog file may be yours). Give a new file, or write to the standard output and add it by hand", path)
		}
		return err
	}
	_, werr := file.Write(data)
	if cerr := file.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("could not write %s: %w", path, werr)
	}
	fmt.Fprintf(out, "%s\nWritten to %s. Run it with: faulttest run --catalog %s --ids %s\n", summary, path, path, f.ID)
	return nil
}

// renderStoredCapture shows a capture as it is on record, with who proposed it and who decided it.
func renderStoredCapture(out io.Writer, c audit.CapturedFault) {
	res := &captureResult{Capture: c}
	if c.BasedOn != "" {
		res.Chosen = &captureCandidate{FaultID: c.BasedOn}
	}
	fmt.Fprintf(out, "%s: %s\n\n", c.CaptureID, strings.ToUpper(c.Status))
	renderCapture(out, res)
	by := blankOr(c.ProposedBy, "unknown")
	if c.ProposedUnverified {
		by += " (UNVERIFIED: no identity provider was enforcing)"
	}
	fmt.Fprintf(out, "\nProposed %s by %s\n", changeStamp(c.ProposedAt), by)
	if c.ReviewedBy != "" {
		fmt.Fprintf(out, "Decided %s by %s: %s\n", changeStamp(c.ReviewedAt), c.ReviewedBy, blankOr(c.ReviewNote, "no note"))
	}
	if c.AuditEventID != "" {
		fmt.Fprintf(out, "Audit event: %s\n", c.AuditEventID)
	}
}

func runCapturesDecide(out io.Writer, verb string, args []string) error {
	fs := flag.NewFlagSet("vault capture "+verb, flag.ExitOnError)
	var note string
	fs.StringVar(&note, "note", "", "Why (required for a rejection)")
	var rawCriteria stringSliceFlag
	fs.Var(&rawCriteria, "criterion", "Approve only: something a replay is judged by, added to what was fixed at the proposal (repeatable)")
	cfg := loadConfig(fs, args)
	id, err := captureID(fs)
	if err != nil {
		return err
	}
	if err := requireOperator(cfg, "a decision on a capture"); err != nil {
		return err
	}
	if verb == "reject" && strings.TrimSpace(note) == "" {
		return fmt.Errorf("a rejection says why, so the next person to capture this incident does not repeat it: --note \"...\"")
	}
	extra, err := parseCriteria(rawCriteria)
	if err != nil {
		return err
	}
	if verb == "reject" && len(extra) > 0 {
		return fmt.Errorf("--criterion is added by an approval: a rejected capture is not replayed, so it is judged by nothing")
	}
	type criterionBody struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
	}
	body := struct {
		Note     string          `json:"note"`
		Criteria []criterionBody `json:"criteria,omitempty"`
	}{Note: note}
	for _, cr := range extra {
		body.Criteria = append(body.Criteria, criterionBody{Kind: cr.Kind, Text: cr.Text})
	}
	var c audit.CapturedFault
	if err := noteAPI(cfg, http.MethodPost, "/api/v1/captures/"+neturl.PathEscape(id)+"/"+verb, body, &c); err != nil {
		return err
	}
	fmt.Fprintf(out, "%s is now %s, decided by %s.\n", c.CaptureID, c.Status, c.ReviewedBy)
	return nil
}
