# aiHelpDesk Postmortems: from a report to a loop a person closes

After an incident someone is meant to write the postmortem. 

Blameless postmortems have been popularied by the famous Google SRE books as the way to turn painful outages into permanent system improvements (rather than repeating the same failures). Sure, mitigating an incident restores service, but it not always explains why the system allowed the failure in the first place or how to stop a bigger cascade next time around. So traditionally, postmortems are there to prevent repeat incidents, build shared institutional knowledge, protect SLOs and MTTR, keep reporting honest (blameless culture) while restoring customer trust and spotting systemic trends.

The problem is that an oncall engineer coming off shift with incidents that require postmortems is tired, the timeline is in four tools and what was learned is forgotten. aiHelpDesk assembles the postmortem from what was recorded, so that
nobody writes it from scratch and an engineer is just to review it and adds what only a human knows (e.g. details from a Zoom call, the war room conversations or the incident commander comms).

That would make it a better report. What makes it part of [institutional memory that
compounds](CUSTOMER_MATURITY_MODEL.md#level-6-on-both-tracks-four-things-institutional-memory-can-do) is
what happens after the report: a place to put what was learned, a way to decide "no action, because…" with a
name on it and a list of which breached incidents nobody has followed up. This page is that loop. The
commands are in [VAULT.md](VAULT.md#vault-postmortem).

| Section | |
|---|---|
| [1. The loop](#1-the-loop) | How a breach becomes a lesson, a decision and, in time, a version of a playbook |
| [2. What it is for](#2-what-it-is-for) | Its role in the four things institutional memory can do and in the two tracks |
| [3. The report](#3-the-report) | What it holds and what it never does |
| [4. What counts as a breach](#4-what-counts-as-a-breach) | The three recorded comparisons |
| [5. Recording what was learned](#5-recording-what-was-learned) | `--lesson` and `--file-notes` |
| [6. Closing without a lesson](#6-closing-without-a-lesson) | `close`: a decision with a name and a reason |
| [7. The worklist](#7-the-worklist) | `list`: where each breached restore stands |

---

## 1. The loop

```mermaid
flowchart TD
  subgraph OUTER["OUTER TRACK: accountability"]
    O1["Objectives<br/>rto · rpo · budget"]
    O2["A restore incident, recorded<br/>plan · gate · outcome · ledger"]
    O3{"Breach?<br/>acknowledged at the gate ·<br/>incident time over the rto ·<br/>hop over its plan"}
  end

  subgraph INNER["INNER TRACK: competence"]
    I1["The agent diagnoses and repairs"]
    I2["Next version of the remediation<br/>series is built with the note"]
    I3["suggest-update → judge →<br/>activate → certify"]
  end

  P["<b>vault postmortem</b><br/>timeline · diagnosis · objectives ·<br/>what changed · the class before<br/>built from the record"]
  L["<b>--lesson</b><br/>the person's own words<br/>(a proposed note)"]
  F["<b>--file-notes</b><br/>generated follow-ups<br/>(proposed notes)"]
  C["<b>close</b> --kind policy | accepted<br/>an event with a name and a reason"]
  D{"A dba_lead confirms,<br/>or retires it with a reason<br/>(declined)"}
  N["The class happens again.<br/>Its postmortem lists that note and<br/>version under 'what changed'"]
  W["<b>vault postmortem list</b><br/>where each breached restore stands"]

  O1 --> O2
  I1 --> O2
  O2 --> O3
  O3 -- yes --> P
  P --> L
  P --> F
  P --> C
  L --> D
  F --> D
  D -- confirmed --> I2
  I2 --> I3
  I3 --> N
  N --> P
  C -. a decision, not a lesson .-> W
  D -.-> W

  classDef person fill:#fff4e0,stroke:#c77700,color:#000
  class L,F,C,D person
```

The shaded boxes are a person's acts.

<details>
<summary>The same loop as text</summary>

```
 OUTER TRACK (accountability)                     INNER TRACK (competence)
 objectives: rto · rpo · budget                   the agent diagnoses and repairs
              │                                                │
              ▼                                                ▼
        a restore incident ── recorded: plan · gate · outcome · ledger
              │
              ▼
   BREACH?  acknowledged at the gate · incident time > rto · hop > plan
              │ yes
              ▼
 ┌───────────────────────  vault postmortem <run>  ────────────────────────┐
 │ timeline · diagnosis · objectives · what changed · the class before      │
 │ built from the record; a model only if something changed                  │
 └────────┬──────────────────────────┬──────────────────────────┬─────────┘
          │ --lesson "..."           │ --file-notes             │ close --kind
          ▼                          ▼                          ▼
   the person's words        generated follow-ups       policy | accepted
   (proposed note)           (proposed notes)           (event: name + reason)
          └────────────┬─────────────┘                          │
                       ▼                                        │
        a dba_lead confirms or retires it with a reason ("declined")
                       │ confirmed
                       ▼
        next version of the REMEDIATION series is built with the note
        (suggest-update → judge → activate → certify)
                       │
                       ▼
        the class happens again ─► its postmortem lists that note and
                                    version under "what changed" ──┐
              ▲                                                     │
              └─────────────────────────────────────────────────────┘

   vault postmortem list = where each breached restore is on this path
```

</details>

* **The two tracks meet at the breach and a person closes the join**   
  The outer track supplies the evidence (what was promised, what the recovery took) and the inner track supplies the memory (notes and
  playbook versions). Nothing joins them automatically: every step after the report is a person's act,
  a lesson, a closure, a confirmation or a retirement.

* **There are three ways out of the report**:   
  A lesson, a recorded decision or the generated follow-up. A
  breach nobody acted on is the case the worklist exists to show.

* **The loop closes in the next postmortem**:   
  A note that came from an earlier postmortem is listed under
  *what changed* as such, with the version built from it.

The diagram is the loop that exists in what is recorded, not evidence that it works. It has been run on a lab
incident. No note from a postmortem has yet been confirmed and built into a version.

## 2. What it is for

[Institutional memory that compounds](CUSTOMER_MATURITY_MODEL.md#level-6-on-both-tracks-four-things-institutional-memory-can-do)
is four things and the postmortem's role is different for each.

| Property | The postmortem's role | What it does not do |
|---|---|---|
| **Remembers what not to do** | The direct mechanism. A breach becomes a proposed note, a lesson in a person's own words or a recorded decision not to act | The generated sentence carries little knowledge: "consider whether this path should be used again". The lesson is the knowledge |
| **Rises** | Makes it checkable: a follow-up that reached a version can be followed to the later occurrences of its class | It cannot say a change *caused* a later improvement: the runs record the series, not the version they used |
| **Transfers** | It is built from the record, so it needs no author. When the person who handled the incident has left, it is the same report. A lesson in the record does not leave with whoever wrote it | Across teams and databases is v0.38 work (scoped notes and promotion) |
| **Holds** | None is claimed | |

## 3. The report

```
faulttest vault postmortem <run-id> [--save report.md] [--file-notes | --lesson "..." [--series pbs_...]] --operator WHO [--hypothesize]
```

The run is the incident's entry run (`plr_...`), as [`vault incidents`](VAULT.md#vault-incidents) lists it.
The report is built from the incident's narrative, its recovery decisions and the other incidents of its
failure class. It involves **no model** except the optional hypothesis. Asked twice on the same record it
says the same thing, so it is not stored: ask again or keep a copy with `--save`.

| Section | What it holds |
|---|---|
| **Summary** | The incident, database, failure class, status, times, who raised it and its **origin**. A fault-injected incident says so on the first lines |
| **Timeline** | The diagnosing and repairing runs in the order they ran, then the events that carry a time: detection, the gate and who acknowledged it, each recovery decision stage and the resolution |
| **Diagnosis** | The root cause the agent gave and the hypotheses it rejected, with each hop's verification result tagged by the layer that raised it (`[Layer 2]` to `[Layer 4]`, see [FABRICATION_DETECTION.md](FABRICATION_DETECTION.md)) |
| **Objectives** | The rto, rpo and availability budget in force, with where each came from, set against what the recovery took and any breach ([§4](#4-what-counts-as-a-breach)) |
| **What changed since the class was last seen** | The versions stored and the site notes confirmed, retired or redacted **between the previous occurrence of the class and this one**, as in [`vault learning`](VAULT.md#what-changed-and-the-optional-hypothesis), with the same list of what is not on record. A note says where it came from: a postmortem, a gate flag or written ahead of time |
| **The same class before** | How often the class was seen and how this one compared. With fewer than three occurrences it says so and draws nothing |
| **Hypothesis** | Only with `--hypothesize`, labelled, capped and validated exactly as in `vault learning`, **and only when there is something to explain**: a change is on record since the class was last seen or the recurrence loop says the class got faster or slower. Otherwise the section says no hypothesis was asked for, because a model asked about a number that did not move explains noise (on the first real run it accounted for a 6-second difference in a class the loop calls "same", with causes that were only the entries of the "not on record" list) |
| **Follow-ups proposed** | A proposed site note for each recorded breach, **shown and not filed** until `--file-notes` or `--lesson`; once filed, each says which note it is. Any lesson people recorded and how the follow-up was closed, if it was |
| **For a person to write** | Impact on the business, contributing factors, what went well, what to change and who owns it. Left blank: **none of it is recorded until it is filed** with `--lesson` |

**Names are shown as recorded and the wording is blameless.** The operator who raised the incident and the
person who acknowledged the gate appear where the audit trail names them, because accountability is the point.
No sentence passes a judgment on a person and the note text the report proposes names none.

## 4. What counts as a breach

Three recorded comparisons, kept apart because they answer different questions:

* **Acknowledged at the gate**:   
  An objective (`rpo`, `availability_budget`) stood in the way of the recovery and the person who approved it acknowledged the breach. A denied gate or a refused restore accepted nothing.

* **Against the rto**:   
  The incident's length when the recovery finished (the figure the availability ledger charges, **including the wait for approval**) is longer than the rto in force.

* **Against the plan**:   
  The recovery hop took longer than the duration its plan assumed, when that figure came from this server's past restores or its drills.

The two durations are not interchangeable. The recovery hop alone is set against the plan and the incident length
is set against the rto. Setting the hop against the rto would call a restore that met its objective a breach or
miss one that did not. A plan whose figure was simply the declared rto is not checked a second time and every
line says which figure it used. A comparison whose two sides were not both recorded is not made.

## 5. Recording what was learned

**`--lesson "..."` records what a person now knows**, in their own words, as one proposed [site
note](VAULT.md#vault-note) linked to the run. It files the generated follow-ups beside it as separate notes, so
the evidence ("took 2m 02s against an rto of 1s") sits next to the knowledge and each is confirmed or retired on
its own. The same words filed twice are one note. It may be filed on any incident, with or without a breach: a
postmortem teaches more than breaches do. It needs `--operator`, because a note has a named author and a machine
may not write one and it is at most 2,000 characters: one thing the system should know, not a document.

**`--file-notes` files only the generated follow-ups.** The words are fixed by the recorded figures (for
example, *"On run plr_3f9a1c20, recovery of prod-orders by point-in-time restore took 5h 00m of incident time
against an rto of 1h 00m. Consider whether this path should be used again for this server."*), never by a model.

**Which series.** Both go on the series **whose run carried out the recovery** (the remediation series, such as
`pbs_pgbackrest_pitr_remediate`), not the series the incident started in (the triage one). A note is built into
a version of the series it is on and a rule about the restore sitting in diagnosis guidance could not affect
the restore. A lesson about the *diagnosis* belongs on the triage series: give `--series`.

**What a filed note is.** A proposal, like a gate flag: born `proposed`, linked to the run and it changes
nothing until a person with the `dba_lead` role confirms it. Filing is idempotent: a note already filed for the
same breach on that run, including one since retired or redacted, is not filed again, so a decision against it
is not undone by running the command twice. An incident raised by fault injection may file too (a demonstration
needs it) and `vault note list` then leaves those notes out unless asked.

**A caution about the generated sentence.** "Consider whether this path should be used again" says a decision is
needed and for a restore the path may be the only one. Confirming it unthinkingly can teach the agent to
hesitate, which is why it is a separate note from the lesson. A note is advice the agent weighs. A path that
must never be taken belongs in policy, where a model's memory is not what holds it.

## 6. Closing without a lesson

```
faulttest vault postmortem close <run-id> --kind policy|accepted --reason "..." --operator WHO [--owner WHO] [--ref TICKET]
```

Some breaches do not end in knowledge for the agent. A policy or an objective was changed instead
(`--kind policy`, with `--ref` naming what: a ticket, a change, a commit) or nothing will be done and
`--reason` says why (`--kind accepted`). Both need a named person and a reason and may name an `--owner`.

* It is an audit event (`postmortem_closure`), hash-covered like the others, so who, why and which incident
  cannot be edited afterwards. See [AUDIT.md](AUDIT.md#21-event_id-prefix--event-type).
* A later closure supersedes an earlier one and says so. The earlier stays in the trail. There is no re-opening
  in v0.37.
* **A "no" needs a name and a reason as much as a "yes"**: without one, a breach nobody acted on cannot be told
  from one nobody saw.
* **Who may close.** Any named, authenticated person, like writing a note. Whether `accepted` should take a role
  (it is a decision about someone else's objective) is the decision-rights question planned for v0.38 and is
  stated here as a limit, not decided.
* Filing a lesson closes the loop by itself and is not closed this way.

## 7. The worklist

```
faulttest vault postmortem list [--origin real|faulttest|all] [--since DATE] [--database KEY] [--open] [--all] [--limit N]
```

For each restore incident it says where the follow-up stands:

| State | Meaning |
|---|---|
| `no follow-up` | breached and nothing recorded on it |
| `proposed` | a note is waiting for a `dba_lead` |
| `closed` | a person closed it with a decision: the kind, who, when, why and the ref and owner |
| `declined` | every follow-up note was retired: who, when and the reason |
| `confirmed` | a note was confirmed but no version was built with it yet |
| `in a version` | a confirmed note was built into a version of the series (active or not), with how many later occurrences of the class there have been since it was stored and what the recurrence loop says. The runs record the series, not the version, so this is *since*, not *with* |
| `no breach` | the restore met its objectives (listed only with `--all`) |
| `unknown` | a record needed to tell could not be read (the notes or the closures). **Not the same as nobody having acted** |
| `unreadable` | the incident itself could not be read |

`--open` keeps what still needs someone: no follow-up, proposed, confirmed but not in a version, unknown,
unreadable. The default is real incidents (`--origin all` includes fault-injected ones) and the footer says
what was left out. It reads the notes and closures once and one narrative per restore incident, so it reads
restores only, a few at a time. It stores nothing, so it cannot go stale.


An illustration of part of a report, for an incident whose restore overran its rto and its plan (the ids and the
figures are invented):

```
## Objectives

- In force: rto 1h 00m (database), rpo 5m 00s (environment:prod)
- The incident ran 5h 00m when the recovery finished (this includes the wait for approval; it is the figure set against the rto)
- The recovery hop took 40m 00s, outcome resolved (the hop alone; it is the figure set against the plan)
- Breach: incident time 5h 00m against an rto of 1h 00m
- Breach: the recovery hop took 40m 00s against the 30m 00s its plan assumed (the p90 of past restores)

## Follow-ups proposed

These are filed under pbs_restore, the series that carried out the recovery: a note is built into a version of the series it is on.

- On run plr_3f9a1c20, recovery of prod-orders by point-in-time restore took 5h 00m of incident time against an rto of 1h 00m. Consider whether this path should be used again for this server.

Nothing above is filed. To file them as proposed site notes under your name, for a person with the dba_lead role to confirm:
  faulttest vault postmortem plr_3f9a1c20 --file-notes --operator <you>

To close it without a lesson, as a decision with a name and a reason:
  faulttest vault postmortem close plr_3f9a1c20 --kind policy|accepted --reason "..." --operator <you>

## For a person to write

None of this is recorded anywhere until you file it. What you write below is the knowledge; the figures above are only the evidence.

- Impact on the business:
- Contributing factors:
- What went well:
- What to change and who owns it:

To record what you now know, as a proposed note a dba_lead can confirm:
  faulttest vault postmortem plr_3f9a1c20 --lesson "<what we now know>" --operator <you>
```

## See also

| Document | What it covers |
|---|---|
| [VAULT.md](VAULT.md#vault-postmortem) | The command reference, with `vault note`, `vault learning` and `vault incidents` |
| [CUSTOMER_MATURITY_MODEL.md](CUSTOMER_MATURITY_MODEL.md) | The two tracks and the four things institutional memory can do |
| [OBJECTIVES.md](OBJECTIVES.md#62-how-it-connects-to-the-vault-flywheel) | How the objectives (the outer track) connect to the Vault flywheel (the inner track) |
| [AUDIT.md](AUDIT.md) | The `postmortem_closure` event and the closure routes |
| [FABRICATION_DETECTION.md](FABRICATION_DETECTION.md) | The verification layers shown beside each diagnosis |
