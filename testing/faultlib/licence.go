package faultlib

// The licence: a fault that changes what it is run against (impact config, data or host, on a database) runs only on a
// target that is shown to be a VERIFIED CLONE, not the real server.
//
// This is SAFETY, and nothing else. Whether the clone is still like its source (size, age, drift) is FIDELITY: a measure for
// the report, not a gate.
//
// What shows a target is a clone. A restore drill is on record (internal/audit.DrillRecord) that
//   - is counted (verified, or verified with warnings) and not superseded by a later record;
//   - names this target as the clone: the drill's clone endpoint is the target's host:port;
//   - names a source at a DIFFERENT endpoint (and that source's endpoint in infrastructure.json today is not the target either);
//   - and carries the system identifier the target reports NOW, for both source and clone.
//
// A clone has the same system identifier as its source, so the identifier alone cannot tell them apart: that is why the
// endpoint is compared, and why the identifier is read from the live target and not taken from the record. Together they catch
// the two ways a licence goes wrong: a key repointed at the real server (the endpoint no longer matches), and another server
// answering at the clone's endpoint (the identifier no longer matches).
//
// The check fails closed: if the target's identifier cannot be read, or the drill records cannot be, the fault does not run.
//
// Exemptions, each said out loud in the log: a database tagged "lab" in infrastructure.json (aiHelpDesk's own disposable test
// databases), and the throwaway container --auto-db creates for itself. A tag is the customer's own statement and is as
// trustworthy as the tags test and chaos already are; the production-environment check still applies beside it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	neturl "net/url"
	"sort"
	"strings"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/infra"
	"helpdesk/testing/testutil"
)

// LabTag marks a database in infrastructure.json as one of aiHelpDesk's own disposable test databases, exempt from the licence.
const LabTag = "lab"

// LicenceError is why an injection was refused for want of a verified clone. Nothing was injected, and the target may be a
// real server, so a caller must NOT run the fault's teardown after it (RunFaultCycle does not).
type LicenceError struct {
	FaultID string
	Impact  string
	Target  string
	Reason  string
}

func (e *LicenceError) Error() string {
	return fmt.Sprintf("refusing to run %s (impact %s) on %s: %s\n"+
		"  A fault like this changes what it runs against, so it runs only on a clone whose restore drill is on record.\n"+
		"  Record one for this clone (helpdesk-client --drill-record, docs/RESTORE_OPS.md), or, if this is one of aiHelpDesk's own\n"+
		"  disposable test databases, tag it %q in infrastructure.json.", e.FaultID, e.Impact, e.Target, e.Reason, LabTag)
}

// IsLicenceError reports whether err is, or wraps, a LicenceError.
func IsLicenceError(err error) bool {
	var le *LicenceError
	return errors.As(err, &le)
}

// Licence is the proof that a target is a verified clone, or the fact that it is exempt.
type Licence struct {
	Exempt        bool
	Why           string // for an exemption
	DrillID       string
	CloneKey      string
	CloneEndpoint string
	SourceKey     string
	SystemID      string
	VerifiedAt    time.Time
}

// LicenceSources are what the check reads, replaceable so a test needs no database or gateway.
type LicenceSources struct {
	// SystemID reads the system identifier of the server answering at connStr.
	SystemID func(ctx context.Context, connStr string) (string, error)
	// Drills lists the current drill records of the system with that identifier, through the gateway.
	Drills func(ctx context.Context, gatewayURL, apiKey, systemID string) ([]audit.DrillRecord, error)
}

// DefaultLicenceSources reads the identifier with psql and the drills from the gateway's GET /api/v1/drills.
func DefaultLicenceSources() LicenceSources {
	return LicenceSources{
		SystemID: func(ctx context.Context, connStr string) (string, error) {
			return testutil.QueryString(ctx, connStr, "SELECT system_identifier FROM pg_control_system()")
		},
		Drills: fetchDrillsBySystem,
	}
}

func fetchDrillsBySystem(ctx context.Context, gatewayURL, apiKey, systemID string) ([]audit.DrillRecord, error) {
	q := neturl.Values{}
	q.Set("system_id", systemID)
	q.Set("current", "true")
	q.Set("limit", "500")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(gatewayURL, "/")+"/api/v1/drills?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the gateway answered %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out []audit.DrillRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("reading the drill records: %w", err)
	}
	return out, nil
}

// UseLicenceSources replaces what the check reads. For tests.
func (i *Injector) UseLicenceSources(s LicenceSources) {
	i.mu.Lock()
	i.licenceSrc = s
	i.mu.Unlock()
}

// checkLicence is the gate. It returns nil when the fault needs no clone, when the target is exempt, or when the target is
// shown to be a verified clone; otherwise a *LicenceError.
func (i *Injector) checkLicence(ctx context.Context, f Failure, phase string) error {
	if !f.NeedsClone() {
		return nil
	}
	// A teardown follows an injection this injector already licensed: it must not be blocked because the target could not be
	// re-verified a moment later (a config fault swaps the connection string and puts it back), or the fault would be left
	// injected. A teardown with no injection of its own in this process is checked like an injection.
	i.mu.Lock()
	already := i.licensed[f.ID]
	i.mu.Unlock()
	if phase == "teardown" && already {
		return nil
	}

	fail := func(target, reason string) error {
		return &LicenceError{FaultID: f.ID, Impact: f.EffectiveImpact(), Target: target, Reason: reason}
	}

	if i.cfg.AutoDB {
		slog.Info("licence not required: the target is the throwaway container --auto-db created", "fault", f.ID)
		i.markLicensed(f.ID)
		return nil
	}

	target := i.cfg.ConnStr
	var srv *infra.DBServer
	key := ""
	var cfg *infra.Config
	if i.cfg.InfraConfigPath != "" {
		if c, err := infra.Load(i.cfg.InfraConfigPath); err == nil {
			cfg = c
			if s, k, ok := c.FindDBByConnStr(i.cfg.ConnStr); ok {
				srv, key = s, k
			}
		}
	}
	if key != "" {
		target = key
	}
	if srv != nil && hasTag(srv.Tags, LabTag) {
		slog.Warn("licence waived: the target is tagged lab in infrastructure.json", "fault", f.ID, "target", key)
		i.markLicensed(f.ID)
		return nil
	}

	connStr := i.resolvedConnStr()
	if strings.TrimSpace(connStr) == "" {
		return fail("(no target)", "no target connection string is set, so there is nothing to show is a clone")
	}
	if i.cfg.GatewayURL == "" {
		return fail(target, "no gateway is configured to read the drill records from (--gateway), so it cannot be shown to be a clone")
	}

	i.mu.Lock()
	src := i.licenceSrc
	i.mu.Unlock()
	if src.SystemID == nil || src.Drills == nil {
		src = DefaultLicenceSources()
	}

	live, err := src.SystemID(ctx, connStr)
	if err != nil || strings.TrimSpace(live) == "" {
		return fail(target, fmt.Sprintf("its system identifier could not be read (%s), so it cannot be shown to be what a drill verified", oneLine(err)))
	}
	drills, err := src.Drills(ctx, i.cfg.GatewayURL, i.cfg.GatewayAPIKey, live)
	if err != nil {
		return fail(target, fmt.Sprintf("the drill records could not be read (%s), so it cannot be shown to be a verified clone", oneLine(err)))
	}

	lic, why := matchLicence(drills, live, connStr, cfg)
	if lic == nil {
		return fail(target, why)
	}
	slog.Info("licensed: the target is a verified clone", "fault", f.ID, "target", target, "drill", lic.DrillID, "verified", lic.VerifiedAt.Format(time.RFC3339))
	i.markLicensed(f.ID)
	return nil
}

// oneLine is an error's text on one line, so a multi-line tool error (psql's) does not break up the refusal around it.
func oneLine(err error) string {
	if err == nil {
		return "no identifier returned"
	}
	s := strings.Join(strings.Fields(err.Error()), " ")
	if len(s) > 220 {
		s = s[:219] + "…"
	}
	return s
}

func (i *Injector) markLicensed(faultID string) {
	i.mu.Lock()
	if i.licensed == nil {
		i.licensed = map[string]bool{}
	}
	i.licensed[faultID] = true
	i.mu.Unlock()
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

// matchLicence picks the newest drill that licenses the target, or says why none does.
func matchLicence(drills []audit.DrillRecord, live, connStr string, cfg *infra.Config) (*Licence, string) {
	targetEP := EndpointOf(connStr)
	var best *audit.DrillRecord
	reasons := map[string]int{}
	for idx := range drills {
		d := drills[idx]
		switch {
		case !d.Counted():
			reasons["not verified ("+d.Status+")"]++
		case d.CloneSystemID != live || d.SourceSystemID != live:
			reasons["a different system identifier"]++
		case d.CloneEndpoint == "" || d.SourceEndpoint == "":
			reasons["no endpoints recorded"]++
		case NormalizeEndpoint(d.CloneEndpoint) != targetEP:
			reasons["a clone at "+NormalizeEndpoint(d.CloneEndpoint)]++
		case NormalizeEndpoint(d.SourceEndpoint) == NormalizeEndpoint(d.CloneEndpoint):
			reasons["the source and the clone at one endpoint"]++
		case sourceNowAt(cfg, d.SourceKey, targetEP):
			reasons["the source "+d.SourceKey+" is now at this endpoint"]++
		default:
			if best == nil || d.RecordedAt.After(best.RecordedAt) {
				b := d
				best = &b
			}
		}
	}
	if best != nil {
		return &Licence{DrillID: best.DrillID, CloneKey: best.CloneKey, CloneEndpoint: best.CloneEndpoint,
			SourceKey: best.SourceKey, SystemID: live, VerifiedAt: drillTime(*best)}, ""
	}
	if len(drills) == 0 {
		return nil, fmt.Sprintf("no restore drill is on record for the system at %s (system identifier %s)", targetEP, live)
	}
	var parts []string
	for r, n := range reasons {
		parts = append(parts, fmt.Sprintf("%d with %s", n, r))
	}
	sort.Strings(parts)
	return nil, fmt.Sprintf("%d drill(s) are on record for this system, but none shows %s to be a verified clone: %s",
		len(drills), targetEP, strings.Join(parts, "; "))
}

func drillTime(d audit.DrillRecord) time.Time {
	if !d.FinishedAt.IsZero() {
		return d.FinishedAt
	}
	return d.RecordedAt
}

// sourceNowAt says whether the drill's source, as infrastructure.json has it today, is at the target's endpoint: a clone's
// key repointed at the real server, which the drill's own record of the clone's endpoint would not catch alone.
func sourceNowAt(cfg *infra.Config, sourceKey, targetEP string) bool {
	if cfg == nil || sourceKey == "" {
		return false
	}
	srv, ok := cfg.DBServers[sourceKey]
	if !ok {
		return false
	}
	return EndpointOf(srv.ResolvedConnectionString()) == targetEP
}

// EndpointOf is the normalized host:port of a libpq connection string (a key=value string or a URL), 5432 by default.
func EndpointOf(connStr string) string {
	connStr = strings.TrimSpace(connStr)
	var host, port string
	if strings.HasPrefix(connStr, "postgres://") || strings.HasPrefix(connStr, "postgresql://") {
		if u, err := neturl.Parse(connStr); err == nil {
			host, port = u.Hostname(), u.Port()
		}
	} else {
		for _, field := range strings.Fields(connStr) {
			k, v, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch k {
			case "host":
				host = v
			case "port":
				port = v
			}
		}
	}
	if port == "" {
		port = "5432"
	}
	return NormalizeEndpoint(net.JoinHostPort(host, port))
}

// NormalizeEndpoint lowercases a host:port, drops a trailing /database, and treats the loopback names as one, so that
// "localhost:5432", "127.0.0.1:5432" and "[::1]:5432" are the same place.
func NormalizeEndpoint(ep string) string {
	ep = strings.ToLower(strings.TrimSpace(ep))
	if i := strings.Index(ep, "/"); i >= 0 {
		ep = ep[:i]
	}
	host, port, err := net.SplitHostPort(ep)
	if err != nil {
		host, port = ep, "5432"
	}
	switch host {
	case "127.0.0.1", "::1", "0.0.0.0", "":
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}
