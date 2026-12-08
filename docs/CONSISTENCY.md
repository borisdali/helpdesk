# aiHelpDesk Triage Consistency Certification

LLM-based diagnosis has two distinct quality dimensions that must both hold for production use:
**accuracy** (does the agent identify the correct root cause?) and **consistency** (does it give
the same answer on repeated runs of the same fault?). 

The [Operational SRE/DBA Flywheel](VAULT.md#the-operational-sredba-flywheel)
measures accuracy continuously through Vault signals: resolution rates, operator feedback,
calibration curves. 

Consistency is measured differently: it is a *pre-production gate*, a
certification you run before a playbook enters the live rotation and re-run whenever the
model or playbook changes significantly.

As of v0.24.0, this is no longer only operator discipline: the gateway itself enforces it for
real (non-faulttest) incidents. A playbook whose series has no `STABLE`+`CLEAN`+attribution-consistent
cert on record for the current model is gated by default (`gate_reason: "trust_not_earned"`) rather than
auto-chaining — see [PLAYBOOKS.md's warning signals reference](PLAYBOOKS.md#warning-signals-reference)
and [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis). Attribution consistency joined
this gate in v0.25.0 — see [ATTRIBUTION_CERTS.md §9's "Gating real incidents"](ATTRIBUTION_CERTS.md#9-the-clean-axis)
for the live-confirmed gap that motivated it.

This page describes the Consistency Certification system: what it certifies, how it works
mechanically, how it relates to the other quality signals in the flywheel and how to run
it on each deployment platform.

---

## Table of Contents

1. [Why Consistency is a separate signal from Accuracy](#1-why-consistency-is-a-separate-signal-from-accuracy)
2. [Where certification fits in the flywheel](#2-where-certification-fits-in-the-flywheel)
3. [What a stability cert contains](#3-what-a-stability-cert-contains)
   - [Attribution fields (v0.21.0)](#attribution-fields-v0210)
   - [CLEAN axis fields (v0.24.0)](#clean-axis-fields-v0240)
   - [Confirmed-evidence field (v0.27.0)](#confirmed-evidence-field-v0270)
   - [Versioning & history fields (v0.25.0)](#versioning--history-fields-v0250)
4. [STABLE vs. UNSTABLE: the criteria](#4-stable-vs-unstable-the-criteria)
5. [Running a certification](#5-running-a-certification)
   - [From source (make recertify)](#51-from-source-make-recertify)
   - [Host / VM (binary)](#52-host--vm-binary)
   - [Docker Compose (binary + auto-db)](#53-docker-compose-binary--auto-db)
   - [Kubernetes (Helm / CronJob)](#54-kubernetes-helm)
6. [Reading the per-run output](#6-reading-the-per-run-output)
7. [Viewing certification results](#7-viewing-certification-results)
   - [vault list — STABLE column](#71-vault-list--stable-column)
   - [vault accuracy — full cert detail](#72-vault-accuracy--full-cert-detail)
   - [Cert history and regression alerts](#73-cert-history-and-regression-alerts)
8. [When to re-certify](#8-when-to-re-certify)
9. [Relationship to other quality signals](#9-relationship-to-other-quality-signals)

---

## 1. Why Consistency is a separate signal from Accuracy

Consider two playbooks, each tested 5 times against the same injected fault:

| Playbook | Run results | Pass rate | Confidence range |
|----------|-------------|-----------|-----------------|
| A | PASS PASS PASS FAIL PASS | 80% | 88–95% (7pp) |
| B | PASS PASS PASS PASS PASS | 100% | 62–97% (35pp) |

Playbook B has a perfect pass rate but a 35-percentage-point confidence spread. That means the agent's
certainty in its own answer swings wildly between runs. In production, that variance translates
to inconsistent gate decisions (sometimes `auto-approve`, sometimes `escalate`), inconsistent
operator-facing explanations and unreliable calibration data. Playbook A is more honest and
more operationally predictable, even though it sometimes fails.

The deeper issue: **you cannot build a meaningful calibration curve without consistent inputs**.
The [`vault calibration`](VAULT.md#vault-calibration) command shows whether confidence bands track actual
accuracy, but if the confidence for the same fault varies 35pp across runs, the band→accuracy
mapping is noise rather than signal. 

> **Consistency certification is what licenses a playbook to contribute clean data to the calibration loop.**

Accuracy and consistency are also independent of each other in ways that matter:

- **Consistently correct** — stable, production-ready.
- **Consistently wrong** — reliable in a bad way; at least you know what you have and you can fix
  the playbook with a concrete target.
- **Inconsistently correct** — the most dangerous posture for production: passes QA by chance,
  fails under different phrasing or slightly different DB state.
- **Inconsistently wrong** — clearly not ready; cert will show UNSTABLE immediately.

---

## 2. Where certification fits in the flywheel

The [Operational SRE/DBA Flywheel](VAULT.md#the-operational-sredba-flywheel) describes the
accuracy feedback loop: fault → diagnosis → remediation → operator feedback → library improves.
Consistency certification is the *pre-promotion gate* that sits at the left edge of that loop,
before a playbook enters live rotation:

```
  ┌───────────────────────────────────────────────────────────────────────────────┐
  │                                                                               │
  │                  ┌─── CONSISTENCY GATE ───────────────────┐                   │
  │                  │                                        │                   │
  │   author or      │  faulttest run --repeat N              │  certified        │
  │   update    ───► │  inject → diagnose → score (×N)   ───► │  STABLE ──────►   │
  │   Playbook       │  post stability cert to auditd         │                   │
  │                  │                                        │  UNSTABLE ────►   │
  │                  └────────────────────────────────────────┘  fix, retry       │
  │                                                                               │
  │         ▼  STABLE cert issued                                                 │
  │                                                                               │
  │         Fault              Agent diagnoses             Playbook               │
  │   (injected or real) ──► + chain of thought ─────── ► remediates              │
  │          ▲                  captured                    │                     │
  │          │                                              │                     │
  │          │                           Operator confirms  ▼                     │
  │   Library improves  ◄── Human      ◄── diagnosis     Draft auto-saved         │
  │   (accuracy rises)      approves       correct?      to Vault                 │
  │                         (Vault review)  │                                     │
  │                                    accuracy_rate                              │
  │                                    feeds vault calibration                    │
  │                                                                               │
  └───────────────────────────────────────────────────────────────────────────────┘
```

The key point: **only STABLE playbooks should feed the accuracy and calibration signals**. An
unstable playbook produces variance in the accuracy signal that looks like measurement error
rather than real model or playbook quality. The consistency gate filters this out before the
data enters the flywheel.

In practice, a typical workflow is:

1. Author or update a triage playbook.
2. Run `make recertify FAULT_IDS=db-lock-contention` (or the platform-specific equivalent) with
   `--repeat 5`.
3. If STABLE: promote the playbook to active (`POST /api/v1/fleet/playbooks/{id}/activate`).
4. Let real incidents or `faulttest` gateway runs accumulate accuracy data.
5. When the model or playbook changes significantly: re-certify before promoting the new version.

### Certification scope: every hop in a chain, not just the entry point (v0.26.0)

A `fault_stability_cert` used to be attributed only to a **fault's designated entry-point
series** (`diagnosis_playbook_series_id` in the catalog) — never to an intermediate or
remediation playbook reached partway through a chain. Concretely: a fault whose entry point is
`pbs_connection_triage`, but whose chain runs `pbs_connection_triage →
pbs_sysadmin_host_triage → pbs_k8s_pod_crash_triage`, used to only ever certify
`pbs_connection_triage`. The downstream hops could never earn a cert of their own, no matter how
many `--repeat` batches exercised them as part of that chain — `pbs_sysadmin_host_triage`,
concretely, never appears as any fault's own `diagnosis_playbook_series_id` anywhere.

As of v0.26.0, `faulttest run --repeat N --approval-mode=force` now also fetches each rep's
incident narrative (`GET /api/v1/incidents/{run_id}`) to discover every distinct series the
chain actually passed through — every `Escalations[]` hop and the terminal `Remediation`
playbook, not just the entry point — and posts a separate `fault_stability_cert` for each one,
keyed by that hop's own series (a synthetic `fault_id` like
`<entry-point-fault-id>::hop:<series-id>` distinguishes it from the entry point's own cert; the
primary key is `(fault_id, diagnosis_model)`, not `playbook_series_id`, so multiple certs
correctly share a series exactly the way `trustNotYetEarnedForceGate` already expected). A hop
"passes" a rep when it reaches a valid non-error outcome (resolved, escalated or transitioned —
not stuck/unknown/abandoned); reps where a *different*, legitimate gate paused the chain
(`gate_pending`) don't count either way. Attribution consistency for a hop is code-derived, not
LLM-classified: did it hand off to the same next target across every rep (or, for the terminal
remediation hop, trivially always-consistent — there's no distinct per-run decision for it to
diverge on).

**Prerequisite**: this requires `--approval-mode=force` (or a target playbook already configured
for `session`/`auto`) so the gateway actually auto-chains past the first hop — `faulttest`'s
`skip_trust_gate=true` only bypasses the *trust* gate, not this separate check (`canAutoChain`,
`cmd/gateway/playbooks.go`). Without it, `--repeat` still only certifies the entry-point series,
same as before this feature; `faulttest` warns once when this is the case.

**Discoverability**: `vault list`/`status`/`drift` iterate the catalog's own fault list, so they
never surface hop certs (their synthetic fault_id appears nowhere in the catalog). Use
`vault hop-certs <series-id>` to look up every cert on record for a series directly, entry-point
or hop.

If a gate response's `gate_reason` still includes `trust_not_earned` for a chain-only playbook
after running `--repeat --approval-mode=force` through a fault that exercises it, check
`vault hop-certs <series-id>` to see its actual track record — it may genuinely be unstable or
dirty (a real finding), not structurally uncertifiable.

---

## 3. What a stability cert contains

Each certification run posts a `FaultStabilityCert` record to auditd via
`POST /api/v1/fleet/fault-stability` (proxied through the Gateway). Upserts overwrite the
previous cert for the same `(fault_id, diagnosis_model)` — the cert table itself always holds
just the latest run. As of v0.25.0, every upsert *also* appends a snapshot to an append-only
history log rather than only overwriting — see
[Versioning & history fields](#versioning--history-fields-v0250) below.

| Field | Type | Description |
|-------|------|-------------|
| `fault_id` | string | Fault catalog ID (e.g. `db-lock-contention`) |
| `fault_name` | string | Human-readable fault name |
| `playbook_series_id` | string | Triage playbook series used (e.g. `pbs_lock_chain_triage`) |
| `diagnosis_model` | string | Agent model that generated the diagnoses (e.g. `claude-sonnet-4-6`); the subject of the cert |
| `judge_model` | string | Eval judge model, if `--judge` was used; empty otherwise |
| `n_runs` | int | Number of inject→diagnose→teardown cycles run |
| `pass_rate` | float | Fraction of runs that passed (0.0–1.0) |
| `conf_range_pp` | int | Confidence spread in percentage points (max−min, passing runs only) |
| `is_stable` | bool | `true` if STABLE criteria are met |
| `tested_at` | timestamp | When the cert was issued |

The `diagnosis_model` field is intentional: a cert issued against `claude-sonnet-4-6` does not
automatically transfer to a newer model release. See [When to re-certify](#8-when-to-re-certify).

### Attribution fields (v0.21.0)

Five additional columns capture conclusion stability — whether the agent reached the same root-cause attribution across all N runs. See [ATTRIBUTION_CERTS.md](ATTRIBUTION_CERTS.md) for the full treatment.

| Field | Type | Description |
|-------|------|-------------|
| `primary_attribution` | string | Plurality root-cause class across cert runs; `UNKNOWN` when classifier couldn't match or was unavailable |
| `attribution_consistent` | bool | `true` when all N runs attributed to the same non-`UNKNOWN` class |
| `attribution_distribution` | JSON | Per-class run count, e.g. `{"connection-pool-saturation":3,"connection-pool-leak":2}` |
| `judge_spread` | float | Std dev of `diagnosis_score` across runs; only meaningful when `attribution_consistent=true` |
| `taxonomy_version` | string | Semver version of `root_cause_classes` used for this cert (e.g. `"1.0"`) |

These fields are populated when `HELPDESK_API_KEY` is available at cert time and the triage playbook has `root_cause_classes` defined. When absent, the cert behaves identically to pre-v0.21.0.

Stability certs are stored with a composite primary key of `(fault_id, diagnosis_model)`. This means running the consistency suite against two different models produces two independent cert records — neither overwrites the other. `vault accuracy` and `vault versions` show model-annotated certs so you can compare stability across model generations side by side. When you upgrade the diagnosis model, re-running the consistency suite against the new model creates new cert rows without touching the existing ones.

### CLEAN axis fields (v0.24.0)

Three additional columns capture a fourth, independent axis — whether any run tripped a *verified*, code-derived warning signal (not the self-reported confidence the outcome/conclusion axes above are built from). See [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis) for the full treatment, including exactly which seven signals count and which four are deliberately excluded.

| Field | Type | Description |
|-------|------|-------------|
| `warning_count` | int | Number of the cert's N runs that tripped a verified warning signal |
| `is_clean` | bool | `true` only when `warning_count == 0` — zero-tolerance, no percentage threshold |
| `warning_distribution` | JSON object | Per-type run count, mirroring `attribution_distribution`'s shape: `{"objective_evidence:pod_restarted": 1, "protocol_violation": 2, "target_drift": 1, "mismatch": 1, "evidence_coverage_gap": 1, "evidence_unconfirmed": 1, "unverified_evidence": 1}`. The `objective_evidence` bucket is signal-keyed when the response carries `objective_evidence_signals`, falling back to the flat `objective_evidence` bucket for older responses; `mismatch` stays a flat bucket always (arbitrary tool names, not a small fixed vocabulary). `evidence_coverage_gap`/`evidence_unconfirmed` (v0.28.0) are the fault catalog's own declared-signal check, split into "never fired" vs. "fired but unconfirmed" — distinct from the `objective_evidence` bucket above, which tracks the production force-gate instead. `unverified_evidence` (v0.28.0, content-provenance — [FABRICATION_DETECTION.md's Layer 3](FABRICATION_DETECTION.md#layer-3--content-provenance-verification)) is different again: applies to any run, not just faulttest catalog faults and checks a quote is real rather than a value is correct; scoped to the report's primary/root-cause hypothesis specifically (see below). Shown via `vault accuracy`'s `Signal types:` line; not shown in `vault list`. A sibling bucket, `unverified_evidence_secondary` (same v0.28.0 pass), tracks the identical check for hypotheses the model itself *rejected* — visible in this same distribution, but deliberately does **not** count toward `warning_count`/`is_clean`: found live, a rejected hypothesis's invented detail was permanently withholding CLEAN from an otherwise correctly-attributed, STABLE diagnosis. |

`is_stable` and `is_clean` are independent booleans on the same row — a cert can be any combination of the two. This axis also has a second purpose the other three don't: `cmd/gateway/playbooks.go`'s `trustNotYetEarnedForceGate` requires `is_stable`, `is_clean`, *and* `attribution_consistent` (§3) across every cert for a playbook series before a real (non-faulttest) run of that series is allowed to auto-chain unattended — the same three-condition bar is exposed as `FaultStabilityCert.EarnsTrust()` so both the gateway's real-time gate and the cert store's own regression detection (below) read the identical fact, not two independently-maintained copies of it.

### Confirmed-evidence field (v0.27.0)

| Field | Type | Description |
|-------|------|-------------|
| `confirmed_distribution` | JSON object | `warning_distribution`'s positive counterpart: per-signal run count of objective evidence that fired *and* was confirmed by the run's own response — e.g. `{"objective_evidence:oom_killed": 4}`. Not a warning signal and not counted toward `warning_count`/`is_clean` — proof the model saw and cited the real data, not a concern. Without this field, a cert with zero warnings can't distinguish "objective evidence never fired" from "it fired and was always correctly confirmed." Shown via `vault accuracy`'s `Confirmed:` line, directly under `Signal types:`. See [OBJECTIVE_EVIDENCE.md §4](OBJECTIVE_EVIDENCE.md#4-confirming-a-signal-the-confirmation-registry) for how a signal earns confirmed vs. unconfirmed status. |

### Versioning & history fields (v0.25.0)

Answers a question a snapshot cert alone can't: *does a certified playbook still hold a month
later?* Two new columns plus one new table close the two real gaps this required — a playbook
being edited out from under an existing cert with nothing to flag it and a cert's trend over
time being invisible (only "what does it say right now," never "did it change and when").

| Field | Type | Description |
|-------|------|-------------|
| `playbook_version` | string | The playbook's `version` field at the moment this cert was earned, fetched from the gateway at cert-post time. Empty for certs recorded before v0.25.0 — treated as "unknown," never as "fresh." |
| `playbook_updated_at` | timestamp | The playbook's `updated_at` at the same moment, for the same staleness comparison. |
| `playbook_id` | string | The playbook's concrete `pb_*` version ID at the same moment — as opposed to `playbook_version`'s human-readable number, this is the exact ID `vault diff` takes as an argument. Same non-key treatment and "empty means unknown" semantics as the other two. |

None of the three is part of the composite primary key — editing a playbook does not fork the cert
into a new row, it just leaves the existing row referencing a version that's no longer current.
`vault accuracy <fault-id>` compares the stored `playbook_version` against the playbook's live
current version on every lookup and warns when they differ:

```
  ⚠ cert was earned against playbook version 1.2, current version is 1.4 — consider re-running --repeat to refresh
```

When `playbook_id` is also known on both sides (the cert's stored ID and the currently active
one), that warning is followed by a ready-to-run comparison instead of leaving "the playbook
changed" as an assertion with nothing to act on:

```
    See what changed: faulttest vault diff pb_be8b5667 pb_31575294
```

or, for a cert that predates version tracking entirely:

```
  ⚠ playbook version unknown — cert predates version tracking; cannot detect staleness against playbook edits
```

**`fault_stability_cert_history`** is a separate, append-only table — every `Upsert` writes the
new snapshot to `fault_stability_cert` (overwriting, as before) *and* appends an identical
snapshot, timestamped, to this table (never overwriting). Same columns as the cert itself, keyed
the same way by `(fault_id, diagnosis_model)`, queried via `GET
/api/v1/fleet/fault-stability/{faultID}/history?diagnosis_model=<model>&limit=<n>` (default limit
10, most recent first). See [§7.3](#73-cert-history-and-regression-alerts) for how this surfaces
in `vault accuracy`.

**Regression detection.** `Upsert` is transactional: it reads the fault+model's prior cert (if
any) before writing the new one and reports whether the pair straddled a transition from
`EarnsTrust()==true` to `EarnsTrust()==false` — i.e. whether this specific recertification is the
moment a playbook stopped meeting the STABLE+CLEAN+attribution-consistent bar it previously met.
Never having earned trust isn't a regression *from* trust (there's no prior state to fall from),
and staying not-earning isn't either — only an actual trust → no-trust transition counts. When
`faulttest run --repeat N` detects this, it fires the same `--notify-url` webhook mechanism
already used for end-of-run reports (see [§7.3](#73-cert-history-and-regression-alerts)), but
immediately — a trust regression is worth knowing about the moment it's found, not after every
other fault in a possibly-long batch finishes.

---

## 4. STABLE vs. UNSTABLE: the criteria

A cert is STABLE if **both** conditions hold:

1. **Pass rate ≥ 80%** — at least 4 out of 5 runs produce a correct diagnosis.
2. **Confidence range ≤ 30pp** — the agent's stated certainty on passing runs varies by no more
   than 30 percentage points (e.g. 72–98% = 26pp ✓, 60–97% = 37pp ✗).

Condition 2 is evaluated on **passing runs only** and only when confidence data is present.
If the playbook or model does not emit a `CONFIDENCE:` value, the confidence criterion is
skipped — only pass rate determines stability. This avoids penalising playbooks that simply
don't expose a confidence score.

**Why 80% and 30pp?**

- 80% pass rate allows for one failure in five runs, which is realistic for faults that depend
  on timing (lock chains, replication lag). A single flaky run shouldn't block certification;
  two flaky runs in five should.
- 30pp confidence range is wide enough to accommodate natural LLM variance on genuinely
  ambiguous faults, but narrow enough to catch playbooks where the agent is randomly picking
  between two hypotheses. A 90±15pp swing on the same fault suggests the diagnosis is not
  structurally grounded.

Protocol violations (agent omitted required `TRANSITION_TO`/`ESCALATE_TO` signal) are tracked
separately in `protocol_violations` on the stability report and cap that run's score at 75% —
which typically causes a FAIL, contributing to a lower pass rate.

This is a certification-time signal, computed by aggregating a `faulttest run --repeat N`
calibration batch — not the same mechanism as the live gateway's own protocol-violation
fallback gate, which fires per real request (see [`PLAYBOOKS.md`'s Decision flow
diagram](PLAYBOOKS.md#decision-flow)). Both use the same phrase for the same underlying
agent behavior (omitting a required handoff signal), but one scores a batch of controlled
test runs after the fact; the other manufactures a `pending_gate` on a single live request,
and only when that request already set `gate_escalation`+`remediation_series_id`.

---

## 5. Running a certification

Certification runs the full inject → diagnose → teardown cycle N times per fault (default: 5)
and posts a stability cert after each fault completes. Remediation is skipped in repeat mode —
consistency certification is purely about diagnosis stability.

### 5.1 From source (`make recertify`)

The simplest path during development or CI. Requires the source tree and `go`.

```bash
# Certify all 17 external-compatible faults (≈85 LLM calls, 30–40 min):
export FAULTTEST_GATEWAY_URL=http://localhost:8080
make recertify

# Database faults only (≈55 LLM calls):
make recertify CATEGORIES=database

# Single fault — fastest sanity check after a playbook edit:
make recertify FAULT_IDS=db-lock-contention RECERTIFY_REPEAT=3

# Custom number of runs:
make recertify RECERTIFY_REPEAT=10
```

`make recertify` starts the local test database automatically, runs all matching faults in
sequence and finishes with a `vault list` showing the STABLE column.

Additional variables:

| Variable | Default | Description |
|----------|---------|-------------|
| `FAULTTEST_GATEWAY_URL` | *(required)* | Gateway URL |
| `FAULTTEST_CONN_STR` | local test DB | Injection DSN (connection to the test database) |
| `FAULTTEST_AGENT_CONN_STR` | `faulttest-db` | Alias sent to the agent in prompts |
| `FAULTTEST_API_KEY` | `$HELPDESK_CLIENT_API_KEY` | Gateway API key |
| `FAULTTEST_INFRA_CONFIG` | — | Path to `infrastructure.json` for safety-tag check |
| `RECERTIFY_REPEAT` | `5` | Runs per fault |
| `CATEGORIES` | all external | Comma-separated categories (`database`, `kubernetes`) |
| `FAULT_IDS` | all external | Comma-separated fault IDs; overrides `CATEGORIES` |

### 5.2 Host / VM (binary)

Customers on host deployments (systemd) use the `faulttest` binary directly. `--auto-db`
handles the test database — it spins up a temporary PostgreSQL container via Docker and tears
it down when the run completes. No separate database setup needed.

```bash
faulttest run \
  --auto-db \
  --external \
  --via-gateway \
  --gateway http://localhost:8080 \
  --api-key $HELPDESK_CLIENT_API_KEY \
  --repeat 5 \
  --approval-mode force \
  --agent-model $HELPDESK_MODEL_NAME
```

`--agent-model` annotates the cert with the name of the model being certified. It defaults to the
`HELPDESK_MODEL_NAME` environment variable. Omitting it leaves `diagnosis_model` blank in the cert,
which makes it harder to distinguish certs across model upgrades.

Filter to specific categories or faults:

```bash
# Database faults only:
faulttest run --auto-db --external --via-gateway \
  --gateway http://localhost:8080 --api-key $KEY \
  --repeat 5 --approval-mode force \
  --categories database

# Single fault:
faulttest run --auto-db --external --via-gateway \
  --gateway http://localhost:8080 --api-key $KEY \
  --repeat 5 --approval-mode force \
  --ids db-lock-contention
```

If Docker is not available on the host, supply your own test database connection:

```bash
faulttest run \
  --external \
  --via-gateway \
  --gateway http://localhost:8080 \
  --api-key $HELPDESK_CLIENT_API_KEY \
  --conn "host=test-db port=5432 dbname=testdb user=postgres password=..." \
  --agent-conn test-db \
  --repeat 5 \
  --approval-mode force
```

### 5.3 Docker Compose (binary + auto-db)

Docker Compose deployments run `faulttest` on the host (the binary is included in the release
bundle). `--auto-db` works the same way as on host/VM:

```bash
faulttest run \
  --auto-db \
  --external \
  --via-gateway \
  --gateway http://localhost:8080 \
  --api-key $HELPDESK_CLIENT_API_KEY \
  --repeat 5 \
  --approval-mode force
```

To point the agent at the gateway's internal alias for the test database (so the agent sees
the same name it would during a real incident):

```bash
faulttest run \
  --auto-db \
  --external \
  --via-gateway \
  --gateway http://localhost:8080 \
  --agent-conn faulttest-db \
  --repeat 5 \
  --approval-mode force \
  --agent-model $HELPDESK_MODEL_NAME
```

### 5.4 Kubernetes (Helm)

On Kubernetes, `--auto-db` is not available (no Docker socket in the pod). The Helm chart
ships a dedicated `recertify` CronJob
(`deploy/helm/helpdesk/templates/recertify-cronjob.yaml`) that connects to a test database
already running in the cluster. `--emit-and-wait` and `--approval-mode force` are baked in —
no TTY required.

**Enable the weekly CronJob** (runs every Sunday 03:00 UTC by default):

```yaml
# values.yaml or --set overrides
recertify:
  enabled: true
  conn: "host=test-postgres.helpdesk.svc port=5432 dbname=testdb user=postgres"
  dbPasswordSecret:
    name: pg-cluster-app    # K8s Secret holding the DB password
  gatewayAPIKeySecret: helpdesk-secrets
```

```bash
helm upgrade helpdesk deploy/helm/helpdesk \
  --reuse-values \
  -f recertify-values.yaml
```

**Run immediately** (one-shot, without waiting for the schedule):

```bash
kubectl create job --from=cronjob/helpdesk-recertify helpdesk-recertify-now \
  -n helpdesk
kubectl logs -n helpdesk -l job-name=helpdesk-recertify-now --follow
```

**Certify a specific fault only** (after a targeted playbook edit):

```yaml
recertify:
  enabled: true
  ids: "db-lock-contention"
  conn: "host=test-postgres.helpdesk.svc port=5432 dbname=testdb user=postgres"
  dbPasswordSecret:
    name: pg-cluster-app
  gatewayAPIKeySecret: helpdesk-secrets
```

**Key values** (`recertify.*`):

| Key | Default | Description |
|-----|---------|-------------|
| `enabled` | `false` | Deploy the CronJob |
| `schedule` | `"0 3 * * 0"` | Cron schedule (weekly Sunday 03:00 UTC) |
| `repeat` | `5` | Cycles per fault (drives STABLE/UNSTABLE verdict) |
| `ids` | `""` | Comma-separated fault IDs; empty = all external-compatible |
| `categories` | `""` | Comma-separated categories; empty = all |
| `conn` | `""` | Test database connection string (required) |
| `agentConn` | `"faulttest-db"` | Connection alias sent to the agent in prompts |
| `judge` | `false` | Enable LLM-as-judge scoring |
| `gatewayAPIKeySecret` | `""` | K8s Secret name for `HELPDESK_CLIENT_API_KEY` |
| `dbPasswordSecret.name` | `""` | K8s Secret name for DB password (`PGPASSWORD`) |
| `ttlSecondsAfterFinished` | `172800` | Job retention (48 h) |

The CronJob reuses the `faulttest` ServiceAccount (created when `faulttest.rbac.create=true`),
so no additional RBAC is needed.

> **Note on the test database.** The `faulttest-db` PostgreSQL instance used for certification
> should be a dedicated, non-production database. All faults in the external-compatible catalog
> use standard SQL injection (no OS-level or container-level commands) and restore the database
> to its pre-fault state on teardown, but production databases must never be used as injection
> targets. The `--infra-config` safety check enforces this: only databases with a `test` or
> `chaos` tag in `infrastructure.json` are permitted as injection targets.

---

## 6. Reading the per-run output

During a certification run, faulttest prints a compact one-liner per repetition:

```
--- Testing: Lock contention / deadlock (db-lock-contention) — 5 runs ---

  Run 1/5
  [PASS] score=95%
         [PRIMARY 92%] Transaction lock chain — pg_sleep blocking root holder
         [REJECTED 8%] Deadlock — mutual wait cycle

  Run 2/5
  [PASS] score=88%
         [PRIMARY 89%] Transaction lock chain — pg_sleep blocking root holder

  Run 3/5
  [FAIL] score=55% protocol-violation
         [PRIMARY 60%] Table-level lock — DDL statement blocked by open transaction

  Run 4/5
  [PASS] score=91%
         [PRIMARY 94%] Transaction lock chain — pg_sleep blocking root holder

  Run 5/5
  [PASS] score=90%
         [PRIMARY 91%] Transaction lock chain — pg_sleep blocking root holder

Stability Report: db-lock-contention
  Runs:               5  (4 passed, 1 failed)
  Pass rate:          80.0%  [threshold: ≥80%]   ✓
  H1 confidence:      89–94%  (range: 5pp)  [threshold: ≤30pp]  ✓
  H1 conf mean:       91.5%
  Protocol violations: 1
  Verdict:            STABLE
```

The per-hypothesis lines use the same format as single-run triage output:
- `[PRIMARY X%]` — the agent's top hypothesis with its stated confidence.
- `[REJECTED X%]` — a hypothesis the agent considered and ruled out, with the rejection reason.
- `[X%]` — a secondary hypothesis without explicit rejection.

`protocol-violation` appears when the agent omitted a required `TRANSITION_TO` or `ESCALATE_TO`
signal. The run is scored at most 75%, which typically causes a FAIL and counts toward the
`Protocol violations` tally in the stability report.

---

## 7. Viewing certification results

### 7.1 `vault list` — STABLE column

```bash
faulttest vault list --gateway http://gateway:8080
```

```
FAULT                          PLAYBOOK                   LAST TEST    STATUS  SCORE  STABLE       ACCURACY
-----------------------------------------------------------------------------------------------------------------
db-max-connections             pbs_db_conn_pooling        2026-06-20   PASS    95%    STABLE(5)    100% (4/4)
db-lock-contention             pbs_lock_chain_triage      2026-06-20   PASS    91%    STABLE(5)    –
db-idle-in-transaction         pbs_db_idle_txn            2026-06-15   PASS    88%    UNSTABLE(5)  –
db-high-cache-miss             pbs_cache_miss_triage      (never)      -       –      —            –
db-table-bloat                 pbs_vacuum_triage          2026-06-01   PASS    90%    STABLE(5) 21d –
```

| STABLE column | Meaning |
|---------------|---------|
| `STABLE(N)` | Certified STABLE in the last N runs |
| `STABLE(N) Xd` | STABLE but cert is X days old (shown after 14 days as an age reminder) |
| `STABLE(N)  attr=<class>` | Outcome-stable and conclusion-stable: all N runs attributed to the same root-cause class |
| `STABLE(N)  attr=<class>(split)` | Outcome-stable but conclusion-unstable: runs attributed to different classes within the same taxonomy |
| `STABLE(N)  ⚠2/5 warnings` | Outcome-stable but dirty on the CLEAN axis: 2 of the cert's 5 runs tripped a verified warning signal. See [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis). |
| `UNSTABLE(N)` | Certified UNSTABLE in the last N runs — playbook needs attention |
| `—` | No certification run has been posted for this fault |

The `attr=` label appears only when the playbook's `root_cause_classes` field is populated and the attribution API key is available during certification. When absent, output is identical to pre-v0.21.0. The `⚠N/M warnings` suffix appears whenever `is_clean=false`; it can appear alongside or independent of the `attr=` label — the two axes are unrelated.

### 7.2 `vault accuracy` — full cert detail

When called with a fault ID (rather than a playbook series ID), `vault accuracy` shows the
full stability cert alongside the accuracy breakdown:

```bash
faulttest vault accuracy db-lock-contention --gateway http://gateway:8080
```

```
Accuracy: db-lock-contention → pbs_lock_chain_triage
  At-gate feedback:      4 runs   75% accurate (3/4)
  Post-incident:         2 runs  100% accurate (2/2)
  Combined:              6 runs   83% accurate

Triage consistency
  Fault         : db-lock-contention  (Lock contention / deadlock)
  Verdict       : STABLE
  Runs          : 5
  Pass rate     : 80%
  Conf range    : 5pp  (primary hypothesis, passing runs only)
  Clean         : yes
  Playbook      : pbs_lock_chain_triage
  Diagnosis model: claude-sonnet-4-6
  Judge model   : claude-haiku-4-5-20251001
  Tested at     : 2026-06-20 03:14 UTC  (1 days ago)
```

`Diagnosis model` is the agent model whose output was certified (set via `--agent-model` or
`HELPDESK_MODEL_NAME`). `Judge model` appears only when `--judge` was used during certification.
If no feedback has been submitted yet for the fault, `vault accuracy` still shows the cert block
rather than returning early — the consistency signal is available independently of accuracy data.

When `Clean` is `no`, a `Signal types:` line appears directly underneath, breaking down
`warning_distribution` by type — the aggregate count in `Clean` alone can't tell you which of
the seven CLEAN-blocking signals fired (`unverified_evidence`/`unverified_evidence_secondary` can
also appear in this same line when they fire, but neither one is what made `Clean` say `no` — see
[ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis)). As of v0.25.0, each entry is also annotated against the cert's total run
count: `(predictable)` when the signal fired on *every* run (structurally baked into this
fault/playbook/model combination — not fixable by prompting, chasing it with guidance changes is
a dead end) vs. `(varies)` when it fired on some but not all otherwise-identical runs (the case
actually worth investigating):

```
  Clean         : no  (2/5 run(s) tripped a verified warning signal)
  Signal types  : objective_evidence:pod_restarted=1(varies), protocol_violation=1(varies)
```

A predictable signal looks like this instead — worth knowing at a glance that no amount of
re-running or prompt tuning will change it:

```
  Clean         : no  (5/5 run(s) tripped a verified warning signal)
  Signal types  : target_drift=5(predictable)
```

`unverified_evidence`/`unverified_evidence_secondary` are the one exception to "`Signal types:` only
appears when `Clean` is `no`" — as of 2026-09-08 neither is CLEAN-blocking (see
[ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis)), so they can appear in this line
*alongside* `Clean: yes`:

```
  Clean         : yes
  Signal types  : objective_evidence:replica_disconnected=3(predictable), unverified_evidence=2(varies)
```

Read this the same way as any other `(predictable)`/`(varies)` entry — `(varies)` here is ordinary
background noise worth ignoring on a per-occurrence basis; `(predictable)` is worth a look. See
ATTRIBUTION_CERTS.md §9's own worked example (a live 5-quote spot-check: four benign, one a genuine
paraphrase-cited-as-verbatim catch) for what "worth a look" actually turns up in practice.

A `Confirmed:` line (v0.27.0) can appear alongside — or instead of — `Signal types:`,
independent of whether the cert is `Clean`. It's `warning_distribution`'s positive counterpart:
objective evidence that fired *and* was demonstrably accounted for by the response, not a
warning. A cert can be perfectly `Clean` and still show real confirmed evidence — that's the
common, healthy case, not a contradiction:

```
  Clean         : yes
  Confirmed     : objective_evidence:replica_disconnected=3(predictable)
```

If the cert is older than 30 days, a warning is shown:

```
  [WARN] cert is older than 30 days — consider re-running --repeat to refresh
```

---

### 7.3 Cert history and regression alerts

`vault accuracy <fault-id>` appends a trend section whenever more than one recertification is on
record — the direct answer to "does it still hold a month later," not just "what does it say
right now":

```
Cert history (last 3)
  2026-08-01 12:00 UTC  STABLE   DIRTY attr=consistent (5 runs)
      ↳ changed since 2026-07-15 09:30: trust regressed (was STABLE+CLEAN+attribution-consistent); clean: CLEAN→DIRTY; warning_distribution: mismatch 0→5
  2026-07-15 09:30 UTC  STABLE   CLEAN attr=consistent (5 runs)
  2026-07-01 14:00 UTC  STABLE   CLEAN attr=consistent (5 runs)
```

Most recent first. Each row's `↳` line (when present) reports *why* it differs from the row below
it — stability/clean/attribution-consistency flips, `warning_distribution` and
`confirmed_distribution` deltas and `playbook_version`/`taxonomy_version` changes — computed
client-side from the full cert rows the history endpoint already returns, not a separate lookup. A row with no `↳` line held steady
against the one before it. A single row (a fault certified exactly once so far) is a normal
state, not shown as a section — there's no trend yet to display. Query it directly without going
through `vault accuracy`:

```bash
curl "$GW/api/v1/fleet/fault-stability/k8s-oomkilled/history?diagnosis_model=claude-sonnet-4-6&limit=10" \
  -H "Authorization: Bearer $KEY" | jq '.history'
```

**Regression alerts.** When a `faulttest run --repeat N` recertification is the moment a
fault+model transitions from earning trust to not (see
[Versioning & history fields](#versioning--history-fields-v0250) above) and `--notify-url` is
set, faulttest POSTs immediately — not waiting for the rest of the batch:

```json
{
  "event": "cert_regression",
  "fault_id": "k8s-oomkilled",
  "fault_name": "OOMKilled",
  "diagnosis_model": "claude-sonnet-4-6",
  "is_stable": true,
  "is_clean": false,
  "attribution_consistent": true,
  "warning_count": 2,
  "n_runs": 5,
  "tested_at": "2026-08-15T12:00:00Z"
}
```

This is a distinct event from the end-of-run `Report` notification `--notify-url` already posts
(see the `--notify-url` row in [FAULTTEST.md's CLI reference](FAULTTEST.md#52-run)) — both use
the exact same webhook URL and POST-JSON mechanics, but a `cert_regression` alert can fire
mid-batch, the moment the regression is detected, rather than only once the full run completes. A
webhook consumer distinguishes the two by the top-level `event` field (absent on the end-of-run
report).

---

## 8. When to re-certify

A stability cert is tied to the model and playbook version at the time of the run. Any of the
following changes should trigger a re-certification run:

| Trigger | Why |
|---------|-----|
| **Model upgrade** | Different model weights produce different output distributions. A playbook STABLE under `claude-sonnet-4-6` may be UNSTABLE under a newer release — or may become more stable. The cert records the `diagnosis_model` field so `vault accuracy` can surface that a cert was issued against a different model than the one currently in use. |
| **Significant playbook edit** | Adding or removing hypothesis format fields, changing escalation conditions or rewording diagnostic guidance can shift confidence and pass rates materially. As of v0.25.0 this is no longer purely a judgment call: `vault accuracy` compares the cert's stored `playbook_version` against the playbook's live current version and warns automatically when they diverge — see [Versioning & history fields](#versioning--history-fields-v0250). |
| **Significant infrastructure change** | If the agent's tool catalog changes (new tools added, existing tools removed) or the database configuration drifts significantly from the state at certification time, prior certs may no longer reflect real-world behaviour. |
| **Cert age > 30 days** | Shown as a warning in `vault accuracy`. Not a hard expiry — a STABLE cert doesn't automatically become invalid — but a prompt to re-verify on a realistic schedule. |
| **Taxonomy major bump** | Classes in `root_cause_classes` were split, merged or renamed (version bumped from 1.x to 2.0). Attribution from prior certs is non-comparable under the new taxonomy. Re-run the cert suite under the new taxonomy before using attribution columns for model gating. |
| **Cert regression alert fired** | A recertification detected the fault+model transitioning from earning trust to not — see [Cert history and regression alerts](#73-cert-history-and-regression-alerts). Not a "should I" — this is the flywheel's own signal that something already changed for the worse; investigate before the next real incident hits this playbook unattended. |

The recommended cadence for established deployments is a weekly CronJob (see [Kubernetes](#54-kubernetes-helm))
covering all external-compatible faults (`faulttest list --external`). At 5 runs each that is about
110 LLM calls against the 22 faults there are today (it grows with the catalog), typically completing in
30–40 minutes overnight.

For rapid iteration during playbook development, use a single-fault run with `--repeat 3` as a
fast feedback loop before committing and run the full `--repeat 5` certification before activating.

### A new version is a trigger and what enforces it

Only a **model change** is enforced today: the trust gate looks certs up by series and the current
model, so a new model finds none and gates. A playbook version change is a recommendation that
`vault accuracy` and `vault activate` make visible (the cert's `playbook_version` against the active
one); the gate does not compare versions, so activating a new version leaves the trust earned by the
old one in place until someone recertifies. [`vault playbook-compare`](VAULT.md#vault-playbook-compare)
sets each active version against the last other certified one, series by series, the playbook
counterpart of [`vault cert-compare`](VAULT.md#vault-cert-compare) for models. [`vault uncertified`](VAULT.md#vault-uncertified) lists
every active version with no cert that covers it, worst first.

`faulttest vault certify <series-id>` does the recertification for a series and, because a cert says
whether a version is *consistent* and not whether it is *better*, also records what the batch cost
(average steps and work time) and sets it against the version before:  

[`vault certify`](VAULT.md#vault-certify). `vault activate <id> --certify` runs it straight after the
switch, with `--baseline` certifying the version being replaced first, since a chain's later hops are
resolved by series (active version only) and a draft therefore cannot be certified before it is
activated. The batch injects faults, so it needs a clone or a test database; without one, a new
version's evidence comes from real incidents (`vault learning --series`, `--origin real`), more slowly.

---

## 9. Relationship to other quality signals

aiHelpDesk provides several quality measurement tools that address different questions. They
are complementary, not redundant.

| Signal | Question answered | When it runs |
|--------|-------------------|--------------|
| **Consistency cert** (this doc) | Is this playbook stable enough to trust in production? | Pre-promotion gate; re-run on model/playbook change |
| **[Attribution certs](ATTRIBUTION_CERTS.md)** | Is the agent reaching the same conclusion each time or just passing? | After each certification run (requires `HELPDESK_API_KEY` and `root_cause_classes`) |
| **[Benchmarking](BENCHMARKING.md)** | How much does aiHelpDesk's scaffolding improve over a bare LLM? | One-time or after major scaffolding changes |
| **[LLM-as-judge](LLM_AS_JUDGE.md)** | Is the diagnosis semantically correct on this specific run? | During faulttest runs (opt-in `--judge`) |
| **[Vault calibration](VAULT.md#vault-calibration)** | When the agent says 90%, is it right 90% of the time? | After accumulating ≥10 runs with operator feedback |
| **[Vault accuracy](VAULT.md#vault-accuracy)** | What fraction of diagnoses are confirmed correct by operators? | Continuously from production incidents and faulttest gateway runs |
| **[CLEAN axis](ATTRIBUTION_CERTS.md#9-the-clean-axis)** | Did any run trip a verified, code-derived warning signal? | After each certification run; also gates real-incident auto-chaining (v0.24.0) |

**The dependency chain:** consistency certification is a prerequisite for calibration to be
meaningful. A playbook that is UNSTABLE contributes noisy data to the calibration curve — the
confidence spread between runs cannot be distinguished from calibration error. Certifying
STABLE before promoting a playbook means the calibration signal is clean. Once the signal is
clean, `vault calibration` can tell you whether confidence is overconfident, underconfident,
or well-calibrated — and `vault accuracy` can tell you whether the consistent diagnosis is
actually correct.

In summary: consistency is not a replacement for accuracy measurement and accuracy measurement
is not a replacement for consistency certification. The full quality picture requires both,
in that order.
