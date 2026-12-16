# Where You Are: A Customer Database Operational Maturity Model

There are four common objections / questions we hear in the field from potential customers when we pitch aiHelpDesk. All four are very reasonable and deserve proper answers. Here they are:

❓ 1/ "We already have backups, an RTO and quarterly fire drills. Why would we need aiHelpDesk?"

If you can honestly make this claim, your shop is well run and perhaps you don't need anything else. This page is designed to help you assess if this is indeed the case, what blind spots you may be not aware of and consider if adding any further automation (especially AI-based) is of any benefit to your team for managing databases. Higher is not always better: a small shop with a few small databases and loosely defined RTO/RPO (or no objectives at all) may be exactly right where it is and each step up costs wasted effort. This page helps to see if it's worth it.

But before we delve into this, let's list the other three common questions that usually go as follows:

❓ 2/ "I already have my dear, written by generations of DBAs in the company and proven-by-fire set of scripts and runbooks. Why would I dump them in favor of aiHelpDesk"?  
   That's also a very fair question, but the answer is that: you won't. aiHelpDesk helps drive your toolset. It doesn't replace it. Here's [a longer answer](VS_YOUR_SCRIPTS.md) that asks you seven questions to see if aiHelpDesk may bring you any value.

❓ 3/ "OK, fine, but why add AI to the mix? Is the fuss about AI SRE, AIOps, AI DBA, etc. all about reading log files faster and faster incident response in general?"  
    Good question that deserves [a proper explanation](WHY_AI_SRE.md) on why a model is involved at all, how it can be trusted given its probabilistic nature and why you may consider an AI SRE tool like aiHelpDesk.  
  
❓ 4/ "OK, but why now? Can we defer adopting aiHelpDesk until... next Christmas?"  
    Our answer is simple: many shops feel that the avalanche is coming. Soon. Real soon. Like it's already at your doorstep... and as they say, hope is not a strategy, right? [Here's](https://medium.com/google-cloud/your-sre-on-call-runbook-is-already-obsolete-heres-why-that-s-not-your-fault-0a82b3b0183c#5634) a longer answer.

The rest of this page is dedicated to treating the first question in detail:

## aiHelpDesk Customer Maturity Model: Two tracks, not one ladder

At aiHelpDesk we came up with the following theory that appears to work well for us and we'd like to propose it for your consideration too: operating a database well could be broadly broken down as operating well on two different tracks: inner and outer (and in our experience, it is not unusual to find a shop that is ahead on one and behind on the other):

- 🔁 **Inner track: how you handle incidents**   
  The slow query, the exhausted connection pool, the lock pile-up, the full disk, the failover, the read replica, the restore. This is *competence*: how fast, how safely you rectify an [incident](INCIDENTS.md), but also whether the knowledge stays when the person leaves. It is the [Vault flywheel](VAULT.md#the-operational-sredba-flywheel).
  Competence has two halves. **Act** is the agent handling the incident: diagnosing and remediating under policy and approval. **Remember** is what the system keeps afterwards, including the insight a named person writes down, so that the next run is better and still holds when people and systems change. The first is shown by resolution and certification, the second by whether a recorded change moved a number.

- 🔁 **Outer track: what you promise and whether you keep it**   
  Recovery (RTO / RPO) and availability (SLO) objectives, the budget they imply and evidence that they are met. This is *accountability*: the [objectives](OBJECTIVES.md).

> [The two loops reinforce each other](OBJECTIVES.md#62-how-it-connects-to-the-vault-flywheel):   
> The inner loop makes you technically better, but has no notion of whether that matters to the business. The outer loop has the yardstick, but no engine for improving. Each supplies what the other lacks.

<p align="center">
  <img alt="aiHelpDesk_inner_outer_tracks" src="https://github.com/user-attachments/assets/81b78b72-2068-468e-8a0e-7ec37fa0c7dd" width="80%"/>
</p>


Tracks consist of levels. Each level is cumulative. Place yourself on each track separately and you get a profile for your database fleet and how it's managed, for instance **inner 2, outer 3**. In our experience in helping customers assess where they stand in the database operational maturity, the profile is more useful than one number, because the gap between the two is usually where the pain points are.


## Where this fits in business continuity planning

Larger organisations review their readiness for unexpected outages as a whole as part of what's commonly known as the **business continuity planning** (BCP). It starts from the business, with which services matter and what an hour of their downtime costs, then asks what each depends on and what the options are when one of those fails. The database is one dependency among many (network, identity, storage, the application itself) and a BCP typically covers a menu of responses for it: **fail over** to a standby, **restore** from a backup, **restore to a point in time** (PITR) to undo a mistake rather than a loss or accept the outage and degrade.

The outer track is where aiHelpDesk meets that process. A BCP says "the order database must be back within 30 minutes". The outer track is how that sentence becomes a tracked objective, a budget and an estimate and how the choice among failover, restore and PITR is made against them.   

aiHelpDesk does not write your BCP and does not replace the business impact analysis behind it. It supplies the database-level evidence a BCP needs: what recovery has actually taken, what it is likely to take and what a decision to wait costs.

## At a glance

| Level | 🔁 Inner track: handling incidents | 🔁 Outer track: objectives and evidence |
|---|---|---|
| 0 | Knowledge is in people's heads | Backups exist, never restored |
| 1 | Runbooks in a wiki | Backups tested ad hoc, no objectives |
| 2 | Alerts and scripted runbooks, a human decides | Quarterly drills, RTO/RPO compared by hand |
| 3 | An agent diagnoses and advises (read-only) | Availability SLO set, RTO derived from it |
| 4 | An agent acts under policy and approval | Objectives tracked, ledger against budget, controls on overrun |
| 5 | [Playbooks](PLAYBOOKS.md) versioned and certified before they go live | Drills calibrate objectives, estimates checked, cost of delay priced |
| 6 | Resolution measured per playbook version, postmortems automatic | The loops compound: the system shows whether it improved |

---

# 🔁 Inner track: how you handle incidents

## Inner 0: Knowledge lives in people

**Pain Point**: The one person in the team who knows why the connection count spikes on the first of the month is on holiday. Every incident is partly rediscovery.

**How aiHelpDesk helps**: It does not, until knowledge is written down somewhere. Starting by recording what the best person does is the highest-value step at this level, with or without us.

## Inner 1: Runbooks

**Pain Point**: The wiki page exists, but nobody can say whether it is current, whether it works or which of three seemingly related pages is the right one. The runbook was written for the last incident, not this one.

**How aiHelpDesk helps**: The [Vault](VAULT.md) holds runbooks as playbooks that are tested rather than merely written down: each is run against an injected fault before it is trusted and carries its own pass rate. Free-text symptoms are matched to the right playbook automatically ([routing](API.md#automatic-routing-and-playbook-selection)).

**Status**: Shipped.

## Inner 2: Alerts and scripted runbooks

**Pain Point**: The pager fires at 2am and a half-awake oncall engineer runs the script, sometimes not even the right one and often not knowing or having a context of the thing the day shift knows (the the quarter end heavy loader session you must not kill even if it saturates the CPU, depletes the memory, throttles the I/O and slows everything else to a grinding halt).   

In our experience, at this level of maturity, the triage takes considerably longer than the actual fix.

**How aiHelpDesk helps**: The agent does the R/O triage first: pulls the evidence, narrows to a cause, forms the hypotheses and hands the person a diagnosis with its reasoning and the evidence behind it, the list of rejected hypotheses, instead of a blank terminal. The site-specific knowledge is added as a [site note](VAULT.md#vault-note) by a named expert and becomes part of the next playbook version.

**Status**: Shipped.


## Inner 3: An agent that diagnoses and advises

**Pain Point**: The advice is just an advice: someone still has to do each step and a model that advises without responsibility for the outcome says things that sound right and are not. Hallucinated commands and invented targets are the real risk of introducing one (see the "stranger on the Web" vs. "Crystal Ball" vs. professionally authored, tested, certified playbooks [comparison](https://medium.com/google-cloud/dont-ask-your-ai-to-diagnose-production-unless-you-ve-given-it-a-structured-guided-playbook-46195c2aae71#c406)).

**How aiHelpDesk helps**: The multi-layer [AI governance](AIGOVERNANCE.md) system: anti-hallucination checks on what the agent says it found, [a tool registry](TOOL_REGISTRY.md) that bounds what it can call and an audit trail of every call, including those that were rejected.

**Status**: Shipped.


## Inner 4: An agent that acts, under governance

**Pain Point**: You want the remedy carried out, not just described, but not by something that can drop a table or cause some other irreversable damage or address the wrong problem / wrong databavse at 2am. Autonomy without limits is the thing you will not buy.

**How aiHelpDesk helps**: Agents act through playbooks, with the human operator's approval [step by step](PLAYBOOKS.md#step-approval-gate) or autonomously where [you allow it](PLAYBOOKS.md#approval-modes), under the [policy engine](AIGOVERNANCE.md#3-policy-engine) and [blast-radius guardrails](AIGOVERNANCE.md#5-guardrails). A rule in a playbook is an advice. The policy engine and the approval gate are what hold. Everything is strictly recorded in the tamper-proof audit trail. aiHelpDesk only takes on a destructive action (e.g. a PITR with the data loss) if additional layers of post AI Governances [safeguards](BACKUP.md#three-layers-stand-between-a-diagnosis-and-restore_from_backup) allow it.

**Status**: Shipped.


## Inner 5: Playbooks certified before they go live

**Pain Point**: A new playbook version "looks right" and goes live. You find out it is worse on the next real incident. Fixing one thing breaks another and nobody notices.

**How aiHelpDesk helps**: The [consistency gate](CONSISTENCY.md): the same fault is injected N times and a playbook is certified STABLE on pass rate and spread before it enters rotation. Versions [are compared](VAULT.md#vault-playbook-compare) and can be [rolled back](VAULT.md#vault-rollback) with a reason on the audit trail. A state check reads the database, not the agent's account of what it did.

**Status**: Shipped.


## Inner 6: Resolution measured, postmortems automatic

**Pain Point**: After the incident someone is meant to write the postmortem. They are tired, the timeline is in four tools and the action items are forgotten. And nobody can say whether the fourth incident of a kind went better than the first.

**How aiHelpDesk helps**:
- **Postmortem**: [`vault postmortem`](POSTMORTEM.md) assembles it from the audit trail and run history (timeline, diagnosis with its verification flags, the recovery against its objectives, what changed in the playbook since the class was last seen, how it compares with earlier occurrences), for a person to review and add context to, not to rewrite from scratch. A model writes none of it unless asked for a labelled hypothesis. **Status**: v0.37.

- **A breach becomes a follow-up that a person closes**: a recovery that overran an objective or its plan is shown with a *proposed* [site note](VAULT.md#vault-note), filed on request under a named person's name, for someone with authority to confirm. The person can add what they now know in their own words (`--lesson`) or close it with a recorded decision (a policy or objective changed instead or accepted and why, each with a name and a reason). `vault postmortem list` is the worklist: for each restore, whether it has no follow-up, a proposed note, a closure, a confirmed note or a version built from one. This is where the two tracks join and a person closes the join. **Status**: v0.37, built; run on a lab incident, with no note from it confirmed yet.

- **Institutional operational knowledge that compounds**: Three loops: playbook, recurrence, estimates and [a dedicated command](VAULT.md#vault-learning) that for each loop compares an outcome with the same signal after a change and says "not enough data" rather than printing a trend it cannot support. **Status**: v0.37.

---

# 🔁 Outer track: objectives and evidence

## Outer 0: Hope

**Pain Point**: Backups run and the dashboard is green. Nobody restored one (at least not regularly) end to end, so "we have backups" is a belief.

**How aiHelpDesk helps**: Backup verification (e.g. [ensuring the continuity of a WAL chain](BACKUP.md#wal-continuity-the-restore-refuses-a-chain-it-cant-finish) *before* starting a restore) and fire drill restores onto a verified clone, so that it can be watched without touching production. A manual restore to a scratch host also works and is the highest-value step on this track.

**Status**: Shipped.


## Outer 1: Define

**Pain Point**: A backup was tested once. Without a stated objective no restore can be called good or bad and an outage is judged by who is angriest.

**How aiHelpDesk helps**: Per-database RTO and RPO as the formally [declared objectives](OBJECTIVES.md), which turn a restore from a story into a pass or a miss. Write the number down even if it is wrong: a drill can then prove it wrong.

**Status**: Shipped.


## Outer 2: Rehearse

**Pain Point**: Quarterly drills and a set RTO, compared by a person afterwards. This is four data points a year, each on a good day with people ready and the comparison that lives in a document. Between drills nothing checks the number and a server that is rarely restored has an RTO that is a guess.

**How aiHelpDesk helps**: Drills run as automated tests on a verified clone, with the formal [plan-versus-actual](PITR.md#plan-vs-actual) timings and a [DRILL OVERDUE](RESTORE_OPS.md#27-the-reminder) reminder when the interval lapses, so the practice does not depend on someone remembering. Drill results are kept apart from [real incident history](VAULT.md#vault-incidents).

**Status**: Shipped. Drills run as a separate evidence set on a verified clone: v0.37.


## Outer 3: Tie to the SLO

**Pain Point**: The application promises 99.9% and nobody has worked out what that means for the database or for how long a restore may take. The RTO is a number someone picked unrelated to the app availability SLO (a common rule of thumb is to add a nine for each immediate downstream dependency such as the database, however that is just a heuristic and your own dependency maths may differ).

**How aiHelpDesk helps**: Availability objective alongside RTO and RPO per database, with the [error budget](OBJECTIVES.md#52-the-availability-budget) they imply. Deriving and setting the database SLO from the application's is still your decision.

**Status**: Shipped.


## Outer 4: Track and govern

**Pain Point**: There's no formal restore/downtime estimation practice. If there's, the remaining error budget is either not formally tracked or not compared against *before* a decision to restore is made. If a restore is projected to cost more than the remaining budget for this month, the decision is improvised under pressure, with nothing written down about who was allowed to decide it and based on what ground (e.g. what were the artifacts that supported this decision).

**How aiHelpDesk helps**:   
* All three objectives are tracked automatically. 
* Every outage and restore goes into a [**ledger**](OBJECTIVES.md#53-the-availability-ledger) compared with the **budget**
* Formally defined, ahead of time [**controls**](OBJECTIVES.md#54-the-budget-at-the-gate) decide what happens when the budget is projected to be exceeded (for example, a PITR that would blow the budget needs a named approver and a justification, a ticket and a refusal is recorded as a decision too). This is where the BCP's menu of options becomes a governed choice.

**Status**: Shipped.


## Outer 5: Calibrate

**Pain Point**: The plan said 20 minutes. The restore took 52. Next time the plan says 20 again and decisions made on it, such as whether to wait for a better answer or accept data loss, were made on a figure nobody had checked.

**How aiHelpDesk helps**:
- **Estimate-accuracy loop**: the [planned recovery time](OBJECTIVES.md#55-the-recovery-time-estimate) is checked against what restores actually took, by basis (declared RTO, longest drill, past restores), with [a verdict](VAULT.md#the-recovery-estimate-loop) once there are enough samples. **Status**: Shipped.
- **Declared versus demonstrated**: "RTO 30 min, met 40% of the time, p90 52 min", for a person to act on. The system never changes an objective on its own. **Status**: Planned.
- **Cost of delay and priced alternatives**: what [waiting an hour costs](PITR.md#what-waiting-costs) against the budget and the cost of each option (failover, restore, PITR) side by side. **Status**: Shipped.


## Outer 6: Compound

**Pain Point**: The tracks do not talk. Incident handling may improve, but nobody can say whether that mattered to the business and if so, to what extent. Objectives are tracked, but nothing makes the next recovery better. And a "better" may not be formally defined either.

**How aiHelpDesk helps**: The loops close across the tracks. The inner loop's improvement shows up in the outer track's numbers and the outer track's evidence (e.g. what an hour of delay costs) tells the inner track where to improve first. Today the estimate loop is the part that crosses over; the rest of the connection is listed in [OBJECTIVES.md §6.2](OBJECTIVES.md#62-how-it-connects-to-the-vault-flywheel) with its status and several rows there are not built yet.

## Level 6 on both tracks: four things institutional memory can do

"Institutional memory that compounds" is one of four properties and a shop may need the others more than the first. All four describe the **Remember** half of the inner track, each with a counterpart on the outer track (an estimate that improves, a drill that re-tests an objective). Each has its own evidence and its own status and none is claimed beyond it.

| Property | The pain it answers | What aiHelpDesk does | Evidence and status |
|---|---|---|---|
| **Rises**: the record gets better over time | The fourth incident of a kind is handled no better than the first | The three loops ([`vault learning`](VAULT.md#vault-learning)): playbook, recurrence and estimate | Not yet. As of v0.37 we haven't yet proven that a recurrence loop shows **a speed-up** |
| **Holds**: it does not degrade when something changes | A rigid runbook breaks when the environment, the database or the commands change. The people who knew how to adapt it are not there | [Playbooks](PLAYBOOKS.md) are guidance an agent applies, not a script and a version is certified against the fault before it goes live and can be re-certified after a change ([`vault certify`](VAULT.md#vault-certify), [`vault playbook-compare`](VAULT.md#vault-playbook-compare)) | Partial. One version spared a protected session on a small flood and on one of about ninety idle sessions, but the two settings differed by accident. A deliberate certification under changed conditions, against a scripted baseline, is not done |
| **Remembers what not to do**: a path that went wrong is not taken again | A recovery that exceeded an objective is repeated by the next person who has not heard | A [site note](VAULT.md#vault-note) from a named person is built into the next playbook version; the estimate loop makes the next plan price a slow path honestly | The mechanism is shipped and so is the link from a recorded breach to a *proposed* note awaiting confirmation (`vault postmortem --file-notes`), a person's own lesson (`--lesson`), a recorded decision to close without one and a worklist of where each breached restore stands (`vault postmortem list`), all v0.37. Run on a lab incident only; no note from a postmortem has yet been confirmed and built into a version, so nothing here is evidence that it compounds. A note is advice: a path that must never be taken belongs in policy |
| **Transfers**: it outlives the person and crosses teams | The person who handled the last incident left. A second team faces the same failure on a different database | Playbooks and confirmed notes are shared across a deployment. [Stability certification](CONSISTENCY.md) measures whether the agent's result is the same run to run | Untested across teams and platforms. Needs scoped notes with a promotion step and a view of a new database's *first* occurrence against the history elsewhere (v0.38); access between teams must be checked first |

### **Where the postmortem fits**   
It is the first place the two tracks are joined in something that is built and has run: a breach on the outer track (what was promised against what the recovery took) becomes, through a person, a lesson, a recorded decision or a note built into the next playbook version on the inner track, and the next postmortem of the class shows it. [POSTMORTEM.md](POSTMORTEM.md#1-the-loop) describes the loop and its limits. It makes the loop visible and closable; it is not evidence that anything compounds.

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

The shaded boxes are a human operator's input.

These are the three questions of the AWS [DVT framing](https://www.linkedin.com/pulse/compounding-enterprise-rahul-pathak-3xqtc/) (data, velocity, time) as it applies to database operations: 

* *Rises* is velocity times data. 
* *Holds* is a property of time: it can only be shown by surviving changes over a long period and cannot be backfilled. 
* *Transfers* pools the data across databases and teams and a breach is the costliest, most valuable data there is, which is what *remembers what not to do* keeps.

Across a large enterprise with many teams and databases, *transfer* is where shared memory pays most and where it needs the most care. A local fact ("this loader's sessions must not be killed") must stay local, while a general lesson ("beyond about 1 TB a PITR took three times the plan") should reach every team and the step between them is a person with authority promoting it, as a note is confirmed today. This mechanism elevates team-specific lessions to the org-wide knowledge, however nothing crosses to another customer, so the scope is limited to one organisation.

---

# High availability and disaster recovery

Failover and promotion are not yet covered. They are the next step of the outer track: a standby, an automatic or approved promotion and the objectives applied to it, so that "restore" is one option among several in the BCP's menu and not the only one.   

**Status**: v0.38 ([HA_DR.md](HA_DR.md) describes the direction).

---

# Reading your profile

| Profile | What it usually looks like | Where the pain is |
|---|---|---|
| **inner 2, outer 2** | Well-run, manual. Alerts, scripts and quarterly drills. | Between drills; the knowledge that leaves with a person; slow triage at night. |
| **inner 4, outer 1** | Capable automation, no objectives. | You cannot say what good looks like or whether it is being met. |
| **inner 1, outer 4** | Strong on paper, weak in practice. | Objectives that nobody can act on quickly enough to meet. |
| **inner 5, outer 5** | Mature on both. | What is left is whether the loops compound; level 6. |

## Where to start

- **Level 0 or 1 on either track:** the highest return is a restore you have watched or a runbook you have tested. Start there, with or without us.
- **Level 2 on both:** you probably do not need us to be safe. You may want us if the comparison against the RTO keeps lapsing between drills or the same incident keeps teaching the same lesson to a different person.
- **Level 3 and above:** tracking, governance and the loops stop being nice to have, because the numbers are too many and too frequent for a person to keep.

If a row says v0.38 or not planned yet, do not buy it as a feature. We would rather show you a gap than a claim you cannot check.

## See also

| Document | What it covers |
|---|---|
| [WHY_AI_SRE.md](WHY_AI_SRE.md) | Why an AI SRE is more than faster incident response; what the model does and does not do. Read it for why the inner track uses a model at all |
| [VS_YOUR_SCRIPTS.md](VS_YOUR_SCRIPTS.md) | Seven questions to ask of the scripts and runbooks you already have and where aiHelpDesk adds nothing. A companion for placing yourself on the outer track |
| [OBJECTIVES.md](OBJECTIVES.md) | `rpo`, `rto`, `availability_slo`, the budget, the ledger and the estimate behind the outer track |
| [VAULT.md](VAULT.md) | The flywheel behind the inner track and the `vault learning` loops |
| [RESTORE_OPS.md](RESTORE_OPS.md) | Drilling a restore before you need one |
| [HA_DR.md](HA_DR.md) | The direction for failover and promotion (v0.38) |
| [FOR_WHOM.md](FOR_WHOM.md) | Who aiHelpDesk is for and whether it replaces DBAs and SREs |
| [CUSTOMER_RIGHTS.md](CUSTOMER_RIGHTS.md) | The ten commitments aiHelpDesk makes to operators |
