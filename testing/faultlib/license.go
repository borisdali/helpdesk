package faultlib

// The license: a fault that changes what it is run against (impact config, data or host, on a database) runs only on a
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
// the two ways a license goes wrong: a key repointed at the real server (the endpoint no longer matches), and another server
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
	"sync"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/infra"
	"helpdesk/testing/testutil"
)

// LabTag marks a database in infrastructure.json as one of aiHelpDesk's own disposable test databases, exempt from the license.
const LabTag = "lab"

// LicenseError is why an injection was refused for want of a verified clone. Nothing was injected, and the target may be a
// real server, so a caller must NOT run the fault's teardown after it (RunFaultCycle does not).
type LicenseError struct {
	FaultID string
	Impact  string
	Target  string
	Reason  string
}

func (e *LicenseError) Error() string {
	return fmt.Sprintf("refusing to run %s (impact %s) on %s: %s\n"+
		"  A fault like this changes what it runs against, so it runs only on a clone whose restore drill is on record.\n"+
		"  Record one for this clone (helpdesk-client --drill-record, docs/RESTORE_OPS.md), or, if this is one of aiHelpDesk's own\n"+
		"  disposable test databases, tag it %q in infrastructure.json.", e.FaultID, e.Impact, e.Target, e.Reason, LabTag)
}

// IsLicenseError reports whether err is, or wraps, a LicenseError.
func IsLicenseError(err error) bool {
	var le *LicenseError
	return errors.As(err, &le)
}

// License is the proof that a target is a verified clone, or the fact that it is exempt.
type License struct {
	Exempt        bool
	Why           string // for an exemption: audit.ExerciseExemptLabTag or audit.ExerciseExemptAutoDB
	DrillID       string
	CloneKey      string
	CloneEndpoint string
	SourceKey     string
	SystemID      string
	VerifiedAt    time.Time
	// TargetKey and TargetEndpoint say what the fault ran on: its infrastructure key when it has one, and its host:port. They are
	// set whichever way the target was licensed, and are what an exercise records.
	TargetKey      string
	TargetEndpoint string
}

// LicenseSources are what the check reads, replaceable so a test needs no database or gateway.
type LicenseSources struct {
	// SystemID reads the system identifier of the server answering at connStr.
	SystemID func(ctx context.Context, connStr string) (string, error)
	// Drills lists the current drill records of the system with that identifier, through the gateway.
	Drills func(ctx context.Context, gatewayURL, apiKey, systemID string) ([]audit.DrillRecord, error)
}

// DefaultLicenseSources reads the identifier with psql and the drills from the gateway's GET /api/v1/drills.
func DefaultLicenseSources() LicenseSources {
	return LicenseSources{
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

// LicenseMemory remembers which faults an injection has been licensed for, so that the teardown that follows is not refused
// because the target could not be re-verified a moment later. It is shared by every Injector one run builds: the faulttest
// command builds a fresh Injector for each inject and teardown, and without a shared memory each would forget the last.
//
// It also keeps which license each fault ran under (a drill, or an exemption and why) and on what, because an exercise records it.
type LicenseMemory struct {
	mu   sync.Mutex
	used map[string]License
}

func (m *LicenseMemory) mark(id string, lic License) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.used == nil {
		m.used = map[string]License{}
	}
	m.used[id] = lic
}

func (m *LicenseMemory) has(id string) bool {
	_, ok := m.Used(id)
	return ok
}

// Used is the license the fault last ran under, if it ran under one. A fault that needs no clone never has one.
func (m *LicenseMemory) Used(id string) (License, bool) {
	if m == nil {
		return License{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	lic, ok := m.used[id]
	return lic, ok
}

// UseLicenseMemory makes the Injector remember, and read, licensed faults in m.
func (i *Injector) UseLicenseMemory(m *LicenseMemory) {
	i.mu.Lock()
	i.mem = m
	i.mu.Unlock()
}

// memory is the Injector's LicenseMemory, made on first use.
func (i *Injector) memory() *LicenseMemory {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.mem == nil {
		i.mem = &LicenseMemory{}
	}
	return i.mem
}

// UseLicenseSources replaces what the check reads. For tests.
func (i *Injector) UseLicenseSources(s LicenseSources) {
	i.mu.Lock()
	i.licenseSrc = s
	i.mu.Unlock()
}

// checkLicense is the gate. It returns nil when the fault needs no clone, when the target is exempt, or when the target is
// shown to be a verified clone; otherwise a *LicenseError.
func (i *Injector) checkLicense(ctx context.Context, f Failure, phase string) error {
	if !f.NeedsClone() {
		return nil
	}
	// A teardown follows an injection this injector already licensed: it must not be blocked because the target could not be
	// re-verified a moment later (a config fault swaps the connection string and puts it back), or the fault would be left
	// injected. A teardown with no injection of its own in this process is checked like an injection.
	if phase == "teardown" && i.memory().has(f.ID) {
		return nil
	}

	fail := func(target, reason string) error {
		return &LicenseError{FaultID: f.ID, Impact: f.EffectiveImpact(), Target: target, Reason: reason}
	}

	if i.cfg.AutoDB {
		slog.Info("license not required: the target is the throwaway container --auto-db created", "fault", f.ID)
		i.markLicensed(f.ID, License{Exempt: true, Why: audit.ExerciseExemptAutoDB, TargetEndpoint: targetEndpoint(i.cfg.ConnStr, nil, nil)})
		return nil
	}

	// The target is named by its infrastructure key when it has one, else by host:port: never the connection string, which
	// can carry a password and would be printed in the refusal, the log and the report.
	target := "(no target)"
	if strings.TrimSpace(i.cfg.ConnStr) != "" {
		target = EndpointOf(i.cfg.ConnStr)
	}
	var cfg *infra.Config
	var keys []string
	if i.cfg.InfraConfigPath != "" {
		if c, err := infra.Load(i.cfg.InfraConfigPath); err == nil {
			cfg = c
			keys = serversAt(c, i.cfg.ConnStr)
		}
	}
	if len(keys) > 0 {
		target = keys[0]
	}
	if allLab(cfg, keys) {
		slog.Warn("license waived: the target is tagged lab in infrastructure.json", "fault", f.ID, "target", target)
		i.markLicensed(f.ID, License{Exempt: true, Why: audit.ExerciseExemptLabTag, TargetKey: target, TargetEndpoint: targetEndpoint(i.cfg.ConnStr, cfg, keys)})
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
	src := i.licenseSrc
	i.mu.Unlock()
	if src.SystemID == nil || src.Drills == nil {
		src = DefaultLicenseSources()
	}

	live, err := src.SystemID(ctx, connStr)
	if err != nil || strings.TrimSpace(live) == "" {
		return fail(target, fmt.Sprintf("its system identifier could not be read (%s), so it cannot be shown to be what a drill verified", oneLine(err)))
	}
	drills, err := src.Drills(ctx, i.cfg.GatewayURL, i.cfg.GatewayAPIKey, live)
	if err != nil {
		return fail(target, fmt.Sprintf("the drill records could not be read (%s), so it cannot be shown to be a verified clone", oneLine(err)))
	}

	lic, why := matchLicense(drills, live, connStr, cfg)
	if lic == nil {
		return fail(target, why)
	}
	slog.Info("licensed: the target is a verified clone", "fault", f.ID, "target", target, "drill", lic.DrillID, "verified", lic.VerifiedAt.Format(time.RFC3339))
	lic.TargetKey, lic.TargetEndpoint = target, EndpointOf(connStr)
	i.markLicensed(f.ID, *lic)
	return nil
}

// targetEndpoint is the host:port a target is at: that of the infrastructure entry it names when it has one (a key has no address
// of its own), else its own. "" when there is nothing to read an address from.
func targetEndpoint(connStr string, cfg *infra.Config, keys []string) string {
	if cfg != nil && len(keys) > 0 {
		if r := cfg.DBServers[keys[0]].ResolvedConnectionString(); strings.TrimSpace(r) != "" {
			return EndpointOf(r)
		}
	}
	if strings.TrimSpace(connStr) == "" {
		return ""
	}
	return EndpointOf(connStr)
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

func (i *Injector) markLicensed(faultID string, lic License) { i.memory().mark(faultID, lic) }

// serversAt lists, sorted, the keys of every database in infrastructure.json that connStr names: by key, name or connection
// string, or by sitting at the same host:port. More than one is possible (the same server entered twice, or a lab copy and a
// real one behind the same address), and the lab exemption must not depend on which of them a map happens to yield first.
func serversAt(cfg *infra.Config, connStr string) []string {
	if cfg == nil || strings.TrimSpace(connStr) == "" {
		return nil
	}
	// The addresses the target is at: its own, when it is a connection string, and those of every entry it names by key,
	// name or connection string (a key has no address of its own).
	eps := map[string]bool{}
	if strings.Contains(connStr, "=") || strings.Contains(connStr, "://") {
		eps[EndpointOf(connStr)] = true
	}
	named := map[string]bool{}
	for key, db := range cfg.DBServers {
		if key == connStr || db.Name == connStr || db.ConnectionString == connStr {
			named[key] = true
			if r := db.ResolvedConnectionString(); strings.TrimSpace(r) != "" {
				eps[EndpointOf(r)] = true
			}
		}
	}
	var keys []string
	for key, db := range cfg.DBServers {
		r := db.ResolvedConnectionString()
		if named[key] || (strings.TrimSpace(r) != "" && eps[EndpointOf(r)]) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	return keys
}

// allLab says whether the target is exempt: it names at least one database in infrastructure.json, and EVERY one it names is
// tagged lab. A real server entered at the same address as a lab one means the address is not safely a lab database.
func allLab(cfg *infra.Config, keys []string) bool {
	if cfg == nil || len(keys) == 0 {
		return false
	}
	for _, k := range keys {
		if !hasTag(cfg.DBServers[k].Tags, LabTag) {
			return false
		}
	}
	return true
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

// matchLicense picks the newest drill that licenses the target, or says why none does.
// MatchLicense is the license's drill check, for a report to ask what the license would say about a connection without injecting
// anything: it is the function the injector itself calls, so a report and the license cannot disagree. It returns the license the
// drills give the target, or why none does. It does not know a `lab` tag: that is read from infrastructure.json by the injector.
func MatchLicense(drills []audit.DrillRecord, live, connStr string, cfg *infra.Config) (*License, string) {
	return matchLicense(drills, live, connStr, cfg)
}

func matchLicense(drills []audit.DrillRecord, live, connStr string, cfg *infra.Config) (*License, string) {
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
		return &License{DrillID: best.DrillID, CloneKey: best.CloneKey, CloneEndpoint: best.CloneEndpoint,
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
// "localhost:5432", "127.0.0.1:5432" and "[::1]:5432" are the same place. It is audit.NormalizeEndpoint, the one
// implementation: auditd checks an exercise's target against a drill's clone endpoint with the same rule the license uses.
func NormalizeEndpoint(ep string) string { return audit.NormalizeEndpoint(ep) }
