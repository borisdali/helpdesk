# aiHelpDesk Incidents

An Incident in aiHelpDesk is more than a failure event. It is a **structured diagnostic trace** — a complete, timestamped record of what was observed, what tools were called, what remediation was attempted and what the outcome was. This structure is what makes an Incident an asset, not just a problem to be closed.

Every Incident, whether it comes from a real production failure or from deliberate fault injection, produces the same artifact. That uniformity is what connects the four core concepts of aiHelpDesk into a self-improving system:

```
  Incident (real or injected)
      │
      ├── contains one or more Faults          → docs/FAULTTEST.md
      │
      ├── leaves an audit trace                → docs/AUDIT.md
      │
      ├── triggers Playbook remediation        → docs/PLAYBOOKS.md
      │
      └── feeds a draft into the Vault         → docs/VAULT.md
```

The [Operational SRE/DBA Flywheel](VAULT.md#the-operational-sredba-flywheel) runs on this structure. Without it, incidents are isolated events. With it, each one makes the next one faster to resolve.

---

## Table of Contents

1. [What an Incident Contains](#what-an-incident-contains)
2. [Two Paths Into the System](#two-paths-into-the-system)
   - [Real Incidents](#real-incidents)
   - [Automatic Bundle Creation (opt-in)](#automatic-bundle-creation-opt-in)
   - [Injected Incidents (faulttest)](#injected-incidents-faulttest)
3. [Faults and Incidents](#faults-and-incidents)
4. [The Audit Trail](#the-audit-trail)
5. [From Incident to Vault: the Full Path](#from-incident-to-vault-the-full-path)
6. [Listing and Retrieving Incidents](#listing-and-retrieving-incidents)
7. [The Incident Receipt: full timeline view](#the-incident-receipt-full-timeline-view)
   - [JOURNEYS: navigating to the audit trail](#journeys-navigating-to-the-audit-trail)
8. [Connection to Other Docs](#connection-to-other-docs)

---

## What an Incident Contains

An Incident is created by the `create_incident_bundle` tool, called either by the Incident agent during a real investigation or by `faulttest` during a controlled injection run.

A bundle is a timestamped `.tar.gz` archive with four optional layers:

| Layer | Contents |
|-------|----------|
| `database/` | PostgreSQL version, connections, locks, replication lag, table stats, settings (via `psql`) |
| `kubernetes/` | Pods, services, endpoints, events, node resource usage (via `kubectl`) |
| `os/` | CPU, memory, disk, running processes, system journal |
| `storage/` | Disk usage, mount points, inode counts |

Not every layer is populated in every Incident. A pure database incident may skip the K8s layer; a DB-down scenario may have an empty `database/` with connection errors recorded. Partial collection is expected and does not prevent the bundle from being created.

Alongside the collected data, the audit trail holds the full reasoning trace: every tool call the agent made, its inputs and outputs, the agent's reasoning and the policy decisions applied. This is the diagnostic trace that makes the Incident useful beyond immediate triage.

---

## Two Paths Into the System

### Real Incidents

When a production failure occurs, the orchestrator or a triggering system ([srebot](../cmd/srebot/README.md), an alerting webhook) asks the incident agent to investigate. The agent calls `create_incident_bundle` when it has enough information to record the investigation:

```json
{
  "tool": "create_incident_bundle",
  "args": {
    "infra_key": "prod-db-1",
    "description": "Connection pool exhausted — PgBouncer restart resolved",
    "connection_string": "host=prod-db-1 port=5432 dbname=app user=helpdesk",
    "outcome": "resolved"
  }
}
```

The `outcome` field is the trigger for the flywheel:

| Value | Effect |
|-------|--------|
| `"resolved"` | Incident closed — Playbook draft synthesised from the winning approach |
| `"escalated"` | Handed off to a human — draft captures diagnostic steps taken before escalation |
| `""` (empty) | Still investigating — no draft generated yet |

When `outcome` is `"resolved"` or `"escalated"` and `HELPDESK_GATEWAY_URL` is configured, the Gateway's `from-trace` endpoint is called automatically. A Playbook draft is synthesised from the audit trail of every tool call made during the investigation and saved to the Vault as an inactive draft. An optional `series_id` arg pins the draft to an existing series (e.g. `"pbs_vacuum_triage"`) so the draft improves that series instead of starting a new one — the same "improvement mode" `faulttest` already uses for its own draft requests below; both callers share one implementation (`agentutil.RequestPlaybookDraft`). The resulting `playbook_id` is also recorded onto the incident's own row (`draft_playbook_id`) when a tracked `incident_id` was supplied, so a later `GET /api/v1/incidents` listing can show draft status without a separate lookup.

Under an enforcing identity provider (`HELPDESK_IDENTITY_PROVIDER=static`), this outgoing call needs its own credential — `HELPDESK_CLIENT_API_KEY` set on the incident agent's own environment (see [ARCHITECTURE.md § 4.4 Agent-specific](ARCHITECTURE.md#44-agent-specific)). Without it, `from-trace` 401s silently: the bundle itself is still created successfully, `draft_playbook_id` just never gets set — found live, v0.29.0.

The bundle result:

```json
{
  "incident_id": "a3f9b2c1",
  "bundle_path": "/incidents/a3f9b2c1.tar.gz",
  "timestamp": "20260427-143022",
  "layers": ["database", "os", "storage"],
  "playbook_draft": "name: Connection Pool Saturation\n...",
  "playbook_id": "pb_a3f9b2c1"
}
```

`playbook_id` is the Vault identifier of the persisted draft. When the Gateway's auditd integration is not configured, the draft is returned inline in `playbook_draft` only.

### Automatic Bundle Creation (opt-in)

As of v0.29, setting `HELPDESK_AUTO_INCIDENT_BUNDLE=true` on the Gateway adds a second way a bundle gets created, alongside the incident agent's own judgment call above: when a triage or remediation playbook run started from a genuine entry point (not a chained escalation hop) and concludes with outcome `resolved`, `escalated` or `transitioned` (a same-domain TRANSITION_TO handoff — e.g. connection-triage → connection-remediate — is just as conclusive a diagnosis as a cross-domain ESCALATE_TO one and is in fact the more common of the two across this codebase's own playbook catalog), the Gateway calls `create_incident_bundle` directly — no manual invocation and no incident-agent decision required.   

`transitioned` is normalized to `escalated` for `create_incident_bundle`'s own `outcome` arg, which only recognizes `resolved`/`escalated` (see above) — otherwise draft synthesis would silently be skipped for every TRANSITION_TO incident. This uses the same direct tool-dispatch mechanism the database, K8s and SysAdmin Agents already use for fleet jobs (`POST /tool/{name}`, bypassing the LLM), not the conversational path shown above — an automated trigger needs `bundle_path` back as real structured JSON, not something parsed out of narration.

The resulting bundle is linked to that run's internal audit-side incident record (a durable per-incident row, keyed to the run's trace) via its `bundle_path`, rather than the legacy `incidents.json` index this doc describes elsewhere — that index is still used for bundles created without this linkage (a human or script invoking the tool directly, with no incident record to link to). When the incident's entry playbook has a series, that series ID is also passed through as `series_id`, so an auto-triggered draft improves the same series the run itself used rather than always cold-starting a new one.

Default for that env var is off. That is, the manually-invoked path above is unaffected either way. Only the database, OS and storage layers are collected automatically (but K8s context isn't yet resolved for this path, so a K8s-relevant incident bundled this way will be missing that layer). Manually calling the tool with `k8s_context` set still works exactly as documented above.

### Source facts

When a bundle is taken with a database connection and linked to an incident (the automatic path always is), the incident agent also reads a few **facts about that database** and records them on the incident as `source_facts`: the PostgreSQL version (e.g. `16.14` and the major a replay must match), the size of the database, the extensions and a short allowlist of settings (memory, connections and WAL: `shared_buffers`, `effective_cache_size`, `work_mem`, `max_connections`, `max_wal_size`, `wal_level`, `block_size` and a few more). They are read by **one query that asks for exactly these**, never parsed from the bundle's text files, which can hold query text. The allowlist holds nothing that can carry a credential, a host name or a path and it is not configurable yet. The same query reads a clone, so a source and a clone are compared like for like. `bundle_sha256` ties the facts to the bundle file they were taken with. A facts failure (the query could not run) is listed in the bundle's errors and the bundle is still made.

The facts are the *source's* side of "is this clone like the original": see `vault capture fidelity` ([VAULT.md](VAULT.md#vault-capture)). They are as of the moment the bundle was taken, which for the automatic path is the failing state. CPU, memory and disk of the host are not among them: PostgreSQL does not expose them and the bundle's OS and storage layers describe the incident agent's own machine.

**The facts travel inside the bundle**   
A bundle exists so that it can be sent to someone who cannot reach the database, so the same facts are also written into the tarball as `facts/source_facts.json`. The manifest (`bundle_format: 2`) lists every machine-readable file in `structured`, each with its `kind`, `schema_version` and a SHA-256 digest of the file. **Those files are the only part of a bundle a program is meant to read.** The text layers are for a person and can hold query text, so nothing parses them. A reader checks each digest and takes from the file only what its schema allows. The digest shows the file arrived as written; it does not show the facts are true. The bundle's own digest cannot be inside the bundle, so it is kept on the incident record (`bundle_sha256`) and not in the file.

The manifest also says `host_layers_scope: incident_agent_machine`: the `os` and `storage` layers are read on the machine the incident agent runs on, which is the database's host only when they are the same machine. Do not read them as the database's host.

### Injected Incidents (faulttest)

A controlled fault injection run produces the same structured artifact through a different path. `faulttest` injects a known Fault, which is a specific, reproducible failure mode. Injecting a fault sends a diagnostic prompt to the agent, scores the response and optionally triggers the linked Playbook to verify recovery.

When remediation succeeds, faulttest calls the same `from-trace` endpoint and saves a draft to the Vault:

```
[PASS] Max connections (db-max-connections) — score: 91%
       Remediation: RECOVERED in 4.2s
       Vault: draft saved → pb_faulttest_a1b2c3
```

The critical point: **From the Vault's perspective, a *real* Incident and an *injected* Incident look identical**   

Both produce a draft, both go through the same human review gate before activation and neither is treated as more or less trustworthy by draft synthesis or activation. That is, the Vault accumulates both equally. As of v0.29 they are no longer *indistinguishable* from the "operational knowledge that compounds" perspective, though: every Incident is tagged `origin: "real"` or `origin: "faulttest"` on its own incidents-table row, queryable via `GET /api/v1/incidents?origin=real` or `vault incidents --origin real` (see [Listing and Retrieving Incidents](#listing-and-retrieving-incidents) below). That filter narrows the query itself, so it's a real signal for a report or a dashboard, without changing how the Vault treats the resulting draft.

See also the [Life of an Incident](PLAYBOOKS.md#life-of-an-incident) for a concrete example of this path.

---

## Faults and Incidents

A Fault is a specific, named failure mode. An Incident may contain one or more Faults.

In fault injection testing, each Fault is a discrete catalog entry with an injection script, a teardown script, expected diagnostic keywords, expected tool calls and optionally a linked Playbook for remediation. The catalog ships with built-in Faults covering the most common PostgreSQL failure modes; operators can extend it with custom entries for their environment.

In real Incidents, Faults are not pre-declared — the agent discovers them during investigation. A single Incident might surface connection exhaustion caused by a misconfigured application connection pool combined with a runaway query holding locks. The audit trace captures both.

The relationship:

```
Fault Catalog (testing/catalog/failures.yaml)
    │
    ├── db-max-connections      ──► injected → Incident → diagnosis scored → Playbook triggered
    ├── db-lock-contention      ──► injected → Incident → diagnosis scored → Playbook triggered
    ├── db-replication-lag      ──► injected → Incident → diagnosis scored → Playbook triggered
    └── ...
                                            ↕ same Vault entry point
Real production events
    └── connection pool saturated, novel cause  ──► Incident → Playbook draft → Vault
```

See [FAULTTEST.md](FAULTTEST.md) for the full catalog, injection mechanics, scoring and remediation mode.

---

## The Audit Trail

Every tool call made during an Incident investigation — whether by a human-triggered session, the orchestrator, a fleet runner job or faulttest — is recorded in the audit trail with:

- Tool name, inputs and result summary
- Agent identity and session trace ID
- Timestamp and duration
- Policy decision (allowed / denied / approval required)
- Reasoning confidence score

This trail is the raw material for Playbook synthesis. It is also the compliance record for governed deployments — proof of what the agent did, under what policy, authorised by whom.

```bash
# View the trace for a specific incident
curl -s "http://localhost:1199/v1/events?trace_id=tr_a3f9b2c1&limit=50" \
  | jq '.events[] | {tool: .tool_name, result: .result_summary, policy: .policy_decision}'
```

See [AUDIT.md](AUDIT.md) for the full event schema, query API and retention configuration.

### Running the incident agent against a governed auditd

The incident agent needs its own credential to *write* to auditd — separate from
`HELPDESK_AUDIT_URL` (which just points at where auditd is). Once auditd enforces
identity (`HELPDESK_IDENTITY_PROVIDER=static` or similar), every write the incident
agent makes — recording tool-execution events, patching an incident's `bundle_path`
after `create_incident_bundle` runs — needs `HELPDESK_AUDIT_API_KEY` set or every one
of those calls fails with `401: authentication required`, silently in the incident
agent's own log rather than surfacing as a hard error anywhere else. `users.example.yaml`
already ships a ready-made credential for exactly this:

```bash
HELPDESK_AUDIT_ENABLED=true \
HELPDESK_AUDIT_URL=http://localhost:1199 \
HELPDESK_AUDIT_API_KEY=incident-agent-api-key \
  go run ./agents/incident/
```

(`docs/ARCHITECTURE.md`'s own multi-terminal quickstart deliberately starts every
agent with no governance env vars at all — it's the simplest possible path, not a
governance-enabled one. This section is the one to follow once auditd enforces auth.)

**Policy enforcement** (`HELPDESK_POLICY_ENABLED`/`HELPDESK_POLICY_FILE`) gates
`create_incident_bundle` — this agent's one `ActionWrite`-classified tool — the same
way it gates a write tool on any other agent: operating mode, tag-based rules and
blast-radius bounds all apply before a bundle is created. The check uses `"incident"`
as its policy resource type and the call's `infra_key` (or `"unknown"` when omitted)
as the resource name.

---

## From Incident to Vault: the Full Path

```
  ┌─────────────────────────────────────────────────────────────────────┐
  │                                                                     │
  │   Incident occurs (real or injected)                                │
  │        │                                                            │
  │        ▼                                                            │
  │   Entry playbook run starts                                         │
  │   → incidents-table row created: origin=real|faulttest              │
  │        │                                                            │
  │        ▼                                                            │
  │   Agent investigates — tool calls recorded in audit trail           │
  │   (see PLAYBOOKS.md § Life of an Incident for the gate/approval     │
  │    mechanics inside this step, worked end-to-end)                   │
  │        │                                                            │
  │        ▼                                                            │
  │   Run concludes: resolved / escalated / transitioned                │
  │   → status + resolved_at closed out; root-cause attribution         │
  │     classified — both written onto the same incidents row           │
  │        │                                                            │
  │        ▼                                                            │
  │   create_incident_bundle(outcome="resolved")                        │
  │   — manual call or automatic via HELPDESK_AUTO_INCIDENT_BUNDLE      │
  │        │                                                            │
  │        ├── Bundle saved (.tar.gz, database/k8s/os/storage layers)   │
  │        │   → bundle_path recorded onto the incidents row            │
  │        │                                                            │
  │        └── from-trace called automatically                          │
  │                  │                                                  │
  │                  ▼                                                  │
  │            Playbook draft synthesised from audit trace              │
  │            saved to Vault as source=generated, is_active=false      │
  │            → draft_playbook_id recorded onto the incidents row      │
  │                  │                                                  │
  │                  ▼                                                  │
  │            Human reviews draft                                      │
  │            (vault list, vault status, API)                          │
  │                  │                                                  │
  │                  ▼                                                  │
  │            Operator activates → Library improves                    │
  │                  │                                                  │
  │                  └──────────────────────────────────► next Incident │
  │                                                       handled faster│
  └─────────────────────────────────────────────────────────────────────┘
```

Every stage from "Entry playbook run starts" onward writes onto the *same* durable incidents-table row (`origin`/`status`/`attribution`/`bundle_path`/`draft_playbook_id`) — not a flat file and not reconstructed after the fact. See [Listing and Retrieving Incidents](#listing-and-retrieving-incidents) for how to query it and [The Incident Receipt](#the-incident-receipt-full-timeline-view) for how it renders inline on a single incident's full timeline.

---

## Listing and Retrieving Incidents

```bash
# List all incidents via the Gateway — reads the v0.29 incidents table
# (real HTTP API query, not the legacy flat-file listing below)
curl -s http://localhost:8080/api/v1/incidents \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .

# Narrow to real (non-faulttest) incidents only
curl -s "http://localhost:8080/api/v1/incidents?origin=real" \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .

# Narrow to resolved incidents with a specific root-cause attribution
curl -s "http://localhost:8080/api/v1/incidents?status=resolved&attribution=connection_pool_saturation" \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .

# Fetch one incident's timeline — includes an incident_record field with
# origin/status/attribution/bundle_path/draft_playbook_id, when a row exists
# for that run (see The Incident Receipt below for the rendered CLI view)
curl -s http://localhost:8080/api/v1/incidents/plr_264f28fc \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .incident_record

# The same timeline carries recovery_decisions when the incident involved a
# recovery decision (a point-in-time restore): the plan(s) shown, the gate
# approval or denial and what the restore decided, oldest first. See AUDIT.md §4.6.
curl -s http://localhost:8080/api/v1/incidents/plr_264f28fc \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .recovery_decisions

# Create an incident bundle directly via the Gateway
curl -s -X POST http://localhost:8080/api/v1/incidents \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "description": "High connection count on prod-db-1",
    "connection_string": "host=prod-db-1 port=5432 dbname=app user=helpdesk",
    "infra_key": "prod-db-1",
    "outcome": "resolved"
  }'
```

Each incident also records which database it is about: `target_key`, the `db_servers` key in `infrastructure.json` and `target_input`, the target exactly as the run was started with (key, alias or connection string, credentials masked). The key is resolved once, when the incident is created, by `infra.ResolveTarget`, the same rules the agents use (key, then host and port together, then container name, then display name); a bare port that two servers share is refused rather than guessed. When nothing resolves to exactly one database, `target_key` is empty and `target_input` says what was sent, so the incident can be found and is never attributed to a database it may not be about. Incidents recorded before v0.35 have no key. `?target_key=` lists one database's incidents.

The listing also takes three options the [availability ledger](OBJECTIVES.md#53-the-availability-ledger) reads: `?unattributed=true` (only incidents with no `target_key`), `?since=<RFC3339>` (only incidents still open or resolved at or after that time, so one that began before the window but ran into it is kept) and `?include=series` (each incident also carries `series_ids`, the playbook series of every run it spanned). The response says `"truncated": true` when the page is full, so a caller that sums incidents knows it may have left some out.

`?origin=`/`?status=`/`?attribution=`/`?series_id=`/`?target_key=` filter the query itself (proxied straight through to auditd's `GET /v1/incidents`), rather than returning everything for the caller to filter client-side. `vault incidents` (the CLI) exposes the same three as `--origin`/`--status`/`--attribution` flags on its no-argument (all-incidents) listing — e.g. `vault incidents --origin real --status open` — narrowing the same query rather than filtering the already-fetched rows client-side.

Bundles themselves are still stored in `HELPDESK_INCIDENT_DIR` (default: current directory for host deployments, `/data/incidents` in Docker/K8s) and the incident agent's own `list_incidents` tool (called directly, bypassing the Gateway) still reads only the legacy `incidents.json` flat-file index of bundles physically on disk — a different, narrower concern than the incidents table above (every bundle ever created vs. every tracked incident, whether or not it has a bundle yet).

---

## The Incident Receipt: full timeline view

Every playbook-driven incident — real or injected — is assigned a `plr_*` run ID by the Gateway at the moment the triage playbook is triggered. This ID is the stable handle for everything that follows: gate approval, remediation, operator feedback and evaluation scores.

Pass a `plr_*` run ID to `faulttest vault incidents` to retrieve the complete incident timeline in one view:

```bash
faulttest vault incidents plr_264f28fc \
  --gateway http://gateway:8080 --api-key $HELPDESK_CLIENT_API_KEY
```

Or fetch the raw JSON directly:

```bash
curl -s http://gateway:8080/api/v1/incidents/plr_264f28fc \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" | jq .
```

### Running against a Helm-deployed installation (no local build)

Both commands above assume `faulttest` is already built locally. If you're inspecting a Helm-deployed installation and don't have (or don't want) a local Go toolchain, run `vault incidents` from the release image itself as a one-shot pod — no source checkout needed. `faulttest` ships in the same image as the agents (see `Dockerfile`, `BIN_PKGS` in the `Makefile`):

```bash
GWKEY=$(kubectl -n helpdesk-system get secret gateway-api-key -o jsonpath='{.data.api-key}' | base64 -d)

kubectl run vault-incidents \
  --image=ghcr.io/borisdali/helpdesk:v0.23.0-1b42561 \
  --image-pull-policy=Never \
  --restart=Never \
  --namespace=helpdesk-system \
  --env="HELPDESK_CLIENT_API_KEY=$GWKEY" \
  --attach --rm -i \
  -- faulttest vault incidents plr_264f28fc --gateway http://helpdesk-gateway:8080
```

Notes:

- **Image tag must match what's actually loaded on the node** — `--image-pull-policy=Never` fails with `ErrImageNeverPull` against a tag that isn't present locally (e.g. minikube's `image load` cache). Check with `minikube image ls | grep helpdesk` (or the equivalent for your cluster) rather than assuming a bare version tag like `v0.23.0` is what's loaded; it's commonly the full build tag (`v0.23.0-<short-sha>`).
- **`--env` instead of an `--api-key` flag** — `faulttest`'s `--api-key` flag already falls back to `HELPDESK_CLIENT_API_KEY` from the environment (`os.Getenv` default in `testing/cmd/faulttest/vault.go`), so setting it via `--env` on the pod is enough; no need to pass `--api-key` explicitly. `--gateway` has no such fallback and must always be passed as a flag.
- **`--attach --rm -i`** — `kubectl run --restart=Never` without `-i`/`--attach` creates the pod and returns immediately without streaming output; you'd otherwise have to separately `kubectl logs` it. `--rm` deletes the pod automatically once the command exits, so nothing lingers as `Completed`.
- The Gateway's own client-facing key is the `gateway-api-key` Secret in the same namespace (see the `HELPDESK_CLIENT_API_KEY` env var on the `helpdesk-gateway` Deployment) — same key `GET /api/v1/incidents/{runID}` and the raw `curl` example above require via `Authorization: Bearer`.

The response assembles triage, gate, remediation, evaluation scores and all operator feedback into a single chronological view:

```
════════════════════════════════════════════════════════════
INCIDENT plr_264f28fc
Started: 2026-06-26 00:20 UTC   Duration: 187s
Origin: real   Status: resolved
Attribution: connection_pool_saturation
Bundle: /incidents/a3f9b2c1.tar.gz
Draft playbook: pb_generated_264f28fc

── TRIAGE
Playbook:  pbs_connection_triage
Findings:  Connection pool saturation at 108/100 (108%) with 96 idle connections

Hypotheses:
  [PRIMARY  95%] Application connection pool saturation
                 Evidence: "total_connections=108 exceeds max_connections=100;
                            idle=96 waiting on ClientRead"
  [REJECTED  5%] Long-running transaction preventing connection cleanup
                 Rejected: get_blocking_queries returned no blocking queries

── GATE
Decision:  approved by boris@borisdali.com  at 00:22 UTC
Feedback:
  remediation at gate:  ✓ correct (plan looks appropriate)
  triage at gate:       ✓ correct

── REMEDIATION
Playbook:  pbs_connection_remediate   Outcome: resolved
Plan:      Terminated 96 idle connections; active connections dropped from
           108 to 12, well below max_connections=100.
Steps:     ✓   ✓   ✓   ✓   ✓

── EVALUATION
Score:         100%   (diagnosis 100% · remediation 100%)
Diagnosis:     1.00 (LLM judge)   Agent confidence: 95%

── POST-INCIDENT FEEDBACK
  triage:      ✓ correct   [auto_judge]
```

**What each section contains:**

| Section | What it shows |
|---------|---------------|
| `Origin`/`Status`/`Attribution`/`Bundle`/`Draft playbook` | The v0.29 incidents-table row linked to this run, when one exists — `Origin` is `real` or `faulttest`; `Status` is `open`/`resolved`/`escalated`/`abandoned`/`needs_human` (*v0.32*: the chain ended without fixing anything, on a `diagnosed` or `no_action` run; these read `resolved` before); `Attribution` is the classified root-cause label (*v0.33*: for a multi-hop chain it is set from the first later diagnostic hop that classifies to a real class, against the entry playbook's `root_cause_classes`. Until then every chain read `UNKNOWN`, because the entry hop is a hand-off with nothing diagnosed in it. A remediation hop never sets it and a later `UNKNOWN` never replaces a real class); `Bundle`/`Draft playbook` show the paths/IDs only once a bundle or draft has actually been created for this incident. Absent entirely (not shown as empty) for any run recorded before this table existed or never tracked as an incident — fail-open, not a claim that these are unset |
| `TRIAGE` | The agent's primary and rejected hypotheses, confidence, evidence quoted verbatim from tool output and the triage playbook's `findings_summary` |
| `GATE` | Who approved, when and the at-gate feedback verdicts for both triage diagnosis and remediation plan |
| `REMEDIATION` | Which remediation playbook ran, each step's outcome and the plan summary the agent produced |
| `EVALUATION` | `Score` = `overall_score` from `run_evaluation` (matches the `SCORE` column in `vault incidents <series-id>`). `Diagnosis` = the raw component score with source (`LLM judge` or `heuristic`) and the agent's self-reported confidence |
| `POST-INCIDENT FEEDBACK` | Operator or auto-judge verdicts submitted after the incident resolved. `[auto_judge]` means the verdict was submitted automatically by the LLM judge (`feedback_source: "auto_judge"`); no tag means a human submitted it |

**The `Score` line** is the composite `overall_score`: `diagnosis_score × 0.6 + remediation_score × 0.4` when remediation was attempted or `diagnosis_score` alone otherwise. It matches the `SCORE` column in the `vault incidents <fault-id>` list view — both read from the same `run_evaluation` record in auditd.

**The `[auto_judge]` tag** on a post-incident feedback line means the verdict was derived automatically from the LLM judge's score (≥ 0.8 → correct) when `faulttest` was run with `--approval-mode=force --judge`. Human-submitted feedback carries no tag. Both sources count equally in `vault accuracy` and `vault calibration`. See [auto-judge](FAULTTEST.md#34-remediation-mode) under the Remediation Mode section for details.

This view is the accountability layer for every AI-driven incident. Every decision is traceable: which model ran, what it observed, what it concluded, who authorised it and whether the outcome was confirmed correct after the fact.

### JOURNEYS: navigating to the audit trail

The incident narrative answers WHY: what the agent concluded and how confident it was. For WHAT — the step-by-step tool calls, blast-radius approvals and policy decisions that produced those conclusions — navigate to the linked Journey audit trail.

When an incident has an associated trace, `vault incidents <plr_>` shows a JOURNEYS section after the evaluation:

```
── JOURNEYS ────────────────────────────────────────────────
  WHY = Incident narrative (this view)   WHAT = Audit trail (vault journeys)

  triage:                tr_9a4f2b1e
                         reasoning chain, hypothesis building
  remediation:           tr_c8d3e7f2
                         tool calls, approvals, blast-radius decisions

  → vault journey tr_9a4f2b1e
```

Each `trace_id` links to a Journey — the complete ordered record of every tool the agent called, every policy decision that was applied and every step approval that was granted or denied.

**Phase labels:**

| Phase | What the Journey contains |
|-------|--------------------------|
| `triage` | Diagnostic tool calls and reasoning — the investigation that produced the hypotheses |
| `remediation` | Mutation tool calls, step approvals, blast-radius checks — the actions taken to fix the issue |
| `triage+remediation` | A single trace covering both phases (the agent ran triage and remediation in the same session) |

**Verification signals surface inline on each chapter.** `has_mismatch` (a
delegation that claimed a tool ran but the audit trail shows no matching
execution — see [MUTATION_TOOLS.md §5](MUTATION_TOOLS.md#5-delegation-verification-zero-trust-in-agent-outcome)),
`has_target_drift` (a tool call that genuinely executed, just against a
different `connection_string` than the run was invoked with — see
[MUTATION_TOOLS.md §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope)),
`has_protocol_violation` and `has_unverified_evidence` (a hypothesis
`EVIDENCE` quote on the report's **primary/root-cause hypothesis** that
didn't match any real tool output for that hop — content-provenance, v0.28.0
— see
[MUTATION_TOOLS.md §5.11](MUTATION_TOOLS.md#511-content-provenance-verification-checkevidenceprovenance))
are computed **per chapter, not per-Journey** —
each chapter is scoped to the delegation_verification events recorded during
that specific hop's own execution window (from its own `started_at` up to the
next hop's `started_at` or unbounded for the terminal hop), not to every
event sharing that trace_id. This distinction matters because a force-mode
auto-chain can put multiple hops under one shared trace_id (chained hops are
genuinely separate playbook runs, often separate agents, that happen to
inherit the same trace_id) — a whole-trace Journey lookup can't tell those
hops apart, so an earlier fix computed these flags per-Journey and a later
hop's mismatch could leak backward onto an earlier, actually-clean hop. `vault
incidents <plr_*>` prints the correctly-scoped flags inline, right under a
chapter's Findings:

```
── TRIAGE
Playbook:  pbs_db_restart_triage
Findings:  Connection refused; no infra entry for this target
           ⚠ unverified — no matching tool execution in the audit trail
           ⚠ unverified evidence — replica disconnected — totally invented log line
```

`unverified_evidence`/`unverified_evidence_secondary` (arrays, alongside the
`has_unverified_evidence` bool) carry the actual flagged quote(s), each
already prefixed with its owning hypothesis's own text — added 2026-09-07 so
a reader never has to separately query the raw audit trail to see what was
actually fabricated and which claim it was backing. `unverified_evidence`
holds primary/root-cause-hypothesis quotes (the ones `has_unverified_evidence`
reflects); `unverified_evidence_secondary` holds the same check for
hypotheses the model itself rejected — still shown inline (labeled
"(secondary, non-blocking)" in the CLI), but not counted toward
`has_unverified_evidence`. `has_unverified_evidence` itself is unchanged by
the note below — it still reflects `unverified_evidence` (primary) firing.
What changed, as of 2026-09-08: a fault's `CLEAN` cert (`testing/cmd/faulttest`)
no longer treats *either* array as blocking — both are warn-only for this
release; see [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis).

The raw API carries the same fields on every chapter object
(`trace_id`/`has_mismatch`/`has_target_drift`/`has_unverified_evidence` — see
[API.md](API.md#get-apiv1incidentsrunid)):

```bash
curl -s http://gateway:8080/api/v1/incidents/plr_264f28fc \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  | jq '{triage: {has_mismatch: .triage.has_mismatch, has_target_drift: .triage.has_target_drift, has_unverified_evidence: .triage.has_unverified_evidence}}'
```

**Absence of a warning is not a positive attestation.** All four flags
default to `false` when no `delegation_verification` events fall within a
chapter's own window at all — fail-open by design, same as every other fetch
helper on this endpoint. An unflagged chapter means "verified clean or
nothing to verify against" — not "definitely checked and clean." To
distinguish those two cases for a specific hop, query the raw events directly,
scoped to that chapter's own trace_id (available on every chapter object) and
time window (`started_at` from the chapter itself, `completed_at` — or the
next chapter's `started_at` if this one is mid-chain — as a rough upper
bound):

```bash
curl -s "http://localhost:1199/v1/events?trace_id=tr_9a4f2b1e&event_type=delegation_verification" \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  | jq 'length'
# 0 means no delegation_verification events exist anywhere on this trace at
# all. A non-zero count doesn't guarantee one falls inside this specific
# chapter's own window if the trace is shared with another hop — check each
# event's own timestamp against the chapter's started_at/completed_at to be
# certain which hop it belongs to.
```

**Navigating from the incident to the Journey:**

```bash
# From the CLI (follows the navigation hint in the JOURNEYS section)
faulttest vault journey tr_9a4f2b1e \
  --gateway http://gateway:8080 --api-key $HELPDESK_CLIENT_API_KEY

# From the API — get the journey trace_ids directly
curl -s http://gateway:8080/api/v1/incidents/plr_264f28fc \
  -H "Authorization: Bearer $HELPDESK_CLIENT_API_KEY" \
  | jq '.journeys'
# [{"phase":"triage","trace_id":"tr_9a4f2b1e"}, {"phase":"remediation","trace_id":"tr_c8d3e7f2"}]
```

**Navigating from a Journey back to the incident:**

Any Journey that originated from a playbook run carries an `incident_run_id` in the API response. This is the reverse cross-link:

```bash
curl -s "http://localhost:1199/v1/journeys?trace_id=tr_9a4f2b1e" \
  | jq '.[0].incident_run_id'
# "plr_264f28fc"
```

See [JOURNEYS.md §7.2](JOURNEYS.md#72-incident--journey-cross-links) for the full bidirectional model and [VAULT.md — vault journey](VAULT.md#vault-journey) for the CLI reference.

---

## Connection to Other Docs

| Document | What it covers |
|----------|----------------|
| [INCIDENTS_SAMPLE.md](INCIDENTS_SAMPLE.md) | Real, complete sample runs of the same fault through `incidents` table on Host/VM, Docker/Podman and K8s |
| [VAULT.md](VAULT.md) | The Operational SRE/DBA Flywheel; how drafts enter and are activated; vault CLI commands including `vault incidents`, `vault journey` |
| [JOURNEYS.md](JOURNEYS.md) | Journey audit trail API; `incident_run_id` cross-link; bidirectional Incident ↔ Journey navigation model |
| [FAULTTEST.md](FAULTTEST.md) | Fault catalog, injection mechanics, scoring, remediation mode, vault integration |
| [PLAYBOOKS.md](PLAYBOOKS.md) | Playbook schema, CRUD API, import formats, system Playbooks |
| [PLAYBOOK_OPS.md](PLAYBOOK_OPS.md) | Step-by-step investigation workflow; outcome hygiene; Vault draft review |
| [AUDIT.md](AUDIT.md) | Audit event schema, query API, compliance record, retention |
| [AIGOVERNANCE.md](AIGOVERNANCE.md) | Policy engine, approval workflows, blast radius guardrails |
| [API.md](API.md) | Full REST API reference including `/incidents` and `/fleet/playbooks/from-trace` |
