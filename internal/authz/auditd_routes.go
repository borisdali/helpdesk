package authz

// DefaultAuditdPermissions is the single source of truth for authorization on
// the auditd service. Keys are Go 1.22 ServeMux patterns exactly as registered
// in cmd/auditd/main.go.
var DefaultAuditdPermissions = map[string]Permission{
	// ── Public ────────────────────────────────────────────────────────────────
	"GET /health": {AllowAnonymous: true},
	"GET /ready":  {AllowAnonymous: true},

	// ── Authenticated reads: any verified user ────────────────────────────────
	"GET /v1/events":                                        {AdminBypass: true},
	"GET /v1/events/{eventID}":                              {AdminBypass: true},
	"GET /v1/verify":                                        {AdminBypass: true},
	"GET /v1/journeys":                                      {AdminBypass: true},
	"GET /v1/approvals":                                     {AdminBypass: true},
	"GET /v1/approvals/pending":                             {AdminBypass: true},
	"GET /v1/approvals/{approvalID}":                        {AdminBypass: true},
	"GET /v1/approvals/{approvalID}/wait":                   {AdminBypass: true},
	"GET /v1/governance/info":                               {AllowAnonymous: true},
	"GET /v1/governance/policies":                           {AdminBypass: true},
	"GET /v1/governance/explain":                            {AdminBypass: true},
	"GET /v1/govbot/runs":                                   {AdminBypass: true},
	"GET /v1/fleet/jobs":                                    {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}":                            {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}/servers":                    {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}/servers/{serverName}":       {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}/servers/{serverName}/steps": {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}/approval/{approvalID}":      {AdminBypass: true},

	// Playbook reads
	"GET /v1/fleet/playbooks":              {AdminBypass: true},
	"GET /v1/fleet/playbooks/{playbookID}": {AdminBypass: true},

	// Site notes. Any authenticated caller may write a note and read them; whether
	// a pre-registered note is born confirmed depends on the caller's role (the
	// handler decides). Confirming and retiring take dba_lead, which changes what
	// the system will do.
	"POST /v1/fleet/site-notes":                  {AdminBypass: true},
	"GET /v1/fleet/site-notes":                   {AdminBypass: true},
	"GET /v1/fleet/site-notes/{noteID}":          {AdminBypass: true},
	"POST /v1/fleet/site-notes/{noteID}/confirm": {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /v1/fleet/site-notes/{noteID}/retire":  {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /v1/fleet/site-notes/{noteID}/redact":  {RequireRoles: []string{"admin"}, AdminBypass: true},
	"POST /v1/fleet/site-notes/{noteID}/uses":    {AdminBypass: true},

	// Accepting a fork in the audit chain as explained. It changes what the audit trail reports
	// about itself, so it takes the admin role and the handler names the person.
	"POST /v1/verify/acknowledge": {RequireRoles: []string{"admin"}, AdminBypass: true},

	// Postmortem closures. Any authenticated, named person may record one and read them, like a
	// site note: it records a decision and changes nothing the system does. Whether "accepted"
	// should take a role is the decision-rights question, planned for v0.38.
	"POST /v1/postmortem/closures": {AdminBypass: true},
	"GET /v1/postmortem/closures":  {AdminBypass: true},

	// ── Service-only writes: machine-to-machine paths ─────────────────────────
	// These endpoints are called by agents and fleet-runner service accounts,
	// not by human users. ServiceOnly rejects human callers even in enforcing mode.

	// Audit event writes (called by gateway's GatewayAuditor and agents)
	"POST /v1/events":                   {ServiceOnly: true, AdminBypass: true},
	"POST /v1/events/{eventID}/outcome": {ServiceOnly: true, AdminBypass: true},

	// Approval creation (called by agents when a policy requires approval)
	"POST /v1/approvals": {ServiceOnly: true, AdminBypass: true},

	// Policy check (called by agents for pre-flight governance evaluation)
	"POST /v1/governance/check": {ServiceOnly: true, AdminBypass: true},

	// Govbot compliance history write
	"POST /v1/govbot/runs": {ServiceOnly: true, AdminBypass: true},

	// Playbook writes. Activation takes dba_lead; a rollback is protective and urgent, so oncall and sre
	// may also (v0.37).
	"POST /v1/fleet/playbooks":                       {AdminBypass: true},
	"PUT /v1/fleet/playbooks/{playbookID}":           {AdminBypass: true},
	"DELETE /v1/fleet/playbooks/{playbookID}":        {AdminBypass: true},
	"POST /v1/fleet/playbooks/{playbookID}/activate": {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /v1/fleet/playbooks/{playbookID}/rollback": {RequireRoles: []string{"dba_lead", "oncall", "sre"}, AdminBypass: true},

	// What a certification batch cost (read; the cost is written by the cert upsert itself).
	"GET /v1/fleet/fault-stability/{faultID}/cost": {AdminBypass: true},

	// Playbook run tracking (recording called by gateway service account; reads open to any authenticated user)
	"POST /v1/fleet/playbooks/{playbookID}/runs": {ServiceOnly: true, AdminBypass: true},
	"GET /v1/fleet/playbooks/{playbookID}/runs":  {AdminBypass: true},
	"GET /v1/fleet/playbooks/{playbookID}/stats": {AdminBypass: true},
	"PATCH /v1/fleet/playbook-runs/{runID}":      {AdminBypass: true},
	"GET /v1/fleet/playbook-runs/{runID}":        {AdminBypass: true},

	// What a run used and what ran it (v0.37): the model, the agent's build and the tokens. Reported by the gateway's service
	// account for the hop an agent ran, never by a person; reads are open to any authenticated user.
	"POST /v1/fleet/playbook-runs/{runID}/usage": {ServiceOnly: true, AdminBypass: true},
	"GET /v1/fleet/playbook-runs/{runID}/usage":  {AdminBypass: true},

	// Incidents (v0.29 incident-entity design — see docs/INCIDENTS.md). Created
	// by the gateway's service account on a genuine entry-point playbook run;
	// reads/updates open to any authenticated user, same convention as
	// playbook-runs above.
	"POST /v1/incidents":                   {ServiceOnly: true, AdminBypass: true},
	"PATCH /v1/incidents/{incidentID}":     {AdminBypass: true},
	"GET /v1/incidents/{incidentID}":       {AdminBypass: true},
	"GET /v1/incidents/by-run/{runID}":     {AdminBypass: true},
	"GET /v1/incidents/by-trace/{traceID}": {AdminBypass: true},
	"GET /v1/incidents":                    {AdminBypass: true},

	// Restore drills (v0.36). Recorded by the gateway's service account on behalf
	// of an authorized person; the gateway, not auditd, decides who may record
	// one. Reads are open to any authenticated user.
	"POST /v1/drills":          {ServiceOnly: true, AdminBypass: true},
	"GET /v1/drills":           {AdminBypass: true},
	"GET /v1/drills/{drillID}": {AdminBypass: true},

	// Exercises (v0.37): what a test run on a verified clone left behind. Recorded by the gateway's service account on behalf of
	// the caller, who may be any authenticated user: the server checks the license drill and every hop's run against what is on
	// record, so a record cannot claim what is not there. Reads are open to any authenticated user.
	"POST /v1/exercises":             {ServiceOnly: true, AdminBypass: true},
	"GET /v1/exercises":              {AdminBypass: true},
	"GET /v1/exercises/{exerciseID}": {AdminBypass: true},

	// Captured faults (v0.37): a real incident proposed as a fault. Any authenticated caller may propose and read (the handler
	// names the proposer from the verified identity); approving or rejecting is a decision about what may be replayed against
	// infrastructure, so it takes dba_lead, and the handler refuses it when no identity provider is enforcing.
	"POST /v1/captures":                     {AdminBypass: true},
	"GET /v1/captures":                      {AdminBypass: true},
	"GET /v1/captures/{captureID}":          {AdminBypass: true},
	"POST /v1/captures/{captureID}/approve": {RequireRoles: []string{"dba_lead"}, AdminBypass: true},
	"POST /v1/captures/{captureID}/reject":  {RequireRoles: []string{"dba_lead"}, AdminBypass: true},

	// Upload endpoints (operator file uploads, e.g. PostgreSQL log files)
	"POST /v1/uploads":                   {AdminBypass: true},
	"GET /v1/uploads/{uploadID}":         {AdminBypass: true},
	"GET /v1/uploads/{uploadID}/content": {AdminBypass: true},

	// Tool result endpoints
	"POST /v1/tool-results": {ServiceOnly: true, AdminBypass: true},
	"GET /v1/tool-results":  {AdminBypass: true},

	// Fleet-runner lifecycle writes
	"POST /v1/fleet/jobs":                                                 {ServiceOnly: true, AdminBypass: true},
	"PATCH /v1/fleet/jobs/{jobID}/status":                                 {ServiceOnly: true, AdminBypass: true},
	"POST /v1/fleet/jobs/{jobID}/servers":                                 {ServiceOnly: true, AdminBypass: true},
	"PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}":                   {ServiceOnly: true, AdminBypass: true},
	"POST /v1/fleet/jobs/{jobID}/servers/{serverName}/steps":              {ServiceOnly: true, AdminBypass: true},
	"PATCH /v1/fleet/jobs/{jobID}/servers/{serverName}/steps/{stepIndex}": {ServiceOnly: true, AdminBypass: true},
	"POST /v1/fleet/jobs/{jobID}/approval":                                {ServiceOnly: true, AdminBypass: true},

	// ── Role-required: human approval actions ─────────────────────────────────

	// Coarse middleware gate: dba OR fleet-approver passes through.
	// The handler then calls authzr.Require() with the specific role for the
	// approval type (fleet job → fleet-approver only; db action → dba only).
	"POST /v1/approvals/{approvalID}/approve": {
		RequireRoles: []string{"dba", "fleet-approver"},
		AdminBypass:  true,
	},
	"POST /v1/approvals/{approvalID}/deny": {
		RequireRoles: []string{"dba", "fleet-approver"},
		AdminBypass:  true,
	},

	// Cancel: any authenticated caller (ownership/requester check is in the handler).
	"POST /v1/approvals/{approvalID}/cancel": {AdminBypass: true},

	// ── Rollback & Undo ───────────────────────────────────────────────────────

	// Read-only: any authenticated caller can query rollbacks and derive plans.
	"GET /v1/rollbacks":                       {AdminBypass: true},
	"GET /v1/rollbacks/{rollbackID}":          {AdminBypass: true},
	"POST /v1/events/{eventID}/rollback-plan": {AdminBypass: true},
	"GET /v1/fleet/jobs/{jobID}/rollback":     {AdminBypass: true},

	// Mutation: requires operator or admin role.
	"POST /v1/rollbacks": {
		RequireRoles: []string{"operator", "admin"},
		AdminBypass:  true,
	},
	"POST /v1/rollbacks/{rollbackID}/cancel": {
		RequireRoles: []string{"operator", "admin"},
		AdminBypass:  true,
	},
	"POST /v1/fleet/jobs/{jobID}/rollback": {
		RequireRoles: []string{"operator", "fleet-approver", "admin"},
		AdminBypass:  true,
	},
}
