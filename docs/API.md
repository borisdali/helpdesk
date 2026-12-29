# aiHelpDesk API Reference

aiHelpDesk exposes three distinct API surfaces:

| API | Port | Who uses it |
|---|---|---|
| [Gateway REST API](#gateway-rest-api-port-8080) | `8080` | Operators, upstream agents, automation |
| [auditd API](#auditd-api-port-1199) | `1199` | Operators (approval writes), `approvals` CLI, `govexplain` CLI |
| [Agent A2A API](#agent-a2a-api-ports-11001106) | `1100`–`1106` | Custom integrations that speak the A2A protocol natively |

All three services speak HTTP and return `application/json`.

---

## Gateway REST API (port 8080)

The gateway is the primary entry point. It translates REST calls into [A2A](https://google.github.io/A2A/) messages to sub-agents and proxies read-only governance queries to `auditd`. Use this for all routine operations.

**Base URL:** `http://localhost:8080`

### Response envelope

Agent endpoints (`/api/v1/query`, `/api/v1/db/{tool}`, etc.) return:

```json
{
  "agent":      "postgres_database_agent",
  "task_id":    "task-abc123",
  "state":      "completed",
  "text":       "Replication lag is 0 ms on all replicas.",
  "context_id": "ctx_7f3a9b2e",
  "artifacts":  []
}
```

`context_id` is present on all agent responses. Pass it back in `POST /api/v1/query` to continue the conversation in the same agent session (see [`POST /api/v1/query`](#post-apiv1query)).

`tool_calls` (the tools the agent called) and `run_usage` are present when the agent reports them. `run_usage` is what the call used: `{ "model_vendor", "model_name", "agent_build", "llm_calls", "input_tokens", "output_tokens", "usage_reported" }` (see [`GET /api/v1/fleet/playbook-runs/{runID}/usage`](#get-apiv1fleetplaybook-runsrunidusage)). An agent built before v0.37 does not report it and the field is then absent, which is not the same as zero.

Error responses: `{ "error": "<reason>" }`

The response header `X-Trace-ID` is set on every agent call. Pass it in the request to pin a specific trace ID for end-to-end correlation across gateway and agent audit logs.

### HTTP status codes

| Status | Meaning |
|---|---|
| `200 OK` | Agent task completed and the response text is the agent's output |
| `400 Bad Request` | Malformed request (missing required fields, invalid JSON or unknown tool name) |
| `401 Unauthorized` | Authentication failed (bad or missing API key / JWT) or caller is anonymous on an endpoint that requires identity |
| `403 Forbidden` | Role-based authorization denied the request (wrong or missing role), a governance policy denied the operation or the operating mode blocks the action. The response body identifies which layer rejected the request. |
| `422 Unprocessable Entity` | The request was well-formed but failed semantic validation (e.g. fleet planner returned an unknown tool or targeted a restricted server) |
| `502 Bad Gateway` | The A2A task itself failed (agent runner error) or the agent service is unreachable |
| `503 Service Unavailable` | A required service (e.g. fleet planner, auditd) is not configured |

**Note on `403` vs `200` for policy denials:** For direct tool calls (`/api/v1/db/{tool}`, `/api/v1/k8s/{tool}`), policy denials are detected from the agent response text and returned as `403`. For natural-language queries (`/api/v1/query`), the agent decides how to present a denial in its prose response — the gateway cannot reliably distinguish a policy-blocked tool call from a successful but empty result in that path, so callers should inspect `text` for policy denial details.

---

### `GET /health`

Liveness probe. Returns `{"status":"ok"}` when the gateway is up and all agents have been discovered. Useful for load balancer health checks and `docker compose up --wait`.

```bash
curl http://localhost:8080/health
```

---

### `GET /api/v1/agents`

List all registered agents and their A2A metadata.

```bash
curl http://localhost:8080/api/v1/agents
```

Response: array of agent objects with `name`, `invoke_url`, `description`, `version`, `skills`.

---

### `GET /api/v1/tools`

List all tools registered in the tool registry, built from the live agent cards. Includes the tool's action class (`read`, `write`, `destructive`) and parameter schema.

```bash
curl http://localhost:8080/api/v1/tools | jq .
```

Response: array of tool entries:

```json
[
  {
    "name":         "check_connection",
    "agent":        "database",
    "description":  "Test connectivity to a database server",
    "action_class": "read",
    "input_schema": { "type": "object", "properties": { ... } }
  },
  {
    "name":         "terminate_connection",
    "agent":        "database",
    "description":  "Terminate a specific backend connection by PID",
    "action_class": "destructive",
    "input_schema": { ... }
  }
]
```

Use this to discover valid tool names before writing a fleet job definition. Unknown tool names passed to `/api/v1/db/{tool}` or `/api/v1/k8s/{tool}` are rejected with `400` — the list here is the authoritative source.

---

### `GET /api/v1/tools/{toolName}`

Get a single tool by name.

```bash
curl http://localhost:8080/api/v1/tools/get_table_stats | jq .
```

Returns `404` if the tool is not registered.

---

### `GET /api/v1/roles`

Returns the live HTTP authorization table the gateway is currently enforcing. Use this to discover what role a caller needs for a given endpoint.

```bash
curl http://localhost:8080/api/v1/roles | jq .
```

Response:

```json
{
  "roles": [
    {
      "name": "dba",
      "grants": [
        "POST /api/v1/db/{tool}",
        "POST /v1/approvals/{approvalID}/approve",
        "POST /v1/approvals/{approvalID}/deny"
      ]
    },
    {
      "name": "fleet-operator",
      "grants": ["POST /api/v1/fleet/jobs"]
    },
    {
      "name": "sre",
      "grants": [
        "POST /api/v1/db/{tool}",
        "POST /api/v1/k8s/{tool}"
      ]
    }
  ],
  "admin_role": "admin",
  "aliases": {
    "database-admin": "dba"
  },
  "enforcing": true
}
```

| Field | Description |
|---|---|
| `roles[].name` | Canonical role name |
| `roles[].grants` | Routes unlocked by this role. Routes not listed here are open to any authenticated user (or public). |
| `admin_role` | Role name that bypasses all checks. Default: `"admin"`. |
| `aliases` | Map of IdP group names → canonical role names (from `role_aliases` in `users.yaml`). |
| `enforcing` | `true` when authorization is active; `false` in non-enforcing (development) mode. |

This endpoint is always public — no authentication required. See [AUTHZ.md](AUTHZ.md) for the full authorization reference.

---

### `POST /api/v1/query`

Send a natural-language question to an agent.

| Field | Type | Required | Description |
|---|---|---|---|
| `agent` | string | no | `database` (`db`), `k8s`, `sysadmin` (`host`), `incident`, `research`. When omitted, the gateway auto-routes the request — see **Automatic routing and playbook selection** below. Setting `agent` explicitly always proxies straight to that agent and skips routing/playbook selection entirely. |
| `message` | string | yes | The question or instruction (`query` is accepted as an alias) |
| `context_id` | string | no | Resume an existing agent session. Pass the `context_id` returned by a previous response to continue a multi-turn conversation. Omit (or pass `""`) to start a new session. |

#### Automatic routing and playbook selection

When `agent` is omitted, the gateway tries three tiers, in order, stopping at the first that applies —
1. **Keyword pre-filter** — the message is matched against the `symptoms` list of every active, `entry_point: true` triage playbook. A strong, unambiguous match (see `matchPlaybookByKeywords` in `cmd/gateway/router.go`) selects that playbook directly, with no LLM call at all.
2. **LLM routing** — if no keyword match is strong enough, an LLM call picks the best agent for the message (requires `HELPDESK_MODEL_VENDOR`/`HELPDESK_MODEL_NAME`/`HELPDESK_API_KEY`) and may *also* select a playbook from the same candidate list, if the message clearly matches one.
3. **Direct agent proxy** — if neither tier selects a playbook, the request proxies straight to the LLM-chosen agent, exactly as routing worked before playbook selection existed.

When a playbook is selected (tier 1 or 2), the query runs through that playbook's triage flow (`POST /api/v1/fleet/playbooks/{id}/run` under the hood) with `approval_mode` pinned to `"manual"` — an auto-selected query can never silently authorize a write/destructive tool call. The routing decision (including which playbook, if any and why) is recorded in the `delegation_decision` audit event.

The response includes `context_id` alongside the agent's reply:

```json
{
  "agent":      "postgres_database_agent",
  "task_id":    "task-abc123",
  "state":      "completed",
  "text":       "I found 3 idle connections. Shall I terminate them?",
  "context_id": "ctx_7f3a9b2e"
}
```

Pass `context_id` back on the next request to continue the conversation:

```bash
# Turn 1 — start a new session
curl -s -X POST http://localhost:8080/api/v1/query \
  -H "Content-Type: application/json" \
  -d '{"agent": "database", "message": "Are there idle connections on prod-db?"}'
# → response includes "context_id": "ctx_7f3a9b2e"

# Turn 2 — continue the same session
curl -s -X POST http://localhost:8080/api/v1/query \
  -H "Content-Type: application/json" \
  -d '{"agent": "database", "message": "yes, terminate them", "context_id": "ctx_7f3a9b2e"}'
```

**Session lifetime:** sessions live in agent process memory. An agent restart clears all sessions — the next request with a stale `context_id` starts a fresh session silently.

---

### `POST /api/v1/incidents`

Create an incident diagnostic bundle. The body is passed as-is to the incident agent.

```bash
curl -s -X POST http://localhost:8080/api/v1/incidents \
  -H "Content-Type: application/json" \
  -d '{"host": "prod-db.example.com", "description": "OOM killer triggered"}'
```

---

### `GET /api/v1/incidents`

List all previously created incident bundles.

```bash
curl http://localhost:8080/api/v1/incidents
```

---

### `GET /api/v1/incidents/{runID}`

A different, unrelated resource from the two endpoints above despite the shared path prefix: this
one assembles the unified narrative (triage → gate → escalation hops → remediation) for a single
**Playbook run**, keyed by its `plr_*` run ID — not an incident bundle created via
`POST /api/v1/incidents`.

`escalations[]` holds every intermediate hop reached via `ESCALATE_TO` (further diagnosis,
possibly on a different agent); `remediation` is populated only once the chain reaches an explicit
`TRANSITION_TO` — it can be `null` even when escalation hops exist, if the incident hasn't been
remediated yet. `escalations[]` is not limited to one hop — a chain can cross multiple agent
domains before it reaches remediation. See [JOURNEYS.md §7.2](JOURNEYS.md#72-incident--journey-cross-links)
for the full walkthrough, including how this differs from the *live* `chain[]` array returned by
`POST /api/v1/fleet/playbooks/{id}/run`.

Each chapter (`triage`, every `escalations[]` entry, `remediation`) carries a `usage` object when its own run has one: the model, the agent's build and the tokens (see [`GET /api/v1/fleet/playbook-runs/{runID}/usage`](#get-apiv1fleetplaybook-runsrunidusage)). A chapter whose run has none (an older run, an agent built before v0.37 or one that did not report) has **no** `usage` field, which is not the same as a hop that used nothing. `vault incidents <run>` prints it as a `Ran on:` line on each chapter and a `Total:` line (`--summary` prints `ran on` per hop and a `Used:` line) and `vault postmortem` names the model and build on each timeline line. A total covers only the hops that reported tokens and says how many.

**Multi-hop example** — a DB-shaped symptom (connection refused) that turns out to be a
Kubernetes-managed pod crash, crossing three agents (database → sysadmin → k8s) before
remediation:

```bash
curl -s http://localhost:8080/api/v1/incidents/plr_h1 \
  | jq '{triage, escalations, remediation, journeys}'
```

```json
{
  "triage": {"run_id": "plr_h1", "playbook": "pbs_db_restart_triage",
             "findings": "Connection refused; no infra entry for this target",
             "trace_id": "tr_h1", "has_mismatch": false, "has_target_drift": false,
             "has_unverified_evidence": false},
  "escalations": [
    {"run_id": "plr_h2", "playbook": "pbs_sysadmin_host_triage", "outcome": "escalated",
     "escalated_to": "pbs_k8s_pod_crash_triage",
     "findings": "check_host runtime=kubectl — target is Kubernetes-managed, not Docker/Podman",
     "trace_id": "tr_h2", "has_mismatch": false, "has_target_drift": true,
     "has_unverified_evidence": false},
    {"run_id": "plr_h3", "playbook": "pbs_k8s_pod_crash_triage", "outcome": "transitioned",
     "findings": "exitcode=0, reason=Completed — on-disk log shows PANIC + controlled shutdown (WAL disk full)",
     "trace_id": "tr_h3", "has_mismatch": false, "has_target_drift": false,
     "has_unverified_evidence": false}
  ],
  "remediation": {"run_id": "plr_h4", "playbook": "pbs_k8s_pod_crash_remediate", "outcome": "resolved",
                  "trace_id": "tr_h4", "has_mismatch": false, "has_target_drift": false,
                  "has_unverified_evidence": false},
  "journeys": [
    {"phase": "triage",       "trace_id": "tr_h1"},
    {"phase": "escalation:1", "trace_id": "tr_h2"},
    {"phase": "escalation:2", "trace_id": "tr_h3"},
    {"phase": "remediation",  "trace_id": "tr_h4"}
  ]
}
```

Each escalation hop's `outcome` is either `"escalated"` (handed off again, `escalated_to` names
the next playbook) or `"transitioned"` (handed off to remediation within the same investigation).
`journeys[]` numbers escalation phases in hop order (`escalation:1`, `escalation:2`, ...) so a
chain of any length maps cleanly to its audit trail — see
`TestHandleGetIncident_FourHopTwoEscalations` (`cmd/gateway/incident_narrative_test.go`) for the
full behavior this example is drawn from.

`trace_id`/`has_mismatch`/`has_target_drift`/`has_unverified_evidence` on every chapter (triage,
each escalation hop, remediation) surface that chapter's own verification signals inline —
computed per chapter, scoped to the delegation_verification events recorded during that specific
hop's own execution window, not per-Journey/whole-trace (a force-mode auto-chain can put multiple
hops under one shared trace_id, so a whole-trace lookup can't tell them apart). `has_mismatch`
means the agent narrated or claimed a tool call with no matching `tool_execution` audit event;
`has_target_drift` means a tool call genuinely executed, but against a different
`connection_string` than the run was invoked with; `has_unverified_evidence` (v0.28.0,
content-provenance) means a hypothesis's `EVIDENCE` quote didn't match any real tool output for
that hop — a genuinely different check from `has_mismatch`: the tool call itself can be real and
correctly confirmed and the quote can still be fabricated. All three default to `false` when
absent, which can mean either "verified clean" or "no delegation_verification events fall in this
chapter's own window" (fail-open by design).

`has_unverified_evidence` is scoped to the report's **primary/root-cause hypothesis** only (as of
the same v0.28.0 pass, following a live case where a rejected alternative hypothesis's own
fabricated detail was blocking a correct diagnosis's trust status identically to a real one — see
[FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification)).
`unverified_evidence` (an array, alongside the bool) carries the actual flagged quote(s), each
already prefixed with its owning hypothesis's own text (`"<hypothesis text> — <quote>"`) so a
caller doesn't have to separately look up which claim was flagged. Its sibling
`unverified_evidence_secondary` is the same content-provenance check for *non-primary* (rejected)
hypotheses — still real fabrication worth tracking, but not folded into `has_unverified_evidence`
since it doesn't indict the model's actual, acted-on conclusion. See
[MUTATION_TOOLS.md §5](MUTATION_TOOLS.md#5-delegation-verification-zero-trust-in-agent-outcome),
[§5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope) and
[§5.11](MUTATION_TOOLS.md#511-content-provenance-verification-checkevidenceprovenance) for what
sets each flag.

Returns `404` if the run ID is not found.

---

### `POST /api/v1/db/{tool}`

Invoke a specific database agent tool directly by name. The body is a JSON object of tool parameters. Use `GET /api/v1/tools` to discover valid tool names and their parameter schemas.

**Important:** `{tool}` must be a registered tool name (e.g. `check_connection`, `get_server_info`). Unknown tool names are validated against the tool registry and rejected with `400 Bad Request` before the agent is contacted.

```bash
curl -s -X POST http://localhost:8080/api/v1/db/check_connection \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  -H "X-Purpose: diagnostic" \
  -H "Content-Type: application/json" \
  -d '{"connection_string": "prod-db"}'
```

`connection_string` takes either a PostgreSQL DSN or a server ID from the infrastructure config. When the policy engine is enabled, send `X-Purpose` (e.g. `diagnostic`, `remediation`); policies that require a purpose deny calls without one. `Authorization` is needed only when gateway authentication is enabled.

**Tool reference:** every database tool, with its parameters, action class and capabilities, is listed in [docs/tools/database.md](tools/database.md). The page is generated from the agent's code, so it always matches what the agent accepts.

---

### `POST /api/v1/k8s/{tool}`

Invoke a specific Kubernetes agent tool directly by name. Validation and headers work as for `POST /api/v1/db/{tool}`.

```bash
curl -s -X POST http://localhost:8080/api/v1/k8s/get_pod_logs \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  -H "X-Purpose: diagnostic" \
  -H "Content-Type: application/json" \
  -d '{"namespace": "default", "pod_name": "my-pod-abc123"}'
```

**Tool reference:** every Kubernetes tool, with its parameters, action class and capabilities, is listed in [docs/tools/k8s.md](tools/k8s.md).

---

### `POST /api/v1/research`

Run a web research query via the research agent.

| Field | Type | Required | Description |
|---|---|---|---|
| `query` | string | yes | The research question |

```bash
curl -s -X POST http://localhost:8080/api/v1/research \
  -H "Content-Type: application/json" \
  -d '{"query": "PostgreSQL 16 logical replication known issues"}'
```

---

### `GET /api/v1/infrastructure`

Return the loaded infrastructure inventory summary (from `HELPDESK_INFRA_CONFIG`).

```bash
curl http://localhost:8080/api/v1/infrastructure
```

```json
{
  "configured":   true,
  "db_servers":   3,
  "k8s_clusters": 1,
  "vms":          2,
  "databases":    ["prod-db", "staging-db"],
  "summary":      "3 database servers, 1 K8s cluster, 2 VMs"
}
```

---

### `GET /api/v1/databases`

List configured database servers.

```bash
curl http://localhost:8080/api/v1/databases
```

---

### `GET /api/v1/availability-ledger`

How much of a database's downtime budget its recorded incidents have spent in the SLO window
([OBJECTIVES.md §5.3](OBJECTIVES.md#53-the-availability-ledger)).

| Query | Meaning |
|---|---|
| `database` (required) | A `db_servers` key, a name, a container name or a connection string. Resolved by the same rules the agents use. A bare port two servers share is refused (`409`); an unknown database is `404`. |

```bash
curl "http://localhost:8080/api/v1/availability-ledger?database=prod-orders"
```

Response: `database`, `as_of`, `window_start`, `window_seconds`, `window_source`, `budget_seconds` and
`budget_detail` (absent and explained when no budget could be computed), `charged` (outage incidents that count) with
`charged_seconds`, `unconfirmed` (outages not charged because their real downtime is unknown) with
`unconfirmed_seconds`, `degraded`, `none` and `unclassified` (incidents that cost no budget), `remaining_seconds`
(negative when overspent), `remaining_worst_case_seconds` (also takes off everything unconfirmed), `overspent`,
`used_share`, `truncated`, `unattributed`, `excluded_faulttest`, `notes` and `basis`. Each entry has `incident_id`,
`impact`, `status`, `duration_seconds`, `ongoing`, `detected_at` and, when it is not charged although it is an outage,
`why`. A failure to read the incidents from auditd is `502`, never an empty ledger.

`faulttest vault budget <database>` prints it. The response also carries `drill_currency` (how recently the database's
restore was drilled against its `drill_interval`) for a database that has an objective; see
[OBJECTIVES.md](OBJECTIVES.md#3-values).

---

### Restore drills

A restore drill is a restore of a database's backup on a clone the operator brought. It is verified (read-only on both
servers) and recorded whatever the verdict; only a verified one counts toward the drill reminder and a verified
pgBackRest drill of comparable size can plan a restore. Recording is a human act at the gateway: the model never links a
drill.

#### `POST /api/v1/drills`

Verifies the clone and stores the record. Both `source` and `clone` must be in the infrastructure config.

| Body field | Meaning |
|---|---|
| `source`, `clone` (required) | `db_servers` key, name or connection string of the source; `db_servers` key of the clone. The clone cannot be the source. |
| `method` (required) | `pgbackrest`, `snapshot`, `cloud` or `other`. The operator's claim: aiHelpDesk does not tell how a clone was made. |
| `started_at`, `finished_at`, `duration_seconds` | RFC3339 times or a duration. When both times are given they decide the duration. It is recorded as `reported`: the operator's word. |
| `backup_label`, `recovery_target`, `verify_sql`, `ticket`, `note`, `supersedes` | What was restored, an optional single `SELECT` that must return true on the clone, the ticket reference, free text (up to 1000 characters) and the earlier drill this one replaces. |

Answers `201` with `drill` (the stored record, with its `drill_id`, `status`, each `checks[]` entry, the measured
`restore_bytes` and the `audit_event_id`) and `verification` (the verdict in text), for a refused or unverifiable clone
as well as a verified one: `status` says which and only `verified` and `verified_with_warnings` count. `400` for a
request that is wrong, `404` for a database not in the config (the message says a clone must be registered first),
`409` when the same restore is already recorded (a verified drill of the same source and clone with the same start and
finish: the message names it; to re-record it, send `supersedes` with its ID; a record that gives only a duration has
no times to compare and is never refused for this),
`422` when the verification could not give a verdict, `502` when the database agent or the audit service failed. A
failed attempt leaves a gateway request event (`record_restore_drill`) in the audit trail; a recorded drill leaves its
own hash-covered `restore_drill` event.

```bash
curl -X POST http://localhost:8080/api/v1/drills -H 'Content-Type: application/json' -d '{
  "source": "prod-orders", "clone": "orders-clone", "method": "pgbackrest",
  "started_at": "2026-11-19T02:00:00Z", "finished_at": "2026-11-19T02:01:35Z", "ticket": "DRILL-7"}'
```

`helpdesk-client --drill-record` does this.

#### `GET /api/v1/drills` and `GET /api/v1/drills/{id}`

| Query | Meaning |
|---|---|
| `source` | A database, by any name the infrastructure config knows. |
| `status`, `method` | Filter by status or method. |
| `since` | RFC3339; drills finished at or after it. |
| `current=true` | Leave out drills that a later record supersedes. |
| `limit` | Default 100. |

Newest first. `faulttest vault drills [--target KEY] [drl_…]` and `helpdesk-client --drill-list` print them.

### Exercises

An exercise is what a test run (`faulttest`) on a verified clone left behind: which fault ran on which target, under which
[license](FAULTTEST.md#41-the-clone-license-a-fault-that-changes-things-runs-only-on-a-verified-clone), what came of it,
and how long its timed hops took. It is **not proof of anything about the target**. The proof that a target is a clone is a
restore drill, written only by a restore verification and the license reads nothing but drills: an exercise *consumes*
that proof and points at it, so nothing a test run writes can ever license a later run.

#### `POST /api/v1/exercises`

Records an exercise. Open to any authenticated user; the audit service holds the writer to what is on record.

| Body field | Meaning |
|---|---|
| `kind` (required) | `faulttest`. A closed list: other kinds (a failover drill) will add their own. |
| `fault_id` (required), `fault_impact`, `run_id` | The fault, its `impact` class and the faulttest run. One run of one fault is one exercise (`409` otherwise). |
| `target_key`, `target_endpoint`, `target_system_id` | What it ran on. The endpoint is host:port, never credentials. |
| `license` (required) | `drill`: a verified drill showed the target is a clone, named in `license_drill_id`. `exempt`: the target is aiHelpDesk's own disposable database, with `license_exempt_why` of `lab-tag` or `auto-db`. |
| `outcome` (required) | `completed`, `fault_failed`, `agent_failed` or `inconclusive`. A license refusal is not an outcome: nothing ran, so nothing is recorded. |
| `started_at`, `finished_at` | RFC3339. |
| `hops` | Timed steps, each `{series_id, run_id, duration_seconds, duration_source: "observed"}`: a remediation playbook run. |

What the server checks, each a `400` that names the problem, with no record or audit event left behind:

- **License `drill`:** the drill is on record, verified (or verified with warnings), **not superseded**, names *this* target
  as its clone (endpoints compared as the license compares them: `127.0.0.1`, `[::1]` and `localhost` are one place), has
  its source at a *different* endpoint and carries the target's system identifier.
- **Every hop:** the run is on record, is a run of `series_id`, has finished and took `duration_seconds` by **its own
  start and finish** (a second of rounding allowed). The stored duration is the run's, not the writer's, so a caller cannot
  post a faster restore. A run can be a hop of **one** exercise (`409` otherwise): counted twice, one restore would be two
  samples. This holds when writers race: each run is claimed with a database key, so of several records posted at once for
  one restore, exactly one is stored. A record that fails after claiming gives its runs back; a claim left by a request that
  died is taken over after two minutes.
- **Size:** at most 20 hops and a body of at most 1 MB.

`recorded_by` is the caller the gateway verified, whatever the body says. Answers `201` with the stored record, its
`exercise_id` (`exr_…`) and the `audit_event_id` of its hash-covered `exercise` event. Editing an exercise afterwards
breaks the audit chain.

#### `GET /api/v1/exercises` and `GET /api/v1/exercises/{id}`

| Query | Meaning |
|---|---|
| `fault_id`, `system_id` | The fault or the target's system identifier. |
| `kind`, `outcome`, `license` | Filter by kind, outcome or license. |
| `drill` | The exercises licensed by this drill. |
| `since` | RFC3339; exercises finished at or after it. |
| `limit` | Default 100. |

Newest first.

**How the estimate uses them.** Only when `HELPDESK_ESTIMATE_USE_EXERCISES=1` (off by default) and only a drill-licensed exercise's
*restore hops* that ended resolved, within the window and the size tolerance, while their drill is still current; an `exempt`
exercise is never counted. The result is a third set, `exercises`, beside the real restores and the drills and never pooled with
either; see [FAULTTEST.md §4.2](FAULTTEST.md#42-from-a-drill-to-a-planning-number-using-test-runs-to-say-how-long-a-restore-takes).

---

### Captured faults

A captured fault is a real incident proposed as a fault: what a customer can later replay on a verified clone against a new
playbook version. It **runs nothing and carries no script**. It names the catalog fault whose shape the incident had
(`based_on`, code that was already reviewed) and what the record shows about the target and the timing (`parameters`). An
incident no catalog fault fits is kept as `no_match` with the reason and one that cannot be reproduced (a host, a network, a
provider) as `not_reproducible`: a record that cannot be replayed is still a record and is never counted as a pass.

#### `POST /api/v1/captures`

Proposes a capture. Open to any authenticated user.

| Body field | Meaning |
|---|---|
| `entry_run_id` (required), `incident_id`, `series_id`, `target_key`, `attribution`, `origin` | The incident: its entry run, the playbook series that handled it, the database, the root-cause class and `real` or `faulttest`. |
| `status` (required) | What it is born as: `proposed`, `no_match` or `not_reproducible`. Never `approved` or `rejected`: those are decisions. |
| `based_on`, `match_basis`, `fault_impact` | A `proposed` capture names the catalog fault (`based_on`), how it matched (`series`; `series+class` when the incident's class is also the one the fault is certified to produce; or `chain` when its diagnosis playbook is a later hop of the incident's chain, the weakest) and that fault's own `impact` class (`runtime`, `config`, `data` or `host`), copied from the catalog: it says whether a replay needs a verified clone. A `no_match` or `not_reproducible` capture carries none of the three. |
| `reason` | Required for `no_match` (why no catalog fault fits) and `not_reproducible` (because what: declared by a person, never derived; a host, network or provider failure is the usual case). |
| `criteria` | What a replay of the capture is judged by: `[{kind, source, text}]` with `kind` one of `diagnosis` (the expected diagnosis category), `state` (a check that passes after recovery) or `objective` (an objective the original missed) and `source` one of `fault` (the matched catalog fault's own checks), `incident` (derived from the original's record) or `person`. **Required, at least one, for a `proposed` capture**: without one nothing can be better or worse. None on `no_match` or `not_reproducible`. At most 8, each at most 300 characters and never a connection string. They are fixed with the proposal (and so in its hash-covered event); an approval may add the person's and nothing edits or removes one, so that "better" is not chosen after the result is seen. |
| `parameters`, `evidence`, `fidelity` | Short values from the record (a recovery target), quoted facts the capture rests on (at most 12 of 400 characters) and what a replay will not reproduce. |
| `bundle_path`, `draft_playbook_id` | Pointers copied from the incident record, both optional. `bundle_path` is where the incident's diagnostic bundle is, **on the incident agent's host** (500 characters at most, no connection string); its contents are never copied into a capture, since they can hold query text. Empty means no bundle was taken, so the source's own facts are not on record (`HELPDESK_AUTO_INCIDENT_BUNDLE=true` on the gateway takes one when an incident is diagnosed). `draft_playbook_id` is the Vault playbook draft the incident's trace produced: a candidate version for a replay, not a decision. |
| `hops` | The runs the capture rests on, each `{run_id, series_id, model_name, agent_build, mixed_models, usage_reported}` ([run usage](#get-apiv1fleetplaybook-runsrunidusage)). This is provenance: what handled the **original** incident. It does not gate a replay: it is the replay's *own* runs that must name the model, the same for both versions, so that they can be compared. |

What the server does, whatever the body says: it chooses `capture_id` (`cf_…`) and the time, names `proposed_by` from the
**verified caller** and sets `proposed_unverified` when no identity provider checked the name (the default `none` provider
takes the name from `X-User`) and ignores any review the body carries. A request from nobody it can name is refused (`403`).

What it refuses, each a `400` with no record or event left behind: a `proposed` capture that names no fault; any free-text
field (`parameters`, `evidence`, `reason`, `fidelity`, the review note) that looks like it carries a **connection string or a
credential** (a database URL, `user:pass@host`, `password=…`, two libpq keys such as `host=… user=…`; the check prefers refusing
a doubtful string to storing a DSN); too many or too long entries. A second capture of an incident that already has one that
was not rejected is a `409`: a rejected capture frees the incident to be captured again and the database enforces it, so two
writers racing for one incident cannot both succeed.

A capture id is one path segment: the gateway escapes it, so an id that carries a slash or a dot-dot is simply an id nobody has
(`404`) and cannot be used to reach another audit route with the gateway's own credential. (The same gateway now refuses a dot
segment in any id it forwards to the audit service, `400`; the site-note and fault-stability routes had no such check.)

Answers `201` with the record and the `audit_event_id` of its hash-covered `captured_fault` event. The event is written
before the answer; if it cannot be written, nothing is recorded (the row is rolled back and a row that has an event is never
removed). Editing a capture afterwards breaks the audit chain.

#### `GET /api/v1/captures` and `GET /api/v1/captures/{captureID}`

Filters: `status`, `based_on`, `series_id`, `incident_id`, `limit` (default 100). Newest first; an empty list is `[]`.

#### `POST /api/v1/captures/{captureID}/approve` and `/reject`

Decides a `proposed` capture. **Requires the `dba_lead` role** (or `admin`), on the gateway and on the audit service and
**a verified identity**: with no provider enforcing (`HELPDESK_IDENTITY_PROVIDER=static` or `jwt` is needed), the name on a
decision would be the caller's own word, so it is refused (`403`) and never recorded as unverified. Body `{"note": "...", "criteria": [{"kind": "...", "text": "..."}]}`:
`note` is required for a rejection (a rejection says why, so the next person does not repeat it) and optional for an approval.
`criteria` is for an **approval** only: they are added, in the same step as the decision, to what the capture is judged by (below),
and are recorded as the person's whatever `source` the body carries. A rejection with criteria, a criterion of an unknown kind or
with no text or that looks like a connection string or more than eight in all, is a `400` and changes nothing.

Answers `200` with the decided capture and the id of a new `captured_fault` event that carries it as it then stood. Only a
proposal can be decided: a second decision, of either kind, is a `409`; an unknown capture is a `404`. Two reviewers deciding
at once cannot both win. If the decision was stored but its event could not be written, the answer is `500` and says so: the
decision should not be relied on until an administrator has looked.

---

### Governance endpoints (gateway → auditd proxies)

All `/api/v1/governance/*` endpoints require `auditd` to be running and `HELPDESK_AUDIT_URL` set. When not configured they return `{"enabled": false, ...}`. Query parameters are forwarded verbatim to auditd.

#### `GET /api/v1/governance`

Governance system status: audit chain health, policy config, pending approval count.

```bash
curl http://localhost:8080/api/v1/governance
```

Response fields: `policy` (enabled, file, policies_count, rules_count), `approvals` (pending_count, webhook_configured, email_configured), `audit` (events_total, chain_valid, last_event_at), `timestamp`.

#### `GET /api/v1/governance/policies`

Active policy rules in human-readable form.

```bash
curl http://localhost:8080/api/v1/governance/policies
```

#### `GET /api/v1/governance/explain`

Hypothetical policy check — evaluates the policy engine without recording an event or executing any tool.

| Parameter | Required | Description |
|---|---|---|
| `resource_type` | yes | `database` or `kubernetes` |
| `resource_name` | yes | Resource name, e.g. `prod-db` |
| `action` | yes | `read`, `write` or `destructive` |
| `tags` | no | Comma-separated tags. Auto-resolved from infra config when omitted. |
| `user_id` | no | Evaluate as a specific user |
| `role` | no | Evaluate with a specific role |

```bash
curl "http://localhost:8080/api/v1/governance/explain?resource_type=database&resource_name=prod-db&action=write"
curl "http://localhost:8080/api/v1/governance/explain?resource_type=database&resource_name=prod-db&action=destructive&tags=production,critical"
```

#### `GET /api/v1/governance/events`

Query the audit event trail (up to 100 by default).

| Parameter | Description |
|---|---|
| `session_id` | Filter by session ID |
| `trace_id` | Filter by trace ID |
| `event_type` | Filter by event type |
| `agent` | Filter by agent name |
| `action_class` | `read`, `write` or `destructive` |
| `since` | RFC3339 lower bound, e.g. `2024-01-15T00:00:00Z` |

```bash
curl "http://localhost:8080/api/v1/governance/events?agent=postgres_database_agent"
curl "http://localhost:8080/api/v1/governance/events?action_class=destructive&since=2024-01-15T00:00:00Z"
```

#### `GET /api/v1/governance/events/{eventID}`

Single audit event by ID. Includes `policy_decision.trace` and `policy_decision.explanation` when present.

```bash
curl http://localhost:8080/api/v1/governance/events/tool_a1b2c3d4
```

#### `GET /api/v1/governance/approvals/pending`

Pending approvals queue.

```bash
curl http://localhost:8080/api/v1/governance/approvals/pending
```

#### `GET /api/v1/governance/approvals`

All approvals, filterable.

| Parameter | Description |
|---|---|
| `status` | `pending`, `approved` or `denied` |
| `agent` | Filter by agent name |
| `trace_id` | Filter by trace ID |
| `requested_by` | Filter by requester |
| `limit` | Max results (default 100) |

```bash
curl "http://localhost:8080/api/v1/governance/approvals?status=approved&limit=50"
```

#### `GET /api/v1/governance/verify`

Verify audit chain integrity.

```bash
curl http://localhost:8080/api/v1/governance/verify
```

```json
{ "valid": true, "total_events": 142, "checked_at": "2024-01-15T12:00:00Z" }
```

---

## auditd API (port 1199)

`auditd` is the AI Governance daemon. Its HTTP API is split into three groups:

- **Audit events** — agents write events here; read access is mostly through the gateway proxy
- **Approvals** — the only write path not exposed by the gateway; operators use this directly
- **Governance info** — the same endpoints the gateway proxies

Use the `approvals` CLI (`./approvals`, `kubectl exec`, `docker compose exec`) instead of calling this API directly unless you are building a custom integration.

**Base URL:** `http://localhost:1199`

### Audit event endpoints

These are internal endpoints used by agents to record their activity. They are documented here for custom agent integrations.

#### `POST /v1/events`

Record an audit event.

#### `POST /v1/events/{eventID}/outcome`

Record the outcome of a tool call (success/failure, result summary) after the fact.

#### `GET /v1/events`

Query events directly (same parameters as the gateway proxy — see above).

#### `GET /v1/events/{eventID}`

Single event by ID.

#### `GET /v1/verify`

Audit chain integrity check (same as gateway `/api/v1/governance/verify`). Besides `valid` it returns `state`
(`valid`, `valid_with_explained_forks`, `fork` or `broken`), the counts of forks and acknowledged forks and every
problem found: verification does not stop at the first. A **fork** (two writers appended from the same tip, every
hash valid) is told apart from a **broken link** (what an altered or removed event looks like). See
[AUDIT.md §10](AUDIT.md#10-chain-verification).

#### `POST /v1/postmortem/closures` and `GET /v1/postmortem/closures`

A named person's decision about what came of an incident's breach when the answer is not a lesson in a site note: `{"run_id": "plr_...", "kind": "policy|accepted", "reason": "...", "owner": "...", "ref": "..."}` (a policy change needs a `ref`). Recorded as a `postmortem_closure` audit event in the verified caller's name; the run has to be an incident's entry run (otherwise `404`). The gateway proxies both as `/api/v1/postmortem/closures`. `GET` returns every closure, oldest first (`?run_id=` for one incident), always a list. See [POSTMORTEM.md](POSTMORTEM.md#6-closing-without-a-lesson).

#### `POST /v1/verify/acknowledge`

`{"reason": "..."}`. Writes one `chain_checkpoint` event that accepts every fork not yet accepted, in the caller's
name. **Admin role**, a named person and a reason are required. It changes nothing already recorded and cannot
excuse a broken link or an altered event. Answers `{"acknowledged": [...], "status": {...}}`; with nothing to
acknowledge it writes nothing and answers an empty list. See [AUDIT.md §10.5](AUDIT.md#105-acknowledging-a-fork).

---

### Fleet endpoints (gateway → auditd proxies)

All `/api/v1/fleet/*` endpoints require `auditd` to be running and `HELPDESK_AUDIT_URL` set. They return `503` otherwise.

#### `POST /api/v1/fleet/plan`

Generate a fleet job definition from a natural language description. Requires `ANTHROPIC_API_KEY` to be set in the gateway's environment. Returns `503` if not configured.

The planner validates every generated tool name against the tool registry and rejects jobs that target restricted servers (those with a non-empty `sensitivity` in `infrastructure.json`). **The planner never submits a job** — it returns a plan for human review.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `description` | string | yes | Plain English description of what the job should do |
| `target_hints` | []string | no | Hints to guide target selection (e.g. `["production", "non-pii"]`) |

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/plan \
  -H "Content-Type: application/json" \
  -d '{"description": "check connection health on all staging databases"}'
```

Response fields: `job_def`, `job_def_raw`, `planner_notes`, `requires_approval`, `written_steps`, `excluded_servers`, `warning_messages`. See [FLEET.md](FLEET.md#natural-language-job-planner) for full details.

Status codes: `400` (missing description), `422` (unknown tool or restricted server in generated plan), `503` (infra config or tool registry not loaded or `ANTHROPIC_API_KEY` not set).

---

#### `POST /api/v1/fleet/jobs`

Register a new fleet job in the audit record (called automatically by `fleet-runner`).

#### `GET /api/v1/fleet/jobs`

List recent fleet jobs.

```bash
curl http://localhost:8080/api/v1/fleet/jobs | jq .
```

#### `GET /api/v1/fleet/jobs/{jobID}`

Get a specific fleet job, including its full `job_def`, status and summary.

```bash
curl http://localhost:8080/api/v1/fleet/jobs/flj_abc123 | jq .
curl http://localhost:8080/api/v1/fleet/jobs/flj_abc123 | jq '.job_def | fromjson'
```

#### `GET /api/v1/fleet/jobs/{jobID}/servers`

Get per-server execution status for a fleet job.

```bash
curl http://localhost:8080/api/v1/fleet/jobs/flj_abc123/servers | jq .
```

Server `status` values: `pending`, `running`, `success`, `partial`, `failed`.

#### `GET /api/v1/fleet/jobs/{jobID}/servers/{serverName}/steps`

Get per-step execution status for one server within a fleet job.

```bash
curl http://localhost:8080/api/v1/fleet/jobs/flj_abc123/servers/prod-db-1/steps | jq .
```

Returns an array ordered by `step_index`. Each entry includes `tool`, `status`, `output`, `started_at`, `finished_at`. Step `status` values: `pending`, `success`, `failed`.

#### `GET /api/v1/fleet/jobs/{jobID}/approval/{approvalID}`

Get the approval status for a fleet job that is waiting for human sign-off. `approvalID` is returned by `fleet-runner` in its logs when it submits the approval request.

```bash
curl http://localhost:8080/api/v1/fleet/jobs/flj_abc123/approval/apr_xyz789 | jq .
```

To approve or deny, use the auditd approval endpoints directly (see below) — the gateway does not proxy write operations on approvals.

---

#### Playbook endpoints

Playbooks encode strategic intent and expert triage knowledge that the fleet planner executes dynamically against live infrastructure state — not static scripts. aiHelpDesk ships 7 system playbooks out of the box (4 operational + 3 Database Down triage), with adaptive escalation across the triage graph. Operators create, version and import their own. See **[PLAYBOOKS.md](PLAYBOOKS.md)** for the full reference.

#### `GET /api/v1/fleet/playbooks`

List playbooks. Returns the active version of every playbook by default. Each entry includes an inline `stats` object (series-wide run history) when at least one run exists.

Query params: `active_only` (default `true`), `include_system` (default `true`), `series_id` (filter to one series).

```bash
curl http://localhost:8080/api/v1/fleet/playbooks | jq .playbooks

# All versions of a series
curl "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_vacuum_triage&active_only=false"
```

#### `GET /api/v1/fleet/playbooks/{playbookID}`

Get a single playbook by ID. Returns `404` if not found.

#### `POST /api/v1/fleet/playbooks`

Create a new playbook. `name` and `description` are required. Supply `series_id` to add a version to an existing series (new version starts inactive); omit it to start a new series (starts active).

Response: `201 Created` with the full playbook object. See [PLAYBOOKS.md — field reference](PLAYBOOKS.md#playbook-schema-reference) for all fields.

#### `PUT /api/v1/fleet/playbooks/{playbookID}`

Replace a playbook's fields. All fields overwritten; omitting a field clears it. Returns `404` if not found, `400` for system playbooks.

#### `POST /api/v1/fleet/playbooks/{playbookID}/activate`

Atomically promotes a version to active within its series, deactivating all others. Idempotent. Returns `404` if not found, `400` for system playbooks.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_v2id/activate | jq .is_active
```

#### `DELETE /api/v1/fleet/playbooks/{playbookID}`

Delete a playbook. Returns `204 No Content`, `404` if not found, `400` for system playbooks.

#### `POST /api/v1/fleet/playbooks/{playbookID}/run`

Runs a playbook. Behaviour depends on the playbook's `execution_mode`.

**`execution_mode: fleet` (default)** — calls the fleet planner and returns a `FleetPlanResponse` (same shape as `POST /api/v1/fleet/plan`). The playbook's `description`, `guidance` and `target_hints` are injected into the planner prompt. Requires LLM configuration.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/run \
  | jq -r '.job_def_raw' > /tmp/plan.json
./fleet-runner --job-file /tmp/plan.json --dry-run
```

**`execution_mode: agent`** — routes to the database agent as an agentic triage session. The agent gathers evidence, forms and tests hypotheses and returns a diagnosis with recommended (not executed) remediation steps. Returns the same response shape as `POST /api/v1/query`. Used by the Database Down playbooks. The gateway parses a structured signal from the agent's response to automatically set `outcome`, `findings_summary` and `escalated_to` on the run record.

Optional request body:

| Field | Description |
|---|---|
| `connection_string` | PostgreSQL DSN for the target database |
| `namespace` | Kubernetes namespace for the target — analogous to `connection_string`, for playbooks whose `agent_name` is `k8s_agent`. Forcibly injected into every proposed tool call's args in `agent_approve` mode rather than left to the agent to infer (see [agent_approve execution mode](PLAYBOOKS.md#agent_approve-execution-mode)). |
| `context` | Free-form operator context: server name, symptoms, log lines, recent changes. Used to evaluate `requires_evidence` patterns. |
| `context_id` | A2A session ID to resume a multi-turn session |
| `prior_run_id` | `plr_*` run ID of a prior investigation; its `findings_summary` is injected into the prompt for continuity |
| `recovery_target` | `{"type": "time"\|"lsn", "value": "..."}`. Only for `pbs_pgbackrest_pitr_triage`: the point a human wants to recover to (RFC3339 with a zone or an `X/Y` LSN). It is validated here (`400` if malformed), stored on the run and **planned, not approved**. See [PITR.md](PITR.md#4-operating-it) |

Response fields (in addition to the standard `text`, `agent`, `task_id`, `context_id`):

| Field | When present | Description |
|---|---|---|
| `warnings` | `requires_evidence` patterns absent from `context` | Advisory list of missing evidence patterns. Execution is not blocked. |
| `escalation_hint` | Agent signalled escalation | Series ID (`pbs_*`) of the recommended follow-on playbook |

```bash
# First investigation — entry-point playbook
RESP=$(curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{"connection_string":"postgres://prod-db.example.com/app","context":"pod CrashLoopBackOff; logs show FATAL: invalid value for parameter max_connections"}')
echo "$RESP" | jq .text

# Follow-on investigation using escalation hint and prior run ID
RUN_ID=$(curl -s http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/runs | jq -r '.runs[0].run_id')
NEXT_SERIES=$(echo "$RESP" | jq -r '.escalation_hint // empty')
if [ -n "$NEXT_SERIES" ]; then
  NEXT_PB=$(curl -s "http://localhost:8080/api/v1/fleet/playbooks?series_id=$NEXT_SERIES" \
    | jq -r '.playbooks[0].playbook_id')
  curl -s -X POST "http://localhost:8080/api/v1/fleet/playbooks/$NEXT_PB/run" \
    -H "Content-Type: application/json" \
    -d "{\"connection_string\":\"postgres://prod-db.example.com/app\",\"prior_run_id\":\"$RUN_ID\"}" \
    | jq .text
fi
```

See [PLAYBOOKS.md — Adaptive triage](PLAYBOOKS.md#adaptive-triage) for the full escalation graph, requires-evidence system and continuity threading details.

#### `GET /api/v1/fleet/playbooks/{playbookID}/runs`

List recorded runs for a playbook, most recent first. Default limit 20, maximum 100.

```bash
curl http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/runs | jq '{count: .count, last_outcome: .runs[0].outcome}'
```

Response: `{ "runs": [...], "count": N }`. Each run object includes `run_id`, `playbook_id`, `series_id`, `execution_mode`, `outcome`, `escalated_to`, `findings_summary`, `operator`, `started_at`, `completed_at`.

#### `GET /api/v1/fleet/playbook-runs/{runID}`

Fetch a single run by its `run_id`. Useful for retrieving the `findings_summary` and `escalated_to` fields that are populated automatically after an agent-mode run completes.

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c \
  | jq '{outcome, findings_summary, escalated_to}'
```

Returns `404` if the run ID is not found.

#### `GET /api/v1/fleet/playbook-runs/{runID}/usage`

What a run used and what ran it: the **model** the agent that ran the hop is configured with, the **build** of that agent and the **tokens** of its LLM calls. A comparison of two playbook versions that cannot name the model both ran under is not a comparison, so each hop records them.

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/usage \
  | jq '{model_vendor, model_name, agent_build, llm_calls, input_tokens, output_tokens, usage_reported, mixed_models}'
```

| Field | Meaning |
|---|---|
| `model_vendor`, `model_name` | What the agent was configured with (`HELPDESK_MODEL_VENDOR`, `HELPDESK_MODEL_NAME`): the agent that ran the hop, not the gateway's own configuration and the two can differ. |
| `agent_build` | The agent binary's build: the version and the git SHA (`dev` for a build from source with no version set). |
| `llm_calls` | How many complete model responses the hop used. Streamed chunks are not counted. |
| `input_tokens`, `output_tokens` | What those calls were billed for, summed from the responses that reported it. |
| `usage_reported` | `true` once any response carried token counts. When it is `false` the counts are **unknown, not zero**: a provider that reports no usage must not read as a free run. |
| `mixed_models` | `true` when more than one model, vendor or build reported for this run. The first one's name is kept. A fair comparison refuses a mixed run. |

Reports **add up** (a run can involve several calls to an agent) and are made by the gateway's service account when an agent answers, never by a person. Returns `404` when nothing was reported: an older run or one whose agent did not say, has no usage on record and that is not a run that used nothing. The usage of the hops of a chain is read hop by hop, from each hop's own run.

The gateway records it **before it answers** the call that ran the hop, within a short bound (about five seconds), so a reader that comes straight after finds it. A slow audit service costs the bound and never the run: the answer is returned and the usage is lost, with a warning in the gateway log. A hop whose agent call **failed** records nothing: what it cost cannot be known and nothing is claimed.

#### `GET /api/v1/fleet/playbooks/{playbookID}/stats`

Aggregated outcome statistics for the **series** the playbook belongs to (all versions combined). Returns `404` if the playbook is not found.

```bash
curl http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/stats | jq '{total_runs, resolution_rate, escalation_rate}'
```

Response: `{ "series_id", "total_runs", "resolved", "escalated", "abandoned", "resolution_rate", "escalation_rate", "last_run_at" }`.

#### `PATCH /api/v1/fleet/playbook-runs/{runID}`

Record or correct the final outcome of a run. For agent-mode runs the outcome is set automatically from the agent's structured response; this endpoint lets operators override it after reviewing.

| Field | Required | Description |
|---|---|---|
| `outcome` | yes | `resolved` \| `diagnosed` \| `no_action` \| `escalated` \| `abandoned` \| `unknown` (see [PLAYBOOKS.md § Run outcomes](PLAYBOOKS.md#run-outcomes)) |
| `escalated_to` | no | Series ID (`pbs_*`) of the next playbook when `outcome=escalated` |
| `findings_summary` | no | Summary of what was found and what action was taken |

Returns `204 No Content`. See [PLAYBOOKS.md — Run tracking](PLAYBOOKS.md#run-tracking) for the full lifecycle and field reference.

```bash
curl -s -X PATCH http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c \
  -H "Content-Type: application/json" \
  -d '{"outcome":"resolved","findings_summary":"Autovacuum disabled on accounts table; re-enabled and ran VACUUM ANALYZE."}'
```

#### `POST /api/v1/fleet/playbooks/import`

Convert an existing runbook into a playbook draft without persisting it. The caller reviews the draft and saves it via `POST /api/v1/fleet/playbooks`.

| Field | Required | Description |
|---|---|---|
| `text` | yes | Raw runbook content |
| `format` | no | `yaml` \| `text` \| `markdown` \| `rundeck` \| `ansible` (default: `text`) |
| `hints.name` | no | Pre-filled name (used when LLM cannot extract one) |
| `hints.problem_class` | no | Pre-filled problem class |
| `hints.series_id` | no | Target series for the imported draft |

`format=yaml` uses a direct parse (no LLM, `confidence=1.0`). Other formats require LLM configuration. See [PLAYBOOKS.md — importing playbooks](PLAYBOOKS.md#importing-playbooks) for format details and the YAML schema.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/import \
  -H "Content-Type: application/json" \
  -d '{"text": "<runbook yaml>", "format": "yaml"}' | jq '{draft: .draft.name, confidence: .confidence}'
```

---

### Operator file uploads

Operators upload files (typically PostgreSQL log files retrieved from a remote host) so that agents can analyse them when the database is unreachable. The `read_uploaded_file` database tool reads uploaded content by `upload_id`.

Uploads are stored in auditd's SQLite database, expire after **24 hours** and are capped at **50 MB** per file.

#### `POST /api/v1/fleet/uploads`

Upload a file as `multipart/form-data` with a single `file` field. Returns `201 Created` with upload metadata.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/uploads \
  -F "file=@/var/log/postgresql/postgresql-2024.log" | jq '{upload_id, filename, size, expires_at}'
```

Response:

```json
{
  "upload_id":   "ul_3f7a2b1c",
  "filename":    "postgresql-2024.log",
  "size":        94208,
  "uploaded_at": "2024-01-15T10:00:00Z",
  "expires_at":  "2024-01-16T10:00:00Z"
}
```

#### `GET /api/v1/fleet/uploads/{uploadID}`

Get upload metadata (no content). Returns `404` if not found or expired.

```bash
curl http://localhost:8080/api/v1/fleet/uploads/ul_3f7a2b1c | jq .
```

#### `GET /api/v1/fleet/uploads/{uploadID}/content`

Return the raw file content (`text/plain`). Returns `404` if not found or expired.

```bash
curl http://localhost:8080/api/v1/fleet/uploads/ul_3f7a2b1c
```

**Typical workflow for DB-down log analysis:**

```bash
# 1. Retrieve the log from the remote host however you can (scp, jump host, etc.)
scp ops@db-host:/var/log/postgresql/postgresql.log /tmp/pg.log

# 2. Upload it to aiHelpDesk
UPLOAD_ID=$(curl -s -X POST http://localhost:8080/api/v1/fleet/uploads \
  -F "file=@/tmp/pg.log" | jq -r .upload_id)

# 3. Ask the database agent to analyse it
curl -s -X POST http://localhost:8080/api/v1/query \
  -H "Content-Type: application/json" \
  -d "{\"agent\":\"database\",\"message\":\"Analyse the uploaded log (upload_id: $UPLOAD_ID). Look for FATAL errors and the likely root cause.\"}"
```

---

#### `GET /api/v1/tool-results`

Query the persistent tool result log — a record of every tool execution written by fleet-runner jobs and direct tool calls (when `HELPDESK_AUDIT_URL` is configured). Useful for post-incident triage and auditing what was collected during a job.

The database agent's `get_saved_snapshots` tool uses this endpoint internally to retrieve prior outputs during triage (e.g. recovering a `config_file` path when the DB is down or diffing two baselines).

| Parameter | Description |
|---|---|
| `server` | Filter by server name |
| `tool` | Filter by tool name |
| `job_id` | Filter by fleet job ID (`flj_*`) |
| `since` | Duration string: `7d`, `24h`, `30m` (results newer than this window) |
| `limit` | Max results (default 100, max 1000) |

```bash
# Last 7 days of vacuum status results on prod-db-1
curl "http://localhost:8080/api/v1/tool-results?server=prod-db-1&tool=get_vacuum_status&since=7d"

# All results from a specific fleet job
curl "http://localhost:8080/api/v1/tool-results?job_id=flj_abc123"
```

Response:

```json
{
  "count": 3,
  "results": [
    {
      "result_id":    "res_a1b2c3d4",
      "server_name":  "prod-db-1",
      "tool_name":    "get_vacuum_status",
      "tool_args":    "{\"connection_string\":\"...\"}",
      "output":       "...",
      "job_id":       "flj_abc123",
      "trace_id":     "tr_flj_abc123",
      "recorded_by":  "fleet-runner",
      "recorded_at":  "2026-03-30T02:01:00Z",
      "success":      true
    }
  ]
}
```

Results are ordered most-recent first.

---

### Decision Hub

The Decision Hub aggregates every pending human decision across all subsystems — playbook gates, fleet approvals and per-step agent approvals — into a single list with a single resolve endpoint. See [DECISIONS.md](DECISIONS.md) for full details including notification configuration, Slack integration, HMAC signing and the git merge adapter.

#### `GET /api/v1/decisions`

List all pending decisions across all types.

| Parameter | Default | Description |
|---|---|---|
| `status` | `pending` | Filter by status: `pending`, `approved`, `denied`, `expired`, `abandoned` |
| `type` | _(all)_ | Filter by type: `gate`, `fleet_approval`, `step_approval` |
| `limit` | `50` | Maximum results |

Requires `HELPDESK_AUDIT_URL` to be configured (used to fan out to auditd for approvals and playbook runs).

```bash
curl http://localhost:8080/api/v1/decisions | jq .
```

```json
{
  "decisions": [
    {
      "id":           "gate:plr_a3f7c1b2",
      "type":         "gate",
      "status":       "pending",
      "summary":      "Triage complete — ESCALATE_TO pbs_vacuum_remediate",
      "requested_by": "alice",
      "requested_at": "2026-06-01T14:23:01Z",
      "resolve_url":  "POST https://helpdesk.internal/api/v1/decisions/gate:plr_a3f7c1b2/resolve",
      "extra": {
        "gate_type": "transition",
        "transition_target": "pbs_vacuum_remediate",
        "findings": "Table public.orders has 94% dead tuple ratio...",
        "remediation_preview": { "series_id": "pbs_vacuum_remediate", "name": "Vacuum Remediation", "description": "Run VACUUM ANALYZE and verify dead tuple ratio drops below 20%.", "approval_mode": "review" }
      }
    }
  ],
  "total": 1
}
```

#### `POST /api/v1/decisions/{id}/resolve`

Resolve any decision type. The `{id}` prefix determines routing:

| Prefix | Routes to |
|---|---|
| `gate:{runID}` | Playbook `proceed-escalation` endpoint (a point-in-time gate also takes `recovery_target`, `plan_digest`, `acknowledge_data_loss`, `allow_stop_serving`: [PLAYBOOKS.md](PLAYBOOKS.md#approving-a-point-in-time-restore)) |
| `fleet:{approvalID}` | `PATCH {auditURL}/v1/approvals/{approvalID}` |
| `step:{approvalID}` | `PATCH {auditURL}/v1/approvals/{approvalID}` |

```json
{
  "resolution":       "approved",
  "resolved_by":      "alice",
  "reason":           "Findings look correct, proceed",
  "approval_mode":    "review",
  "approval_session": ""
}
```

`approval_mode` and `approval_session` are gate-specific; ignored for fleet/step.

```bash
# Approve a gate
curl -X POST http://localhost:8080/api/v1/decisions/gate:plr_a3f7c1b2/resolve \
  -H "Content-Type: application/json" \
  -d '{"resolution":"approved","resolved_by":"alice","approval_mode":"review"}'

# Deny a fleet approval
curl -X POST http://localhost:8080/api/v1/decisions/fleet:apr_c8d2e1f4/resolve \
  -H "Content-Type: application/json" \
  -d '{"resolution":"denied","resolved_by":"oncall","reason":"Wrong maintenance window"}'
```

Fires a `decision_resolved` notification when `HELPDESK_DECISION_WEBHOOK` is configured.

**Notification env vars** (fire on every create and resolve):

| Variable | Description |
|---|---|
| `HELPDESK_DECISION_WEBHOOK` | Webhook URL for all decision events (generic JSON or Slack incoming webhook) |
| `HELPDESK_DECISION_WEBHOOK_SECRET` | HMAC-SHA256 signing key; adds `X-Helpdesk-Signature: sha256=<hex>` header |
| `HELPDESK_BASE_URL` | Gateway public URL; used to build `resolve_url` links in notifications |
| `HELPDESK_SMTP_HOST` / `PORT` / `USER` / `PASSWORD` | SMTP server for email notifications |
| `HELPDESK_EMAIL_FROM` | Sender address |
| `HELPDESK_EMAIL_TO` | Comma-separated recipient list |

---

### Git webhook adapter

An optional endpoint that lets operators merge a branch to approve a decision without calling the API directly. See [DECISIONS.md — Git webhook adapter](DECISIONS.md#git-webhook-adapter-opt-in) for the full branch naming convention and provider payload formats.

#### `POST /api/v1/webhooks/git`

Accepts merge events from GitHub, GitLab, Gitea or any generic JSON webhook. Routes to `resolve` based on the target branch name:

| Branch | Resolves |
|---|---|
| `approved/gate/{runID}` | `gate:{runID}` → approved |
| `approved/fleet/{approvalID}` | `fleet:{approvalID}` → approved |

Non-matching branches return `200 OK` with no action. HMAC validation returns `401` when the secret is set and the signature does not match.

This endpoint is registered without the standard Bearer-token auth middleware — it uses HMAC validation from the git provider instead.

**Env vars:**

| Variable | Description |
|---|---|
| `HELPDESK_GIT_WEBHOOK_SECRET` | HMAC-SHA256 key for verifying `X-Hub-Signature-256` (GitHub/Gitea) or `X-Gitlab-Token` (GitLab). Leave empty to skip (not recommended in production). |
| `HELPDESK_GIT_RESOLVE_BRANCH` | Branch prefix that triggers resolution (default: `approved/`). |

```bash
# Simulate a GitHub merge event
curl -X POST http://localhost:8080/api/v1/webhooks/git \
  -H "X-Hub-Signature-256: sha256=<hmac>" \
  -H "Content-Type: application/json" \
  -d '{"action":"closed","pull_request":{"merged":true,"base":{"ref":"approved/gate/plr_a3f7c1b2"}}}'
```

---

### Rollback endpoints (auditd direct)

Rollback endpoints are available directly on auditd (`http://localhost:1199`). The gateway does not proxy them. See [ROLLBACK.md](ROLLBACK.md) for full semantics.

#### `POST /v1/rollbacks`

Initiate a rollback for a prior mutation event. Returns `422` if the event is not reversible (includes `not_reversible_reason`). Returns `409` if an active rollback already exists for that event. Pass `"dry_run": true` to receive the plan without executing.

```bash
# Dry-run: inspect the inverse operation before committing
curl -s -X POST http://localhost:1199/v1/rollbacks \
  -H "Content-Type: application/json" \
  -d '{"original_event_id": "tool_abc12345", "dry_run": true}' | jq .

# Initiate (requires operator or admin role)
curl -s -X POST http://localhost:1199/v1/rollbacks \
  -H "Content-Type: application/json" \
  -d '{"original_event_id": "tool_abc12345", "justification": "scaled too far"}' | jq .
```

#### `GET /v1/rollbacks`

List all rollback records.

#### `GET /v1/rollbacks/{rollbackID}`

Get a rollback record including its derived `RollbackPlan` and current status.

#### `POST /v1/rollbacks/{rollbackID}/cancel`

Cancel a rollback that is in `pending_approval` status.

#### `POST /v1/events/{eventID}/rollback-plan`

Derive and return the rollback plan for an event without creating a rollback record. Returns the `RollbackPlan` with `reversibility`, `inverse_op` and (if not reversible) `not_reversible_reason`. Read-only; no approval required.

```bash
curl -s -X POST http://localhost:1199/v1/events/tool_abc12345/rollback-plan | jq .
```

#### `POST /v1/fleet/jobs/{jobID}/rollback`

Initiate a fleet-level rollback — constructs a reverse job definition and submits it through the normal fleet approval pipeline. Accepts `scope` (`"all"`, `"canary_only"`, `"failed_only"` or a JSON array of server names) and `dry_run`.

#### `GET /v1/fleet/jobs/{jobID}/rollback`

Get the status of an in-progress or completed fleet rollback.

---

### Approval endpoints

The approval write operations are only available here — the gateway does not proxy them.

#### `POST /v1/approvals`

Create an approval request. Agents call this automatically when a policy requires human sign-off; you would only call it directly to simulate or test the approval workflow.

**Body:**

| Field | Type | Required | Description |
|---|---|---|---|
| `action_class` | string | yes | `read`, `write` or `destructive` |
| `requested_by` | string | yes | Identity of the requester |
| `event_id` | string | no | Associated audit event ID |
| `trace_id` | string | no | Trace ID for correlation |
| `tool_name` | string | no | Tool that triggered the request |
| `agent_name` | string | no | Agent that triggered the request |
| `resource_type` | string | no | `database` or `kubernetes` |
| `resource_name` | string | no | Resource name |
| `policy_name` | string | no | Policy that triggered the request |
| `approver_role` | string | no | Role required to approve |
| `expires_in_minutes` | int | no | Expiry window (default 60) |
| `callback_url` | string | no | URL auditd will POST to when resolved |
| `request_context` | object | no | Arbitrary key/value context |

Response (`201 Created`):
```json
{
  "approval_id": "apr_abc123",
  "status":      "pending",
  "expires_at":  "2024-01-15T13:00:00Z"
}
```

---

#### `GET /v1/approvals/pending`

List pending approvals (shorthand for `GET /v1/approvals?status=pending`).

```bash
curl http://localhost:1199/v1/approvals/pending
```

---

#### `GET /v1/approvals`

List approvals with optional filters (same parameters as the gateway proxy — `status`, `agent`, `trace_id`, `requested_by`, `limit`).

```bash
curl "http://localhost:1199/v1/approvals?status=pending"
```

---

#### `GET /v1/approvals/{approvalID}`

Retrieve a single approval request.

```bash
curl http://localhost:1199/v1/approvals/apr_abc123
```

---

#### `GET /v1/approvals/{approvalID}/wait`

Long-poll until the approval is resolved. Returns immediately if already resolved; otherwise blocks until resolved or the timeout elapses, then returns the current state.

| Parameter | Description |
|---|---|
| `timeout` | Go duration string, e.g. `30s`, `2m` (max `120s`, default `30s`) |

```bash
curl "http://localhost:1199/v1/approvals/apr_abc123/wait?timeout=60s"
```

Agents use this to block execution until a human has approved or denied their request.

---

#### `POST /v1/approvals/{approvalID}/approve`

Approve a pending request.

**Body:**

| Field | Type | Required | Description |
|---|---|---|---|
| `approved_by` | string | yes | Identity of the approver |
| `reason` | string | no | Free-text justification |
| `valid_for_minutes` | int | no | How long the approval is valid (for re-use within a session) |

```bash
curl -X POST http://localhost:1199/v1/approvals/apr_abc123/approve \
  -H "Content-Type: application/json" \
  -d '{"approved_by": "ops-team", "reason": "Verified safe to proceed"}'
```

Response: the updated approval object.

---

#### `POST /v1/approvals/{approvalID}/deny`

Deny a pending request.

**Body:**

| Field | Type | Required | Description |
|---|---|---|---|
| `denied_by` | string | yes | Identity of the denier |
| `reason` | string | no | Free-text justification |

```bash
curl -X POST http://localhost:1199/v1/approvals/apr_abc123/deny \
  -H "Content-Type: application/json" \
  -d '{"denied_by": "ops-team", "reason": "Use the read-only report instead"}'
```

Response: the updated approval object.

---

#### `POST /v1/approvals/{approvalID}/cancel`

Cancel a pending request (typically called by the requesting agent on timeout or abort).

**Body:**

| Field | Type | Required | Description |
|---|---|---|---|
| `cancelled_by` | string | no | Identity of the canceller (defaults to `"system"`) |
| `reason` | string | no | Free-text reason |

```bash
curl -X POST http://localhost:1199/v1/approvals/apr_abc123/cancel \
  -H "Content-Type: application/json" \
  -d '{"cancelled_by": "agent", "reason": "Request timed out"}'
```

---

### Governance info endpoints (direct)

These are the same endpoints that the gateway proxies under `/api/v1/governance/*`. Call them directly when you need to bypass the gateway or when the gateway is not running.

| Endpoint | Description |
|---|---|
| `GET /v1/governance/info` | Governance status (→ gateway `/api/v1/governance`) |
| `GET /v1/governance/policies` | Policy summary (→ gateway `/api/v1/governance/policies`) |
| `GET /v1/governance/explain` | Hypothetical policy check (→ gateway `/api/v1/governance/explain`) |

### Health

```bash
curl http://localhost:1199/health
# → {"status":"ok"}
```

---

## Agent A2A API (ports 1100–1106)

Each agent implements the [A2A (Agent-to-Agent) protocol](https://google.github.io/A2A/). You can call agents directly without going through the gateway — useful when building custom orchestrators, upstream agents or integrations that want fine-grained control over task lifecycle.

| Agent | Port | Internal name |
|---|---|---|
| database-agent | `1100` | `postgres_database_agent` |
| k8s-agent | `1102` | `k8s_agent` |
| incident-agent | `1104` | `incident_agent` |
| research-agent | `1106` | `research_agent` |

### Discovery: Agent Card

Every A2A agent exposes its capabilities at a well-known URL. The card lists the agent's name, description, version and skills (available tools).

```bash
curl http://localhost:1100/.well-known/agent.json | jq .
```

Example (abbreviated):
```json
{
  "name":        "postgres_database_agent",
  "description": "PostgreSQL diagnostics agent",
  "version":     "1.0.0",
  "url":         "http://localhost:1100",
  "skills": [
    { "id": "check_replication_lag", "name": "Check Replication Lag", ... },
    { "id": "run_query",             "name": "Run Query",             ... }
  ]
}
```

Fetch cards for all agents:
```bash
for port in 1100 1102 1104 1106; do
  echo "=== :$port ==="; curl -s http://localhost:$port/.well-known/agent.json | jq '.name,.skills[].id'
done
```

### Sending a task

A2A uses JSON-RPC 2.0 over HTTP POST to `/`. The primary method is `message/send`.

```bash
curl -s -X POST http://localhost:1100/ \
  -H "Content-Type: application/json" \
  -d '{
    "jsonrpc": "2.0",
    "id": "req-1",
    "method": "message/send",
    "params": {
      "message": {
        "role": "user",
        "parts": [{"type": "text", "text": "Check replication lag on prod-db"}]
      }
    }
  }' | jq .
```

Response: an A2A Task object with `id`, `status.state` (`completed`, `failed`, …), `status.message` and `artifacts`.

The gateway's `/api/v1/query` and `/api/v1/db/{tool}` endpoints are thin wrappers around exactly this call — they construct the prompt text and call `message/send` on your behalf.

### A2A protocol reference

The full A2A specification — including streaming (`message/stream`), task state machine, artifact handling and push notifications — is published at **[google.github.io/A2A](https://google.github.io/A2A/)**. The Go SDK used by aiHelpDesk is [github.com/a2aproject/a2a-go](https://github.com/a2aproject/a2a-go).

---

## Ports reference

| Port | Service | Protocol |
|---|---|---|
| `8080` | Gateway REST API | HTTP |
| `1199` | auditd (audit + approvals + governance) | HTTP |
| `1100` | database-agent (A2A) | HTTP |
| `1102` | k8s-agent (A2A) | HTTP |
| `1104` | incident-agent (A2A) | HTTP |
| `1106` | research-agent (A2A) | HTTP |
| `9091` | secbot (health/metrics) | HTTP |
