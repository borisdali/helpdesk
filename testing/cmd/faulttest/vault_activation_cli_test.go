package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestParseActivateArgs(t *testing.T) {
	c, err := parseActivateArgs([]string{"pb_new", "--reason", "adds the lock check", "--force", "--operator", "alice", "--gateway", "http://gw:1", "--api-key", "k"})
	if err != nil {
		t.Fatal(err)
	}
	o := c.Opts
	if o.PlaybookID != "pb_new" || o.Reason != "adds the lock check" || !o.Force || o.Operator != "alice" || o.GatewayURL != "http://gw:1" || o.APIKey != "k" {
		t.Errorf("options = %+v", o)
	}
	if c.Certify || c.Baseline || c.RepeatSet {
		t.Errorf("nothing about certifying was asked: %+v", c)
	}

	c, err = parseActivateArgs([]string{"--certify", "--baseline", "--repeat", "3", "--allow-prod-environment", "pb_new", "--conn", "x", "--agent-conn", "y"})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Certify || !c.Baseline || !c.RepeatSet || c.Cfg.Repeat != 3 || !c.Cert.AllowProd || c.Opts.PlaybookID != "pb_new" {
		t.Errorf("flags are read wherever they stand: %+v", c)
	}

	// The gateway defaults to the local one, as these commands always did.
	t.Setenv("FAULTTEST_GATEWAY_URL", "")
	if c, err := parseActivateArgs([]string{"pb_new"}); err != nil || c.Opts.GatewayURL != "http://localhost:8080" {
		t.Errorf("default gateway = %v %v", c, err)
	}

	if _, err := parseActivateArgs(nil); err == nil || !strings.Contains(err.Error(), "Usage: faulttest vault playbook activate") {
		t.Errorf("no draft id = %v, want the usage", err)
	}
	if _, err := parseActivateArgs([]string{"pb_new", "--baseline"}); err == nil || !strings.Contains(err.Error(), "--baseline only makes sense with --certify") {
		t.Errorf("--baseline alone = %v", err)
	}
}

func TestParseRollbackArgs(t *testing.T) {
	c, err := parseRollbackArgs([]string{"pbs_s", "--to", "1.5", "--reason", "1.6 was slower", "--operator", "bob", "--certify"})
	if err != nil {
		t.Fatal(err)
	}
	if c.SeriesID != "pbs_s" || c.To != "1.5" || c.Opts.Reason != "1.6 was slower" || c.Opts.Operator != "bob" || !c.Certify {
		t.Errorf("command = %+v", c)
	}
	if _, err := parseRollbackArgs([]string{"pbs_s", "--reason", "x"}); err == nil || !strings.Contains(err.Error(), "Usage: faulttest vault playbook rollback") {
		t.Errorf("no --to = %v, want the usage", err)
	}
	if _, err := parseRollbackArgs([]string{"--to", "1.5"}); err == nil {
		t.Error("no series is an error")
	}
	if _, err := parseRollbackArgs([]string{"pb_abc123", "--to", "1.5"}); err == nil || !strings.Contains(err.Error(), "looks like a playbook ID") {
		t.Errorf("a playbook id as the series = %v", err)
	}
}

// stubCertification replaces the certification steps with ones that record how many
// activations had reached the gateway when they ran, so the order can be checked without
// injecting a fault.
type stubCertification struct {
	baselineAt, certifyAt []int
	baselineErr, certErr  error
}

func stubCertify(t *testing.T, gw *fakeActivationGateway) *stubCertification {
	t.Helper()
	s := &stubCertification{}
	oldBase, oldCert := certifyBaselineFn, runCertifyFn
	t.Cleanup(func() { certifyBaselineFn, runCertifyFn = oldBase, oldCert })
	certifyBaselineFn = func(_ io.Writer, _ *HarnessConfig, _ string, _ int, _ bool, _ certifyOptions) error {
		s.baselineAt = append(s.baselineAt, len(gw.posted))
		return s.baselineErr
	}
	runCertifyFn = func(_ io.Writer, _ *HarnessConfig, series string, _ int, _ bool, _ certifyOptions) error {
		s.certifyAt = append(s.certifyAt, len(gw.posted))
		if series != "pbs_s" {
			t.Errorf("certified series %q, want the draft's own: pbs_s", series)
		}
		return s.certErr
	}
	return s
}

func activationFixture(t *testing.T) (*fakeActivationGateway, *HarnessConfig) {
	t.Helper()
	gw := newFakeActivationGateway(t,
		playbookRef{PlaybookID: "pb_old", SeriesID: "pbs_s", Version: "1.5", Name: "N", Source: "system", IsActive: true},
		playbookRef{PlaybookID: "pb_new", SeriesID: "pbs_s", Version: "1.6", Name: "N", JudgeVerdict: "APPROVE"})
	cfg := &HarnessConfig{}
	cfg.DiagnosisModel, cfg.InfraConfigPath, cfg.ConnStr, cfg.AgentConnStr = "m", infraWithEnvironments(t), "stage", "stage"
	return gw, cfg
}

func TestRunActivate_Order(t *testing.T) {
	gw, cfg := activationFixture(t)
	stub := stubCertify(t, gw)
	cmd := &activateCommand{Opts: activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_new"}, Certify: true, Baseline: true, Cfg: cfg}

	var out bytes.Buffer
	if err := runActivate(&out, cmd); err != nil {
		t.Fatalf("runActivate: %v\n%s", err, out.String())
	}
	if len(stub.baselineAt) != 1 || stub.baselineAt[0] != 0 {
		t.Errorf("the baseline must be certified before the switch (0 activations), ran at %v", stub.baselineAt)
	}
	if len(stub.certifyAt) != 1 || stub.certifyAt[0] != 1 {
		t.Errorf("the new version must be certified after the switch (1 activation), ran at %v", stub.certifyAt)
	}
	if !strings.Contains(out.String(), "Activated: pb_new") {
		t.Errorf("output:\n%s", out.String())
	}
}

func TestRunActivate_WithoutCertifyTouchesNothingElse(t *testing.T) {
	gw, cfg := activationFixture(t)
	stub := stubCertify(t, gw)
	cmd := &activateCommand{Opts: activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_new"}, Cfg: cfg}
	var out bytes.Buffer
	if err := runActivate(&out, cmd); err != nil {
		t.Fatal(err)
	}
	if len(stub.baselineAt)+len(stub.certifyAt) != 0 {
		t.Errorf("no certification was asked for: %v %v", stub.baselineAt, stub.certifyAt)
	}
}

// A target that cannot be certified is found before anything is switched, and so is a
// baseline that cannot be certified: neither leaves the new version live.
func TestRunActivate_RefusalsLeaveNothingSwitched(t *testing.T) {
	gw, cfg := activationFixture(t)
	stub := stubCertify(t, gw)
	var out bytes.Buffer

	prod := *cfg
	prod.ConnStr = "orders"
	cmd := &activateCommand{Opts: activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_new"}, Certify: true, Cfg: &prod}
	err := runActivate(&out, cmd)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || len(gw.posted) != 0 {
		t.Errorf("a prod target: err=%v posted=%v", err, gw.posted)
	}

	stub.baselineErr = errors.New("the target is down")
	cmd = &activateCommand{Opts: activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_new"}, Certify: true, Baseline: true, Cfg: cfg}
	err = runActivate(&out, cmd)
	if err == nil || !strings.Contains(err.Error(), "nothing was switched") || !strings.Contains(err.Error(), "the target is down") || len(gw.posted) != 0 {
		t.Errorf("a baseline that fails: err=%v posted=%v", err, gw.posted)
	}
	if len(stub.certifyAt) != 0 {
		t.Errorf("nothing was certified after a failed baseline: %v", stub.certifyAt)
	}

	// An unreviewed draft is refused before any certification runs too.
	gw2 := newFakeActivationGateway(t, playbookRef{PlaybookID: "pb_new", SeriesID: "pbs_s", Version: "1.6", Name: "N"})
	stub2 := stubCertify(t, gw2)
	cmd = &activateCommand{Opts: activationOptions{GatewayURL: gw2.srv.URL, PlaybookID: "pb_new"}, Certify: true, Cfg: cfg}
	if err := runActivate(&out, cmd); err == nil || !strings.Contains(err.Error(), "--force") || len(gw2.posted) != 0 || len(stub2.certifyAt) != 0 {
		t.Errorf("an unreviewed draft: err=%v posted=%v certified=%v", err, gw2.posted, stub2.certifyAt)
	}
}

// When the certification fails after the switch, the error says the version is live.
func TestRunActivate_CertificationFailsAfterTheSwitch(t *testing.T) {
	gw, cfg := activationFixture(t)
	stub := stubCertify(t, gw)
	stub.certErr = errors.New("no fault in the catalog exercises it")
	cmd := &activateCommand{Opts: activationOptions{GatewayURL: gw.srv.URL, PlaybookID: "pb_new"}, Certify: true, Cfg: cfg}
	var out bytes.Buffer
	err := runActivate(&out, cmd)
	if err == nil || !strings.Contains(err.Error(), "the version is active, but its certification failed") {
		t.Errorf("err = %v", err)
	}
	if len(gw.posted) != 1 {
		t.Errorf("the activation happened: %v", gw.posted)
	}
}

func TestRunRollback_Order(t *testing.T) {
	gw, cfg := activationFixture(t)
	stub := stubCertify(t, gw)
	cmd := &rollbackCommand{SeriesID: "pbs_s", To: "1.6", Opts: activationOptions{GatewayURL: gw.srv.URL, Reason: "r"}, Certify: true, Cfg: cfg}
	var out bytes.Buffer
	if err := runRollback(&out, cmd); err != nil {
		t.Fatalf("runRollback: %v\n%s", err, out.String())
	}
	if len(stub.certifyAt) != 1 || stub.certifyAt[0] != 1 {
		t.Errorf("the version put back is certified after the switch, ran at %v", stub.certifyAt)
	}

	// A prod target is refused before the switch.
	gw2, cfg2 := activationFixture(t)
	cfg2.ConnStr = "orders"
	stub2 := stubCertify(t, gw2)
	cmd = &rollbackCommand{SeriesID: "pbs_s", To: "1.6", Opts: activationOptions{GatewayURL: gw2.srv.URL, Reason: "r"}, Certify: true, Cfg: cfg2}
	if err := runRollback(&out, cmd); err == nil || len(gw2.posted) != 0 || len(stub2.certifyAt) != 0 {
		t.Errorf("a prod target: err=%v posted=%v", err, gw2.posted)
	}

	// And a rollback with no --certify certifies nothing.
	gw3, cfg3 := activationFixture(t)
	stub3 := stubCertify(t, gw3)
	cmd = &rollbackCommand{SeriesID: "pbs_s", To: "1.6", Opts: activationOptions{GatewayURL: gw3.srv.URL, Reason: "r"}, Cfg: cfg3}
	if err := runRollback(&out, cmd); err != nil || len(stub3.certifyAt) != 0 {
		t.Errorf("plain rollback: err=%v certified=%v", err, stub3.certifyAt)
	}
}
