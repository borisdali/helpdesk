package main

import (
	"flag"
	"fmt"
	"io"
	"os"
)

// certifyOptions are the flags of a certification that are not the run's own.
type certifyOptions struct {
	// AllowProd lets a target through that infrastructure.json puts in a production
	// environment, for a clone or test database that carries that label by mistake.
	AllowProd bool
	// DryRun prints the plan and stops.
	DryRun bool
}

// registerCertifyFlags adds the certification flags to a flag set that also takes the
// run's flags (loadConfig). --dry-run belongs to `vault certify` alone: on activate or
// rollback it would switch the version and then not certify it.
func registerCertifyFlags(fs *flag.FlagSet, opts *certifyOptions, withDryRun bool) {
	fs.BoolVar(&opts.AllowProd, "allow-prod-environment", false,
		"Allow a target that infrastructure.json puts in a production environment (only for a clone or test database that is labelled so by mistake)")
	if withDryRun {
		fs.BoolVar(&opts.DryRun, "dry-run", false, "Print what would be certified and stop")
	}
}

func repeatWasSet(fs *flag.FlagSet) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "repeat" {
			set = true
		}
	})
	return set
}

// vaultCertify implements `faulttest vault certify <series-id>`.
func vaultCertify(args []string) {
	fs := flag.NewFlagSet("vault certify", flag.ExitOnError)
	var opts certifyOptions
	registerCertifyFlags(fs, &opts, true)
	cfg := loadConfig(fs, args)
	if fs.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "Usage: faulttest vault certify <series-id> --conn <test database> --agent-conn <alias> --infra-config <file> [--repeat N] [--ids a,b] [--dry-run]")
		fmt.Fprintln(os.Stderr, "  Runs the series' faults N times each (default 5) through the gateway, records the stability certs and what")
		fmt.Fprintln(os.Stderr, "  the batch cost, and prints the active version against the one before it. It injects faults: the target must")
		fmt.Fprintln(os.Stderr, "  be a clone or a test database, tagged test or chaos in the infrastructure config, and not in a production")
		fmt.Fprintln(os.Stderr, "  environment (--allow-prod-environment overrides that last check).")
		os.Exit(1)
	}
	if err := runCertify(os.Stdout, cfg, fs.Arg(0), cfg.Repeat, repeatWasSet(fs), opts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

// baselineCertified reports whether every fault that exercises the series has a cost on
// record for the given version, that is whether the version has been through a batch.
func baselineCertified(cfg *HarnessConfig, series, version string) (bool, error) {
	cat, err := loadActiveCatalog(cfg)
	if err != nil {
		return false, err
	}
	faults := faultsForSeries(cat, series, cfg.FailureIDs)
	if len(faults) == 0 {
		return false, fmt.Errorf("no fault in the catalog exercises %s", series)
	}
	for _, f := range faults {
		costs, err := fetchCertCosts(cfg.GatewayURL, cfg.GatewayAPIKey, certFaultID(f, series), cfg.DiagnosisModel)
		if err != nil {
			return false, err
		}
		cur, _ := pickCostPair(costs, version)
		if cur == nil {
			return false, nil
		}
	}
	return true, nil
}

// certifyBaseline is the first half of `vault activate --certify --baseline`: the version
// in place is certified first when it has not been, so the version about to replace it has
// something to be compared with. The order matters: once the new version is active the
// old one cannot be run.
func certifyBaseline(out io.Writer, cfg *HarnessConfig, series string, runs int, explicit bool, opts certifyOptions) error {
	active, err := fetchActivePlaybook(cfg.GatewayURL, cfg.GatewayAPIKey, series)
	if err != nil {
		return fmt.Errorf("reading the active version of %s: %w", series, err)
	}
	done, err := baselineCertified(cfg, series, active.Version)
	if err != nil {
		return err
	}
	if done {
		fmt.Fprintf(out, "Baseline: %s %s already has a certification to compare with.\n\n", series, active.Version)
		return nil
	}
	fmt.Fprintf(out, "Baseline: %s %s has none, so it is certified before it is replaced.\n\n", series, active.Version)
	return runCertify(out, cfg, series, runs, explicit, opts)
}
