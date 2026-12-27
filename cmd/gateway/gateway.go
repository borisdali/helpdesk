package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2aclient"
	"github.com/google/uuid"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
	"helpdesk/internal/buildinfo"
	"helpdesk/internal/decisions"
	"helpdesk/internal/discovery"
	"helpdesk/internal/identity"
	"helpdesk/internal/infra"
	"helpdesk/internal/toolregistry"
)

// agentNameDB is the expected name for the database agent.
const agentNameDB = "postgres_database_agent"

// agentNameK8s is the expected name for the k8s agent.
const agentNameK8s = "k8s_agent"

// agentNameIncident is the expected name for the incident agent.
const agentNameIncident = "incident_agent"

// agentNameResearch is the expected name for the research agent.
const agentNameResearch = "research_agent"

// agentNameSysadmin is the expected name for the sysadmin agent.
const agentNameSysadmin = "sysadmin_agent"

// Gateway translates REST requests into A2A calls to sub-agents.
type Gateway struct {
	agents             map[string]*discovery.Agent
	clients            map[string]*a2aclient.Client
	infra              *infra.Config
	auditor            *audit.GatewayAuditor
	auditURL           string                                                   // URL to auditd service for governance queries
	auditAPIKey        string                                                   // Bearer token for authenticating proxy requests to auditd
	baseURL            string                                                   // Gateway's own public base URL (for building absolute links in notifications)
	identityProvider   identity.Provider                                        // resolves caller identity on every request
	authzr             *authz.Authorizer                                        // central per-route authorizer (nil = no authz)
	operatingMode      string                                                   // "readonly" or "fix"
	agentAPIKey        string                                                   // Bearer token sent to agent POST /tool/{name} endpoints
	toolRegistry       *toolregistry.Registry                                   // catalog of discovered tools
	plannerLLM         func(ctx context.Context, prompt string) (string, error) // injectable for tests
	usersFile          string                                                   // path to users.yaml; empty = dev/no-auth mode
	metrics            *GatewayMetrics                                          // Prometheus-compatible metrics endpoint
	crystalBall        bool                                                     // when true, bypass playbook guidance/chaining — for demo/comparison only
	decisionNotifier   *decisions.DecisionNotifier                              // nil = notifications disabled
	gitWebhookCfg      GitWebhookConfig
	entryPointCache    entryPointPlaybookCache // cached list for query-time playbook auto-selection
	diagnosisModel     string                  // HELPDESK_MODEL_NAME, used by trustNotYetEarnedForceGate's cert lookup; empty = check disabled, not "fail closed"
	autoIncidentBundle bool                    // when true, auto-trigger create_incident_bundle on a resolved/escalated entry-point run (v0.29 Phase 3); opt-in, default off

	// requireBreachJustification: a gate approval that acknowledges an objective
	// breach must say why (HELPDESK_REQUIRE_BREACH_JUSTIFICATION).
	requireBreachJustification bool
}

// NewGateway creates a Gateway and establishes A2A clients for each agent.
func NewGateway(agents map[string]*discovery.Agent) *Gateway {
	clients := make(map[string]*a2aclient.Client, len(agents))
	for name, agent := range agents {
		client, err := a2aclient.NewFromCard(context.Background(), agent.Card)
		if err != nil {
			slog.Warn("failed to create A2A client", "agent", name, "err", err)
			continue
		}
		clients[name] = client
		slog.Info("A2A client ready", "agent", name)
	}
	return &Gateway{agents: agents, clients: clients}
}

// SetPlannerLLM sets the LLM text completion function used by the fleet planner.
func (g *Gateway) SetPlannerLLM(fn func(ctx context.Context, prompt string) (string, error)) {
	g.plannerLLM = fn
}

// SetInfraConfig sets the infrastructure configuration for inventory queries.
func (g *Gateway) SetInfraConfig(config *infra.Config) {
	g.infra = config
}

// SetAuditor sets the audit logger for the gateway.
func (g *Gateway) SetAuditor(auditor *audit.GatewayAuditor) {
	g.auditor = auditor
}

// SetAuditURL sets the auditd service URL for governance queries.
func (g *Gateway) SetAuditURL(url string) {
	g.auditURL = url
}

// SetAuditAPIKey sets the Bearer token used when proxying requests to auditd.
func (g *Gateway) SetAuditAPIKey(key string) {
	g.auditAPIKey = key
}

// SetBaseURL sets the gateway's own public base URL, used to build absolute
// links in decision notifications (e.g. "https://helpdesk.corp").
func (g *Gateway) SetBaseURL(url string) {
	g.baseURL = strings.TrimSuffix(url, "/")
}

// SetDecisionNotifier configures the unified Decision Hub notifier.
// When cfg.WebhookURL and email fields are both empty this is a no-op.
func (g *Gateway) SetDecisionNotifier(cfg decisions.NotifierConfig) {
	if cfg.WebhookURL == "" && cfg.SMTPHost == "" {
		return
	}
	g.decisionNotifier = decisions.NewDecisionNotifier(cfg)
}

// SetAgentAPIKey sets the Bearer token sent to agent POST /tool/{name} endpoints.
// Must match a service-account api_key_hash in the agents' users.yaml.
func (g *Gateway) SetAgentAPIKey(key string) {
	g.agentAPIKey = key
}

// SetIdentityProvider sets the identity provider used to resolve caller identity.
func (g *Gateway) SetIdentityProvider(p identity.Provider) {
	g.identityProvider = p
}

// SetOperatingMode sets the operating mode.
func (g *Gateway) SetOperatingMode(mode string) {
	g.operatingMode = mode
}

// SetRequireBreachJustification makes a point-in-time approval that acknowledges
// an objective breach carry a justification (the request's reason). Off by default,
// so nothing changes for anyone on upgrade.
func (g *Gateway) SetRequireBreachJustification(on bool) {
	g.requireBreachJustification = on
}

// SetAuthorizer sets the central authorizer for per-route access control.
func (g *Gateway) SetAuthorizer(a *authz.Authorizer) {
	g.authzr = a
}

// SetToolRegistry sets the tool registry for direct tool call validation.
func (g *Gateway) SetToolRegistry(r *toolregistry.Registry) {
	g.toolRegistry = r
}

// SetUsersFile sets the path to the users YAML file (empty = dev/no-auth mode).
func (g *Gateway) SetUsersFile(path string) {
	g.usersFile = path
}

// SetMetrics sets the Prometheus-compatible metrics store for the gateway.
func (g *Gateway) SetMetrics(m *GatewayMetrics) {
	g.metrics = m
}

// SetCrystalBall enables crystal-ball mode: playbook guidance, structured output
// requirements, and escalation chaining are all bypassed. The agent receives
// only the operator's question and its tool set, with no expert scaffolding.
// Intended for demo and LLM benchmark comparisons only — not for production use.
func (g *Gateway) SetCrystalBall(enabled bool) {
	g.crystalBall = enabled
}

// SetAutoIncidentBundle enables the v0.29 incident-entity design's Phase 3
// auto-trigger: on a resolved/escalated entry-point playbook run, the gateway
// calls the incident agent's create_incident_bundle tool directly (bypassing
// the LLM) and the resulting bundle_path is recorded on the incidents row.
// Opt-in, default off — see docs/INCIDENTS.md.
func (g *Gateway) SetAutoIncidentBundle(enabled bool) {
	g.autoIncidentBundle = enabled
}

// SetDiagnosisModel records which LLM model the gateway's fleet of diagnosing
// agents is assumed to be running, for trustNotYetEarnedForceGate's
// fault-stability cert lookup. Deliberately no fallback default here (unlike
// the fleet planner's own model config) — an empty value means the check
// cannot run and fails open, not that some default model is assumed to be
// in use. Known limitation: assumes a single-model-per-deployment fleet; a
// deployment that genuinely runs different models per agent isn't
// represented by this single value.
func (g *Gateway) SetDiagnosisModel(model string) {
	g.diagnosisModel = model
}

// GatewayMetrics tracks gateway-level operational counters in Prometheus text format.
// It is thread-safe and uses no external library.
type GatewayMetrics struct {
	mu sync.Mutex
	// fabricationMismatches counts delegation_verification events where the
	// agent returned success but the audit trail has no matching tool executions,
	// partitioned by {agent, action_class}.
	fabricationMismatches map[string]int64
}

// NewGatewayMetrics creates an initialised GatewayMetrics.
func NewGatewayMetrics() *GatewayMetrics {
	return &GatewayMetrics{fabricationMismatches: make(map[string]int64)}
}

// recordFabricationMismatch increments the counter for the given agent and action class.
func (m *GatewayMetrics) recordFabricationMismatch(agent, actionClass string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := agent + "|" + actionClass
	m.fabricationMismatches[key]++
}

// ServeHTTP exposes the metrics in Prometheus text format at /metrics.
func (m *GatewayMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintf(w, "# HELP gateway_fabrication_mismatches_total Delegations where agent success had no matching audit-trail tool executions\n")
	fmt.Fprintf(w, "# TYPE gateway_fabrication_mismatches_total counter\n")
	for key, count := range m.fabricationMismatches {
		parts := strings.SplitN(key, "|", 2)
		agent, class := parts[0], ""
		if len(parts) == 2 {
			class = parts[1]
		}
		fmt.Fprintf(w, "gateway_fabrication_mismatches_total{agent=%q,action_class=%q} %d\n", agent, class, count)
	}
}

// resolveRequest extracts the verified principal and declared purpose from an
// HTTP request. Falls back to NoAuthProvider behaviour when no provider is set.
// The returned bool is true only when the caller explicitly declared a purpose.
func (g *Gateway) resolveRequest(r *http.Request, purposeFromBody, purposeNoteFromBody string) (identity.ResolvedPrincipal, string, string, bool, error) {
	// The authz middleware has already resolved and stored the principal in the
	// request context. Use it directly to avoid a second identity resolution.
	principal := authz.PrincipalFromContext(r.Context())

	purpose, purposeExplicit := identity.PurposeFromRequest(
		r.Header.Get("X-Purpose"),
		purposeFromBody,
	)
	purposeNote := r.Header.Get("X-Purpose-Note")
	if purposeNote == "" {
		purposeNote = purposeNoteFromBody
	}
	return principal, purpose, purposeNote, purposeExplicit, nil
}

// patternAgent returns the agent name to record in audit events for a given
// route pattern. Used by the auth wrapper so denied events carry the right agent.
func patternAgent(pattern string) string {
	switch {
	case strings.Contains(pattern, "/api/v1/db/"):
		return agentNameDB
	case strings.Contains(pattern, "/api/v1/k8s/"):
		return agentNameK8s
	case strings.Contains(pattern, "/api/v1/incidents"):
		return agentNameIncident
	case strings.Contains(pattern, "/api/v1/research"):
		return agentNameResearch
	default:
		return "gateway"
	}
}

// agentAliases maps short names (used in the /query endpoint) to internal
// agent names used for client lookup.
var agentAliases = map[string]string{
	"database": agentNameDB,
	"db":       agentNameDB,
	"k8s":      agentNameK8s,
	"incident": agentNameIncident,
	"research": agentNameResearch,
	"sysadmin": agentNameSysadmin,
	"host":     agentNameSysadmin,
}

// RegisterRoutes sets up the REST endpoint handlers.
func (g *Gateway) RegisterRoutes(mux *http.ServeMux) {
	// auth wraps a handler with per-pattern identity resolution and authorization.
	// The pattern is captured at registration time so r.Pattern need not be set.
	auth := func(pattern string, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			traceID := r.Header.Get("X-Trace-ID")
			if traceID == "" {
				traceID = audit.NewTraceIDWithPrefix("authz_")
			}

			var principal identity.ResolvedPrincipal
			if g.identityProvider != nil {
				var err error
				principal, err = g.identityProvider.Resolve(r)
				if err != nil {
					// Bad or unrecognized credential: fall through as anonymous and
					// let Authorize decide. AllowAnonymous routes pass; protected
					// routes still get 401 from the Authorize block below.
					slog.Debug("auth: unrecognized credential, treating as anonymous",
						"pattern", pattern, "err", err)
					principal = identity.ResolvedPrincipal{AuthMethod: "header"}
				}
			}
			if g.authzr != nil {
				if authErr := g.authzr.Authorize(pattern, principal); authErr != nil {
					status := http.StatusForbidden
					if errors.Is(authErr, authz.ErrUnauthorized) {
						status = http.StatusUnauthorized
					}
					slog.Info("authz: request denied",
						"pattern", pattern,
						"principal", principal.EffectiveID(),
						"anonymous", principal.IsAnonymous(),
						"err", authErr)
					g.recordAudit(r.Context(), &audit.GatewayRequest{
						TraceID:           traceID,
						Endpoint:          r.URL.Path,
						Method:            r.Method,
						Agent:             patternAgent(pattern),
						StartTime:         start,
						Duration:          time.Since(start),
						Status:            "denied",
						Error:             authErr.Error(),
						HTTPCode:          status,
						Principal:         principal.EffectiveID(),
						ResolvedPrincipal: principal,
					})
					writeError(w, status, authErr.Error())
					return
				}
			}
			h(w, r.WithContext(authz.WithPrincipal(r.Context(), principal)))
		}
	}

	mux.HandleFunc("GET /health", auth("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		hostname, _ := os.Hostname()
		fmt.Fprintf(w, "{\"status\":\"ok\",\"version\":%q,\"hostname\":%q}\n", buildinfo.Version, hostname) //nolint:errcheck
	}))
	// /metrics is unauthenticated (Prometheus scrapes do not carry auth tokens by default).
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		if g.metrics != nil {
			g.metrics.ServeHTTP(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("GET /api/v1/agents", auth("GET /api/v1/agents", g.handleListAgents))
	mux.HandleFunc("GET /api/v1/tools", auth("GET /api/v1/tools", g.handleListTools))
	mux.HandleFunc("GET /api/v1/tools/{toolName}", auth("GET /api/v1/tools/{toolName}", g.handleGetTool))
	mux.HandleFunc("GET /api/v1/roles", auth("GET /api/v1/roles", g.handleListRoles))
	mux.HandleFunc("POST /api/v1/query", auth("POST /api/v1/query", g.handleQuery))
	mux.HandleFunc("POST /api/v1/incidents", auth("POST /api/v1/incidents", g.handleCreateIncident))
	mux.HandleFunc("GET /api/v1/incidents", auth("GET /api/v1/incidents", g.handleListIncidents))
	mux.HandleFunc("GET /api/v1/incidents/{runID}", auth("GET /api/v1/incidents/{runID}", g.handleGetIncident))
	mux.HandleFunc("POST /api/v1/db/{tool}", auth("POST /api/v1/db/{tool}", g.handleDBTool))
	mux.HandleFunc("POST /api/v1/k8s/{tool}", auth("POST /api/v1/k8s/{tool}", g.handleK8sTool))
	mux.HandleFunc("POST /api/v1/research", auth("POST /api/v1/research", g.handleResearch))
	mux.HandleFunc("GET /api/v1/infrastructure", auth("GET /api/v1/infrastructure", g.handleListInfrastructure))
	mux.HandleFunc("GET /api/v1/databases", auth("GET /api/v1/databases", g.handleListDatabases))
	mux.HandleFunc("GET /api/v1/availability-ledger", auth("GET /api/v1/availability-ledger", g.handleAvailabilityLedger))
	mux.HandleFunc("POST /api/v1/drills", auth("POST /api/v1/drills", g.handleRecordDrill))
	mux.HandleFunc("GET /api/v1/drills", auth("GET /api/v1/drills", g.handleListDrills))
	mux.HandleFunc("GET /api/v1/drills/{id}", auth("GET /api/v1/drills/{id}", g.handleGetDrill))
	mux.HandleFunc("POST /api/v1/exercises", auth("POST /api/v1/exercises", g.handleRecordExercise))
	mux.HandleFunc("GET /api/v1/exercises", auth("GET /api/v1/exercises", g.handleListExercises))
	mux.HandleFunc("GET /api/v1/exercises/{id}", auth("GET /api/v1/exercises/{id}", g.handleGetExercise))
	// Captured faults (v0.37): proxied to auditd, which names the proposer and enforces the deciding role.
	mux.HandleFunc("POST /api/v1/captures", auth("POST /api/v1/captures", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/captures")
	}))
	mux.HandleFunc("GET /api/v1/captures", auth("GET /api/v1/captures", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/captures")
	}))
	mux.HandleFunc("GET /api/v1/captures/{captureID}", auth("GET /api/v1/captures/{captureID}", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/captures/"+url.PathEscape(r.PathValue("captureID")))
	}))
	mux.HandleFunc("POST /api/v1/captures/{captureID}/approve", auth("POST /api/v1/captures/{captureID}/approve", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/captures/"+url.PathEscape(r.PathValue("captureID"))+"/approve")
	}))
	mux.HandleFunc("POST /api/v1/captures/{captureID}/reject", auth("POST /api/v1/captures/{captureID}/reject", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/captures/"+url.PathEscape(r.PathValue("captureID"))+"/reject")
	}))
	mux.HandleFunc("POST /api/v1/admin/infra/register-db", auth("POST /api/v1/admin/infra/register-db", g.handleRegisterEphemeralDB))
	mux.HandleFunc("GET /api/v1/governance", auth("GET /api/v1/governance", g.handleGovernance))
	mux.HandleFunc("GET /api/v1/governance/policies", auth("GET /api/v1/governance/policies", g.handleGovernancePolicies))
	mux.HandleFunc("GET /api/v1/governance/explain", auth("GET /api/v1/governance/explain", g.handleGovernanceExplain))
	mux.HandleFunc("GET /api/v1/governance/events", auth("GET /api/v1/governance/events", g.handleGovernanceEvents))
	mux.HandleFunc("GET /api/v1/governance/events/{eventID}", auth("GET /api/v1/governance/events/{eventID}", g.handleGovernanceEvent))
	mux.HandleFunc("GET /api/v1/governance/approvals/pending", auth("GET /api/v1/governance/approvals/pending", g.handleGovernanceApprovalsPending))
	mux.HandleFunc("GET /api/v1/governance/approvals", auth("GET /api/v1/governance/approvals", g.handleGovernanceApprovals))
	mux.HandleFunc("POST /api/v1/governance/approvals/{approvalID}/approve", auth("POST /api/v1/governance/approvals/{approvalID}/approve", g.handleGovernanceApprovalApprove))
	mux.HandleFunc("POST /api/v1/governance/approvals/{approvalID}/deny", auth("POST /api/v1/governance/approvals/{approvalID}/deny", g.handleGovernanceApprovalDeny))
	mux.HandleFunc("GET /api/v1/governance/verify", auth("GET /api/v1/governance/verify", g.handleGovernanceVerify))
	mux.HandleFunc("GET /api/v1/governance/journeys", auth("GET /api/v1/governance/journeys", g.handleGovernanceJourneys))
	mux.HandleFunc("GET /api/v1/governance/govbot/runs", auth("GET /api/v1/governance/govbot/runs", g.handleGovernanceGovbotRuns))

	// Fleet job planner and snapshot refresh
	mux.HandleFunc("POST /api/v1/fleet/plan", auth("POST /api/v1/fleet/plan", g.handleFleetPlan))
	mux.HandleFunc("POST /api/v1/fleet/snapshot", auth("POST /api/v1/fleet/snapshot", g.handleFleetSnapshot))
	mux.HandleFunc("POST /api/v1/fleet/review", auth("POST /api/v1/fleet/review", g.handleFleetReview))
	// Upload endpoints (operator file uploads for agent analysis, e.g. PostgreSQL log files)
	mux.HandleFunc("POST /api/v1/fleet/uploads", auth("POST /api/v1/fleet/uploads", g.handleUploadCreate))
	mux.HandleFunc("GET /api/v1/fleet/uploads/{uploadID}", auth("GET /api/v1/fleet/uploads/{uploadID}", g.handleUploadGet))
	mux.HandleFunc("GET /api/v1/fleet/uploads/{uploadID}/content", auth("GET /api/v1/fleet/uploads/{uploadID}/content", g.handleUploadGetContent))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/from-trace", auth("POST /api/v1/fleet/playbooks/from-trace", g.handlePlaybookFromTrace))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/import", auth("POST /api/v1/fleet/playbooks/import", g.handlePlaybookImport))
	mux.HandleFunc("POST /api/v1/fleet/playbooks", auth("POST /api/v1/fleet/playbooks", g.handlePlaybookCreate))
	mux.HandleFunc("GET /api/v1/fleet/playbooks", auth("GET /api/v1/fleet/playbooks", g.handlePlaybookList))
	mux.HandleFunc("GET /api/v1/fleet/playbooks/{playbookID}", auth("GET /api/v1/fleet/playbooks/{playbookID}", g.handlePlaybookGet))
	mux.HandleFunc("PUT /api/v1/fleet/playbooks/{playbookID}", auth("PUT /api/v1/fleet/playbooks/{playbookID}", g.handlePlaybookUpdate))
	mux.HandleFunc("DELETE /api/v1/fleet/playbooks/{playbookID}", auth("DELETE /api/v1/fleet/playbooks/{playbookID}", g.handlePlaybookDelete))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{playbookID}/activate", auth("POST /api/v1/fleet/playbooks/{playbookID}/activate", g.handlePlaybookActivate))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{playbookID}/rollback", auth("POST /api/v1/fleet/playbooks/{playbookID}/rollback", g.handlePlaybookRollback))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{playbookID}/judge-verdict", auth("POST /api/v1/fleet/playbooks/{playbookID}/judge-verdict", g.handlePlaybookSetJudgeVerdict))
	mux.HandleFunc("POST /api/v1/fleet/playbooks/{playbookID}/run", auth("POST /api/v1/fleet/playbooks/{playbookID}/run", g.handlePlaybookRun))
	mux.HandleFunc("GET /api/v1/fleet/playbooks/{playbookID}/runs", auth("GET /api/v1/fleet/playbooks/{playbookID}/runs", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("playbookID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id+"/runs")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbooks/{playbookID}/stats", auth("GET /api/v1/fleet/playbooks/{playbookID}/stats", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("playbookID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbooks/"+id+"/stats")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs", auth("GET /api/v1/fleet/playbook-runs", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs")
	}))
	mux.HandleFunc("PATCH /api/v1/fleet/playbook-runs/{runID}", auth("PATCH /api/v1/fleet/playbook-runs/{runID}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id)
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}", auth("GET /api/v1/fleet/playbook-runs/{runID}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id)
	}))
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/proceed", auth("POST /api/v1/fleet/playbook-runs/{runID}/proceed", g.handlePlaybookRunProceed))
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation", auth("POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation", g.handleProceedEscalation))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/events", auth("GET /api/v1/fleet/playbook-runs/{runID}/events", g.handlePlaybookRunEvents))
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/feedback", auth("POST /api/v1/fleet/playbook-runs/{runID}/feedback", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/feedback")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/feedback", auth("GET /api/v1/fleet/playbook-runs/{runID}/feedback", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/feedback")
	}))
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/request-feedback", auth("POST /api/v1/fleet/playbook-runs/{runID}/request-feedback", g.handleRequestFeedback))
	mux.HandleFunc("POST /api/v1/fleet/playbook-runs/{runID}/evaluation", auth("POST /api/v1/fleet/playbook-runs/{runID}/evaluation", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/evaluation")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/usage", auth("GET /api/v1/fleet/playbook-runs/{runID}/usage", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/usage")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/evaluation", auth("GET /api/v1/fleet/playbook-runs/{runID}/evaluation", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/evaluation")
	}))
	mux.HandleFunc("GET /api/v1/fleet/series/{seriesID}/version-stats", auth("GET /api/v1/fleet/series/{seriesID}/version-stats", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("seriesID")
		g.proxyToAuditd(w, r, "/v1/fleet/series/"+id+"/version-stats")
	}))
	mux.HandleFunc("GET /api/v1/fleet/calibration", auth("GET /api/v1/fleet/calibration", func(w http.ResponseWriter, r *http.Request) {
		path := "/v1/fleet/calibration"
		if sid := r.URL.Query().Get("series_id"); sid != "" {
			path += "?series_id=" + sid
		}
		g.proxyToAuditd(w, r, path)
	}))
	mux.HandleFunc("GET /api/v1/fleet/fault-run-history", auth("GET /api/v1/fleet/fault-run-history", func(w http.ResponseWriter, r *http.Request) {
		path := "/v1/fleet/fault-run-history"
		q := r.URL.Query()
		var parts []string
		if v := q.Get("since_days"); v != "" {
			parts = append(parts, "since_days="+v)
		}
		if v := q.Get("fault_id"); v != "" {
			parts = append(parts, "fault_id="+v)
		}
		if len(parts) > 0 {
			path += "?" + strings.Join(parts, "&")
		}
		g.proxyToAuditd(w, r, path)
	}))

	// Fault triage consistency certification (--repeat N results from faulttest).
	mux.HandleFunc("POST /api/v1/fleet/fault-stability", auth("POST /api/v1/fleet/fault-stability", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/fault-stability")
	}))
	mux.HandleFunc("GET /api/v1/fleet/fault-stability", auth("GET /api/v1/fleet/fault-stability", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/fault-stability")
	}))
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{faultID}", auth("GET /api/v1/fleet/fault-stability/{faultID}", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/fault-stability/"+r.PathValue("faultID"))
	}))
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{faultID}/history", auth("GET /api/v1/fleet/fault-stability/{faultID}/history", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/fault-stability/"+r.PathValue("faultID")+"/history")
	}))
	mux.HandleFunc("GET /api/v1/fleet/fault-stability/{faultID}/cost", auth("GET /api/v1/fleet/fault-stability/{faultID}/cost", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/fault-stability/"+r.PathValue("faultID")+"/cost")
	}))

	// Site notes: what a named person knows about the system a database serves.
	// auditd owns the rules (born-confirmed, who may confirm); the gateway forwards
	// the caller's X-User so they are applied to the right person.
	mux.HandleFunc("POST /api/v1/fleet/site-notes", auth("POST /api/v1/fleet/site-notes", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes")
	}))
	mux.HandleFunc("GET /api/v1/fleet/site-notes", auth("GET /api/v1/fleet/site-notes", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes")
	}))
	mux.HandleFunc("GET /api/v1/fleet/site-notes/{noteID}", auth("GET /api/v1/fleet/site-notes/{noteID}", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes/"+r.PathValue("noteID"))
	}))
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{noteID}/confirm", auth("POST /api/v1/fleet/site-notes/{noteID}/confirm", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes/"+r.PathValue("noteID")+"/confirm")
	}))
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{noteID}/retire", auth("POST /api/v1/fleet/site-notes/{noteID}/retire", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes/"+r.PathValue("noteID")+"/retire")
	}))
	mux.HandleFunc("POST /api/v1/fleet/site-notes/{noteID}/redact", auth("POST /api/v1/fleet/site-notes/{noteID}/redact", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/fleet/site-notes/"+r.PathValue("noteID")+"/redact")
	}))

	// Postmortem closures: a named person's decision about what came of an incident's breach.
	mux.HandleFunc("POST /api/v1/postmortem/closures", auth("POST /api/v1/postmortem/closures", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/postmortem/closures")
	}))
	mux.HandleFunc("GET /api/v1/postmortem/closures", auth("GET /api/v1/postmortem/closures", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/postmortem/closures")
	}))

	// Decision Hub — unified view and resolution across all decision types.
	mux.HandleFunc("GET /api/v1/decisions", auth("GET /api/v1/decisions", g.handleGetDecisions))
	mux.HandleFunc("GET /api/v1/decisions/{id}", auth("GET /api/v1/decisions/{id}", g.handleGetDecision))
	mux.HandleFunc("POST /api/v1/decisions/{id}/resolve", auth("POST /api/v1/decisions/{id}/resolve", g.handleResolveDecision))

	// Git webhook adapter — HMAC-validated, no Bearer auth required.
	mux.HandleFunc("POST /api/v1/webhooks/git", g.handleGitWebhook)
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/steps", auth("GET /api/v1/fleet/playbook-runs/{runID}/steps", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/steps")
	}))
	mux.HandleFunc("GET /api/v1/fleet/playbook-runs/{runID}/pending-step", auth("GET /api/v1/fleet/playbook-runs/{runID}/pending-step", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("runID")
		g.proxyToAuditd(w, r, "/v1/fleet/playbook-runs/"+id+"/pending-step")
	}))

	// Tool result query endpoint (read-only proxy to auditd)
	mux.HandleFunc("GET /api/v1/tool-results", auth("GET /api/v1/tool-results", func(w http.ResponseWriter, r *http.Request) {
		g.proxyToAuditd(w, r, "/v1/tool-results")
	}))

	// Fleet runner job visibility endpoints
	mux.HandleFunc("POST /api/v1/fleet/jobs", auth("POST /api/v1/fleet/jobs", g.handleFleetCreateJob))
	mux.HandleFunc("GET /api/v1/fleet/jobs", auth("GET /api/v1/fleet/jobs", g.handleFleetListJobs))
	mux.HandleFunc("GET /api/v1/fleet/jobs/{jobID}", auth("GET /api/v1/fleet/jobs/{jobID}", g.handleFleetGetJob))
	mux.HandleFunc("GET /api/v1/fleet/jobs/{jobID}/servers", auth("GET /api/v1/fleet/jobs/{jobID}/servers", g.handleFleetGetJobServers))
	mux.HandleFunc("GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}", auth("GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}", g.handleFleetGetServer))
	mux.HandleFunc("GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}/steps", auth("GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}/steps", g.handleFleetGetServerSteps))
	mux.HandleFunc("GET /api/v1/fleet/jobs/{jobID}/approval/{approvalID}", auth("GET /api/v1/fleet/jobs/{jobID}/approval/{approvalID}", g.handleFleetGetJobApproval))
}

// --- Handlers ---

func (g *Gateway) handleQuery(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Agent       string `json:"agent"`
		Message     string `json:"message"`
		Query       string `json:"query"`        // alias for message; both are accepted
		User        string `json:"user"`         // caller identity recorded in the audit trail
		Purpose     string `json:"purpose"`      // why this request is being made
		PurposeNote string `json:"purpose_note"` // optional free-text (e.g. incident number)
		ContextID   string `json:"context_id"`   // agent session context for multi-turn continuity
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Message == "" {
		req.Message = req.Query
	}
	if req.Message == "" {
		writeError(w, http.StatusBadRequest, `"message" (or "query") is required`)
		return
	}

	// Bridge JSON body "user" into the canonical X-User header so that
	// proxyToAgentWithTool can read a single source of truth.
	// The header takes precedence if both are supplied.
	if req.User != "" && r.Header.Get("X-User") == "" {
		r.Header.Set("X-User", req.User)
	}
	// Bridge purpose fields into headers so proxyToAgentWithTool has one place to read them.
	if req.Purpose != "" && r.Header.Get("X-Purpose") == "" {
		r.Header.Set("X-Purpose", req.Purpose)
	}
	if req.PurposeNote != "" && r.Header.Get("X-Purpose-Note") == "" {
		r.Header.Set("X-Purpose-Note", req.PurposeNote)
	}

	// Generate the trace ID here — before routing — so the delegation_decision
	// event and the subsequent gateway_request event share the same trace ID.
	// proxyToAgentWithTool will reuse the header value rather than generating a new one.
	traceID := audit.NewTraceID()
	r.Header.Set("X-Trace-ID", traceID)

	var agentName string
	var playbookSeriesID string

	if req.Agent == "" {
		// No agent specified: try a deterministic keyword pre-filter against
		// entry-point playbook symptoms first (cheap, no LLM call); fall back
		// to LLM routing, which also considers playbooks. Requires plannerLLM
		// to be configured for the LLM fallback.
		pbs, pbErr := g.entryPointPlaybooks(r.Context())
		if pbErr != nil {
			// auditd unreachable/unconfigured: treat as "no playbooks
			// available" and proceed exactly as before — never a hard failure.
			pbs = nil
		}

		var decision *RoutingDecision
		if pb, symptom, score, ok := matchPlaybookByKeywords(req.Message, pbs); ok {
			decision = &RoutingDecision{
				Agent:              pb.AgentName,
				RequestCategory:    categoryForAgent(pb.AgentName),
				Confidence:         score,
				UserIntent:         req.Message,
				ReasoningChain:     []string{"keyword pre-filter matched symptom: " + symptom},
				PlaybookSeriesID:   pb.SeriesID,
				PlaybookConfidence: score,
			}
		} else {
			var err error
			decision, err = g.routeWithLLM(r.Context(), req.Message, pbs)
			if err != nil {
				writeError(w, http.StatusServiceUnavailable, "agent routing failed: "+err.Error()+
					" — set \"agent\" explicitly or configure HELPDESK_MODEL_VENDOR/HELPDESK_MODEL_NAME/HELPDESK_API_KEY")
				return
			}
		}

		agentName = decision.Agent
		playbookSeriesID = decision.PlaybookSeriesID

		// Record the routing decision as a delegation_decision audit event.
		resolvedPrincipal, _, _, _, _ := g.resolveRequest(r, "", "")
		g.recordRoutingDecision(r.Context(), traceID, resolvedPrincipal, decision)

		slog.Info("gateway: LLM routing decision",
			"agent", decision.Agent,
			"confidence", decision.Confidence,
			"category", decision.RequestCategory,
			"playbook_series_id", decision.PlaybookSeriesID,
			"trace_id", traceID,
		)
	} else {
		// Explicit agent: resolve via alias table. Playbook selection never
		// applies here — an explicit agent request always proxies directly.
		var ok bool
		agentName, ok = agentAliases[req.Agent]
		if !ok {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown agent %q (valid: database, db, k8s, sysadmin, host, incident, research)", req.Agent))
			return
		}
	}

	if playbookSeriesID != "" {
		g.runQueryViaPlaybook(w, r, playbookSeriesID, req.Message, req.ContextID, agentName)
		return
	}
	g.proxyToAgent(w, r, agentName, req.ContextID, req.Message)
}

func (g *Gateway) handleListTools(w http.ResponseWriter, r *http.Request) {
	if g.toolRegistry == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"tools":   []any{},
			"message": "Tool registry not available.",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tools": g.toolRegistry.List(),
		"count": len(g.toolRegistry.List()),
	})
}

func (g *Gateway) handleGetTool(w http.ResponseWriter, r *http.Request) {
	toolName := r.PathValue("toolName")
	if g.toolRegistry == nil {
		writeError(w, http.StatusServiceUnavailable, "tool registry not available")
		return
	}
	entry, ok := g.toolRegistry.Get(toolName)
	if !ok {
		writeError(w, http.StatusNotFound, "tool not found: "+toolName)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (g *Gateway) handleListRoles(w http.ResponseWriter, r *http.Request) {
	type roleEntry struct {
		Name   string   `json:"name"`
		Grants []string `json:"grants"`
	}

	var roles []roleEntry
	adminRole := "admin"
	enforcing := false

	if g.authzr != nil {
		adminRole = g.authzr.AdminRole()
		enforcing = g.authzr.IsEnforcing()
		grants := g.authzr.RoleGrants()
		roleNames := make([]string, 0, len(grants))
		for name := range grants {
			roleNames = append(roleNames, name)
		}
		sort.Strings(roleNames)
		for _, name := range roleNames {
			roles = append(roles, roleEntry{Name: name, Grants: grants[name]})
		}
	}
	if roles == nil {
		roles = []roleEntry{}
	}

	aliases := map[string]string{}
	if ap, ok := g.identityProvider.(interface{ RoleAliases() map[string]string }); ok {
		aliases = ap.RoleAliases()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"roles":      roles,
		"admin_role": adminRole,
		"aliases":    aliases,
		"enforcing":  enforcing,
	})
}

func (g *Gateway) handleListAgents(w http.ResponseWriter, r *http.Request) {
	type agentInfo struct {
		Name        string           `json:"name"`
		InvokeURL   string           `json:"invoke_url"`
		Description string           `json:"description,omitempty"`
		Version     string           `json:"version,omitempty"`
		Skills      []a2a.AgentSkill `json:"skills,omitempty"`
	}

	var agents []agentInfo
	for _, agent := range g.agents {
		info := agentInfo{
			Name:      agent.Name,
			InvokeURL: agent.InvokeURL,
		}
		if agent.Card != nil {
			info.Description = agent.Card.Description
			info.Version = agent.Card.Version
			info.Skills = agent.Card.Skills
		}
		agents = append(agents, info)
	}
	writeJSON(w, http.StatusOK, agents)
}

func (g *Gateway) handleCreateIncident(w http.ResponseWriter, r *http.Request) {
	var args map[string]any
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	prompt := buildToolPrompt("create_incident_bundle", args)
	g.proxyToAgent(w, r, agentNameIncident, "", prompt)
}

// handleListIncidents handles GET /api/v1/incidents — a thin proxy to
// auditd's GET /v1/incidents (v0.29 incident-entity design; see
// docs/INCIDENTS.md), which lists real+faulttest incidents together with
// origin/status/attribution/bundle_path/draft_playbook_id, filterable by
// ?origin=&status=&attribution=&limit=.
//
// This used to LLM-mediate a "list bundles" prompt to the incident agent's
// own legacy incidents.json flat-file index (proxyToAgent, agentNameIncident)
// — repurposed rather than left in place: nothing in this codebase's
// production callers (grepped cmd/srebot, testing/, docs) ever consumed that
// response, which was itself just the agent's free-form narration, not
// structured data a caller could have reliably parsed anyway.
func (g *Gateway) handleListIncidents(w http.ResponseWriter, r *http.Request) {
	g.proxyToAuditd(w, r, "/v1/incidents")
}

// checkOperatingMode returns false and writes a 403 if the current operating
// mode blocks the action class of toolName. Call this at the start of direct
// tool handlers before dispatching to an agent.
func (g *Gateway) checkOperatingMode(w http.ResponseWriter, r *http.Request, toolName string) bool {
	if g.operatingMode != "readonly-governed" {
		return true
	}
	class := audit.ClassifyTool(toolName)
	if class == audit.ActionWrite || class == audit.ActionDestructive {
		start := time.Now()
		traceID := r.Header.Get("X-Trace-ID")
		if traceID == "" {
			traceID = audit.NewTraceIDWithPrefix("mode_")
		}
		errMsg := fmt.Sprintf("operating mode %q: write and destructive operations are blocked", g.operatingMode)
		principal := authz.PrincipalFromContext(r.Context())
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			ToolName:          toolName,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "denied",
			Error:             errMsg,
			HTTPCode:          http.StatusForbidden,
			Principal:         principal.EffectiveID(),
			ResolvedPrincipal: principal,
		})
		writeError(w, http.StatusForbidden, errMsg)
		return false
	}
	return true
}

// checkApprovalMode enforces the approval mode stored in the request context.
// Returns (true, errorMessage) when the call should be blocked.
// Returns (false, "") when the call is allowed.
//
// Modes:
//
//	"auto"   — always allowed (current default behavior)
//	"session" — allowed only when context carries a valid ApprovalSession
//	             covering the tool's action class
//	"manual"  — write/destructive tools are blocked (agent is read-only)
func (g *Gateway) checkApprovalMode(ctx context.Context, toolName string) (blocked bool, msg string) {
	approvalCtx, ok := ctx.Value(ctxKeyApprovalSession).(approvalContext)
	if !ok || approvalCtx.mode == "" || approvalCtx.mode == "auto" {
		return false, ""
	}

	class := audit.ClassifyTool(toolName)
	if !class.IsApprovalRequired() {
		return false, "" // reads are always allowed regardless of mode
	}

	switch approvalCtx.mode {
	case "manual":
		return true, fmt.Sprintf(
			"approval_mode=manual: tool %q (%s) requires explicit approval — "+
				"run in session mode with a valid approval session or obtain per-step approval",
			toolName, class)

	case "session":
		if approvalCtx.sessionID == "" {
			return true, fmt.Sprintf(
				"approval_mode=session: tool %q (%s) requires an approval session — "+
					"supply approval_session in the run request",
				toolName, class)
		}
		if g.auditURL == "" {
			// Cannot validate without auditd; fail safe.
			return true, "approval_mode=session: cannot validate session — auditd not configured"
		}
		sess, err := g.fetchApprovalSession(ctx, approvalCtx.sessionID)
		if err != nil || sess == nil {
			return true, fmt.Sprintf(
				"approval_mode=session: session %q not found or error: %v",
				approvalCtx.sessionID, err)
		}
		if !sess.IsValid(class) {
			detail := "expired or revoked"
			if !sess.Revoked && time.Now().Before(sess.ExpiresAt) {
				detail = fmt.Sprintf("does not cover action class %q", class)
			}
			return true, fmt.Sprintf(
				"approval_mode=session: session %q is not valid for %s tool %q: %s",
				approvalCtx.sessionID, class, toolName, detail)
		}
		return false, ""

	default:
		return false, ""
	}
}

// fetchApprovalSession retrieves an ApprovalSession from auditd.
func (g *Gateway) fetchApprovalSession(ctx context.Context, sessionID string) (*audit.ApprovalSession, error) {
	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/approval/sessions/" + sessionID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}
	ctx2, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req = req.WithContext(ctx2)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auditd unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("session not found")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("auditd returned %d", resp.StatusCode)
	}
	var sess audit.ApprovalSession
	if err := json.NewDecoder(resp.Body).Decode(&sess); err != nil {
		return nil, fmt.Errorf("decode session: %w", err)
	}
	return &sess, nil
}

func (g *Gateway) handleDBTool(w http.ResponseWriter, r *http.Request) {
	toolName := r.PathValue("tool")
	if !g.checkOperatingMode(w, r, toolName) {
		return
	}
	// Validate tool exists in registry.
	if g.toolRegistry != nil {
		if _, ok := g.toolRegistry.Get(toolName); !ok {
			writeError(w, http.StatusBadRequest, "unknown tool: "+toolName)
			return
		}
	}
	var args map[string]any
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	g.dispatchDirectTool(w, r, agentNameDB, toolName, args)
}

func (g *Gateway) handleK8sTool(w http.ResponseWriter, r *http.Request) {
	toolName := r.PathValue("tool")
	if !g.checkOperatingMode(w, r, toolName) {
		return
	}
	// Validate tool exists in registry.
	if g.toolRegistry != nil {
		if _, ok := g.toolRegistry.Get(toolName); !ok {
			writeError(w, http.StatusBadRequest, "unknown tool: "+toolName)
			return
		}
	}
	var args map[string]any
	if err := json.NewDecoder(r.Body).Decode(&args); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	g.dispatchDirectTool(w, r, agentNameK8s, toolName, args)
}

func (g *Gateway) handleResearch(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query string `json:"query"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Query == "" {
		writeError(w, http.StatusBadRequest, "query is required")
		return
	}
	g.proxyToAgent(w, r, agentNameResearch, "", req.Query)
}

func (g *Gateway) handleListInfrastructure(w http.ResponseWriter, r *http.Request) {
	if g.infra == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"configured": false,
			"message":    "No infrastructure configuration loaded. Set HELPDESK_INFRA_CONFIG.",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"configured":   true,
		"db_servers":   len(g.infra.DBServers),
		"k8s_clusters": len(g.infra.K8sClusters),
		"vms":          len(g.infra.VMs),
		"databases":    g.infra.ListDatabases(),
		"summary":      g.infra.Summary(),
	})
}

func (g *Gateway) handleListDatabases(w http.ResponseWriter, r *http.Request) {
	if g.infra == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"databases": []any{},
			"message":   "No infrastructure configuration loaded.",
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"databases": g.infra.ListDatabases(),
		"count":     len(g.infra.DBServers),
	})
}

// handleRegisterEphemeralDB registers a temporary database entry so it can be
// reached by the DB agent without being listed in HELPDESK_INFRA_CONFIG at startup.
// Used by faulttest --auto-db --via-gateway to inject the auto-created container.
func (g *Gateway) handleRegisterEphemeralDB(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ServerID         string   `json:"server_id"`
		Name             string   `json:"name"`
		ConnectionString string   `json:"connection_string"`
		Tags             []string `json:"tags"`
		HostingType      string   `json:"hosting_type"`   // "docker" or "podman"
		ContainerName    string   `json:"container_name"` // used when hosting_type is docker/podman
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad request: "+err.Error())
		return
	}
	if req.ServerID == "" || req.ConnectionString == "" {
		writeError(w, http.StatusBadRequest, "server_id and connection_string are required")
		return
	}

	// Merge into gateway's in-memory infra config (fleet planner, /api/v1/databases).
	if g.infra == nil {
		g.infra = &infra.Config{
			DBServers:   make(map[string]infra.DBServer),
			VMs:         make(map[string]infra.VM),
			K8sClusters: make(map[string]infra.K8sCluster),
		}
	}
	if g.infra.DBServers == nil {
		g.infra.DBServers = make(map[string]infra.DBServer)
	}
	db := infra.DBServer{
		Name:             req.Name,
		ConnectionString: req.ConnectionString,
		Tags:             req.Tags,
	}
	if req.HostingType == "docker" || req.HostingType == "podman" {
		// Register a synthetic VM entry so buildServerTypeHint can return the
		// container runtime and container name to the sysadmin agent's LLM.
		const ephemeralVMKey = "__ephemeral_local__"
		if g.infra.VMs == nil {
			g.infra.VMs = make(map[string]infra.VM)
		}
		g.infra.VMs[ephemeralVMKey] = infra.VM{Name: ephemeralVMKey, Runtime: req.HostingType}
		db.VMName = ephemeralVMKey
		db.ContainerName = req.ContainerName
	}
	g.infra.DBServers[req.ServerID] = db
	slog.Info("ephemeral DB registered in gateway infra", "server_id", req.ServerID)

	// Forward to the DB agent's /admin/register-db so it can resolve the connection string.
	if dbAgent, ok := g.agents[agentNameDB]; ok {
		agentBase := strings.TrimSuffix(dbAgent.InvokeURL, "/invoke")
		agentURL := agentBase + "/admin/register-db"
		body, _ := json.Marshal(req)
		resp, err := http.Post(agentURL, "application/json", bytes.NewReader(body)) //nolint:noctx
		if err != nil {
			slog.Warn("failed to forward register-db to DB agent", "url", agentURL, "err", err)
		} else {
			resp.Body.Close()
			slog.Info("forwarded register-db to DB agent", "url", agentURL, "status", resp.StatusCode)
		}
	}

	// Forward to the sysadmin agent's /tool/register_infra_db so check_host and
	// restart_container can resolve ephemeral docker/podman containers by connection string.
	if (req.HostingType == "docker" || req.HostingType == "podman") && req.ContainerName != "" {
		if sysAgent, ok := g.agents[agentNameSysadmin]; ok {
			agentBase := strings.TrimSuffix(sysAgent.InvokeURL, "/invoke")
			agentURL := agentBase + "/tool/register_infra_db"
			sysBody, _ := json.Marshal(map[string]any{
				"server_id":      req.ServerID,
				"container_name": req.ContainerName,
				"runtime":        req.HostingType,
				"conn_str":       req.ConnectionString,
			})
			sysReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, agentURL, bytes.NewReader(sysBody))
			if err == nil {
				sysReq.Header.Set("Content-Type", "application/json")
				if g.agentAPIKey != "" {
					sysReq.Header.Set("Authorization", "Bearer "+g.agentAPIKey)
				}
				if resp, err := http.DefaultClient.Do(sysReq); err != nil {
					slog.Warn("failed to forward register_infra_db to sysadmin agent", "url", agentURL, "err", err)
				} else {
					resp.Body.Close()
					slog.Info("forwarded register_infra_db to sysadmin agent", "url", agentURL, "status", resp.StatusCode)
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]string{"server_id": req.ServerID, "status": "registered"})
}

func (g *Gateway) handleGovernance(w http.ResponseWriter, r *http.Request) {
	// Fetch upstream governance info from auditd.
	if g.auditURL == "" {
		authMode := "dev"
		if g.usersFile != "" {
			authMode = "enforcing"
		}
		cfg := map[string]any{"auth_mode": authMode}
		if g.usersFile != "" {
			cfg["users_file"] = g.usersFile
		}
		if g.authzr != nil {
			cfg["roles"] = g.authzr.RoleGrants()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"message": "Governance service not configured. Set HELPDESK_AUDIT_URL to enable.",
			"config":  cfg,
		})
		return
	}

	targetURL := g.auditURL + "/v1/governance/info"
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(targetURL)
	if err != nil {
		slog.Error("failed to query governance service", "err", err)
		writeError(w, http.StatusBadGateway, "governance service unavailable")
		return
	}
	defer resp.Body.Close()

	// Parse upstream response so we can inject the gateway config section.
	var upstream map[string]any
	if decodeErr := json.NewDecoder(resp.Body).Decode(&upstream); decodeErr != nil {
		writeError(w, http.StatusBadGateway, "governance service returned invalid JSON")
		return
	}

	authMode := "dev"
	if g.usersFile != "" {
		authMode = "enforcing"
	}
	cfg := map[string]any{"auth_mode": authMode}
	if g.usersFile != "" {
		cfg["users_file"] = g.usersFile
	}
	if g.authzr != nil {
		cfg["roles"] = g.authzr.RoleGrants()
	}
	upstream["config"] = cfg

	writeJSON(w, resp.StatusCode, upstream)
}

func (g *Gateway) handleGovernancePolicies(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/governance/policies")
}

func (g *Gateway) handleGovernanceEvents(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/events")
}

func (g *Gateway) handleGovernanceApprovals(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/approvals")
}

func (g *Gateway) handleGovernanceApprovalsPending(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/approvals/pending")
}

func (g *Gateway) handleGovernanceApprovalApprove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("approvalID")
	g.proxyGovernanceRequest(w, r, "/v1/approvals/"+id+"/approve")
}

func (g *Gateway) handleGovernanceApprovalDeny(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("approvalID")
	g.proxyGovernanceRequest(w, r, "/v1/approvals/"+id+"/deny")
}

func (g *Gateway) handleGovernanceVerify(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/verify")
}

func (g *Gateway) handleGovernanceExplain(w http.ResponseWriter, r *http.Request) {
	// Resolve the caller's identity and inject it as query parameters so the
	// explain endpoint can evaluate service-account and user-specific policies.
	// The caller may have already supplied user_id/service/role explicitly —
	// only inject when the field is absent, so explicit overrides are preserved.
	principal, purpose, _, _, err := g.resolveRequest(r, "", "")
	if err != nil {
		writeError(w, http.StatusUnauthorized, "identity resolution failed: "+err.Error())
		return
	}

	q := r.URL.Query()
	if q.Get("user_id") == "" && principal.UserID != "" {
		q.Set("user_id", principal.UserID)
	}
	if q.Get("service") == "" && principal.Service != "" {
		q.Set("service", principal.Service)
	}
	if q.Get("role") == "" && len(principal.Roles) > 0 {
		q.Set("role", principal.Roles[0])
	}
	if q.Get("purpose") == "" && purpose != "" {
		q.Set("purpose", purpose)
	}

	// Rebuild the request URL with the enriched query string.
	r2 := r.Clone(r.Context())
	r2.URL.RawQuery = q.Encode()
	g.proxyGovernanceRequest(w, r2, "/v1/governance/explain")
}

func (g *Gateway) handleGovernanceEvent(w http.ResponseWriter, r *http.Request) {
	eventID := r.PathValue("eventID")
	g.proxyGovernanceRequest(w, r, "/v1/events/"+eventID)
}

func (g *Gateway) handleGovernanceJourneys(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/journeys")
}

func (g *Gateway) handleGovernanceGovbotRuns(w http.ResponseWriter, r *http.Request) {
	g.proxyGovernanceRequest(w, r, "/v1/govbot/runs")
}

func (g *Gateway) handleFleetCreateJob(w http.ResponseWriter, r *http.Request) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "fleet service not configured. Set HELPDESK_AUDIT_URL to enable.")
		return
	}

	// Read the body so we can inject submitted_by.
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}

	var body map[string]any
	if err := json.Unmarshal(bodyBytes, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}

	// Inject submitted_by from resolved identity.
	// Role check is enforced by the authz middleware (fleet-operator required).
	principal, purpose, _, _, err := g.resolveRequest(r, "", "")
	if err != nil {
		writeError(w, http.StatusUnauthorized, "authentication failed: "+err.Error())
		return
	}
	if _, hasSubmittedBy := body["submitted_by"]; !hasSubmittedBy {
		body["submitted_by"] = principal.EffectiveID()
	}

	modified, err := json.Marshal(body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to encode body")
		return
	}

	// Forward to auditd and intercept the response to extract job_id.
	// We need the job_id to record an audit anchor event that makes this
	// fleet job visible as a journey in GET /v1/journeys.
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		g.auditURL+"/v1/fleet/jobs", strings.NewReader(string(modified)))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		slog.Error("fleet service unavailable", "err", err)
		writeError(w, http.StatusBadGateway, "fleet service unavailable")
		return
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(resp.Body)
	w.Header().Set("Content-Type", "application/json")

	// On success, record a gateway_request anchor event so the fleet job
	// appears as a single journey. The trace ID tr_<jobID> is shared
	// by all subsequent tool calls for this job.
	if resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK {
		var created struct {
			JobID string `json:"job_id"`
			Name  string `json:"name"`
		}
		if jsonErr := json.Unmarshal(respBytes, &created); jsonErr == nil && created.JobID != "" {
			traceID := "tr_" + created.JobID
			w.Header().Set("X-Trace-ID", traceID)

			jobName := created.Name
			if jobName == "" {
				if n, ok := body["name"].(string); ok {
					jobName = n
				}
			}
			g.recordAudit(r.Context(), &audit.GatewayRequest{
				TraceID:           traceID,
				Endpoint:          r.URL.Path,
				Method:            r.Method,
				Message:           "fleet job: " + jobName,
				StartTime:         time.Now(),
				Status:            "success",
				HTTPCode:          resp.StatusCode,
				Principal:         principal.EffectiveID(),
				ResolvedPrincipal: principal,
				Purpose:           purpose,
			})
		}
	}

	w.WriteHeader(resp.StatusCode)
	w.Write(respBytes) //nolint:errcheck
}

func (g *Gateway) handleFleetListJobs(w http.ResponseWriter, r *http.Request) {
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs", r.Method, nil)
}

func (g *Gateway) handleFleetGetJob(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobID")
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs/"+jobID, r.Method, nil)
}

func (g *Gateway) handleFleetGetJobServers(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobID")
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs/"+jobID+"/servers", r.Method, nil)
}

func (g *Gateway) handleFleetGetServer(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobID")
	serverName := r.PathValue("serverName")
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs/"+jobID+"/servers/"+serverName, r.Method, nil)
}

func (g *Gateway) handleFleetGetServerSteps(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobID")
	serverName := r.PathValue("serverName")
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs/"+jobID+"/servers/"+serverName+"/steps", r.Method, nil)
}

func (g *Gateway) handleFleetGetJobApproval(w http.ResponseWriter, r *http.Request) {
	jobID := r.PathValue("jobID")
	approvalID := r.PathValue("approvalID")
	g.proxyFleetRequest(w, r, "/v1/fleet/jobs/"+jobID+"/approval/"+approvalID, r.Method, nil)
}

// proxyFleetRequest forwards a fleet request to the auditd service, preserving method and body.
func (g *Gateway) proxyFleetRequest(w http.ResponseWriter, r *http.Request, path, method string, body []byte) {
	if g.auditURL == "" {
		writeError(w, http.StatusServiceUnavailable, "fleet service not configured. Set HELPDESK_AUDIT_URL to enable.")
		return
	}

	targetURL := g.auditURL + path
	if q := r.URL.RawQuery; q != "" {
		targetURL += "?" + q
	}

	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(string(body))
	}

	req, err := http.NewRequestWithContext(r.Context(), method, targetURL, bodyReader)
	if err != nil {
		slog.Error("failed to create fleet proxy request", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		slog.Error("failed to proxy fleet request", "err", err)
		writeError(w, http.StatusBadGateway, "fleet service unavailable")
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body) //nolint:errcheck
}

// proxyGovernanceRequest forwards a request to the auditd service, preserving query parameters.
func (g *Gateway) proxyGovernanceRequest(w http.ResponseWriter, r *http.Request, path string) {
	if g.auditURL == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"enabled": false,
			"message": "Governance service not configured. Set HELPDESK_AUDIT_URL to enable.",
		})
		return
	}

	targetURL := g.auditURL + path
	if q := r.URL.RawQuery; q != "" {
		targetURL += "?" + q
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
	if err != nil {
		slog.Error("failed to build governance request", "err", err)
		writeError(w, http.StatusInternalServerError, "internal error")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		slog.Error("failed to query governance service", "err", err)
		writeError(w, http.StatusBadGateway, "governance service unavailable")
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// --- A2A call ---

// proxyToAgent sends a text message to an agent and returns the response.
// contextID resumes an existing agent session; pass "" to start a new session.
func (g *Gateway) proxyToAgent(w http.ResponseWriter, r *http.Request, agentName, contextID, prompt string) {
	g.proxyToAgentWithTool(w, r, agentName, "", nil, contextID, prompt)
}

// proxyToAgentWithTool sends a text message to an agent with tool name for classification.
// contextID resumes an existing agent session; pass "" to start a new session.
func (g *Gateway) proxyToAgentWithTool(w http.ResponseWriter, r *http.Request, agentName, toolName string, toolParams map[string]any, contextID, prompt string) {
	start := time.Now()
	requestID := uuid.New().String()[:8]

	// Generate or extract trace ID for end-to-end correlation.
	// Use a prefix that encodes the call origin so audit queries can distinguish:
	//   tr_ — natural-language query (POST /api/v1/query)
	//   dt_ — direct tool invocation (POST /api/v1/db/{tool}, /api/v1/k8s/{tool})
	traceID := r.Header.Get("X-Trace-ID")
	if traceID == "" {
		if toolName != "" {
			traceID = audit.NewTraceIDWithPrefix("dt_")
		} else {
			traceID = audit.NewTraceID() // "tr_"
		}
	}
	// Set the trace ID on the response immediately so it is present on all
	// responses, including early-return error paths (401, 502, etc.).
	w.Header().Set("X-Trace-ID", traceID)

	// Resolve caller identity and purpose. Purpose fields may arrive via headers
	// (set directly or bridged from the JSON body in handleQuery).
	resolvedPrincipal, purpose, purposeNote, purposeExplicit, err := g.resolveRequest(r, "", "")
	if err != nil {
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID: requestID,
			TraceID:   traceID,
			Endpoint:  r.URL.Path,
			Method:    r.Method,
			Agent:     agentName,
			ToolName:  toolName,
			Message:   prompt,
			StartTime: start,
			Duration:  time.Since(start),
			Status:    "error",
			Error:     "authentication failed: " + err.Error(),
			HTTPCode:  http.StatusUnauthorized,
		})
		writeError(w, http.StatusUnauthorized, "authentication failed: "+err.Error())
		return
	}
	principalStr := resolvedPrincipal.EffectiveID()

	client, ok := g.clients[agentName]
	if !ok {
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    toolParams,
			Message:           prompt,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             "agent not available",
			HTTPCode:          http.StatusBadGateway,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusBadGateway, fmt.Sprintf("agent %q not available", agentName))
		return
	}

	// Enforce approval mode from playbook run context (if set).
	// This only applies to write/destructive tool calls; reads are always allowed.
	if toolName != "" {
		if blocked, msg := g.checkApprovalMode(r.Context(), toolName); blocked {
			writeError(w, http.StatusForbidden, msg)
			return
		}
	}

	slog.Info("gateway: proxying request", "agent", agentName, "prompt_len", len(prompt),
		"principal", principalStr, "purpose", purpose)

	// Build A2A metadata: trace_id plus the full principal and purpose so that
	// downstream agents can enforce policy on behalf of the original caller.
	meta := map[string]any{"trace_id": traceID}
	if resolvedPrincipal.UserID != "" {
		meta["user_id"] = resolvedPrincipal.UserID
	}
	if len(resolvedPrincipal.Roles) > 0 {
		meta["roles"] = resolvedPrincipal.Roles
	}
	if resolvedPrincipal.Service != "" {
		meta["service"] = resolvedPrincipal.Service
	}
	if resolvedPrincipal.AuthMethod != "" {
		meta["auth_method"] = resolvedPrincipal.AuthMethod
	}
	if purpose != "" {
		meta["purpose"] = purpose
	}
	if purposeNote != "" {
		meta["purpose_note"] = purposeNote
	}
	meta["purpose_explicit"] = purposeExplicit
	if ac, ok := r.Context().Value(ctxKeyApprovalSession).(approvalContext); ok && ac.mode != "" {
		meta["approval_mode"] = ac.mode
		if ac.sessionID != "" {
			meta["approval_session"] = ac.sessionID
		}
	}
	// A human's point-in-time recovery target, for the agent's restore tools
	// to read from their request context. Set only by the playbook handlers.
	if ra, ok := r.Context().Value(ctxKeyRecoveryApproval).(*audit.RecoveryApproval); ok && ra != nil {
		meta["recovery_approval"] = recoveryApprovalMeta(ra)
	}

	msg := a2a.NewMessage(a2a.MessageRoleUser, a2a.TextPart{Text: prompt})
	msg.Metadata = meta
	if contextID != "" {
		msg.ContextID = contextID
	}
	result, err := client.SendMessage(r.Context(), &a2a.MessageSendParams{Message: msg})
	if err != nil {
		slog.Error("gateway: A2A call failed", "agent", agentName, "err", err)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    toolParams,
			Message:           prompt,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             err.Error(),
			HTTPCode:          http.StatusBadGateway,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusBadGateway, fmt.Sprintf("A2A call to %s failed: %v", agentName, err))
		return
	}

	response := extractResponse(result)
	response.AgentName = agentName

	// If the A2A task itself failed (runner-level failure), return 502.
	if response.State == string(a2a.TaskStateFailed) {
		slog.Error("gateway: A2A task failed", "agent", agentName, "task_id", response.TaskID, "text", response.Text)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    toolParams,
			Message:           prompt,
			Response:          response.Text,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             "agent task failed: " + response.Text,
			HTTPCode:          http.StatusBadGateway,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusBadGateway, "agent task failed: "+response.Text)
		return
	}

	// For direct tool calls, detect policy denial surfaced in the agent response.
	// policy.DeniedError always produces "policy denied: ..." text, which the ADK
	// framework feeds verbatim as the FunctionResponse error back to the LLM.
	if toolName != "" && isPolicyDenial(response.Text) {
		slog.Warn("gateway: policy denied", "agent", agentName, "tool", toolName, "trace_id", traceID)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    toolParams,
			Message:           prompt,
			Response:          response.Text,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "denied",
			Error:             "policy denied",
			HTTPCode:          http.StatusForbidden,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusForbidden, response.Text)
		return
	}

	// For direct tool calls, detect tool-level execution failures that the agent
	// surfaces as text output (not as Go errors or A2A task failures).
	// The database agent's errorResult() always produces "---\nERROR — <tool> failed"
	// so programmatic callers (fleet-runner) receive 422 instead of a false 200.
	// NL queries (toolName == "") are excluded — the LLM response is always shown as-is.
	if toolName != "" && isToolError(response.Text) {
		slog.Warn("gateway: tool execution failed", "agent", agentName, "tool", toolName, "trace_id", traceID)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    toolParams,
			Message:           prompt,
			Response:          response.Text,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             "tool execution failed",
			HTTPCode:          http.StatusUnprocessableEntity,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusUnprocessableEntity, response.Text)
		return
	}

	// Post-call fabrication detection for NL queries: verify that the agent
	// actually executed tools consistent with the action class inferred from the
	// prompt. A mismatch means the LLM may have fabricated a tool outcome.
	// This mirrors the orchestrator's buildDelegationVerification pattern.
	// Skipped for direct tool calls (toolName != "") — those are already audited
	// structurally. Skipped when auditURL is not configured.
	if toolName == "" && g.auditURL != "" {
		// Classify only the first line of the prompt. Multi-paragraph playbook
		// prompts include remediation guidance (e.g. "drop_replication_slot") as
		// instructional context, not as actions the agent is asked to perform;
		// full-prompt classification produces false-positive destructive hits.
		classifyTarget := prompt
		if idx := strings.IndexByte(prompt, '\n'); idx > 0 {
			classifyTarget = prompt[:idx]
		}
		actionClass := audit.ClassifyDelegation(agentName, classifyTarget)
		verif := audit.BuildDelegationVerification(g.auditURL, g.auditAPIKey, traceID, start, actionClass, "", agentName, response.Text)
		// When approval_mode=manual the agent is expected to propose destructive
		// actions in text without executing them — no tool call will appear in the
		// audit trail. Treat this as expected, not as fabrication. This suppression
		// only applies to the write/destructive-absence check — a narrated-but-unconfirmed
		// tool call (verif.NarratedNotConfirmed) is a different, orthogonal signal that
		// manual-hold destructive delegations don't explain, so it must survive even
		// when manualHold would otherwise apply.
		ac, _ := r.Context().Value(ctxKeyApprovalSession).(approvalContext)
		narrationMismatch := len(verif.NarratedNotConfirmed) > 0
		manualHold := ac.mode == "manual" && actionClass == audit.ActionDestructive && !narrationMismatch
		if verif.Mismatch && !manualHold {
			slog.Warn("gateway: fabrication risk — agent returned success but audit trail has no matching tool executions",
				"agent", agentName, "trace_id", traceID, "action_class", actionClass)
			// 1. Surface to caller via response header so clients can detect and alert.
			w.Header().Set("X-Audit-Mismatch", "true")
			// 2. Increment Prometheus counter for dashboards / alerting rules.
			if g.metrics != nil {
				g.metrics.recordFabricationMismatch(agentName, string(actionClass))
			}
		}
		if g.auditor != nil {
			// Clear Mismatch before storing when the absence of a tool execution
			// is expected (manual hold) — the auditor fires a CRITICAL alert on
			// any stored event with Mismatch=true.
			if manualHold && verif != nil {
				verif.Mismatch = false
				verif.MismatchReason = "approval_mode=manual: destructive action proposed pending operator approval"
			}
			verifEvent := &audit.Event{
				EventID:   "gv_" + uuid.New().String()[:8],
				Timestamp: time.Now().UTC(),
				EventType: audit.EventTypeDelegationVerification,
				TraceID:   traceID,
				Session: audit.Session{
					ID: traceID,
				},
				DelegationVerification: verif,
			}
			if err := g.auditor.RecordEvent(r.Context(), verifEvent); err != nil {
				slog.Warn("gateway: failed to record delegation verification", "trace_id", traceID, "err", err)
			}
		}
	}

	// Record successful request with response
	g.recordAudit(r.Context(), &audit.GatewayRequest{
		RequestID:         requestID,
		TraceID:           traceID,
		ContextID:         response.ContextID,
		Endpoint:          r.URL.Path,
		Method:            r.Method,
		Agent:             agentName,
		ToolName:          toolName,
		ToolParameters:    toolParams,
		Message:           prompt,
		Response:          response.Text,
		StartTime:         start,
		Duration:          time.Since(start),
		Status:            "success",
		HTTPCode:          http.StatusOK,
		Principal:         principalStr,
		ResolvedPrincipal: resolvedPrincipal,
		Purpose:           purpose,
		PurposeNote:       purposeNote,
	})

	writeJSON(w, http.StatusOK, response)
}

// recordAudit sends a request to the auditor if configured.
func (g *Gateway) recordAudit(ctx context.Context, req *audit.GatewayRequest) {
	if g.auditor == nil {
		return
	}
	if err := g.auditor.RecordRequest(ctx, req); err != nil {
		slog.Warn("failed to record audit", "error", err)
	}
}

// serverNameFromArgs derives a human-readable server identifier from tool args.
// Checks connection_string (DB tools), context (K8s tools), then namespace,
// in priority order. Returns "unknown" when none are present.
func serverNameFromArgs(args map[string]any) string {
	for _, key := range []string{"connection_string", "context", "namespace"} {
		if v, ok := args[key]; ok {
			if s, ok := v.(string); ok && s != "" {
				return s
			}
		}
	}
	return "unknown"
}

// recordToolResult persists a successful direct tool execution to the
// ToolResultStore via auditd. Best-effort: failures are logged, not fatal.
func (g *Gateway) recordToolResult(ctx context.Context, toolName string, args map[string]any, output, traceID, recordedBy string) {
	serverName := serverNameFromArgs(args)

	toolArgsJSON, _ := json.Marshal(args)

	body, err := json.Marshal(map[string]any{
		"server_name": serverName,
		"tool_name":   toolName,
		"tool_args":   string(toolArgsJSON),
		"output":      output,
		"trace_id":    traceID,
		"recorded_by": recordedBy,
		"success":     true,
	})
	if err != nil {
		slog.Warn("recordToolResult: failed to marshal", "tool", toolName, "err", err)
		return
	}

	url := strings.TrimSuffix(g.auditURL, "/") + "/v1/tool-results"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		slog.Warn("recordToolResult: failed to build request", "tool", toolName, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.auditAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.auditAPIKey)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("recordToolResult: request failed", "tool", toolName, "err", err)
		return
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		slog.Warn("recordToolResult: unexpected status", "tool", toolName, "status", resp.StatusCode)
	}
}

// directToolReq is the JSON body sent to POST /tool/{name} on an agent.
type directToolReq struct {
	TraceID         string                     `json:"trace_id,omitempty"`
	Principal       identity.ResolvedPrincipal `json:"principal,omitempty"`
	Purpose         string                     `json:"purpose,omitempty"`
	PurposeNote     string                     `json:"purpose_note,omitempty"`
	PurposeExplicit bool                       `json:"purpose_explicit,omitempty"`
	Args            map[string]any             `json:"args"`
}

// directToolResp is the JSON body returned by POST /tool/{name}.
type directToolResp struct {
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

// dispatchDirectTool sends a structured tool call directly to the agent's
// /tool/{name} HTTP endpoint, bypassing the ADK/LLM layer entirely.
// This eliminates LLM narration and parameter misinterpretation for fleet jobs.
func (g *Gateway) dispatchDirectTool(w http.ResponseWriter, r *http.Request, agentName, toolName string, args map[string]any) {
	start := time.Now()
	requestID := uuid.New().String()[:8]

	// Generate or propagate trace ID.
	traceID := r.Header.Get("X-Trace-ID")
	if traceID == "" {
		traceID = audit.NewTraceIDWithPrefix("dt_")
	}
	w.Header().Set("X-Trace-ID", traceID)

	// Resolve caller identity and purpose.
	resolvedPrincipal, purpose, purposeNote, purposeExplicit, err := g.resolveRequest(r, "", "")
	if err != nil {
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID: requestID,
			TraceID:   traceID,
			Endpoint:  r.URL.Path,
			Method:    r.Method,
			Agent:     agentName,
			ToolName:  toolName,
			StartTime: start,
			Duration:  time.Since(start),
			Status:    "error",
			Error:     "authentication failed: " + err.Error(),
			HTTPCode:  http.StatusUnauthorized,
		})
		writeError(w, http.StatusUnauthorized, "authentication failed: "+err.Error())
		return
	}
	principalStr := resolvedPrincipal.EffectiveID()

	// Resolve agent base URL (strip /invoke suffix from InvokeURL).
	agentInfo, ok := g.agents[agentName]
	if !ok {
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    args,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             "agent not available",
			HTTPCode:          http.StatusBadGateway,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusBadGateway, fmt.Sprintf("agent %q not available", agentName))
		return
	}
	baseURL := strings.TrimSuffix(agentInfo.InvokeURL, "/invoke")

	slog.Info("gateway: direct tool dispatch", "agent", agentName, "tool", toolName,
		"principal", principalStr, "purpose", purpose)

	// Build request body carrying trace context + args.
	reqBody := directToolReq{
		TraceID:         traceID,
		Principal:       resolvedPrincipal,
		Purpose:         purpose,
		PurposeNote:     purposeNote,
		PurposeExplicit: purposeExplicit,
		Args:            args,
	}
	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to marshal tool request")
		return
	}

	// Call the agent's direct tool endpoint.
	toolURL := baseURL + "/tool/" + toolName
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, toolURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to build tool request")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	if g.agentAPIKey != "" {
		req.Header.Set("Authorization", "Bearer "+g.agentAPIKey)
	}

	client := &http.Client{Timeout: 5 * time.Minute}
	httpResp, err := client.Do(req)
	if err != nil {
		slog.Error("gateway: direct tool call failed", "agent", agentName, "tool", toolName, "err", err)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    args,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             err.Error(),
			HTTPCode:          http.StatusBadGateway,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusBadGateway, fmt.Sprintf("direct tool call to %s failed: %v", agentName, err))
		return
	}
	defer httpResp.Body.Close()
	respBytes, _ := io.ReadAll(httpResp.Body)

	var toolResp directToolResp
	if jsonErr := json.Unmarshal(respBytes, &toolResp); jsonErr != nil {
		// Treat unparseable response as raw text output.
		toolResp.Output = string(respBytes)
	}

	text := toolResp.Output
	if toolResp.Error != "" {
		text = toolResp.Error
	}

	// Map agent-level errors to appropriate HTTP status codes.
	if httpResp.StatusCode >= 400 || toolResp.Error != "" {
		httpStatus := httpResp.StatusCode
		if httpStatus < 400 {
			httpStatus = http.StatusUnprocessableEntity
		}

		auditStatus := "error"
		if isPolicyDenial(text) {
			auditStatus = "denied"
			httpStatus = http.StatusForbidden
		}

		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    args,
			Response:          text,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            auditStatus,
			Error:             text,
			HTTPCode:          httpStatus,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, httpStatus, text)
		return
	}

	// Success path — check for tool-level execution failures surfaced as text.
	if isToolError(text) {
		slog.Warn("gateway: tool execution failed", "agent", agentName, "tool", toolName, "trace_id", traceID)
		g.recordAudit(r.Context(), &audit.GatewayRequest{
			RequestID:         requestID,
			TraceID:           traceID,
			Endpoint:          r.URL.Path,
			Method:            r.Method,
			Agent:             agentName,
			ToolName:          toolName,
			ToolParameters:    args,
			Response:          text,
			StartTime:         start,
			Duration:          time.Since(start),
			Status:            "error",
			Error:             "tool execution failed",
			HTTPCode:          http.StatusUnprocessableEntity,
			Principal:         principalStr,
			ResolvedPrincipal: resolvedPrincipal,
			Purpose:           purpose,
			PurposeNote:       purposeNote,
		})
		writeError(w, http.StatusUnprocessableEntity, text)
		return
	}

	g.recordAudit(r.Context(), &audit.GatewayRequest{
		RequestID:         requestID,
		TraceID:           traceID,
		Endpoint:          r.URL.Path,
		Method:            r.Method,
		Agent:             agentName,
		ToolName:          toolName,
		ToolParameters:    args,
		Response:          text,
		StartTime:         start,
		Duration:          time.Since(start),
		Status:            "success",
		HTTPCode:          http.StatusOK,
		Principal:         principalStr,
		ResolvedPrincipal: resolvedPrincipal,
		Purpose:           purpose,
		PurposeNote:       purposeNote,
	})

	// Persist the tool result for historical trend queries (best-effort).
	if g.auditURL != "" {
		go g.recordToolResult(context.WithoutCancel(r.Context()), toolName, args, text, traceID, principalStr)
	}

	// Return the same a2aResponse structure as the NL path for client compatibility.
	writeJSON(w, http.StatusOK, a2aResponse{
		AgentName: agentName,
		State:     "completed",
		Text:      text,
	})
}

// --- Response extraction ---

// a2aResponse is the structured response returned by the gateway.
type a2aResponse struct {
	AgentName string   `json:"agent"`
	TaskID    string   `json:"task_id,omitempty"`
	State     string   `json:"state,omitempty"`
	Text      string   `json:"text,omitempty"`
	Artifacts []any    `json:"artifacts,omitempty"`
	ContextID string   `json:"context_id,omitempty"` // agent session context — echo back to continue the conversation
	ToolCalls []string `json:"tool_calls,omitempty"` // tool names called by the agent (from tool_call_summary DataPart)
	// RunUsage is what the agent says the request used: its model, its build and the tokens of its LLM calls (from the run_usage
	// DataPart). Nil when the agent did not say, as an older agent does not.
	RunUsage *audit.RunUsage `json:"run_usage,omitempty"`
}

// extractResponse pulls text and artifacts from a SendMessageResult.
func extractResponse(result a2a.SendMessageResult) a2aResponse {
	resp := a2aResponse{}

	switch v := result.(type) {
	case *a2a.Task:
		resp.TaskID = string(v.ID)
		resp.State = string(v.Status.State)
		resp.ContextID = string(v.ContextID)

		// Extract text from status message.
		if v.Status.Message != nil {
			resp.Text = extractText(v.Status.Message.Parts)
		}

		// If no status text, try history (last agent message).
		if resp.Text == "" {
			for i := len(v.History) - 1; i >= 0; i-- {
				if v.History[i].Role == a2a.MessageRoleAgent {
					resp.Text = extractText(v.History[i].Parts)
					break
				}
			}
		}

		// Extract artifacts; also harvest tool_call_summary DataPart for structured tool detection.
		for _, a := range v.Artifacts {
			resp.Artifacts = append(resp.Artifacts, map[string]any{
				"id":    a.ID,
				"name":  a.Name,
				"parts": extractText(a.Parts),
			})
			for _, part := range a.Parts {
				if dp, ok := part.(a2a.DataPart); ok {
					if meta, _ := dp.Metadata["helpdesk_type"].(string); meta == runUsageMetaValue {
						if u := usageFromData(dp.Data); u != nil {
							if resp.RunUsage == nil {
								resp.RunUsage = u
							} else {
								addRunUsage(resp.RunUsage, *u)
							}
						}
					}
					if meta, _ := dp.Metadata["helpdesk_type"].(string); meta == "tool_call_summary" {
						if names, ok := dp.Data["tool_calls"].([]any); ok {
							for _, n := range names {
								if s, ok := n.(string); ok {
									resp.ToolCalls = append(resp.ToolCalls, s)
								}
							}
						}
					}
				}
			}
		}

		// If still no text, use the first artifact's content.
		if resp.Text == "" && len(v.Artifacts) > 0 {
			resp.Text = extractText(v.Artifacts[0].Parts)
		}

	case *a2a.Message:
		resp.Text = extractText(v.Parts)
	}

	return resp
}

// extractText concatenates all text parts from a content parts slice.
func extractText(parts a2a.ContentParts) string {
	var texts []string
	for _, p := range parts {
		if tp, ok := p.(a2a.TextPart); ok {
			texts = append(texts, tp.Text)
		}
	}
	return strings.Join(texts, "\n")
}

// isPolicyDenial reports whether the agent response text contains a policy denial.
// policy.DeniedError always produces "policy denied: ..." text, which the ADK framework
// feeds verbatim as the FunctionResponse error; the LLM typically reproduces it in its reply.
func isPolicyDenial(text string) bool {
	return strings.Contains(strings.ToLower(text), "policy denied")
}

// isToolError reports whether the agent response text signals a tool-level execution
// failure. The database agent deliberately returns errors as text output (rather than
// Go errors) using the errorResult() helper, which always produces the marker
// "---\nERROR — <tool> failed". We detect this here so fleet-runner and other
// programmatic callers receive a non-200 status instead of a false success.
func isToolError(text string) bool {
	return strings.Contains(text, "\nERROR —")
}

// --- Prompt construction ---

// buildToolPrompt constructs a clear instruction for the agent to call a specific tool.
func buildToolPrompt(toolName string, args map[string]any) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "Call the %s tool", toolName)

	if len(args) > 0 {
		sb.WriteString(" with the following parameters: ")
		pairs := make([]string, 0, len(args))
		for k, v := range args {
			pairs = append(pairs, fmt.Sprintf("%s=%v", k, v))
		}
		sb.WriteString(strings.Join(pairs, ", "))
	}

	sb.WriteString(".")
	return sb.String()
}

// --- Utilities ---

func writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(data)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
