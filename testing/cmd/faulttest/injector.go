package main

import (
	"context"

	"helpdesk/testing/faultlib"
)

// Injector wraps faultlib.Injector, adapting the local Failure and
// HarnessConfig types so that package main does not duplicate injection
// logic.
//
// A fresh faultlib.Injector is built from cfg on every call rather than
// cached, because execConfig-type faults (e.g. db-auth-failure) mutate
// ConnStr on the config to swap in a bad DSN for the duration of the fault.
// The mutated value is copied back onto cfg so callers that read cfg.ConnStr
// directly afterward (e.g. {{connection_string}} prompt substitution, the
// origConn save/restore dance in main.go) see it.
//
// What cannot be rebuilt each time is the license's memory (which faults it has already passed): the teardown that follows an
// injection must not be refused because the target could not be re-verified a moment later, so one LicenseMemory is shared by
// every Injector built here.
type Injector struct {
	cfg        *HarnessConfig
	lastOutput string // see InjectOutput
	mem        *faultlib.LicenseMemory
	// sources replaces what the license reads, for tests; zero means the real ones.
	sources faultlib.LicenseSources
}

// NewInjector creates an Injector backed by cfg.
func NewInjector(cfg *HarnessConfig) *Injector {
	return &Injector{cfg: cfg, mem: &faultlib.LicenseMemory{}}
}

// fresh builds the faultlib.Injector for one call, sharing this one's license memory.
func (inj *Injector) fresh() (*faultlib.Injector, *faultlib.HarnessConfig) {
	lfCfg := toLFConfig(inj.cfg)
	fi := faultlib.NewInjector(lfCfg)
	if inj.mem == nil {
		inj.mem = &faultlib.LicenseMemory{}
	}
	fi.UseLicenseMemory(inj.mem)
	if inj.sources.SystemID != nil && inj.sources.Drills != nil {
		fi.UseLicenseSources(inj.sources)
	}
	return fi, lfCfg
}

// Inject activates a failure mode.
func (inj *Injector) Inject(ctx context.Context, f Failure) error {
	// f is already a faultlib.Failure (Failure is a type alias — item 7
	// dedup, v0.26); no conversion needed.
	fi, lfCfg := inj.fresh()
	err := fi.Inject(ctx, f)
	inj.cfg.ConnStr = lfCfg.ConnStr
	inj.lastOutput = fi.InjectOutput()
	return err
}

// LicenseUsed is the license the fault last ran under (a drill, or an exemption and why) and on what, if it ran under one. A fault
// that needs no clone has none.
func (inj *Injector) LicenseUsed(faultID string) (faultlib.License, bool) {
	return inj.mem.Used(faultID)
}

// InjectOutput is the output of the last Inject (faultlib.InjectOutputter):
// the wrapper builds a fresh faultlib.Injector per call, so it keeps the
// output itself.
func (inj *Injector) InjectOutput() string { return inj.lastOutput }

// Teardown deactivates a failure mode and restores normal state.
func (inj *Injector) Teardown(ctx context.Context, f Failure) error {
	fi, lfCfg := inj.fresh()
	err := fi.Teardown(ctx, f)
	inj.cfg.ConnStr = lfCfg.ConnStr
	return err
}
