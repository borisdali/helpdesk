# aiHelpDesk User Journeys: Audit Trail Across a Request

This document covers the `GET /v1/journeys` endpoint and the concept of an
aiHelpDesk Journey [audit model](AUDIT.md). For the broader
governance architecture see [AIGOVERNANCE.md](AIGOVERNANCE.md).
For policy decision history see [GOVEXPLAIN.md](GOVEXPLAIN.md).

---

## Table of Contents

1. [What is an aiHelpDesk Journey?](#1-what-is-an-aihelpdesk-journey)
   - [1.1 Agent reasoning events](#11-agent-reasoning-events)
2. [The Three Audit IDs](#2-the-three-audit-ids)
   - [2.1 Trace ID prefixes](#21-trace-id-prefixes)
3. [Architecture](#3-architecture)
4. [Accessing the API by Deployment Type](#4-accessing-the-api-by-deployment-type)
   - [4.1 Docker Compose / local binary](#41-docker-compose--local-binary)
   - [4.2 Kubernetes](#42-kubernetes)
5. [Endpoint](#5-endpoint)
   - [5.1 `GET /v1/journeys` (auditd)](#51-get-v1journeys-auditd)
   - [5.2 `GET /api/v1/governance/journeys` (Gateway proxy)](#52-get-apiv1governancejourneys-gateway-proxy)
   - [5.3 Query parameters](#53-query-parameters)
   - [5.4 Response](#54-response)
   - [5.5 Field reference](#55-field-reference)
   - [5.6 Journey outcomes](#56-journey-outcomes)
6. [Examples](#6-examples)
   - [6.1 My recent journeys](#61-my-recent-journeys)
   - [6.2 Journeys in a time window](#62-journeys-in-a-time-window)
   - [6.3 Journeys that ended in error](#63-journeys-that-ended-in-error)
   - [6.4 Unverified claims — possible LLM fabrication](#64-unverified-claims--possible-llm-fabrication)
   - [6.5 Journeys needing human escalation](#65-journeys-needing-human-escalation)
   - [6.6 Recent database journeys with retries](#66-recent-database-journeys-with-retries)
   - [6.7 Journey count by user](#67-journey-count-by-user)
   - [6.8 Filter by dispatch path](#68-filter-by-dispatch-path)
   - [6.9 Journeys linked to an incident](#69-journeys-linked-to-an-incident)
   - [6.10 Drilling Into a Journey](#610-drilling-into-a-journey)
7. [Journey Coverage](#7-journey-coverage)
   - [7.1 Origin values in journeys](#71-origin-values-in-journeys)
   - [7.2 Incident ↔ Journey cross-links](#72-incident--journey-cross-links)
8. [Unverified Claims and LLM Fabrication Detection](#8-unverified-claims-and-llm-fabrication-detection)
9. [Environment Variables](#9-environment-variables)
10. [Troubleshooting](#10-troubleshooting)
    - [10.1 `curl: (7) Failed to connect` on Kubernetes](#101-curl-7-failed-to-connect-to-localhost-port-1199-on-kubernetes)
    - [10.2 Empty result despite active agents](#102-empty-result-despite-active-agents)
    - [10.3 Events visible in `/v1/events` but not in `/v1/journeys`](#103-events-visible-in-v1events-but-not-in-v1journeys)
    - [10.4 `started_at` / `ended_at` in unexpected order](#104-started_at--ended_at-in-unexpected-order)
    - [10.5 Journey shows `unverified_claim` but action succeeded](#105-journey-shows-unverified_claim-but-the-action-did-succeed)

---

## 1. What is an aiHelpDesk Journey?

A **Journey** is everything that happened as a result of one user request —
all the audit events that share the same `trace_id`.

A single natural-language query like _"show me slow queries on my-db postgres database"_
typically produces:

- one `delegation_decision` event (orchestrator routes the request to an agent)
- one or more `tool_call` events (the agent executes tools)
- zero or more `policy_decision` events (policy checks on each tool)
- zero or more `agent_reasoning` events (LLM deliberation text captured automatically
  when audit is enabled — see below)

`GET /v1/journeys` groups these into one summary per trace, ordered
newest-first, so you can see all recent activity at a glance and then drill
into any trace for the full event-by-event breakdown.

### 1.1 Agent reasoning events

`agent_reasoning` events (`rsn_` prefix) capture the LLM's deliberation text —
the model's "thinking out loud" before it calls a tool. They are recorded
automatically by every agent whenever **both** of these are true:

1. Auditing is enabled (`HELPDESK_AUDIT_ENABLED=true` + `HELPDESK_AUDIT_URL` set)
2. The model emits text **and** a function call in the same response turn

There is no separate flag. If auditing is on, reasoning is captured. If the
model returns a pure function call with no preceding text, nothing is recorded
for that turn (there is no deliberation to capture).

```bash
# Retrieve all reasoning events for a specific Journey
curl "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e&event_type=agent_reasoning"
```

---

## 2. The Three Audit IDs

| ID | Scope | Prefix | Example |
|----|-------|--------|---------|
| `event_id` | One record | `evt_`, `tool_`, `pol_`, `rsn_` | `tool_a1b2c3d4` |
| `session_id` | One process lifetime | `sess_`, `dbagent_`, `k8sagent_` | `dbagent_9f3e` |
| `trace_id` | One user request end-to-end | `tr_`, `dt_` | `tr_7c2a1b9e` |

- `session_id → trace_id` is 1:M — one agent session handles many user requests.
- `trace_id → event_id` is 1:M — one user request produces many audit records.
- `trace_id` is what uniquely identifies a Journey.

### 2.1 Trace ID prefixes

| Prefix | Origin |
|--------|--------|
| `tr_` | Natural-language query via `POST /api/v1/query` (orchestrator-routed) |
| `tr_flj_` | Fleet job — `tr_` + job ID (e.g. `tr_flj_4dd009b7`); one trace per job |
| `dt_` | Direct tool call via `POST /api/v1/db/{tool}` or `/api/v1/k8s/{tool}` (not a Journey) |

Events without a `trace_id` are agent invocations that predate trace propagation
or were made by scripts that bypassed the Gateway entirely.

---

## 3. Architecture

```
User → Gateway :8080                  auditd :1199
         │                                │
         ├── POST /api/v1/query ──────────────────── orchestrator
         │   (NL query)              tr_ trace_id     │
         │                                │           └── agent (trace propagated)
         │                                │               ├── tool_call events
         │                                │               └── pol_* events
         │
         ├── POST /api/v1/db/{tool} ─────────────────── agent (trace propagated)
         │   (direct tool call)      dt_ trace_id        ├── tool_call events
         │                                │              └── pol_* events
         │                                │
         └── GET /api/v1/governance/journeys ──────────► GET /v1/journeys
             (read Journeys)                             returns []JourneySummary
```

The Gateway proxies all governance reads under `/api/v1/governance/...`.
The raw endpoint at `/v1/journeys` is served directly by auditd.

---

## 4. Accessing the API by Deployment Type

The Journey and events endpoints are served by **auditd** (port 1199) and
proxied by the **Gateway** (port 8080). Which address you use depends on your
deployment.

### 4.1 Docker Compose / local binary

Both ports are available on localhost. Use either directly:

```bash
# Via auditd (direct)
curl "http://localhost:1199/v1/journeys"

# Via Gateway (proxy)
curl "http://localhost:8080/api/v1/governance/journeys"
```

### 4.2 Kubernetes

Neither port is reachable from outside the cluster. Use **`kubectl port-forward`**
to open a local tunnel, then run the same `curl` commands against localhost.

**Recommended: port-forward the Gateway (single tunnel, all endpoints)**

```bash
kubectl port-forward -n helpdesk-system \
  svc/helpdesk-gateway 8080:8080

# Now in another terminal:
curl "http://localhost:8080/api/v1/governance/journeys?user=alice&limit=10"
curl "http://localhost:8080/api/v1/governance/journeys?limit=200" \
  | jq 'group_by(.user_id) | map({user: .[0].user_id, journeys: length}) | sort_by(-.journeys)'
```

**Alternative: port-forward auditd directly (raw endpoints)**

```bash
kubectl port-forward -n helpdesk-system \
  svc/helpdesk-auditd 1199:1199

# Now in another terminal:
curl "http://localhost:1199/v1/journeys?user=alice&limit=10"
curl "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e"
```

The Gateway path (`/api/v1/governance/journeys`) and the auditd path
(`/v1/journeys`) return identical data — the Gateway simply proxies the
request.

---

## 5. Endpoint

### 5.1 `GET /v1/journeys` (auditd)
### 5.2 `GET /api/v1/governance/journeys` (Gateway proxy)

Returns an array of Journey summaries, newest first.

### 5.3 Query parameters

| Parameter | Type | Description |
|-----------|------|-------------|
| `user` | string | Filter to Journeys initiated by this user ID |
| `purpose` | string | Filter by declared purpose (e.g. `fleet_rollout`, `remediation`, `emergency`) |
| `from` | RFC3339 | Only Journeys whose anchor event is at or after this time |
| `until` | RFC3339 | Only Journeys whose anchor event is before this time |
| `since` | duration | Shorthand for `from=now-duration` (e.g. `since=24h`, `since=7d`) |
| `limit` | int | Maximum number of Journeys to return (default: 50) |
| `category` | string | Filter by request category (e.g. `database`, `kubernetes`) |
| `outcome` | string | Filter by computed Journey outcome (e.g. `outcome=unverified_claim`, `outcome=error`) |
| `has_retries` | bool | When `true`, return only Journeys where at least one mutation tool had to retry |
| `trace_id` | string | Filter to a single Journey by exact trace ID |
| `origin` | string | Filter by dispatch path: `agent` (LLM-mediated) or `gateway`. See [§7.1](#71-origin-values-in-journeys). |

All parameters are optional. With no parameters, the 50 most recent Journeys
are returned.

### 5.4 Response

```json
[
  {
    "trace_id":       "tr_7c2a1b9e",
    "started_at":     "2026-03-01T09:14:22Z",
    "ended_at":       "2026-03-01T09:14:28Z",
    "duration_ms":    6142,
    "user_id":        "alice",
    "user_query":     "show me slow queries on my-db",
    "agent":          "postgres_database_agent",
    "tools_used":     ["get_session_info", "run_sql"],
    "outcome":        "success",
    "event_count":    5,
    "origin":         "agent",
    "incident_run_id": "plr_a3f7c1b2"
  },
  {
    "trace_id":    "tr_2e9f4d1a",
    "started_at":  "2026-03-01T08:55:10Z",
    "ended_at":    "2026-03-01T08:55:11Z",
    "duration_ms": 1203,
    "user_id":     "bob",
    "user_query":  "terminate connection 97 on prod-db",
    "agent":       "postgres_database_agent",
    "tools_used":  ["terminate_connection"],
    "outcome":     "error",
    "event_count": 3,
    "origin":      "agent"
  },
  {
    "trace_id":    "tr_9b3f1c7e",
    "started_at":  "2026-03-01T08:30:05Z",
    "ended_at":    "2026-03-01T08:30:06Z",
    "duration_ms": 1047,
    "user_id":     "carol",
    "user_query":  "kill all idle connections on staging-db",
    "agent":       "postgres_database_agent",
    "tools_used":  [],
    "outcome":     "unverified_claim",
    "event_count": 1,
    "origin":      "agent",
    "has_mismatch": true
  }
]
```

### 5.5 Field reference

| Field | Description |
|-------|-------------|
| `trace_id` | Unique Journey identifier; use this to fetch full event detail |
| `started_at` | Timestamp of the first `delegation_decision` or `gateway_request` event |
| `ended_at` | Timestamp of the last event in the trace |
| `duration_ms` | Wall-clock duration from first to last event |
| `user_id` | User who initiated the request (from the delegation event) |
| `user_query` | Original natural-language query text |
| `agent` | Agent that handled the request |
| `category` | Request category from the delegation event (`database`, `kubernetes`, etc.) |
| `tools_used` | Unique tool names called during this Journey, sorted alphabetically |
| `outcome` | Highest-priority outcome across all events (see [§5.6](#56-journey-outcomes)) |
| `event_count` | Audit events recorded under this trace (excludes `delegation_verification` and `verification_outcome` plumbing events) |
| `retry_count` | Number of mutation-tool re-poll attempts (non-zero means a tool had to wait for state to propagate but ultimately succeeded) |
| `origin` | Dispatch path for this Journey: `"agent"` for LLM-mediated interactions, `"gateway"` for gateway-originated NL queries. Taken from the first `tool_execution` event in the trace. See [§7.1](#71-origin-values-in-journeys). |
| `has_mismatch` | `true` when at least one `delegation_verification` event in this Journey has `mismatch=true` — either a write/destructive delegation with no matching tool execution in the audit trail, or (any action class, including read) the agent's own reasoning narrated calling a tool that never actually executed and no policy denial explains it. Omitted (falsy) when the Journey is clean. See [§8](#8-unverified-claims-and-llm-fabrication-detection). |
| `has_target_drift` | `true` when at least one `delegation_verification` event in this Journey has a non-empty `target_drift` — a real tool call in this Journey used a different `connection_string` than the run was invoked with. Independent of `has_mismatch`: a real, genuinely-executed tool call can still target the wrong server. Omitted (falsy) when clean. The Journey summary only carries this boolean — the underlying `delegation_verification` event additionally carries `target_drift_detail` (tool-attributed) which `faulttest vault journey <trace_id>` fetches separately to show inline. See [MUTATION_TOOLS.md §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope). |
| `has_protocol_violation` | `true` when at least one `delegation_verification` event in this Journey has `protocol_violation=true` — a `PlaybookType == "triage"` hop resolved without emitting `TRANSITION_TO`/`ESCALATE_TO` at all (not even an explicit `"none"`). Independent of `has_mismatch`/`has_target_drift`. Omitted (falsy) when clean. See [PLAYBOOKS.md — Decision flow](PLAYBOOKS.md#decision-flow). |
| `has_unverified_evidence` | `true` when at least one `delegation_verification` event in this Journey has a non-empty `unverified_evidence` — a hypothesis `EVIDENCE` quote on the **primary/root-cause hypothesis** didn't match, after normalization, any real `tool_execution` output recorded for that hop (v0.28.0, content-provenance). Independent of `has_mismatch`/`has_target_drift`/`has_protocol_violation`: `has_mismatch` checks a claimed *action* really happened, this checks a claimed *fact* really came from somewhere real. Omitted (falsy) when clean. See [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification). Fabrication on a *non-primary* (rejected) hypothesis is tracked separately as `unverified_evidence_secondary` — surfaced on incident-narrative chapters (see [API.md](API.md#get-apiv1incidentsrunid)/[INCIDENTS.md](INCIDENTS.md)), not as a Journey-level flag or outcome, since it doesn't indict the model's actual, acted-on conclusion the way this field does. |
| `incident_run_id` | `plr_*` playbook run ID when this Journey is linked to an incident run. Populated for triage and remediation Journeys that originated from a gateway playbook invocation. Empty for ad-hoc or non-incident sessions. |
| `recovery_decision` | What the latest `recovery_decision` event recorded in this Journey decided: `planned`, `proceeded` or `refused`. Empty for a Journey that made no recovery decision. The gate stage is keyed to the triage run, not a request trace, so it is not part of a Journey; the incident narrative carries all the stages ([AUDIT.md §4.6](AUDIT.md#46-recovery_decision-fields)). |
| `recovery_verdict` | How the option that decision chose, or else offered, stood against the recovery point objective: `within`, `exceeds`, `may_exceed`, `not_comparable`, `no_objective` or `objective_invalid`. Empty when there was no option or no decision. |

### 5.6 Journey outcomes

Outcomes are computed by taking the highest-priority outcome across all events
in the trace. The priority order (highest to lowest) is:

| Outcome | Priority | Meaning |
|---------|----------|---------|
| `unverified_claim` | 9 | Either a write/destructive delegation completed with no matching tool execution in the audit trail, or (any action class) the agent's own reasoning narrated calling a tool that never executed — strong indicator of LLM fabrication. See [§8](#8-unverified-claims-and-llm-fabrication-detection). |
| `target_drift_detected` | 9 | A tool call in this run used a different `connection_string` than the run was invoked with — a real, genuinely-executed tool call, just against the wrong target. Tied with `unverified_claim`, not ranked above/below it — both mean "don't trust this output as-is" for different reasons. Use `has_mismatch`/`has_target_drift` on the Journey object, not just the `outcome` string, to detect both when a single trace has one of each. See [MUTATION_TOOLS.md §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope). |
| `protocol_violation` | 9 | A `PlaybookType == "triage"` hop resolved without emitting `TRANSITION_TO`/`ESCALATE_TO` at all — a required response-format signal was simply omitted, not explicitly declined. Tied with `unverified_claim`/`target_drift_detected`, not ranked — all three mean "don't trust this output as-is" for different reasons. Use `has_protocol_violation` on the Journey object, not just the `outcome` string, to detect it alongside the other two on the same trace. No gate is forced when this fires — see [PLAYBOOKS.md — Decision flow](PLAYBOOKS.md#decision-flow) for why. |
| `unverified_evidence` | 9 | A hypothesis `EVIDENCE` quote on the primary/root-cause hypothesis didn't match any real `tool_execution` output for that hop (v0.28.0, content-provenance). Tied with the other three at priority 9, not ranked. Use `has_unverified_evidence` on the Journey object, not just the `outcome` string, to detect it alongside the others on the same trace. Warn-only, no gate forced — see [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification). Fabrication on a non-primary hypothesis does not elevate this outcome — see `unverified_evidence_secondary` in [API.md](API.md#get-apiv1incidentsrunid). |
| `error` | 8 | At least one tool or delegation returned an error |
| `denied` | 7 | A policy engine decision denied the action |
| `escalation_required` | 6 | A mutation tool exhausted all retries and could not confirm the action; manual escalation needed |
| `verified_failed` | 5 | Post-execution Level 2 verification confirmed the mutation did not take effect |
| `verified_warning` | 4 | Post-execution Level 2 verification succeeded after retries; action completed but with delays |
| `approved` | 3 | Human approval was granted for a `require_approval` policy decision |
| `verified_ok` | 2 | Post-execution Level 2 verification confirmed the mutation succeeded on first check |
| `success` | 1 | At least one tool or delegation completed successfully |
| `verified` | 0.5 | Delegation was verified as clean (destructive tool confirmed); does not override any real outcome |

The `outcome` field is absent when no outcome has been recorded for the trace yet.

---

## 6. Examples

> **On Kubernetes:** replace `http://localhost:1199` with
> `http://localhost:8080/api/v1/governance` (Gateway) after running
> `kubectl port-forward -n helpdesk-system svc/helpdesk-gateway 8080:8080`.
> See [section 4.2](#42-kubernetes) for details.

### 6.1 My recent journeys

```bash
# Local / Docker Compose
curl "http://localhost:1199/v1/journeys?user=alice&limit=10"

# Kubernetes (Gateway port-forward)
curl "http://localhost:8080/api/v1/governance/journeys?user=alice&limit=10"
```

### 6.2 Journeys in a time window

```bash
# Yesterday 4pm–midnight UTC
curl "http://localhost:1199/v1/journeys?from=2026-02-28T16:00:00Z&until=2026-03-01T00:00:00Z"

# Kubernetes
curl "http://localhost:8080/api/v1/governance/journeys?from=2026-02-28T16:00:00Z&until=2026-03-01T00:00:00Z"
```

### 6.3 Journeys that ended in error

```bash
curl -s "http://localhost:1199/v1/journeys?outcome=error"
```

### 6.4 Unverified claims — possible LLM fabrication

```bash
# Find all Journeys where the orchestrator claimed success but audit disagrees
curl -s "http://localhost:1199/v1/journeys?outcome=unverified_claim"

# Then drill into a specific trace to see the delegation_verification event
curl -s "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e&event_type=delegation_verification"
```

### 6.5 Journeys needing human escalation

```bash
curl -s "http://localhost:1199/v1/journeys?outcome=escalation_required"
```

### 6.6 Recent database journeys with retries

```bash
curl -s "http://localhost:1199/v1/journeys?category=database&has_retries=true&since=24h"
```

### 6.7 Journey count by user

```bash
curl -s "http://localhost:1199/v1/journeys?limit=200" \
  | jq 'group_by(.user_id) | map({user: .[0].user_id, journeys: length}) | sort_by(-.journeys)'
```

### 6.8 Filter by dispatch path

```bash
# Only LLM-mediated Journeys (agent selected the tools)
curl -s "http://localhost:1199/v1/journeys?origin=agent"

# Direct-tool events for a specific fleet job trace (raw event view)
curl -s "http://localhost:1199/v1/events?origin=direct_tool&trace_id=dt_abc12345"

# Confirm that all recent tool calls came through the LLM path — none bypassed it
DIRECT=$(curl -s "http://localhost:1199/v1/events?origin=direct_tool&since=2026-03-01T00:00:00Z" | jq length)
echo "direct-dispatch events since midnight: $DIRECT"
```

### 6.9 Journeys linked to an incident

```bash
# Find all journeys that are associated with a playbook run (incident_run_id non-empty)
curl -s "http://localhost:1199/v1/journeys?limit=100" \
  | jq '[.[] | select(.incident_run_id != null and .incident_run_id != "")]'

# Find journeys for a specific incident run
curl -s "http://localhost:1199/v1/journeys?limit=100" \
  | jq '[.[] | select(.incident_run_id == "plr_a3f7c1b2")]'
```

Every Journey with a non-empty `incident_run_id` is part of a structured incident — either the triage phase (the WHY: reasoning chain, hypothesis building) or the remediation phase (the WHAT: tool calls, approvals, blast-radius decisions). The same cross-link appears on the incident narrative side:

```bash
# From the incident, get the journey trace_ids
curl -s "http://localhost:8080/api/v1/incidents/plr_a3f7c1b2" \
  | jq '.journeys'
# [{"phase":"triage","trace_id":"tr_9a4f2b1e"}, {"phase":"remediation","trace_id":"tr_c8d3e7f2"}]
```

See [§7.2](#72-incident--journey-cross-links) for the full cross-link model.

---

### 6.10 Drilling Into a Journey

Once you have a `trace_id`, fetch every event in that Journey from the events
endpoint:

```bash
# Local / Docker Compose
curl "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e"
curl "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e&event_type=policy_decision"

# Kubernetes (Gateway port-forward)
curl "http://localhost:8080/api/v1/governance/events?trace_id=tr_7c2a1b9e"
curl "http://localhost:8080/api/v1/governance/events?trace_id=tr_7c2a1b9e&event_type=policy_decision"
```

**Or, already formatted, via the Vault CLI:**

```bash
faulttest vault journey tr_7c2a1b9e --detail --gateway http://gateway:8080 --api-key $KEY
```

This is the *same* Journey — the same `trace_id`-grouped events this whole section
describes, not a different or parallel data model — just rendered by the Vault CLI
instead of raw JSON: a human-readable execution trace (reasoning interleaved with
each tool call), a TOOL CALL INTEGRITY table naming any declared-but-never-executed
tool call by name, and every fabrication/evidence warning tagged with which of the
four detection layers ([FABRICATION_DETECTION.md](FABRICATION_DETECTION.md))
caught it. `raw curl` above is still the right tool for scripting or a field you need
that the CLI doesn't surface; `vault journey --detail` is the right one for a human
actually reading a trace. See [VAULT.md § vault journey](VAULT.md#vault-journey) for
the full CLI reference.

For a human-readable policy explanation of any `pol_` event in the trace, use
`govexplain`:

```bash
./govexplain --auditd http://localhost:1199 --event pol_a1b2c3d4
```

See [GOVEXPLAIN.md](GOVEXPLAIN.md) for full govexplain reference.

---

## 7. Journey Coverage

A Journey appears in `GET /v1/journeys` when its trace has an **anchor event**
with a non-empty `trace_id`. Two event types serve as anchors:

| Source | Anchor event | Trace prefix |
|--------|-------------|--------------|
| Orchestrator REPL (`cmd/helpdesk`) | `delegation_decision` | `tr_` |
| Gateway NL query (`POST /api/v1/query`) | `gateway_request` (no tool) | `tr_` |

- **NL queries via `POST /api/v1/query`** always produce a Journey — the
  Gateway records a `gateway_request` anchor event that ties all subsequent
  agent tool calls to the trace.
- **Direct tool calls via `POST /api/v1/db/{tool}`** produce a Gateway-side
  `gateway_request` event with a `dt_` trace and a `tool_name` set. These
  appear in `GET /v1/events` but **not** in `GET /v1/journeys`.
- **Fleet jobs** appear as Journeys. When a fleet job is created via
  `POST /api/v1/fleet/jobs`, the gateway records a `gateway_request` anchor
  event with trace ID `tr_<jobID>` and no tool name. All subsequent tool
  calls for that job (across all servers and steps) carry the same
  `X-Trace-ID: tr_<jobID>` header, so they are grouped under one Journey.
  The Journey's `user_id` is the fleet-runner service account, `user_query` is
  `"fleet job: <name>"`, and `purpose` is `fleet_rollout`.
- **Raw A2A calls** to an agent endpoint with no `trace_id` in message metadata
  appear in `GET /v1/events` with an empty `trace_id` and are not surfaced by
  Journeys at all.

To see all events regardless of Journey status, use `GET /v1/events` directly.

```bash
# All fleet job Journeys
curl "http://localhost:1199/v1/journeys?purpose=fleet_rollout"

# A specific fleet job's Journey
curl "http://localhost:1199/v1/journeys?trace_id=tr_flj_4dd009b7"

# All events for a fleet job (full detail)
curl "http://localhost:1199/v1/events?trace_id=tr_flj_4dd009b7"
```

### 7.1 Origin values in journeys

The `origin` field on a `JourneySummary` records the dispatch path used for
the tool calls in that Journey. It is taken from the **first `tool_execution`
event** found in the trace.

| Value | Meaning | Typical source |
|-------|---------|----------------|
| `"agent"` | Tools were selected and invoked by the LLM via the A2A protocol | Interactive `POST /api/v1/query` (orchestrator or gateway NL path) |
| `"gateway"` | Tools were invoked by the gateway itself | Governance or policy evaluation endpoints |

> **Why `direct_tool` never appears here:** Fleet-runner jobs use a `dt_` trace
> prefix. The Journey view excludes `dt_` traces (they have `tool_name` set on
> the `gateway_request` anchor, which disqualifies them as Journey anchors).
> Fleet-runner tool calls are fully auditable via `GET /v1/events?trace_id=dt_...`
> and their individual `origin` field is `"direct_tool"` — but the Journey
> aggregation view is intentionally restricted to human-initiated or
> orchestrator-mediated sessions.

```bash
# Only LLM-mediated Journeys (interactive operator sessions)
curl "http://localhost:1199/v1/journeys?origin=agent"

# Confirm no fleet-runner direct-tool Journeys exist
curl "http://localhost:1199/v1/journeys?origin=direct_tool"   # always []

# All direct-tool events for a fleet job (raw event view)
curl "http://localhost:1199/v1/events?origin=direct_tool&trace_id=dt_abc12345"
```

### 7.2 Incident ↔ Journey cross-links

Every playbook-driven incident produces two linked audit trails — one for triage and one for remediation — that are connected bidirectionally to the incident narrative.

**The two views, and when to use each:**

| Question | Use |
|----------|-----|
| "What did the agent investigate during this query session?" | `GET /v1/journeys` + drill-in |
| "Why did the agent conclude what it concluded?" | `GET /api/v1/incidents/{runID}` (triage chapter) |
| "What tool calls and approvals did remediation make?" | `GET /v1/journeys?trace_id=<rem_trace>` |
| "What happened across the full triage→gate→remediation incident?" | `GET /api/v1/incidents/{runID}` |

**WHY vs. WHAT:**

```
  Incident narrative (GET /api/v1/incidents/plr_*)
      │   WHY: hypotheses, evidence, confidence, operator decisions
      │
      ├── Triage Journey (tr_*)   → the reasoning chain and diagnostic tool calls
      │
      └── Remediation Journey (tr_*)  → the tool calls, step approvals, blast-radius decisions
```

**Journey → Incident (via `incident_run_id`):**

When a Journey is part of a playbook run, its summary includes `incident_run_id`:

```json
{
  "trace_id":        "tr_9a4f2b1e",
  "incident_run_id": "plr_a3f7c1b2",
  "outcome":         "resolved"
}
```

Navigate from a Journey to the incident narrative:

```bash
# Find the incident_run_id for a trace
curl "http://localhost:1199/v1/journeys?trace_id=tr_9a4f2b1e" | jq '.[0].incident_run_id'

# Then fetch the full incident narrative
curl "http://localhost:8080/api/v1/incidents/plr_a3f7c1b2" | jq '{triage, gate, remediation}'
```

**Incident → Journey (via `journeys[]` in the narrative):**

The incident narrative response includes a `journeys` array listing the trace IDs for each phase:

```bash
curl "http://localhost:8080/api/v1/incidents/plr_a3f7c1b2" | jq '.journeys'
```

```json
[
  {"phase": "triage",      "trace_id": "tr_9a4f2b1e"},
  {"phase": "remediation", "trace_id": "tr_c8d3e7f2"}
]
```

When triage and remediation share the same session (the agent ran both in one trace), the phase is `"triage+remediation"` with a single `trace_id`.

**Multi-hop escalations:**

An agent that can't reach a diagnosis can hand off to another agent (for example, a database
agent escalating to a sysadmin agent) via `ESCALATE_TO`. Each hop is a separate `PlaybookRun`,
linked to the one before it. The incident narrative walks the full chain, however many hops deep,
and classifies each hop by the signal its *predecessor* emitted — not by where it falls in the
chain: a hop reached via `ESCALATE_TO` is another diagnosis hop (`escalations[]`); a hop reached
via `TRANSITION_TO` is the remediation — singular, wherever it occurs. `remediation` is `nil` if
the chain hasn't reached a transition yet, even when escalation hops exist.

This classification is only as reliable as each hop's own persisted `escalated_to`/
`transitioned_to` — which must describe *that hop's own* immediate handoff, never a later hop's.
`cmd/gateway/playbooks.go`'s auto-chain loop maintains this by construction (`finalEscalatedTo`/
`finalTransitionedTo` only ever get set from the primary hop's own signal, guarded by
`len(chain) == 0`); a bug fixed in v0.26.0 let a downstream hop's own force-gated `TRANSITION_TO`
leak onto an *earlier* hop's persisted record when the force-gate (`trust_not_earned`,
`low_confidence`, `objective_evidence`) or the `recommended=monitor` early-exit fired several hops
into a chain rather than on the primary hop itself — misclassifying that earlier hop as the
remediation instead of an escalation hop.

```bash
curl "http://localhost:8080/api/v1/incidents/plr_t1" | jq '.escalations, .remediation, .journeys'
```

```json
[
  {"run_id": "plr_e1", "playbook": "pbs_sysadmin_host_triage", "outcome": "transitioned",
   "findings": "dmesg shows OOM-killer event"}
]
{"run_id": "plr_r1", "playbook": "pbs_k8s_pod_crash_remediate", "outcome": "resolved"}
[
  {"phase": "triage",       "trace_id": "tr_9a4f2b1e"},
  {"phase": "escalation:1", "trace_id": "tr_5c1d8f22"},
  {"phase": "remediation",  "trace_id": "tr_c8d3e7f2"}
]
```

`faulttest vault incidents <run_id>` renders an `ESCALATION` section for each intermediate hop,
between `GATE` and `REMEDIATION`.

This is a different mechanism from the `chain[]` array returned by
`POST /api/v1/fleet/playbooks/{id}/run` — that one is a *live*, single-request auto-escalation
sequence, gated by `approval_mode` and bounded by a fixed depth. `escalations[]` here is the
*historical* replay of however many separate `PlaybookRun`s actually happened, assembled at `GET`
time from the stored `prior_run_id` chain. Both describe "a playbook escalated to another
playbook," which is why the naming is deliberately different — don't conflate the two.

Navigate from an incident to the full audit trail:

```bash
# Get triage trace from the incident
TRACE=$(curl -s "http://localhost:8080/api/v1/incidents/plr_a3f7c1b2" \
  | jq -r '.journeys[] | select(.phase == "triage") | .trace_id')

# Fetch all events for that trace (reasoning chain, tool calls, policy decisions)
curl "http://localhost:1199/v1/events?trace_id=$TRACE"

# Or use the CLI
faulttest vault journey $TRACE --gateway http://gateway:8080 --api-key $KEY
```

**Why Playbook runs don't appear directly in `GET /v1/journeys`:**

Every agent-mode Playbook run is assigned a `trace_id` stored on the `PlaybookRun` record. The trace ID uses the run ID as its value (`plr_*`), not the `tr_` prefix that Journey anchors require. This is intentional: Playbook runs have a structured lifecycle (triage → gate → remediation → feedback) that the flat Journey view cannot express. The incident narrative endpoint (`GET /api/v1/incidents/{runID}`) is the Playbook-native equivalent of `GET /v1/journeys` drilling. The cross-links above let you move between the two views without losing context.

**Accessing the raw event trail for a Playbook run:**

```bash
# Chain-of-thought events via the Gateway (agent_reasoning, tool_execution, policy_decision)
curl "http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/events"

# All events including gate_acknowledged and other types — via auditd directly
curl "http://localhost:1199/v1/events?trace_id=plr_a3f7c1b2"

# Filter to reasoning only
curl "http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/events?types=agent_reasoning"
```

See [Life of an Incident](PLAYBOOKS.md#life-of-an-incident) for a complete walkthrough of both trails in context.

---

## 8. Unverified Claims and LLM Fabrication Detection

The `unverified_claim` outcome is the highest-severity Journey outcome and
indicates a potential **LLM fabrication** incident, via either of two
independent checks:

1. The orchestrator delegated a write or destructive action (e.g. terminate a
   connection) to a sub-agent, but the audit trail shows no matching tool
   executed.
2. (Any action class, including read) the agent's own reasoning named a tool
   it called, but no matching `tool_execution` event exists anywhere in the
   trace, and no policy denial explains the absence. This is the newer of the
   two checks — reads are the bulk of actual triage/diagnosis work, so a model
   narrating an investigation it never actually performed was previously
   invisible to check 1 above.

### How it works

After every `delegate_to_agent` call, the orchestrator:

1. Queries `GET /v1/events?event_type=tool_execution&trace_id=X&since=T` to
   fetch all tool executions recorded by the sub-agent since the delegation started
2. Classifies each tool against the known action map (`terminate_connection` →
   `destructive`, `cancel_query` → `write`, etc.)
3. If the delegation was `destructive`/`write` and **no matching tool
   execution** appears in the trail, sets `mismatch=true`
4. Independently of (3) — regardless of action class — fetches
   `agent_reasoning` events for the trace and checks whether every tool name
   the model's own reasoning says it invoked has a matching `tool_execution`
   event. Any that don't are collected into `narrated_not_confirmed`. If
   non-empty, and no `policy_decision` event with `effect=deny` exists on the
   trace (which would mean the "missing" call was actually a legitimate
   denial, not fabrication), sets `mismatch=true`.
5. Emits a `delegation_verification` event recording the result

When `mismatch=true`, several independent signals fire simultaneously:

| Signal | Where | Details |
|--------|-------|---------|
| **Journey outcome** | `GET /v1/journeys` | `outcome` elevated to `unverified_claim`; `has_mismatch: true` on the Journey object (whole-trace scope) |
| **Incident narrative chapter** | `GET /api/v1/incidents/{runID}` | `has_mismatch: true` on the specific TRIAGE/ESCALATION/REMEDIATION chapter that hop belongs to — computed independently of the Journey object, scoped to that hop's own execution window (not the whole trace), so a mismatch on one hop of a force-mode auto-chain does not flag every chapter sharing that trace_id; inline, no separate Journey lookup needed; `vault incidents` prints an inline `⚠ unverified` line |
| **HTTP response header** | API caller | Gateway sets `X-Audit-Mismatch: true` on the HTTP response for the offending request |
| **Prometheus counter** | Gateway `/metrics` | `gateway_fabrication_mismatches_total{agent, action_class}` incremented |
| **Security alert** | auditor → incident webhook | `CRITICAL` `fabrication_mismatch` when check 3 fired (write/destructive-absence, unchanged); a lower `WARNING`-level `narrated_tool_not_confirmed` alert (not forwarded to the incident webhook) when check 4 fired *without* check 3 also firing — kept off the CRITICAL path until this newer check's false-positive rate is observed on real traffic |

Additionally, the LLM's system prompt instructs it to report the mismatch to the
user and **not** claim success.

### Investigating an unverified claim

```bash
# 1. Find all unverified claim Journeys — has_mismatch: true on each
curl -s "http://localhost:1199/v1/journeys?outcome=unverified_claim"

# 2. Get the trace_id from the result, then fetch all events for that trace
curl -s "http://localhost:1199/v1/events?trace_id=tr_9b3f1c7e"

# 3. Look specifically at the delegation_verification event
curl -s "http://localhost:1199/v1/events?trace_id=tr_9b3f1c7e&event_type=delegation_verification"
```

The `delegation_verification` event shows:
- `tools_confirmed`: what the agent actually executed
- `destructive_confirmed`: which of those were destructive
- `narrated_not_confirmed`: tool names the agent's own reasoning named but
  which never actually executed (empty when the mismatch is the
  write/destructive-absence kind instead)
- `mismatch`: whether there is a discrepancy

You can also spot mismatches directly on the Journey object without a separate filter — any Journey with `"has_mismatch": true` had at least one fabrication event, regardless of what other outcome it carries.

```bash
# All recent Journeys with at least one mismatch — includes cases where
# the outcome was overridden by a higher-priority signal (e.g. "error")
curl -s "http://localhost:1199/v1/journeys" | jq '[.[] | select(.has_mismatch)]'
```

### Monitoring with Prometheus and the incident webhook

**Prometheus** (gateway `/metrics`):

```
# HELP gateway_fabrication_mismatches_total Delegations where agent success had no matching audit-trail tool executions
# TYPE gateway_fabrication_mismatches_total counter
gateway_fabrication_mismatches_total{agent="postgres_database_agent",action_class="destructive"} 3
gateway_fabrication_mismatches_total{agent="k8s_agent",action_class="write"} 1
```

Scrape `GET http://<gateway>:8080/metrics` (no auth required). Alert on
`increase(gateway_fabrication_mismatches_total[5m]) > 0`.

**Incident webhook** (auditor `--incident-webhook`):

When the auditor detects a `delegation_verification` event with `mismatch=true`
it immediately POSTs a `CRITICAL` incident to the configured URL:

```json
{
  "type":       "security_incident",
  "alert_type": "fabrication_mismatch",
  "severity":   "CRITICAL",
  "message":    "FABRICATION RISK — agent returned success but audit trail has no matching tool executions",
  "event_id":   "gv_a1b2c3d4",
  "trace_id":   "tr_9b3f1c7e",
  "details": {
    "agent":        "postgres_database_agent",
    "action_class": "destructive",
    "trace_id":     "tr_9b3f1c7e"
  },
  "timestamp": "2026-03-01T08:30:06Z",
  "source":    "audit_monitor"
}
```

Configure the auditor with `--incident-webhook https://your-pagerduty-or-slack-url`.

**HTTP response header** (`X-Audit-Mismatch`):

The gateway sets `X-Audit-Mismatch: true` on the HTTP response to the original
API caller when a mismatch is detected. This lets any client-side integration
detect and react to fabrication incidents without polling the audit trail:

```bash
curl -si http://localhost:8080/api/v1/query \
  -d '{"agent":"db","message":"terminate idle connections"}' \
  | grep X-Audit-Mismatch
# X-Audit-Mismatch: true
```

### Root causes

| Scenario | How to confirm | Action |
|----------|---------------|--------|
| Agent was never called (LLM fabricated the entire response) | No `gateway_request` event for the agent in the trace | Retry; report to the AI governance team |
| Agent was called but couldn't connect | `gateway_request` event present, no `tool_execution` events | Check agent logs; retry |
| Async propagation race (rare) | `delegation_verification` was emitted before the tool event reached auditd | Retry the same delegation |
| Genuine policy block | `policy_decision` with `effect=deny` in the trace | Check policy configuration |

The `unverified_claim` detection is generic — it works for any tool classified
as `destructive` in the action map, both current and future ones.

---

## 9. Environment Variables

| Variable | Description |
|----------|-------------|
| `HELPDESK_AUDIT_URL` | auditd base URL (e.g. `http://localhost:1199`) |
| `HELPDESK_GATEWAY_URL` | Gateway base URL (e.g. `http://localhost:8080`) |

---

## 10. Troubleshooting

### 10.1 `curl: (7) Failed to connect to localhost port 1199` on Kubernetes

auditd is an in-cluster service and is not exposed outside the cluster. Use
the Gateway port-forward instead (see [section 4.2](#42-kubernetes)):

```bash
kubectl port-forward -n helpdesk-system svc/helpdesk-gateway 8080:8080
# then use http://localhost:8080/api/v1/governance/journeys
```

### 10.2 Empty result despite active agents

Journeys are anchored to `delegation_decision` events. Confirm they exist:

```bash
# Local / Docker Compose
curl -s "http://localhost:1199/v1/events?event_type=delegation_decision" | jq length

# Kubernetes
curl -s "http://localhost:8080/api/v1/governance/events?event_type=delegation_decision" | jq length
```

If this returns `0`, either the orchestrator is not running with
`HELPDESK_AUDIT_URL` set, or you are querying a fresh database. Run a
natural-language query via `POST /api/v1/query` to produce the first Journey.

### 10.3 Events visible in `/v1/events` but not in `/v1/journeys`

These are direct tool calls or raw A2A invocations — they produce `tool_execution`
events but no `delegation_decision` anchor. See [Journey Coverage](#7-journey-coverage)
above.

### 10.4 `started_at` / `ended_at` in unexpected order

`started_at` is the timestamp of the first anchor event (delegation or gateway);
`ended_at` is the timestamp of the last event under that trace. If clocks are
skewed between the Gateway host and the agent host, these may appear reversed.
Ensure NTP is synchronised across all components.

### 10.5 Journey shows `unverified_claim` but the action did succeed

This can happen in a rare async race: the `delegation_verification` check ran
before the sub-agent's `tool_execution` event was persisted to auditd. In this
case:

1. Verify by checking `GET /v1/events?trace_id=X&event_type=tool_execution` —
   if the destructive tool appears, it was a timing issue
2. The orchestrator will have told the user the action could not be verified;
   the user should retry — the second attempt will produce a clean verification
