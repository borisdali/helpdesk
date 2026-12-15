# aiHelpDesk Audit System

This document covers the audit system in depth: event types, the hash chain,
all API endpoints, the `auditor` monitoring CLI and environment variables. For
the broader governance architecture see [AIGOVERNANCE.md](AIGOVERNANCE.md). For
policy decision history and the `govexplain` CLI see [GOVEXPLAIN.md](GOVEXPLAIN.md).
For end-to-end request journeys see [JOURNEYS.md](JOURNEYS.md).

---

## Table of Contents

1. [Overview](#1-overview)
2. [The Three Audit IDs](#2-the-three-audit-ids)
   - [2.1 event_id prefix → event type](#21-event_id-prefix--event-type)
   - [2.2 trace_id prefix → request origin](#22-trace_id-prefix--request-origin)
3. [Hash Chain Integrity](#3-hash-chain-integrity)
4. [Event Schema](#4-event-schema)
   - [4.1 tool_execution fields](#41-tool_execution-fields)
   - [4.2 policy_decision fields](#42-policy_decision-fields)
   - [4.3 delegation_decision fields](#43-delegation_decision-fields)
   - [4.4 delegation_verification fields](#44-delegation_verification-fields-orchestrator)
   - [4.5 origin values](#45-origin-values)
   - [4.6 recovery_decision fields](#46-recovery_decision-fields)
5. [Action Classification](#5-action-classification)
6. [auditd API Reference](#6-auditd-api-reference)
   - [6.1 Audit events](#61-audit-events)
   - [6.2 Journey summaries](#62-journey-summaries)
   - [6.3 Approvals](#63-approvals)
   - [6.4 Governance](#64-governance)
   - [6.5 Fleet jobs](#65-fleet-jobs)
   - [6.6 Rollbacks](#66-rollbacks)
   - [6.7 Health and Readiness](#67-health-and-readiness)
   - [6.8 Approval Sessions](#68-approval-sessions)
7. [Event Query Filters](#7-event-query-filters)
8. [Starting auditd](#8-starting-auditd)
   - [8.1 auditd environment variables](#81-auditd-environment-variables)
   - [8.2 Postgres backend](#82-postgres-backend)
   - [8.3 Agent environment variables](#83-agent-environment-variables)
9. [auditor CLI](#9-auditor-cli)
   - [9.1 auditor flags](#91-auditor-flags)
   - [9.2 Security detection patterns](#92-security-detection-patterns)
10. [Chain Verification](#10-chain-verification)
    - [10.1 Via API](#101-via-api)
    - [10.2 Via auditor (one-shot)](#102-via-auditor-one-shot)
    - [10.3 Via SQL](#103-via-sql)
    - [10.4 A fork is not tampering](#104-a-fork-is-not-tampering)
    - [10.5 Acknowledging a fork](#105-acknowledging-a-fork)
11. [Tool Result Store](#11-tool-result-store)
    - [11.1 What gets recorded](#111-what-gets-recorded)
    - [11.2 Schema](#112-schema)
    - [11.3 Querying via the gateway](#113-querying-via-the-gateway)
    - [11.4 auditd direct endpoints](#114-auditd-direct-endpoints)
12. [Troubleshooting](#12-troubleshooting)
    - [12.1 Events not appearing in auditd](#121-events-not-appearing-in-auditd)
    - [12.2 auditor not receiving events](#122-auditor-not-receiving-events)
    - [12.3 Chain integrity failure](#123-chain-integrity-failure)
    - [12.4 Events with empty trace_id](#124-events-with-empty-trace_id)

---

## 1. Overview

The audit system is a tamper-evident, hash-chained log of every significant
action taken by aiHelpDesk agents. Every tool execution, policy decision,
delegation and gateway request produces an audit event. Events are stored in
`auditd`, an independent service, so that a compromised agent cannot erase its
own footprint.

```
 database agent :1100  ────┐
 k8s agent      :1102  ────┤  HTTP POST /v1/events      ┌─────────────────┐
 incident agent :1104  ────┤──────────────────────────► │auditd :1199     │
 orchestrator          ────┤                            │• Hash chain     │
 gateway        :8080  ────┘                            │ • SQLite / PG   │
                                                        │ • Approval API  │
                            ┌──────────────────────────►│ • Governance API│
                            │  Unix socket (real-time)  └────────┬────────┘
                            │  notifications                     │
                     ┌──────┴──────┐                             │
                     │  auditor    │                  audit.db (SQLite)
                     │  (CLI)      │                  or postgres://...
                     └─────────────┘
```

---

## 2. The Three Audit IDs

Every event carries three independent identifiers. Understanding them is
essential for querying and correlating events.

| ID | Scope | Prefix examples | Assigned by |
|----|-------|-----------------|-------------|
| `event_id` | One record | `evt_`, `tool_`, `pol_`, `rsn_` | auditd (at record time) |
| `session_id` | One process lifetime | `sess_`, `dbagent_`, `k8sagent_` | Each component on startup |
| `trace_id` | One user request end-to-end | `tr_`, `dt_` | Orchestrator or gateway |

- **`session_id → trace_id`** is 1:M — one agent process handles many requests.
- **`trace_id → event_id`** is 1:M — one request produces many audit records.
- Events without a `trace_id` came from direct A2A calls or gateway direct
  tool calls that predate trace propagation (see [JOURNEYS.md](JOURNEYS.md)).

### 2.1 event_id prefix → event type

| Prefix | Event type | Recorded by |
|--------|-----------|-------------|
| `evt_` | `delegation_decision` | Orchestrator — routes a request to an agent |
| `rt_` | `delegation_decision` | Gateway — LLM routing decision when `agent` is omitted from `POST /api/v1/query` |
| `evt_` | `gateway_request` | Gateway — records every inbound request; anchor for NL-query journeys |
| `tool_` | `tool_execution` | Agent — records tool name, params, result, duration |
| `pol_` | `policy_decision` | Agent / auditd — records policy evaluation outcome |
| `rsn_` | `agent_reasoning` | Agent — LLM deliberation text captured automatically when audit is enabled and the model emits text alongside a tool call |
| `dv_` | `delegation_verification` | Orchestrator — records what a sub-agent actually executed vs. what it claimed; used to detect LLM fabrication |
| `rdc_` | `recovery_decision` | Sysadmin agent (plan, execution) and gateway (gate) — one stage of a recovery decision; see [§4.6](#46-recovery_decision-fields) |
| `ckp_` | `chain_checkpoint` | auditd — an administrator acknowledged forks in the chain; see [§10.5](#105-acknowledging-a-fork) |
| `pmc_` | `postmortem_closure` | auditd — a named person closed an incident's postmortem follow-up with a decision (a policy or objective changed instead or accepted and why). Its payload is covered by the event hash; see [POSTMORTEM.md](POSTMORTEM.md#6-closing-without-a-lesson) |

### 2.2 trace_id prefix → request origin

| Prefix | Origin |
|--------|--------|
| `tr_` | Natural-language query via `POST /api/v1/query` (orchestrator-routed) |
| `tr_flj_` | Fleet job — `tr_` + job ID (e.g. `tr_flj_4dd009b7`); one trace per job |
| `dt_` | Direct tool call via `POST /api/v1/db/{tool}` or `/api/v1/k8s/{tool}` (not a journey) |

---

## 3. Hash Chain Integrity

Each event is linked to its predecessor by a SHA-256 hash chain:

```
┌──────────────┐     ┌──────────────┐     ┌──────────────┐
│  Event 1     │     │  Event 2     │     │  Event 3     │
│ prev_hash:   │     │ prev_hash:   │     │ prev_hash:   │
│  "genesis"   │────►│  SHA256(E1)  │────►│  SHA256(E2)  │
│ event_hash:  │     │ event_hash:  │     │ event_hash:  │
│  SHA256(E1)  │     │  SHA256(E2)  │     │  SHA256(E3)  │
└──────────────┘     └──────────────┘     └──────────────┘
```

- `event_hash` = SHA-256 of the event's canonical JSON representation
- `prev_hash` = `event_hash` of the immediately preceding event (`"genesis"` for event 1)

Any modification to a **hashed field** of a stored event breaks the chain at that point and at every
subsequent event. `GET /v1/verify` reports every problem it finds (it does not stop at the first) and tells a
**fork** from a **broken link** ([§10](#10-chain-verification)).

**Several auditd instances, one chain.** Each append runs in one database transaction that holds a database-level
lock (a PostgreSQL advisory lock; a write lock on SQLite) and reads the chain's current tip *inside* it. No
instance trusts a tip it remembers, so containers, VMs or pods that share one database extend one chain and the
old and the new pod of a rolling update cannot fork it. Before v0.37 each instance cached the tip in memory and
two writers did fork it. [MULTI_INSTANCE.md](MULTI_INSTANCE.md) covers what running more than one `auditd`
requires.

**What the hash covers.** `event_id`, `timestamp`, `event_type`, `trace_id`, `parent_id`, `action_class`,
`prev_hash`, `session`, `input`, `output`, `tool`, `approval`, `decision` and `outcome` and, since v0.34, the
`recovery_decision` payload. It does **not** cover `principal`, `purpose`, `purpose_note`, `origin` or the typed
payloads that were added after the hash was defined (`policy_decision`, `agent_reasoning`,
`governance_violation`, `delegation_verification`, `rollback_execution`, `objective_evidence`): they are stored
whole, but editing one afterwards would not break the chain. Adding them to the hash now would invalidate the
chain for every event already recorded with them, so they stay out until a chain version can be introduced.
`recovery_decision` is covered because it is the record that someone accepted a loss knowingly; an event without
one hashes exactly as it always did. So is `chain_checkpoint` (v0.37), the record that an administrator accepted
a fork in the chain: who, why and which fork cannot be edited afterwards without breaking the chain.

---

## 4. Event Schema

Core fields present on every event:

| Field | Description |
|-------|-------------|
| `event_id` | Unique identifier (e.g. `tool_a1b2c3d4`) |
| `timestamp` | UTC timestamp (RFC3339Nano) |
| `event_type` | `delegation_decision`, `gateway_request`, `tool_execution`, `policy_decision`, `agent_reasoning`, `delegation_verification`, `governance_violation`, `rollback_initiated`, `rollback_executed`, `rollback_verified` |
| `session_id` | Session identifier of the recording component |
| `trace_id` | End-to-end correlation ID; empty when no orchestrator context |
| `origin` | Dispatch path that produced the event: `"direct_tool"` (fleet-runner structured dispatch via `POST /tool/{name}`), `"agent"` (LLM/A2A path) or `"gateway"` (gateway-originated request). Set on `tool_execution` and `tool_invoked` events; absent on delegation and reasoning events. See [§4.5](#45-origin-values). |
| `agent` | Name of the agent that recorded the event |
| `prev_hash` | SHA-256 of the previous event in the chain |
| `event_hash` | SHA-256 of this event's canonical JSON |

### 4.1 tool_execution fields

| Field | Description |
|-------|-------------|
| `tool_name` | Tool that executed (e.g. `run_sql`, `delete_pod`) |
| `action_class` | `read`, `write` or `destructive` |
| `outcome_status` | `success` or `error` |
| `outcome_error` | Error message if the tool failed |
| `duration_ms` | Execution time in milliseconds |
| `pre_state` | JSON object capturing state before the mutation — present on reversible tools only (see [ROLLBACK.md §3](ROLLBACK.md#3-pre-mutation-state-capture)). `scale_deployment` stores a `ScalePreState` (`namespace`, `deployment_name`, `previous_replicas`). Future DML tools store a `DMLPreState` with the old row values. Absent when capture failed (best-effort) or the tool is not reversible. |

#### Rollback event fields

Three additional event types appear in the audit chain whenever a rollback is initiated, executed or verified.

| Event type | Key fields |
|---|---|
| `rollback_initiated` | `rollback_id`, `original_event_id`, `original_trace_id`, `rollback_trace_id`, `plan` (tool + inverse args), `dry_run` |
| `rollback_executed` | `rollback_id`, `original_event_id`, `status` (`success`/`failed`), `error_message` |
| `rollback_verified` | `rollback_id`, `original_event_id`, `verification_result` |

Rollback events carry a dedicated `rollback_trace_id` of the form `tr_rbk_<uuid8>` — the same `tr_` + record-ID convention used by fleet (`tr_flj_*`). This means the trace ID is derivable directly from the rollback record ID and vice versa. Fetch the full rollback journey in one query:

```bash
curl "http://localhost:1199/v1/events?trace_id=tr_rbk_a1b2c3d4"
# or as a journey summary:
curl "http://localhost:1199/v1/journeys?trace_id=tr_rbk_a1b2c3d4"
```

### 4.2 policy_decision fields

| Field | Description |
|-------|-------------|
| `resource_type` | `database` or `kubernetes` |
| `resource_name` | Resource identifier |
| `action` | `read`, `write` or `destructive` |
| `tags` | Tags resolved from infra config |
| `effect` | `allow`, `deny` or `require_approval` |
| `policy_name` | Name of the matched policy (or `default`) |
| `message` | Human-readable reason from the matched rule |
| `explanation` | Full decision trace in human-readable form |
| `dry_run` | `true` if enforcement was in dry-run mode |
| `post_execution` | `true` if this was a blast-radius post-execution check |

### 4.3 delegation_decision fields

`delegation_decision` events are emitted by two sources:

- **Orchestrator** (`evt_` prefix) — the interactive REPL routes a request to a sub-agent via `delegate_to_agent`
- **Gateway LLM routing** (`rt_` prefix) — `POST /api/v1/query` without an explicit `agent` field; the gateway uses `plannerLLM` to select the best agent

Both sources populate the same fields:

| Field | Description |
|-------|-------------|
| `user_id` | User who sent the original request |
| `user_query` | Original natural-language query text |
| `decision_agent` | Agent selected |
| `decision_confidence` | LLM confidence score (0.0–1.0) |
| `reasoning_chain` | Ordered list of reasoning steps leading to the agent choice |
| `alternatives_considered` | Agents that were evaluated but not selected, each with a `rejected_because` explanation |

The `delegation_decision` and the subsequent `gateway_request` event for the same query share the same `trace_id`, so `QueryJourneys` can link them into a single journey (see [JOURNEYS.md](JOURNEYS.md)).

### 4.4 delegation_verification fields (orchestrator)

Emitted by the orchestrator after every `delegate_to_agent` call completes.
The orchestrator queries the audit trail independently of the agent's text
response — this is the authoritative record of what the sub-agent actually did.

| Field | Description |
|-------|-------------|
| `delegation_event_id` | `event_id` of the corresponding `delegation_decision` event |
| `agent` | Name of the sub-agent that was delegated to |
| `action_class` | The delegation's classified action (`read`/`write`/`destructive`) |
| `tools_confirmed` | Tool names that appear in the audit trail for this trace since the delegation started |
| `write_confirmed` | Subset of `tools_confirmed` classified as `write` |
| `destructive_confirmed` | Subset of `tools_confirmed` classified as `destructive` |
| `mismatch` | `true` when either (a) the delegation was `write`/`destructive` but no tool of that class or stronger is in the trail or (b) — regardless of `action_class`, including `read` — the model's own reasoning named a tool it never actually invoked (see `narrated_not_confirmed`) and no policy denial explains the absence |
| `narrated_not_confirmed` | Tool names the model's own reasoning (`agent_reasoning` events' `tool_calls`) claimed to invoke, with no matching `tool_execution` event anywhere in the trace. Empty when `mismatch` is the write/destructive-absence kind instead. See [MUTATION_TOOLS.md §5.7](MUTATION_TOOLS.md#57-narrated-but-unconfirmed-tool-calls-read-action-coverage) |
| `target_drift` | Connection strings a tool call in this hop actually used that differ from the run's intended target. Independent of `mismatch` — a real, confirmed tool call can still target the wrong server. See [MUTATION_TOOLS.md §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope) |
| `unverified_evidence` | Hypothesis `EVIDENCE` quotes (v0.28.0) on the report's **primary/root-cause hypothesis** that didn't match, after normalization, any real `tool_execution` output recorded for this hop. Independent of `mismatch` — the tool call itself can be real and correctly confirmed while the quote is fabricated. Content-provenance, fabrication-detection Layer 3. Each quote is prefixed with its owning hypothesis's own text. See [MUTATION_TOOLS.md §5.11](MUTATION_TOOLS.md#511-content-provenance-verification-checkevidenceprovenance) |
| `unverified_evidence_secondary` | Same check as `unverified_evidence`, for **non-primary** (rejected) hypotheses — a model can invent a detail for a theory it discards just as readily as for its actual conclusion. Still real and surfaced, but does not feed the `CLEAN` cert gate the way `unverified_evidence` does, since it doesn't indict the model's acted-on conclusion. See [MUTATION_TOOLS.md §5.11](MUTATION_TOOLS.md#511-content-provenance-verification-checkevidenceprovenance) |

When `mismatch=true`, these signals fire simultaneously:
- The journey `outcome` is elevated to `unverified_claim`
- The journey object (whole-trace scope) gains `has_mismatch: true`
- The incident-narrative chapter that hop actually belongs to (`GET /api/v1/incidents/{runID}` — TRIAGE/ESCALATION/REMEDIATION) gains `has_mismatch: true` inline, so a reader doesn't need a separate Journey lookup to see it — computed independently of the journey object, scoped to that specific hop's own execution window, not to the whole trace (a force-mode auto-chain can put multiple hops under one shared trace_id, so a mismatch on one hop does not flag every chapter sharing that trace_id); `vault incidents` prints an inline `⚠ unverified` line
- The gateway sets `X-Audit-Mismatch: true` on the HTTP response
- The `gateway_fabrication_mismatches_total` Prometheus counter is incremented
- The auditor fires a security alert — **`fabrication_mismatch` at CRITICAL** (forwarded to `--incident-webhook`) when caused by the write/destructive-absence case; **`narrated_tool_not_confirmed` at WARNING** (not forwarded to the webhook) when caused only by `narrated_not_confirmed` — kept off the CRITICAL/webhook path until that newer check's false-positive rate is known on real traffic

When `target_drift` is non-empty (independent of `mismatch`), the journey `outcome` is instead
`target_drift_detected` (tied at the same priority as `unverified_claim` — both mean "don't trust
this output as-is," for different reasons) and `has_target_drift: true` appears on the journey and
the owning incident-narrative chapter, same channels as above minus the auditor alert (target drift
is not a fabrication signal, so it doesn't feed `checkFabricationMismatch`).

When `unverified_evidence` is non-empty (independent of `mismatch`/`target_drift`), the journey
`outcome` is instead `unverified_evidence` — its own outcome string, tied at the same priority as
the other three, deliberately not folded into `unverified_claim`, which is already
Mismatch-specific — and `has_unverified_evidence: true` appears on the journey and the owning
incident-narrative chapter (`vault incidents` prints an inline `⚠ unverified evidence` line). Same
channels as `target_drift`: no Prometheus counter, no auditor CRITICAL alert — this is a broader,
general-purpose text check with more false-positive surface than the write/destructive-absence
check that feeds those, so it's kept off that path the same way `narrated_tool_not_confirmed` is
(§ above), for the same reason.

`unverified_evidence_secondary` (non-primary-hypothesis fabrication) does **not** elevate the
journey outcome or set `has_unverified_evidence` — it gets its own, separately-tracked
`unverified_evidence_secondary` array on the incident-narrative chapter, visible inline, but
deliberately doesn't participate in outcome priority the way the primary field does. Found live:
a correctly-attributed, STABLE diagnosis couldn't earn CLEAN because a *rejected* alternative
hypothesis (not the one the model acted on) cited an invented log line — splitting primary from
secondary closed that gap without weakening what `unverified_evidence` itself catches. Note that
neither field feeds the faulttest CLEAN-cert gate as of 2026-09-08 — see [ATTRIBUTION_CERTS.md
§9](ATTRIBUTION_CERTS.md#9-the-clean-axis) — this journey-outcome/chapter-flag behavior described
above is unchanged by that; only the CLEAN cert's own boolean gate moved.

The orchestrator prompt instructs the LLM to report mismatches to the user and
**not** claim success.

`delegation_verification` events do **not** contribute to `tools_used` or
`event_count` in journey summaries — they are internal governance plumbing.

### 4.5 origin values

The `origin` field records *how* a tool was invoked. It is set on
`tool_execution` and `tool_invoked` events and is absent on delegation,
reasoning and policy events.

| Value | When set | Trace prefix |
|-------|----------|--------------|
| `"direct_tool"` | Fleet-runner dispatched the tool via `POST /tool/{name}` on the agent — no LLM involvement | `dt_` |
| `"agent"` | Gateway routed an NL query to the agent via A2A; the agent's LLM selected and invoked the tool | `tr_` |
| `"gateway"` | Gateway itself generated the event (e.g. `gateway_request` anchor events) | `tr_`, `dt_` |

**Why it matters:** filtering by `origin` lets you isolate structured,
deterministic fleet operations (`direct_tool`) from LLM-mediated interactions
(`agent`) — useful for compliance reporting, anomaly detection and auditing
the LLM's decision-making independently of automated jobs.

```bash
# All tool executions that went through the LLM
curl "http://localhost:1199/v1/events?event_type=tool_execution&origin=agent"

# All tool executions from fleet-runner structured dispatch
curl "http://localhost:1199/v1/events?event_type=tool_execution&origin=direct_tool"

# Direct-tool events for a specific trace
curl "http://localhost:1199/v1/events?trace_id=dt_abc12345&origin=direct_tool"
```

### 4.6 recovery_decision fields

A restore is decided in stages by different parties and each stage leaves a `recovery_decision` event. Together
they answer, after the fact and without parsing tool-output text: what was required of this database, what was
known, what was offered, who accepted what and what was done. Today they are written for a point-in-time
restore ([PITR.md](PITR.md)).

| Stage | Recorded by | `decision` | Trace |
|-------|-------------|-----------|-------|
| `plan` | sysadmin agent, each time a plan is made | `planned` | the request's `trace_id` |
| `gate` | gateway, when a person approves or denies the gate | `approved`, `denied` | the triage run's ID (`plr_…`), like `gate_acknowledged` |
| `execution` | sysadmin agent, just before it stops anything | `proceeded`, `refused` | the request's `trace_id` |
| `outcome` | gateway, when the remediation hop that carried out the restore finishes | the run's outcome (`resolved`, `escalated`, `abandoned`, …) | the incident's entry run (`plr_…`) |

The payload (`recovery_decision`):

| Field | Meaning |
|-------|---------|
| `stage`, `decision`, `reason` | the stage, what it decided and why (a refusal, a denial) |
| `decided_by` | the person, for the gate stage |
| `duration_seconds` | for the `outcome` stage, how long the remediation hop ran: from its start, which is after the gate approval, to its completion (restore, restart, verification; not the wait for a person). It is the **recovery duration, not the downtime**: the instance may have been down before the hop began and the hop includes the agent's own reasoning time |
| `tool`, `target`, `run_id` | the tool, the database (as the config names it) and the run (gate stage) |
| `recovery_target`, `plan_digest`, `plan_status` | where the restore stops, the plan approved and whether it was feasible |
| `restore_bytes` | execution stage: the size of the cluster in the backup the restore used (pgBackRest's `info.size`, not the repository's), what the restore writes back and so mostly what its duration depends on. Kept so restore times can later be compared across a server's growth; absent when pgBackRest reported none and before v0.35 |
| `objectives` | what was in force: `rpo_seconds`, `rto_seconds`, `availability_slo`, the `availability_window_seconds` and `availability_budget_seconds` it gave (`availability_window_source` is `built-in default` when no level set a window; absent on events recorded before v0.35), `recovery_preference`, `enforcement` and `availability_enforcement` (the effective one: `warn` when none is set, `acknowledge` when it could not be trusted; absent before v0.35), each with the level it came from (`*_source`: `database`, `environment:<name>`, `default`), the `environment`, any config `problems` and the `config_digest` of the `infrastructure.json` they were read from |
| `options[]` | the courses of action in front of the stage: `name`, `chosen`, the measured loss (`loss_seconds`, `loss_bytes`, `loss_basis`, `loss_upper_bound`, `loss_as_of`, `loss_unmeasured` and for an LSN target `loss_at_least_seconds` with the `loss_at_least_basis` it rests on), the `verdict` against the `rpo` and the `gate` it demands and for the downtime budget `budget_verdict`, `budget_verdict_detail`, `budget_gate` and `budget_remaining_seconds` (negative when overspent; absent on a record from before v0.35), `budget_duration_seconds` with its `budget_duration_basis` (`history_p90`, the p90 of this server's past restores, from ten of them; `history_longest`, the longest of three to nine, too few for a p90; or `declared_rto`, an upper bound; records from before this say `history`, which meant the p90) and the recovery-time estimate the plan or restore saw: `estimate_status` (`estimated`, `insufficient_history`, `no_history` or `unavailable`) and when estimated `estimate_samples`, `estimate_p50_seconds`, `estimate_p90_seconds` (only from ten samples), `estimate_max_seconds` (the longest), `estimate_vs_rto` and `estimate_over_rto` and the transactions the restore would discard, counted from the WAL: `loss_commits_status` (`measured` or `unavailable`; absent when no attempt was made and before v0.35), `loss_commits`, `loss_commits_at_least` (a lower bound) and `loss_commits_reason` (why there is none) |
| `approval` | what the approval carried: `approved_by`, `acknowledged_data_loss`, `allowed_stop_serving`, `acknowledged_breach` and `breaches`, the objectives (`rpo`, `availability_budget`) that stood in the way of the restore, so that one acknowledgement is not taken to cover a breach it did not name |

**A decision that could not be written.** Recording is best-effort at runtime, like every other tool's audit write
(governed modes require auditing to be *configured*; they do not hold a tool for each write). A restore is not held
up if its decision cannot be recorded, but it is not allowed to look as though it were on record: the failure is
logged at error level (`recovery decision NOT recorded in the audit trail`) and the plan and the restore result
carry a `decision_unrecorded` field saying that the decision is not in the audit trail and why, which the model
reading the result can see. The same failure at the gateway (the gate and outcome stages) is logged at error level.

`target` and `reason` are passed through a redaction before the event is built, for every emitter: the target is
often a run's own connection string, which carries the real password and a reason can quote one. Passwords in
`key=value` and URL forms are replaced with `***` and the rest is kept.

What an approval did **not** acknowledge is recorded as absent, not omitted from the story: the `execution` event
states what the restore was given. The configuration itself is not kept, only its digest and the resolved values,
so a later edit to `infrastructure.json` does not rewrite what applied to a decision already made.

```bash
# Every recovery decision, newest first
curl "http://localhost:1199/v1/events?event_type=recovery_decision"
# One incident's: the triage run's gate and the agent's stages by their traces
curl "http://localhost:1199/v1/events?event_type=recovery_decision&trace_id=plr_a3f7c1b2"
```

The same events are read back in three places: the `recovery_decisions` list of the incident narrative
(`GET /api/v1/incidents/{runID}`, shown by `vault incidents <run>`), the `recovery_decision` and
`recovery_verdict` fields of a journey summary ([JOURNEYS.md](JOURNEYS.md)) and the RECOVERY DECISION block of
`vault journey --detail`.

---

## 5. Action Classification

| Class | Policy pre-check | Post-execution blast-radius check | Typical tools |
|-------|-----------------|----------------------------------|---------------|
| `read` | Optional | No | `get_pods`, `run_sql` (SELECT), `get_active_connections` |
| `write` | Yes | Yes (`max_rows_affected`) | `cancel_query`, `create_incident_bundle` |
| `destructive` | Yes (may require approval) | Yes (`max_rows_affected`, `max_pods_affected`) | `terminate_connection`, `delete_pod`, `restart_deployment`, `scale_deployment` |

---

## 6. auditd API Reference

Base URL: `http://localhost:1199` (default). All paths are under `/v1/`.

### 6.1 Audit events

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/v1/events` | Record a new audit event (called by agents) |
| `POST` | `/v1/events/{eventID}/outcome` | Attach an outcome to an existing event |
| `GET` | `/v1/events` | Query events with filters (see below) |
| `GET` | `/v1/events/{eventID}` | Retrieve a single event by ID |
| `GET` | `/v1/verify` | Verify hash chain integrity: the state, every problem found and which forks are acknowledged |
| `POST` | `/v1/verify/acknowledge` | Accept the forks in the chain that nobody has accepted, with a reason (`admin` role; [§10.5](#105-acknowledging-a-fork)) |
| `POST` | `/v1/postmortem/closures` | Record a closure of an incident's postmortem follow-up (`run_id`, `kind` `policy` or `accepted`, `reason`, optional `owner` and `ref`). Any named, authenticated person; made in the caller's name, never one given in the body; the run must be an incident's entry run |
| `GET` | `/v1/postmortem/closures` | The closures on record, oldest first, optionally `?run_id=`. A later closure supersedes an earlier one; the earlier stays |

### 6.2 Journey summaries

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/journeys` | List journey summaries (one per trace_id); see [JOURNEYS.md](JOURNEYS.md) |

### 6.3 Approvals

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/v1/approvals` | Create an approval request (called by agent) |
| `GET` | `/v1/approvals` | List all approval requests |
| `GET` | `/v1/approvals/pending` | List only pending requests |
| `GET` | `/v1/approvals/{id}` | Retrieve a specific approval |
| `GET` | `/v1/approvals/{id}/wait` | Long-poll until decision (used by agent) |
| `POST` | `/v1/approvals/{id}/approve` | Approve a request |
| `POST` | `/v1/approvals/{id}/deny` | Deny a request |
| `POST` | `/v1/approvals/{id}/cancel` | Cancel a pending request |

### 6.4 Governance

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/v1/governance/info` | Audit stats, backend, chain validity |
| `GET` | `/v1/governance/policies` | Policy summary (requires policy engine) |
| `GET` | `/v1/governance/explain` | Hypothetical policy check (requires policy engine) |
| `POST` | `/v1/governance/check` | Evaluate + record a policy decision atomically |

### 6.5 Fleet jobs

Fleet job records live in three additive tables alongside the main audit event
chain. They are written by `fleet-runner` via the gateway; the audit event
chain records the individual tool calls as normal `gateway_request` events.

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/v1/fleet/jobs` | Register a new fleet job |
| `GET` | `/v1/fleet/jobs` | List fleet jobs (filterable by status, submitted_by) |
| `GET` | `/v1/fleet/jobs/{jobID}` | Get a fleet job record |
| `PATCH` | `/v1/fleet/jobs/{jobID}` | Update fleet job status |
| `POST` | `/v1/fleet/jobs/{jobID}/servers` | Add a server record to a job |
| `PATCH` | `/v1/fleet/jobs/{jobID}/servers/{serverName}` | Update per-server status and output |
| `GET` | `/v1/fleet/jobs/{jobID}/servers` | List all per-server records for a job |
| `POST` | `/v1/fleet/jobs/{jobID}/servers/{serverName}/steps` | Add a step record |
| `PATCH` | `/v1/fleet/jobs/{jobID}/servers/{serverName}/steps/{stepIndex}` | Update step status |
| `GET` | `/v1/fleet/jobs/{jobID}/servers/{serverName}/steps` | List per-step records |
| `POST` | `/v1/fleet/jobs/{jobID}/approval` | Create an approval request for a fleet job |
| `GET` | `/v1/fleet/jobs/{jobID}/approval/{approvalID}` | Poll approval status |

**Fleet job status values:** `pending` → `running` → `success` / `failed` / `cancelled`

**Per-server status values:** `pending` → `running` → `success` / `failed` / `partial`
(`partial` means some steps failed with `on_failure: continue` but no stop-failure occurred)

**Per-step status values:** `pending` → `success` / `failed`

Fleet job records are **not** part of the audit event hash chain — they are
operational records managed separately. The tool calls themselves (the actual
work) appear as `gateway_request` audit events with `purpose=fleet_rollout`,
`purpose_note=job_id=<id> server=<name> stage=<stage>` and the fleet-runner's
service account as the principal. This lets you correlate fleet job activity in
the standard audit trail:

```bash
# All tool calls from a specific fleet job
curl -s 'http://localhost:1199/v1/events?event_type=gateway_request' | \
  jq '[.[] | select(.purpose_note | contains("job_id=flj_4dd009b7"))]'

# All fleet_rollout activity (any job)
curl -s 'http://localhost:1199/v1/journeys?purpose=fleet_rollout' | jq .
```

### 6.6 Rollbacks

Rollback records track compensating operations initiated against prior mutation events. See [ROLLBACK.md](ROLLBACK.md) for the full feature description.

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/v1/rollbacks` | Initiate a rollback for an event (`dry_run: true` for plan-only) |
| `GET` | `/v1/rollbacks` | List rollback records |
| `GET` | `/v1/rollbacks/{rollbackID}` | Get a rollback record and its derived plan |
| `POST` | `/v1/rollbacks/{rollbackID}/cancel` | Cancel a pending rollback |
| `POST` | `/v1/events/{eventID}/rollback-plan` | Derive a rollback plan without executing (read-only) |
| `POST` | `/v1/fleet/jobs/{jobID}/rollback` | Initiate a fleet-level rollback |
| `GET` | `/v1/fleet/jobs/{jobID}/rollback` | Get fleet rollback status |

**Rollback status values:** `pending_approval` → `executing` → `success` / `failed` / `cancelled`

Query rollback activity:
```bash
# List all rollbacks
curl http://localhost:1199/v1/rollbacks | jq .

# Derive a plan without executing
curl -X POST http://localhost:1199/v1/events/tool_abc12345/rollback-plan | jq .

# Initiate a rollback (dry-run first)
curl -X POST http://localhost:1199/v1/rollbacks \
  -H "Content-Type: application/json" \
  -d '{"original_event_id": "tool_abc12345", "dry_run": true}'

# All audit events for a rollback operation
curl "http://localhost:1199/v1/events?trace_id=tr_rbk_a1b2c3d4"
```

### 6.7 Health and Readiness

| Method | Endpoint | Description |
|--------|----------|-------------|
| `GET` | `/health` | Liveness: returns `{"status":"ok"}` unconditionally once the process is up. No dependency checks. |
| `GET` | `/ready` | Readiness: pings the real database and confirms the schema is actually loaded. `503` with a `reason` field if either check fails. |

These answer different questions and the difference is deliberate, not redundant. `/health` is
intentionally dependency-free — a K8s liveness-probe failure restarts the process and
restarting does nothing to fix a broken database, so liveness has to stay simple enough to never
itself be the thing that's broken. `/ready` is where a real check belongs instead: a live
`PingContext` against the database, then a query against the most foundational table
(`audit_events`) to confirm schema creation actually ran — a successful ping alone only proves
the connection works, not that the schema is loaded.

This distinction isn't theoretical: it closed a real incident. auditd's own process once stayed
up — `/health` kept returning 200 — while its Postgres volume had been recreated empty out from
under it; every real query failed with `relation "audit_events" does not exist` until the process
was manually restarted. A liveness probe alone would never have caught this (the process hadn't
crashed); `/ready` would have failed immediately and routed traffic away from the broken replica.
The Helm chart wires both accordingly —
[`livenessProbe` → `/health`, `readinessProbe` → `/ready`](../deploy/helm/helpdesk/templates/auditd.yaml) —
so this isn't just documented, it's load-bearing in the actual deployment.

### 6.8 Approval Sessions

Approval sessions are time-bounded pre-authorisation tokens for agent-mode playbook runs. An operator creates a session before a maintenance window and passes the session ID to the playbook run request. The gateway validates the session before proxying any write or destructive tool call.

| Method | Endpoint | Description |
|--------|----------|-------------|
| `POST` | `/v1/approval/sessions` | Create a new approval session |
| `GET` | `/v1/approval/sessions/{sessionID}` | Retrieve a session by ID |
| `DELETE` | `/v1/approval/sessions/{sessionID}` | Revoke a session immediately |

#### POST /v1/approval/sessions

Request body:

| Field | Required | Description |
|---|---|---|
| `granted_by` | yes | Identity of the operator granting the session |
| `expires_in_secs` | yes | Session lifetime in seconds (must be > 0) |
| `allowed_classes` | yes | Action classes the session covers: `"write"`, `"destructive"`, `"escalation"` or any combination |
| `scope` | no | Informational label (e.g. a playbook series ID or maintenance window name). Stored for audit purposes, not enforced. |

```bash
curl -s -X POST http://localhost:1199/v1/approval/sessions \
  -H "Content-Type: application/json" \
  -d '{
    "granted_by":      "alice@example.com",
    "expires_in_secs": 1800,
    "allowed_classes": ["write", "destructive"],
    "scope":           "pbs_db_restart_triage"
  }'
```

Response `201 Created`:

```json
{
  "session_id": "aps_3f7a2b1c",
  "expires_at": "2026-04-29T22:30:00Z"
}
```

#### GET /v1/approval/sessions/{sessionID}

Returns the full session object. Returns `404` if not found.

```json
{
  "session_id":      "aps_3f7a2b1c",
  "granted_by":      "alice@example.com",
  "granted_at":      "2026-04-29T20:30:00Z",
  "expires_at":      "2026-04-29T22:30:00Z",
  "allowed_classes": ["write", "destructive"],
  "scope":           "pbs_db_restart_triage",
  "revoked":         false
}
```

#### DELETE /v1/approval/sessions/{sessionID}

Revokes the session immediately. Returns `204 No Content`. Returns `404` if not found. The session record remains readable via `GET` with `"revoked": true`.

#### ApprovalSession object

| Field | Type | Description |
|---|---|---|
| `session_id` | string | Unique identifier (`aps_` prefix) |
| `granted_by` | string | Operator who created the session |
| `granted_at` | RFC3339 | When the session was created |
| `expires_at` | RFC3339 | When the session expires |
| `allowed_classes` | []string | Action classes covered: `"write"`, `"destructive"` and/or `"escalation"` |
| `scope` | string | Informational label; empty when not provided |
| `revoked` | bool | `true` if the session was explicitly revoked before expiry |

A session is considered valid when: `revoked=false`, `expires_at` is in the future and the tool's action class is in `allowed_classes`. The gateway enforces all three conditions on every proxied call. The `"escalation"` class covers automatic cross-agent chaining — include it when the session should permit the gateway to chain a second agent (e.g. `pbs_sysadmin_host_triage`) without a separate operator call.

See [Approval modes](PLAYBOOKS.md#approval-modes) in the Playbook docs for the full usage guide.

---

## 7. Event Query Filters

`GET /v1/events` accepts the following query parameters:

| Parameter | Type | Description |
|-----------|------|-------------|
| `session_id` | string | Filter by agent session ID |
| `trace_id` | string | Filter by exact trace ID |
| `trace_id_prefix` | string | Filter by trace ID prefix (e.g. `tr_`, `dt_`) |
| `event_type` | string | `delegation_decision`, `gateway_request`, `tool_execution`, `policy_decision`, `agent_reasoning`, `delegation_verification`, `governance_violation`, `rollback_initiated`, `rollback_executed`, `rollback_verified` |
| `agent` | string | Filter by agent name |
| `action_class` | string | `read`, `write` or `destructive` |
| `tool_name` | string | Filter by tool name (e.g. `terminate_connection`) |
| `outcome_status` | string | Filter by outcome (e.g. `success`, `error`, `denied`) |
| `origin` | string | Filter by dispatch path: `direct_tool`, `agent` or `gateway` (see [§4.5](#45-origin-values)) |
| `since` | RFC3339 | Only events at or after this timestamp |
| `limit` | int | Maximum events to return (default: 100) |

```bash
# All events for a specific user request
curl "http://localhost:1199/v1/events?trace_id=tr_7c2a1b9e"

# Recent policy denials
curl "http://localhost:1199/v1/events?event_type=policy_decision&since=2026-03-01T00:00:00Z"

# All destructive tool calls from the database agent
curl "http://localhost:1199/v1/events?agent=postgres_database_agent&action_class=destructive"

# All delegation verifications — reveals mismatches (LLM fabrication incidents)
curl "http://localhost:1199/v1/events?event_type=delegation_verification"

# Verify chain integrity
curl "http://localhost:1199/v1/verify" | jq
```

---

## 8. Starting auditd

```bash
# Minimal — SQLite, default listen :1199
go run ./cmd/auditd/ -db /var/lib/helpdesk/audit.db

# With approval notifications via Slack
HELPDESK_APPROVAL_WEBHOOK=https://hooks.slack.com/services/... \
  go run ./cmd/auditd/ -db /var/lib/helpdesk/audit.db

# With email approval notifications
go run ./cmd/auditd/ \
  -db /var/lib/helpdesk/audit.db \
  -smtp-host mail.example.com \
  -email-from helpdesk@example.com \
  -email-to ops@example.com \
  -approval-base-url http://auditd.internal:1199
```

### 8.1 auditd environment variables

| Variable | Default | Description |
|----------|---------|-------------|
| `HELPDESK_AUDIT_ADDR` | `:1199` | HTTP listen address |
| `HELPDESK_AUDIT_DB` | `audit.db` | SQLite database file path (or postgres:// DSN) |
| `HELPDESK_AUDIT_SOCKET` | `/tmp/helpdesk-audit.sock` | Unix socket for real-time notifications |
| `HELPDESK_APPROVAL_WEBHOOK` | — | Slack/webhook URL for approval notifications |
| `HELPDESK_APPROVAL_BASE_URL` | — | Base URL embedded in approve/deny email links |
| `HELPDESK_EMAIL_FROM` | — | Sender address for approval emails |
| `HELPDESK_EMAIL_TO` | — | Comma-separated approval email recipients |
| `SMTP_HOST` | — | SMTP server for approval emails |
| `SMTP_PORT` | `587` | SMTP port |
| `SMTP_USER` | — | SMTP username |
| `SMTP_PASSWORD` | — | SMTP password |

### 8.2 Postgres backend

**Before anything else**: auditd's own storage — SQLite or Postgres — must
never live on the same server as a target database this deployment monitors
or remediates. If a target database outage takes auditd down with it, the
system loses the ability to detect that outage and guide recovery from it —
exactly the scenario the backup/restore detection work exists to
help with (see [BACKUP.md](BACKUP.md)). This applies whether auditd runs on
SQLite or Postgres; it's just easier to violate by accident when both happen
to be Postgres instances that look interchangeable at a glance.

SQLite is the default and remains fully supported — a single-writer
embedded database with no separate service to run, appropriate for most
deployments. Postgres is a supported alternative for deployments that need
more concurrent-write headroom or want auditd's storage on the same
managed-database infrastructure as the rest of their stack, backed by a
dedicated Postgres instance of its own.

To use it, set `HELPDESK_AUDIT_DB` (or auditd's `-db` flag) to a
`postgres://` or `postgresql://` DSN instead of a file path — `internal/audit.NewStore`
detects the backend from the DSN prefix automatically, no separate flag
needed:

```bash
HELPDESK_AUDIT_DB="postgres://user:pass@auditd-db.internal:5432/auditd?sslmode=require" \
  go run ./cmd/auditd/
```

For a stack running on a developer's machine, `make dev-auditd-up` starts a Postgres for it (port 15440, its own
Compose project and volume, `testing/docker/docker-compose.dev-auditd.yaml`) and prints the DSN to use. Keep it apart
from the test infrastructure: the `postgres-auditd` service on 15434 in `testing/docker/docker-compose.yaml` is
disposable and `make integration*` and `make faulttest*` end with `down -v` over it, which deletes the volume under a
running auditd (the next queries fail with `relation "audit_events" does not exist` until auditd is restarted and
then the history is gone). `make dev-auditd-down` stops the dev database and keeps its data; `make dev-auditd-wipe`
deletes it, after asking.

On Helm, set `governance.auditd.dsnSecret` to a Secret name containing the
DSN (key `dsn` by default, overridable via `governance.auditd.dsnSecretKey`)
instead of setting `HELPDESK_AUDIT_DB` directly:

```bash
kubectl create secret generic helpdesk-auditd-dsn \
  --from-literal=dsn='postgres://user:pass@auditd-db.internal:5432/auditd?sslmode=require'
```

```yaml
governance:
  auditd:
    dsnSecret: helpdesk-auditd-dsn
```

The chart itself doesn't manage a Postgres instance's lifecycle (bring-your-own-database, same
convention used elsewhere in this project) — [`deploy/helm/examples/postgres-auditd.yaml`](../deploy/helm/examples/postgres-auditd.yaml)
is a deployable reference manifest for a dedicated instance if you don't already have one to
point at.

When `dsnSecret` is set, the chart does not create the `audit-data`
PersistentVolumeClaim it otherwise would for SQLite — there's nothing
durable to store locally once the database itself lives on Postgres.

This is validated, not just theoretically wired: every store in
`internal/audit` has a dedicated Postgres-backend integration test
(`testing/integration/*_postgres_test.go`, `make integration`) proving its
schema and migrations are idempotent and that a write survives a fresh
reopen — the exact thing that broke, repeatedly, the first time this backend
was actually exercised against real Postgres during v0.30 development.

### 8.3 Agent environment variables

| Variable | Description |
|----------|-------------|
| `HELPDESK_AUDIT_URL` | URL of the auditd service (e.g. `http://localhost:1199`) |
| `HELPDESK_AUDIT_ENABLED` | Set to `true` to enable audit recording (required in `fix` mode) |

---

## 9. auditor CLI

The `auditor` subscribes to the auditd Unix socket and provides real-time
monitoring, security alerting and chain verification.

```bash
# Alerts only (default) — denials, anomalies, chain breaks
go run ./cmd/auditor/ --socket /tmp/helpdesk-audit.sock

# All events
go run ./cmd/auditor/ --socket /tmp/helpdesk-audit.sock --log-all

# Periodic chain verification against auditd
go run ./cmd/auditor/ \
  --socket /tmp/helpdesk-audit.sock \
  --audit-service http://localhost:1199 \
  --verify-interval 5m

# Verify chain integrity and exit (useful for CI / cron)
go run ./cmd/auditor/ --verify --db /var/lib/helpdesk/audit.db

# Prometheus metrics (auditor)
go run ./cmd/auditor/ --socket /tmp/helpdesk-audit.sock --prometheus :9090
```

> **Gateway metrics:** the gateway exposes its own Prometheus counter at
> `GET http://<gateway>:8080/metrics` — no configuration needed, no auth
> required. It currently publishes:
>
> ```
> gateway_fabrication_mismatches_total{agent, action_class}
> ```
>
> Scrape this endpoint alongside the auditor's `--prometheus` endpoint to
> cover both detection layers.

### 9.1 auditor flags

| Flag | Default | Description |
|------|---------|-------------|
| `--socket PATH` | `audit.sock` | Unix socket from auditd |
| `--log-all` | false | Log all events, not just alerts |
| `--json` | false | Output events as JSON lines |
| `--verify` | false | Verify chain integrity and exit (uses `--db`) |
| `--db PATH` | `audit.db` | Database path for `--verify` mode |
| `--audit-service URL` | — | auditd URL for periodic chain verification |
| `--verify-interval DURATION` | `0` (disabled) | How often to verify chain (e.g. `5m`, `1h`) |
| `--webhook URL` | — | Webhook for alerts (Slack, PagerDuty, etc.) |
| `--webhook-all` | false | Send all events to webhook, not just alerts |
| `--webhook-test` | false | Send a test alert on startup |
| `--incident-webhook URL` | — | URL to POST security incidents for automated response |
| `--max-events-per-minute N` | `0` (disabled) | Alert on high event volume |
| `--allowed-hours-start N` | `-1` (disabled) | Start of allowed hours (0–23) |
| `--allowed-hours-end N` | `-1` (disabled) | End of allowed hours (0–23) |
| `--prometheus ADDR` | — | Expose Prometheus metrics (e.g. `:9090`) |
| `--syslog` | false | Send alerts to syslog (Linux only) |
| `--smtp-host HOST` | — | SMTP server for email alerts |
| `--email-from ADDR` | — | Email sender |
| `--email-to ADDRS` | — | Comma-separated email recipients |
| `--email-test` | false | Send a test email on startup |

### 9.2 Security detection patterns

| Pattern | Trigger | Severity |
|---------|---------|---------|
| Fabrication mismatch | `delegation_verification` event with `mismatch=true` — agent returned success but no matching tool execution appears in the audit trail | CRITICAL → incident webhook |
| High volume | More than `--max-events-per-minute` events in a rolling window | WARNING |
| Off-hours | Events outside `--allowed-hours-start` to `--allowed-hours-end` | WARNING |
| Hash mismatch | Event hash does not match content | CRITICAL → incident webhook |
| Unauthorized destructive | `destructive` action without approved status | WARNING |
| Potential SQL injection | SQL syntax errors in tool output | WARNING |
| Potential command injection | Permission denied / command not found in tool output | WARNING |

---

## 10. Chain Verification

### 10.1 Via API

```bash
curl -s http://localhost:1199/v1/verify | jq
```

```json
{
  "valid": true,
  "state": "valid",
  "total_events": 247,
  "hashed_events": 247,
  "legacy_events": 0,
  "forks": 0,
  "explained_forks": 0,
  "first_event_id": "req_9d5ddf99",
  "last_event_id": "rdc_9adab365",
  "last_hash": "e4321fbf…"
}
```

`valid` is `true` when nothing is wrong that nobody has accounted for. **`state`** says which kind of valid or
invalid it is:

| `state` | `valid` | Meaning |
|---|---|---|
| `valid` | true | Every link and every hash holds |
| `valid_with_explained_forks` | true | The chain forked and an administrator [acknowledged](#105-acknowledging-a-fork) every fork. Nothing else is wrong |
| `fork` | false | Two writers appended from the same tip and nobody has acknowledged it. **Every event is present and every hash is valid: this is not tampering** |
| `broken` | false | A link is missing or a hash does not match: an event was removed or altered. **No checkpoint can explain this** |

Verification reads the whole chain and does not stop at the first problem, so a report says "1 fork, the rest
intact" and not "broken at 6844". `problems` lists each one:

```json
{
  "valid": false,
  "state": "fork",
  "total_events": 8643,
  "forks": 1,
  "explained_forks": 0,
  "broken_at": 6845,
  "error": "event rsn_c9692585 and event pol_07d0efd6 both name b454b9aa07941ecf... as their predecessor: two writers appended from the same tip; both branches are present and every hash is valid",
  "problems": [
    {"kind": "fork", "index": 6845, "event_id": "rsn_c9692585", "sibling_id": "pol_07d0efd6",
     "prev_hash": "b454b9aa07941ecf…", "detail": "…"}
  ]
}
```

(`broken_at` and `error` are the first problem nobody has accounted for, kept for older clients.) `kind` is
`fork`, `broken_link`, `invalid_hash` or `bad_start`.

### 10.2 Via auditor (one-shot)

```bash
go run ./cmd/auditor/ --verify --db /var/lib/helpdesk/audit.db
```

Exit code `0` = chain valid (including one whose only forks were acknowledged); `1` = a fork nobody has
acknowledged, a broken chain or an error. The output says which: a fork prints `FORKED (not tampering)` and how to
accept it, a broken chain prints the tampering warning.

The running service is checked with `faulttest vault chain` (below), which needs only auditd's address:

```bash
faulttest vault chain --audit-url http://localhost:1199 --api-key $KEY
```

### 10.3 Via SQL

```sql
-- Find broken links directly
SELECT
  e1.event_id,
  e1.prev_hash,
  e2.event_hash  AS expected_prev,
  CASE WHEN e1.prev_hash = e2.event_hash THEN 'OK' ELSE 'BROKEN' END AS status
FROM audit_events e1
LEFT JOIN audit_events e2 ON e1.id = e2.id + 1
WHERE e1.id > 1
  AND e1.prev_hash != COALESCE(e2.event_hash, 'genesis')
ORDER BY e1.id;
```

`id` is not contiguous: an insert that fails (a client retrying an event that was already stored, for one) still
consumes an id. Next to a gap this query reports a broken link that is not one. Treat it as a way to look at the
events around a problem `GET /v1/verify` already found, not as the verification.

### 10.4 A fork is not tampering

Each event names the hash of the event before it. A **fork** is two events naming the same predecessor, with both
present: two writers appended from the same tip and did not know of each other. It leaves the chain no longer a
single line, so it does not verify, but nothing was altered or removed, every hash is valid and both branches are
there to read.

A **broken link** is different: an event names a predecessor that is not in the chain, which is what a removed
event or an altered one looks like. Verification tells the two apart because an auditor must be able to: calling a
deployment accident "tampering" costs trust in the log and calling tampering "a fork" costs more.

A fork needs two writers. Before v0.37 two `auditd` instances on one database would produce one (each cached the
chain's tip in memory) and so would a rolling update, which runs the old pod and the new pod at once. Since v0.37
appends are serialised in the database ([§3](#3-hash-chain-integrity)), so a fork can only come from an
`auditd` older than that still writing or from someone writing to the database directly. Finding the second
writer is the part to do: acknowledging a fork does not stop a cause that is still running.

### 10.5 Acknowledging a fork

A fork cannot be repaired without rewriting history, which would defeat a tamper-evident log and it should not be
ignored either, because a chain that "always fails" teaches everyone to stop reading the result. It is
**acknowledged**: an administrator writes one `chain_checkpoint` event, itself part of the chain, naming each fork
(the event that continues the chain, the predecessor both branches name and the event on the other branch), who
accepted it and why.

```bash
faulttest vault chain                                             # state and every problem
faulttest vault chain acknowledge --reason "two auditd pods overlapped in the 2026-12-04 rolling update" \
    --operator root@example.com                                   # needs the admin role
```

or `POST /v1/verify/acknowledge {"reason": "..."}`. Then:

* nothing already recorded is changed: the checkpoint is appended, so the chain after it still links;
* verification then reports `valid_with_explained_forks` and, for each fork, who accepted it, when and why;
* it needs the **admin** role and a **named person** (a service account acting for nobody is refused) and a
  reason; asking twice does nothing the second time;
* it can only explain a **fork** and only one that came *before* the checkpoint in the chain. It cannot excuse a
  missing link or an altered event and a checkpoint cannot be edited afterwards: its content is covered by the
  hash, so changing who or why breaks the chain after it.

What a checkpoint is not: it is attributed and tamper-evident, **not cryptographically signed**. Anyone who can
write to the database can write one, as they could forge anything else that is not keyed; the role check is on the
API.

---

## 11. Tool Result Store

The Tool Result Store is a persistent log of individual tool executions — separate from the hash-chained audit trail. While the audit trail records *that* a tool ran (for tamper evidence), the Tool Result Store retains the full output for trend queries and post-incident triage.

### 11.1 What gets recorded

Fleet-runner writes a result record after every successful step. Direct tool calls through the gateway (`POST /api/v1/db/{tool}`, `POST /api/v1/k8s/{tool}`) also write a record when `HELPDESK_AUDIT_URL` is configured. Write failures are logged but non-fatal — they do not abort the tool call.

### 11.2 Schema

```
tool_results
├── result_id    TEXT  PK    "res_" + uuid[:8]
├── server_name  TEXT        target server
├── tool_name    TEXT        tool name (e.g. "get_vacuum_status")
├── tool_args    TEXT        JSON-encoded tool arguments
├── output       TEXT        raw tool output text
├── trace_id     TEXT        audit trace_id, if available
├── job_id       TEXT        fleet job ID (flj_*), if from fleet-runner
├── recorded_by  TEXT        "fleet-runner" or gateway principal
├── recorded_at  DATETIME    UTC timestamp
└── success      INTEGER     1 = success, 0 = failure
```

Two indexes: `(server_name, tool_name, recorded_at)` for time-series queries and `(job_id)` for job-scoped lookups.

### 11.3 Querying via the gateway

```bash
# Vacuum status trend for prod-db-1 over the past 30 days
curl "http://localhost:8080/api/v1/tool-results?server=prod-db-1&tool=get_vacuum_status&since=30d"

# All tool results from a fleet job
curl "http://localhost:8080/api/v1/tool-results?job_id=flj_abc123"

# Last 50 disk usage checks across any server
curl "http://localhost:8080/api/v1/tool-results?tool=get_disk_usage&limit=50"
```

See [`GET /api/v1/tool-results`](API.md#get-apiv1tool-results) for the full parameter reference.

### 11.4 auditd direct endpoints

The gateway proxy is read-only. Writing results goes directly to auditd (done automatically by fleet-runner).

| Endpoint | Auth | Description |
|---|---|---|
| `POST /v1/tool-results` | service account only | Record a tool result |
| `GET /v1/tool-results` | authenticated | Query with same parameters as the gateway proxy |

---

## 12. Troubleshooting

### 12.1 Events not appearing in auditd

1. Confirm auditd is reachable: `curl http://localhost:1199/health`
2. Confirm `HELPDESK_AUDIT_URL` is set on the agent and `HELPDESK_AUDIT_ENABLED=true`
3. Check auditd logs for HTTP errors from agent connections

### 12.2 auditor not receiving events

1. Confirm `--socket` path matches `HELPDESK_AUDIT_SOCKET` in auditd
2. Check the socket file exists: `ls -la /tmp/helpdesk-audit.sock`
3. The auditor must connect before events are emitted — events are not replayed
   to late subscribers

### 12.3 Chain integrity failure

1. Read `state` in `GET /v1/verify` (or run `faulttest vault chain`) before anything else
2. **`fork`**: two writers appended from the same tip. Nothing was lost or altered. Find the second writer (an
   `auditd` older than v0.37 still running against the same database, an overlapping pod, a process opened on the
   database directly) and stop it, then [acknowledge](#105-acknowledging-a-fork) the fork. See
   [§10.4](#104-a-fork-is-not-tampering)
3. **`broken`**: possible causes are direct database modification (tampering), database corruption or a restore
   from backup that dropped recent events. If tampering is suspected, treat the log as potentially compromised
   and preserve a copy before any remediation. A checkpoint cannot explain this state

### 12.4 Events with empty trace_id

Direct tool calls via `POST /api/v1/db/{tool}` and direct A2A calls to agents
without `trace_id` in message metadata produce events with no `trace_id`. These
appear in `GET /v1/events` but not in `GET /v1/journeys`. See
[JOURNEYS.md — Journey Coverage](JOURNEYS.md#7-journey-coverage) for details.
