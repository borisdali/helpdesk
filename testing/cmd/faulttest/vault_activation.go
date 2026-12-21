package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
)

// playbookRef is the part of a stored playbook version the activation commands read.
type playbookRef struct {
	PlaybookID   string `json:"playbook_id"`
	SeriesID     string `json:"series_id"`
	Version      string `json:"version"`
	Name         string `json:"name"`
	Source       string `json:"source"`
	IsActive     bool   `json:"is_active"`
	JudgeVerdict string `json:"judge_verdict"`
	JudgeModel   string `json:"judge_model"`
	// CreatedAt is when the version was stored, which is not when it went live.
	CreatedAt time.Time `json:"created_at"`
}

func getJSON(gatewayURL, apiKey, path string, into any) error {
	req, err := http.NewRequest(http.MethodGet, strings.TrimSuffix(gatewayURL, "/")+path, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("gateway returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, into)
}

func fetchPlaybookRef(gatewayURL, apiKey, id string) (*playbookRef, error) {
	var pb playbookRef
	if err := getJSON(gatewayURL, apiKey, "/api/v1/fleet/playbooks/"+neturl.PathEscape(id), &pb); err != nil {
		return nil, err
	}
	return &pb, nil
}

// fetchSeriesVersions lists every stored version of a series, inactive and system ones too.
func fetchSeriesVersions(gatewayURL, apiKey, seriesID string) ([]playbookRef, error) {
	var out struct {
		Playbooks []playbookRef `json:"playbooks"`
	}
	path := "/api/v1/fleet/playbooks?series_id=" + neturl.QueryEscape(seriesID) + "&active_only=false&include_system=true"
	if err := getJSON(gatewayURL, apiKey, path, &out); err != nil {
		return nil, err
	}
	sort.SliceStable(out.Playbooks, func(i, j int) bool {
		return audit.CompareVersions(out.Playbooks[i].Version, out.Playbooks[j].Version) < 0
	})
	return out.Playbooks, nil
}

// activationRefusal is why a version should not be activated without --force, or "" when
// the judge approved it. A version nobody has reviewed is held back too: the judge is
// necessary, not sufficient (it approved a version that did not improve), but a version it
// rejected, or that it never saw, must not go live by accident.
func activationRefusal(id, verdict, judgeModel string, force bool) string {
	if force || verdict == "APPROVE" {
		return ""
	}
	if verdict == "" {
		return fmt.Sprintf("version %s has no judge verdict, so nobody has reviewed it yet.\n"+
			"  Review it:  faulttest vault playbook diff %s --judge\n"+
			"  Or activate without a review: add --force", id, id)
	}
	by := ""
	if judgeModel != "" {
		by = " (" + judgeModel + ")"
	}
	return fmt.Sprintf("the judge's verdict on version %s is %s%s, not APPROVE.\n"+
		"  Read why:  faulttest vault playbook diff %s --judge\n"+
		"  Or activate anyway: add --force", id, verdict, by, id)
}

// resolveRollbackTarget finds the version to put back, by version number or playbook ID.
func resolveRollbackTarget(versions []playbookRef, to string) (playbookRef, error) {
	for _, v := range versions {
		if v.PlaybookID == to || v.Version == to {
			if v.IsActive {
				return playbookRef{}, fmt.Errorf("version %s (%s) is already the active one", v.Version, v.PlaybookID)
			}
			return v, nil
		}
	}
	var have []string
	for _, v := range versions {
		mark := ""
		if v.IsActive {
			mark = " *"
		}
		have = append(have, fmt.Sprintf("%s%s (%s, %s)", v.Version, mark, v.PlaybookID, v.Source))
	}
	if len(have) == 0 {
		return playbookRef{}, fmt.Errorf("no versions are stored for this series")
	}
	return playbookRef{}, fmt.Errorf("no version %q in this series. Stored versions (* = active): %s", to, strings.Join(have, "; "))
}

// certNoticeLines says whether the active version of a series has a stability cert: one
// line per cert on record that was earned on another version (or before versions were
// tracked), or one line when the series has no cert at all. Empty when every cert on
// record was earned on this version. A hop series (a remediation playbook) has its own
// certs, so this reads whatever is on record for the series, entry point or hop.
func certNoticeLines(certs []audit.FaultStabilityCert, seriesID, version string) []string {
	var onSeries []audit.FaultStabilityCert
	for _, c := range certs {
		if c.PlaybookSeriesID == seriesID {
			onSeries = append(onSeries, c)
		}
	}
	if len(onSeries) == 0 {
		return []string{fmt.Sprintf("Uncertified: no stability cert is on record for %s.", seriesID)}
	}
	sort.SliceStable(onSeries, func(i, j int) bool { return onSeries[i].FaultID < onSeries[j].FaultID })
	var lines []string
	for _, c := range onSeries {
		switch {
		case c.PlaybookVersion == "":
			lines = append(lines, fmt.Sprintf("Uncertified: the cert for %s (model %s) predates version tracking, so it cannot be said to cover %s.", c.FaultID, c.DiagnosisModel, version))
		case c.PlaybookVersion != version:
			lines = append(lines, fmt.Sprintf("Uncertified: the cert for %s (model %s) was earned on version %s; the active version is %s.", c.FaultID, c.DiagnosisModel, c.PlaybookVersion, version))
		}
	}
	return lines
}

func fetchAllCerts(gatewayURL, apiKey string) ([]audit.FaultStabilityCert, error) {
	var out struct {
		Certs []audit.FaultStabilityCert `json:"certs"`
	}
	if err := getJSON(gatewayURL, apiKey, "/api/v1/fleet/fault-stability", &out); err != nil {
		return nil, err
	}
	return out.Certs, nil
}

// activationOptions are what `vault activate` and `vault rollback` send.
type activationOptions struct {
	GatewayURL, APIKey string
	PlaybookID         string
	Reason             string
	Operator           string
	Force              bool
}

// postActivation calls the gateway's activate or rollback route and returns the version
// that is now active.
func postActivation(opts activationOptions, route string) (*playbookRef, error) {
	// force is sent only with an activation: the server checks the judge's verdict itself and, with force,
	// activates over it and records that it did. A rollback has no verdict to wave through.
	body, _ := json.Marshal(map[string]any{"reason": opts.Reason, "force": opts.Force && route == "activate"})
	url := strings.TrimSuffix(opts.GatewayURL, "/") + "/api/v1/fleet/playbooks/" + neturl.PathEscape(opts.PlaybookID) + "/" + route
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if opts.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+opts.APIKey)
	}
	if opts.Operator != "" {
		req.Header.Set("X-User", opts.Operator)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway returned %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var pb playbookRef
	if err := json.Unmarshal(raw, &pb); err != nil {
		return nil, fmt.Errorf("decoding the response: %w", err)
	}
	return &pb, nil
}

// doActivate promotes a draft. It holds back a version the judge has not approved unless
// force is set, and after the switch says whether the new version has a cert.
func doActivate(out io.Writer, opts activationOptions) error {
	pb, err := fetchPlaybookRef(opts.GatewayURL, opts.APIKey, opts.PlaybookID)
	if err != nil {
		return fmt.Errorf("reading version %s: %w", opts.PlaybookID, err)
	}
	if !pb.IsActive {
		if msg := activationRefusal(pb.PlaybookID, pb.JudgeVerdict, pb.JudgeModel, opts.Force); msg != "" {
			return fmt.Errorf("not activated: %s", msg)
		}
		// A waiver has to say why: the server refuses one with no reason, and this says so before it is sent.
		// --force over a version the judge approved is no waiver and needs none.
		if opts.Force && pb.JudgeVerdict != "APPROVE" && strings.TrimSpace(opts.Reason) == "" {
			return fmt.Errorf("not activated: this would be a waiver (the judge's verdict on %s is %s), and a waiver needs a reason: add --reason \"why the judge is being set aside\"",
				pb.PlaybookID, blankOr(pb.JudgeVerdict, "missing"))
		}
	}
	active, err := postActivation(opts, "activate")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Activated: %s  v%s  %s\n", active.PlaybookID, active.Version, active.Name)
	fmt.Fprintf(out, "Series:    %s\n", active.SeriesID)
	if line := judgeLine(pb); line != "" {
		fmt.Fprintln(out, line)
	}
	printCertNotice(out, opts, active)
	fmt.Fprintf(out, "\nIf it turns out worse, put the earlier version back:\n  faulttest vault playbook rollback %s --to <version> --reason \"...\"\n", active.SeriesID)
	return nil
}

// judgeLine says, after an activation, what the judge had said about the version and whether the activation was a
// WAIVER: one over a judge that had not approved it. It is decided from the verdict the version carried when it went
// live, not from whether --force was typed: --force over a version the judge approved is no waiver, and a person who
// types --force out of habit is told which it was. Nothing is said for a version that was already the active one, which
// the activation did not change.
func judgeLine(pb *playbookRef) string {
	if pb.IsActive {
		return ""
	}
	by := ""
	if pb.JudgeModel != "" {
		by = " (" + pb.JudgeModel + ")"
	}
	if pb.JudgeVerdict == "APPROVE" {
		return "Judge:     APPROVE" + by + ". Not a waiver."
	}
	verdict := blankOr(pb.JudgeVerdict, "no verdict")
	return "Judge:     " + verdict + by + ". THIS ACTIVATION IS A WAIVER: it went live over a judge that had not approved it.\n" +
		"           It is recorded as one, with your name and your reason. List the waivers: faulttest vault playbook history --forced"
}

// doRollback puts an earlier version of a series back. A system version is allowed.
func doRollback(out io.Writer, seriesID, to string, opts activationOptions) error {
	if strings.TrimSpace(opts.Reason) == "" {
		return fmt.Errorf("--reason is required: it is the record of why the version that was live is no longer")
	}
	versions, err := fetchSeriesVersions(opts.GatewayURL, opts.APIKey, seriesID)
	if err != nil {
		return err
	}
	target, err := resolveRollbackTarget(versions, to)
	if err != nil {
		return err
	}
	opts.PlaybookID = target.PlaybookID
	active, err := postActivation(opts, "rollback")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Rolled back: %s  v%s  %s  (%s)\n", active.PlaybookID, active.Version, active.Name, active.Source)
	fmt.Fprintf(out, "Series:      %s\n", active.SeriesID)
	fmt.Fprintf(out, "Reason:      %s\n", opts.Reason)
	printCertNotice(out, opts, active)
	return nil
}

func printCertNotice(out io.Writer, opts activationOptions, active *playbookRef) {
	certs, err := fetchAllCerts(opts.GatewayURL, opts.APIKey)
	if err != nil {
		fmt.Fprintf(out, "\n(could not read the stability certs: %v)\n", err)
		return
	}
	lines := certNoticeLines(certs, active.SeriesID, active.Version)
	if len(lines) == 0 {
		return
	}
	fmt.Fprintln(out)
	for _, l := range lines {
		fmt.Fprintln(out, l)
	}
	fmt.Fprintf(out, "Certify it: faulttest vault certify %s --conn <test database> --agent-conn <alias>\n", active.SeriesID)
}

// activationOptionsFrom takes the gateway, key and operator from the run flags, so that
// `activate --certify` and `rollback --certify` read one set of flags. The gateway
// defaults to the local one, as these commands always have.
func activationOptionsFrom(cfg *HarnessConfig) activationOptions {
	o := activationOptions{GatewayURL: cfg.GatewayURL, APIKey: cfg.GatewayAPIKey, Operator: cfg.OperatorID}
	if o.GatewayURL == "" {
		o.GatewayURL = "http://localhost:8080"
	}
	return o
}

// preflightCertify checks, before anything is switched, that the certification asked for
// can run: it would be a poor end to an activation that the certification then refuses.
func preflightCertify(cfg *HarnessConfig, allowProd bool) error {
	if cfg.DiagnosisModel == "" {
		return fmt.Errorf("--certify needs the diagnosis model (--agent-model or HELPDESK_MODEL_NAME): certs are kept per model")
	}
	if err := checkCertifyTarget(cfg, allowProd); err != nil {
		return fmt.Errorf("--certify cannot run, so nothing was changed: %w", err)
	}
	return nil
}

// The certification steps are variables so a test can see the order they run in without
// injecting a fault: the order is the point of --certify and --baseline.
var (
	runCertifyFn      = runCertify
	certifyBaselineFn = certifyBaseline
)

const activateUsage = `Usage: faulttest vault playbook activate <draft-id> [--reason R] [--force] [--certify [--baseline] --conn ... --agent-conn ... --infra-config ...]
  Run 'faulttest vault playbook list --drafts' to list pending draft IDs.
  A version is activated only when the judge approved it (faulttest vault playbook diff <id> --judge), unless --force.
  --force is a waiver and needs --reason: it is recorded, with who and why (faulttest vault playbook history --forced).
  --certify runs the stability batch on the new version and prints it against the one before.`

// activateCommand is a parsed `vault activate`.
type activateCommand struct {
	Opts      activationOptions
	Certify   bool
	Baseline  bool
	Cert      certifyOptions
	Cfg       *HarnessConfig
	RepeatSet bool
}

// parseActivateArgs reads the flags of `vault activate` (the run's flags too, so --certify
// can use them) and checks the combination. A bad combination is an error, not an exit,
// so it can be tested.
func parseActivateArgs(args []string) (*activateCommand, error) {
	fs := flag.NewFlagSet("vault activate", flag.ContinueOnError)
	var reason string
	var force, certify, baseline bool
	var copts certifyOptions
	fs.StringVar(&reason, "reason", "", "Why this version is being activated (recorded in the audit trail; required when --force sets the judge aside)")
	fs.BoolVar(&force, "force", false, "Activate a version the judge has not approved (REJECT, NEEDS_REVIEW or no verdict)")
	fs.BoolVar(&certify, "certify", false, "After activating, certify the new version against a test database (--conn, --agent-conn, --infra-config)")
	fs.BoolVar(&baseline, "baseline", false, "With --certify: first certify the version being replaced, if it has not been, so there is something to compare with")
	registerCertifyFlags(fs, &copts, false)
	cfg := loadConfig(fs, args)
	if fs.NArg() == 0 {
		return nil, fmt.Errorf("%s", activateUsage)
	}
	if baseline && !certify {
		return nil, fmt.Errorf("--baseline only makes sense with --certify")
	}
	opts := activationOptionsFrom(cfg)
	opts.PlaybookID, opts.Reason, opts.Force = fs.Arg(0), reason, force
	return &activateCommand{Opts: opts, Certify: certify, Baseline: baseline, Cert: copts, Cfg: cfg, RepeatSet: repeatWasSet(fs)}, nil
}

// runActivate does what `vault activate` asks, in the order that matters. With --certify
// the target is checked first, so a certification that would be refused is found before
// anything is switched; with --baseline the version in place is certified before the new
// one replaces it, since after the switch it cannot be run; the new version is then
// certified. An error after the switch says so: the version is live whether or not the
// certification went through.
func runActivate(out io.Writer, c *activateCommand) error {
	var series string
	if c.Certify {
		if err := preflightCertify(c.Cfg, c.Cert.AllowProd); err != nil {
			return err
		}
		pb, err := fetchPlaybookRef(c.Opts.GatewayURL, c.Opts.APIKey, c.Opts.PlaybookID)
		if err != nil {
			return fmt.Errorf("reading version %s: %w", c.Opts.PlaybookID, err)
		}
		series = pb.SeriesID
		if c.Baseline {
			if err := certifyBaselineFn(out, c.Cfg, series, c.Cfg.Repeat, c.RepeatSet, certifyOptions{AllowProd: c.Cert.AllowProd}); err != nil {
				return fmt.Errorf("baseline certification (nothing was switched): %w", err)
			}
		}
	}
	if err := doActivate(out, c.Opts); err != nil {
		return err
	}
	if c.Certify {
		fmt.Fprintln(out)
		if err := runCertifyFn(out, c.Cfg, series, c.Cfg.Repeat, c.RepeatSet, c.Cert); err != nil {
			return fmt.Errorf("the version is active, but its certification failed: %w", err)
		}
	}
	return nil
}

func vaultActivate(args []string) {
	c, err := parseActivateArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := runActivate(os.Stdout, c); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

const rollbackUsage = `Usage: faulttest vault playbook rollback <series-id> --to <version|playbook-id> --reason "..." [--operator WHO] [--certify ...]
  Puts an earlier version of the series back as the active one, a system version included.
  'faulttest vault playbook list <series-id>' lists the versions.`

// rollbackCommand is a parsed `vault rollback`.
type rollbackCommand struct {
	SeriesID, To string
	Opts         activationOptions
	Certify      bool
	Cert         certifyOptions
	Cfg          *HarnessConfig
	RepeatSet    bool
}

func parseRollbackArgs(args []string) (*rollbackCommand, error) {
	fs := flag.NewFlagSet("vault rollback", flag.ContinueOnError)
	var to, reason string
	var certify bool
	var copts certifyOptions
	fs.StringVar(&to, "to", "", "The version to put back: a version number (1.5) or a playbook ID. A system version is allowed")
	fs.StringVar(&reason, "reason", "", "Why (required, recorded in the audit trail)")
	fs.BoolVar(&certify, "certify", false, "After the rollback, certify the version put back (--conn, --agent-conn, --infra-config)")
	registerCertifyFlags(fs, &copts, false)
	cfg := loadConfig(fs, args)
	if fs.NArg() == 0 || to == "" {
		return nil, fmt.Errorf("%s", rollbackUsage)
	}
	seriesID := fs.Arg(0)
	if strings.HasPrefix(seriesID, "pb_") {
		return nil, fmt.Errorf("%q looks like a playbook ID, not a series ID: pass the series and --to the version", seriesID)
	}
	opts := activationOptionsFrom(cfg)
	opts.Reason = reason
	return &rollbackCommand{SeriesID: seriesID, To: to, Opts: opts, Certify: certify, Cert: copts, Cfg: cfg, RepeatSet: repeatWasSet(fs)}, nil
}

// runRollback puts the version back and, with --certify, certifies it. The target is
// checked before the switch, so a certification that would be refused is found first.
func runRollback(out io.Writer, c *rollbackCommand) error {
	if c.Certify {
		if err := preflightCertify(c.Cfg, c.Cert.AllowProd); err != nil {
			return err
		}
	}
	if err := doRollback(out, c.SeriesID, c.To, c.Opts); err != nil {
		return err
	}
	if c.Certify {
		fmt.Fprintln(out)
		if err := runCertifyFn(out, c.Cfg, c.SeriesID, c.Cfg.Repeat, c.RepeatSet, c.Cert); err != nil {
			return fmt.Errorf("the version is back, but its certification failed: %w", err)
		}
	}
	return nil
}

func vaultRollback(args []string) {
	c, err := parseRollbackArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		os.Exit(1)
	}
	if err := runRollback(os.Stdout, c); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
