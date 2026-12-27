// Package main implements the central audit service daemon.
// All helpdesk components send audit events here via HTTP.
// This service owns the SQLite database and maintains hash chain integrity.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"helpdesk/internal/audit"
	"helpdesk/internal/authz"
	"helpdesk/internal/buildinfo"
	"helpdesk/internal/identity"
	"helpdesk/internal/logging"
	"helpdesk/playbooks"
)

type config struct {
	listenAddr string
	dbPath     string
	socketPath string
	usersFile  string // optional; enables role-based auth on approve/deny/cancel

	// Approval notification configuration
	approvalWebhook string
	smtpHost        string
	smtpPort        string
	smtpUser        string
	smtpPassword    string
	emailFrom       string
	emailTo         string
}

func main() {
	var cfg config
	flag.StringVar(&cfg.listenAddr, "listen", envOrDefault("HELPDESK_AUDIT_ADDR", ":1199"), "HTTP listen address")
	flag.StringVar(&cfg.dbPath, "db", envOrDefault("HELPDESK_AUDIT_DB", "audit.db"), "Path to SQLite database")
	flag.StringVar(&cfg.socketPath, "socket", envOrDefault("HELPDESK_AUDIT_SOCKET", "/tmp/helpdesk-audit.sock"), "Unix socket for real-time notifications")
	flag.StringVar(&cfg.usersFile, "users-file", envOrDefault("HELPDESK_USERS_FILE", ""), "Path to users.yaml for role-based auth on approve/deny endpoints (optional)")

	// Approval notification flags
	flag.StringVar(&cfg.approvalWebhook, "approval-webhook", envOrDefault("HELPDESK_APPROVAL_WEBHOOK", ""), "Webhook URL for approval notifications (Slack, etc.)")
	approvalBaseURL := flag.String("approval-base-url", envOrDefault("HELPDESK_APPROVAL_BASE_URL", ""), "Base URL for approve/deny links in emails (e.g., http://localhost:1199)")
	flag.StringVar(&cfg.smtpHost, "smtp-host", envOrDefault("SMTP_HOST", ""), "SMTP server host for approval emails")
	flag.StringVar(&cfg.smtpPort, "smtp-port", envOrDefault("SMTP_PORT", "587"), "SMTP server port")
	flag.StringVar(&cfg.smtpUser, "smtp-user", envOrDefault("SMTP_USER", ""), "SMTP username")
	flag.StringVar(&cfg.smtpPassword, "smtp-password", "", "SMTP password (or use SMTP_PASSWORD env)")
	flag.StringVar(&cfg.emailFrom, "email-from", envOrDefault("HELPDESK_EMAIL_FROM", ""), "Email sender address for approvals")
	flag.StringVar(&cfg.emailTo, "email-to", envOrDefault("HELPDESK_EMAIL_TO", ""), "Email recipients for approvals (comma-separated)")

	// InitLogging must run before flag.Parse so it can strip --log-level before
	// the flag package sees it (mirroring auditor, approvals, gateway, helpdesk).
	remaining := logging.InitLogging(os.Args[1:])
	flag.CommandLine.Parse(remaining) //nolint:errcheck

	// Allow SMTP password from environment
	if cfg.smtpPassword == "" {
		cfg.smtpPassword = os.Getenv("SMTP_PASSWORD")
	}

	store, err := audit.NewStore(audit.StoreConfig{
		DBPath:     cfg.dbPath,
		SocketPath: cfg.socketPath,
	})
	if err != nil {
		slog.Error("failed to create audit store", "err", err)
		os.Exit(1)
	}
	defer func() { _ = store.Close() }()

	// Create approval store (shares the same database connection)
	approvalStore, err := audit.NewApprovalStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create approval store", "err", err)
		os.Exit(1)
	}

	// Create govbot store (shares the same database connection)
	govbotStore, err := audit.NewGovbotStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create govbot store", "err", err)
		os.Exit(1)
	}

	// Create restore drill store (shares the same database connection)
	restoreDrillStore, err := audit.NewRestoreDrillStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create restore drill store", "err", err)
		os.Exit(1)
	}

	// Create exercise store: what a test run on a verified clone left behind (shares the same database connection)
	exerciseStore, err := audit.NewExerciseStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create exercise store", "err", err)
		os.Exit(1)
	}

	// Create captured-fault store: real incidents proposed as faults (shares the same database connection)
	captureStore, err := audit.NewCaptureStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create captured fault store", "err", err)
		os.Exit(1)
	}

	// Create fleet store (shares the same database connection)
	fleetStore, err := audit.NewFleetStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create fleet store", "err", err)
		os.Exit(1)
	}

	// Create playbook store (shares the same database connection)
	playbookStore, err := audit.NewPlaybookStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create playbook store", "err", err)
		os.Exit(1)
	}

	// Seed system playbooks (idempotent; non-fatal if it fails).
	if err := playbooks.SeedSystemPlaybooks(context.Background(), playbookStore); err != nil {
		slog.Warn("failed to seed system playbooks", "err", err)
	}

	// Create upload store (shares the same database connection)
	uploadStore, err := audit.NewUploadStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create upload store", "err", err)
		os.Exit(1)
	}

	// Create tool result store (shares the same database connection)
	toolResultStore, err := audit.NewToolResultStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create tool result store", "err", err)
		os.Exit(1)
	}

	// Create playbook run store (shares the same database connection)
	playbookRunStore, err := audit.NewPlaybookRunStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create playbook run store", "err", err)
		os.Exit(1)
	}

	// Create incident store (shares the same database connection) — Phase 1
	// of the v0.29 incident-entity design; see docs/INCIDENTS.md.
	incidentStore, err := audit.NewIncidentStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create incident store", "err", err)
		os.Exit(1)
	}

	// Create run feedback store (shares the same database connection)
	runFeedbackStore, err := audit.NewRunFeedbackStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create run feedback store", "err", err)
		os.Exit(1)
	}

	// Create run evaluation store (shares the same database connection)
	runEvaluationStore, err := audit.NewRunEvaluationStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create run evaluation store", "err", err)
		os.Exit(1)
	}

	// Create run usage store: the model, the agent build and the tokens of each run (shares the same database connection)
	runUsageStore, err := audit.NewRunUsageStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create run usage store", "err", err)
		os.Exit(1)
	}

	// Create fault stability store (shares the same database connection)
	faultStabilityStore, err := audit.NewFaultStabilityStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create fault stability store", "err", err)
		os.Exit(1)
	}

	// Create playbook run step store (shares the same database connection)
	playbookRunStepStore, err := audit.NewPlaybookRunStepStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create playbook run step store", "err", err)
		os.Exit(1)
	}

	// Create approval session store (shares the same database connection)
	approvalSessionStore, err := audit.NewApprovalSessionStore(store.DB())
	if err != nil {
		slog.Error("failed to create approval session store", "err", err)
		os.Exit(1)
	}
	approvalSessionSrv := &approvalSessionServer{store: approvalSessionStore}

	// Create rollback store (shares the same database connection)
	rollbackStore, err := audit.NewRollbackStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create rollback store", "err", err)
		os.Exit(1)
	}

	// Create approval notifier if configured
	// Default baseURL to the listen address if not specified
	baseURL := *approvalBaseURL
	if baseURL == "" && cfg.smtpHost != "" {
		baseURL = "http://localhost" + cfg.listenAddr
	}

	approvalNotifier := NewApprovalNotifier(ApprovalNotifierConfig{
		WebhookURL:   cfg.approvalWebhook,
		BaseURL:      baseURL,
		SMTPHost:     cfg.smtpHost,
		SMTPPort:     cfg.smtpPort,
		SMTPUser:     cfg.smtpUser,
		SMTPPassword: cfg.smtpPassword,
		EmailFrom:    cfg.emailFrom,
		EmailTo:      cfg.emailTo,
	})
	if approvalNotifier.IsEnabled() {
		slog.Info("approval notifications enabled",
			"webhook", cfg.approvalWebhook != "",
			"email", cfg.smtpHost != "" && cfg.emailTo != "")
	}

	// Build identity provider. Defaults to NoAuthProvider (dev mode) when no
	// users file is configured or HELPDESK_IDENTITY_PROVIDER=none.
	// StaticProvider enables role-based auth when a users file is provided and
	// the identity provider is not explicitly disabled.
	var idProvider identity.Provider = &identity.NoAuthProvider{}
	idMode := os.Getenv("HELPDESK_IDENTITY_PROVIDER")
	enforcing := cfg.usersFile != "" && idMode != "none"
	if enforcing {
		p, err := identity.NewStaticProvider(cfg.usersFile)
		if err != nil {
			slog.Error("failed to load users file", "path", cfg.usersFile, "err", err)
			os.Exit(1)
		}
		idProvider = p
		slog.Info("role-based authorization enabled", "users_file", cfg.usersFile)
	}

	// Build central authorizer.
	authzr := authz.NewAuthorizer(authz.DefaultAuditdPermissions, enforcing)
	if enforcing {
		slog.Info("authorization enforcing: approval and rollback endpoints require authentication")
	} else {
		slog.Warn("authorization NOT enforcing: all endpoints are open — set HELPDESK_USERS_FILE to enable role-based access control")
	}

	// auth wraps a handler with per-pattern identity resolution and authorization.
	// The pattern is captured at registration time so r.Pattern need not be set.
	auth := func(pattern string, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			principal, err := idProvider.Resolve(r)
			if err != nil {
				// Bad or unrecognized credential: fall through as anonymous and
				// let Authorize decide. AllowAnonymous routes pass; protected
				// routes still get 401 from the Authorize block below.
				slog.Debug("auth: unrecognized credential, treating as anonymous",
					"pattern", pattern, "err", err)
				principal = identity.ResolvedPrincipal{AuthMethod: "header"}
			}
			if authErr := authzr.Authorize(pattern, principal); authErr != nil {
				status := http.StatusForbidden
				if errors.Is(authErr, authz.ErrUnauthorized) {
					status = http.StatusUnauthorized
				}
				slog.Info("authz: request denied",
					"pattern", pattern,
					"principal", principal.EffectiveID(),
					"anonymous", principal.IsAnonymous(),
					"err", authErr)
				http.Error(w, authErr.Error(), status)
				return
			}
			h(w, r.WithContext(authz.WithPrincipal(r.Context(), principal)))
		}
	}

	srv := &server{store: store, authorizer: authzr}
	approvalSrv := &approvalServer{store: approvalStore, notifier: approvalNotifier, authorizer: authzr}
	govSrv := newGovernanceServer(store, approvalStore, approvalNotifier)
	govbotSrv := &govbotServer{store: govbotStore}
	drillSrv := &restoreDrillServer{store: restoreDrillStore, auditStore: store}
	fleetSrv := &fleetServer{store: fleetStore, approvalStore: approvalStore}
	playbookSrv := &playbookServer{store: playbookStore, runStore: playbookRunStore, feedbackStore: runFeedbackStore, auditStore: store}
	uploadSrv := &uploadServer{store: uploadStore}
	toolResultSrv := &toolResultServer{store: toolResultStore}
	exerciseSrv := &exerciseServer{store: exerciseStore, drills: restoreDrillStore, runs: playbookRunStore, auditStore: store}
	captureSrv := &capturedFaultServer{store: captureStore, auditStore: store}
	playbookRunSrv := &playbookRunServer{store: playbookRunStore, playbookStore: playbookStore, feedbackStore: runFeedbackStore, evaluationStore: runEvaluationStore, usageStore: runUsageStore}
	incidentSrv := &incidentServer{store: incidentStore, runs: playbookRunStore}
	playbookRunStepSrv := &playbookRunStepServer{store: playbookRunStepStore}
	rollbackSrv := &rollbackServer{store: rollbackStore, auditStore: store, fleetStore: fleetStore, approvalStore: approvalStore}
	certCostStore, err := audit.NewCertCostStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create cert cost store", "err", err)
		os.Exit(1)
	}
	faultStabilitySrv := &faultStabilityServer{store: faultStabilityStore, runs: playbookRunStore, costs: certCostStore}
	siteNoteStore, err := audit.NewSiteNoteStore(store.DB(), store.IsPostgres())
	if err != nil {
		slog.Error("failed to create site note store", "err", err)
		os.Exit(1)
	}
	siteNoteSrv := &siteNoteServer{store: siteNoteStore, authorizer: authzr, auditStore: store, playbooks: playbookStore}

	closureSrv := &closureServer{store: store, incidents: incidentStore}

	mux := http.NewServeMux()

	// Audit event endpoints
	mux.HandleFunc("POST /v1/events", auth("POST /v1/events", srv.handleRecordEvent))
	mux.HandleFunc("POST /v1/events/{eventID}/outcome", auth("POST /v1/events/{eventID}/outcome", srv.handleRecordOutcome))
	mux.HandleFunc("GET /v1/events", auth("GET /v1/events", srv.handleQueryEvents))
	mux.HandleFunc("GET /v1/verify", auth("GET /v1/verify", srv.handleVerifyChain))
	mux.HandleFunc("POST /v1/verify/acknowledge", auth("POST /v1/verify/acknowledge", srv.handleAcknowledgeForks))

	// Postmortem closures: a named person's decision about what came of an incident's breach.
	mux.HandleFunc("POST /v1/postmortem/closures", auth("POST /v1/postmortem/closures", closureSrv.handleRecord))
	mux.HandleFunc("GET /v1/postmortem/closures", auth("GET /v1/postmortem/closures", closureSrv.handleList))

	// Approval endpoints
	mux.HandleFunc("POST /v1/approvals", auth("POST /v1/approvals", approvalSrv.handleCreateApproval))
	mux.HandleFunc("GET /v1/approvals", auth("GET /v1/approvals", approvalSrv.handleListApprovals))
	mux.HandleFunc("GET /v1/approvals/pending", auth("GET /v1/approvals/pending", approvalSrv.handlePendingApprovals))
	mux.HandleFunc("GET /v1/approvals/{approvalID}", auth("GET /v1/approvals/{approvalID}", approvalSrv.handleGetApproval))
	mux.HandleFunc("GET /v1/approvals/{approvalID}/wait", auth("GET /v1/approvals/{approvalID}/wait", approvalSrv.handleWaitForApproval))
	mux.HandleFunc("POST /v1/approvals/{approvalID}/approve", auth("POST /v1/approvals/{approvalID}/approve", approvalSrv.handleApprove))
	mux.HandleFunc("POST /v1/approvals/{approvalID}/deny", auth("POST /v1/approvals/{approvalID}/deny", approvalSrv.handleDeny))
	mux.HandleFunc("POST /v1/approvals/{approvalID}/cancel", auth("POST /v1/approvals/{approvalID}/cancel", approvalSrv.handleCancel))

	// Governance endpoints
	mux.HandleFunc("GET /v1/governance/info", auth("GET /v1/governance/info", govSrv.handleGetInfo))
	mux.HandleFunc("GET /v1/governance/policies", auth("GET /v1/governance/policies", govSrv.handleGetPolicySummary))
	mux.HandleFunc("GET /v1/governance/explain", auth("GET /v1/governance/explain", govSrv.handleExplain))
	mux.HandleFunc("POST /v1/governance/check", auth("POST /v1/governance/check", govSrv.handlePolicyCheck))
	mux.HandleFunc("GET /v1/events/{eventID}", auth("GET /v1/events/{eventID}", govSrv.handleGetEvent))

	// Journey endpoint
	mux.HandleFunc("GET /v1/journeys", auth("GET /v1/journeys", srv.handleQueryJourneys))

	// Govbot compliance history endpoints
	mux.HandleFunc("POST /v1/govbot/runs", auth("POST /v1/govbot/runs", govbotSrv.handleSaveRun))
	mux.HandleFunc("GET /v1/govbot/runs", auth("GET /v1/govbot/runs", govbotSrv.handleGetRuns))

	// Restore drill endpoints
	mux.HandleFunc("POST /v1/drills", auth("POST /v1/drills", drillSrv.handleRecordDrill))
	mux.HandleFunc("GET /v1/drills", auth("GET /v1/drills", drillSrv.handleListDrills))
	mux.HandleFunc("GET /v1/drills/{drillID}", auth("GET /v1/drills/{drillID}", drillSrv.handleGetDrill))

	// Exercise endpoints: what a test run on a verified clone left behind
	mux.HandleFunc("POST /v1/exercises", auth("POST /v1/exercises", exerciseSrv.handleRecordExercise))
	mux.HandleFunc("GET /v1/exercises", auth("GET /v1/exercises", exerciseSrv.handleListExercises))
	mux.HandleFunc("GET /v1/exercises/{exerciseID}", auth("GET /v1/exercises/{exerciseID}", exerciseSrv.handleGetExercise))

	// Captured faults (v0.37): real incidents proposed as faults. Anyone may propose; deciding takes dba_lead (route table) and a
	// verified identity (handler).
	mux.HandleFunc("POST /v1/captures", auth("POST /v1/captures", captureSrv.handleProposeCapture))
	mux.HandleFunc("GET /v1/captures", auth("GET /v1/captures", captureSrv.handleListCaptures))
	mux.HandleFunc("GET /v1/captures/{captureID}", auth("GET /v1/captures/{captureID}", captureSrv.handleGetCapture))
	mux.HandleFunc("POST /v1/captures/{captureID}/approve", auth("POST /v1/captures/{captureID}/approve", captureSrv.review(audit.CaptureApproved)))
	mux.HandleFunc("POST /v1/captures/{captureID}/reject", auth("POST /v1/captures/{captureID}/reject", captureSrv.review(audit.CaptureRejected)))

	// Fleet runner job tracking endpoints
	mux.HandleFunc("POST /v1/fleet/jobs", auth("POST /v1/fleet/jobs", fleetSrv.handleCreateJob))
	mux.HandleFunc("GET /v1/fleet/jobs", auth("GET /v1/fleet/jobs", fleetSrv.handleListJobs))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}", auth("GET /v1/fleet/jobs/{jobID}", fleetSrv.handleGetJob))
	mux.HandleFunc("PATCH /v1/fleet/jobs/{jobID}/status", auth("PATCH /v1/fleet/jobs/{jobID}/status", fleetSrv.handleUpdateStatus))
	mux.HandleFunc("POST /v1/fleet/jobs/{jobID}/servers", auth("POST /v1/fleet/jobs/{jobID}/servers", fleetSrv.handleAddServer))
	mux.HandleFunc("PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}", auth("PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}", fleetSrv.handleUpdateServer))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}/servers", auth("GET /v1/fleet/jobs/{jobID}/servers", fleetSrv.handleGetServers))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}/servers/{serverName}", auth("GET /v1/fleet/jobs/{jobID}/servers/{serverName}", fleetSrv.handleGetServer))
	mux.HandleFunc("POST /v1/fleet/jobs/{jobID}/servers/{serverName}/steps", auth("POST /v1/fleet/jobs/{jobID}/servers/{serverName}/steps", fleetSrv.handleAddServerStep))
	mux.HandleFunc("PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}/steps/{stepIndex}", auth("PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}/steps/{stepIndex}", fleetSrv.handleUpdateServerStep))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}/servers/{serverName}/steps", auth("GET /v1/fleet/jobs/{jobID}/servers/{serverName}/steps", fleetSrv.handleGetServerSteps))

	// Fleet playbook endpoints
	mux.HandleFunc("POST /v1/fleet/playbooks", auth("POST /v1/fleet/playbooks", playbookSrv.handleCreate))
	mux.HandleFunc("GET /v1/fleet/playbooks", auth("GET /v1/fleet/playbooks", playbookSrv.handleList))
	mux.HandleFunc("GET /v1/fleet/playbooks/{playbookID}", auth("GET /v1/fleet/playbooks/{playbookID}", playbookSrv.handleGet))
	mux.HandleFunc("PUT /v1/fleet/playbooks/{playbookID}", auth("PUT /v1/fleet/playbooks/{playbookID}", playbookSrv.handleUpdate))
	mux.HandleFunc("DELETE /v1/fleet/playbooks/{playbookID}", auth("DELETE /v1/fleet/playbooks/{playbookID}", playbookSrv.handleDelete))
	mux.HandleFunc("POST /v1/fleet/playbooks/{playbookID}/activate", auth("POST /v1/fleet/playbooks/{playbookID}/activate", playbookSrv.handleActivate))
	mux.HandleFunc("POST /v1/fleet/playbooks/{playbookID}/rollback", auth("POST /v1/fleet/playbooks/{playbookID}/rollback", playbookSrv.handleRollback))
	mux.HandleFunc("POST /v1/fleet/playbooks/{playbookID}/judge-verdict", auth("POST /v1/fleet/playbooks/{playbookID}/judge-verdict", playbookSrv.handleSetJudgeVerdict))
	mux.HandleFunc("POST /v1/fleet/playbooks/{playbookID}/runs", auth("POST /v1/fleet/playbooks/{playbookID}/runs", playbookRunSrv.handleRecord))
	mux.HandleFunc("PATCH /v1/fleet/playbook-runs/{runID}", auth("PATCH /v1/fleet/playbook-runs/{runID}", playbookRunSrv.handleUpdate))
	mux.HandleFunc("GET /v1/fleet/playbooks/{playbookID}/runs", auth("GET /v1/fleet/playbooks/{playbookID}/runs", playbookRunSrv.handleList))
	mux.HandleFunc("GET /v1/fleet/playbooks/{playbookID}/stats", auth("GET /v1/fleet/playbooks/{playbookID}/stats", playbookRunSrv.handleStats))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}", auth("GET /v1/fleet/playbook-runs/{runID}", playbookRunSrv.handleGetRun))
	mux.HandleFunc("GET /v1/fleet/playbook-runs", auth("GET /v1/fleet/playbook-runs", playbookRunSrv.handleListByOutcome))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/feedback-pending", auth("GET /v1/fleet/playbook-runs/feedback-pending", playbookRunSrv.handleListPendingFeedback))
	mux.HandleFunc("POST /v1/fleet/playbook-runs/{runID}/feedback", auth("POST /v1/fleet/playbook-runs/{runID}/feedback", playbookRunSrv.handleSubmitFeedback))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}/feedback", auth("GET /v1/fleet/playbook-runs/{runID}/feedback", playbookRunSrv.handleGetFeedback))
	mux.HandleFunc("POST /v1/fleet/playbook-runs/{runID}/evaluation", auth("POST /v1/fleet/playbook-runs/{runID}/evaluation", playbookRunSrv.handleSubmitEvaluation))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}/evaluation", auth("GET /v1/fleet/playbook-runs/{runID}/evaluation", playbookRunSrv.handleGetEvaluation))
	mux.HandleFunc("POST /v1/fleet/playbook-runs/{runID}/usage", auth("POST /v1/fleet/playbook-runs/{runID}/usage", playbookRunSrv.handleAddRunUsage))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}/usage", auth("GET /v1/fleet/playbook-runs/{runID}/usage", playbookRunSrv.handleGetRunUsage))
	mux.HandleFunc("GET /v1/fleet/series/{seriesID}/version-stats", auth("GET /v1/fleet/series/{seriesID}/version-stats", playbookRunSrv.handleVersionStats))
	mux.HandleFunc("GET /v1/fleet/calibration", auth("GET /v1/fleet/calibration", playbookRunSrv.handleCalibration))
	mux.HandleFunc("GET /v1/fleet/fault-run-history", auth("GET /v1/fleet/fault-run-history", playbookRunSrv.handleFaultRunHistory))

	// Incidents — Phase 1 of the v0.29 incident-entity design (see
	// docs/INCIDENTS.md). One row per user-facing incident, sitting above
	// playbook_runs (one row per hop) — not a replacement for it.
	mux.HandleFunc("POST /v1/incidents", auth("POST /v1/incidents", incidentSrv.handleCreate))
	mux.HandleFunc("PATCH /v1/incidents/{incidentID}", auth("PATCH /v1/incidents/{incidentID}", incidentSrv.handleUpdate))
	mux.HandleFunc("GET /v1/incidents/by-run/{runID}", auth("GET /v1/incidents/by-run/{runID}", incidentSrv.handleGetByEntryRunID))
	mux.HandleFunc("GET /v1/incidents/by-trace/{traceID}", auth("GET /v1/incidents/by-trace/{traceID}", incidentSrv.handleGetByTraceID))
	mux.HandleFunc("GET /v1/incidents/{incidentID}", auth("GET /v1/incidents/{incidentID}", incidentSrv.handleGet))
	mux.HandleFunc("GET /v1/incidents", auth("GET /v1/incidents", incidentSrv.handleList))

	// Fault triage consistency certification (--repeat N results).
	mux.HandleFunc("POST /v1/fleet/fault-stability", auth("POST /v1/fleet/fault-stability", faultStabilitySrv.handleUpsert))
	mux.HandleFunc("GET /v1/fleet/fault-stability", auth("GET /v1/fleet/fault-stability", faultStabilitySrv.handleList))
	mux.HandleFunc("GET /v1/fleet/fault-stability/{faultID}", auth("GET /v1/fleet/fault-stability/{faultID}", faultStabilitySrv.handleGet))
	mux.HandleFunc("GET /v1/fleet/fault-stability/{faultID}/history", auth("GET /v1/fleet/fault-stability/{faultID}/history", faultStabilitySrv.handleHistory))
	mux.HandleFunc("GET /v1/fleet/fault-stability/{faultID}/cost", auth("GET /v1/fleet/fault-stability/{faultID}/cost", faultStabilitySrv.handleCost))

	// Site notes: what a named person knows about the system a database serves.
	mux.HandleFunc("POST /v1/fleet/site-notes", auth("POST /v1/fleet/site-notes", siteNoteSrv.handleCreate))
	mux.HandleFunc("GET /v1/fleet/site-notes", auth("GET /v1/fleet/site-notes", siteNoteSrv.handleList))
	mux.HandleFunc("GET /v1/fleet/site-notes/{noteID}", auth("GET /v1/fleet/site-notes/{noteID}", siteNoteSrv.handleGet))
	mux.HandleFunc("POST /v1/fleet/site-notes/{noteID}/confirm", auth("POST /v1/fleet/site-notes/{noteID}/confirm", siteNoteSrv.handleConfirm))
	mux.HandleFunc("POST /v1/fleet/site-notes/{noteID}/retire", auth("POST /v1/fleet/site-notes/{noteID}/retire", siteNoteSrv.handleRetire))
	mux.HandleFunc("POST /v1/fleet/site-notes/{noteID}/redact", auth("POST /v1/fleet/site-notes/{noteID}/redact", siteNoteSrv.handleRedact))
	mux.HandleFunc("POST /v1/fleet/site-notes/{noteID}/uses", auth("POST /v1/fleet/site-notes/{noteID}/uses", siteNoteSrv.handleRecordUse))

	// Playbook run step endpoints (agent_approve mode)
	mux.HandleFunc("POST /v1/fleet/playbook-runs/{runID}/steps", auth("POST /v1/fleet/playbook-runs/{runID}/steps", playbookRunStepSrv.handleCreateStep))
	mux.HandleFunc("PATCH /v1/fleet/playbook-runs/{runID}/steps/{stepIndex}", auth("PATCH /v1/fleet/playbook-runs/{runID}/steps/{stepIndex}", playbookRunStepSrv.handleUpdateStep))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}/steps", auth("GET /v1/fleet/playbook-runs/{runID}/steps", playbookRunStepSrv.handleListSteps))
	mux.HandleFunc("GET /v1/fleet/playbook-runs/{runID}/pending-step", auth("GET /v1/fleet/playbook-runs/{runID}/pending-step", playbookRunStepSrv.handleGetPendingStep))

	// Approval session endpoints
	mux.HandleFunc("POST /v1/approval/sessions", auth("POST /v1/approval/sessions", approvalSessionSrv.handleCreate))
	mux.HandleFunc("GET /v1/approval/sessions/{sessionID}", auth("GET /v1/approval/sessions/{sessionID}", approvalSessionSrv.handleGet))
	mux.HandleFunc("DELETE /v1/approval/sessions/{sessionID}", auth("DELETE /v1/approval/sessions/{sessionID}", approvalSessionSrv.handleRevoke))

	// Tool result endpoints
	// Upload endpoints
	mux.HandleFunc("POST /v1/uploads", auth("POST /v1/uploads", uploadSrv.handleCreate))
	mux.HandleFunc("GET /v1/uploads/{uploadID}", auth("GET /v1/uploads/{uploadID}", uploadSrv.handleGet))
	mux.HandleFunc("GET /v1/uploads/{uploadID}/content", auth("GET /v1/uploads/{uploadID}/content", uploadSrv.handleGetContent))

	mux.HandleFunc("POST /v1/tool-results", auth("POST /v1/tool-results", toolResultSrv.handleRecord))
	mux.HandleFunc("GET /v1/tool-results", auth("GET /v1/tool-results", toolResultSrv.handleList))

	// Fleet job approval endpoints
	mux.HandleFunc("POST /v1/fleet/jobs/{jobID}/approval", auth("POST /v1/fleet/jobs/{jobID}/approval", fleetSrv.handleCreateJobApproval))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}/approval/{approvalID}", auth("GET /v1/fleet/jobs/{jobID}/approval/{approvalID}", fleetSrv.handleGetJobApproval))

	// Rollback & Undo endpoints
	mux.HandleFunc("POST /v1/rollbacks", auth("POST /v1/rollbacks", rollbackSrv.handleInitiateRollback))
	mux.HandleFunc("GET /v1/rollbacks", auth("GET /v1/rollbacks", rollbackSrv.handleListRollbacks))
	mux.HandleFunc("GET /v1/rollbacks/{rollbackID}", auth("GET /v1/rollbacks/{rollbackID}", rollbackSrv.handleGetRollback))
	mux.HandleFunc("POST /v1/rollbacks/{rollbackID}/cancel", auth("POST /v1/rollbacks/{rollbackID}/cancel", rollbackSrv.handleCancelRollback))
	mux.HandleFunc("POST /v1/events/{eventID}/rollback-plan", auth("POST /v1/events/{eventID}/rollback-plan", rollbackSrv.handleDeriveRollbackPlan))
	mux.HandleFunc("POST /v1/fleet/jobs/{jobID}/rollback", auth("POST /v1/fleet/jobs/{jobID}/rollback", rollbackSrv.handleInitiateFleetRollback))
	mux.HandleFunc("GET /v1/fleet/jobs/{jobID}/rollback", auth("GET /v1/fleet/jobs/{jobID}/rollback", rollbackSrv.handleGetFleetRollback))

	// Health endpoint
	mux.HandleFunc("GET /health", auth("GET /health", srv.handleHealth))
	mux.HandleFunc("GET /ready", auth("GET /ready", srv.handleReady))

	httpServer := &http.Server{
		Addr:         cfg.listenAddr,
		Handler:      mux,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
	}

	// Graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Start background workers
	go approvalSrv.startExpirationWorker(ctx)

	go func() {
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		slog.Info("shutting down audit service...")
		cancel()
		httpServer.Shutdown(context.Background())
	}()

	backend := "sqlite"
	if store.IsPostgres() {
		backend = "postgres"
	}
	slog.Info("audit service starting",
		"version", buildinfo.Version,
		"listen", cfg.listenAddr,
		"db", audit.RedactDSN(cfg.dbPath),
		"backend", backend,
		"socket", cfg.socketPath,
		"authz_enforcing", enforcing)

	if err := httpServer.ListenAndServe(); err != http.ErrServerClosed {
		slog.Error("server error", "err", err)
		os.Exit(1)
	}

	_ = ctx // silence unused warning
	slog.Info("audit service stopped")
}

type server struct {
	store *audit.Store
	// authorizer is for the checks a handler makes itself, beyond the route's permission entry.
	// Nil means none, as in tests that exercise a handler directly.
	authorizer *authz.Authorizer
}

func (s *server) handleRecordEvent(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	var event audit.Event
	if err := json.Unmarshal(body, &event); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.store.Record(r.Context(), &event); err != nil {
		slog.Error("failed to record event", "err", err)
		http.Error(w, "failed to record event", http.StatusInternalServerError)
		return
	}

	// Log policy decisions at an appropriate level so denials are visible in the
	// auditd log alongside the explain-endpoint decisions.
	if event.PolicyDecision != nil {
		pd := event.PolicyDecision
		attrs := []any{
			"event_id", event.EventID,
			"action", pd.Action,
			"resource_type", pd.ResourceType,
			"resource_name", pd.ResourceName,
			"effect", pd.Effect,
			"policy", pd.PolicyName,
		}
		if pd.Message != "" {
			attrs = append(attrs, "message", pd.Message)
		}
		switch pd.Effect {
		case "deny":
			slog.Warn("policy decision recorded: DENY", attrs...)
		case "require_approval":
			slog.Info("policy decision recorded: REQUIRE_APPROVAL", attrs...)
		default:
			slog.Debug("policy decision recorded: ALLOW", attrs...)
		}
	}

	// Return the event with computed hashes
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"event_id":   event.EventID,
		"event_hash": event.EventHash,
		"prev_hash":  event.PrevHash,
	})
}

func (s *server) handleRecordOutcome(w http.ResponseWriter, r *http.Request) {
	eventID := r.PathValue("eventID")
	if eventID == "" {
		http.Error(w, "missing event ID", http.StatusBadRequest)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "failed to read body", http.StatusBadRequest)
		return
	}

	var outcome audit.Outcome
	if err := json.Unmarshal(body, &outcome); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}

	if err := s.store.RecordOutcome(r.Context(), eventID, &outcome); err != nil {
		slog.Error("failed to record outcome", "err", err, "event_id", eventID)
		http.Error(w, "failed to record outcome", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

func (s *server) handleQueryEvents(w http.ResponseWriter, r *http.Request) {
	opts := audit.QueryOptions{
		Limit: 100,
	}

	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Limit = n
		}
	}

	if v := r.URL.Query().Get("session_id"); v != "" {
		opts.SessionID = v
	}
	if v := r.URL.Query().Get("trace_id"); v != "" {
		opts.TraceID = v
	}
	if v := r.URL.Query().Get("trace_id_prefix"); v != "" {
		opts.TraceIDPrefix = v
	}
	if v := r.URL.Query().Get("event_type"); v != "" {
		opts.EventType = audit.EventType(v)
	}
	if v := r.URL.Query().Get("types"); v != "" {
		for _, t := range strings.Split(v, ",") {
			if t = strings.TrimSpace(t); t != "" {
				opts.EventTypes = append(opts.EventTypes, audit.EventType(t))
			}
		}
	}
	if v := r.URL.Query().Get("agent"); v != "" {
		opts.Agent = v
	}
	if v := r.URL.Query().Get("action_class"); v != "" {
		opts.ActionClass = audit.ActionClass(v)
	}
	if v := r.URL.Query().Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
			opts.Since = t
		} else if t, err := time.Parse(time.RFC3339, v); err == nil {
			opts.Since = t
		}
	}
	if v := r.URL.Query().Get("outcome_status"); v != "" {
		opts.OutcomeStatus = v
	}
	if v := r.URL.Query().Get("origin"); v != "" {
		opts.Origin = v
	}
	if v := r.URL.Query().Get("tool_name"); v != "" {
		opts.ToolName = v
	}
	if v := r.URL.Query().Get("ticket"); v != "" {
		opts.Ticket = v
	}

	events, err := s.store.Query(r.Context(), opts)
	if err != nil {
		slog.Error("failed to query events", "err", err)
		http.Error(w, "failed to query events", http.StatusInternalServerError)
		return
	}

	if events == nil {
		events = []audit.Event{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(events)
}

func (s *server) handleQueryJourneys(w http.ResponseWriter, r *http.Request) {
	opts := audit.JourneyOptions{Limit: 50}

	q := r.URL.Query()
	if v := q.Get("user"); v != "" {
		opts.UserID = v
	}
	if v := q.Get("from"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			opts.From = t
		}
	}
	if v := q.Get("until"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			opts.Until = t
		}
	}
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			opts.Limit = n
		}
	}
	if v := q.Get("since"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			opts.Since = d
		}
	}
	if v := q.Get("purpose"); v != "" {
		opts.Purpose = v
	}
	if v := q.Get("category"); v != "" {
		opts.Category = v
	}
	if v := q.Get("outcome"); v != "" {
		opts.Outcome = v
	}
	if q.Get("has_retries") == "true" {
		opts.HasRetries = true
	}
	if v := q.Get("trace_id"); v != "" {
		opts.TraceID = v
	}
	if v := q.Get("trace_id_prefix"); v != "" {
		opts.TraceIDPrefix = v
	}
	if v := q.Get("origin"); v != "" {
		opts.Origin = v
	}
	if q.Get("incident_only") == "true" {
		opts.IncidentOnly = true
	}
	// run_id translates a plr_* playbook run ID to its trace_id so callers can
	// navigate directly from an incident to its journey.
	// If the run doesn't exist or has no trace, return [] rather than all journeys.
	if v := q.Get("run_id"); v != "" && opts.TraceID == "" {
		traceID, err := s.store.GetTraceIDByRunID(r.Context(), v)
		if err != nil || traceID == "" {
			w.Header().Set("Content-Type", "application/json")
			if encErr := json.NewEncoder(w).Encode([]any{}); encErr != nil {
				slog.Warn("failed to encode empty journeys response", "err", encErr)
			}
			return
		}
		opts.TraceID = traceID
	}

	journeys, err := s.store.QueryJourneys(r.Context(), opts)
	if err != nil {
		slog.Error("failed to query journeys", "err", err)
		http.Error(w, "failed to query journeys", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(journeys)
}

func (s *server) handleVerifyChain(w http.ResponseWriter, r *http.Request) {
	status, err := s.store.VerifyIntegrity(r.Context())
	if err != nil {
		slog.Error("failed to verify chain", "err", err)
		http.Error(w, "failed to verify chain", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

// handleAcknowledgeForks: POST /v1/verify/acknowledge {"reason": "..."}. Admin only. It writes
// one chain_checkpoint event, in the caller's name, that accepts every fork in the chain not yet
// acknowledged, and answers with what it accepted and the chain's status afterwards. It never
// alters an event: a fork is two writers that appended from the same tip, both branches are
// present and every hash is valid, so what is recorded is accepted as it is. A missing link or a
// hash that does not match is not a fork and stays reported as broken.
func (s *server) handleAcknowledgeForks(w http.ResponseWriter, r *http.Request) {
	if s.authorizer != nil && s.authorizer.Require(authz.PrincipalFromContext(r.Context()), s.authorizer.AdminRole()) != nil {
		http.Error(w, "acknowledging a fork in the audit chain takes the "+s.authorizer.AdminRole()+" role", http.StatusForbidden)
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&body); err != nil {
		http.Error(w, `a reason is required: {"reason": "..."}`, http.StatusBadRequest)
		return
	}
	by, err := requirePerson(r, "acknowledging a fork")
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	acked, err := s.store.AcknowledgeForks(r.Context(), by, body.Reason)
	switch {
	case errors.Is(err, audit.ErrCheckpointInvalid):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case err != nil:
		slog.Error("failed to acknowledge forks in the audit chain", "err", err)
		http.Error(w, "failed to acknowledge forks", http.StatusInternalServerError)
		return
	}
	status, err := s.store.VerifyIntegrity(r.Context())
	if err != nil {
		slog.Error("failed to verify chain after acknowledging", "err", err)
		http.Error(w, "failed to verify chain", http.StatusInternalServerError)
		return
	}
	if len(acked) > 0 {
		slog.Warn("audit chain forks acknowledged", "by", by, "forks", len(acked), "reason", body.Reason)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"acknowledged": acked, "status": status})
}

func (s *server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok", "version": buildinfo.Version})
}

// handleReady is a real readiness check, distinct from handleHealth's static
// liveness response on purpose: a liveness-probe failure restarts the
// process, which does nothing to fix a broken database, so liveness must
// stay dependency-free. Readiness is exactly the place a real DB/schema
// check belongs — found live 2026-09-29 when auditd's own process kept
// running (and /health kept returning 200) against a Postgres backend whose
// volume had been recreated empty out from under it: the process was alive,
// but every real query failed with "relation \"audit_events\" does not
// exist" until the process was restarted to re-run schema creation. A
// readiness probe wired to this endpoint would have caught that immediately
// instead of surfacing as a downstream 500 through the gateway.
func (s *server) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := s.store.DB().PingContext(ctx); err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "reason": "database unreachable: " + err.Error()})
		return
	}

	// A successful Ping only proves the connection works, not that the
	// schema is loaded — a fresh, empty database pings fine. Query the most
	// foundational table (created first, by the base Store, before any
	// specialized store) to confirm schema creation actually ran.
	var dummy int
	if err := s.store.DB().QueryRowContext(ctx, "SELECT 1 FROM audit_events LIMIT 1").Scan(&dummy); err != nil && err != sql.ErrNoRows {
		w.WriteHeader(http.StatusServiceUnavailable)
		json.NewEncoder(w).Encode(map[string]string{"status": "not ready", "reason": "schema not loaded: " + err.Error()})
		return
	}

	json.NewEncoder(w).Encode(map[string]string{"status": "ready", "version": buildinfo.Version})
}

// envOrDefault returns the value of the environment variable named by key,
// or def if the variable is not set or empty.
func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
