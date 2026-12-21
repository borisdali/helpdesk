package main

import (
	"fmt"
	"io"
	neturl "net/url"
	"sort"
	"strings"

	"helpdesk/internal/audit"
)

// certifyMinutesPerRun is what one run of a certification batch took in the v0.37
// experiment (injection, diagnosis, the chain, teardown), used only to tell the
// operator roughly how long to expect.
const certifyMinutesPerRun = 2

// certifyDefaultRuns is the batch size: the cert's own default, the playbook loop's
// minimum per version, and four of five for STABLE.
const certifyDefaultRuns = playbookMinRuns

// faultsForSeries are the catalog faults that exercise a series: the ones whose
// diagnosis playbook or remediation playbook is the series. only narrows by fault ID.
// A fault that reaches the series only as a later hop of a chain is not found here:
// the catalog does not say which hops a chain takes.
func faultsForSeries(cat *Catalog, series string, only []string) []Failure {
	keep := map[string]bool{}
	for _, id := range only {
		keep[id] = true
	}
	var out []Failure
	for _, f := range cat.Failures {
		if f.DiagnosisPlaybookSeriesID != series && f.Remediation.PlaybookID != series {
			continue
		}
		if len(keep) > 0 && !keep[f.ID] {
			continue
		}
		out = append(out, f)
	}
	return out
}

// certFaultID is the ID the cert of a fault carries for a series: the fault's own for the
// series it is diagnosed by, and the synthetic "<fault>::hop:<series>" ID a later hop's
// cert is stored under (see postHopCerts).
func certFaultID(f Failure, series string) string {
	if f.DiagnosisPlaybookSeriesID == series {
		return f.ID
	}
	return f.ID + "::hop:" + series
}

// checkCertifyTarget refuses a target that a certification batch must not inject into.
// The batch injects faults, so the target must be named in the infrastructure config,
// carry the test or chaos tag (checkTargetSafety) and not sit in a production
// environment (checkTargetEnvironment), unless the operator says the label is wrong.
func checkCertifyTarget(cfg *HarnessConfig, allowProd bool) error {
	if cfg.InfraConfigPath == "" {
		return fmt.Errorf("certifying injects faults, so the target must be checked against the infrastructure config: " +
			"pass --infra-config (or set FAULTTEST_INFRA_CONFIG)")
	}
	if cfg.ConnStr == "" {
		return fmt.Errorf("--conn is required: the database the faults are injected into (a clone or a test database)")
	}
	if cfg.AgentConnStr == "" {
		return fmt.Errorf("--agent-conn is required: the infrastructure alias the agents are told to use")
	}
	if err := checkTargetSafety(cfg.InfraConfigPath, cfg.ConnStr); err != nil {
		return err
	}
	for _, conn := range []string{cfg.ConnStr, cfg.AgentConnStr} {
		if err := checkTargetEnvironment(cfg.InfraConfigPath, conn, allowProd); err != nil {
			return err
		}
	}
	return nil
}

// ── what the batch cost, version against version ────────────────────────────

// certComparison is one fault's new certification against the one before it.
type certComparison struct {
	FaultID  string
	Current  *audit.CertCost
	Previous *audit.CertCost // nil when no earlier version was certified
	Changes  []metricChange
	Verdict  string
	// TrustNow and TrustBefore are whether each cert earns the gate's trust.
	TrustNow, TrustBefore *bool
}

// pickCostPair finds, in a fault's cost history (newest first), the newest batch of a version
// and the newest batch of any OTHER version: what it is set against.
//
// "Any other version", not only an older one: after a rollback the active version's batch is
// older than the one it replaced (1.5 certified, 1.6 certified, then back to 1.5 without
// recertifying), and the useful question is still "is 1.5 better than the 1.6 we left?".
// After a new batch of the active version it is the newest row anyway, so the usual case,
// a version against the one before it, is unchanged.
func pickCostPair(costs []*audit.CertCost, version string) (cur, prev *audit.CertCost) {
	for _, c := range costs {
		switch {
		case cur == nil && c.PlaybookVersion == version:
			cur = c
		case prev == nil && c.PlaybookVersion != version:
			prev = c
		}
	}
	return cur, prev
}

// compareCerts sets a version's certification against its predecessor's. Steps and work
// time are judged by a fifth, the pass rate by ten points (the playbook loop's own
// thresholds, fixed in code), and a change in whether the cert earns the gate's trust is a
// change in its own right: a version that loses it is worse however fast it is.
func compareCerts(faultID string, cur, prev *audit.CertCost, curCert, prevCert *audit.FaultStabilityCert) certComparison {
	cmp := certComparison{FaultID: faultID, Current: cur, Previous: prev}
	if cur == nil || prev == nil {
		cmp.Verdict = learningNotEnough
		return cmp
	}
	relative := func(name string, from, to float64, show func(float64) string) {
		if from <= 0 || to <= 0 {
			return
		}
		d := "same"
		switch {
		case to <= from*(1-playbookRelChange):
			d = "better"
		case to >= from*(1+playbookRelChange):
			d = "worse"
		}
		cmp.Changes = append(cmp.Changes, metricChange{Name: name, From: show(from), To: show(to), Direction: d})
	}
	relative("steps", prev.AvgSteps, cur.AvgSteps, func(f float64) string { return fmt.Sprintf("%.1f", f) })
	relative("work time", prev.AvgWorkSecs, cur.AvgWorkSecs, formatDuration)

	if curCert != nil && prevCert != nil {
		d := "same"
		switch {
		case curCert.PassRate-prevCert.PassRate >= playbookPointChange:
			d = "better"
		case prevCert.PassRate-curCert.PassRate >= playbookPointChange:
			d = "worse"
		}
		cmp.Changes = append(cmp.Changes, metricChange{Name: "pass rate", From: pctText(prevCert.PassRate), To: pctText(curCert.PassRate), Direction: d})

		now, before := curCert.EarnsTrust(), prevCert.EarnsTrust()
		cmp.TrustNow, cmp.TrustBefore = &now, &before
		if now != before {
			d := "better"
			from, to := "not earned", "earned"
			if !now {
				d, from, to = "worse", "earned", "not earned"
			}
			cmp.Changes = append(cmp.Changes, metricChange{Name: "gate trust", From: from, To: to, Direction: d})
		}
	}
	cmp.Verdict = verdictOf(cmp.Changes)
	return cmp
}

func formatCertComparison(c certComparison, series string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "  %s\n", c.FaultID)
	if c.Current == nil {
		b.WriteString("    No cost was recorded for this batch: the cost is measured on the runs of the version, and none was found.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "    %s: %d run(s), %.1f steps, %s of work per run\n", c.Current.PlaybookVersion, c.Current.Runs, c.Current.AvgSteps, formatDuration(c.Current.AvgWorkSecs))
	if c.Previous == nil {
		b.WriteString("    No earlier version has a certification to compare with. Certify the version before this one\n")
		fmt.Fprintf(&b, "    first next time (faulttest vault playbook activate <id> --certify --baseline) or after a rollback to it.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "    against %s (%d run(s), %.1f steps, %s):\n", c.Previous.PlaybookVersion, c.Previous.Runs, c.Previous.AvgSteps, formatDuration(c.Previous.AvgWorkSecs))
	for _, ch := range c.Changes {
		fmt.Fprintf(&b, "      %-12s %8s → %-10s %s\n", ch.Name, ch.From, ch.To, ch.Direction)
	}
	fmt.Fprintf(&b, "    %s.\n", strings.ToUpper(c.Verdict[:1])+c.Verdict[1:])
	if c.Verdict == learningWorse || c.Verdict == playbookMixed {
		fmt.Fprintf(&b, "    To put the earlier version back: faulttest vault playbook rollback %s --to %s --reason \"...\"\n", series, c.Previous.PlaybookVersion)
	}
	return b.String()
}

// fetchCertCosts reads what each certification batch of a fault cost, newest first.
func fetchCertCosts(gatewayURL, apiKey, faultID, model string) ([]*audit.CertCost, error) {
	var out struct {
		Costs []*audit.CertCost `json:"costs"`
	}
	path := "/api/v1/fleet/fault-stability/" + faultID + "/cost?diagnosis_model=" + neturl.QueryEscape(model) + "&limit=10"
	if err := getJSON(gatewayURL, apiKey, path, &out); err != nil {
		return nil, err
	}
	return out.Costs, nil
}

// certForVersion is the newest cert row of a fault and model that was earned on a version,
// from the cert history (the cert row itself is overwritten by every recertification).
func certForVersion(history []audit.FaultStabilityCert, version string) *audit.FaultStabilityCert {
	for i := range history {
		if history[i].PlaybookVersion == version {
			return &history[i]
		}
	}
	return nil
}

// costOfVersion is the newest batch a fault's cost history holds for a version.
func costOfVersion(costs []*audit.CertCost, version string) *audit.CertCost {
	for _, c := range costs {
		if c.PlaybookVersion == version {
			return c
		}
	}
	return nil
}

// faultCertification is one certification (a fault's cert ID) of a version, read back from
// the gateway and set against another version's.
type faultCertification struct {
	FaultID string
	Cmp     certComparison
	// CurCert is the cert earned on the version, nil when none is on record.
	CurCert *audit.FaultStabilityCert
	Err     error
}

// readFaultCertification reads, for one cert ID and a version, what its batch cost, the
// certs earned on it and on the version it is set against, and compares them. against is
// the other version, or "" for the most recent other version that was certified.
//
// This is the one place a version is set against another: `vault certify` prints it after
// a batch and `vault playbook-compare` after the fact, so the two cannot say different
// things about the same pair. The thresholds and the verdict rule are compareCerts's.
func readFaultCertification(gatewayURL, apiKey, faultID, model, version, against string) faultCertification {
	fc := faultCertification{FaultID: faultID}
	costs, err := fetchCertCosts(gatewayURL, apiKey, faultID, model)
	if err != nil {
		fc.Err = err
		return fc
	}
	var cur, prev *audit.CertCost
	if against == "" {
		cur, prev = pickCostPair(costs, version)
	} else {
		cur, prev = costOfVersion(costs, version), costOfVersion(costs, against)
	}
	history := fetchCertHistory(gatewayURL, apiKey, faultID, model, 10)
	fc.CurCert = certForVersion(history, version)
	var prevCert *audit.FaultStabilityCert
	if prev != nil {
		prevCert = certForVersion(history, prev.PlaybookVersion)
	}
	fc.Cmp = compareCerts(faultID, cur, prev, fc.CurCert, prevCert)
	return fc
}

// certVerdictLine says what a cert on a version is: stable, clean, attribution, gate trust.
func certVerdictLine(id string, c *audit.FaultStabilityCert) string {
	trust := "NOT EARNED"
	if c.EarnsTrust() {
		trust = "EARNED"
	}
	return fmt.Sprintf("  %s: %s, %s, attribution %s; gate trust %s\n", id,
		map[bool]string{true: "STABLE", false: "UNSTABLE"}[c.IsStable],
		map[bool]string{true: "CLEAN", false: "DIRTY"}[c.IsClean],
		map[bool]string{true: "consistent", false: "inconsistent"}[c.AttributionConsistent], trust)
}

// printCertification reads back what a batch recorded for a series and prints it, version
// against version, for every fault the series was certified through.
func printCertification(out io.Writer, cfg *HarnessConfig, series, version string, faults []Failure) {
	fmt.Fprintf(out, "\nCertification of %s %s (model %s)\n\n", series, version, cfg.DiagnosisModel)
	for _, f := range faults {
		id := certFaultID(f, series)
		fc := readFaultCertification(cfg.GatewayURL, cfg.GatewayAPIKey, id, cfg.DiagnosisModel, version, "")
		if fc.Err != nil {
			fmt.Fprintf(out, "  %s\n    could not read what the batch cost: %v\n", id, fc.Err)
			continue
		}
		if fc.CurCert != nil {
			fmt.Fprint(out, certVerdictLine(id, fc.CurCert))
		}
		fmt.Fprint(out, formatCertComparison(fc.Cmp, series))
	}
}

// certifyPlan is the lines printed before a batch starts.
func certifyPlan(cfg *HarnessConfig, series, version string, faults []Failure, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Certifying %s %s\n", series, version)
	fmt.Fprintf(&b, "  model:   %s\n", cfg.DiagnosisModel)
	fmt.Fprintf(&b, "  target:  %s (agents use %s)\n", connStrHost(cfg.ConnStr), cfg.AgentConnStr)
	ids := make([]string, 0, len(faults))
	for _, f := range faults {
		ids = append(ids, f.ID)
	}
	sort.Strings(ids)
	fmt.Fprintf(&b, "  faults:  %s\n", strings.Join(ids, ", "))
	fmt.Fprintf(&b, "  runs:    %d per fault, about %d minute(s) in all\n", n, n*len(faults)*certifyMinutesPerRun)
	if n < certifyDefaultRuns {
		fmt.Fprintf(&b, "  note:    under %d runs the comparison with the earlier version says \"not enough\".\n", certifyDefaultRuns)
	}
	return b.String()
}

// runCertify certifies the active version of a series: it runs the series' faults n times
// each through the gateway, which records the stability certs and what the batch cost,
// and prints the result against the version before. Nothing is rolled back: a worse
// verdict prints the command and leaves the decision to the operator.
func runCertify(out io.Writer, cfg *HarnessConfig, series string, runs int, explicitRuns bool, opts certifyOptions) error {
	if !strings.HasPrefix(series, "pbs_") {
		return fmt.Errorf("%q is not a series ID (pbs_...): 'faulttest vault playbook list <series>' lists versions", series)
	}
	if cfg.GatewayURL == "" {
		return fmt.Errorf("--gateway is required")
	}
	if cfg.DiagnosisModel == "" {
		return fmt.Errorf("the diagnosis model is unknown: certs are kept per model, pass --agent-model or set HELPDESK_MODEL_NAME")
	}
	if err := checkCertifyTarget(cfg, opts.AllowProd); err != nil {
		return fmt.Errorf("refusing to certify: %w", err)
	}
	cat, err := loadActiveCatalog(cfg)
	if err != nil {
		return err
	}
	faults := faultsForSeries(cat, series, cfg.FailureIDs)
	if len(faults) == 0 {
		return fmt.Errorf("no fault in the catalog exercises %s (as its diagnosis or remediation playbook)%s: "+
			"a series reached only as a later hop of a chain is certified by certifying the fault that starts the chain",
			series, map[bool]string{true: " among --ids", false: ""}[len(cfg.FailureIDs) > 0])
	}
	active, err := fetchActivePlaybook(cfg.GatewayURL, cfg.GatewayAPIKey, series)
	if err != nil {
		return fmt.Errorf("reading the active version of %s: %w", series, err)
	}
	if !explicitRuns {
		runs = certifyDefaultRuns
	}
	fmt.Fprint(out, certifyPlan(cfg, series, active.Version, faults, runs))
	if opts.DryRun {
		fmt.Fprintln(out, "\n--dry-run: nothing was run.")
		return nil
	}

	ids := make([]string, 0, len(faults))
	for _, f := range faults {
		ids = append(ids, f.ID)
	}
	cfg.FailureIDs = ids
	cfg.Repeat = runs
	if cfg.ApprovalMode == "" {
		// A hop's cert needs the chain to run past the first hop unattended.
		cfg.ApprovalMode = "force"
	}
	fmt.Fprintln(out)
	runFaults(cfg)
	printCertification(out, cfg, series, active.Version, faults)
	return nil
}
