# aiHelpDesk LLM Fabrication Detection

A key challenge in multi-agent AI systems is that the orchestrating LLM can
*fabricate* outcomes: it can generate a plausible-sounding "I have terminated
the connection" message entirely from pattern memory, without ever invoking
`delegate_to_agent`. If no tool call is made, none of the in-tool safeguards
(blast radius, approval checks, policy engine, Level 2 verification) are
reachable — they simply never run.

This page is the full treatment of aiHelpDesk's answer: four independent detection
layers that check the agent's *account* of what it did against the [audit trail](AUDIT.md)
and the tools' own typed results. It is one part of [AI Governance](AIGOVERNANCE.md),
which covers the controls that decide what an agent may do in the first place. See
[Controls and verification](#controls-and-verification-two-different-questions) below
for how the two fit together.

## Table of Contents

1. [Controls and verification: two different questions](#controls-and-verification-two-different-questions)
2. [Layer 1 — Intra-agent post-mutation verification](#layer-1--intra-agent-post-mutation-verification)
3. [Layer 2 — Inter-agent audit-based delegation verification](#layer-2--inter-agent-audit-based-delegation-verification)
4. [Layer 3 — Content-provenance verification](#layer-3--content-provenance-verification)
5. [Layer 4 — Objective-evidence content verification](#layer-4--objective-evidence-content-verification)
6. [At a glance: the four layers compared](#at-a-glance-the-four-layers-compared)
7. [Making the layers visible: `[Layer N]` labels and the tool-call integrity map](#making-the-layers-visible-layer-n-labels-and-the-tool-call-integrity-map)
8. [Coverage](#coverage)
9. [What this does not catch](#what-this-does-not-catch)
10. [See also](#see-also)

---

## Controls and verification: two different questions

A prompt that tells an agent to behave is a request. A policy checked outside the agent,
before a tool runs, is a **control**. aiHelpDesk has that control (the policy engine,
approvals and guardrails of [AIGOVERNANCE.md](AIGOVERNANCE.md#3-policy-engine)) and it
is the right first layer: an agent cannot rewrite a check it does not run.

A control answers *may this call run?* (beyond the basic [AuthN and AuthZ](AUTHZ.md)). It is silent on two other questions and this page
is about them:

- **Did what the agent says happened actually happen?**   
  A control sees the calls an agent
  makes. It cannot see a call the agent claims to have made and never did (a fabricated
  success) or a write that returned "ok" and did not stick.

- **Is the agent's account of what came back true?**   
  A control may reason about a tool's
  inputs and about earlier calls. It cannot know what a tool *really* returned, so a value
  the agent reports can be checked for presence but not for being real and the same goes
  for what free text such as a query or a command line will do.

These limits are not specific to one product. Any policy-as-control layer that decides on
tool calls, however carefully it is verified, has them, because the account is made after
the decision. The two layers are complementary:

| | Policy as control | Fabrication detection (this page) | Institutional memory ([Vault](VAULT.md)) |
|---|---|---|---|
| **Question** | May this call run? | Did it happen and is the account of it true? | What did we learn and does it hold next time? |
| **When** | Before the call | After the call, from the audit trail | Across incidents |
| **Checked against** | Rules a person wrote or approved | The audit trail and the tool's typed result | Recorded runs, versions and notes |
| **Blind to** | What the agent claims after the call | What no rule or probe covers | A failure nobody has met yet |
| **In aiHelpDesk** | [Policy engine, approvals, guardrails](AIGOVERNANCE.md#3-policy-engine) | Layers 1 to 4 below | [`vault learning`](VAULT.md#vault-learning) and [`site notes`](VAULT.md#vault-note) |

Each covers what the others cannot. The first stops a call before it runs. The second
catches a claim that does not match what ran. The third keeps what a person noticed so
that the next run does not depend on that person being there.

## Layer 1 — Intra-agent post-mutation verification

Every mutation tool independently re-reads the target state after the write to
confirm the change took effect. The database agent re-queries `pg_stat_activity`
after terminating a connection; the K8s agent re-queries the deployment
spec after a restart. This catches silent failures (permission denied, already
gone, partial apply) that would otherwise produce a false-success response.

When re-verification fails, the tool enters a bounded retry loop
(`WaitUntilResolved`) with exponential back-off before escalating. Retry
attempts are individually recorded as audit events.

See [here](MUTATION_TOOLS.md#4-safeguards-and-automatic-recovery) for details.

**Limitation:** this layer runs inside the sub-agent. It is unreachable if the
Orchestrator fabricates a success without calling the sub-agent at all.

## Layer 2 — Inter-agent audit-based delegation verification

After every `delegate_to_agent` call, the Orchestrator queries the audit trail
independently of the agent's text response:

```
GET /v1/events?event_type=tool_execution&trace_id=X&since=T
```

It classifies each confirmed tool (`terminate_connection` → `destructive`, etc.)
and records a `delegation_verification` event with:

- `tools_confirmed` — the tools the sub-agent *actually* executed
- `mismatch` — `true` when the delegation was destructive but no destructive
  tool appears in the trail

When a mismatch is detected, the Orchestrator is instructed by its system prompt
to tell the user the action could **not be verified** and was likely **not
executed** — overriding whatever the agent's text response claimed. The journey
outcome is simultaneously elevated to `unverified_claim` in the audit database,
making all such incidents queryable:

```
GET /v1/journeys?outcome=unverified_claim
```

See [here](JOURNEYS.md#8-unverified-claims-and-llm-fabrication-detection) for details.

**Properties:**

| Property | Value |
|----------|-------|
| **Generic** | Works for any tool in the action-class map — current and future |
| **Independent** | Queries auditd directly, not the agent's text |
| **Persistent** | The verification is itself an auditable event |
| **Queryable** | All unverified-claim incidents are surfaced via journeys API (`has_mismatch: true`) |
| **Distinguishable** | `action_class` on the verification event identifies write vs destructive mismatches; `narrated_not_confirmed` distinguishes a narration-based mismatch from a write/destructive-absence one — no join to the delegation event needed |
| **Read-covered** | Read delegations are exempt from the write/destructive-*absence* check (no expected tool class to be missing), but are still covered by a separate check: if the model's own reasoning names a tool it never actually invoked, that's flagged as a mismatch regardless of action class — see "Narrated-but-unconfirmed tool calls" below |
| **Observable** | Independent signals fire on every mismatch, severity-tiered — see below |

**Mismatch surfacing — concurrent signals, severity-tiered:**

When `mismatch=true` is detected the following fire simultaneously, so
that operators, dashboards and automated incident pipelines all receive
the signal through the channel they already watch:

| Signal | Channel | Details |
|--------|---------|---------|
| `has_mismatch: true` on the journey | `GET /v1/journeys` (audit trail) | Persistent; survives restarts; filterable with `jq '[.[] \| select(.has_mismatch)]'` |
| `outcome: unverified_claim` on the journey | `GET /v1/journeys?outcome=unverified_claim` | Highest-priority outcome; allows filter-by-outcome queries |
| `has_mismatch`/`trace_id` on the incident narrative chapter | `GET /api/v1/incidents/{runID}` | Surfaced inline on the specific TRIAGE/ESCALATION/REMEDIATION chapter that hop belongs to — computed independently of the journey object, scoped to that hop's own execution window rather than the whole trace, so one hop's mismatch does not flag every chapter sharing that trace_id; no separate Journey lookup needed; `vault incidents` prints it as an inline `⚠ unverified` line |
| `X-Audit-Mismatch: true` response header | HTTP response to the API caller | Zero-latency; client SDKs can react without polling |
| `gateway_fabrication_mismatches_total` counter | `GET /metrics` (Prometheus) | Scrape and alert with `increase(...[5m]) > 0` |
| `fabrication_mismatch` CRITICAL incident, **or** `narrated_tool_not_confirmed` WARNING | auditor `--incident-webhook` | **Only CRITICAL is forwarded to the incident webhook.** The original write/destructive-absence case stays CRITICAL; a mismatch caused *only* by a narrated-but-unconfirmed tool call fires the lower WARNING severity instead and is not forwarded — kept off the incident-webhook path until that newer check's false-positive rate is known on real traffic. |

**Narrated-but-unconfirmed tool calls** (closes the read-action gap above)  
Independently of the write/destructive-absence check, every delegation's `agent_reasoning` events are checked for tool
names the model's own reasoning says it invoked. Any name with no matching `tool_execution`
event — and no `policy_decision` deny event explaining the absence (a legitimate denial isn't
fabrication) — sets `mismatch=true` too. See [MUTATION_TOOLS.md §5.7](MUTATION_TOOLS.md#57-narrated-but-unconfirmed-tool-calls-read-action-coverage).

**Target-scope drift**   
This is a related, but distinct signal: a tool call that genuinely executed, just
against a different `connection_string` than the run was invoked with. Independent of `mismatch` —
a real, confirmed tool call can still target the wrong server. Surfaces as `has_target_drift`/
`outcome: target_drift_detected` everywhere `has_mismatch`/`unverified_claim` do above, including
inline on the incident narrative. See [MUTATION_TOOLS.md §5.6](MUTATION_TOOLS.md#56-target-scope-drift-detection-checktargetscope).

All five signals carry the `trace_id` so any one of them can anchor a
drill-down into the full event detail:

```bash
# From a Prometheus alert → drill into the trace
curl -s "http://localhost:1199/v1/events?trace_id=$TRACE_ID&event_type=delegation_verification"

# From an incident webhook payload → same trace
curl -s "http://localhost:1199/v1/journeys?trace_id=$TRACE_ID"
```

See [JOURNEYS.md §8](JOURNEYS.md#8-unverified-claims-and-llm-fabrication-detection)
for the full investigation guide, example webhook payload and Prometheus query
patterns.

## Layer 3 — Content-provenance verification

Layer 2 verifies that a claimed *action* — a delegated tool call — really happened.
It says nothing about a claim of a different shape: a diagnosis's `EVIDENCE` quote (the
verbatim short quote the protocol requires each `HYPOTHESIS_N:` line to cite) could be
entirely invented, referencing a value that was never actually returned by any tool in
that hop and Layer 2 has no opinion on it — the tool call itself may be perfectly real.

Layer 3 closes that gap the same way Layer 2 closes its own: check the model's
self-report against the real audit trail, not against another model's judgment. For
every hypothesis with a non-empty `Evidence` field, `checkEvidenceProvenance`
(`cmd/gateway/playbooks.go`) fetches this hop's real `tool_execution` events and checks
whether the quote appears, after conservative normalization, in any of their recorded
output — or, failing that, whether every numeric value named in the quote appears among
the real numeric values in some single output (closes the common case of a real number
legitimately reformatted for readability — `28633584` quoted as `"28,633,584"` — without
weakening the check to fuzzy or LLM-judged matching, which this project rejects for
every governance-relevant check; see [OBJECTIVE_EVIDENCE.md §8](OBJECTIVE_EVIDENCE.md#8-history-from-gate-on-presence-to-gate-on-contradiction)
for the fuller argument against fuzzy matching in this role).

Checks *every* hypothesis with an Evidence field, not just the primary — a fabricated
quote backing a rejected hypothesis is still real fabrication and still worth knowing
about. Matches against any tool_execution event in the hop's window, not a
specifically-named one, since the diagnosis protocol doesn't have hypotheses name which
tool a quote came from.

**Primary vs. secondary (v0.28.0)**  
A flagged quote is reported separately depending on
whether it backs the report's `ROOT_CAUSE` hypothesis (primary — the one an operator
would actually act on) or a hypothesis the model itself rejected (secondary). Found live:
a STABLE, correctly-attributed diagnosis could never earn a CLEAN cert because a
*rejected* alternative theory cited an invented detail (a model claimed a real log said
"terminating walreceiver due to timeout" when it actually said "due to administrator
command") — the same "right conclusion, gated identically to a wrong one" mistake
[Layer 4's own history](OBJECTIVE_EVIDENCE.md#8-history-from-gate-on-presence-to-gate-on-contradiction)
already fixed once, one layer over. Fabrication on a *secondary* hypothesis is still real
and still recorded — a model willing to invent a plausible detail for a discarded theory
is a real reliability signal and an operator reading the full transcript later shouldn't
hit fabricated content anywhere in it — but only *primary* fabrication indicts the
model's actual, acted-on conclusion, so `secondary` was never CLEAN-blocking; `primary`
was CLEAN-blocking from ship until 2026-09-08, when it too moved to warn-only after
several live rounds each surfaced a new false-positive citation-formatting variant —
see [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis) for the full history.

**Deliberately narrower than it might sound**   
This verifies a quote is *real*, not that the *conclusion* drawn from it is correct. A 100%-genuine, verbatim quote can still
fail to support the hypothesis built on it — that's a reasoning-validity question, out
of scope here by design, same as [Layer 4](#layer-4--objective-evidence-content-verification)'s
own stated boundary below. Warn-only, not a hard gate: unlike Layer 4's narrow,
type-safe field checks, this is a broad, general-purpose text check with a real
(if bounded) false-positive surface — legitimate formatting differences the numeric
fallback doesn't happen to catch.

Surfaced as `has_unverified_evidence`/`outcome: unverified_evidence` everywhere
`has_mismatch`/`unverified_claim` do above, including inline on the incident narrative
(`⚠ unverified evidence`) — same event type (`delegation_verification`), a new field
(`UnverifiedEvidence`, primary-hypothesis quotes only) alongside `Mismatch`/`TargetDrift`/
`ProtocolViolation`, plus a sibling `UnverifiedEvidenceSecondary` field for non-primary
quotes (tracked and surfaced the same way, but excluded from the CLEAN-cert gate — see
the primary-vs-secondary note above). Each surfaced quote is prefixed with its owning
hypothesis's own text (`"<hypothesis text> — <quote>"`) so a reader never has to
separately look up which claim a flagged quote was backing.

## Layer 4 — Objective-evidence content verification

Layers 1–3 all verify that something claimed — an action, a delegation or a quoted
fact — really happened or really came from somewhere real. None of them checks whether
the *content* of what a model reports about a read-only tool's result is *accurate* for
a specific, known-important field — a model can genuinely call `get_replication_status`,
quote something real from its output and still misdescribe what actually matters in it.

Layer 4 closes that gap for a deliberately narrow, growing set of tools: a small,
type-safe probe reads a specific field directly off the tool's typed result (a pod's
real restart count, a replication slot's real `active` flag), independent of anything
the model says. If the probe's threshold fires, the gateway then checks whether the
model's own response — specifically, the verbatim `EVIDENCE` quote its diagnosis
protocol already requires — actually engaged with that real value. Only a genuine,
checkable contradiction (evidence exists, the model's response never demonstrably
accounted for it) forces a human-reviewed gate; evidence the model correctly cited is
corroboration, not a red flag.

Unlike Layers 1–3, this is agent-and-tool-scoped by design, not universal: today it
covers 6 signals on the K8s agent (`get_pods`, `get_events`) and 3 on the database agent
(`get_active_connections`, `get_replication_status`). Extending coverage is a rule
addition per tool (often pure YAML, no code change) — see
[OBJECTIVE_EVIDENCE.md](OBJECTIVE_EVIDENCE.md) for the full mechanism, what's shipped,
and how to add a rule.

Surfaced the same way Layer 2's `has_mismatch` is: `vault incidents` prints confirmed/
unconfirmed evidence inline per chapter (`⚠`/`✓`) and a `--repeat N` certification run's
aggregate confirmed-vs-unconfirmed split is queryable via `vault accuracy`'s `Confirmed:`
line — see [VAULT.md § vault incidents](VAULT.md#vault-incidents).

## At a glance: the four layers compared

| | Layer 1 — Intra-agent post-mutation | Layer 2 — Inter-agent delegation | Layer 3 — Content-provenance | Layer 4 — Objective-evidence content |
|---|---|---|---|---|
| **Question it answers** | Did the mutation I just performed actually take effect? | Did the tool call the model claims to have executed really happen? | Does the model's quoted `EVIDENCE` fact actually trace back to real tool output? | Does the model's stated conclusion correctly account for a specific, known-important real value? |
| **Mechanism** | The mutation tool itself re-reads its own target state after the write | Orchestrator/gateway independently queries the audit trail (`tool_execution` events) for the trace, cross-checks against the claimed action class | Fetches the hop's real `tool_execution` output and checks the `EVIDENCE` quote against it — normalized substring, then numeric-reformatting fallback | A type-safe probe reads one specific field directly off a tool's *typed* result; only if it fires does the gateway check whether the model's own `EVIDENCE` quote engaged with it |
| **What "fabrication" means here** | A write silently failed but the tool reported success | A claimed action never executed at all | A cited fact never existed in any real tool output | A real, known-important fact existed and the model's conclusion never accounted for it |
| **Scope** | Narrow — mutation tools only, inside the acting agent | Broad — universal, any tool in the action-class map | Broad — universal, any hypothesis with an `Evidence` field, no per-tool registration | Narrow by design — agent-and-tool-scoped; today 6 signals on the K8s agent, 3 on the database agent |
| **Blind spot** | Unreachable if the Orchestrator fabricates without ever calling the sub-agent | Checks *that* a tool ran, not what its output actually said | Checks a quote is *real*, not that the *conclusion* drawn from it is correct — a genuine, verbatim quote can still fail to support its hypothesis | Only covers instrumented tools/fields; everything else remains unchecked by this layer specifically |
| **Enforcement** | Bounded retry + escalation at execution time — not an audit-verification gate | Warn-only — narrated to the user as unverifiable, journey outcome elevated, never blocks the run | Warn-only by design — a broad, general-purpose text check, deliberately not a hard gate | **Hard gate** — forces a human-reviewed `pending_gate`, but only on a genuine, checkable contradiction; evidence the model correctly cited is corroboration, not a red flag |
| **STABLE/CLEAN cert signal(s)** | None — a runtime safety mechanism, not an audit-trail verification signal faulttest tracks | `Mismatch` (+ sibling `TargetDrift`, same delegation-verification event) | `UnverifiedEvidence`/`UnverifiedEvidenceSecondary` — both tracked and surfaced (`WarningDistribution`, CLI, `vault`), **neither is CLEAN-blocking as of 2026-09-08** (primary was, from v0.28.0 ship until that date — see [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis) for why it moved to warn-only) | `EvidenceWarnings`/`ObjectiveEvidenceGate` (the production force-gate itself) **and**, for faulttest catalog runs specifically, `EvidenceCoverageGap`/`EvidenceRequiredButUnconfirmed` (v0.28.0 split of "signal never fired" vs. "fired but unconfirmed") |

## Making the layers visible: `[Layer N]` labels and the tool-call integrity map

Everything above establishes what each layer checks and how it's *wired*; two v0.29
additions make that architecture directly visible in output an operator or customer
actually reads, rather than something they need to already know to interpret a bare
`⚠` symbol:

**`[Layer N]` labels.** Every warning line this page describes — `vault incidents`'
inline `⚠ unverified`/`⚠ target drift`/`⚠ unverified evidence`/`⚠ unconfirmed evidence`/
`✓ confirmed evidence` lines, `vault journey --detail`'s `FABRICATION WARNING`/`TARGET DRIFT
WARNING`/`PROTOCOL VIOLATION WARNING` sections and its new `Verification:` line
(Layer 1's only dedicated rendering anywhere — previously visible only indirectly via
the generic journey `Outcome:` string), **helpdesk-client**'s `[audit: ...]`
confirmation line and **auditor**'s `fabrication_mismatch`/`narrated_tool_not_confirmed`
security-alert messages — now carries an explicit `[Layer N]` tag matching this
page's numbering, sourced from a single canonical set of constants
(`internal/audit.Layer*`, `internal/audit/layers.go`) so every surface prints the
identical string. See [VAULT.md § vault incidents](VAULT.md#vault-incidents) and
[VAULT.md § vault journey](VAULT.md#vault-journey) for the labeled examples.

**Tool-call integrity map.** `vault journey --detail` prints a turn-by-turn table
comparing tool calls the model *declared* in its reasoning against what the audit
trail shows actually reached `tool_invoked` → `policy_decision` → `tool_execution` —
a direct, named instantiation of Layer 2 (a dropped call is named, not just counted,
using `PolicyDecision.ToolName` — new in v0.29 on `tool_invoked`/`policy_decision`
events, mirroring `tool_execution`'s existing `tool_name` column). Built after a real,
reproducible finding (`get_config_parameter` narrated but unconfirmed on 2 of 3
deployment platforms) required a manual `sqlite3` query to diagnose — turning that
one-off DB pull into a first-class CLI feature. See
[VAULT.md § TOOL CALL INTEGRITY](VAULT.md#tool-call-integrity-declared-vs-confirmed-tool-calls)
for the full column reference and worked example.

## Coverage

| Session path | Layer 1 | Layer 2 | Layer 3 | Layer 4 |
|---|---|---|---|---|
| Orchestrator → `delegate_to_agent` → sub-agent | ✅ intra-agent verify | ✅ audit-based delegation verify | ✅ any hypothesis with an Evidence quote | ✅ scoped to instrumented tools |
| Direct call via Gateway → sub-agent | ✅ intra-agent verify | ✅ `client.VerifyTrace` (see below) | ✅ any hypothesis with an Evidence quote | ✅ scoped to instrumented tools |
| Read-only tool output content | — | — | ✅ universal, no registration needed | ✅ for the ~9 signals with a declarative rule; unscoped tools still uncovered |

**`client.VerifyTrace` — Layer 2 at the Gateway boundary:**

`internal/client` exposes `Client.VerifyTrace(ctx, traceID, since)`, which gives
any upstream caller (helpdesk-client, fleet-runner or a custom integration)
independent access to the same audit trail the Orchestrator uses:

```go
verif, err := c.VerifyTrace(ctx, resp.TraceID, queryStart)
// verif.ToolsConfirmed       — every tool confirmed in the audit trail
// verif.WriteConfirmed       — write-class tools
// verif.DestructiveConfirmed — destructive-class tools
// verif.HasMutations()       — true when any write or destructive tool ran
```

The method queries `GET /v1/events?event_type=tool_execution&trace_id=X&since=T`
directly on auditd, retries once after 200 ms for async propagation and returns
`nil, nil` when `AuditURL` is not configured (verification is opt-in).

**Configuration:** set `HELPDESK_AUDIT_URL` (or `Config.AuditURL` / `--audit-url` flag).

**helpdesk-client** prints an `[audit: ...]` confirmation line after every query
when connected to auditd. **fleet-runner** calls `VerifyTrace` after each step
and logs `mismatch=true` when a write or destructive tool was expected but not
confirmed in the trail.

## What this does not catch

Stated plainly, because a user should know where a person still has to look:

- **Noticing something odd that nobody wrote a rule or a probe for**   
  A rule catches what it covers; an experienced person may notice what it does not. Layer 4 is the nearest
  thing here and it covers about nine signals chosen in advance. Everything else on a
  read-only tool is checked only by Layer 3, which confirms a quote is real, not that the
  conclusion drawn from it is right.

- **A real quote that does not support its conclusion**   
  Layer 3 is a provenance check, not a reasoning check.

- **A value only the agent supplies**   
  If a step depends on something the agent types in and no tool returns it, nothing here can show it is real.

- **A wrong but well-supported diagnosis**   
  The layers check that the account is true to what ran. They do not check that the diagnosis is good; see [SECOND_OPINION.md](SECOND_OPINION.md) for that question.

What aiHelpDesk does about the first of these is deliberate and slow: a person notices,
writes it down as a [site note](VAULT.md#vault-note), a `dba_lead` confirms it and from then
on it is part of the playbook the agent runs. The unwritten rule becomes a written one
because a named person said so, not because a model inferred it from its own history.
The same care applies to the hypothesis section of [`vault learning`](VAULT.md#vault-learning):
it is labelled a hypothesis, capped, must cite recorded ids and never affects a verdict.

## See also

| Document | What it covers |
|---|---|
| [AIGOVERNANCE.md](AIGOVERNANCE.md) | The controls: policy engine, approvals, guardrails, audit, explainability |
| [MUTATION_TOOLS.md §4–§5](MUTATION_TOOLS.md#4-safeguards-and-automatic-recovery) | Implementation details for Layers 1 and 2 |
| [JOURNEYS.md §8](JOURNEYS.md#8-unverified-claims-and-llm-fabrication-detection) | Investigation guide when a mismatch is detected (Layers 1 and 2) |
| [OBJECTIVE_EVIDENCE.md](OBJECTIVE_EVIDENCE.md) | Full mechanism, shipped rules and how to add one (Layer 4) |
| [ATTRIBUTION_CERTS.md §9](ATTRIBUTION_CERTS.md#9-the-clean-axis) | Which of these signals block a CLEAN certification |
| [VAULT.md](VAULT.md) | Where the layers surface in `vault incidents`, `vault journey` and `vault accuracy` |
| [SECOND_OPINION.md](SECOND_OPINION.md) | Whether a conclusion is *good*, a different question from whether a claim is *true* |
| [WHY_AI_SRE.md](WHY_AI_SRE.md) | Why the model can be wrong and what aiHelpDesk does about it |
