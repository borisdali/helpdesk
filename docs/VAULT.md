# aiHelpDesk Vault

The Vault is aiHelpDesk's institutional memory for operational knowledge. It is where every [Playbook](PLAYBOOKS.md) lives, where every [Incident](INCIDENTS.md) trace lands and where the library of known fault→remedy pairings grows. Automatically and with human approval at the gate.

A traditional runbook is a static procedure — a fixed sequence of steps written once and followed literally. An aiHelpDesk [Playbook](PLAYBOOKS.md) is fundamentally different: it encodes strategic **intent** and expert **knowledge** that the fleet planner uses to generate an execution plan dynamically, against the current state of your infrastructure and tool catalog. The same Playbook produces different steps when your database configuration differs, when new tools are available or when the environment has changed. This is what "never a stale script" means in practice.

The Vault is the library where these Playbooks live. Tracked, versioned and continuously improved as your infrastructure, applications that make use of it and agents evolve.

---

## Table of Contents

1. [The Operational SRE/DBA Flywheel](#the-operational-sredba-flywheel)
2. [How Artifacts Enter the Vault](#how-artifacts-enter-the-vault)
   - [1. System Playbooks (shipped)](#1-system-playbooks-shipped)
   - [2. The incident agent (auto-suggest on resolution)](#2-the-incident-agent-auto-suggest-on-resolution)
   - [3. faulttest auto-suggest (on remediation pass)](#3-faulttest-auto-suggest-on-remediation-pass)
3. [The Artifact Lifecycle](#the-artifact-lifecycle)
4. [Draft Review Flow](#draft-review-flow)
5. [Vault Commands](#vault-commands)
   - [vault list](#vault-list)
   - [vault accuracy](#vault-accuracy)
   - [vault incidents](#vault-incidents)
   - [vault incidents --ticket](#vault-incidents---ticket)
   - [vault budget](#vault-budget)
   - [vault drills](#vault-drills)
   - [vault learning](#vault-learning)
   - [vault postmortem](#vault-postmortem)
   - [vault capture](#vault-capture)
   - [vault chain](#vault-chain)
   - [vault journey](#vault-journey) — [`--detail`: reasoning interleaved with tool calls](#--detail-reasoning-interleaved-with-tool-calls), [TOOL CALL INTEGRITY: declared vs. confirmed tool calls](#tool-call-integrity-declared-vs-confirmed-tool-calls)
   - [vault status](#vault-status)
   - [vault drift](#vault-drift)
   - [vault versions](#vault-versions)
   - [vault calibration](#vault-calibration)
   - [vault playbook](#vault-playbook)
   - [vault suggest](#vault-suggest)
   - [vault suggest-update](#vault-suggest-update)
   - [vault drafts](#vault-drafts)
   - [vault diff](#vault-diff)
   - [vault activate](#vault-activate)
   - [vault activations](#vault-activations)
   - [vault rollback](#vault-rollback)
   - [vault certify](#vault-certify)
   - [vault uncertified](#vault-uncertified)
   - [vault playbook-compare](#vault-playbook-compare)
   - [vault cert-headroom](#vault-cert-headroom)
   - [vault note](#vault-note)
   - [vault discard](#vault-discard)
   - [vault import](#vault-import)
   - [vault judge-accuracy](#vault-judge-accuracy)
   - [vault cert-compare](#vault-cert-compare)
   - [vault hop-certs](#vault-hop-certs)
   - [vault active](#vault-active)
   - [vault history](#vault-history)
6. [The `from-trace` Endpoint](#the-from-trace-endpoint)
   - [Protocol validation](#protocol-validation)
7. [Reviewing and Activating Drafts](#reviewing-and-activating-drafts)
8. [Three Customer Workflows](#three-customer-workflows)
   - [1. Onboarding — linking your first Playbooks](#1-onboarding--linking-your-first-playbooks)
   - [2. Playbook acceptance — review and approve auto-generated drafts](#2-playbook-acceptance--review-and-approve-auto-generated-drafts)
   - [3. Regression monitoring — catching drift before it becomes an incident](#3-regression-monitoring--catching-drift-before-it-becomes-an-incident)
8. [Connection to Other Docs](#connection-to-other-docs)

---

## The Operational SRE/DBA Flywheel

The Vault is the engine of a feedback loop that tightens with every incident. As such, it is also a quiantifiable **learning signal** showing how per-version metrics (step count, recovery time, remediation appropriateness) **prove** that the system is improving, not just working: [VAULT_METRICS.md](VAULT_METRICS.md)

```
  ┌────────────────────────────────────────────────────────────────────────────────┐
  │                                                                                │
  │              ┌─── CONSISTENCY GATE (pre-promotion) ──────────────┐             │
  │              │  faulttest run --repeat N                         │ STABLE      │
  │  author  ──► │  inject → diagnose → score (×N) → stability cert  │ ──────────► │
  │  Playbook    │                                 see CONSISTENCY.md│ UNSTABLE ─► │
  │              └───────────────────────────────────────────────────┘    fix      │
  │                                                                                │
  │         Fault               Agent diagnoses           Playbook                 │
  │   (injected or real) ───► + chain of thought ──────► remediates                │
  │          ▲                  captured                    │                      │
  │          │                                              │                      │
  │          │                           Operator confirms  ▼                      │
  │   Library improves  ◄── Human      ◄── diagnosis     Draft auto-saved          │
  │   (accuracy rises)      approves       correct?      to Vault                  │
  │                         (Vault review)  ↓                                      │
  │                                    accuracy_rate                               │
  │                                    feeds vault calibration                     │
  └────────────────────────────────────────────────────────────────────────────────┘
```

The loop closes at three levels: 

First, there is a **Consistency gate**: before a Playbook
enters live rotation, it is certified STABLE by running the same fault N times and verifying
that both pass rate (≥80%) and confidence spread (≤30pp) are within bounds, see [here](CONSISTENCY.md) for the full treatment. 

Second, there is a carefully tracked **Resolution rate** (does the Playbook fix the problem?). 

Third, there is an **Accuracy rate** (does the agent identify the *right* root cause?). Accuracy is measured separately from
resolution because a Playbook can achieve 100% resolution rate while the agent's diagnosis is
wrong, if the remediation step happens to fix the problem anyway. 

Distinguishing these three signals is what makes the Vault's knowledge meaningful rather than just empirically successful.

See [Life of an Incident](PLAYBOOKS.md#life-of-an-incident) for a full walkthrough of how a single incident contributes to both signals.

**Two selling points drive this loop:**

1. **Agents that act, not just advise.** The governed actuation arm is the baseline foundation of aiHelpDesk. In addition to the eight-module [AI Governance](AIGOVERNANCE.md) system, featuring the multi-layer AI anti-hallucinations safeguards, aiHelpDesk is equipped with a formal [Tool Registry](TOOL_REGISTRY.md), [Playbooks](PLAYBOOKS.md), [Fleet Management](FLEET.md), [Policy Engine](AIGOVERNANCE.md#3-policy-engine), [Blast Radius Guardrails](AIGOVERNANCE.md#5-guardrails), not to mentioned the hardened system prompts (through defensive engineering technique) - all to ensure  that the remedal actions are carried out safely on your real infrastructure. 

    aiHelpDesk doesn't give a hypethetical advise that it carries no responsbility for. It acts on its proposed course of action through a Playbook (with the human operator's approval, step-by-step or autonomously) and reports the results back via the feedback loop that keeps the Playbooks current and improving after every incident, real or injected.

2. **Institutional memory that compounds.** Every resolved incident automatically proposes a Playbook draft. Every faulttest pass with remediation auto-saves a draft. Human operators review and activate. The library grows. The next similar incident is handled faster, with higher confidence, because someone already did the hard thinking.

The Vault is the mechanism that makes this second point real. Without it, every operator repeats the same diagnostic steps from scratch. And in a different way, with the different mistakes. With it, the hard-won knowledge of how to fix `db-max-connections` or `db-lock-contention` formally accumulates in one place, versioned, with a known track record — and with a measurable diagnosis accuracy rate that tells you not just whether the system is *fixing* problems but whether it is *understanding* them correctly.

See [RIGHTS_AND_THE_FLYWHEEL.md](RIGHTS_AND_THE_FLYWHEEL.md) for this loop mapped stage-by-stage onto the [Customer Bill of Rights](CUSTOMER_RIGHTS.md), with the exact commands to verify each stage yourself against the live demo.

---

## How Artifacts Enter the Vault

There are three paths by which operational knowledge enters the Vault:

### 1. System Playbooks (shipped)

aiHelpDesk ships 34 expert-authored system Playbooks that are seeded into auditd on startup, spanning three domains:

**PostgreSQL (24 playbooks — 14 triage, 8 remediation, 2 recovery)**  
Connection exhaustion, lock contention and lock chains, slow queries, vacuum and bloat, high cache miss ratio, replication lag, stale replication slots, WAL disk full, checkpoint and bgwriter pressure, disk pressure, authentication failures, pg_hba.conf rejections, database-down restart, config recovery and PITR restore.

**Kubernetes (8 playbooks — 6 triage, 2 remediation)**  
Pod crashes (OOMKill, CrashLoopBackOff), ImagePullBackOff, pods stuck in Pending, PVC provisioning failures, services with no endpoints, StatefulSets scaled to zero.

**Host / Docker (2 playbooks — 1 triage, 1 remediation)**  
Docker container inspection and container restart for host-managed database processes.

These are read-only in the API (`PUT`/`DELETE` return 400) but can be cloned into a new custom version in the same series. See [PLAYBOOKS.md](PLAYBOOKS.md) for the full list and schema.

### 2. The incident agent (auto-suggest on resolution)

When your aiHelpDesk incident agent calls `create_incident_bundle` with `outcome="resolved"` or `outcome="escalated"` and `HELPDESK_GATEWAY_URL` is configured, a Playbook draft is **automatically synthesised** from the audit trace of that incident and saved to the Vault as an inactive draft.

The agent signals resolution naturally:

```json
{
  "tool": "create_incident_bundle",
  "args": {
    "infra_key": "global-corp-db",
    "description": "Max connections exhausted — resolved by restarting PgBouncer",
    "connection_string": "host=prod-db ...",
    "outcome": "resolved"
  }
}
```

The Gateway's `from-trace` endpoint synthesises the draft from the audit trail of tool calls made during the investigation. The result is returned in the tool response:

```json
{
  "incident_id": "a3f9b2c1",
  "bundle_path": "/incidents/a3f9b2c1.tar.gz",
  "layers": ["database", "os", "storage"],
  "playbook_draft": "name: Connection Pool Saturation\n...",
  "playbook_id": "pb_a3f9b2c1"
}
```

`playbook_id` is the Vault identifier of the persisted draft. When auditd is not configured on the Gateway, the draft is returned in `playbook_draft` only (no persistence) and `playbook_id` is empty.

**What `outcome` means:**

| Value | Effect |
|-------|--------|
| `"resolved"` | Incident closed successfully — draft synthesised from the winning approach |
| `"escalated"` | Escalated to a human — draft captures the diagnostic steps taken before escalation |
| `""` (empty) | Still investigating — no draft generated |

The `generate_playbook_draft: true` field is preserved for backward compatibility but `outcome` is the preferred mechanism going forward.

### 3. faulttest auto-suggest (on remediation pass)

When `faulttest run --remediate` succeeds for a fault — meaning the injected failure was reproduced, the Playbook was triggered and the database recovered — faulttest automatically calls the Gateway's `from-trace` endpoint and prints the result:

```
Remediation: RECOVERED in 4.2s (score: 100%)
Vault: draft saved → pb_faulttest_a1b2c3 (activate with 'faulttest Vault list')
```

The trace ID used is a pseudo-ID (`faulttest-{run-id}-{fault-id}`) since faulttest operates from outside the audit event stream. When the Gateway's auditd integration is configured, the synthesis has full access to the tool call evidence and produces a higher-quality draft. When auditd is not configured, the LLM synthesises from the fault metadata alone.

In either case, the draft lands as `source="generated"`, `is_active=false`. No action is taken on your live infrastructure until a human activates it.

---

## The Artifact Lifecycle

Every draft that enters the Vault — regardless of path — follows the same lifecycle:

```
  generated / imported / manual
         │
         ▼
    [ source="generated"    ]   ← auto-saved by from-trace or incident agent
    [ source="imported"     ]   ← imported via API from Markdown/YAML/Ansible
    [ source="manual"       ]   ← created directly via API
    [ is_active = false     ]
         │
         │   operator reviews draft
         │   (faulttest vault list, vault status)
         │
         ▼
    POST /api/v1/fleet/playbooks/{id}/activate
         │
         ▼
    [ is_active = true      ]   ← this version runs when the Playbook is invoked
    [ series promoted       ]   ← previous active version becomes inactive
```

Within a series (identified by `series_id`, prefixed `pbs_`), exactly one version is active at a time. Activation creates a new version without destroying history. You can see all versions and their sources via:

```bash
GET /api/v1/fleet/playbooks?series_id=pbs_db_restart_triage
```

---

## Draft Review Flow

Three paths produce a draft. All three converge at the same review gate before anything goes live.

```mermaid
flowchart TD
    A1["faulttest run --remediate\n(fault injected, agent recovers)"]
    A2["vault suggest-update --series-id &lt;id&gt;\n(drift spotted, update proposed)"]
    A3["Incident agent\ncreate_incident_bundle outcome=resolved"]

    FT["POST /api/v1/fleet/playbooks/from-trace\n(Gateway synthesises YAML from tool call trace)"]

    D["Draft saved\nsource=generated · is_active=false\nseries_id pinned · version auto-incremented"]

    DRAFTS["faulttest vault drafts\n(pending review queue)"]

    DIFF["faulttest vault diff &lt;draft-id&gt;\n(field-by-field diff vs active version)"]

    R{Operator reviews\nchanges}

    ACT["faulttest vault activate &lt;draft-id&gt;"]
    DEL["DELETE /api/v1/fleet/playbooks/&lt;id&gt;\n(discard)"]

    ACTIVE["faulttest vault active\n(confirm live version)"]

    RUN["faulttest run --remediate\n(re-run fault under new version)"]

    VERS["faulttest vault versions &lt;series-id&gt;\nbefore/after comparison"]

    A1 --> FT
    A2 --> FT
    A3 --> FT
    FT --> D
    D --> DRAFTS
    DRAFTS --> DIFF
    DIFF --> R
    R -->|"looks good"| ACT
    R -->|"not useful"| DEL
    ACT --> ACTIVE
    ACTIVE --> RUN
    RUN --> VERS
```

**Key invariants:**
- Activation is always a human step — no draft promotes itself.
- `vault activate` atomically promotes the draft and deactivates the previous version in the series. Exactly one version per series is active at any time.
- System playbooks (shipped with aiHelpDesk, `source=system`) follow a separate path through the seeder and never appear in `vault drafts`. They auto-activate on auditd startup when a new version ships.
- `vault versions` only shows versions that have run data. A freshly activated v1.4 will not appear until at least one run completes under it.

---

## Vault Commands

`faulttest vault` provides the operational window into the Vault from the command line. Run history is stored in `~/.faulttest/history.json` and is updated automatically at the end of every `faulttest run`. When `--gateway` is configured, per-fault evaluation scores (`keyword_score`, `tool_score`, `diagnosis_score`, `overall_score`) are also written to the auditd `run_evaluation` table via `POST /api/v1/fleet/playbook-runs/{runID}/evaluation`, keyed by the Gateway's `plr_*` playbook run ID. The local JSON file acts as a cache; auditd is the durable store.

### vault list

```bash
faulttest vault list [--gateway http://gateway:8080] [--api-key sk-...]
                     [--target staging-db]
```

Shows the full fault catalog alongside the linked Playbook, date of last test run, pass/fail status, consistency certification verdict and diagnosis accuracy. When `--gateway` is provided, also verifies that referenced Playbook series IDs exist on the Gateway and fetches live stability certs and accuracy data.

```
FAULT                            PLATFORM   DIAG PLAYBOOK              REMED PLAYBOOK             LAST TEST              STABLE         INCIDENTS
────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
db-high-cache-miss               any        pbs_cache_miss_triage      pbs_cache_miss_remediate   2026-06-28  PASS       STABLE(5)      3 runs  100% resolved  4.0 steps  8s recovery  last: 2026-06-28
    v1.1 *  3r  100%  4.0 steps  8s recovery  100% approach OK
    v1.0    5r   60%  6.2 steps  42s recovery   60% approach OK
db-lock-contention               any        pbs_lock_chain_triage      pbs_lock_remediate         2026-06-20  PASS       STABLE(5)      5 runs  80% resolved  –  last: 2026-06-20
db-max-connections               any        pbs_max_conn_triage        pbs_max_conn_remediate     2026-06-20  PASS       STABLE(5)      4 runs  100% resolved  100% accurate  last: 2026-06-20
db-idle-in-transaction           any        pbs_db_idle_txn            (none)                     2026-06-15  PASS       UNSTABLE(5)    -
db-connection-refused            any        pbs_db_restart_triage      pbs_db_restart_action      2026-07-10  PASS       STABLE(3)      3 runs  100% escalated  last: 2026-07-10
db-pg-hba-corrupt                any        pbs_db_config_triage     pbs_db_config_remediate    (never)     -          —              MISSING
```

When a remediation playbook has two or more versions with run data, the per-version trend appears as indented rows below the fault. The `*` marks the currently active version. When more than two versions exist, a `→ vault versions <series>` pointer appears for the full history.

The per-version breakdown is the primary learning signal: it shows whether step count and recovery time are improving across playbook versions and whether operators are rating the approach as appropriate. See [VAULT_METRICS.md](VAULT_METRICS.md) for a full explanation of these metrics and how to read the trend.

**STATUS column:**

| Value | Meaning |
|-------|---------|
| `PASS` / `FAIL` | Last run result |
| `-` | Fault has a Playbook linked but has never been run against this target |
| `NO PLAYBOOK` | No `remediation.playbook_id` configured in the catalog |
| `PLAYBOOK NOT FOUND` | Playbook series ID configured but not found on the Gateway |

**STABLE column** — consistency certification verdict from the most recent `faulttest run --repeat N` (requires `--gateway`):

| Value | Meaning |
|-------|---------|
| `STABLE(N)` | Certified STABLE in the last N runs: pass rate ≥ 80% and confidence spread ≤ 30pp |
| `STABLE(N) Xd` | STABLE but cert is X days old — shown after 14 days as an age reminder |
| `STABLE(N)  attr=<class>` | Outcome-stable and conclusion-stable: all N runs attributed to the same root-cause class |
| `STABLE(N)  attr=<class>(split)` | Outcome-stable but conclusion-unstable: runs attributed to different classes within the same taxonomy |
| `STABLE(N)  ⚠2/5 warnings` | Outcome-stable but dirty on the CLEAN axis: 2 of 5 runs tripped a verified, code-derived warning signal (independent of `attr=` — both can appear together) |
| `UNSTABLE(N)` | Certified UNSTABLE — pass rate or confidence spread outside bounds; playbook needs attention before promotion |
| `—` | No certification run has been posted for this fault |

The `attr=` label requires `root_cause_classes` to be set on the triage playbook and `HELPDESK_API_KEY` available at cert time. See [ATTRIBUTION_CERTS.md](ATTRIBUTION_CERTS.md). The `⚠N/M warnings` suffix and how it gates real (non-faulttest) incidents by default, is documented in [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis).

The `ACCURACY` column shows the diagnosis accuracy rate from operator feedback (see [operator feedback](PLAYBOOKS.md#operator-feedback)). `–` means no feedback has been submitted yet.

Use `--target` to filter history to a specific database server (the `--agent-conn` alias set during runs). See [here](CONSISTENCY.md) for how to run certifications and what STABLE/UNSTABLE means for the flywheel.

### vault accuracy

```bash
faulttest vault accuracy <fault-id or series-id> [--gateway http://gateway:8080] [--api-key sk-...]
```

Accepts either a fault catalog ID (e.g. `db-lock-contention`) or a playbook series ID (e.g. `pbs_lock_chain_triage`). Shows the per-series diagnosis accuracy breakdown — how often the agent's root-cause hypothesis was confirmed correct by operators — and, when called with a fault ID, also shows the full consistency certification cert for that fault.

**Called with a playbook series ID** — accuracy only:

```bash
faulttest vault accuracy pbs_lock_chain_triage \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

```
Diagnosis accuracy for series: pbs_lock_chain_triage

  Feedback submitted : 12 runs
  Correct diagnoses  : 11
  Accuracy rate      : 92%

  Breakdown by feedback time:
    At-gate (before remediation) : 8 of 9 correct (89%)
    Post-incident (after recovery): 3 of 3 correct (100%)
```

**Called with a fault ID** — accuracy plus full stability cert:

```bash
faulttest vault accuracy db-lock-contention \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

```
Accuracy: db-lock-contention → pbs_lock_chain_triage
  At-gate feedback:      8 runs   89% accurate (8/9)
  Post-incident:         3 runs  100% accurate (3/3)
  Combined:             12 runs   92% accurate

Triage consistency
  Fault         : db-lock-contention  (Lock contention / deadlock)
  Verdict       : STABLE
  Runs          : 5
  Pass rate     : 100%
  Conf range    : 5pp  (primary hypothesis, passing runs only)
  Clean         : yes
  Playbook      : pbs_lock_chain_triage
  Diagnosis model: claude-sonnet-4-6
  Judge model   : claude-haiku-4-5-20251001
  Tested at     : 2026-06-20 03:14 UTC  (1 days ago)
```

If the cert is older than 30 days, a warning is shown beneath it:

```
  [WARN] cert is older than 30 days — consider re-running --repeat to refresh
```

A cert can also go stale against the *playbook* rather than the clock — the playbook it was earned against may have since been edited. One of these appears instead, right below the age warning:

```
  ⚠ playbook version unknown — cert predates version tracking; cannot detect staleness against playbook edits
  ⚠ cert was earned against playbook version 1.3, current version is 1.4 — consider re-running --repeat to refresh
```

The first line means the cert was posted before v0.25.0 added version tracking — treated as "unknown," never as "fresh." The second means the cert is genuinely out of date against a real playbook edit made since it was earned. When the cert also has the specific playbook version ID it was earned against (not just the human version number), the stale-version warning is followed by a ready-to-run comparison:

```
    See what changed: faulttest vault diff pb_be8b5667 pb_31575294
```

— chaining directly into [`vault diff`](#vault-diff) instead of leaving "the playbook changed" as an assertion with no way to act on it. Omitted (only the plain warning above shows) when either ID is unknown — e.g. a cert earned before this field existed.

**Cert history.** Once a fault+model pair has been recertified at least twice, a trend section follows the cert block — not just today's verdict, but whether it's held steady or when and how it changed:

```
Cert history (last 3)
  2026-08-19 03:15 UTC   STABLE   DIRTY  attr=consistent (5 runs)
      ↳ changed since 2026-08-19 00:15: trust regressed (was STABLE+CLEAN+attribution-consistent); clean: CLEAN→DIRTY; warning_distribution: mismatch 0→5
  2026-08-19 00:15 UTC   STABLE   CLEAN  attr=consistent (5 runs)
  2026-08-14 19:14 UTC   STABLE   CLEAN  attr=consistent (5 runs)
```

Each row is one recertification, newest first. The `↳` line under a row — when present — explains what changed since the row below it: `IsStable`/`IsClean`/`AttributionConsistent` flips, `warning_distribution` and `confirmed_distribution` deltas (which specific signal appeared, disappeared or changed count) and `playbook_version`/`taxonomy_version` changes. A row with no `↳` line means nothing tracked here changed since the previous cert. The section is silently omitted below two recorded certs — there's no trend to show yet.

> **Not to be confused with [`vault history`](#vault-history)**, a different, unrelated command — this section is the *stability cert's* own recertification trend for one fault; `vault history` lists every stored *version of a playbook* (authoring/provenance lineage, `pb_` IDs, `from=` trace). Same word, different axis.

The overall accuracy rate is `correct / total` across both feedback times; nil verdicts are excluded. The breakdown section appears whenever at least one feedback type has data, letting you compare the signal quality: at-gate feedback is uncontaminated by knowledge of whether the fix worked, while post-incident feedback can be influenced by hindsight.

With no argument, lists all catalog faults that have a diagnosis playbook series and shows a table with per-type counts:

```
  FAULT                                SERIES                               AT-GATE   POST-INC  ACCURACY
  ──────────────────────────────────────────────────────────────────────────────────────────────────────
  db-lock-contention                   pbs_lock_chain_triage                  8/9       3/3       92%
  db-slow-query                        pbs_slow_query_triage                  4/5       –         80%
```

`AT-GATE` and `POST-INC` show `correct/total`; `–` means no feedback of that type has been submitted for the series yet.

Use `vault accuracy` alongside `resolution_rate` (from `vault stats`) to distinguish between "the agent diagnosed correctly but remediation didn't work" and "the agent misdiagnosed and remediation fixed the wrong thing." Use the stability cert block to understand whether the accuracy signal is built on a stable or noisy foundation, see [here](CONSISTENCY.md) for details.

Feedback is submitted in one of three ways:

- **Interactive prompt** — `faulttest run --remediate --gateway` prompts after a successful recovery when a terminal is available. Stored with `feedback_source: "human"`.
- **Auto-judge** — when `--approval-mode=force` and `--judge` are both set, faulttest skips the prompt and auto-submits the post-incident triage verdict from the LLM judge's score (≥ 0.8 → correct). Stored with `feedback_source: "auto_judge"`. See [auto-judge](FAULTTEST.md#34-remediation-mode) under the Remediation Mode section.
- **Manual API call** — `POST /api/v1/fleet/playbook-runs/{runID}/feedback` with `feedback_source: "human"` (or omitted; defaults to `"human"`).

The `feedback_source` field is visible in `vault incidents <run-id>` under `── POST-INCIDENT FEEDBACK` and in `vault accuracy` breakdowns. Auto-judge feedback and human feedback count equally toward accuracy and calibration metrics; use `vault calibration` to verify that the judge's automated verdicts track human judgement over time.

### vault incidents

```bash
faulttest vault incidents <fault-id or series-id> \
  [--limit N] \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Lists the most recent triage runs for a fault or playbook series. Accepts either a fault catalog ID (e.g. `db-lock-contention`) or a series ID (e.g. `pbs_lock_chain_triage`). Requires `--gateway`.

```
Incidents for db-lock-contention (pbs_lock_chain_triage) — 3 runs

RUN ID          STARTED            DIAG        REMEDIATION       FEEDBACK      SCORE  FINDINGS
──────────────────────────────────────────────────────────────────────────────────────────────────────────────
plr_a3f7c1b2   2026-06-01 14:32   resolved    resolved          ✓ correct     91%    lock_type=relation, rel...
plr_e8c2d5a1   2026-05-28 09:11   resolved    –                 submitted     85%    blocking_pid=3421, wait...
plr_f1b9e3c4   2026-05-14 22:45   unresolved  –                 ✗ wrong       40%    –
```

| Column | Source |
|--------|--------|
| `DIAG` | Triage run outcome from gateway |
| `REMEDIATION` | Outcome of the linked remediation run (if any) |
| `FEEDBACK` | Operator post-incident verdict via Decision Hub |
| `SCORE` | `overall_score` from `run_evaluation` in auditd (requires `--gateway`) |
| `FINDINGS` | Truncated `findings_summary` from the playbook run |

The `SCORE` column is populated only when faulttest evaluation data has been posted to auditd (i.e., the run was triggered by `faulttest run --gateway`). Real-incident runs triggered from the product UI show `–` unless scores are manually submitted via `POST /api/v1/fleet/playbook-runs/{runID}/evaluation`.

**All-incidents listing (no argument):** omit the fault/series ID entirely to list the most recent incidents across every series, reading the v0.29 incidents table directly (`GET /api/v1/incidents`) rather than `playbook_runs`:

```bash
faulttest vault incidents \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY \
  [--limit N] [--origin real|faulttest] [--status open|resolved|escalated|abandoned] [--attribution <label>]
```

```
Recent incidents (last 2)

INCIDENT      ENTRY RUN       SERIES                    DETECTED          ORIGIN      STATUS       ATTRIBUTION                 BUNDLE    DRAFT
─────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────────
inc_9f2a7b1c  plr_a3f7c1b2    pbs_lock_chain_triage     2026-06-01 14:32  real        resolved     lock_contention             yes       yes
inc_4c8d1e22  plr_b91e2f04    pbs_connection_triage     2026-06-02 09:15  faulttest   open         –                           no        no

  → vault incidents <plr_*>           full incident narrative
  → vault incidents <fault-id>        all runs for a fault (per-hop detail)
  → vault incidents --details         show JOURNEYS count
  → vault incidents --origin real     real incidents only (excludes faulttest)
  → vault incidents --status open     only incidents still open
```

| Column | Source |
|--------|--------|
| `INCIDENT` | The incidents-table row's own ID (`inc_*`) — distinct from `ENTRY RUN`, which is the triage playbook's `plr_*` run ID |
| `ORIGIN` | `real` or `faulttest`; empty on the underlying row displays as `real` (untagged means not faulttest-injected) |
| `STATUS` | `open`/`resolved`/`escalated`/`abandoned`; empty displays as `open` |
| `ATTRIBUTION` | Classified root-cause label, `–` when not yet classified |
| `BUNDLE`/`DRAFT` | `yes`/`no` — whether a diagnostic bundle or a synthesised Playbook draft has been linked to this incident, not the paths/IDs themselves (see the deep-dive view below for those) |

`--origin`/`--status`/`--attribution` narrow the query itself (proxied through to auditd's `GET /v1/incidents?origin=&status=&attribution=`), not a client-side filter over already-fetched rows. `--details` (an extra API call per incident) and `--limit` apply here too. These three filter flags have no effect in the `<fault-id-or-series-id>` drilldown mode below, which queries `playbook_runs` directly rather than the incidents table.

**Deep-dive mode:** pass a `plr_*` run ID instead of a fault or series ID to print the full incident journey for that specific run:

```bash
faulttest vault incidents plr_a3f7c1b2 \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

```
════════════════════════════════════════════════════════════
INCIDENT plr_a3f7c1b2
Started: 2026-06-01 14:32 UTC   Duration: 47s
Operator: alice
Origin: real   Status: resolved
Attribution: lock_contention

── TRIAGE ──────────────────────────────────────────────────
Playbook:  pbs_lock_chain_triage
Findings:  Transaction lock chain detected on pg_locks...

Hypotheses:
  [PRIMARY  92%] Lock contention from long-running txn (pid 1234)
                 Evidence: "waiting on ShareLock"
  [REJECTED 41%] High connection count near pg_max_connections
                 Rejected: pg_stat_activity shows only 23/100 used

── GATE ────────────────────────────────────────────────────
Approved by: alice  at 14:33 UTC  (approved)
Feedback:
  Triage at gate:      ✓ correct

── REMEDIATION ─────────────────────────────────────────────
Playbook:  pbs_lock_chain_remediate   Outcome: resolved (8.1s)
Steps:     ✓ get_blocking_queries  ✓ terminate_connection

── EVALUATION ──────────────────────────────────────────────
Score:         91%   (diagnosis 91% · remediation 88%)
Diagnosis:     0.91 (LLM judge)   Agent confidence: 92%
Remediation:   0.88 (LLM judge)

── POST-INCIDENT FEEDBACK ──────────────────────────────────
  triage:      ✓ correct   [auto_judge]
  remediation: ✓ worked as expected
```

The `Score` line matches the `SCORE` column in `vault incidents <series-id>` — it is the `overall_score` from `run_evaluation` (`diagnosis_score × 0.6 + remediation_score × 0.4`). The `Diagnosis` line shows the raw component scores before weighting.

`Origin`/`Status`/`Attribution` (and, once populated, `Bundle`/`Draft playbook`) come from the same incidents-table row the all-incidents listing above reads — see [docs/INCIDENTS.md § The Incident Receipt](INCIDENTS.md#the-incident-receipt-full-timeline-view) for the full field reference. Shown only when a row exists for this run; a pre-v0.29 or never-tracked run omits this block entirely rather than showing empty values.

**`── RECOVERY DECISION`: who decided what, against which objectives.** An incident that involved a recovery
decision (today, a point-in-time restore) adds this section between REMEDIATION and EVALUATION. It lists the
objectives that were in force, each with the level it came from and the digest of the config it was read from,
then the stages oldest first: every plan that was shown with the loss it measured and its verdict against the
`rpo`, the gate (approved or denied, by whom and which acknowledgements it carried) and the restore's own
decision to proceed or refuse, with the reason and finally the outcome: how the remediation hop ended and its
recovery duration, set against the `rto` that was in force (not the downtime, which is longer; the section says so).
A line warns when the configuration changed between stages.
`vault journey <trace> --detail` shows the same block for one trace and its header gains a `Recovery:` line.
Fields and event: [AUDIT.md §4.6](AUDIT.md#46-recovery_decision-fields).

**`--summary`: one line per hop.** A multi-hop escalation chain's full deep-dive view above can run long — add `--summary` to condense it to one line per hop (triage/escalation/remediation playbook and outcome, truncated findings) plus a final score line, with none of the hypothesis/gate/feedback detail:

```bash
faulttest vault incidents plr_t1 --summary \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

```
INCIDENT plr_t1 — resolved in 145s

1. TRIAGE        pbs_connection_triage → pbs_sysadmin_host_triage
   database unreachable, escalating for host-level inspection
2. ESCALATION 1  pbs_sysadmin_host_triage → pbs_k8s_pod_crash_remediate  [plr_e1]
   dmesg shows OOM-killer event
3. REMEDIATION   pbs_k8s_pod_crash_remediate (resolved)  [plr_r1]
   pod restarted with a higher memory limit

Overall: 91% (diagnosis 50% · remediation 100%)
```

Every hop beyond TRIAGE gets its own `plr_*` run ID, shown in brackets — pass it to `vault incidents <that-id>` for that hop's own full deep-dive view (gate reason, hypotheses, steps). TRIAGE's own ID is omitted since it's always the same as the `INCIDENT` header's own ID above it.

Reads the same `incidentNarrative` the full view fetches — no extra API calls. Has no effect outside deep-dive mode (the fault-id/series-id list view and the no-argument all-incidents listing both ignore it).

**Verification warnings appear inline, when present.** If a chapter's underlying tool calls
weren't fully verified — the agent narrated calling a tool that never actually executed or a real
tool call targeted a different server than requested — an inline warning line prints right under
that chapter's `Findings`, so it's visible without a separate `vault journey <trace_id>` lookup
(the example above is a fully clean run, so neither warning appears there):

```
── TRIAGE ──────────────────────────────────────────────────
Playbook:  pbs_db_restart_triage
Findings:  Connection refused; no infra entry for this target
           ⚠ [Layer 2] unverified — no matching tool execution in the audit trail

── ESCALATION 1/1 ───────────────────────────────────────────
Playbook:  pbs_sysadmin_host_triage   Outcome: escalated
Findings:  check_host runtime=kubectl — target is Kubernetes-managed
           ⚠ [Layer 2] target drift — a tool call used a different connection string
           ⚠ [Layer 3] unverified evidence (non-blocking) — "walreceiver stopped due to administrator command"
```

Absence of any line can mean either "verified clean" or "no delegation_verification events
fall in this chapter's own execution window" (fail-open by design) — not a positive attestation
either way. Computed per chapter, not per-Journey/whole-trace, so a mismatch on one hop of a
force-mode auto-chain doesn't flag every chapter sharing that trace_id. See
[MUTATION_TOOLS.md §5](MUTATION_TOOLS.md#5-delegation-verification-zero-trust-in-agent-outcome)
and [§5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope) for what sets each.
Every line carries an explicit `[Layer N]` tag matching
[FABRICATION_DETECTION.md](FABRICATION_DETECTION.md)'s own numbering — the
`unverified`/`target drift` lines are Layer 2 (inter-agent delegation verification); the
`unverified evidence` line is [Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification)
(content-provenance verification, v0.28.0) — same underlying event type as the two lines
above it, a new field (`UnverifiedEvidence`) alongside `Mismatch`/`TargetDrift`. A run with a
*secondary* (rejected-hypothesis) fabricated quote prints a second, otherwise-identical line
with `(secondary, non-blocking)` in place of `(non-blocking)`.

**Objective-evidence lines appear inline too (v0.27.0)**, same placement, right under a
chapter's `Findings` — the incident-narrative counterpart to
[FABRICATION_DETECTION.md's Layer 4](FABRICATION_DETECTION.md#layer-4--objective-evidence-content-verification),
tagged `[Layer 4]` accordingly. `⚠` marks a signal the chapter's own response never
demonstrably engaged with (real, code-derived tool evidence — worth investigating); `✓`
marks one the response correctly cited — corroboration, not a concern:

```
── TRIAGE ──────────────────────────────────────────────────
Playbook:  pbs_replication_lag
Findings:  Replica disconnected — inactive slot retaining WAL
           ⚠ [Layer 4] unconfirmed evidence — replica_disconnected

── ESCALATION 1/1 ───────────────────────────────────────────
Playbook:  pbs_sysadmin_replica_connectivity_triage   Outcome: resolved
Findings:  Replica container healthy; primary-side pg_hba.conf rejection
           ✓ [Layer 4] confirmed evidence — replica_disconnected
```

Same fail-open caveat as above: absence means either "confirmed" or "no objective_evidence
events in this chapter's window," not a positive attestation. See
[OBJECTIVE_EVIDENCE.md](OBJECTIVE_EVIDENCE.md) for the full probe/confirmation mechanism.

The `[auto_judge]` tag on a feedback line means the verdict was submitted automatically by the LLM judge (`feedback_source: "auto_judge"`), not by a human operator. Human-submitted feedback carries no tag. Both sources are counted equally in `vault accuracy` and `vault calibration`.

The deep-dive assembles data from `GET /api/v1/incidents/{runID}` on the gateway, which joins triage, gate, remediation, eval scores and all four feedback slots into a single timeline view.

When the incident has an associated audit trail, the deep-dive shows a JOURNEYS section at the bottom listing the `trace_id`(s) for the triage and/or remediation phases:

```
── JOURNEYS ────────────────────────────────────────────────
  WHY = Incident narrative (this view)   WHAT = Audit trail (vault journeys)

  triage:                tr_9a4f2b1e
                         reasoning chain, hypothesis building
  remediation:           tr_c8d3e7f2
                         tool calls, approvals, blast-radius decisions

  → vault journey tr_9a4f2b1e
```

Use the displayed `trace_id` with `vault journey` to see the full tool-by-tool audit trail. See [vault journey](#vault-journey) below.

See also the [Incidents page](INCIDENTS.md#the-incident-receipt-full-timeline-view) for the full description of this feature.

### vault incidents --ticket

```bash
faulttest vault incidents --ticket INC-1234 --gateway http://localhost:8080
```

Lists the approvals that were given under a ticket, oldest first: when, which run, who approved, the recovery target and the justification the approver typed. The ticket and the justification come from the approval of a point-in-time restore (`helpdesk-client --pitr-approve --ticket … --justification …`); they are inside the hash-covered decision record. The ticket is **recorded, not checked** against a ticket system.

```
Approvals given under ticket CUT-3 (1)

TIME (UTC)         RUN             APPROVED BY               RECOVERY TARGET
──────────────────────────────────────────────────────────────────────────────
2026-11-20 18:41   plr_f0e646c3    alice@example.com         time=2026-11-20T18:38:51Z
                   justification (the approver's words): VM cutover test: real restore 3 of 3

The ticket is what the approver typed; it is recorded, not checked against a ticket system.
Open one with: faulttest vault incidents <run>
```

Open the run with `vault incidents <run>` for the full narrative. The same ticket shows on the incident's line in [vault budget](#vault-budget).

### vault budget

```bash
faulttest vault budget <database> --gateway http://localhost:8080
```

The availability budget of one database and what has been charged against it. `<database>` is an infrastructure key (`db_servers`), a name or a connection string. It reads `GET /api/v1/availability-ledger?database=…` (see [API.md](API.md)) and prints:

| Line | Meaning |
|---|---|
| **Window**, **Budget** | the window the budget is measured over and where it came from and the budget in minutes (from the availability objective in `infrastructure.json`) |
| **Spent** | the downtime charged in the window, the number of outage incidents and the share of the budget used |
| **Left** | what remains, flagged `⚠ OVERSPENT` when it is used up; a second line shows what would remain if the *unconfirmed* outages counted in full |
| **Drills** | the restore-drill reminder: when the last verified drill was and `⚠ DRILL OVERDUE` when it is past its `drill_interval`. A reminder only: it is not part of the budget's figures |
| **Charged** | the outages that count: incident, detection time, status, duration and `ticket <ref>` when the approval carried one |
| **Unconfirmed** | outages that are *not* charged because their real downtime is unknown, each with the reason |
| **Not charged** | degraded incidents, incidents with no availability impact and incidents with no declared impact, counted and summed |

```
Availability budget: prod-orders
  Window   30d [objective], as of 2026-11-20 18:50 UTC
  Budget   43m (99.9% over 30d)
  Spent    1m 41s in 1 outage incident(s), 4% of the budget
  Left     41m 19s
  Drills   last verified drill 4h ago (limit 90 days)

Charged (outages that count against the budget)
  plr_f0e646c3   2026-11-20 18:38  resolved               1m 41s  ticket CUT-3

Duration is from detection to recovery: each incident runs from the start of its entry playbook run to the end of its last run, …
```

(The figures are illustrative. The shape is what the command prints.)

Things to know:

- **Real incidents only.** A faulttest run never charges the ledger and a restore *drill* is not an incident: it never charges the budget either. See [RESTORE_OPS.md](RESTORE_OPS.md).
- **The duration is the whole incident**, from the start of its entry playbook run to the end of its last run, so it includes the time the gate waited for an approval. The restore estimate in the plan uses only the remediation hop; see [PITR.md](PITR.md).
- The budget model, the window and the unconfirmed rule are in [OBJECTIVES.md](OBJECTIVES.md); the reading of a budget at the gate is in [PITR.md](PITR.md).

### vault drills

```bash
faulttest vault drills                          # the recent drills, newest first
faulttest vault drills --target prod-orders     # one database's drills
faulttest vault drills drl_ab12cd34             # one drill in full
```

The restore drills recorded with `helpdesk-client --drill-record` (see [RESTORE_OPS.md](RESTORE_OPS.md)), read through `GET /api/v1/drills`. A drill is on record whatever its verdict (`verified`, `verified_with_warnings`, `refused`, `unverifiable`); only a verified one counts.

| Flag | Meaning |
|---|---|
| `--target KEY` | only this database's drills (an infrastructure key, a name or `host:port`). It is `--target` and not `--source` because `--source` is the harness's fault-catalog filter |
| `--status S` | only drills with this status |
| `--all` | include drills that a later record supersedes (a refusal put right); hidden by default |
| `--days N` | only drills from the last N days (0 for all) |
| `--limit N` | at most N drills (default 30) |

```
DRILL         WHEN      SOURCE <- CLONE                       METHOD     TOOK      SIZE       STATUS
drl_809b6b47  2h ago    pgbackrest-ubuntu-vm <- orders-clone  pgbackrest 3s        22.0 MiB   verified
drl_aad337d6  5h ago    pgbackrest-ubuntu-vm <- orders-clone  pgbackrest 3s        22.0 MiB   verified

2 drill(s).
A drill resets the reminder when verified. It also plans a restore only when it is a pgBackRest drill
of comparable size; see `helpdesk-client --pitr-plan` for what the plan rests on.
Open one with `faulttest vault drills <drill id>`.
```

(The table is abridged; column widths follow the longest key and status.) With a drill id the command prints that drill in full: each check and its result, the system identifiers that linked the two servers, the endpoints (never credentials), the digest of the infrastructure config at the time and, when a later record replaced it, which one.

A record is immutable. Re-verifying a drill is a new record that names the one it replaces (`supersedes`); recording the same restore twice is refused with HTTP 409 unless it does.

### vault learning

```bash
faulttest vault learning                               # which databases have a restore on record
faulttest vault learning prod-orders                   # a database: its recovery-estimate and recurrence loops
faulttest vault learning prod-orders --origin all      # ... counting fault-injection incidents too
faulttest vault learning --series pbs_connection_remediate   # a playbook: is its latest version better?
```

How exactly does aiHelpDesk help you learn from your incidents? The command answers it in three loops, each judged on enough data or not at all:   

* whether a database's restore plans are getting closer to what its restores take (the **recovery-estimate loop**)
* whether a failure that happened before is handled faster the next time (the **recurrence loop**) 
* whether a playbook is better in its latest version than in an earlier one (the **playbook loop**)  

All three come from what the Gateway already records; the command computes nothing beyond the comparison. A loop says *that* a number moved, not *why*. Beside a number that moved, the command lists [what changed, as recorded](#what-changed-and-the-optional-hypothesis) in the same window and, if you ask for it, adds a model's hypothesis, labelled as one.

#### The recovery-estimate loop

Is the number a restore is *planned with* getting any closer to what restores *actually take*?   

For each database aiHelpDesk lists each restore that ended as `resolved`, with the restore time its plan was made with, what that figure was taken from (the declared `rto`, the longest or p90 of past restores or of drills) and what the restore took, then the median error by basis and a verdict. It reads the `recovery_decision` events of the incidents the Gateway holds (the same ones `vault incidents` prints as [PLAN VS ACTUAL](PITR.md#plan-vs-actual)) and computes nothing of its own beyond the comparison. `<database>` is an infrastructure key.

| Flag | Meaning |
|---|---|
| `--origin` | `real` (default), `faulttest` or `all`. Fault-injection restores never count toward the estimate itself, so the default shows what the estimate actually learns from |
| `--limit N` | how many of the most recent incidents to look through, 1 to 200 (default 200; the incident list returns no more in a page). With a database it is that database's incidents; the command says when the page was full and older restores are not included |

Without a database the command lists those with a restore on record, from one list of incidents with their runs: the count of restore runs that ended resolved and the date of the latest, per database. A count says a restore happened, not that its plan was recorded; the per-database view shows that. An incident whose database could not be resolved is listed under "(database not resolved)": its restores cannot be counted in any database's loop, which is the first thing to look at when a database you restored shows no data. A database is matched by its infrastructure key, as recorded on the incident.

```
Recovery-estimate loop: prod-orders
  4 restore(s) with a plan and a resolved outcome (real incidents)

   1  2026-11-20 01:41  planned 30m 00s  (declared rto)            took 37s       29m 23s shorter than planned
   2  2026-11-21 09:12  planned 3s       (longest drill)           took 35s       32s longer than planned
   3  2026-11-23 14:03  planned 41s      (longest past restore)    took 41s       as planned
   4  2026-11-25 10:30  planned 41s      (longest past restore)    took 39s       2s shorter than planned

  Median error by what the plan rested on (as a share of the time the restore took):
    declared rto             4765%  (1 restore(s))
    longest drill            91%  (1 restore(s))
    longest past restore     3%  (2 restore(s))

  Not enough restores to say whether the estimate is improving: it takes 6 with a plan and an outcome, there are 4.
```

(The example is illustrative, not from a run.) The verdict compares the median error of the earlier half of the restores with the later half and says **improving**, **flat** or **worse**. It makes no claim with fewer than six restores and a change of under a quarter either way is called flat: with this few restores it is noise. Only a point-in-time restore records the plan this loop compares, so a restore to the latest backup does not appear in it.

#### The recurrence loop

Is a failure that happened before handled faster the next time?   
The recurrence loop is meant to answer this. The data is shown under a database and takes the resolved incidents of the database and groups them by the root-cause class they were attributed to, then sets the first of each class against the median of the later ones. The time compared is the **work time**: what the runs took, summed, without the waits for a person between them, because that is what a better playbook can change. The wall time (detection to resolution) is shown beside it. An occurrence that led to producing a playbook draft says "draft captured": the memory was written down. Each occurrence names its entry run (`plr_...`), the id `vault incidents` takes, so any row can be opened.

A class needs three occurrences (the first and two more) before the loop says **faster**, **same** or **slower**, with the same one-quarter rule as above. With one or two it shows the numbers and says so. An incident with no root-cause class or one the classifier could not name, cannot be grouped and is counted apart; [PLAYBOOK_OPS.md §3.1](PLAYBOOK_OPS.md#31-root-cause-attribution) says when that happens and what to do about it. A faster repeat is not shown to be the work of one playbook change: it can also be a different target or a warmer system.

```
Recurrence loop: faulttest-db-local
  117 resolved incident(s) in 14 failure class(es) (all incidents)

  FAILURE CLASS                      SEEN       FIRST  LATER (MEDIAN)  VERDICT
  autovacuum-not-running               10         52s             58s  same
  bloat-exceeds-threshold               7         51s          1m 16s  slower
  connection-pool-saturation            4      1m 08s          1m 32s  slower
  idle-connection-accumulation         47      1m 19s          1m 30s  same
  long-running-transaction             18         59s             57s  same
  ...

  bloat-exceeds-threshold
     1  2026-11-02 10:14  plr_1c93a0b2   worked 51s        wall 2m 21s     [faulttest]
     2  2026-11-03 09:40  plr_5e07d1c4   worked 1m 04s     wall 2m 40s     draft captured  [faulttest]
     ...
```

(The table is from our own lab, from fault-injection incidents with `--origin all`; the per-occurrence rows are abbreviated and their ids illustrative.) Read it as it is: in this data **no class got faster**, nine are the same and two are slower. That is a result and the command prints it. The time compared is mostly how fast the model and the tools answered that day, which is a poor measure of what a playbook can change; a metric on steps and escalations is a better fit and is on the list.

#### The playbook loop

How good is that playbook really?  

That's the question that the playbook loop attempts to answer. It requires a `--series <series-id>` input parameter, but in contrast to [`vault versions`](VAULT.md#vault-versions), it presents the per-version stats judged between the **first and the last version that has at least five runs**: success (resolved plus transitioned), steps, run time and, when each side has five evaluations, the diagnosis and remediation scores.   

A success rate or score that moved by ten points or a step count or time by a fifth, has changed. Changed how? The verdict is set to **improving** when something got better and nothing got worse, **worse** the other way round, **mixed** when both happened and **flat** otherwise.   

Versions are put in release order ("1.10" after "1.2"). With fewer than two versions of enough runs, aiHelpDesk makes no claim. Most of a version's runs are fault-injection runs and the output says so. The verdict is followed by what it rests on ("Better: success. Same: steps, run time."), because a verdict that rests on one rate while the steps and the time did not move says less than one that moved all three.   

Every run of a version counts, including ones that failed for a reason outside the playbook (a broken fault, an unreachable database), so a version's figures are only as clean as its runs. A rate or an average reads the same in `vault versions`, `vault list`, `vault judge-accuracy` and here: rounded to the nearest, never truncated.

```
Playbook loop: pbs_connection_remediate

  VERSION     RUNS   SUCCESS  AVG STEPS   AVG TIME
  1.2           12       58%        8.1        59s  ← baseline
  1.3            3       67%        7.0        51s  (under 5 runs, not judged)
  1.4 *         10       90%        4.2        30s  ← latest judged
  * = the active version   SUCCESS = resolved + transitioned

  1.2 (12 runs) against 1.4 (10 runs):
    success               58% → 90%     better
    steps                 8.1 → 4.2     better
    run time              59s → 30s     better

  Improving.
  Better: success, steps, run time.
  ...
```

(Illustrative, not from a run.) Version 1.3 has fewer than five runs, so it is shown and not judged: the verdict compares 1.2 with 1.4. `vault playbook-compare` is the cleaner comparison, on certification batches that inject the same fault each time.

#### What changed and the optional hypothesis

A number that moved raises the question *why*. Two sections follow it and they are kept apart on purpose: one is a record and the other is a guess.

```bash
faulttest vault learning --series pbs_connection_remediate                 # the recorded changes, when the verdict moved
faulttest vault learning --series pbs_connection_remediate --hypothesize   # ... and a model's labelled hypothesis
faulttest vault learning prod-orders --hypothesize                         # the same, for each failure class that got faster or slower
```

**What changed, as recorded**   
Printed whenever a verdict is **improving**, **worse** or **mixed** (playbook loop) or **faster** or **slower** (recurrence loop) and not for a number that did not move. It is read from the vault and involves no model:

* For the playbook loop: each version stored after the baseline up to the latest judged one, with what its text changed against the version before it (lines of guidance added and removed, symptoms, escalation conditions, operational fields), the site notes it was built with and the judge's verdict.
* For the recurrence loop: the versions of the playbook series the runs used that were stored between the first and the last occurrence and the site notes of those series confirmed, retired or redacted in that window.

Every line carries the id it can be checked against. **None is shown to be the cause** and the section says so. It also lists what it cannot see: the runs do not record the model or the agent build that ran them and a version is listed by when it was stored and not when it went live. "No change on record in this window" therefore does not mean nothing changed.

Each run does record the version of its series it started with. For a recurrence that is what separates a version that *could* have mattered from one that did not: a version stored in the window is marked `used by plr_...` when a run of the class started with it and `no run of this class used it` when none did and the class moving from one version to another between two occurrences is listed as the change it is. Runs from before the version was recorded, if any, are said to have recorded none: they are a gap, not an absence.

Under the playbook loop above the section reads (illustrative):

```
  What changed, as recorded (pbs_connection_remediate, 1.2 → 1.4)
    2026-11-20 09:14  1.3 stored (source system, judge APPROVE by claude-haiku-4-5): guidance: +2 −0 lines (against 1.2)
    2026-11-24 15:02  1.4 stored (source system, judge APPROVE by claude-haiku-4-5): guidance: +1 −0 lines (against 1.3)
    2026-11-24 15:02  1.4 was built with site note note_71a36eb5: "ldgr_sync is the nightly ledger loader ..."
  These are changes the vault has on record, listed where a number moved. None is shown to be
  the cause. Not on record, so not listed:
    - the model and the agent build behind each run: runs do not record them, so a change of either would not show here
    - when a version went live: versions are listed by when they were stored
    - the state, size and load of the target database at each run
```

and under a recurrence class that got slower (illustrative):

```
  bloat-exceeds-threshold: slower

  What changed, as recorded (bloat-exceeds-threshold, 2026-11-02 10:14 → 2026-11-19 16:30)
    No change on record in this window.
  These are changes the vault has on record, listed where a number moved. None is shown to be
  the cause. Not on record, so not listed:
    - the model and the agent build behind each run: runs do not record them, so a change of either would not show here
    ...
```

Here the empty list is itself the finding: a number moved and the vault has nothing to point at, so the difference is more likely the target, the model or the load than a playbook.

**Hypothesis (`--hypothesize`)**   
Off by default. A model is given the loop's own text, the recorded changes and the ids it may cite and offers at most three possibilities under a fixed label: *Hypothesis, not a finding: a model's reading of the changes above. It does not affect the verdict.* Each one is held to rules the code enforces, not only the prompt:

* it must **cite** what it rests on and every cited id must be in the recorded changes or the listed runs; one that cites nothing or cites an id that does not exist, is discarded and the output says how many were;
* it must name a **test**, what would show it right or wrong (typically `vault playbook-compare` of one version against another on the same fault);
* it never feeds the verdict or the figures.

A failed model call or an answer that was not usable, is printed in the section and never fails the report. The model is chosen with `--judge-model`, `--judge-vendor` and `--judge-api-key`, as for `vault diff --judge`. The same two sections are what [`vault postmortem`](#vault-postmortem) reads.

With `--hypothesize`, the section follows the recorded changes (illustrative):

```
  Hypothesis, not a finding: a model's reading of the changes above. It does not affect the verdict.
  Model: claude-haiku-4-5
    1. The rule added in 1.4 for ldgr_sync may have cut the number of sessions the agent tries to terminate,
       which could explain fewer steps.
       Rests on: note_71a36eb5, pb_5d2e91
       To test:  faulttest vault playbook-compare pbs_connection_remediate (1.2 against 1.4 on the same fault)
    1 proposed hypothesis(es) were discarded for citing nothing recorded or naming no test.
```

The discarded line matters as much as the kept one: a model that proposes a cause with no recorded evidence under it is shown to have done so, instead of being quietly trusted or quietly ignored.

### vault postmortem

```
faulttest vault postmortem <run-id> [--save report.md] [--file-notes | --lesson "..." [--series pbs_...]] --operator WHO [--hypothesize]
faulttest vault postmortem close <run-id> --kind policy|accepted --reason "..." --operator WHO [--owner WHO] [--ref TICKET]
faulttest vault postmortem list [--origin real|faulttest|all] [--since DATE] [--database KEY] [--open] [--all] [--limit N]
```

`vault postmortem` assembles an incident's postmortem from what was recorded, so that nobody writes it from scratch and a person reviews it and adds what only a person knows. The run is the incident's entry run (`plr_...`), as [`vault incidents`](#vault-incidents) lists it. The report involves **no model** except an optional, labelled hypothesis and it is not stored: asked twice on the same record it says the same thing.

What turns the report into part of [institutional memory that compounds](CUSTOMER_MATURITY_MODEL.md#level-6-on-both-tracks-four-things-institutional-memory-can-do) is the loop around it: a breach of an objective becomes a lesson in a person's own words or a recorded decision with a name and a reason and a worklist shows which breached restores nobody has followed up. **That, with the diagram, the breach rule, the states and the limits, is in [POSTMORTEM.md](POSTMORTEM.md).**

| Command | What it does |
|---|---|
| `vault postmortem <run>` | The report: summary, timeline, diagnosis with its verification flags, the recovery against its objectives, what changed since the class was last seen, how it compares with earlier occurrences and the follow-ups it proposes. `--save` writes it as markdown; `--hypothesize` adds a model's labelled hypothesis, but only when something changed or the class got faster or slower |
| `... --lesson "..." [--series]` | Files what a person now knows, in their own words, as one proposed [site note](#vault-note) on the run (with the generated follow-ups beside it as separate notes). Any incident, with or without a breach |
| `... --file-notes` | Files only the generated follow-ups, one proposed note per recorded breach, on the series that carried out the recovery |
| `vault postmortem close <run> --kind policy\|accepted --reason "..."` | Records a decision that is not a lesson (a policy or objective was changed instead or nothing will be done and why), by a named person, as a hash-covered audit event |
| `vault postmortem list` | The worklist: for each restore incident, whether it has no follow-up, a proposed note, a closure, a confirmed note or a version built from one. Stores nothing; a record it cannot read is `unknown`, never "no follow-up" |

A breach is one of three recorded comparisons: acknowledged at the gate, the incident longer than the rto or the recovery hop longer than its plan. The two durations are not interchangeable (the hop alone is set against the plan and the incident length, which includes the wait for approval, against the rto). See [here](POSTMORTEM.md#4-what-counts-as-a-breach) for what counts as a breach, [here](POSTMORTEM.md#2-what-it-is-for) for what a postmortem is for and check out an example of a report is at the end of [its worklist section](POSTMORTEM.md#7-the-worklist).

### vault capture

```
faulttest vault capture <run-id> [--not-reproducible "why"] [--criterion "..."]... [--dry-run] [--catalog file.yaml]... --operator WHO
faulttest vault capture list [--status proposed|approved|rejected|no_match|not_reproducible] [--based-on FAULT]
faulttest vault capture show <cf_id>
faulttest vault capture fidelity <cf_id> [<replay-run>] [--clone-conn <connection string>]
faulttest vault capture fidelity-clone <cf_id> [--clone-conn <connection string>]
faulttest vault capture fidelity-scenario <cf_id> <replay-run>
faulttest vault capture approve <cf_id> [--note "..."] [--criterion "..."]... --operator WHO     # a dba_lead, with an identity provider enforcing
faulttest vault capture reject  <cf_id> --note "why" --operator WHO
faulttest vault capture export  <cf_id> [--out file.yaml] [--catalog file.yaml]...
```

A run (`plr_...`) is proposed; the four words are subcommands on the captures on record. `captures` is an alias, as `notes` is for `note`.

`vault capture <run>` turns a **real incident into a proposed fault**, so that a customer can later replay the failure on a verified clone against a new playbook version. It **runs nothing and writes no script**. It points at the catalog fault whose shape the incident had and says what the record shows about it, so the code that would run is code that was already reviewed. The run is the incident's entry run (`plr_...`); `--dry-run` shows what would be proposed and sends nothing.

**How the fault is chosen**   
A catalog fault names the playbook series that diagnoses it (`diagnosis_playbook_series_id`) and that series is the key: the faults whose series is the one that handled the incident are the candidates.
- **`series+class`**: the incident's root-cause class is also the class the fault's latest [cert](#vault-certify) says it produces. The strongest match.
- **`series`**: the fault has no class on record or the incident has none, so only the series could be compared. The output says so. Neither is rare:
  - *A fault has a class only once a cert says one.* A cert comes from `vault certify` (or a certification run) with a classifier model configured; a fault never certified, certified with no classifier or whose runs the classifier could not map (`UNKNOWN`) has none and the newest cert decides. Certs of one moment that disagree or where one could not tell, give no class rather than the class of whichever was listed first.
  - *An incident has a class only when the gateway could classify it:* it needs a planner model, an entry playbook that declares `root_cause_classes` and a run that ended concluding something. A custom playbook with no taxonomy, an unresolved run, an `UNKNOWN` result or an incident that predates classification has none. See [root-cause attribution](PLAYBOOK_OPS.md#31-root-cause-attribution) and its troubleshooting table.
  - A class is always from the **entry** playbook's own list, even when a later hop of the chain set it and a fault's certified class is from its own series' list: they are only comparable when the fault's series is the entry series.
- **`chain`**: the fault's diagnosis playbook is a **later hop** of the incident's chain, not the entry (an escalation or a transition into another triage). The weakest match, since the incident's class is from the entry playbook's list and cannot be set against the fault's.
- **Ruled out**: a fault certified to produce a *different* class than the incident had; for a point-in-time recovery, a fault that restores to a different kind of target than the record shows (a fault that restores to an LSN cannot replay an incident recovered to a time); and a fault whose **remediation** never ran (below). A ruled-out fault is listed with why and never chosen.

**How a chain is read**   
The entry playbook is not always the one that found the failure, so the match looks at the whole chain.
- *The order of preference* is `series+class`, then `series`, then `chain`, with a ruled-out fault last. A hand-off entry (one that front-loads facts and escalates at once, as the data-loss triage does by design) still finds **its own** faults first: that is not a wrong triage.
- *A wrong entry triage is caught by what remediated the incident.* A fault that declares the playbook that remediates it is ruled out when the incident reached a remediation run and that playbook is nowhere in its chain. A connection-triage fault declares the connection remediation; an incident that went from connection triage to point-in-time triage and was remediated by the point-in-time remediation never ran it, so the connection faults are ruled out and a chain-basis fault of the later hop is proposed. A fault that declares no remediation playbook (the point-in-time family does not) says nothing and neither does an incident that **never reached a remediation run**: what fixed it is not on record, so nothing can be ruled out, the entry's faults stand and the output says the cross-check could not be made.
- *The path is shown* (`Path: entry → later → remediation`) whenever the incident passed through more than one playbook, so a reviewer sees "entry triage was X, resolved by Y".
- *A person's verdict is carried.* When an operator marked the triage or the remediation of the incident **wrong**, the capture says so beside the match.

Several faults can match equally: the built-in dropped-table fault has variants for a local container, Kubernetes and a VM and the incident record does not say where the database ran. One is taken (the first by id) and the others are listed and the note says the reviewer chooses.

**What the capture holds**   
(and nothing more) The incident, entry run, series, database key, class and origin; the matched fault, how it matched and that fault's `impact` class (`runtime`, `config`, `data` or `host`: whether a replay needs a verified clone); the recovery target the record shows, when there is one; quoted evidence; and for every run of the incident the model and agent build that ran it ([run usage](API.md#get-apiv1fleetplaybook-runsrunidusage)), as provenance: what handled the original incident. (A replay's *own* runs are what must name their model, the same for both versions; the original's hops do not gate it.) It holds no connection string or credential and the store refuses a capture that does.

**The incident's bundle and draft are pointers**   
A capture records the incident's `bundle_path` and `draft_playbook_id` when the incident has them and shows them as `Diagnostic bundle:` and `Playbook draft from this incident:`. They are pointers only. The bundle is a tarball on the incident agent's host and its text (active connections, locks) can hold query text, so nothing from inside it enters a capture and `vault capture` never reads the file. With no bundle the capture says **none taken: the source's own facts (version, size, settings) are not on record**. Set `HELPDESK_AUTO_INCIDENT_BUNDLE=true` on the gateway to have one taken when an incident is diagnosed. One requested later shows the recovered state, not the failing one. The draft is the candidate version a replay would set against the active one. Recording it does not choose it: the replay's own grant names what runs.

**All three dimensions: `vault capture fidelity <cf_id> [<replay-run>]`**   
Is a replay of this capture worth believing? Three questions, each with its own check and its own limits: the **clone** (is the database like the original), the **environment** (is what it runs on like the original; not read yet, so it is stated as *not on record*) and the **scenario** (did the replay play out like the original; it needs the replay's entry run and without one it says *pending a replay*). The command prints one status line per dimension, then one flag only for the two cases that make a result meaningless, a **void scenario** and a **different major version** and then each dimension's detail. There is **no combined score**, since one grade would hide which dimension is weak and it **never allows or refuses a replay**: only the license does that. A dimension that cannot be read is said so and the others still show. `fidelity-clone` and `fidelity-scenario` run one dimension. The page that ties the whole process together is [REPLAY.md](REPLAY.md).

**The clone: `vault capture fidelity-clone <cf_id>`**   
A read-only report of what is on record about the clone, never a verdict that it is "close enough".   

It reads the capture's database, the **counted** restore drills of that database (a drill that did not verify is not shown as a clone, only counted) and the exercises on its system. For each verified clone it shows the drill, the endpoint, when it was verified and how long ago, whether its system id matches the source's, what was restored, how long that took and who timed it and the **runs since the drill that change what they run on** (data, configuration or host faults under that drill). A clone such a run used is "as they left it, not as the drill verified it". A target tagged `lab` is shown as a fixture, not a customer's clone and a runtime fault is shown as needing no clone. With no counted drill it says so, since the license refuses a fault that changes data there. It always ends with what is **not on record**: the source's size now, its hardware, load and configuration and how closely the clone's data matches today. A failed read of the exercises is said, not hidden.

**Database facts (`--clone-conn`)**   
Given a connection string for the clone (`--clone-conn` or `HELPDESK_CLONE_CONN`; it is used for read-only queries and is never shown, stored or left in an error), the report also reads the clone with **the same query** the incident agent ran on the source when the incident's bundle was taken ([INCIDENTS.md](INCIDENTS.md#source-facts)) and sets them side by side: the PostgreSQL version (a different **major** version is the only decisive difference: "not the same failure"), the data size as a ratio and each allowlisted setting and the extensions, with both values where they differ. Whether the connection is a clone at all is **the license's to say, not the report's**: it asks the connection for its system id, reads the drills of that system and runs the license's own drill check (`faultlib.MatchLicense`, the function the injector calls before it injects), then prints the answer, "would be licensed under drill D" or "would be refused: why". So the report and the license cannot disagree and the source itself, which answers with the same system id as its clones, is refused as it would be at injection. A connection with a different system id than the source's drills recorded is shouted. The report does not read `infrastructure.json`, so it cannot see a `lab` tag: a test database is exempt from the license, which it says. Nothing is read as "close enough"; with no facts on the incident (no bundle was taken with a database connection) or no connection given, it says why and compares nothing. The host's CPU, memory, disk and container limits are not part of this; they are listed as not on record.

**The scenario: `vault capture fidelity-scenario <cf_id> <replay-run>`**   
Before a replay's result is read as better or worse than anything, this says whether the replay reproduced the original's scenario. The replay is named by its entry run (a replay is a different run from the one the capture was made from and that one is refused). Both incidents are read from the record the same way and five things are compared:

| Compared | If it differs |
|---|---|
| The playbooks it went through (entry, later hops, remediation) | **void**: a different incident |
| The class (kind of failure) | **void** |
| The restore it went ahead with and the kind of target (time or LSN) | **void** |
| The objectives in the way (kind and objective, not the figures) | close |
| Whether the diagnosis rests on a verified quote (the wording is never compared: a model words it differently each time) | close |

The verdict is **SAME**, **CLOSE** or **NOT THE SAME: the result is void**. A dimension one side did not record is "not comparable": it is never read as a match, so the best verdict then is CLOSE. A void replay says "do not read this result as better or worse than anything". The model and the origin of each incident are shown as context, not compared, since a different model is a different cause for a difference, not a different scenario. It compares what happened, not how well: a faster restore or a better diagnosis is not read here as a result. That comparison, A against B on the clone, is a separate report.

**What a replay is judged by is fixed at the proposal**   
A capture carries its **success criteria**, chosen from the record before any replay runs, so that "better" is not decided after the result is seen. A proposal carries at least one and they come from three places:
- *the matched fault's own checks* (`[fault]`): the diagnosis it expects, the check its own run uses to see the database recovered (`verify_sql` or a note that it uses a `verify_exec` script, which is never copied) and, when it has one, what the recovery must not destroy;
- *what the original incident missed* (`[incident]`): an objective acknowledged at the gate, an incident that ran past its rto, a recovery hop longer than its plan, as the postmortem finds them. **Not for an incident a test run made**: a test database's objectives are set tight on purpose so that the gate has something to acknowledge and its approver is the harness, so what such a run "missed" is the harness's own setting and is left out, with a note;
- *what a person says* (`[person]`): `--criterion "text"` or `"state: text"` / `"diagnosis: text"` to say which kind. An approval may add more the same way, in the same step as the decision and the approval's event carries the whole list.

Nothing edits or removes a criterion once it is on the capture. If the matched fault names nothing to judge by and the incident missed nothing, the capture is refused until you say what with `--criterion` (or declare the failure not reproducible). A restore cannot be sped up by the agent, so whether a criterion such as "within the plan" applies to a particular replay is for the replay report to say; the capture only records what happened.

**Evidence is verified evidence only**   
A diagnosis quote the verification layers flagged as not found in any tool output is left out, as is any quote that looks like a connection string or a credential and each omission is said. At most 12 quotes of 400 characters.

**Other outcomes are kept, not dropped**   
With no catalog fault that fits, the capture is `no_match` with the reason (and the faults that were ruled out). `--not-reproducible "reason"` is *your* statement that the failure cannot be reproduced (a host that lost power, a network, a provider): it is recorded with your reason, never derived and never counted as a pass.

**Who may do what**   
Anyone who can read incidents may propose one and the name on it is the person the gateway verified (marked `UNVERIFIED` when no identity provider is enforcing). `approve` and `reject` take the `dba_lead` role *and* a verified identity: with the default `none` provider they are refused, since the name on the decision would be the caller's own word. A rejection needs a reason and frees the incident to be captured again; an incident that already has a capture that was not rejected cannot be captured twice. See [the API](API.md#captured-faults).

**What a capture does not do (the limits)**
- **It reproduces the catalog's version of the failure, not the customer's.** A catalog fault is fully scripted and has no parameters to fill in (the container, the table and the settings are in its script), so a replay of a capture recreates the *shape* the fault has, not your table or your setting. The only thing a capture adds is the timing the record shows (a recovery target).
- **Only incidents aiHelpDesk handled can be captured.** An incident has an entry run only if aiHelpDesk ran; one handled entirely outside it has none and no class either.
- **One fault per capture.** An incident with two causes is not expressed; the catalog's compound faults are the nearest thing.
- **Six faults can never be matched** because they name no diagnosis series: `db-not-exist`, `db-terminate-direct-command`, `db-config-bad-param`, `db-wal-disk-full`, `compound-db-pod-crash`, `compound-db-no-endpoints`.
- **The clone licence is about databases.** A replay of a capture needs a verified clone of a Postgres instance; nothing defines a verified clone of a Kubernetes namespace or a VM, so the Kubernetes and host faults have no replay story yet.
- **Matching can still be wrong.** [How a chain is read](#vault-capture) catches a wrong entry triage when the incident reached a remediation run and the fault declares one; with no remediation run or for faults that declare none, it cannot. A person approves every capture before anything uses it and sees the path and the other faults considered.

**Exporting an approved capture**   
`vault capture export <cf_id>` writes it as a catalog file for [`faulttest run --catalog`](FAULTTEST.md#a-fault-made-from-a-real-incident-captured), with its **own fault id** (`captured-cf_…`).
- *Why its own id.* Certs and every other result are keyed by fault id; a replay that ran under the catalog fault's id would write into that fault's history and mix with it.
- *What is exported* is a copy of the catalog fault the capture is based on, with a name and description that say where it came from and a `captured:` block holding the provenance (who approved it, the audit event of the approval) and the criteria. Only an **approved** capture is exported: a proposal says who has to decide it first and a rejected, `no_match` or `not_reproducible` one has nothing to run.
- *Nothing about how it runs changes.* Its inject and teardown scripts, recovery check and prompt are the original's byte for byte and the export **checks that before it writes anything** by reading the file back against the original: a copy that differs (a quote, a template, a list lost in the YAML) is refused with nothing written, since these run against infrastructure.
- *The incident's timing is recorded, not applied.* The catalog fault is fully scripted and sets its own recovery target, so the exported copy reproduces the catalog's version of the failure; the target the record showed is in `captured:` for the reader.
- *Output.* The catalog goes to the standard output (the gateway banner goes to the standard error so that it can be piped or saved as it is) or, with `--out`, to a new file; an existing file is never overwritten, since a catalog file may be yours. `--catalog` supplies the base fault when it is in your own catalog and not the built-in one.
- *Once it is in your catalog,* a new capture of the same shape is matched to the **original** in preference to the copy and the copy is listed beside it.

A capture of an incident that a test run made (origin `faulttest`) is allowed and says so: it is how the matching is checked against the faults that produced those incidents.

### vault chain

```
faulttest vault chain [status] --audit-url URL [--api-key KEY]
faulttest vault chain acknowledge --reason "..." --operator WHO --audit-url URL [--api-key KEY]
```

The audit trail is a hash chain and `vault chain` says whether it still verifies and, when it does not, **what kind of wrong it is**. It talks to `auditd` directly (`--audit-url`), not through the gateway and `status` exits `1` when something unexplained is wrong, so a script can use it.

| State | Meaning |
|---|---|
| `valid` | every link and every hash holds |
| `valid_with_explained_forks` | the chain forked and an administrator acknowledged every fork; nothing else is wrong |
| `fork` | two writers appended from the same tip. **Every event is present and every hash is valid: this is not tampering** |
| `broken` | a link is missing or a hash does not match, which is what an altered or removed event looks like. **A checkpoint cannot explain it** |

`acknowledge` accepts every fork nobody has accepted, in the name given with `--operator` and with `--reason`: one `chain_checkpoint` event is appended to the chain and nothing already recorded is changed. It takes the `admin` role and asking twice does nothing the second time. It cannot excuse a broken link and it does not stop a cause that is still running: find the second writer. [AUDIT.md §10](AUDIT.md#10-chain-verification) explains forks and checkpoints and [MULTI_INSTANCE.md](MULTI_INSTANCE.md) how to run more than one `auditd` without forking the chain in the first place.

### vault journey

```bash
# List recent journeys (default: last 24h, up to 20)
faulttest vault journey \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY

# Filter to incident-linked journeys only
faulttest vault journey --incident \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY

# Filter by category or outcome
faulttest vault journey --category database --outcome resolved \
  --since 7d --limit 50 \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY

# Drill into a specific trace
faulttest vault journey tr_9a4f2b1e \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY

# Drill in with reasoning interleaved (requires an incident-linked journey)
faulttest vault journey tr_9a4f2b1e --detail \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

`vault journey` is the audit-trail complement to `vault incidents`. Where `vault incidents` shows WHY the agent reached a conclusion (the incident narrative — hypotheses, confidence, evidence), `vault journey` shows WHAT the agent actually did (tool calls, delegations, policy decisions, blast-radius approvals).

**List mode** (no positional argument) shows a table of recent journeys:

```
Recent journeys — 8 entries (last 24h)

TRACE ID              STARTED           DUR     AGENT         OUTCOME       INCIDENT        TOOLS
────────────────────────────────────────────────────────────────────────────────────────────────────────────────
tr_9a4f2b1e           2026-06-27 14:30   4.2s   database      resolved      plr_a3f7c1b2    get_session_info, kill_idle...
tr_c8d3e7f2           2026-06-27 14:33  12.1s   database      resolved      plr_a3f7c1b2    get_blocking_queries, termi...
tr_e1f4a8c3           2026-06-26 09:15   3.8s   kubernetes    resolved      –               describe_pod, get_pod_logs
tr_b7d2f9e1           2026-06-25 22:44   2.1s   database      denied        –               get_session_info
```

| Column | Description |
|--------|-------------|
| `TRACE ID` | Journey trace ID; pass to `vault journey <trace_id>` for detail |
| `DUR` | Wall-clock duration from first to last event |
| `AGENT` | Agent category (`database`, `kubernetes`, `host`) |
| `OUTCOME` | Highest-priority outcome across all events in the trace |
| `INCIDENT` | `plr_*` run ID when this journey is linked to an incident run; `–` for ad-hoc sessions |
| `TOOLS` | Tool names called, truncated to fit; see detail mode for the full list |

A `!` suffix on a TOOLS entry (or anywhere on the row) means `has_mismatch=true` — the agent reported success but no matching tool execution appears in the audit trail. See [§8 in JOURNEYS.md](JOURNEYS.md#8-unverified-claims-and-llm-fabrication-detection).

**Flags:**

| Flag | Default | Description |
|------|---------|-------------|
| `--limit N` | 20 | Maximum number of journeys to show |
| `--since duration` | `24h` | Show journeys from the last duration; supports `7d` notation |
| `--category` | (all) | Filter by `database`, `kubernetes` or `host` |
| `--outcome` | (all) | Filter by outcome: `resolved`, `abandoned`, `denied`, `error`, etc. |
| `--incident` | false | Show only journeys that are linked to an incident run (`incident_run_id` non-empty) |
| `--detail` | false | Interleave agent reasoning with tool calls in the EXECUTION TRACE section (see below); requires the journey to be incident-linked |

**Detail mode** (positional `<trace_id>` argument) shows the full journey:

```
JOURNEY  tr_9a4f2b1e
──────────────────────────────────────────────────────────────────────────
  Started:           2026-06-27 14:30:12 UTC
  Ended:             2026-06-27 14:30:16 UTC
  Duration:          4.2s
  Agent:             postgres_database_agent
  Category:          database
  Origin:            agent
  Outcome:           resolved
  Events:            7

QUERY
──────────────────────────────────────────────────────────────────────────
  Connection pool saturation — 108/100 connections, 96 idle

DELEGATIONS
──────────────────────────────────────────────────────────────────────────
  1. Diagnose connection pool saturation
     tools: get_session_info, get_db_info

TOOLS USED
──────────────────────────────────────────────────────────────────────────
  • get_db_info
  • get_session_info
  • terminate_idle_connections

INCIDENT LINK
──────────────────────────────────────────────────────────────────────────
  Run ID:            plr_a3f7c1b2

  → vault incidents plr_a3f7c1b2
```

The INCIDENT LINK section appears when the journey's `trace_id` is associated with a playbook run. Use the navigation hint (`→ vault incidents <plr_>`) to jump to the incident narrative for the WHY behind these tool calls.

When the journey's outcome is `verified_warning`, `verified_failed` or `escalation_required` — the Layer 1 post-mutation re-verification outcomes [JOURNEYS.md](JOURNEYS.md) documents — a `Verification:` line appears next to `Retries:` in the header block, tagged with [FABRICATION_DETECTION.md's Layer 1](FABRICATION_DETECTION.md#layer-1--intra-agent-post-mutation-verification):

```
  Retries:           1
  Verification:      ⚠ [Layer 1] post-action re-verification did not confirm the change stuck
```

This is Layer 1's only dedicated rendering anywhere in `vault` — previously visible only indirectly via the generic `Outcome:` string above it.

#### `--detail`: reasoning interleaved with tool calls

Pass `--detail` on any incident-linked journey to replace the flat TOOLS USED list with an EXECUTION TRACE that interleaves the agent's deliberation text with each tool call it produced:

```
faulttest vault journey tr_9a4f2b1e --detail \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

```
JOURNEY  tr_9a4f2b1e
──────────────────────────────────────────────────────────────────────────
  Started:           2026-06-27 14:30:12 UTC
  ...

EXECUTION TRACE
──────────────────────────────────────────────────────────────────────────
  "I need to check the current session distribution before deciding
   whether to terminate idle connections — get_db_info will give me
   the connection limit, get_session_info the breakdown."
  ► get_db_info                          [ok]
  ► get_session_info                     [ok]

  "108 connections are active, 96 of them idle. The limit is 100 and we
   are already over it. Safe to terminate idle sessions older than 5 min."
  ► terminate_idle_connections                [ok]

FINDINGS
──────────────────────────────────────────────────────────────────────────
  Root cause: connection pool saturation — 108 active connections exceeded
  the pg_max_connections limit of 100. 96 idle sessions were holding open
  connections without active queries.

  Recommended: terminate idle connections older than 5 minutes and review
  application connection pool max-size configuration.

INCIDENT LINK
──────────────────────────────────────────────────────────────────────────
  Run ID:            plr_a3f7c1b2

  → vault incidents plr_a3f7c1b2
```

Each reasoning block is the verbatim text the model emitted before deciding which tool to call next, stored as an `agent_reasoning` audit event by the `NewReasoningCallback` hook in the agent server. The block is displayed as a quoted paragraph; long lines are word-wrapped at 64 characters.

Tool calls are shown as `► name [ok]` or `► name [error]`. If a tool call has no preceding reasoning event in the audit trail — for example, because the agent batched multiple tools in a single turn without emitting intermediate text — a `(no preceding reasoning captured)` annotation appears on the next line.

**When `--detail` is not available:**

| Situation | Behaviour |
|-----------|-----------|
| Journey is not incident-linked (`INCIDENT` column is `–`) | Falls back to the flat TOOLS USED list; a note explains that `--detail` requires an incident run ID |
| Incident-linked with `diagnostic_report` set | Full EXECUTION TRACE + FINDINGS section |
| Incident-linked but no `diagnostic_report` | EXECUTION TRACE only; FINDINGS section omitted |
| Incident-linked but no `agent_reasoning` events in the run | EXECUTION TRACE section shows only the tool calls with `(no preceding reasoning captured)` on each |
| Gateway returns an error fetching events | A warning is printed and the flat TOOLS USED list is shown instead |

`--detail` fetches events from `GET /api/v1/fleet/playbook-runs/{runID}/events?types=agent_reasoning,tool_invoked,policy_decision,tool_execution&limit=500`. The Gateway endpoint requires `--gateway` and `--api-key` to be set. `agent_reasoning` events are only present for runs where the agent server was started with the reasoning callback enabled (the default for all aiHelpDesk agents since v0.19). `tool_invoked`/`policy_decision` are fetched for the TOOL CALL INTEGRITY table below; `printReasoningTrace` itself is still only ever handed the `agent_reasoning`/`tool_execution` subset, so EXECUTION TRACE's own rendering is unaffected by the wider fetch.

#### TOOL CALL INTEGRITY: declared vs. confirmed tool calls

Immediately below EXECUTION TRACE, `--detail` also prints a turn-by-turn table comparing the tool calls the model *declared* in its reasoning against what the audit trail shows actually reached `tool_invoked` → `policy_decision` → `tool_execution`. A "turn" is everything from one `agent_reasoning` event up to (but not including) the next — the same grouping EXECUTION TRACE itself uses; no `parent_id`/correlation-ID chain exists anywhere in the pipeline to group more precisely.

This exists because of a real, reproducible finding: `get_config_parameter` was observed as "narrated but unconfirmed" — declared by the model, never actually reaching `tool_execution` — on two of three deployment platforms during v0.29 verification. Diagnosing it required a manual `sqlite3` query against auditd's database to build exactly this table by hand. `--detail` now builds it automatically from the same `tool_invoked`/`policy_decision`/`tool_execution` events EXECUTION TRACE already fetches — no extra flag, no raw DB access needed:

```
TOOL CALL INTEGRITY (declared → invoked → policy-checked → executed) [Layer 2]
------------------------------------------------------------------------------------
  TURN DECLARED                                   INVOKED  POLICY EXECUTED  VERDICT
  1    get_db_info, get_session_info                    2       2       2  ✓
  2    get_config_parameter, get_replication_s...       1       1       1  ✗ [Layer 2] get_config_parameter never confirmed
```

| Column | Meaning |
|--------|---------|
| `TURN` | 1-indexed reasoning turn, in chronological order |
| `DECLARED` | Tool names from that turn's `agent_reasoning.tool_calls`, in order, duplicates preserved; truncated with `...` if too long to fit |
| `INVOKED` | Count of `tool_invoked` events observed in this turn |
| `POLICY` | Count of `policy_decision` events observed in this turn |
| `EXECUTED` | Count of `tool_execution` events observed in this turn |
| `VERDICT` | `✓` when every declared name is accounted for among this turn's `tool_execution` names; otherwise `✗ [Layer 2] <names> never confirmed`, naming exactly which declared tool(s) never executed |

The verdict is computed as a **multiset** difference (declared minus executed, respecting counts), not simple set membership — a tool declared three times with three matching executions is never flagged as missing just because the names repeat. It is diffed against `tool_execution` names specifically (not `tool_invoked`/`policy_decision`) because `tool_execution` has always carried a tool name, even on audit data recorded before this feature's `PolicyDecision.ToolName` field existed — so the VERDICT column works on old traces too, though `INVOKED`/`POLICY` are honest raw counts either way and can't be attributed to a specific declared name on pre-upgrade data.

The section is omitted entirely when there are no turns to show (no `agent_reasoning` event in the trace declared any tool calls) — no bare header prints with nothing under it.

### vault status

```bash
faulttest vault status [--since-days 30] [--target staging-db] [--fault db-lock-contention]
```

Shows overall pass rates across all runs in the history window, plus a per-fault score breakdown with keyword, tool, category, judge and remediation columns:

```
=== Vault Status — staging-db (last 30 days, 4 runs) ===

DATE         RUN ID               PASS RATE
--------------------------------------------------
2026-04-10   a1b2c3d4             80% (8/10)
2026-04-14   e5f6g7h8             90% (9/10)
2026-04-16   i9j0k1l2             90% (9/10)

=== Per-Fault Detail ===

db-lock-contention (Lock contention / deadlock)
  DATE         RUN       KWD    TOOLS  SCORE  CATEG  JUDGE  REMED  RESULT
  -------------------------------------------------------------------------
  2026-04-10   a1b2c3    90%    100%   88%    -      67%    -      PASS
  2026-04-14   e5f6g7    90%    100%   88%    -      67%    100%   PASS
  2026-04-16   i9j0k1    90%    100%   91%    -      100%   100%   PASS
```

### vault drift

```bash
faulttest vault drift [--since-days 90] [--target staging-db]
```

Compares pass rates between the first and second halves of the history window and flags faults whose pass rate dropped by more than 20 percentage points. Use this to catch quiet regressions before they become production incidents:

```
=== Vault Drift Analysis — all targets (last 90 days) ===

FAULT                            FIRST HALF   SECOND HALF  DRIFT
------------------------------------------------------------------------
db-lock-contention               100%         50%          -50%
db-replication-lag               75%          33%          -42%

(2 fault(s) suppressed — fewer than 3 runs per window half)
```

Faults with fewer than 3 runs in either the first or second half are suppressed from the table and counted in the footer. The floor matches `vault calibration`'s `INSUFFICIENT_DATA` threshold — below 3 samples, drift numbers are noise, not signal.

When drift is detected, run `faulttest inject` + `faulttest teardown` to reproduce the fault interactively and investigate what changed in the agent or environment.

### vault versions

```bash
faulttest vault versions <fault-id or series-id> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Shows per-version run stats for a playbook series: resolution rate, average step count, average recovery time and separate diagnosis / remediation scores. Accepts either a fault catalog ID (e.g. `db-lock-contention`) or a series ID (e.g. `pbs_lock_chain_triage`). Requires `--gateway`.

```
Version stats for pbs_cache_miss_remediate — 2 version(s)

VERSION     RUNS    SUCCESS%   AVG STEPS   AVG TIME    AVG DIAG   AVG REMED  APPROACH OK  JUDGE VERDICT
──────────────────────────────────────────────────────────────────────────────────────────────────────
1.0          5      60%        6.2         42s         72%        –          60%          –
  id=pb_a1b2c3d4  from=plr_0c58aa4f
1.1  *       3      100%       4.0         8s          91%        85%        100%         APPROVE
  id=pb_40729257  from=plr_1e2f3a4b  judge=claude-haiku-4-5-20251001

* = currently active   SUCCESS% = resolved + transitioned
id/from lines show playbook_id and the run that generated that version
```

The `id` and `from` lines appear under each version row and provide the playbook IDs needed for `vault diff <id1> <id2>` post-activation comparison, plus the originating run ID for provenance.

Data sources:

| Column | Source |
|--------|--------|
| `RUNS` / `TRANSITIONED` | `playbook_runs` table in auditd, grouped by `playbook_id`; transition = successful handoff to the next phase |
| `AVG STEPS` | Average number of steps recorded in `playbook_run_steps` per run |
| `AVG TIME` | Average wall-clock time between `started_at` and `completed_at` for completed runs |
| `AVG DIAG` | Average `diagnosis_score` from `run_evaluation`; `–` when no runs have eval data |
| `AVG REMED` | Average `remediation_score` for runs where remediation was executed (score > 0); `–` when no remediation runs |
| `APPROACH OK` | Fraction of runs where operators rated the remediation approach as appropriate; collected via post-incident feedback prompt; `–` when no feedback submitted |
| `JUDGE VERDICT` | Verdict recorded by `vault diff --judge` on this draft before activation; `–` when no judge review was run |

The `JUDGE VERDICT` column closes the accountability loop: once runs accumulate under an activated version, you can compare the judge's pre-activation prediction against the actual `SUCCESS%`.

The Gateway endpoint backing this command: `GET /api/v1/fleet/series/{seriesID}/version-stats`.

For the full explanation of what these metrics mean and how to read the trend across versions, see [VAULT_METRICS.md](VAULT_METRICS.md).

### vault calibration

```bash
# Fleet-wide calibration
faulttest vault calibration \
  --gateway https://gateway.internal \
  --api-key $HELPDESK_API_KEY

# Scoped to one series (or fault ID)
faulttest vault calibration db-lock-contention \
  --gateway https://gateway.internal \
  --api-key $HELPDESK_API_KEY
```

Shows how well the agent's self-reported confidence and LLM judge scores predict whether operators confirm the outcome was correct. Requires runs that have both evaluation data (`--gateway` flag during `faulttest run`) and operator feedback (at-gate or post-incident).

**Triage calibration** bands on `primary_confidence` — the agent's `CONFIDENCE:` value from its primary hypothesis line (`HYPOTHESIS_1: ... | CONFIDENCE: 0.92`). Runs where the agent did not emit a structured hypothesis are excluded from the confidence bands and counted separately as heuristic-only runs. At-gate feedback is preferred over post-incident for triage — it is captured before the operator knows whether remediation succeeded, eliminating outcome bias.

**Remediation calibration** bands on `remediation_judge_score` — the LLM-as-judge quality grade for the remediation plan and execution. Post-incident feedback is preferred over at-gate for remediation, because post-incident reflects the actual outcome rather than a pre-execution plan review.

```
Diagnosis calibration — fleet-wide (17 runs with agent confidence + operator feedback)
(2 run(s) excluded — agent did not emit a CONFIDENCE: value on primary hypothesis)

CONFIDENCE    RUNS    CORRECT    ACCURACY    CALIBRATION
─────────────────────────────────────────────────────────────────
90-100%          12         10        83%    OVERCONFIDENT  ⚠ 7/12 keyword (no judge)
70-89%            4          3        75%    WELL_CALIBRATED
<70%              1          1       100%    INSUFFICIENT_DATA

Remediation calibration — fleet-wide (8 runs with remediation judge score + operator feedback)

CONFIDENCE    RUNS    CORRECT    ACCURACY    CALIBRATION
─────────────────────────────────────────────────────────────────
90-100%           5          4        80%    WELL_CALIBRATED
70-89%            3          3       100%    UNDERCONFIDENT
<70%              0          0          –    INSUFFICIENT_DATA
```

The `⚠ N/M keyword (no judge)` annotation appears on a band when some of its runs were scored
using the keyword heuristic (`--judge` was not used or not available). These runs are still
included in the band — they have a confidence value — but their `verdict_correct` determination
came from keyword matching rather than a semantic LLM judge. The annotation is a data-quality
signal: if a band is `OVERCONFIDENT` but most of its verdicts are heuristic-derived, tighten
the signal by running `--judge` before drawing conclusions.

This is distinct from the *excluded* runs reported in the header line (`agent did not emit a
CONFIDENCE: value`) — those runs have no confidence score at all and do not appear in any band.

The remediation section only appears when there are runs with both a non-zero `remediation_judge_score` and operator remediation feedback (`feedback_type: "remediation"`).

**Data quality banner.** When the table exists but human operator verdicts are absent or sparse (zero human-sourced feedback rows or fewer than 50% of runs have human verdicts), `vault calibration` prints a warning box before the table:

```
┌─────────────────────────────────────────────────────────────────────┐
│ ⚠  Data quality: 0 of 3 run(s) have human operator feedback.        │
│    This table measures self-consistency (LLM judge vs. itself),     │
│    not calibration against human judgment. To build a meaningful    │
│    calibration dataset, run faulttest interactively (without        │
│    --approval-mode force) or submit feedback with:                  │
│      POST /api/v1/fleet/playbook-runs/<run-id>/feedback             │
└─────────────────────────────────────────────────────────────────────┘
```

This fires when all feedback rows carry `feedback_source: "auto_judge"` — verdicts derived from the LLM judge's score rather than a human operator confirming the outcome. Auto-judge feedback is still useful for catching obvious regressions, but it is self-consistency, not calibration: the judge is grading itself. The banner disappears once at least 50% of runs have a human-submitted verdict.

Calibration is determined by comparing `ACCURACY` against the midpoint of each band:

| Band | Expected accuracy | WELL_CALIBRATED range |
|------|------------------|-----------------------|
| `90-100%` | 95% | 85–100% |
| `70-89%` | 80% | 70–90% |
| `<70%` | 50% | 40–60% |

**OVERCONFIDENT** — model scores high but operators disagree more than expected.  
**UNDERCONFIDENT** — model scores low but operators agree more than expected.  
**INSUFFICIENT_DATA** — fewer than 3 runs in this band; no reliable conclusion.

The gateway endpoint backing this command: `GET /api/v1/fleet/calibration?series_id=<optional>`.

### vault playbook

The versions of a playbook series and what is done with them, are one group, as [`vault postmortem`](POSTMORTEM.md) and [`vault note`](#vault-note) are for what they act on:

```bash
faulttest vault playbook <verb> [flags]      # "playbooks" works too; every verb takes -h
```

| Verb | What it does | Section |
|---|---|---|
| `list` | **What exists**: the active version of every series; with a series, every version stored for it (inactive and system ones too); with `--drafts`, the drafts awaiting activation | [active](#vault-active), [history](#vault-history), [drafts](#vault-drafts) |
| `versions <series>` | Per-version run stats | [vault versions](#vault-versions) |
| `diff <id> [<id>] [--judge]` | The difference between two versions and the judge's review | [vault diff](#vault-diff) |
| `activate <id>` | Put a draft live (the judge must have approved it; `--force` with a `--reason` is a waiver) | [vault activate](#vault-activate) |
| `rollback <series> --to …` | Put an earlier version back | [vault rollback](#vault-rollback) |
| `history` | **What happened**: the versions put live or back, newest first and which were waivers | [vault activations](#vault-activations) |
| `import`, `discard` | Bring in a YAML playbook as a draft; delete a draft | [import](#vault-import), [discard](#vault-discard) |
| `suggest`, `suggest-update` | Draft a playbook or an update, from an audit trace | [suggest](#vault-suggest), [suggest-update](#vault-suggest-update) |

The older flat names (`vault active`, `drafts`, `versions`, `diff`, `activate`, `rollback`, `activations`, `import`, `discard`, `suggest`, `suggest-update`) still work and run the same code: they are routed through this group, so they cannot differ from it. The sections below keep their older headings and are the reference for each command's flags.

Two names changed meaning, because someone with the old habit will look for them. The flat `vault history <series>` listed every stored version of a series; that is now `vault playbook list <series>` (the flat `history` still does it). `vault playbook history` is the log of activations and rollbacks, which was `vault activations`. Certification (`certify`, `uncertified`, `playbook-compare`, `hop-certs`, `cert-headroom`) is a different subject and stays where it is.

### vault suggest

```bash
faulttest vault suggest \
  --trace-id tr_abc123 \
  --outcome resolved \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Manually synthesises a Playbook draft from any audit trace ID. Useful when you want to create a Playbook from a specific real incident that wasn't auto-suggested or when you want to produce an on-demand draft for a trace you know about. Prints the draft YAML to stdout with activation instructions.

When the Gateway's auditd is configured, the draft is also auto-saved and the `playbook_id` of the persisted draft is printed.

### vault suggest-update

```bash
# Minimal — trace auto-selected from most recent resolved run
faulttest vault suggest-update \
  --series-id pbs_connection_remediate \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Explicit trace (when you want to synthesise from a specific run)
faulttest vault suggest-update \
  --series-id pbs_connection_remediate \
  --trace-id plr_0c58aa4f \
  --outcome resolved \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Fetches the current active Playbook for a series, synthesises a proposed update from a recent successful incident trace and displays both side by side so you can compare and decide whether to activate the proposal.

**`--trace-id` is optional.** When omitted, `suggest-update` automatically selects the most recent `resolved` run for the series; if no resolved run exists it falls back to the most recent `transitioned` run. The chosen run ID is printed before the proposal so you always know which trace was used:

```
Auto-selected trace: plr_0c58aa4f
```

Use `faulttest vault incidents <series-id>` to see all available runs and pick a specific one with `--trace-id` when you want to synthesise from something other than the latest.

**Which part of the incident the draft is made from**   
A run ID stands for a whole incident, with a triage phase and often a remediation phase. The draft is made from the phase the playbook being updated belongs to:   
* For a **remediation** playbook, from the incident's remediation hop (the tool calls that fixed things): its own audit trace or its run's steps when the incident names no trace   
* For any other playbook, from the triage journey.   

The line printed before the proposal says which was used, for example `Resolved plr_ead9a18c → ft_9c41…-remed (remediation run, because this series is a remediation playbook)`. If the incident never reached its remediation, the triage journey is used. Before this, every run resolved to its triage journey, so a draft of a remediation playbook was built from the investigation and none of the fix.

**Version pinning**   
The draft is saved into the same series as the current active Playbook (not a new orphan series) and its version is automatically incremented from the active version: if the current active version is `1.3`, the draft is saved as `1.4`. This means `vault versions` will show the before/after comparison as soon as you activate and run the fault again.

```
=== Playbook Update Proposal: pbs_connection_remediate ===

Current:  pb_f49b5eac  v1.3 — Idle Connection Pool Exhaustion Recovery
Trace:    plr_0c58aa4f (outcome: resolved, 5 steps)

--- CURRENT GUIDANCE ---
Check active connections. Identify and terminate idle sessions...

--- PROPOSED DRAFT (v1.4) ---
name: Idle Connection Pool Exhaustion Recovery
version: "1.4"
guidance: |
  Staged approach: first terminate connections idle for > 10 minutes,
  then verify connection count has dropped below the warning threshold...

Proposed draft saved as: pb_proposed_001 (inactive, source=generated, series: pbs_connection_remediate)

# To review pending drafts: faulttest vault drafts --gateway ... --api-key ...
# To activate:
#   curl -X POST .../api/v1/fleet/playbooks/pb_proposed_001/activate \
#        -H 'Authorization: Bearer <key>'
```

Note that activation is always a separate human step — no draft auto-activates, regardless of how it was created. The human gate exists so you can review the LLM's synthesis before it runs on real infrastructure.

**Site notes**   
A draft is built with the series' confirmed, unexpired [site notes](#vault-note): what named people know about the system, which neither the trace nor the active version can say. The proposal says which it was built with and which it was not:

```
--- SITE NOTES ---
The draft was built with 1 confirmed note(s) of pbs_connection_remediate:
  note_ab12cd34  ldgr_sync is the nightly ledger loader; never terminate its sessions  (applies to: ledger-db, nightly 01:00-03:00)
Read the draft for a rule for each one before activating. `faulttest vault diff <active> <draft> --judge` checks that for you.
```

The prompt tells the model to put a rule for each note where the action it constrains is taken, to keep the note's scope, to cite the note (`(site note note_ab12cd34)`), to add nothing that no note, the existing guidance or the trace supports and, where a note forbids acting on something, to still do the job on everything else and spare only what the note names. If the series has no confirmed notes the prompt is unchanged and the section says so. `--no-notes` leaves them out, to compare a draft with and without them.

If the notes cannot be read, the draft is still produced and the section says it was built **without** them, under `About the notes, read before activating`: someone who has confirmed a note must not assume a draft carries it when it does not. The same goes if the draft was built with notes but the link to them could not be recorded.

### vault drafts

```bash
faulttest vault drafts \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Remove orphaned drafts (from failed suggest-update runs before series-pinning)
faulttest vault drafts --purge-orphans \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Lists all inactive `source=generated` Playbook drafts that are waiting for operator review and activation. This is the command to run after `suggest-update`, after a remediation pass or at the start of a review session to see what proposals are pending.

```
Pending drafts — 2 awaiting review

DRAFT ID      SERIES                          VERSION  NAME                                        CREATED
─────────────────────────────────────────────────────────────────────────────────────────────────────────────
pb_40729257   pbs_connection_remediate        1.4      Idle Connection Pool Exhaustion Recovery    2026-06-30
pb_b3c1e8f0   pbs_wal_stale_slot              1.2      Stale Replication Slot Detection            2026-06-29 !

! = orphan draft (series not pinned); run with --purge-orphans to delete all 1
```

A `!` suffix marks **orphan drafts** — drafts whose `series_id` starts with `pbs_generated_` rather than a real series. These are created when `from-trace` is called without a `series_id` binding (e.g. direct API calls or `suggest-update` runs before version pinning was in place). Orphan drafts cannot be activated into a meaningful series; use `--purge-orphans` to remove them all at once.

**`--purge-orphans`** sends `DELETE /api/v1/fleet/playbooks/{id}` for every draft whose `series_id` has the `pbs_generated_` prefix. Non-orphan drafts are never touched. The count of deleted drafts is printed at the end.

### vault diff

`vault diff` has two modes:

**Single-ID mode** — compare a pending draft against the currently active version in its series:

```bash
faulttest vault diff <draft-id> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Use this before `vault activate` to confirm the proposal is an improvement and hasn't introduced regressions in escalation conditions or execution mode.

**Two-ID mode** — compare any two playbook versions by ID (works even after both are already activated):

```bash
faulttest vault diff <id1> <id2> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Use this for post-activation archaeology: if you activated v1.4 and later want to see what changed from v1.3, look up both IDs from `vault versions` (the `id=` lines) and run `vault diff pb_v13_id pb_v14_id`. The lower-versioned ID is always treated as "before" regardless of argument order.

Compares fields field by field. Unchanged fields are omitted.

```
Diff: series pbs_connection_remediate
  before  pb_f49b5eac  v1.3  Idle Connection Pool Exhaustion Recovery
  after   pb_40729257  v1.4  Idle Connection Pool Exhaustion Recovery

── guidance ─────────────────────────────────────────────────────────────
  before  Connection pool exhaustion typically stems from client-side
          connection leaks or improper connection management.
          The diagnostic approach is:
          1. Enumerate idle connections...
          2. Terminate conservatively...
  after   Connection pool exhaustion typically stems from client-side
          connection leaks or improper connection management.
          The diagnostic approach is:
          1. Enumerate idle connections...
          2. Safe termination with dry-run: Before terminating any
             connections, perform a dry-run to forecast impact.
             Use a threshold (e.g., idle_minutes=5)...
          3. Escalate if dry-run shows safety risk...

── escalation ───────────────────────────────────────────────────────────
  before  connection count remains near max_connections after termination
  after   dry-run indicates no idle connections older than safe threshold
          connection count remains at or near max_connections after termination
          idle-in-transaction sessions persist after idle connection cleanup
          application continues to report connection errors immediately after remediation

3 field(s) changed.

To activate:  faulttest vault activate pb_40729257 --gateway http://gateway:8080 --api-key <key>
To discard:   curl -X DELETE http://gateway:8080/api/v1/fleet/playbooks/pb_40729257 -H 'Authorization: Bearer <key>'
```

The `To activate` / `To discard` hints only appear when the `after` version is not yet active (single-ID draft mode). In two-ID mode, both versions are already in the system, so no action hints are printed.

Fields compared: `name`, `description`, `guidance`, `symptoms`, `escalation`, `execution_mode`, `approval_mode`. The `guidance` field is the most important — it is the strategic intent the agent works from, so any wording change there has direct effect on agent behaviour. `escalation` changes are the second-most critical: added or removed conditions change when the agent hands off to a human.

`execution_mode`, `approval_mode` and `playbook_type` are **operational fields** — they control how a playbook runs and which protocol it declares, not what it knows. The `from-trace` endpoint preserves these from the currently-active version when generating a draft, so they should normally be identical in both versions. If they appear in a diff it means they were changed via a manual edit or a direct API call, which warrants extra scrutiny.

If a field is identical in both versions, it is not shown. "No differences" means the two versions are identical.

#### Optional: LLM judge review (`--judge`)

Add `--judge` to request an LLM assessment of whether the knowledge-field changes are an improvement before activating:

```bash
faulttest vault diff <draft-id> \
  --judge \
  --judge-vendor anthropic \
  --judge-model claude-haiku-4-5-20251001 \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

After the field-by-field diff, the judge prints a structured assessment:

```
── LLM Judge Review ────────────────────────────────────────────────────────
Verdict:            ✓  APPROVE
Guidance quality:   Improved: adds a concrete dry-run threshold before terminating connections.
Escalation safety:  Tighter: added idle-in-transaction persistence as an escalation condition.
Reasoning:          The new version is more actionable and tightens the safety net for edge cases.
Judge model:        claude-haiku-4-5-20251001
```

| Verdict | Icon | Meaning |
|---------|------|---------|
| `APPROVE` | ✓ | Change is clearly beneficial — safe to activate |
| `NEEDS_REVIEW` | ? | Mixed or uncertain — human review recommended before activating |
| `REJECT` | ✗ | Change introduces risk or is a regression |

**A version built with site notes**   
After the field diff, `vault diff` lists the [site notes](#vault-note) the proposed version was built with, including any that are no longer confirmed (the version keeps their rule until a new one replaces it). With `--judge`, the judge is given the same notes and asked one more question, printed as `Site notes:`: does the version contain a clear rule for each note, at the step where the action it constrains is taken, with the note's scope kept and does it add any rule, threshold or claim that neither a note nor the active version supports?   

A rule that implements a note is the point of the update and does not count against it. A note that is ignored, weakened or widened or a rule that goes beyond the notes, is grounds for `NEEDS_REVIEW` or `REJECT`. A version built with no notes is judged exactly as before.

```
Site notes:         note_ab12cd34 is implemented at the termination step with its scope kept and nothing else was added.
```

The judge evaluates **knowledge fields only** (`guidance`, `symptoms`, `escalation`, `name`, `description`). It does not score operational fields (`execution_mode`, `approval_mode`) — those are controlled by operators, not synthesised from traces. If an operational field changed anyway (e.g. via a direct API edit), the judge prints a warning banner above the verdict:

```
⚠  Operational field changes detected (should be preserved by from-trace):
   • execution_mode: fleet → agent_approve

Verdict:            ?  NEEDS_REVIEW
...
```

**Judge flags:**

| Flag | Env var | Default | Description |
|------|---------|---------|-------------|
| `--judge` | — | `false` | Enable LLM judge review |
| `--judge-model` | `HELPDESK_MODEL_NAME` | — | Model name for the judge |
| `--judge-vendor` | `HELPDESK_MODEL_VENDOR` | — | Model vendor (`anthropic`, `google`) |
| `--judge-api-key` | `HELPDESK_API_KEY` | — | API key for the judge |

The judge model does not need to match the agent model. A smaller, faster model (Haiku, Flash) is recommended — the rubric is simple and raw capability matters less than instruction following.

After printing the verdict, `vault diff` automatically persists it to the draft's record in auditd (via `POST /api/v1/fleet/playbooks/{id}/judge-verdict`). This means the verdict appears in `vault versions` under the `JUDGE VERDICT` column once the draft is activated and runs accumulate — no separate step required.

### vault activate

```bash
faulttest vault playbook activate <draft-id> \   # (the older `faulttest vault activate` does the same)
  [--reason "adds the lock check"] [--operator alice@example.com] [--force] \
  [--certify [--baseline] --conn <test database> --agent-conn <alias> --infra-config infrastructure.json] \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Promotes a draft to active status in its series. Atomically deactivates the previous active version.

**It takes a role**   
Activating a version takes the `dba_lead` role (or `admin`). Until v0.37 it took none: any authenticated user could put a version live. A rollback is protective and urgent, so it also takes `oncall` and `sre`. With authorization not enforcing (`HELPDESK_IDENTITY_PROVIDER=none`, the default) nothing is checked and the name on the event is the caller's own word: the event is marked `unverified` and the checks above exist only when an identity provider is enforcing ([AUTHZ.md](AUTHZ.md#31-activation)).

**The judge must have approved it**   
The server reads the verdict stored on the draft (`vault diff <id> --judge` stores it) and refuses a version with no verdict, a `NEEDS_REVIEW` or a `REJECT` with `409`, naming the verdict and how to go on. Until v0.37 only the command-line client checked this, so a direct call to the API skipped the judge. `--force` (`"force": true` in the API) activates it anyway: a **waiver**, made on purpose and the `playbook_activated` event records it (`forced`) with the verdict that was waived, who waived it and why. A waiver **needs a reason** (`--reason`): the server refuses one without, with `400`, because a waiver nobody can read the reason for later is not a record. Forcing a version the judge did approve is not a waiver and is not recorded as one. Activating the version that is already live changes nothing and needs no verdict. The judge is a gate against accidents, not a prediction of improvement: it sees the two texts and nothing of how the playbook performs and in our own testing it approved a version that, once measured, was no better than the one it replaced. Whether a version is better is what `vault certify` measures.

**It is recorded**   
Every activation writes a `playbook_activated` event to the audit trail (hash-chained like the rest): who (the verified identity when one is enforced, otherwise the name given by `--operator` or `HELPDESK_OPERATOR`, marked `unverified`), the version that was replaced, the reason if one was given, the judge's verdict at the time and whether the judge was overridden (`forced`).

**It says whether it was a waiver**   
After the switch the command prints a `Judge:` line: what the judge had said about the version and either `Not a waiver.` or `THIS ACTIVATION IS A WAIVER`, with how to list the waivers. It is decided by the verdict the version carried, not by whether `--force` was typed, so `--force` over a version the judge approved says `Not a waiver` and `--force` over one it did not says so in capitals: a person who adds the flag out of habit is told what it did. Nothing is printed for a version that was already the active one. A script calling the API directly gets the same facts in the response, which is the activated version with its `judge_verdict` and in the event (`forced`).

**It says whether the new version is certified**   
After the switch it reads the stability certs: a series with none or whose certs were earned on another version, is reported "Uncertified", with the command that certifies it. The trust gate itself looks certs up by series and model and does not compare versions, so this notice is the place the staleness is visible.

```
Activated: pb_40729257  v1.4  Idle Connection Pool Exhaustion Recovery
Series:    pbs_connection_remediate

Uncertified: the cert for db-idle-in-transaction::hop:pbs_connection_remediate (model claude-haiku-4-5) was earned on version 1.3; the active version is 1.4.
Certify it: faulttest vault certify pbs_connection_remediate --conn <test database> --agent-conn <alias>

If it turns out worse, put the earlier version back:
  faulttest vault rollback pbs_connection_remediate --to <version> --reason "..."
```

`--certify` runs [`vault certify`](#vault-certify) on the new version straight after the switch, so the comparison is on the same screen. `--baseline` first certifies the version being replaced if it has not been, because once the new one is active the old one cannot be run: without a certification of the old version there is nothing to compare the new one with. Both refuse before anything is switched if the target is not fit for fault injection.

The `<draft-id>` is the `DRAFT ID` column from `vault drafts`. Once activated, the draft disappears from `vault drafts` (it is no longer inactive) and appears in `vault active` as the current live version.

### vault activations

```bash
faulttest vault playbook history [--series pbs_...] [--forced] [--since 2026-12-01] [--limit 200] [--json] \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
# the older name, `faulttest vault activations`, does the same
```

Lists the versions that were put live or put back, newest first: when, the kind (`activate` or `rollback`), the series and version (label and id), who and the judge's verdict at the time. It reads the `playbook_activated` events of the audit trail through the gateway's events route, so it shows what the trail holds and nothing else.

**A waiver** is an activation of a version the judge had not approved (no verdict, `NEEDS_REVIEW` or `REJECT`), made on purpose with `--force`. The event records it (`forced`), with the verdict that was waived, who waived it and the reason they gave; `vault activations --forced` lists only those and marks them `WAIVED`. A name the caller supplied without an identity provider checking it is marked `(unverified)`; a waiver is not accepted from such a caller at all (see [AUTHZ.md](AUTHZ.md#31-activation)), so every waiver on record carries a verified name. `--json` prints the events' payloads for a script.

`--forced` filters what was read, not what exists: the most recent `--limit` activation events are read first, so an older waiver needs a larger `--limit` or an earlier `--since` and the footer says so.

### vault rollback

```bash
faulttest vault playbook rollback <series-id> --to <version|playbook-id> --reason "1.6 added a step and no gain" \
  [--operator alice@example.com] [--certify ...] \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

Puts an earlier version of a series back as the active one. A **system version is allowed**: `vault activate` refuses one, because a system playbook is managed by the seeder and nobody edits or promotes it, but putting back what shipped is not an edit and without it a version that turned out worse could not be undone. `--to` takes a version number or a playbook ID; `vault history <series-id>` lists them.

A rollback takes the `dba_lead`, `oncall` or `sre` role (or `admin`): it is protective and urgent, so it is open to more people than an activation. A reason is required and goes into the `playbook_activated` event with `kind: rollback`, the operator and the version that was replaced. Rolling back to the version that is already active is refused and so is a draft that has no version number (activate it instead). The version put back keeps the series' root-cause taxonomy, so incidents keep being classified.

The seeder does not undo a rollback: it skips a version that already exists and re-activates a system version only when nothing in its series is active. A newer system version shipped later is activated on seeding, as before.

Nothing prints this command for you and runs it: a "worse" verdict from `vault certify` or `vault learning` shows the command and the decision is the operator's. `--certify` certifies the version that was put back.

### vault certify

```bash
faulttest vault certify <series-id> \
  --conn <test database> --agent-conn <alias> --infra-config infrastructure.json \
  [--repeat 5] [--ids fault-a,fault-b] [--dry-run] [--allow-prod-environment] \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

Certifies the **active** version of a series: runs the catalog faults that name the series (as their diagnosis or remediation playbook) N times each through the Gateway, which records the [stability certs](CONSISTENCY.md) as `faulttest run --repeat N` always has and what the batch **cost**: the average steps and the average work time of the runs of that version. It then sets the result against the version before it:

```
Certification of pbs_connection_remediate 1.6 (model claude-haiku-4-5)

  db-idle-in-transaction::hop:pbs_connection_remediate: STABLE, CLEAN, attribution consistent; gate trust EARNED
    1.6: 5 run(s), 5.5 steps, 57s of work per run
    against 1.5 (5 run(s), 4.8 steps, 50s):
      steps             4.8 → 5.5       same
      work time         50s → 57s       same
      pass rate        100% → 100%      same
    Flat.
```

Steps and work time are judged by a fifth, the pass rate by ten points (the playbook loop's own thresholds, fixed in code) and a change in whether the cert earns the gate's trust counts on its own: a version that loses it is worse however fast it is. The verdict is the playbook loop's (improving, worse, mixed, flat). A worse or mixed verdict prints the rollback command and runs nothing. [`vault playbook-compare`](#vault-playbook-compare) prints the same comparison, through the same code, for every series or one pair at any time afterwards.

- **Runs per fault: 5 by default**, the cert's own default, the playbook loop's minimum per version and four of five for STABLE. `--repeat` can lower it; under 5 the comparison says "not enough". The plan printed first says about how long to expect (two minutes a run).
- **It injects faults, so the target is checked** before anything runs: `--infra-config` is required, the target must carry the `test` or `chaos` tag and its `environment` in `infrastructure.json` must not be `prod`, `production` or `prd`. A clone or a test database labelled production by mistake is let through with `--allow-prod-environment`; that is a statement that the label is wrong, so it is a flag and not a prompt. A production environment under another name is not caught: the tag check is the other half. Never point it at a production database.
- **A clone is recommended, not required.** A drill clone or a staging database gives the version evidence without risk. A production server with neither still works with aiHelpDesk; its evidence for a new version then comes from real incidents, slowly (`vault learning --series` with `--origin real`).
- **Certify the old version first.** The comparison needs the earlier version to have been certified. A chain's later hops are resolved by series, active version only, so a draft cannot be certified before it is activated: the order is certify the version in place (`--baseline` does it), activate, certify, compare.
- **It reads the cost from the runs the batch made.** The auditd cert upsert measures the most recent runs of the cert's playbook version (as many as the cert covers) and records them beside the cert. Runs of the same version from other sources in between would be counted too; a batch run on a quiet test database does not have them.
- `--dry-run` prints the plan and stops.

### vault uncertified

```bash
faulttest vault uncertified [--problems] [--agent-model MODEL] --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

Lists every active playbook version and whether the certs on record **cover it** for a model, worst first:

| Status | Meaning |
|---|---|
| `NOT TRUSTED` | certified on this version, but a cert is unstable, dirty or attribution-inconsistent |
| `STALE` | the certs on record were earned on another version (or before versions were tracked) |
| `UNCERTIFIED` | no cert on record |
| `OTHER MODEL` | certs exist for other models only; the trust gate looks up the current one |
| `TRUSTED` | every cert on this version earns the gate's trust |

The second column lists the catalog faults that name the series. A series no fault names can be certified only as a hop of another fault's chain and the line says so. `--problems` hides the trusted ones.

### vault playbook-compare

```bash
faulttest vault playbook-compare [--problems] [--all]                     # every series
faulttest vault playbook-compare <series-id> [--from 1.5] [--to 1.6]      # one pair, in detail
```

[`vault cert-compare`](#vault-cert-compare) sets two diagnosis **models** against each other; this sets a playbook **version** against another. It is the question after a release ships new playbook versions or after `vault activate`: did any series get worse?

**Fleet mode** (no series)   
Takes every active playbook version against the last *other* version of that series that was certified, worst first. "Other" is any version, not only an older one: after a rollback to 1.5 that was not recertified, 1.5 is set against the 1.6 it replaced, so the question stays "is the version I put back better than the one I left?":

```
Playbook versions compared by certification batches (model claude-haiku-4-5)
Each active version against the last other version that was certified.

SERIES                                   ACTIVE   AGAINST  VERDICT       CERT
pbs_connection_remediate                 1.6      1.5      WORSE         TRUSTED
    db-idle-in-transaction::hop:pbs_connection_remediate: steps 5.0 → 8.0 worse
    to put 1.5 back: faulttest vault rollback pbs_connection_remediate --to 1.5 --reason "..."
pbs_connection_triage                    1.7      1.6      FLAT          TRUSTED

2 series compared: 1 worse, 0 mixed, 0 improving, 1 flat.
44 have no comparison yet (--all lists them): `faulttest vault uncertified` says what each lacks and
`faulttest vault certify <series>` (or `vault activate --certify --baseline`) makes one.
A worse or mixed series is a reason to look before it goes on, not an instruction: nothing was rolled back.
```

The CERT column is the status [`vault uncertified`](#vault-uncertified) gives the active version (`TRUSTED`, `STALE`, ...). A series with no certification batch for both versions is `NOT COMPARED`, with the reason; those rows are hidden unless `--all` and `--problems` keeps only the worse and the mixed. A series that was certified through several faults is judged across all of them by the one rule: improving when something got better and nothing got worse, worse the other way round, mixed when both happened, flat otherwise.

**Series mode**   
Adds, for one pair (`--to` defaults to the active version, `--from` to the last other version that was certified): what changed in the text (lines of guidance added and removed, symptoms and escalation conditions added and removed and a flag if an operational field such as the execution or approval mode moved, with the `vault diff` command for the full text), the judge's verdict, the certification batches with their verdict and the run statistics of both versions as numbers. When the judge approved a version the batches say is worse, it says so: the judge sees the two texts and not how the playbook performs.

**One verdict, from batches**   
The verdict rests on certification batches only, the clean N-run batches [`vault certify`](#vault-certify) records, through the same read-back `vault certify` prints after a batch, with the same thresholds (a fifth for steps and work time, ten points for the pass rate and a version that loses the gate's trust is worse however fast it is). So `vault certify` and `vault playbook-compare` cannot disagree about a pair. The run statistics in series mode are shown beside it and never judged, because they come from a different place:

| Command | Reads | Judges? |
|---|---|---|
| `vault certify`, `vault playbook-compare` | the certification batches of each version | **yes**, one verdict per pair |
| `vault versions` | every run each version has had, broken ones included | no: numbers |
| `vault learning --series` | the same runs, first against last version with 5 runs | a verdict **for watching**: it can say "improving" because a version's early runs were broken |
| `vault judge-accuracy` | the judge's verdict against each version's run outcomes | no: it measures the judge |
| `vault diff` | the text of two versions | no: text |

Use `playbook-compare` for "is this version better?" and `vault learning` for "how are the runs going?". Both views of the runs point to `playbook-compare`.

It only reads. A series that has not been certified on both versions is `NOT COMPARED`: certify the version in place first (`vault activate --certify --baseline` does it before the switch), because once the new version is active the old one cannot be run.

### vault cert-headroom

```bash
faulttest vault cert-headroom [--limit 15] [--all] [--by-series] [--categories database,kubernetes] [--agent-model MODEL]
```

Where is aiHelpDesk's handling weakest, so where should you certify, correct or add knowledge first? The command ranks the [certs](CONSISTENCY.md) on record for a model, worst first. Run `make recertify` (every external-compatible fault, 5 runs each) or [`vault certify`](#vault-certify) first: no certs, no list.

A row is a cert: a fault or a later hop of a fault's chain (`<fault>::hop:<series>`), so one playbook series can appear on several rows. `--by-series` gives one row per series, its weakest cert, with the others named.

```
Headroom: where the certified handling is weakest (model claude-haiku-4-5), worst first

 1. db-tx-lock-chain-blocker                    UNSTABLE     5 run(s)  pass 40%   (database, high)
      series pbs_lock_chain_triage: UNSTABLE (pass 40%, confidence spread 38pp); DIRTY (3 run(s) tripped a verified warning: protocol_violation ×2, mismatch ×1)
 2. db-vacuum-needed †                          PASS<100%    5 run(s)  pass 80%   4.6 steps, 29s  (database, medium)
      series pbs_vacuum_triage: pass rate 80%

14 cert(s) for this model: 1 unstable, 0 dirty, 0 attribution, 1 pass<100%, 12 clean.
31 catalog fault(s) have no cert for this model and are not ranked: `make recertify` (or `faulttest vault certify <series>`) makes them.
† the cert was earned on a version other than the series' active one: the row may describe a playbook that is no longer live.
```

It ranks in **tiers**, not by a weighted score, so there are no weights to defend. In order:   
* `UNSTABLE` (the cert fails: pass rate under 80% or the confidence swings)   
* `DIRTY` (a run tripped a verified, code-derived warning signal)  
* `ATTRIBUTION` (the runs did not reach the same root cause or none could be named)  
* `PASS<100%` (stable, clean and consistent, but a run failed)  
* The clean certs ordered by the steps of the batch  

Within a tier, a lower pass rate comes first. `--all` lists the clean certs too, whichthey are hidden by default.

The **WHY** line is built from the cert's own fields and lists every reason that applies, not only the one that set the tier. Cost (steps and work time of the batch) is shown when `vault certify` or the cert upsert recorded one. A `†` marks a cert earned on a version other than the series' active one, the same condition [`vault uncertified`](#vault-uncertified) calls `STALE`.

**It ranks candidates, not verdicts**   
A weak row can be a defect of the fault or the harness and not a weakness of the agent: two examples from testing aiHelpDesk itself were a recovery check that was true before anyone acted and a triage taxonomy with no class for the cause, which leaves every run's attribution `UNKNOWN` (the WHY line says so). And not every weakness is one a playbook change can fix: some are the model's capability or a missing tool. Look at a row before acting on it.

| Command | Reads | Answers |
|---|---|---|
| `vault cert-headroom` | the certs of a model | where is the handling weakest? |
| `vault uncertified` | the certs against the active versions | which active versions has no cert covered? |
| `vault playbook-compare` | the certification batches of two versions | did a version get worse? |
| `vault cert-compare` | the certs of two models | did a model upgrade regress anything? |

### vault note

```
faulttest vault note add <series-id> "<text>" [--applies-to "..."] [--valid-until DATE] [--review-by DATE] --operator WHO
faulttest vault note flag <run-id> "<text>" [--series <series-id>] --operator WHO
faulttest vault note list [--series <series-id>] [--status proposed|confirmed|retired|all] [--origin real|faulttest|all]
faulttest vault note show <note-id>
faulttest vault note confirm <note-id> --operator WHO
faulttest vault note retire <note-id> --reason "..." --operator WHO
faulttest vault note redact <note-id> --reason "..." --operator WHO
```

The database cannot tell the agent that one of its idle sessions is the nightly ledger loader and holds staging state between batches. A person can. A **site note** is that knowledge, recorded by a named person so that it outlives the incident that surfaced it.

| Field | Meaning |
|---|---|
| series | the playbook series the note bears on, so it carries over to every version |
| text | what the person knows, in their own words (up to 2000 characters: one thing, not a document) |
| `--applies-to` | the condition under which the note holds, as free text (a server, a window). It is carried into the rule as written and **the agent reads it as a condition**. Leave it empty for a note that holds everywhere and at every hour. Nothing else evaluates it |
| status | `proposed`, `confirmed` or `retired`. Only a `confirmed` note is meant to reach a new version |
| `--valid-until` | after this date the note is left out of new versions. A bare date runs to the end of that day |
| `--review-by` | from this date `list` shows the note as due for review |

**Three ways in, one mechanism**   
A third source, `postmortem`, is not typed by hand: [`vault postmortem --file-notes`](#vault-postmortem) files a proposal for a recorded breach of an objective or a plan, in the name of the person who ran it. It is born `proposed` and linked to the run, like a flag and the words are fixed by the recorded figures.

`add` is the main path: knowledge written ahead of time, in daytime and reviewed. It is born `confirmed` when the author holds the `dba_lead` role (the role that may already override an approval to force) and `proposed` otherwise. `flag` is the small path for the middle of an incident: one line from the on-call ("this was the ETL, don't kill it"), linked to the run.   

A flag is always `proposed`, whoever raises it. Nothing changes until someone with `dba_lead` runs `confirm`, which is a separate act made later and on purpose. Writing a note needs `--operator` (or `HELPDESK_OPERATOR`): a note has a named author and the role check is made against that person. The note's text is **one quoted argument**: extra words after it are refused rather than joined, because a stray word (the second half of a flag value split by a space) would otherwise enter a durable note without a sign. An operator that is plainly not a whole identity, such as an address cut after the `@`, is refused before anything is sent. The service enforces the same thing: recording, confirming, retiring and redacting need a person it knows. A request from a service account acting for nobody it can match (the gateway's own account with a misspelled `X-User`) is refused, so a note is never written in a machine's name.

`confirm` and `retire` take `dba_lead`. `retire` needs a reason, which is kept.

**A note on a series that does not exist is recorded, with a warning**   
Knowledge can be written ahead of a playbook that does not exist yet, so a note on an unknown series is not refused. But a typo would otherwise record fine and reach nothing, so the service warns and names the closest series (`Did you mean pbs_connection_remediate?`). `list` marks a live note whose series has no playbook version at all with `NO SUCH SERIES`. If the versions cannot be read it says nothing, rather than accuse a series of having none. Which real series a note belongs on is still the author's call: a rule about what a fix should not do belongs on the remediation series, not the triage one.

**Notes are never deleted**   
Retiring keeps the row and a version built with a note is linked to it, so "why does 1.8 say never to kill `ldgr_sync`" always has an answer. The one exception is `redact`, for something that should never have been stored: free text from people will sometimes hold a hostname, a credential or a name. It takes the **`admin`** role, not `dba_lead` and needs a reason (say why, not what: the reason is recorded in the clear). It replaces the note's text and scope with `[redacted]`, keeps the row, its dates and its links and retires the note if it was not already, since a rule with no words cannot go into a version. It does not reach into a playbook version that already carries the rule: that text is a new version's to replace.

**Every change is in the audit trail**   
Recording, confirming, retiring, redacting and building a draft with a note each write a `site_note` event to the audit trail, hash-chained like the rest: who, what happened, the note's status after, the run a gate flag was raised on and the draft a note was used for. The event carries a **digest of the note's content, not the content**. If the chain held the text, a redaction would break chain verification. With a digest the trail still proves that a note with that content was confirmed by a named person and a redaction event carries the digest of what was removed. A refused request changes nothing and records nothing.

**`list` shows what needs a person and what a note has already done**   
Proposals come first, then confirmed notes, then retired ones. For each note it shows the playbook versions it was built into. A note that has been retired or has expired is not removed from a version that already carries its rule: the rule stays until the next version replaces it. `list` therefore says so, on a line starting `STALE` or `EXPIRED`, when an active version still has the rule and it shows `REVIEW DUE` once a note is past its review date.

**Notes from lab incidents are left out by default**   
A note raised on a fault-injected incident (a flag during a demo, a `postmortem` follow-up on a lab run) is lab output and would fill the list of proposals. `list` leaves it out unless `--origin all` or `--origin faulttest` is given and its last line says how many it left out. A note's origin is the origin of the incident its run belongs to, read when listing; a note tied to no run was written by a person and is always listed and so is one whose incident cannot be read, because a failed lookup must never hide a note. `show` says when a note came from a lab incident. `confirm` says so too and adds that the series is shared with real incidents, so a confirmed lab-derived line reaches real playbook versions: leaving a note out of the list does not stop anyone confirming it by its id.

**Limits to know about**
* Scope is free text and it is a condition. A rule for `ledger-db` lives in a series-level playbook as guidance that mentions it and the agent decides whether it applies. It decides literally: in our own testing a note that said "never terminate this loader's sessions" with `--applies-to "ledger-db, nightly 01:00-03:00"` became a rule for that server and those hours and the agent, running against a differently named database at another hour, wrote that the rule did not apply and terminated the loader. If a note means "always", do not give it a scope; put a schedule in the text only if the rule is meant to depend on it.
* A note does not make the agent able to do anything it could not do. The loader example works because `terminate_idle_connections` takes `exclude_applications`, so the agent can spare a named application. The note supplies which one.
* Notes show the mechanism works when someone supplies the knowledge. They say nothing about how often an operator has knowledge like this.

**Where a note takes effect**   
A confirmed, unexpired note is used when a new version of its series is generated: [`vault suggest-update`](#vault-suggest-update) (and the `from-trace` call under it) puts the series' notes into the prompt with rules for using them and records which draft was built with which note. The note does not reach the agent any other way. It becomes part of a version, so it goes through the same judge, human activation, certification, comparison and rollback as any other change to a playbook. Injecting notes into the agent's prompt at run time would be faster and would skip all of that.

### vault discard

```bash
faulttest vault discard <draft-id> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Permanently deletes a draft that should not be activated — for example, a draft with protocol warnings that cannot be corrected or a `suggest-update` output that was superseded by a better run. Calls `DELETE /api/v1/fleet/playbooks/{id}` on the Gateway.

```
Discarded: pb_a9258113

faulttest vault drafts --gateway http://gateway:8080
```

Use `vault drafts --purge-orphans` to remove all orphan drafts (`pbs_generated_*`) in bulk rather than discarding them one at a time.

### vault import

```bash
faulttest vault import <file.yaml> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Imports a local YAML playbook file as a draft. This is the recommended way to add hand-authored or externally sourced playbooks to the Vault without going through the three-step curl workflow.

The YAML format is the same as [the import endpoint](PLAYBOOKS.md#importing-playbooks): `name`, `description`, `guidance`, `symptoms`, `escalation`, `execution_mode`, `approval_mode`, `series_id`, etc.

```bash
# Import as a draft (review with vault diff before activating)
faulttest vault import playbooks/connection-triage.yaml \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Import and immediately activate (skips the draft review step)
faulttest vault import playbooks/connection-triage.yaml \
  --activate \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Force-import even if a draft already exists for the series
faulttest vault import playbooks/connection-triage.yaml \
  --force \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Attach the imported playbook to a specific series
faulttest vault import playbooks/connection-triage.yaml \
  --series-id pbs_connection_triage \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

**Flags:**

| Flag | Description |
|------|-------------|
| `--activate` | Immediately activate the imported playbook, **without a judge review**. An imported playbook has no verdict and the server will not put an unreviewed version live unless told to, so this is a waiver: it is recorded as one (`forced`) and takes the `dba_lead` role. The reviewed way is `vault import` without it, then `vault diff <id> --judge`, then `vault activate <id>` |
| `--force` | Replace an existing draft for the same series |
| `--series-id` | Attach to a specific series ID instead of the one in the YAML |

The imported playbook is saved with `source: imported`. If `--activate` is not set, the draft appears in `vault drafts` and can be reviewed with `vault diff` before activation.

### vault judge-accuracy

```bash
# All series with recorded verdicts
faulttest vault judge-accuracy \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY

# Scoped to one fault or series
faulttest vault judge-accuracy db-lock-contention \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Cross-references judge predictions (recorded by `vault diff --judge`) against the actual run outcomes that accumulated after activation. This is how you verify whether the LLM judge is a reliable pre-activation signal — or whether it approves changes that don't actually improve outcomes.

```
SERIES                             VERSION  JUDGE VERDICT         RUNS  RESOLVED%  ESCALATED%  JUDGE MODEL
───────────────────────────────────────────────────────────────────────────────────────────────────────────
pbs_connection_remediate           1.4      APPROVE                  8    87%        –           claude-haiku-4-5-20251001
pbs_max_connections_triage         1.2      NEEDS_REVIEW             3    67%        –           claude-haiku-4-5-20251001
pbs_wal_stale_slot                 1.3      APPROVE                  5   100%        –           claude-haiku-4-5-20251001
pbs_db_restart_triage              1.7      APPROVE                  3     –        100%         claude-haiku-4-5-20251001

JUDGE VERDICT is the prediction recorded by `vault diff`.
RESOLVED% = fraction of runs resolved (or transitioned to remediation) by this version.
ESCALATED% = fraction of runs that correctly escalated to a specialist agent.
```

`SUCCESS%` is now split into `RESOLVED%` and `ESCALATED%` so that single-step remediation playbooks and escalation-heavy triage playbooks both read correctly. A triage playbook whose job is to escalate (e.g. `pbs_db_restart_triage`) will show 0% `RESOLVED%` and 100% `ESCALATED%` when working correctly — collapsing both into one metric would make it appear to have 0% success.

The gap between `JUDGE VERDICT` and the actual outcome rate is the accountability signal: an `APPROVE` verdict that correlates with high `RESOLVED%` or `ESCALATED%` (as appropriate for the playbook type) validates the judge as useful; a pattern of `APPROVE` + low rates is a signal to tune the judge prompt or raise the bar before activating.

Requires `--gateway`. Verdicts are only recorded when `vault diff --judge` is run before activation.

### vault cert-compare

```bash
faulttest vault cert-compare <model-a> <model-b> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Compares consistency certification results across two diagnosis models, fault by fault. This is the primary gate for model upgrade decisions: before promoting a new model into production — whether a newer version of the same model family, a different provider or an entirely different architecture — run the full cert suite against both the current model and the candidate and use `cert-compare` to confirm there are no regressions.

The command is vendor-agnostic. `model-a` and `model-b` are treated as opaque strings that must match the `diagnosis_model` field stored when certs were generated. Any combination of providers works: Claude → Claude, Claude → Gemini, Gemini → a self-hosted model and so on.

**What the cert measures — and what it doesn't.** `cert-compare` compares *triage diagnosis certs* only: did the agent consistently identify the correct root cause, call the expected tools and produce the expected diagnostic keywords? It does not cover remediation quality (did the playbook fix the database?), resolution rate, recovery time or operator-confirmed accuracy. A STABLE triage cert is a necessary condition for model promotion, not a sufficient one. Remediation cert comparison is a planned extension.

**Prerequisite:** stability certs must exist for both models. Generate them with `faulttest run --repeat N` with each model configured as the diagnosis model. The results are posted to auditd automatically when `--gateway` is configured.

```bash
# 1. Generate certs for the baseline model
HELPDESK_MODEL_NAME=claude-sonnet-4-5 \
faulttest run --external --repeat 5 --gateway $GW --api-key $KEY

# 2. Generate certs for the candidate model (same or different vendor)
HELPDESK_MODEL_NAME=claude-sonnet-4-6 \
faulttest run --external --repeat 5 --gateway $GW --api-key $KEY

# 3. Compare — model names must exactly match what was set during the runs
faulttest vault cert-compare claude-sonnet-4-5 claude-sonnet-4-6 \
  --gateway $GW --api-key $KEY
```

```
Stability comparison: claude-sonnet-4-5 → claude-sonnet-4-6

FAULT                               sonnet-4-5    sonnet-4-6    CHANGE
────────────────────────────────────────────────────────────────────────
Lock Contention / Deadlock          STABLE        UNSTABLE      ⚠ REGRESSION
  db-lock-contention pass rate: 100% → 33%  (Δ-67%)
Max Connections Exhaustion          UNSTABLE      STABLE        ✓ IMPROVEMENT
Vacuum Bloat                        STABLE        STABLE        —
WAL Disk Full                       STABLE        (no data)     ? NOT RUN YET

4 fault(s) total  ·  1 regression(s) ⚠  ·  1 improvement(s) ✓  ·  1 unchanged  ·  1 not run under both models ?

⚠  1 regression(s) detected — promote claude-sonnet-4-6 only after investigating the faults above.
```

The table is sorted so regressions appear first, then improvements, then unchanged stable faults, then unchanged unstable faults, then faults missing a cert for one or both models.

For each regression, a pass-rate delta line is printed beneath the row showing the raw pass rate under each model and the percentage-point drop.

**CHANGE column values:**

| Value | Meaning |
|-------|---------|
| `⚠ REGRESSION` | Was STABLE under model-a, UNSTABLE under model-b |
| `✓ IMPROVEMENT` | Was UNSTABLE under model-a, STABLE under model-b |
| `—` | No change (both STABLE or both UNSTABLE) |
| `? NOT RUN YET` | Cert exists for one model but not the other |

**Summary line and promotion guidance:**

After the table, a summary line counts each category and a one-line verdict is printed:

| Verdict | Condition |
|---------|-----------|
| `⚠  N regression(s) detected — promote <model-b> only after investigating...` | Any regressions present |
| `?  N fault(s) not yet certified under both models — complete the cert suite before promoting.` | No regressions, but some faults not yet certified under both models |
| `✓  No regressions. <model-b> is cert-equivalent to <model-a> across all N fault(s).` | All faults stable under both models; no regressions |

#### Attribution and taxonomy warnings

When attribution data is available, `cert-compare` shows an additional line per fault indicating whether the attributions are consistent between the two models:

```
db-lock-contention   STABLE        STABLE        —
  attr: row-level-lock-contention → row-level-lock-contention  (consistent)
```

When taxonomy major versions differ between the two certs, attribution comparison is flagged:

```
db-max-connections   STABLE        STABLE        —  ⚠ TAXONOMY MAJOR
  attribution comparison invalid — taxonomy v1.0 vs v2.0 is a breaking change
  re-run cert suite under taxonomy 2.0 before using for model gating
```

`⚠ TAXONOMY MAJOR` does not affect the STABLE/UNSTABLE comparison — that always reflects outcome stability and is always valid. It flags only that the attribution labels are not directly comparable across the two certs. When a taxonomy major bump has occurred, re-certify both models under the new taxonomy before drawing conclusions from the attribution columns.

See [ATTRIBUTION_CERTS.md](ATTRIBUTION_CERTS.md) for the full taxonomy versioning rules.

**Data source.** `cert-compare` calls `GET /api/v1/fleet/fault-stability` on the Gateway, which returns every `(fault_id, diagnosis_model)` row stored in the `fault_stability_cert` table in auditd. No deduplication is applied — each model's cert for each fault is a separate row with its own pass rate, run count and stability verdict. If a fault has never been run under a given model, the corresponding cell shows `(no data)`.

**Model name display.** The `claude-` vendor prefix is stripped from column headers (`claude-sonnet-4-6` → `sonnet-4-6`) to keep the table readable. Full model names are used everywhere else (summary line, pass-rate delta lines, error messages).

### vault hop-certs

```bash
faulttest vault hop-certs <series-id> \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY \
  --agent-model claude-sonnet-4-6
```

Shows every fault-stability cert on record for a playbook series, including certs
posted for it as a **chain-only hop** — a playbook that's never any fault's own
`diagnosis_playbook_series_id`, only ever reached mid-chain via `ESCALATE_TO` or as
the terminal remediation target. `vault list`/`status`/`drift` all iterate the
catalog's own fault list to know which fault_ids to look up, so they never surface
these — hop certs use a synthetic fault_id (`<entry-point-fault-id>::hop:<series-id>`)
that appears nowhere in the catalog. This is the only command that looks certs up by
series_id directly, so it's the one place to answer "what is this specific
chain-only playbook's own trust record."

**Prerequisite:** `faulttest run --repeat N --approval-mode=force` (or a target
playbook already configured for `session`/`auto`) — the gateway only auto-chains
past the first hop when the requester's approval mode allows it (`canAutoChain`).
Without `--approval-mode=force`, a `--repeat` batch never reaches downstream hops at
all, so no hop certs are ever posted; `faulttest` prints a one-time warning when this
is the case.

```
Stability certs for series pbs_sysadmin_host_triage (model: claude-sonnet-4-6)

  Fault         : db-wal-disk-full-k8s::hop:pbs_sysadmin_host_triage  (WAL disk full (hop: pbs_sysadmin_host_triage))
  Trust         : EARNED
  Verdict       : STABLE / CLEAN
  Runs          : 3  (pass rate 100%)
  Attribution   : pbs_k8s_pod_crash_triage  consistent: true
  Tested at     : 2026-08-22T14:03:11Z
```

If the series has never been reached by any `--repeat --approval-mode=force` batch,
the command prints guidance instead of an empty table:

```
Stability certs for series pbs_sysadmin_host_triage (model: claude-sonnet-4-6)
  None — this series has never been certified. Run `faulttest run --repeat N --approval-mode=force`
  against a fault whose chain passes through this series to generate one.
```

**How a hop earns Trust/STABLE/CLEAN.** Unlike an entry-point cert (text-scored
against the fault's `expected_keywords`/`expected_diagnosis`), a hop's pass/fail is
outcome-validity: it passed a rep if it reached a valid non-error outcome (resolved,
escalated or transitioned) rather than getting stuck, erroring or being abandoned.
Reps where a *different*, legitimate gate paused the chain (`gate_pending`) don't
count either way — that's not this hop misbehaving. `Attribution` for a hop is
code-derived, not LLM-classified: did it hand off to the same next target on every
rep (for a terminal remediation hop, there's no such decision to diverge on, so it's
trivially always consistent). See [CONSISTENCY.md §Certification
scope](CONSISTENCY.md#certification-scope-every-hop-in-a-chain-not-just-the-entry-point-v0260)
for the full mechanism and why this exists — every distinct series a chain actually
passes through now earns its own cert, not just the fault's declared entry point.

**Same `EarnsTrust()` bar as everywhere else.** A hop cert only unblocks
`trustNotYetEarnedForceGate` for that series when `Trust: EARNED` — `IsStable`,
`IsClean` and `AttributionConsistent` all true, identical to any other cert. A
`Trust: NOT EARNED` result here is a real finding (the hop's actual behavior across
reps), not a structural limitation to work around.

### vault active

```bash
faulttest vault active \
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

Lists the currently active version of every Playbook series, across all series on the Gateway. Use this to confirm which version is live after an activation, to audit the state of the Vault or to verify that a `suggest-update` cycle promoted the right draft.

```
SERIES                              VERSION  SOURCE     UPDATED     NAME
──────────────────────────────────────────────────────────────────────────────────────────────────
pbs_connection_remediate            1.4      generated  2026-06-30  Idle Connection Pool Exhaustion Recovery
pbs_max_connections_triage          1.3      manual     2026-06-15  Max Connections Triage
pbs_wal_stale_slot                  1.2      system     2026-05-01  Stale Replication Slot Detection
```

The `SOURCE` column indicates how the active version entered the Vault:

| Source | Meaning |
|--------|---------|
| `manual` | Created directly via the API or imported |
| `generated` | Synthesised by `from-trace` / `suggest-update` and activated by an operator |
| `system` | Shipped with aiHelpDesk — read-only in the API |
| `imported` | Imported from Markdown, YAML or Ansible via the import endpoint |

`vault active` only shows system Playbooks that the Gateway is actually serving (i.e. `include_system=true` is the default). To hide system Playbooks and see only operator-managed series, filter them via the API directly: `GET /api/v1/fleet/playbooks?active_only=true&include_system=false`.

### vault history

```bash
faulttest vault playbook list <series-id> \   # the same as the older `faulttest vault history <series-id>`
  --gateway http://gateway:8080 \
  --api-key $HELPDESK_API_KEY
```

> This is the list of **what exists**. The word `history` now also names `vault playbook history`, the log of **what happened** (the activations and rollbacks): see [vault playbook](#vault-playbook).

Lists **every stored version** of a playbook series — active, inactive, system and generated — regardless of whether any runs have been recorded against them. This is the complete provenance ledger for a series and the primary way to discover playbook IDs for `vault diff <id1> <id2>`.

> **Not to be confused with the "Cert history" section** printed by [`vault accuracy`](#vault-accuracy) — that's the *stability cert's* own recertification trend for one fault (STABLE/CLEAN/attribution over time). This command is playbook-version provenance instead. Same word, different axis.

```
Version history for pbs_connection_remediate — 2 version(s)

ID              VERSION    SOURCE     CREATED     STATUS / NAME
──────────────────────────────────────────────────────────────────────────────────
pb_be8b5667     1.3        system     2026-05-01  * Connection Overload — Terminate Idle Sessions
pb_31575294     1.4        generated  2026-06-30  Connection Overload — Terminate Idle Sessions
  from=plr_0c58aa4f
```

`*` marks the currently active version. The `from=` line under a generated entry shows the playbook run ID that triggered `vault suggest-update` — the trace whose tool call sequence was synthesised into that version.

Use the `ID` column to compare any two versions:

```bash
faulttest vault diff pb_be8b5667 pb_31575294 --gateway ... --api-key ...
```

Unlike `vault versions`, which only shows versions that have accumulated run data, `vault history` shows the complete list immediately after seeding or activation — even before a single run has completed under the new version.

---

## The `from-trace` Endpoint

The Gateway endpoint that powers all auto-suggest paths:

```
POST /api/v1/fleet/playbooks/from-trace
Content-Type: application/json

{
  "trace_id":  "plr_0c58aa4f",
  "outcome":   "resolved",
  "series_id": "pbs_connection_remediate",
  "version":   "1.4"
}
```

| Field | Required | Description |
|-------|----------|-------------|
| `trace_id` | yes | Audit trace ID or playbook run ID (`plr_*`) to synthesise from |
| `outcome` | no | `"resolved"` (default) or `"escalated"` — shapes the synthesis prompt |
| `series_id` | no | Pin the draft to an existing series. When omitted a new `pbs_generated_*` series is created |
| `version` | no | Version string for the draft. When omitted, whatever the LLM emits is used (often blank) |
| `no_notes` | no | `true` leaves the series' [site notes](#vault-note) out of the prompt. Notes apply only to a draft pinned to a `series_id` |

The response carries   
* `notes_used` (the notes the draft was synthesized with) 
* `notes_warnings` (the notes could not be read, so the draft was built without them or the link could not be recorded) 
* `notes_checked`
* apart from the protocol `warnings`

`notes_checked` is `true` whenever the Gateway looked for the series' notes, whether or not it found any and `false` when it was told not to. A Gateway that predates site notes leaves the field out and a caller that sees it missing must not read the result as "this series has no notes": that Gateway builds the draft without notes that exist. `vault suggest-update` says so in that case.

`series_id` and `version` are set automatically by `vault suggest-update` — they exist so the CLI can ensure the draft lands in the right series with the right version without a separate PATCH call.

The Gateway:
1. Fetches tool execution events for `trace_id` from the `audit_events` table in auditd
2. **Fallback**: if `audit_events` returns empty for a `plr_*` ID, fetches from `GET /v1/fleet/playbook-runs/{id}/steps` instead and reformats the step records as `tool_execution` events. This covers the common case where agents emit step events under approval-request trace IDs (`ar_*`) rather than the run ID.
3. Passes the tool call sequence and outcome to the planner LLM
4. Synthesises a Playbook YAML draft with `name`, `description`, `playbook_type`, `problem_class`, `symptoms`, `guidance` and `escalation` fields
5. If `series_id` is provided, overrides the LLM's `series_id` with the caller's value; same for `version`
6. **Operational field preservation**: if `series_id` is provided, fetches the currently-active version of the series and copies all operational fields onto the draft, overriding whatever the LLM emitted. Fields preserved: `execution_mode`, `approval_mode`, `agent_name`, `transitions_to`, `escalates_to`, `entry_point`, `requires_evidence`, `permitted_tools`, `target_hints`, `playbook_type`. Only knowledge fields (`name`, `description`, `guidance`, `symptoms`, `escalation`, `problem_class`) come from the LLM synthesis. This prevents the LLM from inadvertently changing routing or execution mode based on patterns it observed in the trace.
7. **Protocol validation**: after field preservation, checks the draft against the structural rules declared by its `playbook_type`. Violations are returned as `warnings` in the response — the draft is still persisted but must be reviewed before activation. See [Protocol validation](#protocol-validation) below.
8. Auto-persists the draft as `source="generated"`, `is_active=false` (when auditd is configured)
9. Returns `{"draft": "...", "source": "...", "playbook_id": "pb_...", "warnings": [...]}` — `playbook_id` is empty when persistence is unavailable; `warnings` is omitted when the draft is clean

The synthesis prompt grounds the LLM in the actual sequence of tool calls made during the incident. This produces Playbooks that are specific to your environment's tool catalog and agent behavior rather than generic advice.

**Knowledge vs. operational fields.** The distinction matters because the two categories have different owners:

| Field category | Examples | Owner | Updated by `from-trace`? |
|---------------|----------|-------|--------------------------|
| Knowledge | `guidance`, `symptoms`, `escalation`, `name`, `description`, `problem_class` | LLM synthesis (from trace) | Yes |
| Operational | `execution_mode`, `approval_mode`, `agent_name`, `transitions_to`, `escalates_to`, `entry_point`, `requires_evidence`, `permitted_tools`, `target_hints`, `playbook_type` | Human operator | No — always preserved from the active version |

This means you can run `vault suggest-update` + `vault activate` without worrying that the LLM will silently change how the playbook executes or where it routes.

```bash
# Direct call — useful for testing or building on top of from-trace
curl -X POST http://gateway:8080/api/v1/fleet/playbooks/from-trace \
  -H "Authorization: Bearer $HELPDESK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{
    "trace_id":  "plr_0c58aa4f",
    "outcome":   "resolved",
    "series_id": "pbs_connection_remediate",
    "version":   "1.4"
  }'
```

### Protocol validation

Every draft that declares a `playbook_type` is checked against a set of structural invariants before the response is returned. Validation is **non-blocking** — the draft is persisted regardless, but `vault suggest-update` prints a warning section and the raw API response includes a `warnings` array.

The `playbook_type` field is the machine-readable declaration of which protocol a playbook follows. It is set in the playbook YAML (both the templates and all system playbooks ship with it) and is always preserved from the active version when `suggest-update` synthesises a new draft.

| `playbook_type` | Value |
|----------------|-------|
| `triage` | Read-only investigation; ends with HYPOTHESIS/FINDINGS/signal line |
| `remediation` | Corrective actions; gated on operator approval at each write step |
| *(empty)* | Legacy or runbook-style; no protocol validation applied |

**Triage checks** (`playbook_type: triage`):

| Check | What it catches |
|-------|-----------------|
| `name`, `series_id`, `description`, `guidance` non-empty | LLM that produces a skeleton with placeholder fields |
| `symptoms` ≥ 1 entry | Missing trigger conditions |
| `escalation` ≥ 1 entry | Missing guardrails |
| `execution_mode == "agent"` | LLM inadvertently writing `agent_approve` or `fleet` |
| `guidance` contains `FINDINGS:` | Structured findings line missing — gate cannot parse the outcome |
| `guidance` contains `TRANSITION_TO:` or `ESCALATE_TO:` | Signal line missing — the informed gate will stall |

**Remediation checks** (`playbook_type: remediation`):

| Check | What it catches |
|-------|-----------------|
| `name`, `series_id`, `description`, `guidance` non-empty | Skeleton with placeholder fields |
| `symptoms` ≥ 1 entry | Missing trigger conditions |
| `escalation` ≥ 1 entry | Missing safety guardrails |
| `execution_mode == "agent_approve"` | LLM inadvertently writing `agent` (no approval gates) |
| `guidance` does NOT contain `TRANSITION_TO:` or `ESCALATE_TO:` | Routing signals that belong only in triage playbooks |

When `vault suggest-update` detects warnings, it prints them before the activation hint:

```
⚠  Protocol warnings — review before activating:
   • guidance: missing FINDINGS: line — triage playbooks must emit structured findings
   • guidance: missing signal line — must end with TRANSITION_TO: <series_id> or ESCALATE_TO: <target|none>

Proposed draft saved as: pb_c7d3e1f2 (inactive, source=generated)
```

A draft with protocol warnings should not be activated until the guidance is corrected. The most common cause is the LLM synthesising a guidance section without the "Required output" block — this is handled automatically by the trailer preservation step (see operational field preservation above), but can still occur if the active version's guidance had no structured output section.

---

## Reviewing and Activating Drafts

All auto-generated drafts land as inactive (`is_active=false`). This is intentional — the human stays in the loop before anything is promoted to production use. No draft ever auto-activates, including drafts produced by `suggest-update`.

**See what's pending:**

```bash
# All inactive generated drafts — the primary review queue
faulttest vault drafts --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY

# All currently active versions — confirm state after activation
faulttest vault active --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

**Confirm a draft looks right** before activating:

```bash
curl -s http://gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1 \
  -H "Authorization: Bearer $HELPDESK_API_KEY" | jq '{name, version, series_id, guidance}'
```

**Activate a draft** (promotes it in its series, deactivates the previous active version atomically):

```bash
curl -X POST http://gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1/activate \
  -H "Authorization: Bearer $HELPDESK_API_KEY"
```

The response echoes the full Playbook object with `"is_active": true`. Verify the active set with `vault active` afterwards.

**Discard a draft** (if the proposal isn't useful):

```bash
curl -X DELETE http://gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1 \
  -H "Authorization: Bearer $HELPDESK_API_KEY"
```

**Purge orphan drafts** (drafts with `pbs_generated_*` series IDs, created before series-pinning was in place):

```bash
faulttest vault drafts --purge-orphans \
  --gateway http://gateway:8080 --api-key $HELPDESK_API_KEY
```

**Refine a draft** before activating:

```bash
curl -X PUT http://gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1 \
  -H "Authorization: Bearer $HELPDESK_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"guidance": "Updated guidance based on operator review..."}'
```

**The complete improvement cycle** from a drift signal to an activated new version:

```bash
# 1. Spot the drift
faulttest vault drift --since-days 90 --gateway $GW --api-key $KEY

# 2. Propose an update (trace auto-selected, version auto-incremented)
faulttest vault suggest-update --series-id pbs_connection_remediate \
  --gateway $GW --api-key $KEY

# 3. Review what was proposed
faulttest vault drafts --gateway $GW --api-key $KEY

# 4. Diff against current active version (guidance, escalation, execution_mode); --judge
#    stores a verdict on the draft, which vault activate requires (APPROVE) unless --force
faulttest vault diff pb_new_draft --judge --gateway $GW --api-key $KEY

# 5. Activate (--certify runs the stability batch on a test database and compares with the
#    version before; --baseline first certifies the version being replaced)
faulttest vault activate pb_new_draft --reason "why" --gateway $GW --api-key $KEY

# 6. Confirm active state
faulttest vault active --gateway $GW --api-key $KEY

# 7. Re-run the fault to generate v2 data
faulttest run --external --ids db-max-connections --remediate \
  --gateway $GW --api-key $KEY ...

# 8. See the before/after version comparison
faulttest vault list --gateway $GW --api-key $KEY
faulttest vault versions pbs_connection_remediate --gateway $GW --api-key $KEY
```

---

## Three Customer Workflows

### 1. Onboarding — linking your first Playbooks

When you first deploy aiHelpDesk, link each fault in the catalog to a Playbook series. This tells `faulttest vault list` which Playbooks should exist and enables the `PLAYBOOK NOT FOUND` detection:

```yaml
# In your custom fault catalog (or the built-in)
- id: db-max-connections
  remediation:
    Playbook_id: pbs_db_conn_pooling   # series_id of your Playbook
    verify_sql: "SELECT count(*) < 50 FROM pg_stat_activity"
    verify_timeout: "120s"
```

Then validate that all linked Playbooks exist on your deployment:

```bash
faulttest vault list \
  --gateway http://helpdesk-gateway:8080 \
  --api-key $HELPDESK_API_KEY
# → PLAYBOOK NOT FOUND entries show what still needs to be registered
```

### 2. Playbook acceptance — review and approve auto-generated drafts

After each `faulttest run --remediate` pass or resolved incident, check for pending drafts:

```bash
# See all pending drafts (generated, inactive, waiting for review)
faulttest vault drafts --gateway http://helpdesk-gateway:8080 --api-key $HELPDESK_API_KEY

# Review a specific draft
curl http://helpdesk-gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1 \
  -H "Authorization: Bearer $HELPDESK_API_KEY" | jq '{name, version, series_id, guidance}'

# Activate if it looks good
curl -X POST http://helpdesk-gateway:8080/api/v1/fleet/playbooks/pb_a3f9b2c1/activate \
  -H "Authorization: Bearer $HELPDESK_API_KEY"

# Confirm the right version is now active
faulttest vault active --gateway http://helpdesk-gateway:8080 --api-key $HELPDESK_API_KEY
```

Run the relevant fault again with `--remediate` after activation to confirm the newly promoted Playbook continues to achieve recovery:

```bash
faulttest run \
  --external --conn "host=staging-db ..." \
  --db-agent http://helpdesk-gateway:8080 \
  --ids db-max-connections \
  --remediate --gateway http://helpdesk-gateway:8080 --api-key $HELPDESK_API_KEY
```

### 3. Regression monitoring — catching drift before it becomes an incident

Run `faulttest` on a schedule (weekly CI job or cron) and use the Vault commands to monitor health over time:

```bash
# Weekly CI — run all external faults with remediation + notify Slack on completion
faulttest run \
  --external --conn "host=staging-db ..." \
  --db-agent http://helpdesk-gateway:8080 \
  --judge --judge-vendor anthropic --judge-model claude-haiku-4-5-20251001 \
  --remediation-judge \
  --remediate --gateway http://helpdesk-gateway:8080 --api-key $HELPDESK_API_KEY \
  --notify-url https://hooks.slack.com/services/xxx/yyy/zzz

# After a few weeks, check for drift
faulttest vault drift --since-days 90

# For a specific fault showing drift, compare against a recent trace
faulttest vault suggest-update \
  --series-id pbs_db_conn_pooling \
  --trace-id tr_latest_run \
  --gateway http://helpdesk-gateway:8080 --api-key $HELPDESK_API_KEY
```

The drift command identifies which Playbooks may need a guidance update. `suggest-update` then proposes the update based on what the agent actually did in the most recent successful run.

---

## Connection to Other Docs

| Document | What it covers |
|----------|---------------|
| [PLAYBOOKS.md](PLAYBOOKS.md) | Playbook schema, CRUD API, import formats, system Playbooks |
| [INCIDENTS.md](INCIDENTS.md) | What an Incident is; how real and injected Incidents feed the Vault; bundle anatomy |
| [PLAYBOOK_OPS.md](PLAYBOOK_OPS.md) | Operational best practices for authoring and running Playbooks |
| [FAULTTEST.md](FAULTTEST.md) | Full faulttest CLI reference, fault catalog, scoring, remediation |
| [FLEET.md](FLEET.md) | Fleet runner, job definitions, schema drift, planner |
| [API.md](API.md) | Full REST API reference including `/fleet/playbooks/from-trace` |
| [JUDGMENT_LAYER.md](JUDGMENT_LAYER.md) | What to do when `vault suggest-update` produces `NEEDS_REVIEW`; the manual improvement path; the specific role of human judgment in the flywheel |
