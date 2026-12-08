# aiHelpDesk Playbook

A **Playbook** is not a traditional runbook. A runbook is static. A fixed sequence of steps written once and executed literally, assuming a known environment. A Playbook in aiHelpDesk encodes strategic **intent** and expert **knowledge**: what class of problem this is, what symptoms indicate it, what the planner should prioritise and when to escalate. The fleet planner reads that intent and expertise, examines the current tool catalog and live infrastructure state and generates the actual execution steps fresh each time. The same Playbook handles a connection exhaustion fault differently on a bare-metal host than on a K8s cluster, because the available tools differ. This is what "never a stale script" means in practice.

Playbooks are the system's universal remediation artifact. When the orchestrator diagnoses a fault — real or injected — it selects a Playbook and hands it to the fleet planner for execution. When `faulttest` validates an agent's remediation capability, it does so against a Playbook. When the Vault synthesises institutional knowledge from a resolved incident, the output is a Playbook. They are the connective tissue between diagnosis and action across every execution path in aiHelpDesk.

System Playbooks ship with aiHelpDesk and cover the most common database triage scenarios out of the box. You can author custom Playbooks from scratch, import and convert your existing static runbooks (Markdown, plain text, YAML, Rundeck, Ansible) or let aiHelpDesk synthesise them automatically from resolved incident traces via the [Vault](VAULT.md).

See Playbook [operational best practices](PLAYBOOK_OPS.md) on how aiHelpDesk recommends making use of the Playbook feature.

---

## Table of Contents

1. [Concepts](#concepts)
   - [Intent vs. knowledge](#intent-vs-knowledge)
   - [Versioning](#versioning)
   - [System Playbooks](#system-playbooks)
   - [Updating a System Playbook](#updating-a-system-playbook)
2. [Agent endpoint security](#agent-endpoint-security)
   - [How it works](#how-it-works)
   - [Production setup](#production-setup)
3. [Informed gate](#informed-gate)
   - [Decision flow](#decision-flow)
   - [When to use it](#when-to-use-it)
   - [`pending_gate` response](#pending_gate-response)
   - [Objective-evidence gate](#objective-evidence-gate)
   - [Signal-less hops](#signal-less-hops)
   - [Warning signals reference](#warning-signals-reference)
   - [Troubleshooting warning signals](#troubleshooting-warning-signals)
   - [Proceeding through the gate](#proceeding-through-the-gate)
   - [Relationship to the two-playbook split](#relationship-to-the-two-playbook-split)
   - [faulttest flags](#faulttest-flags)
   - [Gate notifications](#gate-notifications)
   - [Git opt-in](#git-opt-in)
4. [Step-approval gate](#step-approval-gate)
   - [When it fires](#when-it-fires)
   - [`pending_approval` response](#pending_approval-response)
   - [Approving or denying a step](#approving-or-denying-a-step)
   - [Bypassing the gate with `approval_mode: force`](#bypassing-the-gate-with-approval_mode-force)
   - [Non-TTY environments](#non-tty-environments)
5. [API](#api)
   - [List Playbooks](#list-playbooks)
   - [Get a Playbook](#get-a-playbook)
   - [Create a Playbook](#create-a-playbook)
   - [Update a Playbook](#update-a-playbook)
   - [Activate a version](#activate-a-version)
   - [Delete a Playbook](#delete-a-playbook)
   - [Run a Playbook](#run-a-playbook)
5. [Run tracking](#run-tracking)
   - [Run lifecycle](#run-lifecycle)
   - [Get a specific run](#get-a-specific-run)
   - [List runs for a Playbook](#list-runs-for-a-playbook)
   - [Get run statistics](#get-run-statistics)
   - [Record an outcome](#record-an-outcome)
   - [Run events (chain of thought)](#run-events-chain-of-thought)
   - [Operator feedback](#operator-feedback)
   - [Diagnosis accuracy and what counts toward it](#diagnosis-accuracy-and-what-counts-toward-it)
   - [Incident narrative](#incident-narrative)
   - [`PlaybookRun` object](#playbookrun-object)
6. [Adaptive triage](#adaptive-triage)
   - [Entry points](#entry-points)
   - [Escalation graph (Database Down)](#escalation-graph-database-down)
   - [What "cross-domain" is actually buying you](#what-cross-domain-is-actually-buying-you)
   - [Requires-evidence warnings](#requires-evidence-warnings)
   - [Structured diagnostic report](#structured-diagnostic-report)
   - [Structured escalation signal](#structured-escalation-signal)
   - [Continuity threading](#continuity-threading)
   - [Approval modes](#approval-modes)
7. [`agent_approve` execution mode](#agent_approve-execution-mode)
   - [Reactive re-planning](#reactive-re-planning)
   - [When to use each execution mode](#when-to-use-each-execution-mode)
   - [Starting an `agent_approve` run](#starting-an-agent_approve-run)
   - [Approving a step](#approving-a-step)
   - [Full shell example](#full-shell-example)
   - [Automated approval (CI and fault tests)](#automated-approval-ci-and-fault-tests)
   - [Interactive approval (human-in-the-loop demo)](#interactive-approval-human-in-the-loop-demo)
   - [Step tracking](#step-tracking)
   - [Diagnosis / remediation playbook split](#diagnosis--remediation-playbook-split)
8. [Importing Playbooks](#importing-playbooks)
   - [YAML import format](#yaml-import-format)
9. [Life of an Incident](#life-of-an-incident)
10. [Playbook authoring guidance](#playbook-authoring-guidance)
    - [Writing effective `description` fields](#writing-effective-description-fields)
    - [Writing effective `guidance` fields](#writing-effective-guidance-fields)
    - [Escalation conditions](#escalation-conditions)
11. [Lifecycle example](#lifecycle-example)
12. [Playbook schema reference](#playbook-schema-reference)
    - [`PlaybookRunStats` object](#playbookrunstats-object)

---

## Concepts

### Intent vs. knowledge

Every Playbook carries two classes of fields:

**Intent fields** — drive the planner directly:

| Field | Purpose |
|---|---|
| `name` | Human-readable name |
| `description` | Passed verbatim to the fleet planner as the plan intent |
| `target_hints` | Tag names or server name patterns to narrow target resolution |

**Knowledge fields** — enrich authoring, selection and execution:

| Field | Type | Purpose |
|---|---|---|
| `problem_class` | string | `performance` \| `availability` \| `capacity` \| `data_integrity` \| `security` |
| `symptoms` | []string | Observable indicators that should trigger this Playbook. For `entry_point: true` playbooks, these are also matched against free-text queries to `POST /api/v1/query` (no `agent` specified) for automatic playbook selection — a strong keyword match selects the playbook directly; otherwise an LLM routing call considers the same symptom text. See [Automatic routing and playbook selection](API.md#automatic-routing-and-playbook-selection). Write symptom text as a human would describe the problem, not as internal jargon — that's what the matcher and the LLM both see. |
| `guidance` | string | Expert reasoning injected into the planner prompt at run time |
| `escalation` | []string | Conditions under which the agent must stop and escalate to a human |
| `related_playbooks` | []string | `pb_*` IDs of related Playbooks |
| `author` | string | Author identity or team name |
| `version` | string | Free-form version string (e.g. `"1.2"`) |
| `agent_name` | string | Overrides the default agent for this Playbook (e.g. `"sysadmin"` for host-level operations). Affects which agent is dispatched when this Playbook is run or chained to. |
| `approval_mode` | string | Default `approval_mode` for standalone runs (`""` / `"manual"` / `"session"` / `"auto"`). Also acts as a **chaining gate**: playbooks with `approval_mode: ""` or `"manual"` can never be auto-chained — callers always receive `suggested_next` for them regardless of requester mode. Only `"session"` and `"auto"` are eligible for auto-chaining. |

The `guidance` field is the most important knowledge field. It is injected into the planner prompt as a `## Playbook Guidance` section whenever the Playbook is run. Use it for expert heuristics, prioritisation notes, tool sequencing hints and common misdiagnosis warnings. It does not appear in ad-hoc `/fleet/plan` calls.

### Versioning

Each Playbook belongs to a **series** identified by `series_id` (a stable `pbs_` prefixed identifier). A series can have multiple versions but exactly one is **active** at any time. The active version is the one selected when the Playbook is run.

| Field | Meaning |
|---|---|
| `series_id` | Stable identifier shared across all versions of the same Playbook (auto-generated as `pbs_<uuid[:8]>` if omitted on create) |
| `is_active` | `true` for the version that runs when the Playbook is invoked |
| `is_system` | `true` for Playbooks shipped with aiHelpDesk (read-only via API) |
| `source` | `system` (shipped), `imported` (import endpoint) or `manual` (API-created) |

When you create a Playbook without specifying a `series_id`, a new series is started and the Playbook is immediately active. When you supply an existing `series_id`, the new version is **inactive by default** — you promote it explicitly via the activate endpoint. This lets you author and review a new version before it takes effect.

### System Playbooks

aiHelpDesk ships its expert-authored system Playbooks inside the service binaries and seeds them into auditd on startup. The complete list, with each Playbook's version, agent, problem class, approval mode, whether it is an entry point and which Playbooks it hands off to, is the generated **[System playbook reference](PLAYBOOK_REFERENCE.md)**. It is built from the YAML files in `playbooks/` by `make docs-tools` and a test fails when it falls out of date, so it is the one list to trust; this page describes how they work and covers a few in depth. By family they are:

- **Triage** (diagnosis, ending in a hand-off):   
  vacuum and disk, slow queries, connections and locks, replication, checkpoints and the background writer, authentication and `pg_hba`, cache misses, the *Database Down* family, WAL accumulation, backup and archiving health, pgBackRest health, point-in-time planning and objective exposure, the K8s failures (crash, pending, image pull, PVC, no endpoints, scaled to zero, node pressure) and the sysadmin host and replica inspections.  

- **Remediation** (acting, under the approval its mode requires):   
  terminating a root blocker, slow-query and connection fixes, vacuum, replication and stale-slot repair, archiving and backup repair, restarting a container or a replica, restoring from the latest backup, restoring to a recovery target and the K8s fixes.  

The **Checkpoint & bgwriter Triage** Playbook (`pbs_checkpoint_bgwriter_triage`) covers performance degradation caused by misconfigured checkpoint or background-writer parameters. It is not a database-down scenario — the database stays available — but write latency degrades due to periodic I/O bursts. The canonical symptom is a PostgreSQL `LOG: checkpoints are occurring too frequently` warning accompanied by `maxwritten_clean > 0` in `pg_stat_bgwriter` (bgwriter hitting its per-round page limit) and elevated `buffers_backend` (regular backends forced to flush dirty pages themselves). The five-step guidance leads the agent from log confirmation through counter interpretation, parameter identification (`max_wal_size`, `bgwriter_lru_maxpages`, `checkpoint_completion_target`), safe `ALTER SYSTEM SET + pg_reload_conf()` recommendations presented to the operator for approval and a post-change verification using `get_bgwriter_stats`. Escalation triggers include `buffers_backend_fsync > 0` (backends doing their own fsyncs — a severe condition requiring immediate I/O capacity review) and `checkpoint_sync_time > 30s`. This Playbook also demonstrates the Crystal Ball gap clearly: the PostgreSQL `HINT: Consider increasing max_wal_size` in the log is a shortcut that `bgwriter_lru_maxpages=2` makes misleading — an unguided agent typically follows the hint and misses the root cause, while the Playbook's systematic counter analysis surfaces it.

The **Transaction Lock Chain Triage** Playbook (`pbs_lock_chain_triage`) handles lock queues whose root holder is keeping an open transaction — either `idle in transaction` (paused after DML) or `active` while executing a long-running or sleeping statement such as `pg_sleep`. The canonical symptom is multiple sessions in `Lock` wait state against the same table, with the root blocker appearing dormant or slow in `pg_stat_activity`. The critical diagnostic rule the Playbook enforces: `cancel_query` (`pg_cancel_backend`) is **unreliable** for root blockers. If the root is idle-in-transaction, SIGINT is ignored entirely. If the root is active with `pg_sleep`, SIGINT interrupts the sleep and the function returns `true` — a false positive that looks like success but leaves the transaction and its locks intact (the session moves to `idle in transaction aborted`). The Playbook explicitly directs the agent to `terminate_connection` (`pg_terminate_backend`) on the root blocker, which sends SIGTERM and unconditionally closes the connection regardless of state. This Playbook is the reference case for the Crystal Ball gap in remediation: an unguided agent presents `cancel_query` as "Option 1 (Immediate)" and declares the problem resolved — while the Playbook-guided agent proceeds directly to terminate and the lock queue clears in under a second. When an operator is ready to act on the triage findings, the companion **`pbs_lock_chain_remediate`** Playbook executes the termination under step-by-step approval.

The **Transaction Lock Chain — Terminate Root Blocker** Playbook (`pbs_lock_chain_remediate`) is the remediation counterpart to `pbs_lock_chain_triage`. Where the triage Playbook runs autonomously (agent mode) to diagnose, this Playbook uses `execution_mode: agent_approve` to execute termination under explicit per-step operator approval. The LLM proposes one action at a time across a four-step sequence — map the full chain (`get_blocking_queries`), inspect the root AND each intermediate for `has_writes` (`get_session_info`), terminate the root only (`terminate_connection`) and verify the cascade cleared (`get_blocking_queries` again) — and the operator approves each step before it executes. A critical safety property: in a multi-level chain, terminating the root releases its lock and causes each intermediate session to complete and disconnect without `COMMIT`, rolling back its own open transaction as a side effect. If an intermediate has `has_writes=true`, that uncommitted work is silently discarded. The Playbook surfaces this cascade risk explicitly in the `reason` field of the termination step proposal, giving the operator full visibility before they approve. An unguided agent terminates without disclosing this. The Playbook has `approval_mode: manual` and is never auto-chained: the operator always invokes it explicitly after reviewing the triage findings. See [agent_approve execution mode](#agent_approve-execution-mode) below for the full lifecycle.

The "Database Down" Playbooks form an escalating triage graph and the [System playbook reference](PLAYBOOK_REFERENCE.md) shows each hand-off. Begin with **Restart Triage** (`pbs_db_restart_triage`) to classify the failure. If the logs show a configuration error it proceeds to **Configuration Recovery** and if they show missing or corrupt data it proceeds to **Data Loss Triage** (`pbs_db_data_loss_triage`). Where the database agent cannot read the logs itself (a container, a VM, a pod without `exec`), the triage escalates to **Host/Container Inspection** (`pbs_sysadmin_host_triage`): the sysadmin agent reads `check_host` first (the `runtime` field says whether the target is Docker/Podman, systemd or a K8s Pod), then the container's, the host's or the pod's own logs, to determine whether it stopped cleanly, crashed, was OOM-killed, ran out of WAL disk or lost its data directory and revises the root-cause hypothesis accordingly.

A lost or corrupt data directory continues to **pgBackRest Backup-Job Health Triage** (`pbs_pgbackrest_health_triage`), which checks that the backup is current and the WAL chain continuous and then to **Restore From Latest Backup** (`pbs_pgbackrest_restore_remediate`) behind the approval gate. That is the chain the harness runs for `db-pgdata-corrupted` on Docker, on a VM and on K8s, which crosses four hops on a VM and in a pod (see [PLATFORMS.md](PLATFORMS.md)). If the health check finds the chain broken or the backup stale, it stops and asks a person instead of restoring. Restoring to a *point in time* is a separate path that starts from a human-supplied target: **Point-in-Time Recovery Triage** and then **Restore To A Recovery Target** ([PITR.md](PITR.md)).

- **Clean shutdown or OOM kill**: Inspection escalates to **Docker Container Restart** (`pbs_db_restart_action`), which performs the actual `restart_container` call and verifies connectivity.
- **WAL disk full** (`PANIC: could not write to file "pg_wal/...": No space left on device` in logs): Inspection escalates to **WAL Disk Full — Recovery** (`pbs_wal_disk_full`), which diagnoses the root cause of WAL accumulation (archiving backlog, stale replication slot or genuine growth) and guides safe cleanup before any restart attempt. Restarting without first freeing disk space will re-PANIC immediately.

The **WAL Accumulation — Stale Replication Slot** Playbook (`pbs_wal_stale_slot`) handles the complementary scenario where the database is still up but `pg_wal` is growing without bound. It differs from `pbs_wal_disk_full` in that the database is reachable — the agent works through a four-hypothesis elimination tree (archive failure → inactive slot → long transaction → write volume) rather than reading crash logs. Dropping the slot requires `approval_mode: manual` since it permanently removes the replica's reconnection point.

Every remediation Playbook and nearly every triage one, has `approval_mode: manual` (the reference page shows each Playbook's mode), including the two restores. In normal (`auto` or `session`) mode this means the operator always receives `suggested_next` and must invoke them explicitly. With `approval_mode: force` the gateway bypasses the playbook-level gate and chains through them automatically — use `force` only when you are deliberately authorising the full diagnosis-to-remediation path end-to-end.

Because psql-based tools cannot reach a down database, all Playbooks targeting a completely unreachable database rely on K8s tools (`get_pod_logs`, `get_events`) or host tools (`check_host`, `get_host_logs`) for live diagnostics and on `get_saved_snapshots` to retrieve values captured in prior fleet-runner baselines — such as `data_directory`, `config_file`, `hba_file` and `log_directory` — without a live connection. The agent calls `get_saved_snapshots(tool_name="get_baseline", server_name=<target>)` to find these paths from the most recent recorded snapshot.

For databases running on bare-metal hosts (no K8s and no Docker), `get_pod_logs` is unavailable. In that case the agent will attempt `read_pg_log`, which reads the PostgreSQL log directly via `pg_read_file()` — but this too requires a live DB connection. When the database is completely down and unreachable, an operator must retrieve the log file manually (e.g. via SSH or a jump host) and upload it with `POST /api/v1/fleet/uploads`. The agent then reads it using `read_uploaded_file` with the returned `upload_id`. See [Operator file uploads](API.md#operator-file-uploads) in the API reference.

Every triage playbook ships with `root_cause_classes` populated and remediation and recovery playbooks do not carry the field (`TestPlaybookReference` enforces both). The taxonomy version is per playbook: most are at `"1.0"` and a playbook whose classes have changed carries a later one. See [ATTRIBUTION_CERTS.md](ATTRIBUTION_CERTS.md) for the taxonomy versioning rules.

System Playbooks are **read-only**: `PUT` and `DELETE` return `400 Bad Request`. To customise one, run it as-is or import and save your own version in the same series (the activate endpoint then lets you promote your version).

Seeding is idempotent — restarting auditd never duplicates system Playbooks. When a newer version ships with an aiHelpDesk upgrade, it is inserted **and immediately activated** (the previous version is deactivated). See [Updating a System Playbook](#updating-a-system-playbook) below for the full procedure.

### Updating a System Playbook

System Playbooks are embedded in the auditd binary at build time (`//go:embed *.yaml` in `playbooks/embed.go`). The seeder runs at every auditd startup and is keyed on `(series_id, version)`: if the exact version already exists and is active, the file is skipped. **Changing the guidance without bumping the version has no effect** — the seeder will skip the file and the live system will keep running the old text.

The full procedure for making a change to a system Playbook:

**1. Edit the YAML file**

Make your change in `playbooks/<playbook>.yaml`. Keep the change focused — one concern per version bump.

**2. Bump the version string**

Increment `version:` in the YAML. We use semantic-ish strings (`"1.0"`, `"1.1"`, `"1.2"` …) but any non-empty string that differs from the current live version will work. The seeder does a string equality check, not a numeric comparison:

```yaml
# before
version: "1.2"

# after
version: "1.3"
```

**3. Rebuild**

The YAML is embedded at compile time, so the binary must be rebuilt:

```bash
make build          # or: go build ./cmd/auditd
```

**4. Restart auditd**

On the next startup, `SeedSystemPlaybooks` will find no existing `(series_id, "1.3")` row, insert the new version as active and deactivate `"1.2"`:

```bash
# Docker Compose (local dev)
docker compose restart auditd

# Kubernetes
kubectl rollout restart deployment/auditd
```

**5. Verify**

Confirm the new version is live:

```bash
curl -s -H "X-User: alice@example.com" \
  "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_wal_stale_slot" \
  | jq '.playbooks[] | {version, is_active}'
# → {"version": "1.3", "is_active": true}
```

To inspect both versions (before the old one is garbage-collected):

```bash
curl -s -H "X-User: alice@example.com" \
  "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_wal_stale_slot&active_only=false" \
  | jq '[.playbooks[] | {version, is_active}]'
# → [{"version": "1.3", "is_active": true}, {"version": "1.2", "is_active": false}]
```

**What the seeder does and does not do**

| Scenario | Seeder behaviour |
|---|---|
| Same `(series_id, version)` exists and is active | Skip — no change |
| Same `(series_id, version)` exists but is inactive | Activate it — no new row |
| New version, series already exists | Insert new row as active; deactivate the previous active version |
| Brand-new series | Insert new row as active |
| On-disk version is lower than the active DB version | Insert the lower version and activate it — this is a **downgrade**; avoid it |

The last case is a footgun: if the binary is rolled back to an older build, the seeder will insert and activate the older YAML version, replacing whatever was live. Always roll forward.

**Customising a System Playbook without modifying source**

If you want to tweak a System Playbook's guidance without touching the codebase — for example, to add site-specific escalation notes — create a user-authored version in the same series via the API. Your version starts inactive; promote it with the activate endpoint. The `PUT` and `DELETE` restrictions apply only to `is_system=true` rows; your new version is `is_system=false` and fully editable:

```bash
# 1. Create a customised version in the same series
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks \
  -H "Content-Type: application/json" \
  -d '{
    "series_id":   "pbs_wal_stale_slot",
    "name":        "WAL Accumulation — Stale Replication Slot",
    "version":     "custom-1.0",
    "guidance":    "... your modified guidance ...",
    "author":      "alice@example.com"
  }'
# → 201 Created, is_active: false, is_system: false

# 2. Promote it — the system version becomes inactive
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/<new-pb-id>/activate
```

On the next auditd restart the seeder will find the system version `"1.3"` already present (inactive) and skip it — your custom version stays active. If you want to revert to the system version, activate the system row explicitly.

---

## Agent endpoint security

Agent `POST /tool/{name}` endpoints are authenticated by default. The gateway
sends a bearer token to every agent it calls; each agent validates it against
a local users file before executing the tool.

### How it works

| Component | Env var | Default |
|-----------|---------|---------|
| Agent identity provider | `HELPDESK_IDENTITY_PROVIDER` | `static` |
| Agent users file (inside container) | `HELPDESK_USERS_FILE` | `/etc/helpdesk/users.yaml` |
| Users file on the host | `HELPDESK_USERS_FILE_HOST` | `./users.example.yaml` |
| Gateway → agent bearer token | `HELPDESK_AGENT_API_KEY` | `gateway-api-key` |

The default key `gateway-api-key` is pre-hashed in `users.example.yaml` (the
`gateway` service account). This is intentionally a known example value so the
stack works out of the box — **REMBER TO REPLACE IT IN PRODUCTION**.

### Production setup

1. **Generate a strong key and hash it:**
   ```bash
   openssl rand -hex 32 | go run ./cmd/hashapikey
   ```
   Copy the printed Argon2id hash.

2. **Create your users file** by copying `deploy/docker-compose/users.example.yaml`
   and replacing the `gateway` service account hash with the one you just generated.
   Remove or update any other placeholder hashes.

3. **Set env vars** (e.g. in `.env` or your secrets manager):
   ```bash
   HELPDESK_AGENT_API_KEY=<your-secret-key>
   HELPDESK_USERS_FILE_HOST=/path/to/your/users.yaml
   ```

The gateway authenticates to all agents using the same `HELPDESK_AGENT_API_KEY`.
The auditd service and the gateway's own HTTP listener do not use
`HELPDESK_IDENTITY_PROVIDER` — they are excluded by design.

---

## Informed gate

The informed gate is a phase-boundary checkpoint between a triage playbook and its remediation counterpart. Where the existing horizontal escalation mechanism chains one agent to another mid-diagnosis, the informed gate pauses at the **vertical handoff** — triage is fully complete and the operator reviews the findings before the remediation playbook is invoked. Authorization happens after evidence is seen, not before.

### Decision flow

Everything below happens inside a single function, `handlePlaybookRunAsAgent` (`cmd/gateway/playbooks.go`), once per hop, in a loop that re-enters at the top each time a hop auto-chains into the next one. The response you get back from `/run` is whatever this flow was doing when it last stopped looping — reading the raw JSON without the flow in mind is easy to misread (we did, more than once, while building this).

```mermaid
flowchart TD
    Start(["Hop completes.<br/>Model's raw text is parsed for<br/>TRANSITION_TO: / ESCALATE_TO: / FINDINGS:"]) --> Signal{"Did the hop emit<br/>TRANSITION_TO or ESCALATE_TO?"}

    Signal -- "No — neither line resolved to a real target<br/>(covers both 'line omitted entirely' and<br/>explicit 'ESCALATE_TO: none' — loop entry<br/>doesn't distinguish them; protocolViolation() below does)" --> Gap

    Signal -- Yes --> Terminal{"ESCALATE_TO is a<br/>terminal token?<br/>(e.g. requires_operator_approval)"}
    Terminal -- Yes --> SuggestedA[["Response returns.<br/>suggested_next set.<br/>NOT gated, chain stops here."]]
    Terminal -- No --> Monitor{"FINDINGS contains<br/>recommended=monitor or<br/>recommended=no_changes_needed ?"}

    Monitor -- Yes --> Resolved[["Response returns.<br/>outcome: resolved.<br/>Signal is discarded — nothing to gate."]]
    Monitor -- No --> AlreadyGated{"Was gate_escalation:true<br/>already set on the request?"}

    AlreadyGated -- No --> ForceGates{"Do any force-gates fire?<br/>low_confidence (CONFIDENCE < 50%)<br/>objective_evidence (verified tool evidence)<br/>trust_not_earned (no STABLE+CLEAN+attribution-consistent cert)"}
    ForceGates -- "Yes, one or more" --> SetReason["gate_escalation forced true.<br/>gate_reason = reasons joined with '+'"]
    SetReason --> NowGated
    ForceGates -- No --> NowGated{"gate_escalation<br/>true now?"}
    AlreadyGated -- Yes --> NowGated

    NowGated -- Yes --> Informed[["INFORMED GATE.<br/>status: pending_gate<br/>gate_type + escalation_target/transition_target<br/>+ gate_reason if force-gated<br/>Decision Hub notified. Chain stops here."]]
    NowGated -- No --> CanChain{"canAutoChain?<br/>(target playbook's approval_mode<br/>permits unattended chaining)"}

    CanChain -- No --> SuggestedB[["Response returns.<br/>suggested_next set.<br/>NOT gated, chain stops here."]]
    CanChain -- Yes --> ChainNext["Next playbook runs as the new hop.<br/>Appended to chain[]."]
    ChainNext -.->|loop back| Signal

    Gap["recordSignalLessWarnings runs<br/>(unconditional, every signal-less hop):<br/>objective_evidence → evidence_warnings<br/>protocol_violation → warnings + protocol_violation:true<br/>+ new Journey outcome (no gate — no target to gate into).<br/>Fires only when the signal line was omitted entirely —<br/>explicit 'ESCALATE_TO: none' does NOT trip this (SawSignalLine=true).<br/>low_confidence → warnings (visibility only, not counted toward CLEAN)"]
    Gap --> GateOptIn{"gate_escalation:true AND<br/>remediation_series_id set on<br/>the ORIGINAL request?"}
    GateOptIn -- No --> ResolvedWarned[["Response returns with whatever<br/>warnings fired above.<br/>outcome: resolved/unknown, chain stops."]]
    GateOptIn -- Yes --> MonitorB{"FINDINGS contains<br/>recommended=monitor?"}
    MonitorB -- Yes --> Resolved
    MonitorB -- No --> Fallback[["FALLBACK GATE (opt-in only).<br/>status: pending_gate, gate_type: transition<br/>transition_target: the request's own remediation_series_id<br/>Decision Hub notified."]]

    style Gap fill:#14301a,stroke:#27ae60,stroke-width:1px,color:#fff
    style Informed fill:#14301a,stroke:#27ae60,stroke-width:1px,color:#fff
    style Fallback fill:#14301a,stroke:#27ae60,stroke-width:1px,color:#fff
```

Three things this diagram makes explicit that are easy to miss from the response JSON alone:

1. **The loop only runs at all if the hop emitted a signal**   
   `findingsRecommendMonitor`'s escape hatch and all three in-loop force-gates (`low_confidence`, `objective_evidence`, `trust_not_earned`) live *inside* that loop. A hop that ends without either `TRANSITION_TO` or `ESCALATE_TO` never reaches any of them. `recordSignalLessWarnings` (green box, left branch) is what closes that gap for two of the three — `objective_evidence` and `low_confidence` get signal-less-aware counterparts; `trust_not_earned` deliberately does not, since it's about trusting a *proposed handoff* and a signal-less hop has none to evaluate.

2. **`protocol_violation` is unconditional, but gating into a specific remediation playbook is still opt-in**   
   A `PlaybookType == "triage"` hop that omits the signal line *entirely* always gets flagged (`warnings` + `protocol_violation: true` + a queryable `GET /v1/journeys?outcome=protocol_violation`) — no gate, since there's no target to gate into and forcing one would stall an unattended run with nothing to approve. An explicit `ESCALATE_TO: none` is compliant and never flagged this way, even though it also takes the "No" edge above — the two are indistinguishable to the loop-entry check but not to `protocolViolation()`. The **fallback gate** below it is a separate, narrower mechanism: it only fires when the *original caller* passed both `gate_escalation: true` and `remediation_series_id`, in which case it manufactures a `pending_gate` using that series as the target.

3. **`.text` in any response is always the post-parse cleaned text**  
   `TRANSITION_TO:`/`ESCALATE_TO:`/`FINDINGS:` lines are stripped out once parsed, regardless of which exit path above was taken. Grepping `.text` for those tokens will never find them, even when the model did emit them; look at the structured fields (`gate_type`, `escalation_target`/`transition_target`, `chain`, `protocol_violation`) instead.


### When to use it

Pass `"gate_escalation": true` in the `/run` request body for any agent-mode triage playbook. The gate fires after the triage agent completes and emits its `TRANSITION_TO:` or `ESCALATE_TO:` signal. If neither signal is present (the agent resolved the issue directly), `gate_escalation` is a no-op and the normal response is returned. If the `FINDINGS:` line contains `recommended=monitor` or `recommended=no_changes_needed`, the gate is also skipped — nothing needs operator action. Without this flag, the existing behaviour applies (auto-chain if `approval_mode` permits or return `suggested_next`).

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pbs_vacuum_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "prod-primary",
    "gate_escalation":   true
  }'
```

### `pending_gate` response

When the gate fires, the run returns HTTP 200 with `"status": "pending_gate"`. The response shape varies by gate type.

**Transition gate** (`TRANSITION_TO:` — triage handing off to its remediation counterpart):

```json
{
  "run_id":               "plr_a3f7c1b2",
  "status":               "pending_gate",
  "gate_type":            "transition",
  "findings":             "Table public.orders has 94% dead tuple ratio...",
  "transition_target":    "pbs_vacuum_remediate",
  "escalation_findings":  "Table public.orders has 94% dead tuple ratio...",
  "remediation_preview":  { "series_id": "pbs_vacuum_remediate", "name": "Vacuum Remediation", "description": "Run VACUUM ANALYZE and verify dead tuple ratio drops below 20%.", "approval_mode": "review" },
  "diagnostic_report":    { "hypotheses": [...], "root_cause": "..." },
  "confidence_warning":   "",
  "suggested_approval_mode": ""
}
```

**Escalation gate** (`ESCALATE_TO:` — true cross-domain handoff):

```json
{
  "run_id":               "plr_b8e2d4f1",
  "status":               "pending_gate",
  "gate_type":            "escalation",
  "findings":             "Connection refused — Docker-level investigation needed.",
  "escalation_target":    "pbs_sysadmin_host_triage",
  "escalation_findings":  "Connection refused — host/container-level investigation needed.",
  "remediation_preview":  { "series_id": "pbs_sysadmin_host_triage", "name": "Host/Container Inspect", "description": "Inspect the database container or service for OOM kills, crash loops or misconfig.", "approval_mode": "manual" },
  "diagnostic_report":    { "hypotheses": [...], "root_cause": "..." },
  "confidence_warning":   "Primary hypothesis confidence 55% — competing hypothesis at 42%.",
  "suggested_approval_mode": "manual",
  "gate_reason":          "low_confidence"
}
```

`gate_type` tells operators what kind of handoff this is: `"transition"` is a routine expected pipeline step; `"escalation"` is an out-of-scope cross-domain handoff that may warrant closer scrutiny. `remediation_preview` describes the next playbook that would run after approval — its name, intent description and default `approval_mode` — so operators know exactly what they are authorising before clicking approve. `diagnostic_report` contains the structured hypothesis breakdown from triage (populated when the agent emits `HYPOTHESIS_N:` lines; `null` otherwise — see [Structured diagnostic report](#structured-diagnostic-report)). The `confidence_warning` field is populated when the primary hypothesis confidence is below 70% or when a competing hypothesis scores more than 70% of the primary. It is **advisory and non-blocking** — the operator can still proceed — but when present, `suggested_approval_mode` is always `"manual"`. When confidence drops below 50%, the gateway **forces** a gate regardless of whether `gate_escalation=true` was set in the request and sets `gate_reason: "low_confidence"` in the response. A coin-flip diagnosis must not auto-chain into destructive remediation. A second, independent force-gate exists alongside this one — see [Objective-evidence gate](#objective-evidence-gate) below.

### Objective-evidence gate

`gate_reason: "low_confidence"` is gated on the model's own self-reported `CONFIDENCE:` value — a real signal, but one the model writes about itself, not something independently checked. A second, deterministic force-gate exists specifically to close that gap: when a tool call in the hop produced **objective, code-derived evidence** the gateway can verify independently of anything the model says — read directly off the tool's structured result before it is summarized for the LLM — and the model's own response never demonstrably engaged with it, the gateway forces a gate regardless of the model's stated confidence or `ESCALATE_TO`/`TRANSITION_TO` signal. `gate_reason` is set to `"objective_evidence:<signal>"`, e.g. `"objective_evidence:pod_restarted"` or `"objective_evidence:replica_disconnected"`:

```json
{
  "run_id":            "plr_c4f1a9e2",
  "status":            "pending_gate",
  "gate_type":         "transition",
  "findings":          "Pod recovered after a restart and is now healthy.",
  "transition_target": "pbs_db_config_triage",
  "gate_reason":        "objective_evidence:pod_restarted"
}
```

Evidence the model correctly cited and acted on is corroboration, not a red flag — it's still reported on the response (`objective_evidence_signals`/`objective_evidence_confirmed`), just doesn't gate or warn anything. Low confidence and objective evidence are independently evaluated and jointly reported when both apply (`gate_reason` joins them with `+`, e.g. `"low_confidence+objective_evidence:pod_restarted"`).

A non-gated counterpart, `evidence_warnings`, covers the case where a hop sees real unconfirmed evidence but emits *neither* `TRANSITION_TO` nor `ESCALATE_TO` — there's no next-hop candidate to gate approval for, so it surfaces as a warning on an otherwise-normal `resolved` response instead.

Full mechanism — the declarative probe/YAML rules layer, how a signal gets confirmed against the model's own response before it's allowed to gate anything, what's shipped today and how to author a new rule — is its own document: **[OBJECTIVE_EVIDENCE.md](OBJECTIVE_EVIDENCE.md)**. Response field reference:

| Field | When present | Meaning |
|---|---|---|
| `gate_reason: "objective_evidence:<signal>[,<signal>...]"` | `status: pending_gate` | An unconfirmed signal forced this gate |
| `evidence_warnings` | any response | Unconfirmed evidence on a hop that didn't chain onward |
| `objective_evidence_signals` | any response | Every distinct signal fired, confirmed or not, deduplicated across all hops |
| `objective_evidence_confirmed` / `objective_evidence_unconfirmed` | any response | The same signals, split by whether the model's response accounted for them |

### Signal-less hops

A **signal-less hop** is a triage response that ends without emitting either `TRANSITION_TO:` or `ESCALATE_TO:` at all — not a line with value `"none"`, the line simply isn't there. This matters more than it sounds: per the [Decision flow](#decision-flow) diagram above, the chain loop only runs when a hop *has* a signal, so a signal-less hop skips every in-loop force-gate (`low_confidence`, `objective_evidence`, `trust_not_earned`) — an agent that reliably ends triage without emitting either signal would otherwise bypass every safety mechanism on this page, not just the protocol-violation warning below.

Four independent things can happen on a signal-less hop and it's easy to conflate them:

**1. `objective_evidence` → `evidence_warnings`.** Already covered above — see [Objective-evidence gate](#objective-evidence-gate)'s "`evidence_warnings` — the non-gated counterpart" section.

**2. `protocol_violation` → `warnings` + a new Journey outcome.** For a `PlaybookType == "triage"` playbook (remediation and untyped playbooks are exempt — they're never expected to emit either signal), omitting the line entirely is treated as a genuine protocol violation:

```json
{
  "run_id":             "plr_e9a2f6c1",
  "status":             "resolved",
  "findings":           "Could not connect to server; cause unclear.",
  "protocol_violation": true,
  "warnings": [
    "hop \"pbs_db_restart_triage\" (agent postgres_database_agent) omitted required TRANSITION_TO/ESCALATE_TO signal"
  ]
}
```

No gate is forced — there's no next-hop target the model proposed and forcing one anyway would stall an unattended run with nothing to approve. Instead, the run's Journey is tagged `outcome: "protocol_violation"` (tied at priority 9 with `unverified_claim`/`target_drift_detected` — same "don't trust this output as-is" tier), independently queryable via `GET /v1/journeys?outcome=protocol_violation` or `has_protocol_violation` on the Journey object, even with nobody watching a Decision Hub live. It also negates the fault's CLEAN cert on the *next* `faulttest --repeat N` recalibration (see [`ATTRIBUTION_CERTS.md` §9](ATTRIBUTION_CERTS.md#9-the-clean-axis)) — live traffic never touches an existing cert directly, only a future deliberate recertification run does.

An explicit `ESCALATE_TO: none` is compliant and never trips this, even though it also has no real target — the parser tracks whether the signal *line* was present at all (`SawSignalLine`), separate from whether it resolved to a real series ID.

**Both `SawSignalLine` and the model's raw (pre-strip) response text are now persisted**, not just used in-request and discarded. Previously, `AgentTranscript` (persisted via `recordPlaybookRunComplete`) was always built from the *cleaned* text — `respBody["text"]` gets overwritten with `esc.CleanText` before the transcript is captured — so there was no way to verify, after the fact, whether a given run's `protocol_violation` (or lack of one) was actually correct: the one field the whole mechanism depends on was never recorded anywhere. `PlaybookRun.SawSignalLine` (new column, `saw_signal_line`) and the raw transcript close that gap — `GET /api/v1/fleet/playbook-runs/{run_id}` and the incident narrative's `TriageChapter`/`RemediationChapter`/`EscalationHop` all now carry `saw_signal_line` and `AgentTranscript` is the model's actual output, signal line included.

**3. `low_confidence` → `warnings` only, deliberately excluded from CLEAN.** Reuses the same 50% force-gate threshold as `gate_reason: "low_confidence"` above, but for a hop that never escalated:

```json
{
  "run_id":    "plr_f3b8d1e7",
  "status":    "resolved",
  "findings":  "Uptime is 3 minutes; possible recent restart.",
  "warnings": [
    "hop \"pbs_db_restart_triage\" (agent postgres_database_agent) resolved with a low-confidence diagnosis but did not escalate or transition"
  ]
}
```

Visibility only — never gates (same reasoning as `protocol_violation`) and unlike it, **does not** feed the CLEAN cert. This is deliberate, not an oversight: it's self-reported by the model and already substantially what the Evaluation stability axis measures (judge/confidence variance); counting it here too would double-count the same signal under two names.

**4. The fallback gate — opt-in and the only one of the four that actually gates.** Pass both `"gate_escalation": true` and `"remediation_series_id": "<series_id>"` on the *original* `/run` request and a hop that **genuinely omitted** the signal line (`SawSignalLine=false`) manufactures a `pending_gate` using that series as the forced target — instead of just warning, it pauses for operator approval, since the caller has now supplied a target to gate *into* (which the other three mechanisms never have):

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pbs_cache_miss_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string":     "prod-primary",
    "gate_escalation":       true,
    "remediation_series_id": "pbs_cache_miss_remediate"
  }'
```

```json
{
  "run_id":               "plr_a1c4e8b2",
  "status":               "pending_gate",
  "gate_type":             "transition",
  "transition_target":    "pbs_cache_miss_remediate",
  "escalation_findings":  "Cache hit ratio is 92.8%; sequential scans on test_large_table are the likely cause.",
  "remediation_preview":  { "series_id": "pbs_cache_miss_remediate", "name": "Cache Miss Remediation", "...": "..." },
  "protocol_violation":    true,
  "warnings": [
    "hop \"pbs_cache_miss_triage\" (agent postgres_database_agent) omitted required TRANSITION_TO/ESCALATE_TO signal"
  ]
}
```

Skipped in two independent cases: when `SawSignalLine=true` (the hop explicitly emitted `TRANSITION_TO: none`/`ESCALATE_TO: none` — a compliant, complete conclusion, not an omission — regardless of what `FINDINGS:` says) and when `FINDINGS:` recommends `monitor`/`no_changes_needed` (same escape hatch as the normal gate, nothing needs operator action either way). Before the `SawSignalLine` check existed here, an explicit `"none"` and a silently omitted line were indistinguishable to this block, so a hop that correctly concluded "nothing to hand off" still got a `pending_gate` manufactured against the caller's `remediation_series_id` — a target the model never proposed — misrepresenting its own conclusion as an unresolved handoff and logging a factually wrong "agent omitted TRANSITION_TO/ESCALATE_TO" warning. **Deduped against check 2 above**: when both fire on the same hop (as in the example — a `PlaybookType == "triage"` hop with `gate_escalation`+`remediation_series_id` both set), `warnings` gets exactly one protocol-violation entry, not two — the fallback gate only appends its own (differently-worded) message when check 2 didn't already cover the same fact, i.e. when `PlaybookType` isn't `"triage"`.

**Where this shows up later, beyond the live response**: `vault journeys` marks a `P` flag (alongside the existing `!`/`D`) and prints a boxed "PROTOCOL VIOLATION WARNING" in `vault journey <trace_id>` detail view; `vault incidents`/`GET /api/v1/incidents/{runID}` surfaces an inline `⚠ protocol violation` line under whichever chapter's hop violated the protocol, no separate Journey lookup required; `vault accuracy <fault-id>`'s `Signal types:` line breaks down exactly which of the unconditional signals (`objective_evidence:<signal>` — now signal-keyed, e.g. `objective_evidence:pod_restarted=3`, falling back to the flat `objective_evidence` bucket for older responses without `objective_evidence_signals` — `protocol_violation`, `target_drift`, `mismatch`, `unverified_evidence` (v0.28.0, content-provenance, primary-hypothesis only — see [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification); its sibling `unverified_evidence_secondary` is tracked in the same distribution but does not contribute to `warning_count`) and, for faulttest catalog runs specifically, `evidence_coverage_gap`/`evidence_unconfirmed` (v0.28.0, see [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis)); not `low_confidence` — see above) contributed to a cert's `warning_count`. `vault journey <trace_id>` also now fetches the raw `delegation_verification` event(s) directly and shows tool/value detail inline under each warning section — narrated-but-unconfirmed tool names under `!`, offending tool/connection-string pairs under `D` — instead of only the generic boilerplate text.

### Warning signals reference

The playbook-run response can carry several distinct warning/signal fields. They come from different mechanisms and don't all mean the same thing. This table is the map:

| Signal | Where it appears | Fires when | Self-reported or verified | Relationship to other signals |
|---|---|---|---|---|
| `gate_reason: "low_confidence"` | `pending_gate` response | Primary hypothesis `CONFIDENCE:` below 50% | Self-reported — the model writes this about its own diagnosis | Independently evaluated from objective evidence; combines with it via `+` (see below) |
| `gate_reason: "objective_evidence:<signal>"` | `pending_gate` response | A tool call in the hop produced real, code-derived evidence (e.g. `get_pods` showing a nonzero restart count or `OOMKilled`) | Verified — read directly from structured tool output, independent of the model's text | Independently evaluated from low confidence; combines with it via `+`, e.g. `"low_confidence+objective_evidence:pod_restarted"` |
| `gate_reason: "trust_not_earned"` | `pending_gate` response | The playbook's series_id has no fault-stability cert on record for the gateway's configured diagnosis model (`HELPDESK_MODEL_NAME`) with a `STABLE` verdict, a `CLEAN` verdict, *and* attribution consistency — see [`ATTRIBUTION_CERTS.md`](ATTRIBUTION_CERTS.md) for what earns each. Fails closed: never having been `faulttest run --repeat N`-certified for this model counts as unearned, not as a pass. | Verified — a real query against the cert store, not a per-run signal at all | Independently evaluated; combines with the other two via `+`. Bypassed by `skip_trust_gate: true` on the request — set automatically by faulttest's own calibration runs, since they're the ones trying to *establish* the cert this check depends on; never set this for a real incident. |
| `confidence_warning` | `pending_gate` response (any gate, requested or forced) | Primary hypothesis confidence below 70% or a competing hypothesis scores above 70% of the primary | Self-reported | Advisory only — never forces a gate by itself; can appear alongside any `gate_reason` value or none, whenever a gate fires for some other reason |
| `evidence_warnings` + `objective_evidence_signals` | Normal (non-`pending_gate`) response | A hop has real objective evidence but emits neither `TRANSITION_TO` nor `ESCALATE_TO` | Verified | **Structurally mutually exclusive with `pending_gate`/`gate_reason`** — a hop with no escalation signal always terminates the chain right there, so a later hop's gate can never fire in the same response. Not just "by convention" — the chain loop's own exit condition makes this impossible, not merely undesigned-for. `objective_evidence_signals` (the deduplicated signal names alone, e.g. `["oom_killed"]`) is populated here too, same as on the `gate_reason` path — see [Objective-evidence gate](#objective-evidence-gate) above. |
| `protocol_violation: true` + a matching `warnings` entry (`"...omitted required TRANSITION_TO/ESCALATE_TO signal"`) | Normal (non-`pending_gate`) response | A `PlaybookType == "triage"` hop resolved without emitting `TRANSITION_TO`/`ESCALATE_TO` **at all** — not even an explicit `"none"` | Verified — the parser (`parseAgentEscalation`'s `SawSignalLine`) distinguishes an omitted signal line from an explicit `"none"`, which are otherwise indistinguishable once resolved to an empty string | Unconditional — evaluated on every signal-less hop, not gated behind `gate_escalation`/`remediation_series_id` (unlike the fallback-gate below). No gate is forced (there is no next-hop target to gate into and forcing one would stall an unattended run with nothing to approve); instead the run's Journey gets a new `outcome: "protocol_violation"` (`GET /v1/journeys?outcome=protocol_violation`), tied at priority 9 with `unverified_claim`/`target_drift_detected` — same "don't trust this output as-is" tier, discoverable even with nobody watching a Decision Hub live. Also negates the fault's CLEAN cert on the next `faulttest --repeat N` recalibration (`hasCleanWarning` already detects this via the same message substring). |
| a `warnings` entry (`"...resolved with a low-confidence diagnosis but did not escalate or transition"`) | Normal (non-`pending_gate`) response | A hop resolved with primary hypothesis confidence below 50% (same threshold as `gate_reason: "low_confidence"`) but emitted no signal | Self-reported | Unconditional, visibility-only — never forces a gate (same reasoning as `protocol_violation` above: no target to gate into) and **does not** feed the CLEAN cert, consistent with `gate_reason: "low_confidence"`'s existing exclusion (self-reported, already captured by the separate Evaluation stability axis — counting it here too would double-count the same signal). |
| `target_drift` + `target_drift_detail` | Any response with a `connection_string` on the request | A real tool call in the run used a different `connection_string` than the run was invoked with | Verified — read directly from `tool_execution` audit events, independent of the model's text | Unconditional, runs before the crystal-ball branch. `target_drift_detail` is additive (attributes each divergent value to the tool call that produced it) — see [`MUTATION_TOOLS.md` §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope). **Now feeds the CLEAN cert** (`hasCleanWarning`/`warningTypesFor` in faulttest), same tier as `protocol_violation`/`evidence_warnings` — previously it was visible on the live response but silently excluded from calibration. |
| `policy_denials` | Any response | One or more `policy_decision` events with `effect="deny"` were recorded for the hop | Verified — read directly from `policy_decision` audit events | Unconditional, accumulated across every hop (primary + auto-chained). Not itself gated or CLEAN-tracked — purely structured visibility for a denial that would otherwise only be inferable from the agent's own prose. See [`MUTATION_TOOLS.md` §5.8](MUTATION_TOOLS.md#58-structured-policy-denial-visibility-checkpolicydenials). |
| `mismatch` + `narrated_not_confirmed` | Any response | A hop's `delegation_verification` event has `Mismatch=true` — the model narrated calling a tool (or claimed a write/destructive action) that produced no matching `tool_execution` event | Verified — read directly from `delegation_verification` audit events | Unconditional, accumulated across every hop. The orthogonal counterpart to `target_drift`: drift needs a *real* tool call at the *wrong* target; this needs a *claimed* tool call that never executed at all — a hop can trip either, both or neither. Previously visible only via an undetailed `X-Audit-Mismatch` response header that the playbook-run path never read. See [`MUTATION_TOOLS.md` §5.9](MUTATION_TOOLS.md#59-fabrication-risk-visibility-checkfabricationrisk). |
| `unverified_evidence` (v0.28.0) | Any response | A hop's `delegation_verification` event has a non-empty `UnverifiedEvidence` — an `EVIDENCE` quote on the report's **primary/root-cause hypothesis** didn't match, after normalization, any real `tool_execution` output for that hop | Verified — read directly from `tool_execution` audit events | Unconditional, accumulated across every hop. The content-level sibling of `mismatch`: that checks a claimed *action* really happened, this checks a claimed *fact* really came from somewhere real. Each entry is prefixed with its owning hypothesis's own text (`"<hypothesis text> — <quote>"`). **Warn-only as of 2026-09-08** — computed and surfaced everywhere, but no longer feeds the CLEAN cert (see [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis) for why). See [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification). |
| `unverified_evidence_secondary` (v0.28.0) | Any response | Same check as `unverified_evidence`, for a hypothesis the model itself **rejected** (non-primary) | Verified | Unconditional, accumulated across every hop, same labeling as `unverified_evidence`. Real fabrication, still worth knowing about, but **does not feed the CLEAN cert** — found live, a rejected hypothesis's invented detail was permanently withholding CLEAN from an otherwise correctly-attributed, STABLE diagnosis (the model's actual, acted-on conclusion was not built on the fabricated quote). See [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification). |
| `warnings` (general array; also carries the pre-existing opt-in fallback-gate's protocol-violation entry, e.g. `"...gate created from remediation_series_id"` and unrelated bookkeeping like `approval_mode` clamped due to insufficient roles) | Any response | Various gateway-level advisories, including the two new unconditional entries above | Mixed — some entries are bookkeeping, not evidence-based | The pre-existing fallback-gate entry only fires when `gate_escalation`+`remediation_series_id` are both set on the *original* request and manufactures a `pending_gate` using that series as the target — different from the two unconditional entries above, which fire regardless of request flags and never gate. Do not confuse any of this with [`CONSISTENCY.md`'s own `protocol_violations` tracking](CONSISTENCY.md#4-stable-vs-unstable-the-criteria) — same phrase, different mechanism: this is a live per-request signal (see [Decision flow](#decision-flow) above); that one aggregates across a `faulttest run --repeat N` calibration batch to compute a stability score. |

The triage run is recorded with `outcome: gate_pending`.   
The run ID is stable and can be used to retrieve the findings later via `GET /api/v1/fleet/playbook-runs/{run_id}` API call — this now also includes `gate_reason` (persisted on `PlaybookRun`, not just the ephemeral live response). Before this, `gate_reason` existed only in the single HTTP response body of the `/run` call itself; if that response wasn't captured (e.g. piped straight into a `jq` filter that discarded it), the reason a gate fired was permanently unrecoverable — not in the DB, not in the Decision Hub payload, nowhere.   

It also survives `proceed-escalation`: resolving a gate (approved or denied) preserves the original `gate_reason` on the record rather than clearing it, since the field is most useful to have queryable *after* the gate has been acted on, not just while it's pending.


### Troubleshooting warning signals

A quick reference for what to check first when a specific signal fires — grounded in real root causes found during manual verification of this system, not hypothetical failure modes. Co-located with the reference table above rather than a separate document, so it can't silently drift out of sync as signals are added or change shape.

| Signal | Likely root cause(s) | First thing to check |
|---|---|---|
| `objective_evidence:<signal>` (gated or `evidence_warnings`) | The playbook's guidance doesn't tell the model what to do with this specific tool evidence or the model saw the evidence and didn't connect it to the diagnosis. | `vault journey <trace_id>` for the raw evidence event's `signal`/`detail`; compare against the playbook's `FINDINGS:` template — does it have a structured field for this evidence category at all? |
| `protocol_violation` | The model's response was truncated (hit a token limit) before reaching the required trailing `TRANSITION_TO:`/`ESCALATE_TO:` lines or it got derailed by an unexpected finding (e.g. "ticket said X, but I found Y") and never returned to the required output format. | Fetch the persisted `agent_transcript` via `GET /api/v1/fleet/playbook-runs/{run_id}` — the raw, un-stripped text. Check whether it's genuinely cut off mid-sentence (token limit — a config/infra fix) or complete-but-noncompliant (a prompt/guidance gap). |
| `target_drift` (+ `target_drift_detail`) | The `connection_string`/`namespace` in the request is an alias the resolution layer doesn't recognize (e.g. a Docker container name rather than the infra config's canonical key) — the agent or the model from prompt context, fell back to a different real, known server instead. | `vault journey <trace_id>` shows `tool → connection_string` pairs directly under TARGET DRIFT WARNING. Confirm the request's target actually resolves against infra config — see [`MUTATION_TOOLS.md` §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope) for exactly which forms resolve (key, `name`, `container_name`). |
| `mismatch` (+ `narrated_not_confirmed`) | Usually one of two things: (1) the target didn't resolve at all, so the tool call hard-rejected before ever executing and the model fabricated a plausible-sounding result instead of reporting the failure; or (2) genuine model unreliability. **A useful elimination**: if `mismatch` fired, a `policy_decision` denial has *already been ruled out* as the explanation — the narration check is suppressed whenever a real denial exists for the hop (see [§5.7](MUTATION_TOOLS.md#57-narrated-but-unconfirmed-tool-calls-read-action-coverage)), so seeing `mismatch=true` means something else is going on, not a policy config issue. | `vault journey <trace_id>` shows narrated tool names under FABRICATION WARNING. Check whether the connection target resolves at all (same check as `target_drift`, above) before assuming pure model unreliability. |
| `policy_denials` | Not itself a CLEAN failure — structured context explaining why a tool call didn't happen, most commonly a missing `X-Purpose` header or a role/resource-tag mismatch in the policy file. | Read `message` directly on the response — it self-describes what was blocked. Cross-check the request's `X-Purpose` header and the resource's tags against the policy rules. |
| `unverified_evidence` / `unverified_evidence_secondary` | The model quoted something that isn't literally in any tool's recorded output — either genuinely invented, a paraphrase instead of a verbatim quote or (fixed 2026-09-07) a compound quote joining two real facts with "and"/"," that used to get flagged as one indivisible blob even when every part was real. Truncated tool output (long logs) can also hide a real quote past the recorded window. | The flagged quote is printed inline (`vault incidents`/live response), already labeled with its owning hypothesis's text — no extra lookup needed. If `unverified_evidence_secondary` (non-primary hypothesis) fired, the primary conclusion is unaffected and CLEAN isn't blocked; if `unverified_evidence` (primary) fired, check whether the quote is a paraphrase (tighten the playbook's `EVIDENCE:` instruction) or genuinely fabricated (a model-reliability finding). |
| `gate_reason: "low_confidence"` / `confidence_warning` | Self-reported by the model — genuinely ambiguous evidence, not a code-level bug. Deliberately excluded from CLEAN; tracked instead by the Evaluation stability axis (judge/confidence variance across repeated runs). | `vault accuracy <fault-id>` for judge/confidence variance history. Consistently low confidence on the *same* fault across repeats points to a prompt/guidance gap, not one-off ambiguity. |
| `gate_reason: "trust_not_earned"` | No cert with a `STABLE` verdict, a `CLEAN` verdict, *and* attribution consistency exists yet for this playbook series under the currently-configured diagnosis model — a bootstrapping state, not a failure. | Run `faulttest run <fault-id> --repeat N` to establish a cert or check `vault list`/`vault accuracy` for current cert status by model. |

### Proceeding through the gate

Call `POST /api/v1/fleet/playbook-runs/{run_id}/proceed-escalation` with your decision:

```bash
# Approve — choose how closely to watch the remediation
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/proceed-escalation \
  -H "Content-Type: application/json" \
  -d '{
    "resolution":       "approved",
    "resolved_by":      "alice",
    "approval_mode":    "review",
    "reason":           "PID 867 confirmed idle-in-tx in pg_stat_activity — safe to terminate",
    "connection_string": "prod-primary"
  }'

# Deny — no remediation runs; triage run is marked abandoned
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/proceed-escalation \
  -H "Content-Type: application/json" \
  -d '{"resolution": "denied", "resolved_by": "alice", "reason": "Deferring to on-call DBA — session may have uncommitted writes from a migration."}'
# → {"status": "denied", "run_id": "plr_a3f7c1b2"}
```

`connection_string` and `namespace` are optional; when omitted, the remediation runs against the triage run's own. When given, they must name the **same target** the run diagnosed: the infra config key, display name, container name or a DSN for the same host, port and dbname are all accepted (user, password and field order don't matter). A different target is refused with `409 Conflict` before anything is recorded and the gate stays pending. An approval can't retarget a remediation: the gate was raised on a diagnosis of one server, so to remediate another, start a new triage against it. *Added in v0.32*, after a live test approved a VM's gate with the Docker fixture's connection string and the restore ran on Docker.

`resolved_by` is optional; it defaults to the `X-User` request header if omitted. `reason` is optional; when provided it is stored in the `gate_acknowledged` audit event and surfaced as `resolved_reason` in the Decision Hub:

```bash
curl -s http://localhost:8080/api/v1/decisions/gate:plr_a3f7c1b2 \
  | jq '.extra.resolved_reason'
# → "PID 867 confirmed idle-in-tx in pg_stat_activity — safe to terminate"
```

The `approval_mode` you choose at the gate applies to the remediation playbook only:

| Choice | Effect on remediation |
|---|---|
| `manual` | Prompt for every step (read-only and write/destructive) |
| `review` | Auto-approve read steps; prompt for write/destructive |
| `auto` | Auto-approve all steps |
| `session` | Use a pre-created approval session token |

When `resolution: "approved"`, the response is whatever the remediation playbook returns — `200` with findings for `execution_mode: agent` or `202 pending_approval` for `execution_mode: agent_approve`. Standard approval loops apply from there.

The gateway emits a `gate_acknowledged` audit event recording the operator's identity, resolution, chosen approval mode, optional reason and any confidence warning. The triage run outcome is updated to `"transitioned"` for transition gates or `"escalated"` for escalation gates. Once resolved, the `reason` is available at any time via `GET /api/v1/decisions/gate:{runID}` in the `extra.resolved_reason` field.

### Approving a point-in-time restore

The gate into `pbs_pgbackrest_pitr_remediate` (reason `recovery_target_required`) is the one gate that needs more
than a yes. No approval mode, `force` and `skip_trust_gate` included, passes it; the remediation cannot be
started directly (`409`); and the body must carry the plan that was reviewed:

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/proceed-escalation \
  -H "Content-Type: application/json" \
  -d '{
    "resolution":            "approved",
    "resolved_by":           "alice",
    "approval_mode":         "auto",
    "recovery_target":       {"type": "time", "value": "2026-10-28T14:05:00Z"},
    "plan_digest":           "3c7ae8cf0d79ffd9",
    "acknowledge_data_loss": true,
    "allow_stop_serving":    true
  }'
```

| Field | Rule |
|---|---|
| `recovery_target` | Required. Must equal the target the run was started with (`409` otherwise): it cannot be changed once set |
| `plan_digest` | Required. The 16-character `plan_digest` of the `plan_point_in_time_recovery` result you read, not the one the model reported |
| `acknowledge_data_loss` | Required `true`: everything committed after the target is discarded |
| `allow_stop_serving` | Only for an instance that is serving. Approving the target does not imply it |

Each is a `400` when missing; a refusal records nothing and calls no agent. A denial needs none of them. The full
procedure, including how to read the plan, is in [PITR.md](PITR.md#4-operating-it).

### Relationship to the two-playbook split

The gate is complementary to — not a replacement for — the triage + remediation playbook pair. Triage and remediation playbooks remain separate, composable artifacts. The gate is a request-level option that adds a human checkpoint at the handoff. `prior_run_id` threading is automatic: the remediation playbook always starts with the full triage findings in context.

### faulttest flags

Two faulttest CLI flags exercise the gate path:

| Flag | Effect |
|---|---|
| `--gate-escalation` | Adds `"gate_escalation": true` to every PlaybookRun request so the gateway intercepts `TRANSITION_TO` and `ESCALATE_TO` signals at the phase boundary. |
| `--emit-and-wait` | Replaces TTY prompts with HTTP polling: gate polls until externally resolved; step approvals use the audit service long-poll. Safe in K8s Jobs and Docker containers. |

```bash
go run ./testing/cmd/faulttest run \
  --ids db-tx-lock-chain-blocker --external --conn faulttest-db \
  --via-gateway --gateway http://localhost:8080 \
  --remediate --gate-escalation --emit-and-wait \
  --approval-mode manual --audit-url http://localhost:7070
# → logs "Gate pending — resolve_url=..." and polls until resolved externally
```

### Gate notifications

When a gate fires, the gateway can push a notification to a webhook or email. Configure via environment variables:

| Variable | Description |
|---|---|
| `HELPDESK_DECISION_WEBHOOK` | Webhook URL; Slack incoming webhooks are auto-detected and formatted |
| `HELPDESK_DECISION_WEBHOOK_SECRET` | HMAC-SHA256 key for `X-Helpdesk-Signature` request signing |
| `HELPDESK_BASE_URL` | Gateway public URL; used to build absolute resolve links in notifications |

See [docs/DECISIONS.md](DECISIONS.md) for the full webhook payload shape, Slack detection, HMAC signing and email configuration.

### Git opt-in

Operators can resolve a gate by merging a specially-named branch:

```
approved/gate/{runID}   → approved
```

Register `POST /api/v1/webhooks/git` as a webhook in your git provider and set `HELPDESK_GIT_WEBHOOK_SECRET`. Works with GitHub, GitLab, Gitea and any provider that sends merge events. See [docs/DECISIONS.md — Git webhook adapter](DECISIONS.md#git-webhook-adapter-opt-in) for full setup.

---

## Step-approval gate

The step-approval gate is a per-action checkpoint **within** a running playbook. Where the [informed gate](#informed-gate) sits at the macro boundary between a triage playbook and its remediation counterpart, the step-approval gate sits inside the remediation playbook itself — pausing before each consequential tool call and requiring explicit human sign-off before the agent proceeds.

The two gates are complementary: the informed gate controls whether remediation starts at all; the step-approval gate controls which individual actions execute once it has.

### When it fires

The step-approval gate is active when a playbook runs in `execution_mode: agent_approve`. In that mode, the re-planning LLM proposes one action at a time. Each proposal is compared against the active policy. If the proposed action's class (`read`, `write` or `destructive`) matches a policy rule with `effect: approve`, the gateway holds the action and returns HTTP 202 with `"status": "pending_approval"`.

Read-class actions pass through automatically in `review` mode; write and destructive actions always require explicit approval. In `manual` mode every step — including reads — requires approval.

```yaml
# policies.yaml — surfaces the step-approval gate for write and destructive actions
policies:
  - name: require-approval
    rules:
      - action_classes: [write, destructive]
        effect: approve
```

Enable agent_approve mode per-request:

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pbs_connection_remediate/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "prod-primary",
    "approval_mode":     "review"
  }'
```

Or set `HELPDESK_APPROVAL_ENABLED=true` on the agent to make `review` the default for all runs through that agent.

### `pending_approval` response

```json
{
  "run_id":                 "plr_c4d9e2f1",
  "status":                 "pending_approval",
  "approval_id":            "apr_7a3b1c8d",
  "effective_approval_mode": "review",
  "step": {
    "index":        1,
    "agent":        "db-agent",
    "tool":         "terminate_idle_connections",
    "args":         { "connection_string": "prod-primary", "max_idle_secs": 300 },
    "reason":       "17 connections idle > 5 min are saturating the pool; terminating them will free capacity immediately.",
    "action_class": "destructive"
  }
}
```

`step.tool` — the exact tool that will run.
`step.action_class` — `"read"`, `"write"` or `"destructive"`. Destructive actions have no automatic rollback.
`step.reason` — the re-planner's explanation for why this step is needed at this point.
`approval_id` — reference key for the Decision Hub and audit trail.

The approval record is also queryable immediately:

```bash
curl -s http://localhost:8080/api/v1/decisions/step_approval:plr_c4d9e2f1 \
     -H 'Authorization: Bearer <api-key>' | jq '.extra'
```

### Approving or denying a step

Call `POST /api/v1/fleet/playbook-runs/{runID}/proceed`:

```bash
# Approve — agent executes the step and proposes the next one
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_c4d9e2f1/proceed \
  -H "Content-Type: application/json" \
  -d '{
    "resolution":  "approved",
    "resolved_by": "alice",
    "step_index":  1,
    "reason":      "Confirmed: connections are idle, no uncommitted writes."
  }'

# Deny — the run is marked denied and stops immediately
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_c4d9e2f1/proceed \
  -H "Content-Type: application/json" \
  -d '{
    "resolution":  "denied",
    "resolved_by": "alice",
    "step_index":  1,
    "reason":      "Session 42 has uncommitted writes from a migration — do not terminate."
  }'
```

On `approved`, the gateway executes the tool call, records the result and immediately returns the next `pending_approval` response (or `"status": "complete"` if the playbook is done). The loop continues until completion or denial.

On `denied`, the run stops. No further steps execute. The denial and reason are recorded in the audit trail and surfaced in the Decision Hub.

`step_index` must match the `step.index` in the `pending_approval` response. Stale approvals (wrong index) are rejected — this prevents a race where an operator approves a step that the agent has already moved past.

### Bypassing the gate with `approval_mode: force`

`approval_mode: force` is the highest-privilege approval mode. Its effect depends on the playbook's `execution_mode`:

- **`execution_mode: agent`** (triage, diagnostics): `force` allows all tool calls — including write and destructive — to execute without the policy-level `pending_approval` pause. No step-approval gate fires.
- **`execution_mode: agent_approve`** (remediation): `force` does **not** skip the per-step approval loop. The re-planning LLM still proposes one action at a time and each requires an explicit `/proceed` call. What `force` adds here is the ability to chain through `approval_mode: manual` playbooks that `auto` cannot reach (see `canAutoChain`).

In both modes, `force` is subject to clamping via `approval_override_roles` (see below).

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pbs_connection_remediate/run \
  -H "Content-Type: application/json" \
  -H "X-User: alice@example.com" \
  -d '{
    "connection_string": "prod-primary",
    "approval_mode":     "force"
  }'
```

The `effective_approval_mode` field in the response reflects the mode that actually ran — always check it rather than assuming your requested mode was accepted.

**`force` does not bypass the [informed gate](#informed-gate).** If `gate_escalation: true` is also set, the phase-boundary gate still fires and waits for `proceed-escalation` before remediation starts. The step-approval gate inside the remediation playbook is then skipped, but the operator still reviewed the triage findings first.

#### Clamping

If `approval_override_roles` is configured on the target database entry in `infrastructure.json`, the gateway silently clamps the requested mode back to the playbook's declared mode when the caller lacks one of those roles:

```json
{
  "db_servers": {
    "prod-primary": {
      "connection_string": "...",
      "approval_override_roles": ["dba_lead", "oncall_senior"]
    }
  }
}
```

A caller without `dba_lead` or `oncall_senior` who requests `force` (or any mode stricter than the playbook's floor) receives the clamped mode with a warning in the response:

```json
{
  "effective_approval_mode": "review",
  "warnings": [
    "approval_mode clamped to \"review\": override to \"force\" requires one of roles [dba_lead oncall_senior] (caller: bob@example.com)"
  ]
}
```

The run still proceeds — clamping is non-fatal. When `approval_override_roles` is absent or empty on the db entry, there is no clamping and any caller can request `force`.

In faulttest, pass `--approval-mode force` and `--operator alice@example.com` (sets the `X-User` header). Alice must carry the required role in `users.yaml` to avoid being clamped.

### Non-TTY environments

In K8s Jobs, CI pipelines or Docker containers there is no terminal for interactive prompts. Pass `--emit-and-wait` to faulttest (or set `emit_and_wait: true` in the harness config) to switch to HTTP long-poll mode:

```bash
go run ./testing/cmd/faulttest run \
  --ids db-tx-lock-chain-blocker --external --conn faulttest-db \
  --via-gateway --gateway http://localhost:8080 \
  --remediate --approval-mode review --emit-and-wait \
  --audit-url http://localhost:7070
# → logs "Step approval pending — approval_id=apr_7a3b1c8d" and polls auditd
#   until an external actor calls /proceed
```

The `--emit-and-wait` flag also applies to [informed gate](#informed-gate) polling (`--gate-escalation`). Both flags can be combined.

---

## API

All Playbook endpoints are accessible via the Gateway on port 8080. The Gateway proxies CRUD and activation calls to auditd; the import endpoint is handled entirely within the Gateway (no auditd round-trip for the LLM extraction path).

### List Playbooks

```
GET /api/v1/fleet/playbooks
```

Returns the active version of every Playbook (system and user) ordered by creation time.

```bash
curl http://localhost:8080/api/v1/fleet/playbooks | jq .playbooks
```

**Query parameters:**

| Parameter | Default | Description |
|---|---|---|
| `active_only` | `true` | Set to `false` to include all versions in a series, not just the active one |
| `include_system` | `true` | Set to `false` to hide system Playbooks |
| `series_id` | — | Filter to a single series (all versions when combined with `active_only=false`) |

```bash
# All versions of a specific series
curl "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_vacuum_triage&active_only=false"

# User-authored only
curl "http://localhost:8080/api/v1/fleet/playbooks?include_system=false"
```

Response:
```json
{
  "playbooks": [
    {
      "playbook_id":    "pb_a1b2c3d4",
      "series_id":      "pbs_vacuum_triage",
      "name":           "Vacuum & Bloat Triage",
      "version":        "1.0",
      "is_active":      true,
      "is_system":      true,
      "source":         "system",
      "problem_class":  "capacity",
      "execution_mode": "fleet",
      "entry_point":    false,
      "description":    "...",
      "guidance":       "...",
      "symptoms":       ["..."],
      "escalation":     ["..."],
      "created_at":     "2026-04-02T00:00:00Z",
      "updated_at":     "2026-04-02T00:00:00Z",
      "stats": {
        "series_id":       "pbs_vacuum_triage",
        "total_runs":      12,
        "resolved":        10,
        "escalated":        1,
        "abandoned":        1,
        "resolution_rate":  0.833,
        "escalation_rate":  0.083,
        "last_run_at":     "2026-04-03T10:05:00Z",
        "feedback_count":   4,
        "correct_count":    4,
        "accuracy_rate":    1.0
      }
    }
  ]
}
```

The `stats` field is included inline on every Playbook that has at least one recorded run. It is `null` / omitted for Playbooks that have never been run. Stats are series-wide (all versions of a Playbook combined). To get stats for a specific Playbook separately, use `GET /api/v1/fleet/playbooks/{playbookID}/stats`.

### Get a Playbook

```
GET /api/v1/fleet/playbooks/{playbookID}
```

Returns a single Playbook by its `playbook_id`. Returns `404` if not found.

### Create a Playbook

```
POST /api/v1/fleet/playbooks
```

Creates a new Playbook. `name` and `description` are required.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks \
  -H "Content-Type: application/json" \
  -d '{
    "name":          "weekly-staging-health",
    "description":   "Check connection health and table statistics on all staging databases",
    "target_hints":  ["staging"],
    "problem_class": "availability",
    "symptoms":      ["connection timeouts", "high error rate on staging"],
    "guidance":      "Start with check_connection. High dead-tuple counts on staging often mean autovacuum is disabled for testing — confirm before escalating.",
    "escalation":    ["active_connections >= max_connections"],
    "author":        "alice@example.com",
    "version":       "1.0"
  }'
```

Response: `201 Created` with the full Playbook object. A `series_id` and `playbook_id` are generated automatically. `is_active` is set to `true`.

To create a second version in an existing series, include `series_id` in the body. The new version starts inactive:

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks \
  -H "Content-Type: application/json" \
  -d '{
    "series_id":   "pbs_a1b2c3d4",
    "name":        "weekly-staging-health",
    "description": "Check connection health, table stats and replication on all staging databases",
    "version":     "1.1",
    "guidance":    "Also run get_replication_status if the server has replicas.",
    "author":      "alice@example.com"
  }'
```

### Update a Playbook

```
PUT /api/v1/fleet/playbooks/{playbookID}
```

Replaces all fields of an existing Playbook. Omitting an optional field clears it. Returns `404` if not found. Returns `400` for system Playbooks (`is_system=true`).

```bash
curl -s -X PUT http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4 \
  -H "Content-Type: application/json" \
  -d '{
    "name":        "weekly-staging-health",
    "description": "Check connection health and table statistics on all staging databases",
    "guidance":    "Run get_vacuum_status if table stats show bloat ratio > 20%.",
    "version":     "1.1"
  }'
```

### Activate a version

```
POST /api/v1/fleet/playbooks/{playbookID}/activate
```

Atomically promotes a Playbook version to active within its series, deactivating all other versions. Idempotent: activating an already-active Playbook is a no-op. Returns `404` if not found, `400` for system Playbooks.

```bash
# Promote v2 — v1 automatically becomes inactive
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_v2id/activate | jq .is_active
```

Response: `200 OK` with the now-active Playbook object.

### Delete a Playbook

```
DELETE /api/v1/fleet/playbooks/{playbookID}
```

Deletes a Playbook version. Returns `204 No Content` on success, `404` if not found, `400` for system Playbooks.

### Run a Playbook

```
POST /api/v1/fleet/playbooks/{playbookID}/run
```

Executes the Playbook. Behaviour depends on `execution_mode`:

**`execution_mode: fleet` (default)** — generates a fresh fleet plan from the Playbook's `description` and `guidance` and returns a `FleetPlanResponse` (same shape as `POST /api/v1/fleet/plan`). Requires LLM configuration.

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/run \
  | jq -r '.job_def_raw' > /tmp/plan.json

# Review the plan, then execute:
./fleet-runner --job-file /tmp/plan.json --dry-run
./fleet-runner --job-file /tmp/plan.json
```

**`execution_mode: agent`** — routes to the database agent as an agentic triage session. The agent gathers evidence, forms ranked hypotheses with confidence scores, backs out when evidence contradicts a hypothesis and returns a structured diagnosis with recommended (not executed) remediation steps. Returns the same response shape as `POST /api/v1/query`.

**`execution_mode: agent_approve`** — the gateway drives a step-by-step execution loop with per-step operator approval. The LLM proposes a single action at a time, the gateway surfaces it to the operator and after the operator approves, the gateway executes the tool directly and re-plans based on the result. No action is executed without explicit approval. Returns `202 Accepted` with a `pending_approval` status rather than a final result. See [agent_approve execution mode](#agent_approve-execution-mode) below.

Optional request body:

| Field | Description |
|---|---|
| `connection_string` | PostgreSQL DSN for the target database |
| `namespace` | K8s namespace for the target — analogous to `connection_string`, for playbooks whose `agent_name` is `k8s_agent`. In `agent_approve` mode this value is forcibly injected into every proposed tool call's `args.namespace`, overriding whatever the agent proposes — the target is authoritative from the request, never inferred from free text. |
| `context` | Free-form operator context (server name, symptoms, recent changes, relevant log lines) |
| `context_id` | A2A session ID for multi-turn continuity within an existing session |
| `prior_run_id` | `plr_*` run ID of a previous investigation to continue from (see [Continuity threading](#continuity-threading)) |
| `approval_mode` | `auto`, `session`, `manual` or `force` — controls tool-call gating and chaining eligibility (see [Approval modes](#approval-modes)) |
| `approval_session` | Required when `approval_mode=session`. The `aps_*` session ID from `POST /v1/approval/sessions` on auditd |
| `trigger_context` | The original alert text or event description that initiated this run. Persisted on the run record and surfaced in the incident narrative under `Triggered by:`. Use this to thread the original PagerDuty/OpsGenie alert body into the audit trail. |

```bash
# Triage a down database (agent mode)
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{"connection_string":"postgres://prod-db.example.com/app","context":"pod in CrashLoopBackOff since 10:00 UTC"}' \
  | jq .text

# Include the originating alert so the audit trail shows what triggered the run
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "postgres://prod-db.example.com/app",
    "context": "pod in CrashLoopBackOff since 10:00 UTC",
    "trigger_context": "PagerDuty: connection count exceeded 90% threshold on prod-pg-01"
  }' \
  | jq .text
```

**Run recording** — every `/run` call records a `PlaybookRun` entry in auditd before the LLM or agent is invoked. The run starts with `outcome=unknown`. For agent-mode runs the Gateway parses the agent's structured response and updates the outcome automatically — see [Structured escalation signal](#structured-escalation-signal). Operators can always override the outcome via `PATCH /playbook-runs/{runID}`. See [Run tracking](#run-tracking) below.

**Requires-evidence warnings** — if the Playbook has `requires_evidence` patterns and the provided `context` does not contain matching log lines or error text, the response includes a `warnings` array:

```json
{
  "text": "...",
  "warnings": [
    "expected evidence pattern not found in provided context: \"FATAL.*invalid value for parameter\""
  ]
}
```

Warnings are soft — execution is not blocked. They signal that you may be running the wrong Playbook for the observed failure mode. Providing relevant log lines in `context` removes the warning if the pattern matches.

See [FLEET.md](FLEET.md#natural-language-job-planner) for full fleet planner semantics.

---

## Run tracking

Every call to `POST /run` writes a `PlaybookRun` record to auditd before routing to the fleet planner or database agent. This gives operators a complete audit trail of what was investigated, when and with what outcome.

### Run lifecycle

**Fleet mode:**
```
POST /run → outcome=unknown (run recorded)
                    ↓
       operator reviews plan, executes via fleet-runner
                    ↓
PATCH /playbook-runs/{runID} → outcome=resolved|escalated|abandoned
```

**Agent mode:**
```
POST /run → outcome=unknown (run recorded)
                    ↓
       agent investigates, emits FINDINGS / TRANSITION_TO or ESCALATE_TO signal
                    ↓
       gateway parses signal → outcome auto-updated (resolved|transitioned|escalated|unknown)
                    ↓
       operator reviews diagnosis — may patch outcome to correct it
```

**Agent-approve mode:**
```
POST /run → 202 Accepted
  {status: "pending_approval", run_id, step: {tool, args, reason}, approval_id}
                    ↓
       operator reviews proposed step (tool + args + reason)
                    ↓
POST /proceed {resolution: "approved", step_index: N, resolved_by: "alice"}
  → gateway executes tool via direct dispatch
  → LLM re-plans based on result
  → returns next step OR {status: "complete", summary}
                    ↓
       repeat until status="complete" or operator denies a step
```

For agent-mode runs the Gateway parses the agent's structured response (see [Structured escalation signal](#structured-escalation-signal)) and calls `PATCH /playbook-runs/{runID}` automatically once the agent session completes. `findings_summary` and `escalated_to` are populated from the agent's output. Operators can always override via a manual PATCH.

The Gateway records run start **synchronously** and run completion **asynchronously** (best-effort, 5 s timeout). If completion recording fails, the run remains at `outcome=unknown` — this is visible in `/stats` as the `abandoned` bucket if the operator patches it or remains `unknown` until corrected.

### Get a specific run

```
GET /api/v1/fleet/playbook-runs/{runID}
```

Returns a single `PlaybookRun` by its `run_id`. Use this to retrieve the full record after an agent session completes — in particular `findings_summary` and `escalated_to`, which are populated automatically from the agent's structured response.

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c | jq '{outcome, findings_summary, escalated_to}'
```

Returns `404` if the run ID is not found.

### List runs for a Playbook

```
GET /api/v1/fleet/playbooks/{playbookID}/runs
```

Returns the most recent runs for a specific Playbook ID (not series-wide), most recent first. Default limit is 20, maximum 100.

```bash
curl -s http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/runs | jq .
```

Response:

```json
{
  "runs": [
    {
      "run_id":          "plr_3f7a2b1c",
      "playbook_id":     "pb_a1b2c3d4",
      "series_id":       "pbs_vacuum_triage",
      "execution_mode":  "fleet",
      "outcome":         "resolved",
      "operator":        "alice@example.com",
      "started_at":      "2026-04-03T10:00:00Z",
      "completed_at":    "2026-04-03T10:05:00Z"
    }
  ],
  "count": 1
}
```

### Get run statistics

```
GET /api/v1/fleet/playbooks/{playbookID}/stats
```

Returns aggregated outcome statistics for the **series** the Playbook belongs to (i.e. all versions of the Playbook combined). Returns `404` if the Playbook ID is not found.

```bash
curl -s http://localhost:8080/api/v1/fleet/playbooks/pb_a1b2c3d4/stats | jq .
```

Response:

```json
{
  "series_id":       "pbs_vacuum_triage",
  "total_runs":      47,
  "resolved":        38,
  "escalated":        6,
  "abandoned":        3,
  "resolution_rate":  0.809,
  "escalation_rate":  0.128,
  "last_run_at":     "2026-04-03T10:05:00Z",
  "feedback_count":  12,
  "correct_count":   11,
  "accuracy_rate":    0.917
}
```

Use `resolution_rate` to identify Playbooks that frequently escalate — a low rate often signals that the Playbook's guidance or escalation conditions need tuning.

### Record an outcome

```
PATCH /api/v1/fleet/playbook-runs/{runID}
```

Updates an existing run with its final outcome. Called by operators after reviewing the agent's diagnosis or confirming a fleet plan resolved the issue.

| Field | Required | Description |
|---|---|---|
| `outcome` | yes | `resolved` \| `diagnosed` \| `no_action` \| `escalated` \| `abandoned` \| `unknown` (see [Run outcomes](#run-outcomes)) |
| `escalated_to` | no | Series ID (`pbs_*`) of the next Playbook if outcome is `escalated` |
| `findings_summary` | no | Free-form summary of what was found and recommended |

```bash
# Mark a run as resolved
curl -s -X PATCH http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c \
  -H "Content-Type: application/json" \
  -d '{"outcome":"resolved","findings_summary":"Autovacuum was disabled on accounts table. Re-enabled and ran VACUUM ANALYZE."}'

# Mark a run as escalated to a follow-on Playbook
curl -s -X PATCH http://localhost:8080/api/v1/fleet/playbook-runs/plr_8c9d2e3f \
  -H "Content-Type: application/json" \
  -d '{"outcome":"escalated","escalated_to":"pbs_db_config_triage","findings_summary":"Logs show FATAL: invalid value for parameter max_connections."}'
```

Returns `204 No Content` on success.

### Run events (chain of thought)

```
GET /api/v1/fleet/playbook-runs/{runID}/events
```

Returns the chain-of-thought audit events for a run in chronological order — agent reasoning, tool executions and policy decisions. Events are sourced from the audit trail using the run's `trace_id`. Returns an empty array when `trace_id` is absent (fleet-mode runs or runs predating chain-of-thought capture).

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/events \
  | jq '[.[] | {event_type, timestamp, output: .output.response}]'
```

**Query parameters:**

| Parameter | Default | Description |
|---|---|---|
| `types` | `agent_reasoning,tool_execution,policy_decision` | Comma-separated event types to include |
| `limit` | `500` | Maximum number of events |

Returns `404` if the run ID is not found.

### Operator feedback

After an incident resolves, operators can record whether the agent's diagnosis was correct. This closes the accuracy measurement loop: the Vault knows the resolution rate (how often remediation succeeded) and feedback tells it the diagnosis rate (how often the root-cause hypothesis was right in the first place).

```
POST /api/v1/fleet/playbook-runs/{runID}/feedback
GET  /api/v1/fleet/playbook-runs/{runID}/feedback[?feedback_type=triage&feedback_time=post_incident]
```

```bash
# Submit post-incident feedback after a resolved incident
curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/feedback \
  -H "Content-Type: application/json" \
  -d '{
    "feedback_type":  "triage",
    "feedback_time":  "post_incident",
    "verdict_correct": true,
    "verdict_notes":   "PID 867 held ShareLock on transaction 9823 — idle in transaction for 47 seconds",
    "operator":        "alice@example.com"
  }'

# Retrieve post-incident feedback (default when no query params are supplied)
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/feedback | jq .

# Retrieve at-gate feedback submitted when the gate was approved or denied
curl -s "http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/feedback?feedback_type=triage&feedback_time=at_gate" | jq .
```

Each `(run_id, feedback_type, feedback_time)` triple is stored as a separate row — submitting at-gate and post-incident feedback for the same run does not overwrite either entry. Resubmitting the *same* triple updates that row (upsert semantics). `GET` returns `404` when no matching row exists.

**`RunFeedback` object:**

| Field | Type | Description |
|---|---|---|
| `run_id` | string | The run the feedback refers to |
| `feedback_type` | string | `"triage"` (default) or `"remediation"` — what phase is being evaluated |
| `feedback_time` | string | `"post_incident"` (default) or `"at_gate"` — when feedback was collected |
| `series_id` | string | Playbook series (auto-populated from the run record if omitted from the body) |
| `verdict_correct` | bool \| null | `true` = the agent's assessment was correct; `false` = wrong hypothesis; `null` (omitted) = not assessed |
| `verdict_notes` | string | What was actually correct, in the operator's own words |
| `operator` | string | Who submitted the feedback (falls back to `X-User` header) |
| `submitted_at` | RFC3339 | When the feedback was submitted |

Accuracy aggregates (across all runs in a series with `verdict_correct` set for `feedback_type=triage, feedback_time=post_incident`) are included in `GET /api/v1/fleet/playbooks/{id}/stats` — see `PlaybookRunStats` below.

### Diagnosis accuracy and what counts toward it

**What accuracy measures**

`accuracy_rate` in `PlaybookRunStats` answers one question: when the agent named a root cause, was it right? It is computed from `(triage, post_incident)` feedback rows that have an explicit `verdict_correct` value — either `true` or `false`. Runs with no feedback or entries where `verdict_correct` is omitted, do not affect the rate.

This is entirely separate from `resolution_rate`, which measures whether the database recovered after remediation. The two signals are independent:

| | Remediation succeeded | Remediation failed |
|---|---|---|
| **Diagnosis correct** | Ideal: agent understood the problem and the right action fixed it | Tooling gap: agent knew what was wrong but the playbook lacked an effective action |
| **Diagnosis wrong** | Blind fix: a broad action happened to clear the symptom — will fail when the fault pattern changes | Both wrong: misdiagnosis led to an ineffective action |

A system with high resolution rate and low accuracy is fixing things by brute force. That pattern breaks as soon as the fault requires a targeted response. Tracking both signals independently tells you whether to tune the playbook's diagnostic guidance or its remediation actions.

**What counts toward accuracy**

Two sources contribute `verdict_correct=false` entries for `(triage, post_incident)`:

1. **Explicit post-incident feedback** — submitted by an operator via `POST .../feedback` after reviewing the incident outcome. This is the primary signal and supports both `true` and `false` values with an optional free-text `verdict_notes`.

2. **Gate denial auto-submission** — when an operator denies the gate via `POST .../proceed-escalation` with `resolution: "denied"`, the gateway automatically submits a `RunFeedback` entry with `feedback_type=triage`, `feedback_time=at_gate` and `verdict_correct=false`. The denial `reason`, if provided, is stored as `verdict_notes`. This captures the implicit signal — an operator reviewing triage findings and deciding not to proceed is a reliable indicator that the diagnosis was unconvincing or wrong.

   ```bash
   # This denial automatically records verdict_correct=false (triage/at_gate) for plr_a3f7c1b2
   curl -s -X POST http://localhost:8080/api/v1/fleet/playbook-runs/plr_a3f7c1b2/proceed-escalation \
     -H "Content-Type: application/json" \
     -d '{
       "resolution":  "denied",
       "resolved_by": "alice@example.com",
       "reason":      "Wrong hypothesis — actual blocker was an autovacuum lock, not the reported idle-in-transaction session"
     }'
   ```

   Gate-denial entries are stored as `(triage, at_gate)` — they do not overwrite or collide with a later `(triage, post_incident)` entry the operator submits after the incident is fully resolved.

**What does not count toward accuracy**

Gate **approvals** are deliberately not auto-submitted as `verdict_correct=true`. An approval means the operator found the diagnosis plausible enough to attempt remediation — not that they confirmed it was correct. Definitive confirmation typically only exists after remediation completes and the operator can compare the agent's hypothesis against what actually fixed the problem. Submit explicit post-incident feedback for that confirmation.

**Reading the accuracy signal**

```bash
# Check accuracy for a specific series after collecting feedback
curl -s http://localhost:8080/api/v1/fleet/playbooks/pb_<id>/stats \
  | jq '{series_id, total_runs, resolution_rate, feedback_count, correct_count, accuracy_rate}'
```

`accuracy_rate` is `correct_count / feedback_count`. It is `0` when `feedback_count` is `0` (no feedback yet — treat as unknown, not as zero accuracy). In `faulttest vault list`, the INCIDENTS column shows `–` when `feedback_count=0` and `N% accurate` once feedback exists. Use `faulttest vault accuracy <series_id>` for a per-hypothesis breakdown across all runs that have feedback.

### Incident narrative

```
GET /api/v1/incidents/{runID}
```

Returns a unified view of a complete triage→gate→remediation incident assembled from multiple run records and audit events. `{runID}` is the `run_id` of the **triage run** that opened the incident.

```bash
curl -s http://localhost:8080/api/v1/incidents/plr_a3f7c1b2 | jq .
```

Returns `404` if no run with that ID exists.

```json
{
  "incident_id":   "plr_a3f7c1b2",
  "started_at":    "2026-06-01T10:00:00Z",
  "resolved_at":   "2026-06-01T10:02:14Z",
  "duration_sec":  134.2,
  "operator":      "alice@example.com",

  "triage": {
    "run_id":   "plr_a3f7c1b2",
    "playbook": "pbs_lock_chain_triage",
    "findings": "Root blocker PID 867 idle-in-transaction for 47s, holding ShareLock on accounts",
    "diagnostic_report": { "hypotheses": [...], "root_cause": "..." },
    "transcript": "..."
  },

  "gate": {
    "approved_by":    "alice@example.com",
    "approved_at":    "2026-06-01T10:01:30Z",
    "resolution":     "approved",
    "reason":         "PID 867 confirmed idle-in-tx — safe to terminate",
    "approval_mode":  "review"
  },

  "remediation": {
    "run_id":   "plr_b8e2d4f1",
    "playbook": "pbs_lock_chain_remediate",
    "outcome":  "resolved",
    "steps":    [...]
  },

  "feedback": {
    "feedback_type":  "triage",
    "feedback_time":  "post_incident",
    "verdict_correct": true,
    "verdict_notes":   "PID 867 held ShareLock on tx 9823 for 47s",
    "operator":        "alice@example.com",
    "submitted_at":    "2026-06-01T10:05:00Z"
  }
}
```

`gate` and `remediation` are `null` when the triage run completed without triggering a gate. `feedback` is `null` when no post-incident feedback has been submitted. `resolved_at` and `duration_sec` are populated when the remediation run has a `completed_at` timestamp.

### `PlaybookRun` object

| Field | Type | Description |
|---|---|---|
| `run_id` | string | Unique run identifier (`plr_` prefix) |
| `playbook_id` | string | The specific Playbook version that was run |
| `series_id` | string | Series the Playbook belongs to |
| `execution_mode` | string | `fleet`, `agent` or `agent_approve` |
| `outcome` | string | `resolved` \| `diagnosed` \| `no_action` \| `escalated` \| `transitioned` \| `escalated+resolved` \| `gate_pending` \| `abandoned` \| `unknown` (see [Run outcomes](#run-outcomes) below) |
| `escalated_to` | string | Series ID of the follow-on Playbook (when `outcome=escalated`) |
| `transitioned_to` | string | Series ID of the remediation Playbook (when `outcome=transitioned`) |
| `findings_summary` | string | Operator-provided summary of diagnosis and action taken |
| `context_id` | string | A2A session ID (agent-mode runs only) |
| `operator` | string | Identity from `X-User` request header |
| `started_at` | RFC3339 | When the run was initiated |
| `completed_at` | RFC3339 | When the run was patched with a final outcome |
| `trace_id` | string | Audit trace ID linking this run to its chain-of-thought events. Use with `GET /api/v1/fleet/playbook-runs/{runID}/events` to retrieve the full reasoning trail. Empty for fleet-mode runs and runs predating this field. |
| `agent_transcript` | string | Full text of the agent's response, including reasoning and evidence interpretation. Populated for agent-mode runs only. |
| `prior_run_id` | string | `plr_*` run ID of the previous investigation this run continues. Set when the run was started with `prior_run_id` in the request body or automatically when a gate is approved and the remediation playbook is chained. |
| `diagnostic_report` | object | Structured hypothesis report parsed from the agent's response. `null` when the agent did not emit `HYPOTHESIS_N:` lines. See [Structured diagnostic report](#structured-diagnostic-report). |

#### Run outcomes

A run that ends with `FINDINGS` and hands nothing on gets one of three outcomes, by what it did rather than what it said (*v0.32*; until then all three were `resolved`):

| Outcome | When |
|---|---|
| `resolved` | A remediation playbook whose own trace shows a write or destructive tool call that succeeded (from the `tool_execution` audit events, written by the agent's tool layer, not the model) or a triage that found nothing to fix (`recommended=monitor` / `no_changes_needed`) |
| `diagnosed` | A triage playbook that concluded and handed nothing on: a human decides what's next |
| `no_action` | A remediation playbook that changed nothing, for example because its own precondition failed |

A triage playbook with a "healthy, nothing to do" ending must say so in its FINDINGS with `recommended=no_changes_needed` (or `recommended=monitor`); without it, a clean check reads `diagnosed` and its incident `needs_human`. Found on the first in-cluster run (2026-10-20): `pbs_pgbackrest_health_triage`'s healthy Ending D lacked it (fixed in v1.3, as was `pbs_db_backup_health_triage`'s Ending C in v1.1). The marker also skips the gate and any auto-chain, so it never belongs on an ending that hands off.

`diagnosed` and `no_action` set the incident's status to `needs_human`. When the gateway can't read the trace (no auditd configured or auditd unreachable), a remediation keeps `resolved` and the gateway logs a warning, rather than report it as having done nothing. Found live 2026-10-11: a restore remediation whose stale-backup precondition failed took no action and said a human must decide, yet recorded `resolved` with the database still down.


---

## Adaptive triage

Triage in aiHelpDesk is adaptive.   

Rather than following a fixed script, the agent gathers evidence, tests hypotheses and chooses its next Playbook based on what it finds. The mechanism is general: any Playbook can declare `transitions_to` (a next step in the same domain, usually triage to remediation) or `escalates_to` (a hand-off to an agent that owns a different slice of the stack), and the gateway validates the choice, threads the prior hop's findings through and records the chain as one incident.   

Most triage Playbooks use it for a single hop (connection, slow-query, lock, vacuum, checkpoint, backup and Kubernetes triage each hand off to a remediation Playbook), and replication lag escalates across domains to the sysadmin agent when a replica has gone away (the second example below). The deepest chains, which cross several agents, are the **Database Down** family, so they are the worked example in the rest of this section. The [reference](PLAYBOOK_REFERENCE.md) lists every Playbook's hand-offs.

### Entry points

The `entry_point: true` field marks a Playbook an investigation can **start from**. When a database goes completely unreachable and the cause is unknown, the one to start with is **Database Down — Restart Triage**: the agent classifies the failure from the logs and either resolves it (a restart suffices) or escalates along the appropriate path. Other failures have their own starting points (slow queries, replication lag, a crashing pod and so on) and the triage entry points are the ones automatic selection can match against a query's symptoms ([routing](API.md#automatic-routing-and-playbook-selection)). A Playbook that is not an entry point is reached only through a hand-off from another one. The [reference](PLAYBOOK_REFERENCE.md) shows which are which.

### Escalation graph (Database Down)

`escalates_to` lists the series IDs the agent should consider next if its current hypothesis is disproven by the evidence. This forms a directed graph of triage paths. The one below is the Database Down graph, where the paths are longest. It leaves out the data-loss restore chain (see [System Playbooks](#system-playbooks)) and the single-hop pairs of the other families:

```
pbs_db_restart_triage  (entry_point: true)
        │
        ├─ K8s: logs show bad config      → pbs_db_config_triage
        │                                          │
        │                                          └─ logs show corrupt data → pbs_db_data_loss_triage
        │
        ├─ K8s: logs show corrupt/missing files → pbs_db_data_loss_triage
        │
        └─ Docker-hosted DB or hosting type unknown
           (agent cannot read docker logs)
                                          → pbs_sysadmin_host_triage
                                              (sysadmin agent calls check_host,
                                               reads the `runtime` field first)
                                                    │
                                                    ├─ runtime=kubectl (target is actually
                                                    │  K8s-managed, not Docker/Podman)
                                                    │       → pbs_k8s_pod_crash_triage
                                                    │           (K8s agent diagnoses from
                                                    │            pod state + on-disk logs)
                                                    │                 │
                                                    │                 └─ TRANSITION_TO
                                                    │                     → pbs_k8s_pod_crash_remediate
                                                    │
                                                    ├─ exitcode=0, clean shutdown
                                                    │       → pbs_db_restart_action [manual]
                                                    │
                                                    └─ "No space left on device" in pg_wal
                                                            → pbs_wal_disk_full [manual]
                                                              (free disk space first,
                                                               then restart)
```

This is the deepest path in the graph: two cross-domain escalations (DB agent → sysadmin agent
→ K8s agent) followed by a same-domain transition (K8s triage → K8s remediation). It is
live-verified end-to-end against a real cluster with the `db-wal-disk-full-k8s` fault (see
[FAULTTEST.md](FAULTTEST.md)) — not just unit-tested with synthetic run data.

Every playbook in this graph can now earn its own fault-stability cert — including
`pbs_sysadmin_host_triage`, `pbs_db_data_loss_triage` and `pbs_wal_disk_full`, which are only
ever reached as downstream hops here, never a fault's own entry point. See
[CONSISTENCY.md §Certification scope](CONSISTENCY.md#certification-scope-every-hop-in-a-chain-not-just-the-entry-point-v0260)
and [VAULT.md's `vault hop-certs`](VAULT.md#vault-hop-certs).

The agent is prompted with the escalation paths at run time:

> "If your investigation reveals a different root cause than this Playbook addresses, the next Playbooks to consider are (by series ID): `pbs_db_config_triage`, `pbs_db_data_loss_triage`, `pbs_sysadmin_host_triage`"

For Docker-hosted databases, the DB agent is instructed to emit `ESCALATE_TO: pbs_sysadmin_host_triage` immediately after confirming "connection refused" — it cannot read Docker container logs, so it cannot distinguish a clean stop from a crash or a disk-full condition. The SysAdmin agent, which runs as the second stage, calls `check_host` and `get_host_logs` and explicitly states whether the DB agent's prior hypothesis was confirmed, revised or corrected. If the logs contain `No space left on device` with a `pg_wal` path, it escalates to `pbs_wal_disk_full` rather than directly to the restart playbook, since restarting with a full WAL disk will immediately re-PANIC.

If instead `check_host` reports `runtime=kubectl`, the target is K8s-managed rather than a plain Docker/Podman container — the sysadmin agent's docker-oriented tools (`get_host_logs` in container mode, `check_memory`, `restart_container`) do not apply, since the workload runs in a pod on a cluster, not on the host the sysadmin agent has shell access to. It escalates a third time, to `pbs_k8s_pod_crash_triage`, which has the K8s-native tools (`get_pods`, `describe_pod`, `get_pod_logs`, `read_pod_file`) to diagnose the pod directly. That playbook's exit-code and OOM semantics are K8s-specific and distinct from Docker's — the K8s agent does not reuse the sysadmin agent's `exitcode=`/`oomkilled=` reasoning to interpret them.

### What "cross-domain" is actually buying you

A **hop** is one playbook run in a chain. A **domain** is the boundary between agents that each own a different slice of the stack — database internals, host/container state, K8s Pod state — with different tools, different failure vocabularies and [no shared visibility](PRINCIPLES.md#6-context-isolation-through-sub-agents) into each other's world. `TRANSITION_TO` moves to the next hop *within* a domain (triage handing off to its own remediation counterpart, same agent family). `ESCALATE_TO` crosses one: the current agent has hit the edge of what it can see and is handing the investigation to an agent that can see the next layer down.

This is the specific cost the escalation graph exists to remove. In a manually-run [incident](INCIDENTS.md), crossing that boundary means a person: someone notices that the Database Agent can't explain a symptom on its own, decides who owns the next layer, writes up what's known so far and waits for that person to pick it up. Sometimes from a different team. Sometimes in a war room. Either way, that's where you start paying the [hand-off tax](https://levelup.gitconnected.com/the-hand-off-tax-part-1-what-a-3-hop-escalation-chain-actually-buys-you-d708f4912d4c): the routing, the re-explaining, more people involved, details likely lost in translation. This tax is paid on every hop, whether or not the underlying fix is hard. 

aiHelpDesk escalation graph makes that hand-off process structural instead of situational: the next agent is invoked automatically, with the full prior hop's findings threaded in via `prior_run_id` (see [Continuity threading](#continuity-threading) below), so no mis-interpretation, no details lost in translation. And yes, the whole chain is captured as one incident, not a scattered thread of separately-initiated tickets.

Here are just the two real example chains, at different depths, showing what this looks like end to end:

**Three hops, three domains** (`db-wal-disk-full-k8s`):  
The Database Agent gets `connection refused` against a target it has no infrastructure record for. It can troubleshoot a lot, but it can't tell a clean stop from a crash from a disk-full condition. Those are container/host facts, not database facts. Cross-domain escalation feature to the rescue! Per its own [playbook](PLAYBOOKS.md) guidance, it escalates immediately rather than guessing: `ESCALATE_TO: pbs_sysadmin_host_triage`. The SysAdmin Agent receives the Database Agent's investigation up to this point, calls `check_host` and the first thing it reads is the `runtime` field. In [this particular example](samples/SAMPLE015.md) the database refusing the connections happened to be hosted on K8s and so the `runtime` field comes back as `kubectl`. That tells the SysAdmin Agent that this target isn't the Docker/Podman container and it can't use its own tool set for much because the database resides in a K8s-managed Pod. 

That's a third domain, outside what either prior agent can inspect. And so the SysAdmin Agent escalates again, this time to `pbs_k8s_pod_crash_triage`, which finally has the right tools (`get_pods`, `read_pod_file`, Pod-native log access). And so the routing part ends (automatically!) and the real work begins: distinguish a controlled shutdown (`ExitCode=0`, `Reason=Completed`) from a crash, read the Pod's actual logs and correctly conclude the database itself is healthy. In that particular sample, the real problem turned out to be a missing port-forward, not a dead process. 

Full transcript, including a side-by-side run with the escalation graph deliberately disabled (`Crystal Ball` mode) so the same fault gets diagnosed by the same model with no chain to lean on: [`docs/samples/SAMPLE015.md`](samples/SAMPLE015.md), covered in ["The Hand-Off Tax, Part 1: What a 3-Hop Escalation Chain Actually Buys You"](https://levelup.gitconnected.com/the-hand-off-tax-part-1-what-a-3-hop-escalation-chain-actually-buys-you-d708f4912d4c) and ["Part 2: We Turned Off the Playbooks and Watched"](https://itnext.io/the-hand-off-tax-part-2-we-turned-off-the-playbooks-and-watched-fade1e510391).

**Two hops, one handoff that has to change targets mid-chain** (`db-replica-disconnected`):  
The Database Agent finds an inactive replication slot retaining WAL, with zero rows in `pg_stat_replication`. The replica is gone, not lagging (which is a different failure scenario). It has no tools that can reach the replica's own container, so it escalates to `pbs_sysadmin_replica_connectivity_triage`.  The trick here is that upon the handoff, the new playbook can't just use the primary's own connection string, because the thing that needs inspecting now is a *different* server. The Database Agent's `TARGET:` signal line carries the replica's own `host:port` forward and the SysAdmin agent picks up from there: `check_host`/`get_host_logs` against the replica's own container, finding it healthy and running. 

In [this particular case](samples/SAMPLE019.md) the real problem turned out to be the *primary* rejecting the replica's reconnection attempts at the `pg_hba.conf` layer, invisible from the Database Agent's own vantage point. The catch here is not to restart anything (which is a solution to some of the replication problems), but not here because nothing about the replica itself is broken and so the chain correctly stops at diagnosis (`ESCALATE_TO: none`) rather than transitioning into a restart nothing needs.

Both chains are fully attributed after the fact: `vault incidents <run_id>` prints every hop's own findings and hypotheses under its own `── TRIAGE`/`── ESCALATION` heading and — since v0.26.0 — every hop in the chain earns its own independent [fault-stability cert](CONSISTENCY.md#certification-scope-every-hop-in-a-chain-not-just-the-entry-point-v0260), not just the fault's declared entry point. A chain crossing three domains is exactly as auditable, hop by hop, as a single-domain run.

### Requires-evidence warnings

`requires_evidence` contains log patterns or error substrings that should be present in the operator's context before this Playbook is appropriate. They are regex-compatible (e.g. `"FATAL.*invalid value for parameter"`).

When you run a Playbook with `requires_evidence` set and the patterns are absent from the `context` you provided (or you provided no context at all), the response includes a `warnings` array:

```json
{
  "text": "...",
  "warnings": [
    "expected evidence pattern not found in provided context: \"FATAL.*invalid value for parameter\"",
    "expected evidence pattern not found in provided context: \"FATAL.*configuration file\""
  ]
}
```

This signals that you may have selected the wrong Playbook for the failure mode. To suppress the warning, include the relevant log lines in the `context` field.

Warnings never block execution — they are advisory.

### Structured diagnostic report

For agent-mode runs the agent emits a ranked hypothesis block before the standard escalation signal:

```
HYPOTHESIS_1: <primary hypothesis> | CONFIDENCE: 0.90 | EVIDENCE: "<verbatim quote from tool output>"
HYPOTHESIS_2: <alternative> | CONFIDENCE: 0.20 | REJECTED: <one-sentence reason why this is not the root cause>
ROOT_CAUSE: HYPOTHESIS_1
FINDINGS: <one-sentence summary of the root cause and recommended action>
ACTION_TAKEN: <what was done or "none — escalation recommended">
TRANSITION_TO: <series_id>   # same-domain triage→remediation; or
ESCALATE_TO: <series_id>     # cross-domain escalation to a different agent
```

Rules the agent follows:

- Hypotheses are listed in descending confidence order.
- `EVIDENCE` is a verbatim short quote from actual tool output, not a paraphrase.
- Every non-primary hypothesis has a `REJECTED:` reason.
- `CONFIDENCE` is in the range 0.0–1.0.
- `FINDINGS` is the human-readable summary consumed by run tracking.

The Gateway parses this block and stores it as a `DiagnosticReport` on the `PlaybookRun` record. Retrieve it via `GET /api/v1/fleet/playbook-runs/{runID}` — the `diagnostic_report` field is included in the run JSON:

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c \
  | jq '.diagnostic_report'
```

```json
{
  "hypotheses": [
    {
      "rank": 1,
      "text": "Container was stopped by an operator",
      "confidence": 0.90,
      "evidence": "exitcode=0",
      "is_primary": true
    },
    {
      "rank": 2,
      "text": "Disk exhaustion caused the stop",
      "confidence": 0.20,
      "rejected_reason": "disk check showed only 45% used, no 'no space left' in logs",
      "is_primary": false
    }
  ],
  "root_cause": "Container was stopped by an operator",
  "action_taken": "none — escalation recommended"
}
```

The diagnostic report is available immediately after the agent session completes. If the agent's response does not contain any `HYPOTHESIS_N:` lines (older agent versions or non-structured runs), `diagnostic_report` is `null`.

### Structured escalation signal

For agent-mode runs the Gateway parses a structured signal from the agent's response before returning it to the caller. The agent appends one of two signal lines after the `FINDINGS:` line, depending on the nature of the handoff:

```
FINDINGS: <one-sentence diagnosis and recommended action>
TRANSITION_TO: <series_id>   # same-domain: triage → remediation within the same series family
```

or

```
FINDINGS: <one-sentence diagnosis and recommended action>
ESCALATE_TO: <series_id>     # cross-domain: hand off to a different agent/domain
```

**`TRANSITION_TO:`** is used when the triage playbook hands off to its remediation counterpart within the same problem domain — for example, `pbs_vacuum_triage` → `pbs_vacuum_remediate` or `pbs_lock_chain_triage` → `pbs_lock_chain_remediate`. The two playbooks form a deliberate pair; the triage agent has done its job and the next step is the expected remediation.

**`ESCALATE_TO:`** is used for true out-of-scope escalations — the diagnosis requires a different agent or domain entirely, such as a DB agent discovering a Docker-level problem and handing off to the SysAdmin agent (`ESCALATE_TO: pbs_sysadmin_host_triage`). These are genuinely unexpected handoffs.

The Gateway strips these lines from the visible `text` returned to the operator, then uses them to:

- Set `outcome=resolved` when only `FINDINGS:` is present or when `FINDINGS:` contains `recommended=monitor` or `recommended=no_changes_needed` (nothing actionable found)
- Set `outcome=transitioned` and `transitioned_to=<series_id>` when `TRANSITION_TO:` is present
- Set `outcome=escalated` and `escalated_to=<series_id>` when `ESCALATE_TO:` is present
- Populate `findings_summary` with the FINDINGS text

**No-gate shortcut** — when `gate_escalation=true` and the agent's `FINDINGS:` line contains `recommended=monitor` or `recommended=no_changes_needed`, the gate does **not** fire regardless of signal line. The run is recorded as `outcome=resolved` immediately. This prevents operators from being asked to approve a pipeline that triage has already determined requires no action.

What happens next depends on **two conditions** that the Gateway checks before auto-chaining:

1. The requester's `approval_mode` (or session) authorises escalation.
2. The **target playbook's own `approval_mode`** is `session` or `auto` — playbooks with `approval_mode: manual` (or unset) always require explicit operator invocation, regardless of the requester's mode.

| Requester `approval_mode` | Target playbook `approval_mode` | Gateway behaviour |
|---|---|---|
| `auto` | `session` or `auto` | **Auto-chains immediately** — the Gateway looks up the escalated Playbook, runs it as a second agent session, merges the two diagnostic reports and returns the combined findings in a single response. No second API call needed. |
| `auto` | `manual` or `""` | Returns `suggested_next` — the target playbook requires explicit operator invocation. |
| `session` (with `escalation` in `allowed_classes`) | `session` or `auto` | Auto-chains — the session token covers cross-agent escalation and the target allows it. |
| `session` (without `escalation`) | any | Returns `suggested_next`. |
| `manual` or `""` | any | Returns `suggested_next` — operator fires the follow-on call manually. |

#### Auto-chaining (`approval_mode=auto`)

```bash
# One call — DB agent diagnoses, escalates to SysAdmin agent, both findings returned
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "staging-db",
    "approval_mode":     "auto"
  }' | jq '{text, chained_run_id, chained_findings, diagnostic_report}'
```

When chaining occurs, the response includes:

| Field | Description |
|---|---|
| `chain` | Array of per-step objects describing each chained leg. Each entry contains: `step` (1-based index), `playbook_series_id`, `agent_name`, `run_id`, `findings` (the step's `FINDINGS:` text), `text` (full agent response), `diagnostic_report` (structured hypotheses for that step). |
| `chained_run_id` | Run ID of the escalated (second) agent session (present for single-step chains; use `chain` for multi-step). |
| `chained_findings` | The second agent's `FINDINGS:` line (present for single-step chains; use `chain` for multi-step). |
| `diagnostic_report` | Merged report: hypotheses from all chained agents, re-ranked by confidence; the last agent's root cause takes precedence. |

#### Manual mode — `suggested_next`

When the run's approval mode does not permit auto-chaining, the response includes a `suggested_next` field containing a ready-to-fire request body for the escalated Playbook:

```json
{
  "text": "...",
  "escalation_hint": "pbs_sysadmin_host_triage",
  "suggested_next": {
    "playbook_series_id": "pbs_sysadmin_host_triage",
    "reason": "connection refused — docker container state unknown",
    "request": {
      "connection_string": "staging-db",
      "prior_run_id":      "plr_8c9d2e3f",
      "context":           "connection refused — docker container state unknown",
      "approval_mode":     "manual"
    }
  }
}
```

The `escalation_hint` field is still present for backwards compatibility. To trigger the follow-on Playbook manually:

```bash
HINT=$(echo "$RESP" | jq -r '.escalation_hint // empty')

if [ -n "$HINT" ]; then
  NEXT_ID=$(curl -s "http://localhost:8080/api/v1/fleet/playbooks?series_id=$HINT" \
    | jq -r '.playbooks[0].playbook_id')
  FIRST_RUN_ID=$(echo "$RESP" | jq -r .run_id)
  echo "Escalating to $HINT (Playbook $NEXT_ID)"
fi
```

### Continuity threading

When following an escalation path, pass the `prior_run_id` of the previous investigation in the request body. The Gateway fetches the prior run's `findings_summary` from auditd and injects it into the agent prompt:

```
## Prior Investigation Findings
A previous investigation reached the following conclusion:
<prior findings_summary>

Continue from this context and investigate further.
```

This gives the next agent session full context about what was already ruled out, avoiding redundant tool calls.

```bash
# Escalate from restart triage to config recovery, passing prior findings
FIRST_RUN_ID="plr_8c9d2e3f"
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_config_recovery/run \
  -H "Content-Type: application/json" \
  -d "{
    \"connection_string\": \"postgres://prod-db.example.com/app\",
    \"context\": \"<additional log lines>\",
    \"prior_run_id\": \"$FIRST_RUN_ID\"
  }" | jq .text
```

### Approval modes

Agent-mode runs may call write or destructive tools (e.g. `restart_deployment`, `cancel_query`) and may trigger cross-agent escalation chains. Four modes control whether those operations are gated:

| Mode | Tool calls (write/destructive) | Cross-agent escalation |
|---|---|---|
| `auto` | Proxied immediately — no gate | Auto-chains if the **target playbook's `approval_mode`** is `session` or `auto`; returns `suggested_next` otherwise |
| `session` | Gated by session token | Auto-chains if session includes `"escalation"` in `allowed_classes` **and** target playbook's `approval_mode` is `session` or `auto` |
| `manual` | Rejected (403) | Always returns `suggested_next` — operator fires the second call manually |
| `force` | Proxied immediately — no gate | Auto-chains through **all** playbooks, including those with `approval_mode: manual`. Use when deliberately authorising the full diagnosis-to-remediation path end-to-end. |

The same `approval_mode` governs both tool-level gates and cross-agent escalation. Additionally, each playbook's own `approval_mode` acts as a **chaining gate**: a playbook with `approval_mode: manual` (or unset) can never be auto-chained by `auto` or `session` — only `force` bypasses this. This means `approval_mode` on a playbook has two roles: it sets the default for standalone invocations and it controls whether that playbook can be a chaining target.

#### Full-chain automation (`approval_mode=force`)

Use `force` when you want the gateway to run the complete diagnosis-to-remediation chain in a single API call — including remediation playbooks that would otherwise require explicit operator invocation:

```bash
# One call: DB triage → docker inspect → restart container (if diagnosis is unambiguous)
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "staging-db",
    "approval_mode":     "force"
  }' | jq '{chain: [.chain[] | {step, agent_name, findings}], text}'
```

`force` is intentionally named to make the operator's conscious choice visible in the audit trail. Every tool execution and policy decision event records `approval_mode: force`, so the audit log clearly shows that a human made a deliberate decision to automate the full chain, rather than the system doing it silently.

#### Per-database override restrictions (`approval_override_roles`)

A database entry in `infrastructure.json` can declare which roles are permitted to request an approval mode more permissive than the playbook's own `approval_mode` setting:

```json
{
  "db_servers": {
    "prod-primary": {
      "name": "Production Primary",
      "connection_string": "host=prod.internal port=5432 dbname=app user=app",
      "tags": ["production"],
      "sensitivity": ["pii"],
      "approval_override_roles": ["dba_lead", "oncall_senior"]
    }
  }
}
```

With this configuration: a caller requesting `approval_mode: force` against `prod-primary` must hold the `dba_lead` or `oncall_senior` role. A caller without a matching role is silently **clamped** to the playbook's declared mode (typically `manual`) — the run proceeds, but without the requested override. The response `warnings` array records what was requested, what it was clamped to and the caller's identity:

```json
{
  "warnings": [
    "approval_mode clamped to \"manual\": override to \"force\" requires one of roles [dba_lead oncall_senior] (caller: bob@example.com)"
  ]
}
```

Databases with no `approval_override_roles` (e.g., dev or test databases) are unrestricted — any caller may pass any approval mode, as before. The restriction only applies when a caller requests a mode **more permissive** than the playbook's declared mode; requesting `manual` on a `manual` playbook is never an override and is never gated.

#### Creating an approval session (`session` mode)

Create a session token on auditd before starting the run. The token specifies which action classes it covers and for how long:

```bash
# Grant 30 minutes of write + destructive authority, plus cross-agent escalation chaining
SESSION=$(curl -s -X POST http://localhost:1199/v1/approval/sessions \
  -H "Content-Type: application/json" \
  -d '{
    "granted_by":      "alice@example.com",
    "expires_in_secs": 1800,
    "allowed_classes": ["write", "destructive", "escalation"],
    "scope":           "pbs_db_restart_triage"
  }' | jq -r .session_id)

echo "Session: $SESSION"   # aps_3f7a2b1c

# Run the playbook using the session token
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d "{
    \"connection_string\": \"postgres://prod-db.example.com/app\",
    \"context\": \"pod in CrashLoopBackOff since 10:00 UTC\",
    \"approval_mode\":    \"session\",
    \"approval_session\": \"$SESSION\"
  }" | jq .text

# Revoke the session early when the maintenance window closes
curl -s -X DELETE http://localhost:1199/v1/approval/sessions/$SESSION
```

**Session validation:** the gateway calls auditd to validate the session before proxying each write or destructive tool call. If the session is expired, revoked or does not cover the tool's action class, the gateway returns `403` with:

```json
{
  "error":  "approval_session_required",
  "detail": "session missing, expired or does not cover this action class"
}
```

The `scope` field is informational — it is stored on the session record for audit purposes but not enforced by the gateway. Use it to document which playbook or maintenance window the session was created for.

See `GET /v1/approval/sessions/{id}` in [AUDIT.md §6.8](AUDIT.md#68-approval-sessions) for the full session API.

#### Manual mode

```bash
curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/pb_restart_triage/run \
  -H "Content-Type: application/json" \
  -d '{
    "connection_string": "postgres://prod-db.example.com/app",
    "context":           "pod CrashLoopBackOff — want diagnosis only, no restarts",
    "approval_mode":     "manual"
  }' | jq '{text, diagnostic_report}'
```

The agent runs through its full investigation and produces a `diagnostic_report` and `FINDINGS:` signal, but cannot execute any write or destructive tool. Use this when you want to understand what the agent _would_ do before granting authority.

### Full Database Down triage example

```bash
GW=http://localhost:8080
CONN="postgres://prod-db.example.com/app"
LOGS="$(cat /tmp/postgres.log)"  # retrieved via SSH or uploaded via /uploads

# 1. Find the entry-point Playbook for availability
PB=$(curl -s "$GW/api/v1/fleet/playbooks" \
  | jq -r '.playbooks[] | select(.series_id == "pbs_db_restart_triage") | .playbook_id')

# 2. Run it — the agent classifies the failure
RESP=$(curl -s -X POST "$GW/api/v1/fleet/playbooks/$PB/run" \
  -H "Content-Type: application/json" \
  -d "{\"connection_string\":\"$CONN\",\"context\":\"$LOGS\"}")

echo "=== Diagnosis ==="
echo "$RESP" | jq -r .text

HINT=$(echo "$RESP" | jq -r '.escalation_hint // empty')
RUN_ID=$(curl -s "$GW/api/v1/fleet/playbooks/$PB/runs" | jq -r '.runs[0].run_id')

# 3. If the agent recommends escalation, continue in the next Playbook
if [ -n "$HINT" ]; then
  NEXT_PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=$HINT" \
    | jq -r '.playbooks[0].playbook_id')
  echo "=== Escalating to $HINT ==="
  curl -s -X POST "$GW/api/v1/fleet/playbooks/$NEXT_PB/run" \
    -H "Content-Type: application/json" \
    -d "{\"connection_string\":\"$CONN\",\"context\":\"$LOGS\",\"prior_run_id\":\"$RUN_ID\"}" \
    | jq -r .text
fi
```

---

## agent_approve execution mode

`agent_approve` is the third execution mode for Playbooks. Where `agent` mode lets the LLM run autonomously (gathering evidence and deciding actions without human gates), `agent_approve` puts the operator in the loop at every step: the gateway proposes one action, the operator approves or denies it, the gateway executes and re-plans and the loop continues until done.

Use `agent_approve` for Playbooks that perform **mutating** operations — process terminations, setting changes, restarts — where you want a human to confirm each individual tool call before it fires. Critically, the operator sees the proposed action and its stated reason *before* it executes — this is the only point in the system where cascade risks (e.g. "terminating this session will also roll back session B's uncommitted writes") are surfaced to a human before damage is done.

`agent_approve` requires the gateway to be configured with a planner LLM (the same one used by fleet planning). If no planner LLM is wired up, runs fail at the first step with `planner LLM not configured`.

### Reactive re-planning

The defining property of `agent_approve` — and what distinguishes it from `fleet` mode — is that the plan is not generated up front. After each step executes, its result is fed back to the LLM, which proposes the next step against the **actual observed state** rather than a frozen prediction made before the run started.

Concretely, on every `/proceed` call the gateway:

1. Persists the executed step's result to the run's step history.
2. Re-invokes the planner LLM with the Playbook guidance and the **full history of executed steps and their results so far** as context.
3. The LLM either proposes the next single tool call (with a fresh `reason`) or signals `complete` with a summary.

This means the plan adapts to evidence as it arrives. A few concrete consequences:

- **Step count is not fixed.** A lock-chain remediation against a 2-session chain produces fewer `get_session_info` steps than one against a 5-session chain — the LLM inspects every intermediate it discovers and the chain depth is only known after `get_blocking_queries` returns.
- **State changes between steps are absorbed.** If a blocked session disconnects on its own between step 1 and step 3, the LLM sees the updated `get_blocking_queries` output and skips the now-unnecessary termination.
- **The `reason` field is grounded in real data.** Cascade warnings ("terminating root will also roll back session 92621 with `has_writes=true`") are written after the LLM has actually inspected session 92621 — they are not boilerplate from the Playbook guidance.
- **Failures truncate the plan.** If the LLM cannot produce a valid next step (parse error, empty tool, LLM error), the run is abandoned at the current step rather than continuing on a stale plan.

Contrast with `fleet`, where the planner emits the full multi-step job up front and `fleet-runner` executes it. In that mode, the only way to react to evidence is `--replan` (see [docs/FLEET.md](FLEET.md)), which regenerates the plan offline against drifted schema — not against tool results. `agent_approve` is fundamentally reactive; `fleet` is fundamentally batch.

### When to use each execution mode

| Mode | What the LLM does | What the operator does | When to use |
|---|---|---|---|
| `fleet` | Generates a full multi-step job plan | Reviews the plan, runs it via fleet-runner | Batch maintenance, scheduled tasks |
| `agent` | Runs autonomously to diagnosis | Reviews the findings | Read-only triage and diagnosis |
| `agent_approve` | Proposes one step at a time, re-plans after each | Approves or denies each step | Mutating remediation requiring human gates |

### Starting an agent_approve run

```bash
# Find the playbook ID for the remediation series
PB=$(curl -s "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_lock_chain_remediate" \
  | jq -r '.playbooks[0].playbook_id')

# Start the run
RESP=$(curl -s -X POST "http://localhost:8080/api/v1/fleet/playbooks/$PB/run" \
  -H "Content-Type: application/json" \
  -d '{"connection_string": "postgres://prod-db.example.com/app"}')

echo "$RESP" | jq '{status, run_id, step: .step}'
```

Response (`202 Accepted`):

```json
{
  "run_id":      "plr_3f7a2b1c",
  "status":      "pending_approval",
  "approval_id": "apr_9a8b7c6d",
  "step": {
    "index":  1,
    "agent":  "database",
    "tool":   "get_blocking_queries",
    "args":   {"connection_string": "postgres://prod-db.example.com/app"},
    "reason": "Confirm the root blocker is still present before terminating."
  }
}
```

The `reason` field is written by the LLM and shown to the operator to explain why this step is being proposed. The operator should read it before approving. For destructive steps, the Playbook guidance instructs the LLM to include cascade side effects in `reason` — for example, if terminating a root blocker will also roll back an intermediate session's uncommitted writes, that warning appears here before the operator approves.

### Approving a step

```
POST /api/v1/fleet/playbook-runs/{runID}/proceed
```

| Field | Required | Description |
|---|---|---|
| `resolution` | yes | `approved` or `denied` |
| `resolved_by` | yes | Identity of the operator approving the step |
| `step_index` | yes | Must match the `step.index` in the pending response (prevents double-approval races) |
| `reason` | no | Free-form note (recorded in audit log; useful for denials) |

```bash
RUN_ID=$(echo "$RESP" | jq -r .run_id)
STEP=$(echo "$RESP" | jq -r '.step.index')

curl -s -X POST "http://localhost:8080/api/v1/fleet/playbook-runs/$RUN_ID/proceed" \
  -H "Content-Type: application/json" \
  -d "{\"resolution\":\"approved\",\"resolved_by\":\"alice@example.com\",\"step_index\":$STEP}"
```

If the step was the last one, the response is `200 OK` with `status: "complete"`:

```json
{
  "run_id":  "plr_3f7a2b1c",
  "status":  "complete",
  "summary": "Root blocker (pid=9847) terminated. Lock queue cleared — 3 previously blocked sessions resumed."
}
```

If more steps are needed, the response is another `pending_approval` with the next proposed step. Repeat the approve-and-proceed loop until `status: "complete"`.

If the operator denies a step, the run is abandoned:

```bash
curl -s -X POST "http://localhost:8080/api/v1/fleet/playbook-runs/$RUN_ID/proceed" \
  -H "Content-Type: application/json" \
  -d "{\"resolution\":\"denied\",\"resolved_by\":\"alice@example.com\",\"step_index\":$STEP,\"reason\":\"Session holds an uncommitted write — deferring to on-call DBA.\"}"
```

Response: `200 OK` with `status: "denied"`. The run is marked `outcome=abandoned` in auditd.

Two other terminal failure modes exist, both of which return `422 Unprocessable Entity` and mark the run `outcome=abandoned`:

- **Tool execution failed** — the operator approved the step, but the agent's tool call returned an error (network failure, agent-side validation error, policy denial). Response body: `tool execution failed: <err>`. The step's status is set to `failed` in the run's step history; no further re-planning is attempted.
- **Re-planning failed** — the step executed successfully, but the subsequent call to the planner LLM failed (LLM unavailable, malformed response, empty tool name). Response body: `re-planning failed after step N: <err>`. The successful step is preserved in the history; only the run as a whole is abandoned.

In both cases the operator must inspect the run's step history (via `GET /api/v1/fleet/playbook-runs/{runID}/steps`) to see what executed before the failure.

### Full shell example

```bash
GW=http://localhost:8080
CONN="postgres://prod-db.example.com/app"
OPERATOR="alice@example.com"

# Find the active remediation playbook
PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=pbs_lock_chain_remediate" \
  | jq -r '.playbooks[0].playbook_id')

# Start the run
RESP=$(curl -s -X POST "$GW/api/v1/fleet/playbooks/$PB/run" \
  -H "Content-Type: application/json" \
  -d "{\"connection_string\":\"$CONN\"}")

RUN_ID=$(echo "$RESP" | jq -r .run_id)

# Step-by-step approval loop
while true; do
  STATUS=$(echo "$RESP" | jq -r .status)

  if [ "$STATUS" = "complete" ]; then
    echo "Done: $(echo "$RESP" | jq -r .summary)"
    break
  fi

  if [ "$STATUS" != "pending_approval" ]; then
    echo "Unexpected status: $STATUS" >&2
    exit 1
  fi

  TOOL=$(echo "$RESP"   | jq -r '.step.tool')
  ARGS=$(echo "$RESP"   | jq -r '.step.args | tostring')
  REASON=$(echo "$RESP" | jq -r '.step.reason')
  STEP=$(echo "$RESP"   | jq -r '.step.index')

  echo ""
  echo "Step $STEP: $TOOL"
  echo "  Args:   $ARGS"
  echo "  Reason: $REASON"
  read -r -p "Approve? [y/n] " choice

  if [ "$choice" != "y" ]; then
    curl -s -X POST "$GW/api/v1/fleet/playbook-runs/$RUN_ID/proceed" \
      -H "Content-Type: application/json" \
      -d "{\"resolution\":\"denied\",\"resolved_by\":\"$OPERATOR\",\"step_index\":$STEP}" > /dev/null
    echo "Step denied — run abandoned."
    break
  fi

  RESP=$(curl -s -X POST "$GW/api/v1/fleet/playbook-runs/$RUN_ID/proceed" \
    -H "Content-Type: application/json" \
    -d "{\"resolution\":\"approved\",\"resolved_by\":\"$OPERATOR\",\"step_index\":$STEP}")
done
```

### Automated approval (CI and fault tests)

In CI or automated test harnesses, `--approval-mode force` auto-approves every step and logs each proposal before executing:

```bash
go run ./testing/cmd/faulttest run \
  --ids db-tx-lock-chain-blocker --external --conn faulttest-db \
  --db-agent http://localhost:8080 --via-gateway --gateway http://localhost:8080 \
  --infra-config ~/cassiopeia/claude/infrastructure.json \
  --remediate --approval-mode force
```

Each step appears as a structured log line before execution:

```
level=INFO msg="agent_approve: pending step" step_index=5 tool=terminate_connection \
  pid=92612 reason="Root blocker (blocking_pid=NULL, has_writes=true, 36s idle). \
  Terminating root will cascade to roll back session 92621 (has_writes=true, 39s idle) \
  — operator should confirm this work can be discarded before approving."
```

The loop completes without pausing. `force` chains through all playbooks including those with `approval_mode: manual`, making it suitable for unattended regression runs where the safety story is tested rather than exercised.

### Interactive approval (human-in-the-loop demo)

`--approval-mode manual` turns the approval loop into a live terminal prompt. For each proposed step, `faulttest` prints the tool, its logical arguments (connection plumbing stripped) and the full reason field — then waits for `y/n` before sending `/proceed`:

```bash
go run ./testing/cmd/faulttest run \
  --ids db-tx-lock-chain-blocker --external --conn faulttest-db \
  --db-agent http://localhost:8080 --via-gateway --gateway http://localhost:8080 \
  --infra-config ~/cassiopeia/claude/infrastructure.json \
  --remediate --approval-mode manual
```

The read-only steps (`get_blocking_queries`, `get_session_info`) appear first. The number of `get_session_info` steps varies — the step proposer inspects every session it classifies as an intermediate before terminating, so a longer chain produces more inspection steps. The `terminate_connection` step always comes last before the verification. At that step the output looks like:

```
────────────────────────────────────────────────────────────────
  Step N — terminate_connection

  pid:       97617
  reason:    Root blocker (blocking_pid=NULL, idle in transaction).
             Root has_writes=true, idle_secs=40. WARNING:
             terminating root will cascade to roll back session
             97618 (has_writes=true, 43s idle) — operator should
             confirm this work can be discarded before approving.
             Session 97619 (has_writes=false, read-only) and 97620
             (has_writes=false, read-only) will rollback instantly
             with no data loss.
────────────────────────────────────────────────────────────────
  Approve? [y/n]:
```

The `reason` field is what the Playbook guidance instructs the LLM to produce: before the operator sees a destructive action, they see exactly why it is being proposed and what side effects to expect. If the operator types `n`, `faulttest` sends `resolution: "denied"` to `/proceed` and the gateway marks the run abandoned — nothing is executed.

This is the contrast with Crystal Ball mode: an unguided agent would either terminate silently (if running autonomously) or, as observed in testing, present `cancel_query` as "Option 1 (Immediate)" with an incorrect description of its effect. The guided `agent_approve` path surfaces the correct action, its reason and its cascade risk — all before the operator commits.

### Step tracking

Every proposed and executed step is recorded in auditd and accessible via the following endpoints.

**List steps for a run:**

```
GET /api/v1/fleet/playbook-runs/{runID}/steps
```

```bash
curl -s http://localhost:8080/api/v1/fleet/playbook-runs/plr_3f7a2b1c/steps | jq .
```

Response:

```json
{
  "steps": [
    {
      "run_id":      "plr_3f7a2b1c",
      "step_index":  1,
      "agent":       "database",
      "tool":        "get_blocking_queries",
      "args":        {"connection_string": "..."},
      "reason":      "Identify the full lock chain and confirm the root blocker is still present.",
      "status":      "succeeded",
      "result":      "2-level chain: root pid=9847 (idle in transaction, no blocking_pid); intermediate pid=10234 (blocked by 9847, itself blocking 2 sessions)",
      "approval_id": "apr_9a8b7c6d",
      "created_at":  "2026-05-22T10:00:00Z",
      "updated_at":  "2026-05-22T10:00:05Z"
    },
    {
      "run_id":      "plr_3f7a2b1c",
      "step_index":  2,
      "agent":       "database",
      "tool":        "get_session_info",
      "args":        {"pid": 9847},
      "reason":      "Inspect root blocker (pid=9847) before acting: confirm idle-in-transaction state and check has_writes. Also inspecting intermediate session (pid=10234) for cascade rollback risk.",
      "status":      "succeeded",
      "result":      "pid=9847: state=idle in transaction, has_open_tx=true, has_writes=true, idle_secs=47. pid=10234: has_open_tx=true, has_writes=true, idle_secs=46 (blocked victim)",
      "approval_id": "apr_2c3d4e5f",
      "created_at":  "2026-05-22T10:00:07Z",
      "updated_at":  "2026-05-22T10:00:09Z"
    },
    {
      "run_id":      "plr_3f7a2b1c",
      "step_index":  3,
      "agent":       "database",
      "tool":        "terminate_connection",
      "args":        {"pid": 9847},
      "reason":      "Terminate root blocker pid=9847 (idle in transaction, has_writes=true, idle_secs=47 — under 30-min escalation threshold). WARNING: terminating root will cascade to roll back intermediate session pid=10234 (has_writes=true, 46s idle) — operator should confirm this work can be discarded before approving.",
      "status":      "succeeded",
      "result":      "terminated=true",
      "approval_id": "apr_1b2c3d4e",
      "created_at":  "2026-05-22T10:00:14Z",
      "updated_at":  "2026-05-22T10:00:16Z"
    },
    {
      "run_id":      "plr_3f7a2b1c",
      "step_index":  4,
      "agent":       "database",
      "tool":        "get_blocking_queries",
      "args":        {"connection_string": "..."},
      "reason":      "Verify the full chain cleared — intermediate and leaf sessions should have resumed.",
      "status":      "succeeded",
      "result":      "no blocked sessions",
      "approval_id": "apr_5e6f7a8b",
      "created_at":  "2026-05-22T10:00:19Z",
      "updated_at":  "2026-05-22T10:00:21Z"
    }
  ]
}
```

**Get the current pending step:**

```
GET /api/v1/fleet/playbook-runs/{runID}/pending-step
```

Returns the single step currently awaiting approval (`status=proposed`). Returns `404` if no step is pending. Use this to poll for the next step after calling `/proceed` or to resume an in-progress run after a gateway restart.

### `PlaybookRunStep` object

| Field | Type | Description |
|---|---|---|
| `run_id` | string | The run this step belongs to |
| `step_index` | int | 1-based sequential index within the run |
| `agent` | string | Agent that will execute the tool (e.g. `database`) |
| `tool` | string | Tool name proposed by the LLM |
| `args` | object | Arguments for the tool call |
| `reason` | string | LLM-written explanation shown to the operator at approval time |
| `status` | string | `proposed` → `approved` or `denied` → `executing` → `succeeded` or `failed` |
| `approval_id` | string | `apr_*` approval record ID (set after the step is approved) |
| `result` | string | Tool output (set after execution) |
| `error` | string | Error message if the tool call failed |
| `created_at` | RFC3339 | When the step was proposed |
| `updated_at` | RFC3339 | When the step was last updated |

### Diagnosis / remediation playbook split

The `agent_approve` mode naturally pairs with an `agent`-mode diagnosis Playbook. The recommended pattern for a fault that requires both investigation and a mutating fix:

1. Run the **diagnosis Playbook** (`execution_mode: agent`, `approval_mode: manual`) — the agent gathers evidence autonomously and returns a structured `DiagnosticReport` with findings. No mutations.
2. Review the findings. If the agent recommends action, invoke the **remediation Playbook** (`execution_mode: agent_approve`, `approval_mode: manual`) — the gateway proposes one step at a time and you approve each one.

The `pbs_lock_chain_triage` / `pbs_lock_chain_remediate` pair demonstrates this pattern:

```bash
# 1. Diagnose (autonomous, read-only)
TRIAGE_PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=pbs_lock_chain_triage" \
  | jq -r '.playbooks[0].playbook_id')
DIAG=$(curl -s -X POST "$GW/api/v1/fleet/playbooks/$TRIAGE_PB/run" \
  -H "Content-Type: application/json" \
  -d "{\"connection_string\":\"$CONN\"}")

echo "$DIAG" | jq -r .text     # agent findings
TRIAGE_RUN=$(echo "$DIAG" | jq -r .run_id)

# 2. Review — if diagnosis confirms idle-in-tx blocker, proceed to remediation
REMED_PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=pbs_lock_chain_remediate" \
  | jq -r '.playbooks[0].playbook_id')
curl -s -X POST "$GW/api/v1/fleet/playbooks/$REMED_PB/run" \
  -H "Content-Type: application/json" \
  -d "{\"connection_string\":\"$CONN\",\"prior_run_id\":\"$TRIAGE_RUN\"}"
# → {status: "pending_approval", step: {tool: "get_blocking_queries", ...}}
# Continue the approval loop as shown above.
```

Passing `prior_run_id` threads the triage findings into the remediation Playbook's context — the LLM knows what was already confirmed and does not repeat diagnostic steps.

---

## Importing Playbooks

The import endpoint converts existing runbooks into Playbook drafts without persisting them. The caller reviews the draft and, if satisfied, calls `POST /api/v1/fleet/playbooks` to save it.

```
POST /api/v1/fleet/playbooks/import
```

### Request

```json
{
  "text":   "<runbook content>",
  "format": "yaml",
  "hints":  {
    "name":          "optional pre-filled name",
    "problem_class": "performance",
    "series_id":     "pbs_existing_series"
  }
}
```

| Field | Required | Description |
|---|---|---|
| `text` | yes | The raw runbook content |
| `format` | no | `yaml` (default: `text`) |
| `hints` | no | Pre-filled values; used when the extracted value is empty |

**Supported formats:**

| Format | LLM required | Description |
|---|---|---|
| `yaml` | No | Direct parse of the canonical aiHelpDesk YAML schema (see below). Fast, deterministic, `confidence=1.0`. |
| `text` | Yes | Plain-text runbook |
| `markdown` | Yes | Markdown runbook |
| `rundeck` | Yes | Rundeck job definition XML/YAML — shell commands are translated into tool references |
| `ansible` | Yes | Ansible playbook — tasks are translated into natural-language tool descriptions |

LLM-backed formats require `HELPDESK_MODEL_VENDOR`, `HELPDESK_MODEL_NAME` and `HELPDESK_API_KEY` to be configured on the Gateway. The `yaml` format never calls the LLM and works without any API key.

### Response

```json
{
  "draft": {
    "name":          "Vacuum & Bloat Triage",
    "description":   "Investigate table bloat and autovacuum health across all databases.",
    "problem_class": "capacity",
    "symptoms":      ["table bloat > 20%", "autovacuum not running"],
    "guidance":      "Start with get_vacuum_status...",
    "escalation":    ["disk usage > 90%"],
    "target_hints":  [],
    "author":        "alice",
    "version":       "1.0",
    "series_id":     "",
    "source":        "imported"
  },
  "warning_messages": ["author could not be extracted from the source text"],
  "confidence": 0.87
}
```

The `draft` is **not persisted**. To save it:

```bash
# Import
DRAFT=$(curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks/import \
  -H "Content-Type: application/json" \
  -d '{"text": "<runbook>", "format": "markdown"}')

# Review
echo "$DRAFT" | jq .draft

# Save (copy the draft fields into a create request)
echo "$DRAFT" | jq '.draft' \
  | curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks \
      -H "Content-Type: application/json" \
      -d @-
```

### YAML import format

For `format=yaml`, the import endpoint expects the canonical aiHelpDesk Playbook YAML schema. This is the same format used by the system Playbooks in the `playbooks/` directory:

```yaml
series_id: pbs_my_playbook       # leave empty to auto-generate
name: My Playbook
version: "1.0"
problem_class: performance       # performance|availability|capacity|data_integrity|security
author: alice
description: |
  Investigate slow queries on the primary. Check pg_stat_activity and explain plans
  for queries running longer than 5 seconds.
symptoms:
  - "p99 query latency > 5s"
  - "slow query alert firing"
guidance: |
  Begin with get_slow_queries to identify the top offenders by total_time.
  Cross-check with get_wait_events to distinguish CPU-bound vs. I/O-bound queries.
  Use explain_query on candidates with high total_time and low calls (one-shot expensive
  queries are often missing an index). Common misdiagnosis: blaming the query when the
  real issue is table bloat causing sequential scans — check get_vacuum_status.
escalation:
  - "any query running > 30 minutes with writes (has_writes=true)"
  - "blocking chain involves a write transaction open > 10 minutes"
target_hints: []
execution_mode: fleet            # fleet (default) | agent | agent_approve
entry_point: false               # true = preferred starting Playbook for this problem_class
escalates_to: []                 # series IDs of follow-on Playbooks if hypothesis is wrong
requires_evidence: []            # log patterns expected before selecting this Playbook
```

`name` and `description` are required. Missing fields produce `warning_messages` and reduce `confidence` to `0.8`.

When importing via LLM (`format=markdown`, `text`, `rundeck`, `ansible`), the importer infers `execution_mode` and `entry_point` from context and extracts `requires_evidence` from "when to use" language in the source. `escalates_to` is always left empty on import — series IDs of other Playbooks cannot be inferred from text and must be filled in by the operator after reviewing the draft.

---

## Life of an Incident

This section walks through a complete incident end-to-end: from the first triage run to the operator feedback that feeds back into the [Vault](VAULT.md). Each step is a real API call. The sample story below is based on the pair of triage and remediation playbooks: [`pbs_lock_chain_triage`](../playbooks/lock-chain-triage.yaml) and [`pbs_lock_chain_remediate`](../playbooks/lock-chain-remediate.yaml):

```mermaid
flowchart TD
    A([Triage playbook triggered\nplr_* run created]) --> B[Agent investigates\ntool calls + reasoning recorded]
    B --> C{Gate fires?}

    C -- pending_gate --> D[Operator reviews\nfindings + chain of thought]
    D --> E{Decision}
    E -- approved --> F[Remediation playbook starts\nstep-by-step approval loop]
    E -- denied --> G([Incident abandoned\naudit trail preserved])
    F --> H{Outcome}
    H -- resolved --> I[Run marked resolved\nduration recorded]
    H -- escalated --> J([Handed off\nto next playbook])

    C -- no gate --> I

    I --> K[Operator feedback\nvault accuracy improves]
    I --> L[Incident narrative\nGET /api/v1/incidents/plr_*]

    L --> M[WHY: triage hypotheses\ngate reason, eval scores]
    L --> N[WHAT: journey audit trail\ntool calls, approvals\nvault journey tr_*]

    K --> O([Vault\naccuracy · calibration · drift])
    N --> O

    style G fill:#f5f5f5,stroke:#999
    style J fill:#f5f5f5,stroke:#999
    style O fill:#e8f5e9,stroke:#4caf50
```

### Step 1 — Triage: the agent investigates

```bash
GW=http://localhost:8080
CONN="postgres://prod-db.example.com/app"

# Find the active triage playbook
TRIAGE_PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=pbs_lock_chain_triage" \
  | jq -r '.playbooks[0].playbook_id')

# Run triage with gate interception enabled
TRIAGE=$(curl -s -X POST "$GW/api/v1/fleet/playbooks/$TRIAGE_PB/run" \
  -H "Content-Type: application/json" \
  -d "{\"connection_string\":\"$CONN\",\"gate_escalation\":true}")

STATUS=$(echo "$TRIAGE" | jq -r .status)
```

If the gate fires (`status=pending_gate`), the agent has finished its diagnosis and is waiting for the operator:

```json
{
  "run_id":             "plr_a3f7c1b2",
  "status":             "pending_gate",
  "gate_type":          "transition",
  "findings":           "Root blocker PID 867 idle-in-transaction for 47s, holding ShareLock on table accounts.",
  "transition_target":  "pbs_lock_chain_remediate",
  "diagnostic_report":  {
    "hypotheses": [
      { "rank": 1, "text": "PID 867 idle-in-transaction holding ShareLock", "confidence": 0.99, "is_primary": true },
      { "rank": 2, "text": "Long-running DML query blocking readers", "confidence": 0.10, "rejected_reason": "no active DML found in pg_stat_activity" }
    ],
    "root_cause":   "PID 867 idle-in-transaction holding ShareLock on accounts",
    "action_taken": "none — escalation recommended"
  }
}
```

```bash
RUN_ID=$(echo "$TRIAGE" | jq -r .run_id)
```

### Step 2 — Chain of thought: what was the agent thinking?

The triage run's audit trail records every reasoning step and tool call the agent made. Use the run events endpoint to review the chain of thought before approving the gate:

```bash
curl -s "$GW/api/v1/fleet/playbook-runs/$RUN_ID/events" \
  | jq '[.[] | {event_type, ts: .timestamp, text: (.output.response // .output.result)}]'
```

Representative events in order:

```json
[
  { "event_type": "agent_reasoning",  "text": "The blocking query shows PID 867 with state=idle in transaction. I need to inspect this session before acting — specifically whether it has uncommitted writes, to assess cascade risk." },
  { "event_type": "tool_execution",   "text": "get_session_info pid=867 → state=idle in transaction, has_open_tx=true, has_writes=true, idle_secs=47" },
  { "event_type": "agent_reasoning",  "text": "has_writes=true and idle_secs=47 confirms this is an abandoned transaction. pg_cancel_backend is unreliable here — idle-in-tx sessions ignore SIGINT. I will recommend terminate_connection and emit TRANSITION_TO." },
  { "event_type": "policy_decision",  "text": "terminate_connection: class=destructive, verdict=gate_pending (gate_escalation=true)" }
]
```

This is the deliberation trail: every hypothesis the agent weighed, every tool result it observed, every policy decision the gateway applied. It is stored permanently and retrievable at any time via `GET .../events`.

### Step 3 — Gate: the operator reviews and approves

The operator has read the findings and the chain of thought. They approve with an optional reason:

```bash
REMED=$(curl -s -X POST "$GW/api/v1/fleet/playbook-runs/$RUN_ID/proceed-escalation" \
  -H "Content-Type: application/json" \
  -d '{
    "resolution":       "approved",
    "resolved_by":      "alice@example.com",
    "approval_mode":    "review",
    "reason":           "PID 867 confirmed idle-in-tx — has_writes=true, 47s — safe to terminate, the open transaction was an abandoned migration draft",
    "connection_string": "'"$CONN"'"
  }')
```

The reason is stored in the `gate_acknowledged` audit event and is always retrievable:

```bash
curl -s "$GW/api/v1/decisions/gate:$RUN_ID" | jq '.extra.resolved_reason'
# → "PID 867 confirmed idle-in-tx — has_writes=true, 47s — safe to terminate..."
```

The response is the first proposed step of the remediation playbook (`pending_approval`). The step-by-step approval loop runs from here: `get_blocking_queries` → `get_session_info` → `terminate_connection` → verify. See [agent_approve execution mode](#agent_approve-execution-mode) for the full loop.

```bash
REMED_RUN_ID=$(echo "$REMED" | jq -r .run_id)
```

### Step 4 — Remediation: step-by-step approval

Each step is proposed, shown to the operator, then executed on approval. The `reason` field on each step gives the operator everything they need to decide:

```
Step 3 — terminate_connection
  pid: 867
  reason: Root blocker (idle in transaction, has_writes=true, 47s idle).
           WARNING: terminating root will cascade to roll back session 931
           (has_writes=false, read-only) — no data loss expected.
           Session 932 (has_writes=false, read-only) same.
Approve? [y/n]:
```

After the final step (`get_blocking_queries` confirms the chain cleared), the run completes:

```json
{ "status": "complete", "summary": "Root blocker pid=867 terminated. Lock queue cleared — 3 blocked sessions resumed." }
```

### Step 5 — Feedback: was the diagnosis right?

After recovery, the operator records whether the agent's hypothesis was actually correct:

```bash
curl -s -X POST "$GW/api/v1/fleet/playbook-runs/$RUN_ID/feedback" \
  -H "Content-Type: application/json" \
  -d '{
    "feedback_type":   "triage",
    "feedback_time":   "post_incident",
    "verdict_correct": true,
    "verdict_notes":   "PID 867 idle-in-transaction — abandoned migration draft held ShareLock on accounts for 47s",
    "operator":        "alice@example.com"
  }'
```

This feeds the `accuracy_rate` for the `pbs_lock_chain_triage` series. Over many incidents, you can ask: "When `pbs_lock_chain_triage` says the root cause is an idle-in-transaction session, how often is it actually right?" That question now has a data-driven answer.

### Step 6 — Incident narrative: the full picture

A single call assembles the complete incident view — triage findings, gate decision, remediation outcome and operator feedback — from the run records and audit events created in steps 1–5:

```bash
curl -s "$GW/api/v1/incidents/$RUN_ID" | jq .
```

```json
{
  "incident_id":   "plr_a3f7c1b2",
  "started_at":    "2026-06-01T10:00:00Z",
  "resolved_at":   "2026-06-01T10:02:47Z",
  "duration_sec":  167.4,
  "operator":      "alice@example.com",

  "incident_record": {
    "incident_id":       "inc_9f2a7b1c",
    "entry_run_id":      "plr_a3f7c1b2",
    "origin":            "real",
    "status":            "resolved",
    "attribution":       "lock_contention",
    "bundle_path":       "",
    "draft_playbook_id": ""
  },

  "triage": {
    "run_id":    "plr_a3f7c1b2",
    "playbook":  "pbs_lock_chain_triage",
    "findings":  "Root blocker PID 867 idle-in-transaction for 47s, holding ShareLock on table accounts.",
    "diagnostic_report": { "hypotheses": [...], "root_cause": "PID 867 idle-in-transaction" }
  },

  "gate": {
    "approved_by":   "alice@example.com",
    "approved_at":   "2026-06-01T10:01:30Z",
    "resolution":    "approved",
    "reason":        "PID 867 confirmed idle-in-tx — safe to terminate",
    "approval_mode": "review"
  },

  "remediation": {
    "run_id":   "plr_b8e2d4f1",
    "playbook": "pbs_lock_chain_remediate",
    "outcome":  "resolved"
  },

  "feedback": {
    "feedback_type":   "triage",
    "feedback_time":   "post_incident",
    "verdict_correct": true,
    "verdict_notes":   "PID 867 idle-in-transaction — abandoned migration draft",
    "operator":        "alice@example.com",
    "submitted_at":    "2026-06-01T10:05:00Z"
  }
}
```

`incident_record` is the v0.29 incidents-table row for this run — present only when one exists (any run predating that redesign or never tracked as an incident, simply omits this field entirely). Note that `incident_record.incident_id` (`inc_9f2a7b1c`) and the top-level `incident_id` (`plr_a3f7c1b2`) are deliberately different values: the top-level one is this run's own ID, unchanged since before v0.29; the nested one identifies a separate row in the incidents table. `bundle_path`/`draft_playbook_id` are empty here because this story never actually called `create_incident_bundle` — see [Step 7](#step-7--vault-the-knowledge-compounds) for what populates them.

### Step 7 — Vault: the knowledge compounds

This incident — its chain of thought, the operator's gate reason, the remediation steps and the confirmed diagnosis — is now part of the Vault's institutional memory, in two independent ways.

**The accuracy signal**, from the feedback submitted in Step 5:

```bash
# Check accuracy for this playbook series after the feedback lands
faulttest vault accuracy pbs_lock_chain_triage \
  --gateway http://localhost:8080
```

```
=== Diagnosis Accuracy: pbs_lock_chain_triage ===
Feedback submissions: 23
Correct diagnoses:    22
Accuracy rate:        95.7%
```

The next operator who encounters a lock chain gets the same agent, the same Playbook guidance and now a 95.7% confirmed accuracy rate behind the hypothesis it produces. The drift command (`faulttest vault drift`) will flag it if that rate starts to fall — for example, if a PostgreSQL upgrade changes lock behaviour and the existing hypotheses become less reliable. That is the signal to update the Playbook guidance — but the update itself doesn't happen through the accuracy number alone.

**The content signal**, which is how the *update* actually happens: when this incident's entry playbook run concludes (`resolved`/`escalated`/`transitioned`), the gateway can synthesise a Playbook *draft* directly from the run's own audit trail — every tool call, in the order the agent actually made them — and save it to the Vault as an inactive candidate, pinned to `pbs_lock_chain_triage` so it improves the existing series rather than starting a new one. A human reviews it (`vault diff`, `vault drafts`) and only becomes live once explicitly activated (`vault activate`). This is the mechanism that actually rewrites Playbook guidance in response to what happened here, not just a number telling you it's time to. See [INCIDENTS.md § From Incident to Vault: the Full Path](INCIDENTS.md#from-incident-to-vault-the-full-path) for the complete diagram — bundle creation, `origin` tagging and the incidents-table row this specific incident's `incident_record` (Step 6, above) came from — and [VAULT.md § Draft Review Flow](VAULT.md#draft-review-flow) for the review/activation mechanics themselves.

The complete incident trail — from triage chain-of-thought through gate reason through remediation steps through confirmed diagnosis — is retrievable at any time from the audit events and the incident narrative endpoint. Nothing is ephemeral.

---

## Playbook authoring guidance

The pair of [triage](../playbooks/templates/triage-template.yaml) and [remediation](../playbooks/templates/remediation-template.yaml) templates is a good starting point for creating a new Playbook.

### `playbook_type` — required for protocol enforcement

Every playbook must declare its type:

```yaml
playbook_type: triage       # read-only investigation, ends with FINDINGS + signal line
# or
playbook_type: remediation  # corrective actions gated on approval
```

The gateway uses this field to validate drafts produced by `vault suggest-update` before they can be activated. A draft with the wrong or missing `playbook_type` will generate protocol warnings in the `vault suggest-update` output. Playbooks without `playbook_type` (legacy or runbook-style) are not validated.

`playbook_type` is an **operational field** — it is preserved from the active version when `from-trace` synthesises a new draft and is never overwritten by the LLM. If you want to change a playbook's type, do it explicitly via a manual edit before activating the new version.

Both templates ship with `playbook_type` pre-filled to the correct value. Do not change it.

### Writing effective `description` fields

The `description` is passed verbatim to the fleet planner as the job intent. Write it as a directive:

```
# Good: clear intent the planner can act on
"description": "Investigate replication lag on all production replicas. Check WAL sender state, sent/replay LSN gaps and replica disk usage."

# Weak: too vague to generate a useful plan
"description": "Check replication"
```

Reference tool names when the triage path is well-known:

```
"description": "Check connection health on all databases. Use get_server_info for active vs. max connection counts, get_blocking_queries for any blocking chains."
```

### Writing effective `guidance` fields

Guidance is injected into the planner prompt for every run. Keep it focused on what the planner might miss or get wrong:

- Tool sequencing ("begin with X before Y, because...")
- Thresholds and cut-offs ("lag > 5 minutes is a hard escalation trigger")
- Common misdiagnoses ("a lag spike during a bulk load is normal; only escalate if lag persists 15 minutes after the batch completes")
- Cross-tool correlation ("cross-check get_wait_events against get_slow_queries — a query that appears expensive in slow_queries but shows no wait events is CPU-bound, not I/O-bound")

Guidance does not need to be exhaustive — the planner has full access to the tool catalog and can reason independently. Focus on non-obvious heuristics that come from operational experience.

### Escalation conditions

List conditions where the operator must stop automated investigation and involve a human. The planner treats escalation conditions as guardrails:

```yaml
escalation:
  - "replay_lag > 5 minutes on any replica"
  - "replication slot with no active connection and LSN delta > 10 GB"
  - "WAL sender state is not 'streaming' and not 'catchup'"
```

Use specific, measurable thresholds rather than vague descriptions.

---

## Lifecycle example

A typical workflow for adding a new version of an existing Playbook:

```bash
# 1. Check the current active version
curl -s "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_vacuum_triage" \
  | jq '.playbooks[0] | {playbook_id, version, is_active}'

# 2. Create a new version in the same series (inactive by default)
NEW=$(curl -s -X POST http://localhost:8080/api/v1/fleet/playbooks \
  -H "Content-Type: application/json" \
  -d '{
    "series_id":     "pbs_vacuum_triage",
    "name":          "Vacuum & Bloat Triage",
    "version":       "1.1",
    "description":   "...",
    "guidance":      "Updated guidance: also check get_disk_usage when bloat ratio > 30%.",
    "problem_class": "capacity"
  }')
NEW_ID=$(echo "$NEW" | jq -r .playbook_id)

# 3. Test it — run the new (inactive) version directly by ID
curl -s -X POST "http://localhost:8080/api/v1/fleet/playbooks/$NEW_ID/run" \
  | jq .plan_description

# 4. Promote when satisfied
curl -s -X POST "http://localhost:8080/api/v1/fleet/playbooks/$NEW_ID/activate" \
  | jq '{playbook_id, version, is_active}'

# 5. Verify the old version is now inactive
curl -s "http://localhost:8080/api/v1/fleet/playbooks?series_id=pbs_vacuum_triage&active_only=false" \
  | jq '.playbooks[] | {version, is_active}'
```

---

## Playbook schema reference

Full field reference for the `Playbook` object returned by all endpoints:

| Field | Type | Description |
|---|---|---|
| `playbook_id` | string | Unique identifier (`pb_` prefix) |
| `series_id` | string | Stable series identifier (`pbs_` prefix); shared across versions |
| `name` | string | Human-readable name |
| `description` | string | Planner intent — passed verbatim at run time |
| `problem_class` | string | `performance` \| `availability` \| `capacity` \| `data_integrity` \| `security` |
| `symptoms` | []string | Observable indicators that should trigger this Playbook. Used for automatic playbook selection on `entry_point` playbooks — see the field reference above. |
| `guidance` | string | Expert reasoning injected into the planner prompt |
| `escalation` | []string | Conditions requiring human escalation |
| `target_hints` | []string | Tag names or server name patterns for target resolution |
| `related_playbooks` | []string | `pb_*` IDs of related Playbooks |
| `author` | string | Author identity or team name |
| `version` | string | Free-form version string |
| `is_active` | bool | `true` if this is the active version in its series |
| `is_system` | bool | `true` for Playbooks shipped with aiHelpDesk (read-only) |
| `source` | string | `system` \| `imported` \| `manual` |
| `entry_point` | bool | `true` marks a Playbook an investigation can start from. Triage entry points are matched against a query's symptoms by automatic selection; a Playbook that is not an entry point is reached only by a hand-off. See the [reference](PLAYBOOK_REFERENCE.md) for which are which. |
| `escalates_to` | []string | Series IDs (`pbs_*`) of Playbooks to consider next if this Playbook's hypothesis is disproven by the collected evidence. Injected into the agent prompt as escalation context. |
| `requires_evidence` | []string | Log patterns or error signals expected to be present before this Playbook is selected. Expressed as case-insensitive substrings or regex fragments (e.g. `"FATAL.*invalid value for parameter"`). At run time the Gateway checks these patterns against the `context` field of the run request and emits `warnings` for any that are missing. Execution is never blocked — warnings are advisory only. |
| `execution_mode` | string | `fleet` (default) — routes through the fleet planner and returns a `FleetPlanResponse`. `agent` — routes directly to an agent as an autonomous triage session; the agent collects evidence, forms hypotheses and returns a structured diagnosis with recommended (not executed) remediation steps. `agent_approve` — the gateway drives a step-by-step loop: the LLM proposes one action at a time, the operator approves each step before it executes, the gateway executes via direct tool dispatch and the LLM re-plans based on the result; returns `202 Accepted` with `pending_approval` status until the run completes. See [agent_approve execution mode](#agent_approve-execution-mode). |
| `agent_name` | string | For `execution_mode: agent` and `agent_approve` Playbooks, the agent to route to. Defaults to the database agent (`database_agent`) if omitted. Use `sysadmin_agent` for Playbooks that require host-level diagnostics. |
| `approval_mode` | string | Default approval mode for runs of this Playbook: `auto`, `session` or `manual`. Can be overridden per run via the request body. Defaults to `""` which is treated as `manual` (safe default). For Playbooks that cross agent boundaries via auto-chaining, this also gates cross-agent escalation — see [Approval modes](#approval-modes). |
| `root_cause_classes` | object | Attribution taxonomy for conclusion-stability certification. **Triage playbooks only.** Contains `version` (semver string, e.g. `"1.0"`) and `classes` (list of kebab-case root-cause labels, 3–6 entries). Omit for remediation playbooks. See [ATTRIBUTION_CERTS.md](ATTRIBUTION_CERTS.md). |
| `stats` | object | Inline run statistics for the Playbook's series. Populated by `GET /fleet/playbooks` (list); omitted when no runs have been recorded. See `PlaybookRunStats` below. Not persisted — computed on read. |
| `created_at` | RFC3339 | Creation timestamp |
| `updated_at` | RFC3339 | Last update timestamp |

### `PlaybookRunStats` object

Returned inline in `GET /fleet/playbooks` and by `GET /fleet/playbooks/{playbookID}/stats`. Stats are **series-wide** — they aggregate all versions of a Playbook.

| Field | Type | Description |
|---|---|---|
| `series_id` | string | Series the stats belong to |
| `total_runs` | int | Total number of recorded runs |
| `resolved` | int | Runs with `outcome=resolved` |
| `escalated` | int | Runs with `outcome=escalated` |
| `abandoned` | int | Runs with `outcome=abandoned` |
| `resolution_rate` | float | `resolved / total_runs` (0–1) |
| `escalation_rate` | float | `escalated / total_runs` (0–1) |
| `last_run_at` | string | Timestamp of the most recent run |
| `feedback_count` | int | Number of `(triage, post_incident)` feedback submissions for this series where `verdict_correct` was explicitly set |
| `correct_count` | int | Number of submissions with `verdict_correct=true` |
| `accuracy_rate` | float | `correct_count / feedback_count` (0–1); `0` when no feedback has been submitted |

**How outcomes are set:**

| Outcome | How it gets recorded |
|---|---|
| `resolved` | Agent-mode: Gateway parses a `FINDINGS:` line with no follow-on signal, **or** the `FINDINGS:` line contains `recommended=monitor` or `recommended=no_changes_needed`. Fleet-mode: operator PATCHes the run after confirming the plan resolved the issue. |
| `transitioned` | Agent-mode: Gateway parses a `TRANSITION_TO: <series_id>` signal; `transitioned_to` is set to that series ID. Indicates the triage-to-remediation handoff completed within the same problem domain. |
| `escalated` | Agent-mode: Gateway parses an `ESCALATE_TO: <series_id>` signal; `escalated_to` is set to that series ID. Indicates a true cross-domain handoff to a different agent. |
| `abandoned` | Operator explicitly PATCHes the run with `outcome=abandoned` — used when an investigation was started but not completed (e.g. alert cleared before diagnosis, wrong Playbook selected). Also set when a gate is denied. |
| `unknown` | Default at run start. Remains `unknown` if the agent's response contained no parseable signal and the operator has not yet patched the run. Runs that stay `unknown` are **not counted** in `resolution_rate` or `escalation_rate` — only the denominator `total_runs` includes them. |

`resolution_rate` and `escalation_rate` use `total_runs` (not `resolved + escalated`) as the denominator, so `unknown` and `abandoned` runs dilute the rates. A low `resolution_rate` on an agent-mode Playbook often means the agent is not producing parseable `FINDINGS:` signals — check the `findings_summary` field on recent runs via `GET /playbook-runs/{runID}`.
