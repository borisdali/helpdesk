package authz

// DefaultGatewayPermissions is the single source of truth for authorization on
// the REST gateway. Keys are Go 1.22 ServeMux patterns exactly as registered
// in Gateway.RegisterRoutes.
var DefaultGatewayPermissions = map[string]Permission{
	// ── Public: no authentication required ────────────────────────────────────
	"GET /health":                  {AllowAnonymous: true},
	"GET /metrics":                 {AllowAnonymous: true}, // Prometheus scrapes
	"GET /api/v1/agents":           {AllowAnonymous: true},
	"GET /api/v1/tools":            {AllowAnonymous: true},
	"GET /api/v1/tools/{toolName}": {AllowAnonymous: true},
	"GET /api/v1/roles":            {AllowAnonymous: true},

	// ── Authenticated: any verified (non-anonymous) user ──────────────────────
	"POST /api/v1/query":                   {AdminBypass: true},
	"POST /api/v1/incidents":               {AdminBypass: true},
	"GET /api/v1/incidents":                {AdminBypass: true},
	"GET /api/v1/incidents/{runID}":        {AdminBypass: true},
	"POST /api/v1/research":                {AdminBypass: true},
	"GET /api/v1/infrastructure":           {AdminBypass: true},
	"GET /api/v1/databases":                {AdminBypass: true},
	"GET /api/v1/availability-ledger":      {AdminBypass: true},
	"POST /api/v1/admin/infra/register-db": {AdminBypass: true},

	// Restore drills: recording is open to whoever may approve a recovery gate
	// (proceed-escalation below), the same rule until decision rights land.
	"POST /api/v1/drills":     {AdminBypass: true},
	"GET /api/v1/drills":      {AdminBypass: true},
	"GET /api/v1/drills/{id}": {AdminBypass: true},

	// Exercises (v0.37): what a test run on a verified clone left behind. Open to any authenticated user, like drills: the audit
	// service checks the license drill and the hops' runs against what is on record.
	"POST /api/v1/exercises":     {AdminBypass: true},
	"GET /api/v1/exercises":      {AdminBypass: true},
	"GET /api/v1/exercises/{id}": {AdminBypass: true},

	// Captured faults (v0.37): proxied to auditd, which names the proposer and enforces dba_lead for approve and reject against
	// the operator named in X-User. The gateway checks the role too, so a caller without it is turned away at the edge.
	"POST /api/v1/captures":                     {AdminBypass: true},
	"GET /api/v1/captures":                      {AdminBypass: true},
	"GET /api/v1/captures/{captureID}":          {AdminBypass: true},
	"POST /api/v1/captures/{captureID}/approve": {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /api/v1/captures/{captureID}/reject":  {RequireRoles: []string{"dba_lead"}, AdminBypass: true},

	// Governance reads
	"GET /api/v1/governance":                   {AdminBypass: true},
	"GET /api/v1/governance/policies":          {AdminBypass: true},
	"GET /api/v1/governance/explain":           {AdminBypass: true},
	"GET /api/v1/governance/events":            {AdminBypass: true},
	"GET /api/v1/governance/events/{eventID}":  {AdminBypass: true},
	"GET /api/v1/governance/approvals/pending": {AdminBypass: true},
	"GET /api/v1/governance/approvals":         {AdminBypass: true},
	"GET /api/v1/governance/verify":            {AdminBypass: true},
	"GET /api/v1/governance/journeys":          {AdminBypass: true},
	"GET /api/v1/governance/govbot/runs":       {AdminBypass: true},

	// Governance approval actions — mirror auditd's POST /v1/approvals/{id}/{approve,deny}
	// (coarse gateway check; auditd applies the per-approval-type role).
	"POST /api/v1/governance/approvals/{approvalID}/approve": {
		RequireRoles: []string{"dba", "fleet-approver"},
		AdminBypass:  true,
	},
	"POST /api/v1/governance/approvals/{approvalID}/deny": {
		RequireRoles: []string{"dba", "fleet-approver"},
		AdminBypass:  true,
	},

	// Tool result query
	"GET /api/v1/tool-results": {AdminBypass: true},

	// Decision Hub: unified view and resolution of pending gates, fleet approvals, step approvals.
	"GET /api/v1/decisions":               {AdminBypass: true},
	"GET /api/v1/decisions/{id}":          {AdminBypass: true},
	"POST /api/v1/decisions/{id}/resolve": {AdminBypass: true},

	// Git webhook adapter: HMAC-validated by the handler itself; no Bearer auth.
	"POST /api/v1/webhooks/git": {AllowAnonymous: true},

	// Fleet reads and plan (plan is a dry-run — any authenticated user may preview)
	"POST /api/v1/fleet/plan":                                   {AdminBypass: true},
	"POST /api/v1/fleet/snapshot":                               {AdminBypass: true},
	"POST /api/v1/fleet/review":                                 {AdminBypass: true},
	"GET /api/v1/fleet/jobs":                                    {AdminBypass: true},
	"GET /api/v1/fleet/jobs/{jobID}":                            {AdminBypass: true},
	"GET /api/v1/fleet/jobs/{jobID}/servers":                    {AdminBypass: true},
	"GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}":       {AdminBypass: true},
	"GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}/steps": {AdminBypass: true},
	"GET /api/v1/fleet/jobs/{jobID}/approval/{approvalID}":      {AdminBypass: true},

	// Uploads: operator file uploads for agent analysis (e.g. PostgreSQL log files)
	"POST /api/v1/fleet/uploads":                   {AdminBypass: true},
	"GET /api/v1/fleet/uploads/{uploadID}":         {AdminBypass: true},
	"GET /api/v1/fleet/uploads/{uploadID}/content": {AdminBypass: true},

	// Site notes: proxied to auditd, which enforces the confirming role (dba_lead)
	// for confirm and retire against the operator named in X-User.
	"POST /api/v1/fleet/site-notes":                  {AdminBypass: true},
	"GET /api/v1/fleet/site-notes":                   {AdminBypass: true},
	"GET /api/v1/fleet/site-notes/{noteID}":          {AdminBypass: true},
	"POST /api/v1/fleet/site-notes/{noteID}/confirm": {AdminBypass: true},
	"POST /api/v1/fleet/site-notes/{noteID}/retire":  {AdminBypass: true},
	"POST /api/v1/fleet/site-notes/{noteID}/redact":  {AdminBypass: true},

	// Postmortem closures (proxied to auditd, where the handler names the person).
	"POST /api/v1/postmortem/closures": {AdminBypass: true},
	"GET /api/v1/postmortem/closures":  {AdminBypass: true},

	// Fleet playbooks: CRUD + run (any authenticated user; same as /fleet/plan), EXCEPT activate and
	// rollback. Putting a version live is a decision with consequences, so it takes a role (it was open
	// to any authenticated user until v0.37); a rollback is protective and urgent, so it takes a wider set.
	"GET /api/v1/fleet/playbooks":                                 {AdminBypass: true},
	"GET /api/v1/fleet/playbooks/{playbookID}":                    {AdminBypass: true},
	"POST /api/v1/fleet/playbooks":                                {AdminBypass: true},
	"PUT /api/v1/fleet/playbooks/{playbookID}":                    {AdminBypass: true},
	"DELETE /api/v1/fleet/playbooks/{playbookID}":                 {AdminBypass: true},
	"POST /api/v1/fleet/playbooks/from-trace":                     {AdminBypass: true},
	"POST /api/v1/fleet/playbooks/import":                         {AdminBypass: true},
	"POST /api/v1/fleet/playbooks/{playbookID}/activate":          {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /api/v1/fleet/playbooks/{playbookID}/rollback":          {RequireRoles: []string{"dba_lead", "oncall", "sre"}, AdminBypass: true},
	"POST /api/v1/fleet/playbooks/{playbookID}/run":               {AdminBypass: true},
	"GET /api/v1/fleet/playbooks/{playbookID}/runs":               {AdminBypass: true},
	"GET /api/v1/fleet/playbooks/{playbookID}/stats":              {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs":                             {AdminBypass: true},
	"PATCH /api/v1/fleet/playbook-runs/{runID}":                   {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}":                     {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/steps":               {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/pending-step":        {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/events":              {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/feedback":            {AdminBypass: true},
	"POST /api/v1/fleet/playbook-runs/{runID}/feedback":           {AdminBypass: true},
	"POST /api/v1/fleet/playbook-runs/{runID}/request-feedback":   {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/evaluation":          {AdminBypass: true},
	"POST /api/v1/fleet/playbook-runs/{runID}/evaluation":         {AdminBypass: true},
	"GET /api/v1/fleet/playbook-runs/{runID}/usage":               {AdminBypass: true},
	"POST /api/v1/fleet/playbook-runs/{runID}/proceed":            {AdminBypass: true},
	"POST /api/v1/fleet/playbook-runs/{runID}/proceed-escalation": {AdminBypass: true},
	"GET /api/v1/fleet/series/{seriesID}/version-stats":           {AdminBypass: true},
	"GET /api/v1/fleet/calibration":                               {AdminBypass: true},
	"GET /api/v1/fleet/fault-run-history":                         {AdminBypass: true},

	// ── Role-required ─────────────────────────────────────────────────────────

	// DB tools: direct tool invocation bypasses the orchestrator; restrict to
	// roles with a legitimate operational need.
	"POST /api/v1/db/{tool}": {
		RequireRoles: []string{"dba", "sre", "oncall", "sre-automation"},
		AdminBypass:  true,
	},

	// K8s tools: same rationale.
	"POST /api/v1/k8s/{tool}": {
		RequireRoles: []string{"sre", "k8s-admin", "oncall", "sre-automation"},
		AdminBypass:  true,
	},

	// Fleet job submission: fleet-operator role required to create a live job.
	"POST /api/v1/fleet/jobs": {
		RequireRoles: []string{"fleet-operator"},
		AdminBypass:  true,
	},
}
