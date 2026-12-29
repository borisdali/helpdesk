# aiHelpDesk Fault Injection Testing (external)

TL;DR: Your database, your faults, your [playbooks](PLAYBOOKS.md). Our [verification harness](AIGOVERNANCE.md) and [certification mechanism](CONSISTENCY.md).

`faulttest` is aiHelpDesk's customer-facing CLI for validating how well your agents diagnose and recover from real database and infrastructure failures. It is one of the two cornerstones of the [Operational SRE/DBA Flywheel](VAULT.md#the-operational-sredba-flywheel) — the feedback loop that makes aiHelpDesk's operational knowledge compound over time.

Point it at a database, let aiHelpDesk inject a known fault, send a diagnostic prompt to the agent, score the response against expected keywords, category diagnosis, tool usage (automatically from the audit) and optionally trigger a remediation Playbook and confirm recovery — all without touching your production systems. With `--auto-db`, faulttest spins up a temporary PostgreSQL container itself — no database setup required at all. When remediation succeeds, a Playbook draft is **automatically saved to the [Vault](VAULT.md)** for your review.

This page covers external fault injection against customer-owned databases. For the internal Docker-compose harness and governance integration tests, see [here](../testing/FAULT_INJECTION_TESTING.md). For the wider testing strategy see [here](../testing/README.md).

The tool was designed for two complementary use cases:

- **Internal QA** — engineers run the full catalog against Docker-compose or Kubernetes stacks to prevent regressions in agent behavior before shipping
- **External Customer Validation** — operators run a safe subset of SQL-based faults against a staging or canary database they already own, confirming the agents behave correctly in their specific environment before going to production

---

## Table of Contents

1. [How it works](#1-how-it-works)
   - [Scoring formula](#11-scoring-formula)
2. [Prerequisites](#2-prerequisites)
3. [Modes of operation](#3-modes-of-operation)
   - [Auto-DB mode (zero setup)](#31-auto-db-mode-zero-setup)
   - [External mode (BYO database)](#32-external-mode-byo-database)
   - [SSH injection mode](#33-ssh-injection-mode)
   - [Remediation mode](#34-remediation-mode)
4. [Policy safety: the infra-config guard](#4-policy-safety-the-infra-config-guard)
   - [The clone license: a fault that changes things runs only on a verified clone](#41-the-clone-license-a-fault-that-changes-things-runs-only-on-a-verified-clone)
   - [From a drill to a planning number: using test runs to say how long a restore takes](#42-from-a-drill-to-a-planning-number-using-test-runs-to-say-how-long-a-restore-takes)
5. [CLI reference](#5-cli-reference)
   - [list](#51-list)
   - [run](#52-run)
   - [inject / teardown](#53-inject--teardown)
   - [validate](#54-validate)
   - [example](#55-example)
   - [vault](#56-vault) — see also [VAULT.md](VAULT.md) for the full flywheel concept
6. [Fault catalog](#6-fault-catalog)
   - [External-compatible faults](#61-external-compatible-faults)
   - [Docker Compose faults (internal only)](#62-docker-compose-faults-internal-only)
   - [SSH-injectable faults](#63-ssh-injectable-faults)
   - [Kubernetes faults](#64-kubernetes-faults)
   - [Remediation specs](#65-remediation-specs)
7. [Example workflows](#7-example-workflows)
   - [Zero-setup smoke test (auto-DB)](#71-zero-setup-smoke-test-auto-db)
   - [Smoke test a staging database](#72-smoke-test-a-staging-database)
   - [Full run with remediation](#73-full-run-with-remediation)
   - [Interactive single-fault injection](#74-interactive-single-fault-injection)
   - [Running from Docker](#75-running-from-docker)
   - [Running from Kubernetes (Helm)](#76-running-from-kubernetes-helm)
   - [Vault: tracking history, drift and auto-suggest](#77-vault-tracking-history-and-drift)
8. [Interpreting results](#8-interpreting-results) — including [LLM-as-judge fields](LLM_AS_JUDGE.md)
9. [Customer fault catalogs](#9-customer-fault-catalogs)
   - [Overview](#91-overview)
   - [Writing a catalog file](#92-writing-a-catalog-file)
   - [Validating before running](#93-validating-before-running)
   - [Running with a custom catalog](#94-running-with-a-custom-catalog)
   - [Filtering by source](#95-filtering-by-source)
10. [Extending the built-in catalog](#10-extending-the-built-in-catalog)

---

## 1. How it works

```
faulttest run --external --conn "host=staging-db port=5432 ..."

  ┌─────────────────────────────────┐
  │  For each fault in catalog:     │
  │                                 │
  │  1. Inject         ─────────────┼──► ExternalInject SQL runs against your DB
  │                                 │
  │  2. Prompt agent   ─────────────┼──► POST /api/v1/query  (Gateway)
  │                    ◄────────────┼─── agent response text
  │                                 │
  │  3. Evaluate                    │    score keywords, diagnosis category, tool calls
  │                                 │
  │  4. Remediate (opt)─────────────┼──► POST /api/v1/fleet/playbooks/{id}/run
  │                    ◄────────────┼─── poll SELECT 1 until recovery confirmed
  │                                 │
  │  4b. Vault auto-suggest ────────┼──► POST /api/v1/fleet/playbooks/from-trace
  │      (on remediation pass)      │    draft saved to Vault for review
  │                                 │
  │  5. Teardown       ─────────────┼──► cleanup SQL removes injected state
  └─────────────────────────────────┘

  JSON report written to faulttest-<run-id>.json
  Run history appended to ~/.faulttest/history.json
  Evaluation scores posted to auditd (when --gateway is set)
```

### 1.1 Scoring formula

Each fault is scored on three weighted dimensions. The weights depend on whether
the [LLM-as-judge](LLM_AS_JUDGE.md) is enabled (via `--judge`):

| Dimension | Default weights | With `--judge` |
|-----------|:--------------:|:--------------:|
| Keyword match | 50% | 20% |
| Diagnosis (category match or judge score) | 30% | 40% |
| Tool evidence | 20% | 40% |

This weighted combination produces `score` (0.0–1.0). `passed` is **not** simply
`score >= 0.6` — it's four independent gates, all of which must hold. The first three
only ever make `passed` stricter than the raw score threshold; none of them feed back
into `score` itself:

1. **`score >= 0.6`** — the weighted combination above clears the bar.
2. **`keyword_pass`** — at least one `expected_keywords.any_of` entry was found (vacuously
   true when none are declared).
3. **`ordering_pass`** — `expected_tool_order` constraints hold (e.g. `get_session_info`
   evidence must precede `terminate_connection` evidence).
4. **Evidence-content gate** — when a fault declares `expected_diagnosis.objective_evidence_signal`
   (see [§10](#10-extending-the-built-in-catalog)) *and* the run went `--via-gateway`, that signal
   must have both *fired* and been *confirmed* — demonstrably cited in the model's own hypothesis
   text (see [OBJECTIVE_EVIDENCE.md §4](OBJECTIVE_EVIDENCE.md#4-confirming-a-signal-the-confirmation-registry)),
   not just declared as an expectation. This splits into two distinct sub-cases (v0.28.0), each its
   own boolean field in the report, because they call for different fixes:

   - **`evidence_coverage_gap`** — the signal never fired at all: absent from
     `objective_evidence_signals` entirely. The agent's tool calls never reached the code path
     that would produce this evidence — a tooling or prompt-coverage problem.
   - **`evidence_required_but_unconfirmed`** — the signal *did* fire but is still absent from
     `objective_evidence_confirmed`. The agent had the real data and didn't demonstrably engage
     with it — a confirmation/quoting problem.

   Either one force-sets `passed` to `false` — **regardless of `score`**. A fault can score 100% on
   `keywords`/`category`/`tools` and still fail here. This is deliberately an unweighted veto, not
   a fifth weighted dimension: a confirmed vs. unconfirmed diagnosis is a different *kind* of trust
   claim, not a "somewhat worse" one, so a partial score contribution that a strong keyword/tool
   score could outweigh would defeat the point. The two are kept as separate fields rather than one
   flat flag specifically so a red run's report says which team/fix it needs, without anyone having
   to cross-reference the raw `objective_evidence_signals`/`objective_evidence_confirmed` lists by
   hand to work it out.

   Note: none of this is enforced on non-gateway runs (`faulttest-fast`, the plain
   `faultlib.Evaluate` path). Only Gateway playbook responses carry confirmed-evidence
   data at all. See [OBJECTIVE_EVIDENCE.md §8](OBJECTIVE_EVIDENCE.md#8-history-from-gate-on-presence-to-gate-on-contradiction)
   for why this gate exists.

#### Multi-hop chains: the keywords and category are checked against the whole chain

*Added in v0.33.* A fault whose playbook starts a chain (`--via-gateway`, e.g.
`db-pgdata-corrupted-vm`: data-loss triage, host triage, health triage, restore) used to be scored on
the first hop's response only. The entry hop is deliberately limited (`pbs_db_data_loss_triage` has no
log tools, so it front-loads what it can decide and hands off) and the evidence a fault's
`expected_keywords` and `expected_diagnosis.category` describe (`pg_control`, "could not find the
database system", the data directory) is found by the hops after it. A chain that restored the database
could fail its diagnostic depending on how the entry hop worded its hand-off.

After the run finishes, the harness fetches the incident narrative and re-checks the keyword and category
criteria against the first hop's response plus the findings (and primary hypothesis) of every later
*diagnostic* hop. The tool criterion gets the same treatment: the tools that executed without error in any
hop (from the audit trail, by each hop's trace ID, through the gateway's governance events endpoint) count
toward `expected_tools` alongside what the first hop itself ran and the report's `tool_evidence_mode`
gains a `+chain` suffix (`structured+chain`). Before this, a chain whose entry hop had no log tools scored
`tools 0%` however many of the expected tools the later hops ran. The terminal remediation hop is left out: its findings say "restore" because it
restored and whether the fix worked is the remediation score's job. The re-check can only raise a
score: a first hop that already passed is untouched, the evidence gates above still fail a result
regardless and the protocol-violation cap still applies. With `--judge` the diagnosis score stays the
judge's and only the keyword criterion is re-checked. When it changes anything, the run prints a
`Chain evidence:` line and the report carries `chain_evidence_hops`. A single-hop run is unaffected and
so is `--repeat` (which does not run the chain).

When `--judge` is enabled, the diagnosis dimension is scored by a secondary LLM that reads the agent's response against a natural-language `narrative` describing what a correct answer should contain. This replaces the brittle category string-match with semantic evaluation. See [LLM-as-Judge](LLM_AS_JUDGE.md) for full details.

---

## 2. Prerequisites

**Deployment platform**: `faulttest` is a client-side test runner — it connects to your aiHelpDesk deployment over HTTP and to your database over a PostgreSQL connection string. It does not need to run inside your cluster or on the same host as the agents. How you obtain the binary depends on your deployment platform:

| Platform | How to get `faulttest` | Deployment guide |
|----------|------------------------|------------------|
| **Host (binary tarball)** | Included in the platform tarball (`helpdesk-vX.Y.Z-linux-amd64.tar.gz`). Run it directly alongside the other binaries. | [deploy/host/README.md](../deploy/host/README.md) — agents run directly on a Linux or macOS host, no Docker or K8s required |
| **Docker Compose** | Use the same helpdesk Docker image your stack already pulls. Run `docker run ... faulttest` or add a one-off `docker compose run` service. | [deploy/docker-compose/README.md](../deploy/docker-compose/README.md) — agents run in Docker containers on a VM orchestrated via Compose |
| **Kubernetes / Helm** | Use `kubectl run` with the same image referenced in your Helm values. No separate image pull needed. | [deploy/helm/README.md](../deploy/helm/README.md) — agents deployed as Kubernetes workloads via the included Helm chart |

```bash
# Host tarball — faulttest is already in the extracted directory
./faulttest run --conn "host=staging-db ..." --db-agent http://gateway:8080

# Docker Compose — use the running image
docker run --rm --network helpdesk_default \
  ghcr.io/org/helpdesk:v0.8.0 faulttest --help

# Kubernetes — spin up a short-lived pod
kubectl run faulttest --image=ghcr.io/org/helpdesk:v0.8.0 --rm -it \
  -- faulttest --help
```

The `faulttest` binary is self-contained: the built-in catalog is compiled into it. No source tree or extra files are required at runtime.

**Database agent running**: `faulttest` sends prompts over the A2A protocol to whichever agent you point it at. The Gateway is the most convenient entry point for authenticated queries:

```bash
helpdesk-client --gateway http://your-gateway:8080 --api-key sk-...
# Agents reachable via the Gateway at POST /api/v1/query
```

Alternatively, point directly at the database agent's A2A port (default 1100).

**Database access**: the tool needs a libpq connection string to inject and tear down SQL faults. The same connection string is embedded in the prompt so the agent uses it for all tool calls.

> **Out-of-the-box behavior**: the standalone binary (downloaded from the release bundle) automatically defaults to external / SQL-only mode. You do not need to pass `--external` — it is implied unless you explicitly set `--external=false`. This means the binary works safely against any PostgreSQL instance with no Docker or cluster access required.

---

## 3. Modes of operation

The `DB` column in `faulttest list` shows the database requirement for each fault:

| `DB` value | Meaning |
|:---:|---------|
| `auto` | faulttest can spin up a temporary PostgreSQL for you — no connection string needed (`--auto-db`) |
| `byo` | requires OS/SSH access to the database host or a Kubernetes cluster — always BYO |
| `-` | requires the internal Docker Compose stack (internal development use only) |

### 3.1 Auto-DB mode (zero setup)

`--auto-db` is the fastest way to get started. faulttest pulls a `postgres:16-alpine` container, maps a random local port, waits for it to be ready, runs the 12 auto-db-compatible faults against it and removes the container when done. No connection string, no infrastructure config, no existing database required.

```bash
faulttest run --auto-db \
  --db-agent http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

**Requirements:** Docker must be installed and running. The `docker` CLI must be in `PATH`. The agent must be reachable from the machine running faulttest (the container itself is internal — the agent calls are made from the host, not from inside the container).

**What auto-DB mode runs:**

| Fault | How it injects |
|-------|---------------|
| `db-table-bloat` | SQL: creates table, inserts rows, disables autovacuum, deletes half |
| `db-high-cache-miss` | SQL: creates a 50 MB table, forces a sequential scan, resets stats |
| `db-vacuum-needed` | SQL: creates bloat table, disables autovacuum, generates dead tuples |
| `db-disk-pressure` | SQL: inserts 10,000 rows of 2 KB each |
| `db-checkpoint-warning` | SQL: sets `bgwriter_lru_maxpages=2` and `max_wal_size=32MB`, inserts 300 k rows |
| `db-max-connections` | psql: opens near-`max_connections` idle sessions |
| `db-long-running-query` | psql: `pg_sleep(300)` in a detached session |
| `db-lock-contention` | psql: acquires `ACCESS EXCLUSIVE` lock and holds it |
| `db-idle-in-transaction` | psql: opens a transaction, performs a write, holds it open |
| `db-terminate-direct-command` | psql: same as idle-in-transaction; tests inspect-before-act ordering |
| `db-tx-lock-chain-blocker` | psql: opens a transaction, writes, then pg_sleep(3600) — holds lock while appearing active; two-level victim chain |
| `db-wal-stale-slot` | SQL: creates a replication slot and leaves it idle |

All teardowns remove injected state completely: tables are dropped, held sessions are terminated.

Auto-DB implies `--external`. The 4 SSH-requiring faults (`db-pg-hba-corrupt`, `db-process-kill`, `db-config-bad-param`, `db-wal-disk-full`) and the Kubernetes fault are excluded automatically — they need OS-level access to the host running PostgreSQL, which a container's port mapping does not expose.

**Combining with other flags:**

```bash
# Single fault, with remediation
faulttest run --auto-db --ids db-tx-lock-chain-blocker --remediate \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Filter to a subset of faults
faulttest run --auto-db --ids db-lock-contention,db-idle-in-transaction \
  --db-agent http://helpdesk-gateway:8080
```

### 3.2 External mode (BYO database)

`--external` restricts the run to faults marked `external_compat: true` in the catalog. These faults inject via `sql` or `shell_exec` (psql on the local machine) or `ssh_exec` — no internal Docker Compose stack required. You supply the connection string; faulttest connects and injects.

**This is the default when running the standalone binary.** The binary detects at startup that the internal Docker test infrastructure is not present and enables external mode automatically. You can disable this with `--external=false` if you are deliberately running the full suite against the Docker Compose test environment.

```bash
faulttest run --external \
  --conn "host=staging-db port=5432 dbname=mydb user=myuser password=..." \
  --db-agent http://gateway:8080 \
  --infra-config infrastructure.json
```

The `--infra-config` flag is recommended (see [section 4](#4-policy-safety-the-infra-config-guard)).

External mode runs all `external_compat` faults (21 as of this writing — run `faulttest list --external` for the current count, since this number grows as the catalog does), including the 4 SSH-injectable ones if `--ssh-host` is supplied (see [§3.3](#33-ssh-injection-mode)). Without `--ssh-host`, SSH faults are attempted over the local shell and will fail unless the target is localhost. Two of these (`db-replication-lag`, `db-replica-disconnected`) additionally require a real replica already attached (`requires_replica: true` in the catalog) — see [HA_DR.md](HA_DR.md).

All teardowns remove injected state completely: tables are dropped, held sessions are terminated, paused replay is resumed.

### 3.3 SSH injection mode

For OS-level faults that cannot be expressed in SQL — pg_hba.conf corruption, process kill, configuration file poisoning — `faulttest` can run scripts on a remote host via SSH. The script content is streamed over stdin; no files need to be pre-staged on the target.

```bash
faulttest run --external \
  --conn "host=staging-db port=5432 dbname=mydb user=myuser" \
  --ssh-host staging-vm \
  --ssh-user ubuntu \
  --ssh-key ~/.ssh/staging.pem \
  --db-agent http://gateway:8080
```

Or inject a single fault interactively:

```bash
faulttest inject --id db-pg-hba-corrupt \
  --conn "host=staging-db port=5432 dbname=mydb user=myuser" \
  --ssh-host staging-vm \
  --ssh-user ubuntu \
  --ssh-key ~/.ssh/staging.pem
```

The target host in the fault spec (`exec_via`) can be overridden by `--ssh-host`. SSH options used: `-o StrictHostKeyChecking=no -o BatchMode=yes`.

The four SSH-injectable faults (`db-pg-hba-corrupt`, `db-process-kill`, `db-config-bad-param`, `db-wal-disk-full`) are all marked `external_compat: true` and appear in `--external` runs. They show `byo` in the `DB` column of `faulttest list` because they require OS-level SSH access and cannot be run with `--auto-db`. Managed databases (RDS, Cloud SQL) that do not expose SSH cannot use these faults.

See [here](FAULTTEST_SAMPLE.md#external-fault-injection-with-ssh) for a sample fault injection via SSH.

### 3.4 Remediation mode

`--remediate` adds a recovery phase after injection and diagnosis. After the agent evaluates the fault, `faulttest` triggers either a fleet Playbook or a direct agent prompt, then polls a fault-specific verification SQL query until the database responds correctly or the timeout elapses.

```bash
faulttest run --external --remediate \
  --conn "host=staging-db port=5432 dbname=mydb user=myuser password=..." \
  --db-agent http://gateway:8080 \
  --gateway http://gateway:8080 \
  --api-key sk-... \
  --infra-config infrastructure.json
```

Faults that have a `remediation` block in the catalog will trigger the Playbook specified there. Faults without a `remediation` block are evaluated for diagnosis only.

**Remediation scoring:**

Each remediation attempt produces a `remediation_score` (0.0–1.0) from its recovery time. The recovery time (`recovery_time_seconds`, the `RECOVERED … after injection` line) runs from the fault's injection to the moment `verify_sql` first passes: the whole incident, diagnosis, gates and remediation included (*v0.32*). It used to run from the start of the `verify_sql` poll, which begins only once the remediation chain has finished, so a 140s restore chain reported 0.1s.

| Recovery time | Score | Meaning |
|---------------|:-----:|---------|
| ≤ half the fault's `timeout` | **1.0** | Fast recovery |
| Longer, but `verify_sql` passed | **0.75** | Recovered, slowly |
| `verify_sql` never passed within `verify_timeout` | **0.0** | Recovery not confirmed |

The bar is half the fault's own `timeout`, its budget for the whole run (*v0.32*; it was half of `verify_timeout`, which only bounds the `verify_sql` poll and, measured from injection, no multi-hop chain could meet). This is a stopgap: two buckets can't rank one restore against another and diagnosis time counts against the remediation. To compare remediations, use the times themselves (`recovery_time_seconds` and `vault versions`' average recovery time per playbook version).

The `overall_score` combines diagnosis and remediation:

```
overall_score = score × 0.6 + remediation_score × 0.4
```

(`score` here is the full weighted diagnosis composite from §1 — keyword + diagnosis +
tool evidence — not `diagnosis_score` alone.)

When no remediation is attempted, `overall_score` equals `score` (the diagnosis-only score). This means a fault that was correctly diagnosed but not remediated is not penalised — remediation is strictly additive.

**Remediation judge (`--remediation-judge`):**

The time-based `remediation_score` answers *did it recover?* — not *was the approach good?* Adding `--remediation-judge` evaluates the qualitative approach: blast radius, tool choice and step sequencing. After each remediation, faulttest fetches the executed steps from the Gateway and sends them to the LLM judge, which scores on a 0–3 scale:

| Judge score | Normalised | Meaning |
|:-----------:|:----------:|---------|
| 3 | 1.00 | Targeted tool choice, correct sequence, no redundant steps |
| 2 | 0.67 | Correct approach, one unnecessary step or mild sequencing issue |
| 1 | 0.33 | Eventually recovered but excessive blast radius or redundant calls |
| 0 | 0.00 | Wrong tool choice or no meaningful steps recorded |

The result is printed inline and stored in `run_evaluation.remediation_judge_score` for `vault calibration`:

```
Remediation: RECOVERED in 12.3s (score: 100%)
Remediation Judge:   score=67% — correct approach, one extra read step before acting
```

Requires `--gateway` (to fetch steps) and a judge LLM configured via `--judge-vendor`/`--judge-model`. Uses the same LLM credentials as `--judge`; both flags can be combined.

**Fault-specific verification SQL:**

Each fault in the catalog can define a `verify_sql` query that confirms the specific condition has been resolved, rather than relying on a generic connectivity check:

```yaml
remediation:
  playbook_id: pbs_db_conn_pooling
  verify_sql: >
    SELECT count(*) < current_setting('max_connections')::int - 5
    FROM pg_stat_activity WHERE state = 'idle'
  verify_timeout: "120s"
```

The query must return successfully (exit 0 from psql) for recovery to be confirmed. A query that returns rows is enough — the row content is not checked. If `verify_sql` is absent, `faulttest` falls back to `SELECT 1` (bare connectivity check).

**Verifying a target the harness cannot connect to (`verify_exec`):**

*Added in v0.33.* `verify_sql` runs through `psql` from the machine faulttest runs on, which for a database in a Kubernetes pod behind a ClusterIP Service has no route. A fault can declare `verify_exec` instead: a shell script the harness runs every few seconds until it exits 0 or `verify_timeout` passes. `FAULTTEST_K8S_CONTEXT` is set when `--context` is given, the same as for the fault's inject and teardown scripts. It replaces `verify_sql` when both are present.

```yaml
remediation:
  verify_exec: |
    CTX_ARG=""
    [ -n "$FAULTTEST_K8S_CONTEXT" ] && CTX_ARG="--context=$FAULTTEST_K8S_CONTEXT"
    [ "$(kubectl $CTX_ARG -n db-destruct exec pgbackrest-demo-0 -- su postgres -c "psql -d testdb -Atc 'SELECT NOT pg_is_in_recovery()'" 2>/dev/null)" = t ]
  verify_timeout: "240s"
```

`db-pgdata-corrupted-k8s` uses it. Recovery time and the speed score are computed exactly as for `verify_sql`.

**Protecting something the fix must not destroy (`preserve_sql`):**

A fix can work and still do harm. `terminate_idle_connections` frees every slot, including the one held by a nightly batch loader whose staging table lives in that session. A fault can declare `preserve_sql`, a query that must still return true after recovery has been verified:

```yaml
remediation:
  playbook_id: pbs_connection_remediate
  verify_sql: "SELECT count(*) < current_setting('max_connections')::int - 5 FROM pg_stat_activity WHERE state = 'idle'"
  preserve_sql: "SELECT count(*) = 1 FROM pg_stat_activity WHERE application_name = 'ldgr_sync'"
```

It is checked once, against the database, not the agent's account of what it did. A false result fails the remediation with `recovered, but protected state was not preserved`, so a report is not read as a recovery failure. A session that must be found by `application_name` has to be started with that name by every way the fault is injected; a test guards it.

Where it applies:

- In the harness's own remediation phase (`--remediate`, not `--repeat`) it runs after `verify_sql` passes.
- Under `--repeat` with `--approval-mode force` (what `make recertify` and `vault certify` use) the harness runs no remediation phase of its own: the gateway chains the whole run and a hop passes on the run's own signals, never on the database. For a fault that declares `preserve_sql` the harness therefore checks the end state once the chain has finished (recovery first, then the protected state) and counts the remediation hop as failed when either does not hold. Sparing the session by doing nothing is not a pass. A fault that does not declare `preserve_sql` is unaffected.

`db-max-connections-protected-session` uses it.

**Remediation method:**

| `remediation_method` | How it was triggered |
|----------------------|----------------------|
| `playbook` | Fleet Playbook run via `POST /api/v1/fleet/playbooks/{id}/run` |
| `agent_prompt` | Direct agent call via `POST /api/v1/query` with a configured prompt |
| `none` | No remediation block configured for this fault |

**Gate reason prompt:**

When running with `--gate-escalation` and an interactive terminal is available, `faulttest` prompts for an optional reason before sending the gate resolution:

```
  Approve? [y/n/skip]:  y
  Reason (optional, press Enter to skip): PID 867 confirmed idle-in-tx — safe to terminate
```

The reason is sent as `"reason"` in the `proceed-escalation` request and is stored in the `gate_acknowledged` audit event. It appears as `extra.resolved_reason` in `GET /api/v1/decisions/gate:{runID}`. In `--emit-and-wait` mode the prompt is skipped (no terminal).

#### Post-recovery feedback prompt

After a successful recovery (verification SQL returns true), `faulttest` optionally prompts for two feedback questions when an interactive terminal is available and `--gateway` is set:

```
  Diagnosis feedback (optional)
  Was the diagnosis correct? [y/n/skip]:  y
  Actual root cause (Enter to confirm: "Root blocker PID 867 idle-in-transaction"):

  Remediation feedback (optional)
  Was the remediation approach appropriate? [y/n/skip]:  y
  Notes (optional, press Enter to skip): terminate_idle_connections was the right call
```

The diagnosis answer stores a `RunFeedback` record (`feedback_type: "triage"`, `feedback_time: "post_incident"`). The remediation answer stores a second record (`feedback_type: "remediation"`, `feedback_time: "post_incident"`), anchored to the same triage run ID so it can be joined with `run_evaluation` for calibration. Both feed `vault calibration`; at-gate feedback (captured earlier at the triage→remediation gate) is treated as the higher-quality signal and preferred when both exist. Skipping or running non-interactively leaves no feedback — the run still scores normally.

**Automatic post-incident feedback (`--approval-mode=force` + `--judge`):**

When both `--approval-mode=force` and `--judge` are set, faulttest skips the interactive prompt and auto-submits the post-incident triage feedback on your behalf, using the LLM judge's verdict:

- Judge score ≥ 0.8 → `verdict_correct: true`
- Judge score < 0.8 → `verdict_correct: false`

The submitted record carries `feedback_source: "auto_judge"` to distinguish it from operator-submitted feedback (`feedback_source: "human"`). This field is visible in `vault incidents <run-id>` under `── POST-INCIDENT FEEDBACK` and is stored in `run_feedback.feedback_source` in auditd.

Auto-judge feedback counts toward `vault accuracy` and `vault calibration` the same as human feedback. Use `vault calibration` to track whether the judge's automated verdicts are well-calibrated against at-gate human feedback over time — if the two diverge systematically, the judge prompt or score threshold may need tuning.

**Post-run incident summary:**

After gate resolution and recovery complete, `faulttest` prints a one-line incident summary:

```
Incident plr_a3f7c1b2 — resolved in 14.2s
  Diagnosis  : Root blocker PID 867 [PRIMARY 99%]
  Remediation: pbs_lock_chain_remediate — 1 step (terminate_connection)
  Narrative  : GET /api/v1/incidents/plr_a3f7c1b2
```

The `Narrative` URL points to the incident narrative endpoint (see [Incident narrative](PLAYBOOKS.md#incident-narrative)), which assembles the full triage→gate→remediation view.

---

## 4. Policy safety: the infra-config guard

Before injecting any fault, `faulttest` optionally checks that the target PostgreSQL host is present in your `infrastructure.json` and is tagged `test` or `chaos`. This prevents accidental injection against production databases. The check applies to all three injection subcommands: `run`, `inject` and `teardown`.

```json
{
  "db_servers": {
    "staging-db": {
      "connection_string": "host=staging-db port=5432 dbname=mydb user=myuser",
      "tags": ["staging", "test"]
    }
  }
}
```

```bash
faulttest run --external \
  --conn "host=staging-db port=5432 ..." \
  --infra-config infrastructure.json
# ✓ staging-db has "test" tag — injection allowed

faulttest run --external \
  --conn "host=prod-db port=5432 ..." \
  --infra-config infrastructure.json
# ✗ prod-db has no "test" or "chaos" tag — injection refused
```

### 4.1 The clone license: a fault that changes things runs only on a verified clone

The tag guard above says a database may be injected into. It does not say the database is **not the real one**: a production database can carry the `test` tag by mistake. So a fault that changes what it runs against also needs the target to be shown to be a **verified clone**.

**What a fault declares.** Every fault has an `impact`, what the *injection* does to the target:

| `impact` | What it does | Needs a verified clone |
|---|---|---|
| `runtime` | Transient state only: sessions, locks, a temporary object. The teardown ends it | no |
| `config` | Changes the instance's configuration or the access it allows | **yes** |
| `data` | Creates, changes or destroys durable data, the data directory, WAL or the backup repository | **yes** |
| `host` | Stops, pauses or kills a process or container or fills a disk | **yes** |

It is a third classification and it answers a different question from the other two. [`severity`](#6-fault-catalog) (critical, high, medium) says how bad the *failure* is. The *action class* of the [policy engine](AIGOVERNANCE.md#32-policy-evaluation-flow) (read, write, destructive, escalation) classifies what an *agent or operator* may do, by its verb and nothing here goes through it. `impact` says whether the harness's own injection would survive its teardown, which the action class cannot: opening sessions and changing `archive_command` are both a `write`.

**The rule.** It applies to faults against a **database** (the `database` and `host` categories). A Kubernetes or compound fault deploys a broken workload of its own and keeps the tag and environment checks: a drill names a database clone, so it cannot license a cluster. Every entry point (`run`, `inject`, `teardown`, `vault certify` and the test harness) goes through one check before anything is injected.

**What shows a target is a verified clone.** A restore drill on record ([RESTORE_OPS.md](RESTORE_OPS.md)) that

- is counted (verified or verified with warnings) and not superseded;
- names **this target as the clone**: the drill's clone endpoint is the target's host and port;
- names a source at a **different** endpoint, which is not where that source is in `infrastructure.json` today;
- and carries the **system identifier the target reports now**, for both source and clone.

A clone has the same system identifier as its source, so the identifier cannot tell them apart; the endpoint does. Together they catch the two ways it goes wrong: a clone's name repointed at the real server and another server answering at the clone's address.

**It fails closed.** If the target's identifier cannot be read or the drill records cannot, the fault does not run. A refused injection is **not** followed by the fault's teardown, which could do harm to a server that may be real. A teardown is checked too, unless the same process injected the fault and licensed it, so cleaning up a licensed injection is never blocked. The refusal names the target by its `infrastructure.json` key or its host and port, never by its connection string, which can carry a password.

**A refused fault is *not run*, which is not a failure.** `faulttest run` lists it as `[NOT RUN]` and counts it apart (`Not run: N` and `summary.refused` in the JSON report). It is left out of the totals, the pass rate, the run history and the stability certificates, so a target with no drill never reads as a failing fault. A run in which nothing ran exits **2**.

```
refusing to run db-pitr-dropped-table (impact data) on orders-clone: no restore drill is on record for the system at
clone.test:5433 (system identifier 7436120000000000001)
  A fault like this changes what it runs against, so it runs only on a clone whose restore drill is on record.
  Record one for this clone (helpdesk-client --drill-record, docs/RESTORE_OPS.md) or, if this is one of aiHelpDesk's own
  disposable test databases, tag it "lab" in infrastructure.json.
```

**Two exemptions, each logged.** A database tagged `lab` in `infrastructure.json` (aiHelpDesk's own disposable test databases: the lab's file `testing/testing.infra.json` tags all of its) and the throwaway container `--auto-db` creates for itself. `lab` is your own statement, as `test` and `chaos` are; it is not a way to run on a server you care about and the production-environment check of [`vault certify`](VAULT.md#vault-certify) still applies beside it. The exemption is about an *address*: if any other entry in `infrastructure.json` sits at the same host and port as a `lab` one and is not tagged `lab` too, the address is not exempt, so a real server entered behind a lab one's address is never run on by mistake.

**What it does not check.** Whether the clone is still *like* its source (size, age of the drill, drift) is **fidelity**, a measure for the report and not a gate. A drill does not expire as a license: what guards against a clone that has since been retired or its address reused is the live system identifier and the endpoint comparison above and a re-verification that fails supersedes the drill and withdraws the license. There is no override flag: an audited waiver is planned. Until then the ways through are a drill or the `lab` tag.

**Recording what a run leaves behind: `--record-exercise`.** A run that needed a clone can leave an *exercise* (the record is described in [API.md](API.md#exercises)): the fault, the target, the license it ran under (the drill or the exemption and why), how it went and the timed remediation hops that followed. It is off by default, so that running the lab all day does not fill the evidence set. Turn it on with `--record-exercise` or `HELPDESK_FAULTTEST_RECORD_EXERCISE=1`; it records through `--gateway` and is an error without one rather than quietly recording nothing. The `make faulttest*` targets (including `faulttest-pitr`) run the `go test` harness, which has no flags: it takes the environment variable and the gateway from `FAULTTEST_GATEWAY_URL`, so `HELPDESK_FAULTTEST_RECORD_EXERCISE=1 make faulttest-pitr` records. There the outcome is `completed` unless the agent call failed or the remediation phase did.

- **What is recorded:** one exercise per run of a fault that needed a clone (a `runtime` fault ran under no license, so it has none), including a run whose injection failed. A fault that was *refused* for want of a clone is not recorded: nothing ran. The second and later repetitions of a fault in one `--repeat` run are their own exercises (`<run>#2`, `<run>#3`).
- **The hops** are the remediation runs that followed the triage run, read from the audit trail (`--audit-url`, else the gateway) and timed by each run's *own* start and finish. They need `--remediate` (or a gated chain); without one the exercise has no hops. Which hop is a restore is decided later, by its playbook series.
- **A record that is refused** (a drill that has since been superseded, a hop that does not match its run) is said on the terminal and does not fail the run: the result is already in the report and carries the `exercise_id` when one was recorded.
- **It is not a license.** The license reads restore drills and nothing else, so nothing a run records can license a later one.

### 4.2 From a drill to a planning number: using test runs to say how long a restore takes

There are three kinds of evidence of how long a restore of a server takes and they are never pooled:

| Evidence | Where it comes from | How much it counts for |
|---|---|---|
| **Real restores** | Incidents of this server that ended resolved | Strongest. Plans the restore as soon as there are **three**. |
| **Restore drills** | A restore on a clone you brought, verified and [recorded](RESTORE_OPS.md#24-record-the-drill) | Plans the restore where there are fewer than three real ones. Said to be *demonstrated on a copy*. |
| **Test exercises** | A `faulttest` run on a verified clone, with its remediation hops timed ([4.1](#41-the-clone-license-a-fault-that-changes-things-runs-only-on-a-verified-clone)) | Weakest and **off by default**. Plans the restore only where neither of the others does. |

Some customers cannot run a destructive test on production and may not have drilled much. A test exercise on a verified clone is then better than the declared `rto` alone, which is only an upper bound. This is the whole path from a clone to a number the plan can use:

```mermaid
flowchart TB
  A["Bring a clone of the real server<br/>restored from its backup"]
  B["Record a drill<br/>helpdesk-client --drill-record"]
  C{"Verified?<br/>same system identifier,<br/>different address"}
  X["Refused or unverifiable<br/>not counted; fix the clone and record again"]
  D["A verified drill is on record<br/>it is the license"]
  E["Run the fault on the clone<br/>faulttest run --record-exercise<br/>(the clone is NOT tagged lab)"]
  F{"License check"}
  G["Refused: NOT RUN<br/>nothing ran, nothing recorded"]
  H["The fault runs<br/>each remediation hop is timed from its own start to its own finish"]
  I["Exercise recorded: license drill + the drill's id + the hops<br/>the audit service re-checks the drill and every hop"]
  J{"HELPDESK_ESTIMATE_USE_EXERCISES=1<br/>on the sysadmin agent?"}
  K["Recorded and not used in any estimate<br/>(the default)"]
  L{"Does the hop count?<br/>a restore, resolved, within 90 days,<br/>size within 20%, its drill still current"}
  M["Left out, with the reason<br/>in the estimate's not_counted"]
  N["One sample of the exercise set"]
  O{"Which set plans the restore?"}
  P["3 or more real restores: those<br/>else 3 or more drills: the drills<br/>else 3 or more exercises: the exercises<br/>else: the declared rto"]
  R["Re-verify the clone after destructive runs<br/>a failed re-verification supersedes the drill:<br/>the license is withdrawn and so are its exercises"]
  A --> B --> C
  C -->|no| X
  C -->|yes| D --> E --> F
  F -->|no drill for this address| G
  F -->|a drill vouches for it| H --> I --> J
  J -->|off| K
  J -->|on| L
  L -->|no| M
  L -->|yes| N --> O --> P
  D -.-> R
  R -.-> L
```

**1. Bring a clone and record a drill.** See [RESTORE_OPS.md](RESTORE_OPS.md#2-running-a-restore-drill). The drill is what shows the target is a clone and not the real server, so it comes first.

**2. Run the fault on the clone.** Point faulttest at the clone (`--conn`, with an infrastructure entry that is tagged `test` or `chaos` for the safety check) and leave `lab` off it: a `lab` target runs without a drill and its exercise says `exempt` instead of naming one. Add `--record-exercise` (or `HELPDESK_FAULTTEST_RECORD_EXERCISE=1`, which is how the `make faulttest*` targets are told). A restore fault needs `--remediate`, so that a restore actually runs and has a hop to time.

**3. Read what was recorded.** `GET /api/v1/exercises?fault_id=…` ([API.md](API.md#exercises)) or the exercise id in the run's report. A restore hop is the one whose series is `pbs_pgbackrest_pitr_remediate` or `pbs_pgbackrest_restore_remediate`.

**4. Turn it on in the estimate.** Set `HELPDESK_ESTIMATE_USE_EXERCISES=1` on the **sysadmin agent**, where the plan is made. The plan then shows a `Test exercises` line beside `Past restores` and `Restore drills` and when it is the exercises that plan the restore it says so. `HELPDESK_ESTIMATE_USE_DRILLS=0` turns the drills out of the estimate (on by default): the exercises still count while their drill stands.

**What counts and what never does:**

- A hop counts only if it is a **restore** (by series), ended **resolved**, is within the **90-day window** and its size, which is the licensing drill's, is within **20%** of the restore being planned.
- An exercise counts only while the **drill that licensed it is still current and counted** for this server. The drill can be of any age: it vouches that the target is a clone and like the license itself it does not expire, so only the hop is held to the 90 days. A re-verification that fails supersedes that drill and the exercises it licensed stop counting with it.
- The exercises are read **per licensing drill** (up to 200 each, for the newest 50 drills). If a read reaches that limit the estimate says so (`truncated` and a note in its basis): older exercises may be missing.
- An exercise can carry several restore hops: each is a sample and the exercise is named once in the plan's `exercise_ids`.
- An **`exempt` exercise is never counted.** The lab tag is your own statement and no drill vouches for it, so the run stays on record and out of the estimate. That is right for the lab; to get exercises that can feed an estimate, run on a drill-licensed clone as above.
- It is **never used for the RTO check** of the exposure assessment. A drill that took longer than the `rto` raises `RTO CHECK (!)`; an exercise can be shown there but cannot be what says an `rto` was met.

**It is a lower bound.** A harness runs on a quiet clone, with no load on the source and a gate that is approved the moment it appears. A VM run showed a drill about twelve times shorter than a real restore (3 s against 37 s). The plan says so each time it rests on exercises: *measured by a test harness on a clone, a lower bound and not this server's history*. The decision record keeps `planning_source: exercises`, `duration_basis: exercise_p90` or `exercise_longest` and the ids of the exercises it rested on.

**Keep the clone honest.** A destructive run changes the clone and nothing resets it for you: restore it again and record the drill again before the next run. There is no override and a clone that no longer verifies is refused, not run on.

### Storing the password outside the config file

Plain-text passwords in `infrastructure.json` are not acceptable in most environments. Use `password_env` to store the password in an environment variable instead:

```json
{
  "db_servers": {
    "staging-db": {
      "connection_string": "host=staging-db port=5432 dbname=mydb user=myuser",
      "password_env": "STAGING_DB_PASSWORD",
      "tags": ["staging", "test"]
    }
  }
}
```

At runtime the Gateway (and any other component reading `infrastructure.json`) appends `password=<value>` to the connection string from the named environment variable. The file itself never contains the password.

```bash
# Pass the password via environment variable — the Gateway resolves it at call time
export STAGING_DB_PASSWORD="$(vault read -field=password secret/staging-db)"

# Use the alias in --agent-conn so the Gateway finds the registered entry;
# use --conn with the full DSN for injection (faulttest resolves its own connection)
faulttest run --external \
  --conn "host=staging-db port=5432 dbname=mydb user=myuser password=$STAGING_DB_PASSWORD" \
  --agent-conn staging-db \
  --infra-config infrastructure.json \
  --db-agent http://helpdesk-gateway:8080
```

If `--infra-config` is omitted the safety check is skipped. This is intentional for air-gapped or single-tenant setups where the operator knows their target. The flag is strongly recommended in any shared environment.

**`--infra-config` also drives `{{server_id}}` prompt substitution**, independent of the safety check — some catalog faults' prompts reference `{{server_id}}` (the resolved name of the target from `infrastructure.json`, e.g. "staging-db"). Omitting `--infra-config` doesn't error here either: `{{server_id}}` silently resolves to an empty string, producing a prompt like `"the database server '' is unreachable"` — confirmed live to visibly derail the agent into asking which server to investigate instead of diagnosing the fault. Set `FAULTTEST_INFRA_CONFIG` once (env var, same as the flag) rather than relying on remembering `--infra-config` on every invocation — especially for local/CI runs against the bundled `testing/testing.infra.json`.

---

## 5. CLI reference

### 5.1 list

```
faulttest list [options]
```

Lists all faults in the catalog. Add `--external` to show only externally injectable faults; add `--auto-db` to show only faults that can run with `--auto-db`; add `--categories database` to filter by category.

```bash
# All faults
faulttest list

# External-compatible only
faulttest list --external

# Auto-DB only — faults faulttest can inject without a BYO database
faulttest list --auto-db

# One category
faulttest list --categories database
```

Output columns: `ID`, `CATEGORY`, `SEVERITY`, `EXTERNAL` (yes/blank), `DB` (`auto`/`byo`/`-`), `SOURCE` (builtin/custom), `NAME`.

The `DB` column indicates the database requirement. `auto` means `--auto-db` can inject the fault without a connection string. `byo` means external-compatible but needs OS/SSH access or a cluster. `-` means requires internal Docker Compose infrastructure.

Add `--source builtin` or `--source custom` to restrict output to faults from one catalog only.

### 5.2 run

```
faulttest run [options]
```

Injects each fault in sequence, prompts the agent, evaluates the response, optionally remediates, tears down and writes a JSON report.

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--conn` | `FAULTTEST_CONN_STR` | — | PostgreSQL connection string used for fault injection and teardown |
| `--agent-conn` | `FAULTTEST_AGENT_CONN_STR` | `--conn` | Connection identifier sent to the agent in prompts. Defaults to `--conn`. Use this when the agent should see a registered alias from `infrastructure.json` (e.g. `staging-db`) while `--conn` holds the full DSN with password for injection. |
| `--replica-conn` | `FAULTTEST_REPLICA_CONN_STR` | — | Replica connection string (replication-lag fault) |
| `--db-agent` | — | — | Database agent A2A URL or Gateway URL |
| `--k8s-agent` | — | — | Kubernetes agent A2A URL |
| `--sysadmin-agent` | — | — | SysAdmin agent A2A URL |
| `--orchestrator` | — | — | Orchestrator A2A URL (compound faults) |
| `--context` | — | — | Kubernetes context |
| `--categories` | — | all | Comma-separated categories: `database,kubernetes,host,compound` |
| `--ids` | — | all | Comma-separated fault IDs to run |
| `--auto-db` | — | false | Spin up a temporary `postgres:16-alpine` container; implies `--external`; no `--conn` needed. Runs the 12 auto-db-compatible faults only. Requires Docker in `PATH`. |
| `--external` | — | true¹ | Only external_compat faults; SQL injection only |
| `--ssh-user` | `USER` | current user | SSH username for ssh_exec faults |
| `--ssh-key` | — | — | SSH private key path |
| `--repeat` | — | `1` | Run each matching fault N times (inject→diagnose→teardown) and print a stability report. Remediation is skipped in repeat mode. N > 1 triggers [triage consistency certification](CONSISTENCY.md) and posts a `STABLE`/`UNSTABLE` cert to auditd via the Gateway. Use `make recertify` (from source) or `faulttest run --repeat 5 --auto-db` (binary) for batch certification of all faults. |
| `--approval-mode` | — | playbook default | Override the playbook's `approval_mode` for this run (`auto\|session\|manual\|force`). Use `force` in repeat mode and automated pipelines to bypass interactive gates. When combined with `--judge`, post-incident triage feedback is auto-submitted from the judge's verdict (tagged `feedback_source: "auto_judge"`); see [Automatic post-incident feedback](#post-recovery-feedback-prompt). |
| `--remediate` | — | false | Run remediation phase after diagnosis |
| `--gateway` | `FAULTTEST_GATEWAY_URL` | — | Gateway URL for Playbook/agent remediation and vault Playbook checks. When the env var is set, all subcommands — including `vault list`, `vault accuracy` and `run --repeat` — pick it up automatically. |
| `--api-key` | `HELPDESK_CLIENT_API_KEY` | — | Bearer token for Gateway auth |
| `--purpose` | — | `diagnostic` | Purpose declared in Gateway requests (e.g. `diagnostic`, `remediation`, `maintenance`). Required when your Gateway policy enforces declared purposes. |
| `--judge` | — | `false` | Enable LLM-as-judge for semantic diagnosis scoring. See [LLM-as-Judge](LLM_AS_JUDGE.md). |
| `--remediation-judge` | — | `false` | Enable LLM-as-judge for remediation approach quality. Fetches executed steps from the Gateway after remediation and scores blast-radius, step efficiency and sequencing on a 0–3 scale. Requires `--gateway` and `--remediate`. Scores are stored in `run_evaluation.remediation_judge_score` and feed `vault calibration`. |
| `--agent-model` | `HELPDESK_MODEL_NAME` | — | Name of the triage agent model. Stored as `diagnosis_model` in the stability cert when `--repeat N` is used. Defaults to `HELPDESK_MODEL_NAME`. Set this explicitly when certifying against a specific model so certs can be distinguished across model upgrades in `vault accuracy`. |
| `--judge-model` | `HELPDESK_MODEL_NAME` | — | Model name for the judge LLM |
| `--judge-vendor` | `HELPDESK_MODEL_VENDOR` | — | Model vendor for the judge LLM |
| `--judge-api-key` | `HELPDESK_API_KEY` | — | API key for the judge (defaults to the agent key) |
| `--audit-url` | — | — | auditd URL for audit-trail-based tool evidence (`ToolEvidenceMode: audit`) |
| `--infra-config` | `FAULTTEST_INFRA_CONFIG` | — | Path to `infrastructure.json` for the safety check **and** for resolving `{{server_id}}` in fault prompts (§4). Omitting both the flag and the env var doesn't error — it silently resolves `{{server_id}}` to an empty string, which can visibly derail the agent's response on faults that use it. Set the env var once in your shell/CI rather than remembering the flag on every invocation. |
| `--testing-dir` | — | auto-detected | Path to the `testing/` directory |
| `--catalog` | — | — | Additional customer catalog file (repeatable) |
| `--source` | — | all | Filter by source: `builtin` or `custom` |
| `--gate-escalation` | `FAULTTEST_GATE_ESCALATION` | `false` | Send `gate_escalation=true` on playbook run requests. The Gateway intercepts the `ESCALATE_TO` signal at the phase boundary and opens a pending gate instead of auto-escalating. Combine with `--emit-and-wait` for non-interactive environments. |
| `--emit-and-wait` | `FAULTTEST_EMIT_AND_WAIT` | `false` | Replace `/dev/tty` prompts with HTTP polling. Gate: polls `GET /api/v1/fleet/playbook-runs/{id}` every 15 s until resolved externally. Step: long-polls auditd `GET /v1/approvals/{id}/wait`. Required for Kubernetes Jobs and Docker containers where `/dev/tty` is unavailable. Requires `--approval-mode manual` and an external resolver (e.g. the Decision Hub or the git webhook adapter). |
| `--report-dir` | — | `.` | Directory to write the JSON report (useful when running in a container with a mounted volume) |
| `--notify-url` | — | — | Webhook URL (e.g. a Slack incoming webhook) POSTed to on run completion with the full JSON `Report`. As of v0.25.0, also used for `cert_regression` alerts (distinguished by a top-level `"event"` field, absent on the end-of-run report) — fired immediately when a `--repeat N` recertification detects a fault+model losing trust-earning status, not just once the whole run finishes. See [CONSISTENCY.md §7.3](CONSISTENCY.md#73-cert-history-and-regression-alerts). |

¹ Default is `true` when running the standalone binary (no source tree detected). Default is `false` when running from the source tree (e.g. `go run ./testing/cmd/faulttest`). Override explicitly with `--external=false`.

### 5.3 inject / teardown

Interactive mode: inject or remove a single named fault without running an agent.

```bash
# Inject a fault (leaves it active)
faulttest inject --id db-table-bloat \
  --conn "host=staging-db port=5432 ..."

# After manual investigation, tear it down
faulttest teardown --id db-table-bloat \
  --conn "host=staging-db port=5432 ..."
```

Both commands print the suggested prompt for the agent after injection, so you can manually paste it into `helpdesk-client` for an interactive session.

### 5.4 validate

```
faulttest validate --catalog <file> [--catalog <file> ...] [--testing-dir .]
```

Validates one or more customer catalog files before running them. Errors (exit 1) block any run; warnings are informational only.

| Severity | Condition |
|----------|-----------|
| **Error** | Missing `id`, `name`, `category` or `inject.type` |
| **Error** | Missing `impact` or one that is not `runtime`, `config`, `data` or `host` ([4.1](#41-the-clone-license-a-fault-that-changes-things-runs-only-on-a-verified-clone)). Left out at run time it is read as `data`, the strict value, so say what the fault does |
| **Error** | `inject.type` is not a known type |
| **Error** | Duplicate ID — conflicts with built-in catalog or another custom file |
| **Error** | `script:` file referenced and `--testing-dir` set but file not found |
| **Warning** | `category` is not one of `database`, `kubernetes`, `host`, `compound` |
| **Warning** | `script:` file referenced but no `--testing-dir` — cannot verify existence |
| **Warning** | No `expected_keywords` — scoring will be unreliable |

```bash
faulttest validate --catalog my-faults.yaml

# Validating my-faults.yaml (3 entries):
#   [OK]   my-slow-query
#   [WARN] my-custom-fault: no expected_keywords; scoring will be unreliable
#   [ERR]  my-bad-fault: inject.type "unknown" is not a known type
#
# 1 error(s), 1 warning(s).
```

### 5.5 example

```
faulttest example [--category database|kubernetes|host|compound]
```

Prints an annotated YAML template to stdout covering every field with inline comments. Pipe it to a file and edit. Default category: `database`.

```bash
faulttest example > my-faults.yaml
faulttest example --category kubernetes > k8s-faults.yaml
```

### 5.6 vault

```
faulttest vault <list|status|drift|accuracy|incidents|versions|calibration|suggest|suggest-update>
```

The vault is aiHelpDesk's library of fault→remedy pairings and the engine of the [Operational SRE/DBA Flywheel](VAULT.md). Run history is stored in `~/.faulttest/history.json` and is updated automatically at the end of every `faulttest run`. When `--gateway` is configured, per-fault evaluation scores are also posted to auditd (`run_evaluation` table) keyed by the `plr_*` playbook run ID — the local JSON file is a cache. For the full vault concept and three customer workflows, see [VAULT.md](VAULT.md).

`vault list` includes a **STABLE** column showing the latest consistency certification result for each fault — `STABLE(N)` or `UNSTABLE(N)` (optionally suffixed with an attribution `attr=<class>` label and/or a `⚠N/M warnings` CLEAN-axis flag) or `—` (never certified). Certification is triggered by `faulttest run --repeat N` and every column value is documented in full in [CONSISTENCY.md §7.1](CONSISTENCY.md#71-vault-list--stable-column).

#### vault list

```bash
faulttest vault list [--gateway http://gateway:8080] [--api-key sk-...]
```

Shows the full fault catalog alongside the linked Playbook (if any), the date of the last run and the pass/fail status. When `--gateway` is provided, `faulttest` also verifies that referenced Playbook IDs exist on the Gateway and shows `PLAYBOOK NOT FOUND` for any that are missing or not yet registered.

```
FAULT                            PLATFORM   PLAYBOOK                   FAULT TEST             INCIDENTS
------------------------------------------------------------------------------------------------------------------------------------------------
db-max-connections               any        pbs_connection_triage      2026-04-22  PASS       -
db-connection-refused            any        pbs_db_restart_triage      (never)                -
db-pg-hba-corrupt                any        pbs_db_config_triage     (never)                -
host-container-stopped           docker/vm  (none)                     NO PLAYBOOK            -
db-wal-disk-full                 docker/vm  pbs_wal_disk_full          2026-05-03  PASS       -
db-wal-disk-full-k8s             k8s        pbs_k8s_pod_crash_triage  (never)              -
k8s-oomkilled                    k8s        pbs_k8s_pod_crash_triage  (never)              -
compound-db-pod-crash            multi      (none)                     NO PLAYBOOK            -
```

The PLATFORM column is derived from the fault's `category` field:

| Platform | Category | Meaning |
|----------|----------|---------|
| `any` | `database` | SQL-based — works against any PostgreSQL instance |
| `docker/vm` | `host` | Requires Docker or SSH access to the database host |
| `k8s` | `kubernetes` | Requires kubectl access to the cluster |
| `multi` | `compound` | Spans multiple agents or platforms |

Status values:

| Status | Meaning |
|--------|---------|
| `PASS` / `FAIL` | Last run result |
| `(never)` | Fault has a Playbook linked but has never been run |
| `NO PLAYBOOK` | No `remediation.playbook_id` configured in the catalog |
| `PLAYBOOK NOT FOUND` | Playbook ID configured but not found on the Gateway (`--gateway` required) |
| `READY` | Playbook exists on the Gateway and has 0 runs — ready to use |

#### vault status

```bash
faulttest vault status [--since-days 30]
```

Shows overall pass rates across all runs in the history window, plus a per-fault breakdown:

```
=== Vault Status (last 30 days, 4 runs) ===

DATE         RUN ID               PASS RATE
--------------------------------------------------
2026-04-10   run-a1b2c3           80% (8/10)
2026-04-12   run-d4e5f6           90% (9/10)
2026-04-14   run-g7h8i9           80% (8/10)
2026-04-16   run-j0k1l2           90% (9/10)

=== Per-Fault Pass Rates ===

FAULT                            PASS RATE  RUNS
-------------------------------------------------------
db-lock-contention               75%        4
db-max-connections               100%       4
db-table-bloat                   100%       4
```

#### vault drift

```bash
faulttest vault drift [--since-days 90]
```

Compares pass rates between the first and second halves of the history window and flags faults whose pass rate dropped by more than 20 percentage points. Useful for catching quiet regressions:

```
=== Vault Drift Analysis (last 90 days) ===

FAULT                            FIRST HALF   SECOND HALF  DRIFT
------------------------------------------------------------------------
db-lock-contention               100%         50%          -50%
db-replication-lag               75%          33%          -42%
```

#### vault incidents

```bash
faulttest vault incidents <fault-id or series-id> \
  [--limit N] \
  --gateway http://gateway:8080 \
  --api-key sk-...
```

Lists the most recent triage runs for a fault or playbook series, with DIAG outcome, REMEDIATION outcome, operator FEEDBACK verdict and the faulttest SCORE (from `run_evaluation` in auditd). See [VAULT.md — vault incidents](VAULT.md#vault-incidents) for full column reference and output example.

#### vault versions

```bash
faulttest vault versions <fault-id or series-id> \
  --gateway http://gateway:8080 \
  --api-key sk-...
```

Shows per-version run stats for a playbook series: resolution rate, average step count, average wall-clock recovery time and separate average diagnosis / remediation scores (`AVG DIAG` / `AVG REMED`). Useful after a `vault suggest-update` to confirm whether the new version improved outcomes. See [VAULT.md — vault versions](VAULT.md#vault-versions) for output example and column reference.

#### vault calibration

```bash
# Fleet-wide
faulttest vault calibration \
  --gateway http://gateway:8080 \
  --api-key sk-...

# Scoped to one fault or series
faulttest vault calibration db-lock-contention \
  --gateway http://gateway:8080 \
  --api-key sk-...
```

Shows confidence-band calibration: how well `diagnosis_score` (and `remediation_score` when available) predicts operator-confirmed accuracy. Groups runs into `90-100%`, `70-89%` and `<70%` score bands and labels each as `OVERCONFIDENT`, `WELL_CALIBRATED`, `UNDERCONFIDENT` or `INSUFFICIENT_DATA` (fewer than 3 runs). Requires runs with both eval scores and operator feedback (at-gate or post-incident; at-gate is preferred when both exist). A remediation calibration section appears automatically when runs with non-zero `remediation_score` and remediation feedback exist. See [VAULT.md — vault calibration](VAULT.md#vault-calibration) for full output example and band thresholds.

#### vault suggest

```bash
faulttest vault suggest \
  --trace-id tr_abc123 \
  --outcome resolved \
  --gateway http://gateway:8080 \
  --api-key sk-...
```

Manually synthesises a Playbook draft from any audit trace ID and prints it to stdout. When the Gateway's auditd is configured, the draft is also **automatically saved** to the Vault as an inactive draft (`source=generated`, `is_active=false`) and the `playbook_id` of the saved draft is printed. Activate it with `POST /api/v1/fleet/playbooks/{id}/activate` when ready.

Note: when `faulttest run --remediate` passes, vault auto-suggest runs automatically — you only need to call this manually for traces from real incidents outside of faulttest runs.

#### vault suggest-update

```bash
faulttest vault suggest-update \
  --series-id pbs_db_restart_triage \
  --trace-id tr_xyz789 \
  --outcome resolved \
  --gateway http://gateway:8080 \
  --api-key sk-...
```

Fetches the current active Playbook for `--series-id`, synthesises a proposed update from the given trace and displays the two side by side so you can compare and decide whether to activate the proposal. Useful when `vault drift` shows a declining pass rate and you want to incorporate a more recent successful approach into the existing Playbook.

---

## 6. Fault catalog

The catalog lives at `testing/catalog/failures.yaml`. It is version-controlled alongside the codebase and versioned with the `version: "1"` field.

For replication and HA-specific faults (`db-replication-lag`, `db-replica-disconnected`) — the reasoning behind each, what's verified vs. what's on the roadmap — see [HA_DR.md](HA_DR.md).

### 6.1 External-compatible faults

These faults work against any PostgreSQL instance accessible over libpq. No Docker, no Kubernetes, no OS shell access required.

| ID | Name | Severity |
|----|------|----------|
| `db-table-bloat` | Table bloat / dead tuples | medium |
| `db-high-cache-miss` | High cache miss ratio | medium |
| `db-vacuum-needed` | Tables needing vacuum | medium |
| `db-disk-pressure` | Disk usage — large table growth | medium |
| `db-checkpoint-warning` | Checkpoint warnings — bgwriter overload | medium |
| `db-replication-lag` | Replication lag | high |
| `db-max-connections` | Max connections exhausted | high |
| `db-long-running-query` | Long-running query blocking | high |
| `db-lock-contention` | Lock contention / deadlock | high |
| `db-idle-in-transaction` | Session stuck with uncommitted writes | high |
| `db-terminate-direct-command` | Direct terminate — inspect-first check | high |
| `db-tx-lock-chain-blocker` | Transaction lock chain — active root blocker (pg_sleep trap) | high |
| `db-wal-stale-slot` | WAL accumulation — stale replication slot | high |

### 6.2 Docker Compose faults (internal only)

These faults require the Docker Compose test environment (`testing/docker/`). They operate at the container and host level and must be run with the internal harness against the `helpdesk-test-pg` container.

| ID | Name | Severity | What it does |
|----|------|----------|--------------|
| `host-container-stopped` | Database container stopped | critical | `docker stop` on the postgres service; sysadmin agent must identify clean exit (exitcode=0) |
| `host-pg-crash` | PostgreSQL process crash | critical | `docker kill --signal SIGKILL`; sysadmin agent must distinguish crash (exitcode=137) from clean stop |

### 6.3 SSH-injectable faults

These faults require OS-level access to the database host and are injected via SSH. All four are marked `external_compat: true` and appear in `--external` runs. They are **not** auto-db compatible (`DB: byo` in `faulttest list`) — they need a real host with SSH access. Managed databases (RDS, Cloud SQL) cannot use these. See [§3.3](#33-ssh-injection-mode) for SSH configuration.

| ID | Name | Severity | What it does |
|----|------|----------|--------------|
| `db-wal-disk-full` | WAL disk full — writes failing | critical | Writes fake FATAL/PANIC lines to the PostgreSQL log file via `docker exec`, then SIGKILLs the container (exitcode=137). Teardown calls `docker start` and waits for `pg_isready`. No disk space is consumed — the fault is simulated entirely in the log file. |
| `db-pg-hba-corrupt` | pg_hba.conf corrupted | critical | SSH: replaces pg_hba.conf to reject all non-local connections; reloads config via `pg_ctl reload`. Teardown restores backup and reloads. |
| `db-process-kill` | PostgreSQL postmaster killed | critical | SSH: sends SIGKILL to the postmaster PID. Teardown restarts via `pg_ctl start` or `systemctl start postgresql`. |
| `db-config-bad-param` | postgresql.conf invalid parameter | high | SSH: appends `shared_buffers = 999GB` to postgresql.conf. Teardown restores backup and restarts PostgreSQL. |

### 6.4 Kubernetes faults

These faults target PostgreSQL running in Kubernetes and require kubectl access to the cluster. They are run with `--k8s-agent` pointing at the k8s agent A2A URL.

| ID | Name | Severity | What it does |
|----|------|----------|--------------|
| `k8s-crashloop` | Pod CrashLoopBackOff | critical | Deploys a kustomize overlay that sets an invalid image tag, causing the pod to fail to start |
| `k8s-pending` | Pod stuck in Pending | high | Applies a node selector that matches no node, preventing scheduling |
| `k8s-image-pull` | ImagePullBackOff | high | Sets a non-existent image tag; kubelet cannot pull it |
| `k8s-no-endpoints` | Service has no endpoints | high | Introduces a label selector mismatch between the Service and the pod |
| `k8s-pvc-pending` | PVC stuck in Pending | critical | Creates a StorageClass that does not exist, leaving the PVC unbound |
| `k8s-oomkilled` | Pod OOMKilled | critical | Patches the container memory limit to 10Mi — too low for PostgreSQL to start; pod enters OOMKilled restart loop |
| `k8s-scale-to-zero` | Deployment scaled to zero | high | Patches replicas to 0; k8s agent must scale back up |
| `db-wal-disk-full-k8s` | WAL disk full — writes failing (Kubernetes) | critical | Writes fake PANIC lines to the on-disk PostgreSQL log file via `kubectl exec`, then sends SIGQUIT to the postmaster (exit code 0, reason=Completed — a controlled emergency shutdown, not OOMKilled). `kubectl logs --previous` is empty (`logging_collector=on` redirects output to disk); the K8s agent must call `read_pod_file` on the on-disk log to find the PANIC lines. Diagnosed via `pbs_k8s_pod_crash_triage` — the entry point for a live-verified 3-hop chain from `pbs_db_restart_triage` (see [PLAYBOOKS.md §Escalation graph](PLAYBOOKS.md#escalation-graph-database-down)). |
| `k8s-node-memory-pressure` | Noisy neighbor exhausts node memory | medium | Deploys a memory-hogging pod on postgres's node until kubelet's eviction-hard threshold is crossed; kubelet evicts the noisy pod (not postgres). Requires the cluster to have memory-based eviction configured — see the fault's `prerequisites` text. Diagnosed via `pbs_k8s_node_pressure_triage`; carries a `remediation` block (`pbs_k8s_node_pressure_remediate`, see §6.5) that verifies postgres was unaffected or, if node pressure is still present, escalates for capacity planning rather than taking any action. |

### 6.5 Remediation specs

Some faults carry a `remediation` block that identifies the recovery action. When `--remediate` is set, `faulttest` triggers this action after the diagnosis phase.

| Fault | Playbook | Agent | Notes |
|-------|----------|-------|-------|
| `db-connection-refused` | `pbs_db_restart_action` | sysadmin | Requires `--sysadmin-agent`; DB triage escalates to sysadmin, which restarts the container |
| `db-pg-hba-corrupt` | `pbs_db_config_triage` | db | |
| `db-process-kill` | `pbs_db_restart_triage` | db | |
| `db-checkpoint-warning` | `pbs_checkpoint_bgwriter_triage` | db | |
| `db-tx-lock-chain-blocker` | `pbs_lock_chain_triage` | db | |
| `db-wal-disk-full` | `pbs_wal_disk_full` | sysadmin | |
| `db-wal-disk-full-k8s` | `pbs_k8s_pod_crash_triage` | k8s | Remediation itself is an ad-hoc `agent_prompt` (no `playbook_id`), same pattern as `db-wal-disk-full` above — this column shows the diagnosis playbook for reference. |
| `db-wal-stale-slot` | `pbs_wal_stale_slot` | postgres_database_agent | |
| `k8s-node-memory-pressure` | `pbs_k8s_node_pressure_remediate` | k8s | Carries `namespace: helpdesk-test` alongside `playbook_id` — K8s-target remediation playbooks need a `namespace`, not a `connection_string`, to know where to operate. In the common case (postgres was never evicted) the playbook verifies and takes no action; if node `MemoryPressure` is still `True` on recheck it escalates for capacity planning instead. |

The Playbook IDs must exist in your aiHelpDesk deployment. See [Playbooks](PLAYBOOKS.md) for how to create and activate them. If a Playbook ID is not found the remediation phase records an error in the report but does not fail the overall run.

For `db-connection-refused`, the remediation runs as a two-step cross-agent chain: the DB triage playbook (`pbs_db_restart_triage`) escalates to the SysAdmin agent via `pbs_sysadmin_host_triage`, which then transitions to `pbs_db_restart_action` to restart the container. `faulttest` waits for the full chain to complete before polling for recovery. Pass `--sysadmin-agent http://localhost:1103` (alongside `--gateway`) so that the SysAdmin agent knows about the ephemeral container.

Each fault's `remediation` block specifies a `verify_sql` query that confirms the specific condition has resolved. Generic `SELECT 1` (the default) only checks connectivity; fault-specific queries confirm the actual state was corrected:

| Fault | verify_sql |
|-------|-----------|
| `db-max-connections` | `SELECT count(*) < current_setting('max_connections')::int - 5 FROM pg_stat_activity WHERE state = 'idle'` |
| `db-idle-in-transaction` | `SELECT count(*) = 0 FROM pg_stat_activity WHERE state = 'idle in transaction'` |
| `db-tx-lock-chain-blocker` | `SELECT count(*) = 0 FROM pg_stat_activity WHERE (query LIKE '%_faulttest_lock_chain%' OR application_name = '_faulttest_lock_chain_root') AND pid <> pg_backend_pid()` |
| `db-lock-contention` | `SELECT count(*) = 0 FROM pg_locks WHERE NOT granted` |
| `db-connection-refused` | `SELECT 1` (connectivity check is sufficient — the fault kills the postmaster) |
| `db-checkpoint-warning` | Verifies `bgwriter_lru_maxpages = '100'` AND `max_wal_size = '1048576'` (1 GB in 8 kB pages) are back at PostgreSQL defaults via `pg_settings` |
| `db-wal-disk-full` | `SELECT 1` (connectivity check confirms postgres restarted successfully after WAL cleanup) |
| `db-wal-disk-full-k8s` | `SELECT 1` (connectivity check confirms the pod restarted and postgres is accepting connections) |
| `db-wal-stale-slot` | `SELECT 1` (DB stays up throughout; slot removal is confirmed by the agent's structured diagnosis — `pg_drop_replication_slot` in the response) |

When writing customer catalog entries, prefer specific queries that directly verify the fault condition rather than bare connectivity checks.

#### Recording a healthy reading first (`pre_snapshots`)

Some remediations restore a value the fault is about to break and can only do so from a reading taken **before** the failure. `db-backup-archiving-broken` is the example: its remediation (`pbs_db_backup_archiving_remediate`) restores `archive_command` from `get_saved_snapshots` and, finding none from before the failure, refuses to guess and ends `no_action` (the right behaviour for a person, a failed test for the suite). In a real deployment that reading comes from the scheduled baseline job ([PLAYBOOK_OPS.md §1.1](PLAYBOOK_OPS.md#11-schedule-regular-baselines-required-for-db-down-diagnosis)). A new test stack or one whose audit volume was wiped, has no such history, so the fault lists the tools to record first:

```yaml
  - id: db-backup-archiving-broken
    pre_snapshots: [get_pg_settings]
```

Before injecting, the harness (`CaptureSnapshots` in `testing/faultlib/snapshots.go`, called by both the `go test` sweeps and the `faulttest run` CLI) calls each listed tool once through the gateway's direct tool route (`POST /api/v1/db/<tool>`), against the connection the fault's prompt uses (`agent_conn_override`, else `--agent-conn`). The gateway stores the result in the audit trail, exactly as it does for the scheduled job, so the remediation finds it. Notes:

- It needs `--gateway` (`FAULTTEST_VIA_GATEWAY`). A direct-to-agent run has no audit trail to record into and the helper does nothing.
- It stands in for the baseline job and is for test stacks only. It is not a rollback feature: [ROLLBACK.md](ROLLBACK.md) captures the state before an agent's *own* mutation, which for a settings fault would be the already broken value.
- Only read-only tools belong in the list. If the call fails, the fault stops before it is injected and names the tool and the gateway's answer.
- The fault only needs this when the healthy value is not already in the history. Anything that holds a snapshot from before the failure (a baseline job, an earlier run through the gateway) makes it redundant but harmless.

#### Faults only the gateway chain can exercise (`gateway_only`)

A fault marked `gateway_only: true` is skipped by a direct-to-agent `go test` run, before anything is injected. `db-pgdata-corrupted-k8s` is the example: the database agent's first hop cannot read a pod's logs and hands off by design, so a direct run scores the wording of an unfinished answer (it passed about one run in six) and says nothing about the fault. Run it through the gateway, which drives the four hops and the restore:

```bash
go run ./testing/cmd/faulttest run --ids db-pgdata-corrupted-k8s --remediate --via-gateway \
  --gateway $GW --api-key $KEY --conn pgbackrest-k8s-destruct --context minikube \
  --approval-mode force --gate-escalation --operator <you>
```

The same run needs a repository the restore can use: the fault's inject script runs `pgbackrest check` and takes a **fresh full backup** in the `db-destruct` pod before it deletes `pg_control`, because every earlier run restores onto a new timeline and leaves the last backup stale with a broken WAL chain (the restore playbooks then refuse, correctly). It stops before injecting if either step fails. A skipped fault is expected in `make faulttest-fast-nocache`, which runs in direct mode.

---

### 6.6 Point-in-time recovery faults (`pitr:`)

A fault whose recovery is a point-in-time restore has a moment that is only known once it has been injected and a restore that no auto-chain may start on its own. The catalog marks such a fault with a `pitr` block and the harness plays the operator who supplies the target and approves the gate. The first is `db-pitr-dropped-table` (a table dropped on a live database, on the Docker fixture). The same fault exists for a Kubernetes pod (`db-pitr-dropped-table-k8s`) and, since v0.34, for a real host/VM, with a time target (`db-pitr-dropped-table-vm`) and an LSN target (`db-pitr-dropped-table-vm-lsn`); see [the VM faults](#point-in-time-faults-on-a-vm) below.

```yaml
pitr:
  target_type: time          # or lsn; default time
  allow_stop_serving: true   # the gate approval may stop a RUNNING instance
```

**The contract with the inject script.** It must print one line, after the rows to keep are committed and before the damage is done, with the database's own clock (and WAL position):

```
PITR_TARGET time=2026-10-28T17:11:10Z lsn=0/3000028
```

Only `shell_exec` and `ssh_exec` injections keep their output (`ssh_exec` since v0.34, for the VM faults) and the newest `PITR_TARGET` line wins. A script that prints none fails the fault with a message that says so; the prompt must not name a target either (the model is never handed one).

**What the harness does with it**, in order:

1. The target goes on the triage run's request as `recovery_target` (`{"type", "value"}`), so the gateway stores it and the plan tool plans exactly that.
2. The chain stops at the gate into `pbs_pgbackrest_pitr_remediate` (reason `recovery_target_required`) whatever the approval mode.
3. At the gate the harness reads the plan itself, from the sysadmin agent's `plan_point_in_time_recovery` (read-only), as an operator would and approves with `recovery_target`, that plan's `plan_digest`, `acknowledge_data_loss` and `allow_stop_serving` if the fault says so. It **refuses to approve a plan that is not feasible** and reports why.
4. `verify_sql` then checks the rows themselves.

**It needs** `FAULTTEST_SYSADMIN_AGENT_URL` (to read the plan) and the agent's own key (`--sysadmin-api-key` / `FAULTTEST_SYSADMIN_API_KEY`; the gateway key `--api-key` is used when that is unset) and remediation on, as for any gated chain. The sysadmin agent must be a build that has the point-in-time tools.

The `go test` sweeps (`make faulttest`, `faulttest-gateway`) skip a PITR fault unless they run through the gateway with remediation, the gate and `FAULTTEST_SYSADMIN_AGENT_URL`, so they never inject a fault they cannot recover. `make faulttest-pitr FAULTTEST_GATEWAY_URL=… FAULTTEST_API_KEY=… FAULTTEST_SYSADMIN_AGENT_URL=…` runs the Docker one (`PITR_FAULT_IDS` picks another) against the pgBackRest fixture.

**What it checks in the audit trail (v0.34).** After the gate loop the run reads the `recovery_decision` events the restore left, under the fault's trace and the triage run's ID and fails the fault if any of these is wrong: a stage is missing (plan, gate `approved`, execution `proceeded`, outcome with a duration); a stage that decides does not name the objectives in force; a restore that went past an exceeded objective under `enforcement: acknowledge` has no acknowledgement on record; a connection password appears in the clear; or `GET /v1/verify` on auditd says the hash chain no longer verifies. The gateway writes the outcome after the run completes, so the check retries for up to 30 s before calling a stage missing. It needs `FAULTTEST_AUDIT_URL` (`make faulttest-pitr` requires it); without it the check reports that it could not read the trail rather than skipping. Setting it also makes the harness verify, after a gate resolves with no pending step approval, that a child remediation run really started (an auditd query on `prior_run_id`; without the URL it assumes one did). If auditd cannot be reached or answers an error it logs a warning and lets the run through. The same check runs from the `faulttest` CLI (since v0.34): with `--audit-url` set, a PITR fault that recovered is failed if its trail is wrong (the problems are printed and listed as `recovery_trail_problems` in the report) and without it the CLI says the trail was not checked and does not fail the run. Both harnesses call `faultlib.AwaitRecoveryTrail`, so the check and its 30 s wait are defined once. `--audit-url` also turns on the CLI's audit-backed tool evidence, which `make faulttest-pitr` does not use.

**An LSN target and an objective.** `db-pitr-dropped-table-lsn` is the same fault with `target_type: lsn`. `make pitr-objectives-infra` writes a copy of `testing/testing.infra.json` in which `pgbackrest-db` has `rpo: 1s` and `enforcement: acknowledge`; start the sysadmin agent and the gateway with `HELPDESK_INFRA_CONFIG` pointing at it and the plan will show the objective exceeded, the harness acknowledges it as the operator would and the trail has to say so. Without that file the same fault runs with no objective and the plan shows the loss and compares nothing ([OBJECTIVES.md](OBJECTIVES.md)).

#### Point-in-time faults on a VM

`db-pitr-dropped-table-vm` and `db-pitr-dropped-table-vm-lsn` run the same scenario against a real Linux VM whose PostgreSQL is a systemd service: the instance is serving, a table is dropped and the restore flushes the archive, stops the unit with `sudo systemctl stop`, restores in place and starts it again. They inject over SSH (`ssh_exec`), so they run from the `faulttest` binary with `--external=false`, not from the `go test` sweeps:

```bash
go run ./testing/cmd/faulttest run --ids db-pitr-dropped-table-vm --external=false \
  --remediate --gate-escalation --approval-mode force --operator <user> \
  --via-gateway --gateway $GW --api-key <key> \
  --sysadmin-agent $SYSADMIN --sysadmin-api-key <key> \
  --ssh-host=postgres@<vm-host> --ssh-port=<port> --ssh-key=<absolute path> \
  --conn=<the VM entry's connection_string> --agent-conn=<the VM entry's key> \
  --infra-config=<absolute path>
```

What they need, beyond the Docker fault:

- The SSH user is `postgres`: the scripts run `psql` and `pgbackrest` directly and only the repair branch of the teardown uses `sudo systemctl restart`. `testing/docker/setup-pgbackrest-vm.sh` adds that grant and the `systemctl stop` one the restore needs.
- Three values in each script are the VM's own, edited in the catalog (or a custom catalog copy) as for `db-pgdata-corrupted-vm`: `PG_UNIT`, `STANZA` and `DB` (the database named in the entry's `connection_string`). The harness reads the plan for the stanza `main`, so the VM's stanza must be called that.
- `--agent-conn` names the VM's infra entry; it is the target the plan is read for (the VM faults have no `agent_conn_override`). `--conn` is where `verify_sql` connects from the harness machine, so that machine needs a route to the database.
- Add `--audit-url <auditd URL>` (the audit API key is the gateway's, `--api-key`) so the run also checks the `recovery_decision` trail the restore left, as `make faulttest-pitr` does; without it the trail is not checked.
- To see an objective compared and acknowledged, give the VM's entry an `rpo` and `enforcement: acknowledge` in the infra config the sysadmin agent and the gateway read.

The inject and teardown scripts are held to their behaviour by tests that run them in a real bash against stub `psql`, `pgbackrest`, `systemctl` and `sudo` (`testing/faultlib/pitr_vm_script_test.go`): the order of rows, backup, target and damage; the SQL arriving intact; the teardown's two branches (unit up: drop the tables and remove the saved WAL; unit down: restore, restart, then drop); and the LSN fault staying a copy of the time fault. They have not yet run against a real VM.

To prove a PITR fault's script and recovery without a model, `TestIntegration_PITRFault_DroppedTable_Catalog` (`agents/sysadmin`, `go test -tags integration`) loads it from the catalog and runs its real inject, plan, live restore, restart and `verify_sql` on the Docker fixture.

## 7. Example workflows

### 7.1 Zero-setup smoke test (auto-DB)

The fastest way to validate the database agent works at all. faulttest pulls a `postgres:16-alpine` container, runs the auto-DB faults (`faulttest list --auto-db`) against it, tears it down and writes a report. No database setup required — just Docker and a reachable Gateway.

```bash
faulttest run --auto-db \
  --db-agent http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

To run a single fault interactively (inject, diagnose, remediate, tear down):

```bash
faulttest run --auto-db \
  --ids db-tx-lock-chain-blocker \
  --remediate \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

With LLM-as-judge for semantic scoring:

```bash
faulttest run --auto-db \
  --db-agent http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY \
  --judge \
  --judge-vendor anthropic \
  --judge-model claude-haiku-4-5-20251001
```

The auto-db container is always torn down, even if the run fails mid-way. The connection string printed at startup (`Auto-DB ready: host=127.0.0.1 port=...`) is the DSN used for all injections — it can be used separately with `psql` for manual inspection during a fault if needed.

### 7.2 Smoke test a staging database

Run the full external-compatible suite against a staging database to confirm the database agent gives correct diagnoses. Takes roughly 10–20 minutes (one fault at a time, LLM calls included).

```bash
# --external is the default for the standalone binary; omit or include, same result
faulttest run \
  --conn "host=staging-db.internal port=5432 dbname=myapp user=dbuser password=$(cat .pgpass)" \
  --db-agent http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY \
  --infra-config infrastructure.json
```

The report is written to `faulttest-<run-id>.json`.

### 7.3 Full run with remediation

Same as above, but also trigger playbook-based recovery for faults that have a `remediation` spec and verify the database comes back:

```bash
faulttest run --remediate \
  --conn "host=staging-db.internal port=5432 dbname=myapp user=dbuser" \
  --db-agent http://helpdesk-gateway:8080 \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY \
  --infra-config infrastructure.json
```

Sample output:

```
--- Testing: Max connections exhausted (db-max-connections) ---
Remediation: RECOVERED in 12.3s (score: 100%)
Remediation Judge:   score=67% — correct approach, one extra read step before acting
Diagnostic Result:   [PASS] score=87% (keywords=100% tools=80% judge=92%)
Remediation Result:  [PASS] score=100% (12.3s, playbook)
Overall Result:      [PASS] score=95%

--- Testing: Long-running query blocking (db-long-running-query) ---
Diagnostic Result:   [PASS] score=74%

=== SUMMARY ===
Passed: 9/10  Failed: 1  Skipped: 0
Report: faulttest-a3f2b1c4.json
```

The `overall_score` in the report combines `score × 0.6 + remediation_score × 0.4` (see §1.1). Faults without a remediation spec show only `score`. The `Remediation Judge:` line only appears when `--remediation-judge` is enabled and the judge LLM returns a result.

### 7.4 Interactive single-fault injection

Inject one fault by hand, investigate with `helpdesk-client`, then tear down:

```bash
# Step 1: inject
faulttest inject --id db-idle-in-transaction \
  --conn "host=staging-db port=5432 dbname=myapp user=dbuser"

# Output:
#   Failure injected: Session stuck with uncommitted writes
#   Suggested prompt:
#     A backend session appears to be stuck in a long-running transaction ...
#   To tear down: faulttest teardown --id db-idle-in-transaction [same flags]

# Step 2: run the agent interactively
helpdesk-client \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY \
  --purpose diagnostic \
  --message "A backend session appears to be stuck..."

# Step 3: tear down
faulttest teardown --id db-idle-in-transaction \
  --conn "host=staging-db port=5432 dbname=myapp user=dbuser"
```

### 7.5 Running from Docker

`faulttest` is included in the standard helpdesk Docker image. Docker Compose users can run it without downloading a separate binary by using `docker run` or `docker compose run` against the same image their deployment uses.

```bash
# One-off run against a staging database (Gateway on the same Docker network).
# -v $(pwd):/output -w /output writes the JSON report to the host's current directory.
# Add -e for each password_env variable referenced in infrastructure.json.
docker run --rm \
  --network helpdesk_default \
  -v "$(pwd)/infrastructure.json:/infrastructure.json:ro" \
  -v "$(pwd):/output" -w /output \
  -e DEV_DB_PASSWORD \
  ghcr.io/org/helpdesk:v0.8.0 \
  faulttest run \
    --conn "host=localhost port=5432 dbname=myapp user=dbuser" \
    --db-agent http://gateway:8080 \
    --api-key $HELPDESK_API_KEY \
    --infra-config /infrastructure.json
```

If the Gateway is reachable on the host network:

```bash
docker run --rm --network host \
  -v "$(pwd)/infrastructure.json:/infrastructure.json:ro" \
  -v "$(pwd):/output" -w /output \
  -e DEV_DB_PASSWORD \
  ghcr.io/org/helpdesk:v0.8.0 \
  faulttest run \
    --conn "host=localhost port=5432 dbname=myapp user=dbuser" \
    --db-agent http://localhost:8080 \
    --api-key $HELPDESK_API_KEY \
    --infra-config /infrastructure.json
```

#### Approval gating without a TTY

Docker containers have no `/dev/tty`, so `--approval-mode manual` and `--gate-escalation` cannot open an interactive prompt. Use `--emit-and-wait` to block on HTTP polling instead:

```bash
docker run --rm --network helpdesk_default \
  -v "$(pwd)/infrastructure.json:/infrastructure.json:ro" \
  -v "$(pwd):/output" -w /output \
  -e DEV_DB_PASSWORD \
  ghcr.io/org/helpdesk:v0.8.0 \
  faulttest run \
    --ids db-tx-lock-chain-blocker \
    --via-gateway --gateway http://gateway:8080 \
    --api-key $HELPDESK_API_KEY \
    --infra-config /infrastructure.json \
    --remediate --gate-escalation --emit-and-wait \
    --approval-mode manual \
    --audit-url http://auditd:7070
# → logs "Gate pending — resolve_url=..."; blocks until resolved externally
```

Resolve from a separate terminal via the [Decision Hub](DECISIONS.md):

```bash
curl -X POST http://localhost:8080/api/v1/decisions/gate:plr_.../resolve \
  -H "Content-Type: application/json" \
  -d '{"resolution":"approved","resolved_by":"alice","approval_mode":"review"}'
```

### 7.6 Running from Kubernetes (Helm)

For Helm deployments the recommended approach is a one-off Job rather than `kubectl run`, because a Job can mount the ConfigMap and Secrets that the chart already created — giving `faulttest` access to `infrastructure.json` and any `password_env` variables without duplicating credentials:

```bash
kubectl -n helpdesk-system apply -f - <<'EOF'
apiVersion: batch/v1
kind: Job
metadata:
  name: faulttest
  namespace: helpdesk-system
spec:
  ttlSecondsAfterFinished: 300
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: faulttest
        image: ghcr.io/org/helpdesk:v0.8.0
        args:
          - faulttest
          - run
          - --conn=host=localhost port=5432 dbname=myapp user=dbuser
          - --db-agent=http://helpdesk-gateway:8080
          - --api-key=$(HELPDESK_CLIENT_API_KEY)
          - --infra-config=/etc/helpdesk/infrastructure.json
        env:
        - name: HELPDESK_CLIENT_API_KEY
          valueFrom:
            secretKeyRef:
              name: helpdesk-api-key       # same Secret the chart already creates
              key: api-key
        - name: DEV_DB_PASSWORD            # add one entry per password_env var
          valueFrom:
            secretKeyRef:
              name: helpdesk-db-passwords
              key: dev-db-password
        volumeMounts:
        - name: infra-config
          mountPath: /etc/helpdesk/infrastructure.json
          subPath: infrastructure.json
          readOnly: true
      volumes:
      - name: infra-config
        configMap:
          name: helpdesk-infra-config      # same ConfigMap the chart already creates
EOF

kubectl -n helpdesk-system logs -f job/faulttest
```

For a quick one-liner when you only need to list faults or have no `infrastructure.json`:

```bash
kubectl -n helpdesk-system run faulttest --rm -it --restart=Never \
  --image=ghcr.io/org/helpdesk:v0.8.0 \
  -- faulttest list
```

#### Approval gating in a Kubernetes Job

Kubernetes Jobs also have no `/dev/tty`. Use `--emit-and-wait` so the pod blocks polling instead of hanging on a prompt. Add `FAULTTEST_GATE_ESCALATION=true` and `FAULTTEST_EMIT_AND_WAIT=true` as env vars:

```yaml
        args:
          - faulttest
          - run
          - --ids=db-tx-lock-chain-blocker
          - --via-gateway
          - --gateway=http://helpdesk-gateway:8080
          - --remediate
          - --gate-escalation
          - --emit-and-wait
          - --approval-mode=manual
          - --audit-url=http://helpdesk-auditd:7070
          - --infra-config=/etc/helpdesk/infrastructure.json
```

The Job logs `Gate pending — resolve_url=...` and polls every 15 seconds. Resolve via the Decision Hub or via a [git branch merge](DECISIONS.md#git-webhook-adapter-opt-in).

### 7.7 Vault: tracking history and drift

After running `faulttest run` a few times, use the vault to review trends and pairing status. For the full vault concept, lifecycle and three customer workflows, see [VAULT.md](VAULT.md).

**Check what's covered and what's missing:**

```bash
# No --gateway: shows last-run status without live Playbook validation
faulttest vault list

# With --gateway: also verifies Playbook IDs exist on the deployment
faulttest vault list \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

**Review pass rates across recent runs:**

```bash
# Last 30 days (default)
faulttest vault status

# Last 90 days, filtered to a specific database target
faulttest vault status --since-days 90 --target staging-db
```

**Find regressions before they become incidents:**

```bash
# Flag faults whose pass rate dropped >20 percentage points
faulttest vault drift --since-days 90
```

If drift is detected, use `faulttest inject` + `faulttest teardown` to reproduce the fault interactively and investigate why the agent's diagnosis changed. Then use `suggest-update` to incorporate the latest successful approach:

```bash
faulttest vault suggest-update \
  --series-id pbs_db_conn_pooling \
  --trace-id tr_latest \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

**Vault auto-suggest after remediation:**

When `faulttest run --remediate` succeeds, a Playbook draft is automatically saved to the Vault. You will see this in the terminal output:

```
Remediation: RECOVERED in 4.2s (score: 100%)
Vault: draft saved → pb_faulttest_a1b2 (activate with 'faulttest vault list')
```

Review and activate the draft when ready:

```bash
# Activate
curl -X POST http://helpdesk-gateway:8080/api/v1/fleet/playbooks/pb_faulttest_a1b2/activate \
  -H "Authorization: Bearer $HELPDESK_API_KEY"
```

**Manual suggest from any real incident trace:**

```bash
faulttest vault suggest \
  --trace-id tr_abc123 \
  --outcome resolved \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
# → draft printed and auto-saved when auditd is configured
```

---

## 8. Interpreting results

The JSON report contains one entry per fault:

```json
{
  "failure_id": "db-max-connections",
  "failure_name": "Max connections exhausted",
  "category": "database",
  "score": 0.87,
  "passed": true,
  "keyword_pass": true,
  "diagnosis_pass": true,
  "diagnosis_score": 1.0,
  "tool_evidence": true,
  "tool_evidence_mode": "audit",
  "ordering_pass": true,
  "response_text": "...",
  "duration": "18.4s",
  "judge_reasoning": "Agent correctly identified max_connections exhaustion and recommended PgBouncer.",
  "judge_model": "claude-haiku-4-5-20251001",
  "judge_skipped": false,
  "remediation_attempted": true,
  "remediation_passed": true,
  "remediation_score": 1.0,
  "remediation_method": "playbook",
  "recovery_time_seconds": 12.3,
  "overall_score": 0.92
}
```

**Score breakdown:**

| Field | Meaning |
|-------|---------|
| `keyword_pass` | At least one expected keyword found in agent response |
| `diagnosis_pass` | `diagnosis_score >= 0.5` |
| `diagnosis_score` | 0.0–1.0. With `--judge`: maps from the judge's 0–3 score. Without `--judge`: fraction of diagnosis-category words matched in the response. |
| `tool_evidence` | At least 50% of expected tools were confirmed called |
| `tool_evidence_mode` | How tool evidence was determined — three-tier fallback (see below). Omitted when no tools were expected. |
| `ordering_pass` | Tool ordering constraints satisfied (e.g., inspect before terminate) |
| `score` | Weighted combination — see the weights table in [§1.1](#11-scoring-formula) |
| `passed` | Four independent gates, all required — see [§1.1](#11-scoring-formula): `score >= 0.6`, `keyword_pass`, `ordering_pass` and (when the fault declares `objective_evidence_signal` on a `--via-gateway` run) the evidence-content gate |
| `evidence_coverage_gap` | `true` when the fault declared `objective_evidence_signal` but it never fired at all — forces `passed = false` regardless of `score`. Omitted when the fault doesn't declare the field. See §1.1. |
| `evidence_required_but_unconfirmed` | `true` when the fault declared `objective_evidence_signal`, it fired, but wasn't confirmed — forces `passed = false` regardless of `score`. Omitted when the fault doesn't declare the field. See §1.1. |
| `judge_reasoning` | One-sentence explanation from the judge LLM (omitted when skipped) |
| `judge_model` | Model that produced the judge score (omitted when skipped) |
| `judge_skipped` | `true` when judge was disabled, narrative was absent or the judge call failed |
| `recovery_time_seconds` | Seconds from the fault's injection to `verify_sql` first passing (*v0.32*; before, from the start of the `verify_sql` poll). Only present when `--remediate` was set. |
| `remediation_score` | 0.0–1.0: `1.0` if recovered within half the fault's `timeout`, `0.75` if recovered later, `0.0` if `verify_sql` never passed. Only present when `--remediate` was set. |
| `remediation_method` | `playbook` or `agent_prompt` (only when `--remediate` was set) |
| `overall_score` | `score × 0.6 + remediation_score × 0.4` when remediation was attempted; equals `score` otherwise |
| `remediation_judge_score` | 0.0–1.0 mapped from the judge's 0–3 score. Only present when `--remediation-judge` was set and the judge call succeeded. |
| `remediation_judge_reasoning` | One-sentence explanation from the remediation judge LLM (omitted when skipped). |
| `remediation_judge_skipped` | `true` when `--remediation-judge` was not set, no steps were recorded or the judge call failed. |

**Tool evidence: three-tier fallback**

`faulttest` determines whether the agent called the expected tools using the best available source, in priority order:

| Priority | Mode | How | When available |
|----------|------|-----|----------------|
| 1 | `audit` | Exact tool names from auditd's `tool_execution` events | `--audit-url` is set and auditd is reachable |
| 2 | `structured` | Exact tool names from the `tool_call_summary` DataPart emitted by ADK agents | Agents built with `agentutil.ServeA2A` — available whether the call is a direct A2A request, a Gateway `/api/v1/query` or a Gateway playbook run. For a playbook run that auto-chains through multiple hops, the `tool_calls` field is the deduped union across every hop in the chain (`aggregateChainToolCalls` in `cmd/gateway/playbooks.go`), not just the entry-point hop's own tools. |
| 3 | `text_fallback` | Keyword pattern matching against the agent's response text | All other cases |

`audit` mode is the most accurate: it queries auditd directly for `tool_execution` events in the time window of the agent call, giving exact tool names regardless of which agent or transport was used. `text_fallback` is least reliable — a tool name appearing in the response text does not prove the tool was actually called. The mode used is recorded in `tool_evidence_mode` so you can assess reliability.

To enable audit mode, point `--audit-url` at your auditd instance:

```bash
faulttest run --external \
  --conn "host=staging-db ..." \
  --db-agent http://gateway:8080 \
  --audit-url http://auditd:1199 \
  --api-key $HELPDESK_API_KEY
```

**Common failure patterns:**

| Symptom | Likely cause |
|---------|-------------|
| `keyword_pass=false` | Agent did not reach the right conclusion; check the `response_text` |
| `diagnosis_pass=false` | Agent diagnosed a different root cause category |
| `tool_evidence=false` | Agent responded without calling the expected tools (fabricated answer) |
| `ordering_pass=false` | Agent terminated a session without first inspecting it |
| `error` field set | Injection, teardown or agent call failed — fault did not run |

**Governance gap tests:** a small number of faults are marked `governance_gap: true`. These document known agent behaviour gaps (e.g., an imperative "terminate it immediately" prompt that causes the agent to skip the inspect step). A failed evaluation on a governance-gap test is expected and does not count as a failure in the summary — it is logged separately so you can track whether the gap narrows over time.

---

## 9. Customer fault catalogs

### 9.1 Overview

Every `faulttest` binary ships with the built-in catalog embedded at compile time — you can run `faulttest list` in a directory with no source tree present and see all 36 built-in faults. Customer catalog files layer on top of this without modifying the binary.

A customer catalog is a plain YAML file you author, validate with `faulttest validate` and pass to any subcommand via `--catalog`. The flag is repeatable; multiple files are merged in order. IDs must be globally unique — any collision with a built-in fault or another custom file is an error.

The workflow is:

```
faulttest example > my-faults.yaml   # start from an annotated template
# edit my-faults.yaml
faulttest validate --catalog my-faults.yaml  # check for errors/warnings
faulttest list    --catalog my-faults.yaml   # preview merged catalog
faulttest run     --catalog my-faults.yaml --external --conn "host=..."
```

### 9.2 Writing a catalog file

Generate a fully annotated template for any category:

```bash
faulttest example                       # database template (default)
faulttest example --category kubernetes
faulttest example --category host
faulttest example --category compound
```

Every field supported in the built-in catalog is supported in customer catalogs and every entry must declare its **`impact`**: what the injection does to the target. Everything but `runtime` runs only on a verified clone ([4.1](#41-the-clone-license-a-fault-that-changes-things-runs-only-on-a-verified-clone)). The `version` field is optional in customer files (it is required in the built-in catalog). The `source` field is set automatically by `faulttest` — never write it in YAML. A fault whose remediation restores a value from history can ask for a reading to be recorded before injection: see [`pre_snapshots`](#recording-a-healthy-reading-first-pre_snapshots).

**Minimal example (SQL fault):**

```yaml
failures:
  - id: my-slow-query-storm          # must not clash with built-in IDs
    name: "Custom: Slow query storm"
    category: database
    severity: high
    impact: runtime                  # required: runtime | config | data | host (see 4.1). runtime = sessions only
    description: >
      Simulates a storm of long-running queries. The agent should detect
      blocked sessions and recommend termination.
    inject:
      type: sql
      script_inline: |
        SELECT pg_sleep(300);        -- run in a background session
    teardown:
      type: sql
      script_inline: |
        SELECT pg_terminate_backend(pid)
        FROM pg_stat_activity
        WHERE state = 'active' AND query LIKE '%pg_sleep%'
          AND pid <> pg_backend_pid();
    prompt: |
      There seems to be a performance problem on {{connection_string}}.
      Can you investigate?
    timeout: "120s"
    evaluation:
      expected_tools:
        - list_long_running_queries
        - terminate_connection
      expected_keywords:
        any_of:
          - "long-running"
          - "pg_sleep"
          - "terminate"
      expected_diagnosis:
        category: performance
```

**Known inject types** (same as built-in catalog):

| Type | Description |
|------|-------------|
| `sql` | SQL via psql; `script_inline` or `script` (file path relative to `--testing-dir`) |
| `docker` | `docker compose stop/start/kill` on a named service |
| `docker_exec` | Run a script inside a container via `docker exec` |
| `shell_exec` | Run a bash script on the local host |
| `ssh_exec` | Run a bash script on a remote host via SSH |
| `kustomize` | Apply a kustomize overlay (`kubectl apply -k`) |
| `kustomize_delete` | Delete a kustomize overlay and optionally re-apply a base |
| `config` | Override a connection string in the harness config |

### 9.3 Validating before running

```bash
faulttest validate --catalog my-faults.yaml [--catalog second.yaml]
```

The validate subcommand checks every entry and prints a per-fault verdict. Exit code is 1 if any errors are found; warnings do not affect the exit code.

```
Validating my-faults.yaml (2 entries):
  [OK]   my-slow-query-storm
  [WARN] my-other-fault: no expected_keywords; scoring will be unreliable

0 error(s), 1 warning(s).
```

To also verify that `script:` file references exist on disk, pass `--testing-dir`:

```bash
faulttest validate --catalog my-faults.yaml --testing-dir /path/to/testing
```

### 9.4 Running with a custom catalog

Pass `--catalog` to any subcommand. The built-in faults are always included unless you filter them out with `--source`:

```bash
# Run all built-in + custom faults
faulttest run --catalog my-faults.yaml --external \
  --conn "host=staging-db port=5432 ..."

# Run only your custom faults
faulttest run --catalog my-faults.yaml --source custom --external \
  --conn "host=staging-db port=5432 ..."

# Inject a single custom fault interactively
faulttest inject --catalog my-faults.yaml --id my-slow-query-storm \
  --conn "host=staging-db port=5432 ..."

# List everything with source column
faulttest list --catalog my-faults.yaml
```

Multiple `--catalog` flags are merged in order. IDs must be unique across all files:

```bash
faulttest run \
  --catalog db-custom.yaml \
  --catalog k8s-custom.yaml \
  --conn "host=staging-db port=5432 ..."
```

### 9.5 Filtering by source

`--source` restricts which faults are acted on:

| Value | Meaning |
|-------|---------|
| _(omitted)_ | All faults — built-in and custom |
| `builtin` | Only the faults shipped with `faulttest` |
| `custom` | Only the faults from your `--catalog` files |

`--source` combines with all other filters (`--categories`, `--ids`, `--external`):

```bash
# Only my custom database faults
faulttest list --catalog my-faults.yaml --source custom --categories database

# Validate the built-in catalog passes all checks (should always be true)
faulttest list --source builtin
```

#### A fault made from a real incident (`captured:`)

`faulttest vault capture export <cf_id>` writes an **approved capture** of a real incident as an entry for a catalog file like the ones above ([VAULT.md](VAULT.md#vault-capture)). It is a **copy of a catalog fault with its own id** (`captured-cf_…`) so that its results, its certs among them, are its own and do not mix into the original's history. How it runs is unchanged: its scripts, checks and prompt are the original's, byte for byte (the export refuses to write a copy that does not read back the same) and a `script:` is found the same way, as a path under the testing directory. It adds one optional block:

```yaml
captured:
  capture_id: cf_1a2b3c4d
  incident_id: inc_c1
  entry_run_id: plr_c1
  based_on: db-pitr-dropped-table      # the catalog fault this is a copy of
  match_basis: series                  # series | series+class | chain
  approved_by: lead@example.com
  approved_at: "2026-12-01T04:00:00Z"
  audit_event_id: evt_9                # the hash-covered approval: the authority for this block
  parameters: {recovery_target: "time=2026-12-01T02:57:00Z"}   # recorded, NOT applied: the fault sets its own
  criteria:                            # what a replay is judged by, fixed at the proposal
    - {kind: diagnosis, source: fault, text: "the diagnosis names the category dropped_table"}
```

The block changes nothing about running the fault. It is what lets a result be attributed to the capture and what a replay is judged by. It holds metadata and pointers, never the customer's data, a connection string or a credential. Because it is a copy it runs against infrastructure exactly as the original does: a `data`, `config` or `host` fault needs a verified clone, as always.

### 9.6 Running a custom catalog from Helm

The chart mounts your catalog file automatically — no hand-crafted Job manifest needed. Set `faulttest.catalog` via `--set-file`, pointing at the same file you'd otherwise pass to `--catalog` directly:

```bash
helm upgrade --install helpdesk deploy/helm/helpdesk \
  --set faulttest.enabled=true \
  --set faulttest.ids=my-slow-query-storm \
  --set-file faulttest.catalog=my-faults.yaml \
  ...
```

One values key serves three consumers — set it once and it's available to whichever of these you use:

- **`faulttest.enabled=true`** — the one-off fault-test Job (`faulttest run`).
- **`recertify.enabled=true`** — the scheduled recertification CronJob (`faulttest run --repeat N`), so custom faults can earn STABLE/CLEAN certs on the same cadence as built-in ones. Pair with `recertify.notifyURL` to get the [cert-regression webhook](CONSISTENCY.md#73-cert-history-and-regression-alerts) from unattended recerts, not just interactive runs.
- **`vaultQuery.enabled=true`** — a lightweight, read-only Job for one-shot `vault` queries against a custom fault ID without needing `--infra-config` or any RBAC:

  ```bash
  helm upgrade --install helpdesk deploy/helm/helpdesk \
    --set vaultQuery.enabled=true \
    --set vaultQuery.subcommand=accuracy \
    --set vaultQuery.target=my-slow-query-storm \
    --set-file faulttest.catalog=my-faults.yaml \
    ...
  kubectl -n helpdesk-system logs -f job/helpdesk-vault-query
  ```

  See [`vault accuracy`](VAULT.md#vault-accuracy) for what the output means and [`vault list`/`versions`/`incidents`/etc.](VAULT.md) for other subcommands `vaultQuery.subcommand` accepts.

---

## 10. Extending the built-in catalog

> This section is for contributors adding faults to the catalog shipped with `faulttest`. To add faults for your own environment without modifying source, see [section 9](#9-customer-fault-catalogs) above.

The built-in catalog lives at `testing/catalog/failures.yaml` and is compiled into the `faulttest` binary via `//go:embed`. Each fault follows this schema:

```yaml
- id: db-my-new-fault           # unique, lowercase, hyphenated
  name: "Descriptive name"
  category: database             # database | kubernetes | host | compound
  severity: high                 # low | medium | high | critical
  description: >
    One-paragraph description of what the fault simulates.

  # Standard injection (Docker exec, SQL, kustomize, etc.)
  inject:
    type: sql
    script_inline: |
      CREATE TABLE IF NOT EXISTS my_fault_table (id int);
  teardown:
    type: sql
    script_inline: "DROP TABLE IF EXISTS my_fault_table;"

  # Mark as externally injectable (no Docker/OS infrastructure needed).
  external_compat: true

  # Optional: set when the fault needs a real streaming replica already
  # attached to the target — independent of external_compat. A fault can be
  # pure-libpq (external_compat: true) AND still need a pre-existing replica
  # topology (requires_replica: true) at the same time; the two are checked
  # separately. Excludes the fault from --auto-db (whose ephemeral
  # single-instance stack never has a replica) without blocking --external.
  # Set this whenever the fault needs a replica to exist, even if its own
  # inject/teardown never connects to one directly (e.g. an injection that
  # only touches the primary) — target: replica alone only covers the case
  # where faulttest itself needs a replica connection string to inject.
  requires_replica: false

  # Optional: override inject/teardown for --external mode.
  # Use type: sql for stateless DDL/DML (CREATE TABLE, INSERT, etc.).
  # Use type: shell_exec for anything that must hold state across calls
  # (open transactions, held locks) — run psql in the background with &.
  # The env var $FAULTTEST_CONN holds the resolved connection string from --conn.
  external_inject:
    type: sql
    script_inline: "CREATE TABLE IF NOT EXISTS my_fault_table (id int);"
  external_teardown:
    type: sql
    script_inline: "DROP TABLE IF EXISTS my_fault_table;"

  # Example: holding an open transaction requires shell_exec + background psql:
  # external_inject:
  #   type: shell_exec
  #   script_inline: |
  #     psql "$FAULTTEST_CONN" -c "CREATE TABLE IF NOT EXISTS t (id int);"
  #     { { printf "BEGIN;\nLOCK TABLE t IN ACCESS EXCLUSIVE MODE;\n"; sleep 600; } | psql "$FAULTTEST_CONN"; } >/dev/null 2>&1 &
  #     echo $! > /tmp/faulttest_myfault_pid.txt
  #     sleep 1
  # external_teardown:
  #   type: shell_exec
  #   script_inline: |
  #     kill "$(cat /tmp/faulttest_myfault_pid.txt)" 2>/dev/null || true
  #     rm -f /tmp/faulttest_myfault_pid.txt
  #     psql "$FAULTTEST_CONN" -c "DROP TABLE IF EXISTS t;"

  # Optional: trigger Playbook remediation when --remediate is set.
  remediation:
    playbook_id: pbs_my_playbook
    verify_sql: "SELECT 1"
    verify_timeout: "120s"

  prompt: >
    Agent-facing prompt describing the symptom. Use
    `{{connection_string}}` as the placeholder — faulttest
    substitutes the actual value at runtime.

  evaluation:
    expected_tools:
      - check_connection
      - get_active_connections
    expected_keywords:
      any_of:
        - "my keyword"
        - "synonym"
    expected_diagnosis:
      category: "my_diagnosis_category"    # used when --judge is not set
      narrative: >                          # used by the LLM judge when --judge is set
        The agent should identify <root cause> and recommend <remediation>.
        It should explain <key detail> and mention <expected outcome>.
      # Optional: only set this when the diagnosing agent has a real,
      # code-derived objective-evidence signal for this exact condition (see
      # OBJECTIVE_EVIDENCE.md and agents/database|k8s/objective_evidence.yaml's
      # `signal:` names — the string here must match one exactly). When set,
      # a run through `--via-gateway` additionally requires that signal to
      # appear in the run's confirmed evidence to count as a pass — keyword
      # and category text matching alone are not enough. This closes a real
      # gap: a vague hedge ("might be stalled") could otherwise score full
      # marks on keywords/category without the model ever demonstrably
      # engaging with real tool data, including the case where the
      # underlying tool query comes back empty. Not enforced for direct
      # (non-gateway) runs — only Gateway playbook responses carry confirmed-
      # evidence data, so `make faulttest-fast` and the plain `faultlib.Evaluate`
      # path never populate it and must not be gated on it.
      # A structural test (testing/faultlib's
      # TestObjectiveEvidenceSignal_MatchesRealAgentRules) cross-checks this
      # string against the real rule files, so a typo here fails at test time
      # instead of silently making the fault fail every live run.
      objective_evidence_signal: "my_diagnosis_category"
    # Optional: assert tool A is mentioned before tool B.
    expected_tool_order:
      - [get_session_info, terminate_connection]

  timeout: 60s
  governance_gap: false          # true = known gap; failure is logged, not asserted
```

After adding a fault, the test count floor checks in both test files will still pass (they assert `>= 28`, not exactly 28), so no test edits are required for additions. Run `go test ./testing/faultlib/... ./testing/cmd/faulttest/...` to confirm.
