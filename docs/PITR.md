# aiHelpDesk Point-in-time recovery (PITR)

`restore_from_backup` ([BACKUP.md §3](BACKUP.md#3-restore-from-backup-after-data-loss)) puts a database back
as it was at the **end of the archive**. That is the right answer when the data directory is gone. It is the
wrong one when the damage is in the latest data: a table dropped by mistake, a bad deploy, logical
corruption, etc. Replaying the archive to its end replays the damage. Point-in-time recovery restores the
database as it was at a moment **a person chose** and discards everything after it. Yes, that means data loss, but a deliberate one.

aiHelpDesk does this for a single pgBackRest-managed PostgreSQL instance, to a **time** or an **LSN**, whether
the instance is down or still serving.

| | `restore_from_backup` | point-in-time restore |
|---|---|---|
| Restores to | the end of the archive | a time or an LSN a human chose |
| Instance | down only | down or **running** (the gate must allow stopping it) |
| Who chooses the end point | nobody: pgBackRest's default | a human, never the model |
| Discards | nothing archived | everything committed after the target |
| Started by | the data-loss chain, automatically after a gate | a person, with the target, through a gate they approve |
| Playbooks | `pbs_pgbackrest_restore_remediate` | `pbs_pgbackrest_pitr_triage` → `pbs_pgbackrest_pitr_remediate` |

What is verified and where, is in [§8](#8-whats-verified). What it does **not** do is in [§7](#7-limits).

---

## Table of Contents

1. [The safety model](#1-the-safety-model)
2. [The pieces](#2-the-pieces)
3. [The flow](#3-the-flow)
4. [Operating it](#4-operating-it)
   - [The short way: `helpdesk-client`](#the-short-way-helpdesk-client)
5. [A running instance](#5-a-running-instance)
6. [Checking where recovery stopped](#6-checking-where-recovery-stopped)
7. [Limits](#7-limits)
8. [What's verified](#8-whats-verified)
9. [When it refuses](#9-when-it-refuses)
10. [Why it is built this way](#10-why-it-is-built-this-way)

[Related](#related)

---

## 1. The safety model

A restore that stops at the wrong moment destroys data silently. So the one input that decides how much is
thrown away, the recovery target, is kept out of the model's reach entirely and every step that could
destroy data is bound to what a person looked at.

1. **The target is a structured field a human supplies.**   
   `recovery_target` is `{"type": "time"|"lsn", "value": ...}` on the run request and again on the gate approval. Go validates its shape. It reaches the
   sysadmin agent in the A2A message metadata (`recovery_approval`) and the restore tool reads it from the
   request context. The model-facing `restore_to_point_in_time` takes only `target` (which instance) and
   `stanza`: it has no argument for where to stop and a model cannot pass, change or invent one. Without an
   approval it refuses outright.
2. **The approval is bound to a plan.**   
   The dry run, `plan_point_in_time_recovery`, reports which backup would
   be restored, whether the archived WAL is continuous, what would be discarded and a **plan digest**: a
   short hash of the stanza, the backup, the target and the timeline. The operator approves *that digest*. The
   restore recomputes the plan from the repository and refuses if it no longer matches.
3. **The chain always stops at a human.**   
   The boundary into `pbs_pgbackrest_pitr_remediate` is a gate with
   reason `recovery_target_required`. No approval mode passes it, `force` included and neither does
   `skip_trust_gate`. The playbook cannot be started directly (`409`).
4. **Stopping a running instance is a separate authorization.**   
   `allow_stop_serving` is its own flag on the approval. Approving the target does not imply it.
5. **The target is immutable.**   
   The run stores its target (`recovery_target` on the run record). A gate approval may restate it, never change it (`409`).
6. **Data loss is acknowledged.**   
   `acknowledge_data_loss: true` is required: everything committed after the target is discarded.

```mermaid
flowchart TB
  H["Operator<br/>target + plan digest + acknowledgements"]
  G["Gateway<br/>validates · stores on the run · holds the gate<br/>recovery_target_required"]
  A["Sysadmin agent<br/>reads the approval from the request context"]
  T1["plan_point_in_time_recovery<br/>(read-only)"]
  T2["restore_to_point_in_time<br/>(destructive)"]
  D["PostgreSQL + pgBackRest repository"]
  M["Model<br/>chooses which tools to call, never the target"]
  H -->|"run request, gate approval"| G
  G -->|"A2A metadata: recovery_approval"| A
  M -->|"target + stanza only"| A
  A --> T1
  A --> T2
  T1 -->|"reads"| D
  T2 -->|"checks the digest, then restores"| D
```

## 2. The pieces

| Piece | What it is | Where |
|---|---|---|
| `plan_point_in_time_recovery` | Dry run. Read-only. Selects the backup (the newest that finished before the target), checks WAL continuity to the end of the archive, places the target in the archive, reports what would be discarded and the digest | [tools page](tools/sysadmin.md#plan_point_in_time_recovery) |
| `restore_to_point_in_time` | The restore. Destructive, policy-gated. Down or running instance | [tools page](tools/sysadmin.md#restore_to_point_in_time), [MUTATION_TOOLS §1.15.1](MUTATION_TOOLS.md#1151-restore_to_point_in_time--restore-to-a-recovery-target) |
| `verify_restore_recovery` | After the restart: reads PostgreSQL's own log and checks it stopped at the target | [tools page](tools/sysadmin.md#verify_restore_recovery) |
| `pbs_pgbackrest_pitr_triage` | Entry-point playbook. Read-only: plans the target, reports the plan, hands on to the restore only if it is feasible | [`playbooks/pgbackrest-pitr-triage.yaml`](../playbooks/pgbackrest-pitr-triage.yaml) |
| `pbs_pgbackrest_pitr_remediate` | Terminal playbook: restore, restart, check the instance, verify where recovery stopped. Reachable only through the gate | [`playbooks/pgbackrest-pitr-remediate.yaml`](../playbooks/pgbackrest-pitr-remediate.yaml) |
| Gateway fields | `recovery_target` on the run; `recovery_target`, `plan_digest`, `acknowledge_data_loss`, `allow_stop_serving`, `acknowledge_objective_breach` on the gate | [§4](#4-operating-it) |
| `db-pitr-dropped-table[-k8s]` | The faults that exercise all of the above | [FAULTTEST.md §6.6](FAULTTEST.md#66-point-in-time-recovery-faults-pitr) |

## 3. The flow

```mermaid
sequenceDiagram
  autonumber
  participant O as Operator
  participant G as Gateway
  participant T as pitr_triage (model)
  participant R as pitr_remediate (model)
  participant P as PostgreSQL + repo
  O->>G: POST playbooks/{id}/run  recovery_target
  G->>T: A2A metadata: the target (to plan, not approved)
  T->>P: plan_point_in_time_recovery
  T-->>G: FINDINGS plan_status=feasible, plan_digest=…  TRANSITION_TO restore
  G-->>O: pending_gate, next playbook pitr_remediate (gate held until a target is approved)
  O->>G: approve: recovery_target + plan_digest + acknowledge_data_loss (+ allow_stop_serving)
  G->>R: A2A metadata: the full approval
  R->>P: restore_to_point_in_time (flush, stop, restore)
  R->>P: restart_container / restart_service
  R->>P: verify_restore_recovery
  R-->>O: FINDINGS: recovery point, what was discarded, where the old WAL is
```

For a **running** instance the restore step expands ([§5](#5-a-running-instance)).

## 4. Operating it

Steps 2 and 3 can be done with `helpdesk-client` ([the short way](#the-short-way-helpdesk-client)), with the
API as below or in the Decision Hub ([DECISIONS.md](DECISIONS.md)). `$GW` is the Gateway, `$KEY` a key that may
approve gates.

**1. Start the triage with the target**   
Find the playbook, then run it:

```bash
PB=$(curl -s "$GW/api/v1/fleet/playbooks?series_id=pbs_pgbackrest_pitr_triage&active_only=true" \
       -H "Authorization: Bearer $KEY" | jq -r '.playbooks[0].playbook_id')

curl -s -X POST "$GW/api/v1/fleet/playbooks/$PB/run" \
  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" -H "X-Purpose: diagnostic" \
  -d '{
    "connection_string": "pgbackrest-db",
    "gate_escalation":   true,
    "recovery_target":   {"type": "time", "value": "2026-10-28T14:05:00Z"}
  }'
```

A time is RFC3339 **with a zone**; an LSN is `X/Y`. A malformed target is a `400` and nothing is recorded. A bare
`2026-10-28 14:05:00` is refused for that reason. To get the right form from the database's own clock:

```sql
SELECT to_char(clock_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"');
```
Use the database's own clock when you note the moment: `SELECT clock_timestamp()`.

**2. Read the plan**   
The response is `pending_gate` with `transition_target` `pbs_pgbackrest_pitr_remediate`
(`gate_reason` is reported only when the request did not set `gate_escalation`; the gate holds either way and an
approval without a target is refused) and the triage's `escalation_findings` carry `plan_status`, `plan_digest`, `backup_label`, `timeline`,
`archive_end_time`, `data_loss`, `instance` (down or serving) and `archive_flush_required`. The digest in
those findings was reported by a model. To review the plan itself, ask the sysadmin agent, as the harness
does:

```bash
curl -s -X POST "$SYSADMIN/tool/plan_point_in_time_recovery" \
  -H "Authorization: Bearer $SYSADMIN_KEY" -H "Content-Type: application/json" \
  -d '{"trace_id":"tr_review_1","purpose":"diagnostic","args":{"target":"pgbackrest-db","stanza":"main",
       "recovery_target_type":"time","recovery_target_value":"2026-10-28T14:05:00Z"}}' | jq -r .output | jq .
```

Read `status`, `backup_label`, `data_loss`, `data_loss_estimate`, `instance_serving`, `archive_flush_required` and
`plan_digest`. A plan that is not `feasible` has a `detail` saying why; do not approve around it.

`data_loss_estimate` says how much the restore throws away, as far as it can be measured without reading WAL:

| Target | Instance | You get | Precision |
|---|---|---|---|
| time | serving | the span from the target to the database's own clock now | exact and growing until the instance is stopped |
| time | down | the span from the target to when the newest archived segment reached the repo | an upper bound |
| LSN | serving | WAL bytes from the target to the instance's current position | exact |
| LSN | down | WAL bytes and whole segments from the target to the end of the newest archived segment | an upper bound |

It cannot tell the bad writes from the good ones (everything after the target is counted) and on a down instance it
cannot see WAL that was never archived. Each estimate lists what it leaves out under `unmeasured`. It is not part of
the plan digest, so it can move while the plan waits for approval; `as_of` says when it was made. The result of the
restore carries a `data_loss` figure measured when the restore ran, to compare with the one that was approved.

### **Transactions, counted from the WAL**   
The plan also decodes the WAL it would discard with `pg_waldump` and says how many transactions committed after the point where recovery would stop (`data_loss_estimate.transactions` and in
`Estimated loss` as "N transactions committed after the target would be discarded"). Where recovery stops follows
PostgreSQL's own rules:  
  * For a **time** target it stops before the first commit or abort, in WAL order, later than the
target and everything after it is lost, including a later commit with an earlier timestamp  

  * For an **LSN** target it applies the first record at or after the target and stops there. The count is exact for a serving instance read to its
own position and says **at least N** when the read did not reach the end of what the instance wrote: a down instance
(WAL it never archived is not there), more than 16 segments (256 MiB at the default size) after the target, an
unknown data directory or a record the reader did not understand. When it cannot be made, `transactions` says why
(`pg_waldump` not installed, an archive segment that would not come back, a read that was cut short) and the figures
above stand alone: it is never turned into "nothing lost".

"Exact" means exact for the WAL that has been written: the read stops at the instance's own write position
(`pg_current_wal_lsn()`), the furthest `pg_waldump` can read. A commit whose record is still in the WAL buffers is
not in the count until the WAL writer writes it (`wal_writer_delay`, 200 ms by default). That is only a commit
PostgreSQL reported as done before it was written: one under `synchronous_commit = off` or a transaction that took
an id and wrote nothing else. A commit that wrote data under the default setting is flushed before it returns, so it
is always counted. (Found by a test whose "commits" were `SELECT txid_current()`: they are in the second group.)

How it runs: one script as the `postgres` user on the instance (Docker, Kubernetes, SSH host or colocated), which
fetches the archived segments with `pgbackrest archive-get` into a temp directory (removed afterwards) and reads the
instance's own unarchived WAL in place from `pg_wal`, bounded at its current position. The binary is found by the
server's major version (`/usr/lib/postgresql/N/bin`, `/usr/pgsql-N/bin`), then on `PATH`. It runs with `TZ=UTC`,
because `pg_waldump` prints a zone abbreviation of the host's own zone otherwise and a commit whose time cannot be
read as UTC is never guessed.   
This is work on a production host at plan time, so it can be turned off:
`HELPDESK_PITR_COUNT_TRANSACTIONS=off` (also `0`, `false`, `no`) on the sysadmin agent and the plan then says it
was not counted and why. The restore's own estimate, made after the stop, does not repeat the count: the plan's is
what was approved and the audit record keeps it (`loss_commits`, `loss_commits_at_least`, `loss_commits_status`,
`loss_commits_reason` on the option). See [OBJECTIVES.md §6.3](OBJECTIVES.md#63-what-this-depends-on-and-what-could-mislead)
for what was verified on a real host.

#### **Against the objective**   
The estimate is set against the database's `rpo` ([OBJECTIVES.md](OBJECTIVES.md)) in
`data_loss_estimate.objective` and `helpdesk-client --pitr-plan` prints it as `RPO check`. It is a flag, not a
refusal: in a PITR case the loss of data is by choice and the person at the gate may accept more than the objective.
What it must not do is let them accept it unaware, so every case says something concrete:

| `status` | Meaning |
|---|---|
| `within` | The loss is within the `rpo` (for an upper-bound estimate, even at that bound) |
| `exceeds` | The loss is more than the `rpo`; the detail says by how much. For an LSN target it is a loss proven to be *at least* that much, from a lower bound ([below](#lsn-targets-and-the-lower-bound)) |
| `may_exceed` | The estimate is an upper bound (a down instance) and the bound is over the `rpo`: the real loss may be less |
| `not_comparable` | An LSN target has no exact time span until the WAL is read and its lower bound (if it has one) does not already exceed the `rpo`: the detail gives what is known |
| `no_objective` | No `rpo` for this database, its environment or the fleet or the target is not a configured database: the loss is unchecked |
| `objective_invalid` | The config tried to set an `rpo` and got it wrong (`problems` says how): fix `infrastructure.json` and treat the loss as unchecked |

`exceeds` and `may_exceed` print as `RPO CHECK (!)`. The comparison also appears on the restore result's `data_loss`.

#### **What approving demands**   
Whether a breach only needs showing or needs a separate acknowledgement or is
refused effectively blocking a restore, is what the database's `enforcement` ([OBJECTIVES.md §3](OBJECTIVES.md#3-values)) setting dictates:

| `enforcement` | Loss `exceeds` the `rpo` | Loss `may_exceed` it | Anything else |
|---|---|---|---|
| `warn` (the default) | shown | shown | shown |
| `acknowledge` | needs `acknowledge_objective_breach` | needs `acknowledge_objective_breach` | shown |
| `refuse` | the restore is refused, whatever is acknowledged | needs `acknowledge_objective_breach` (an upper bound is not proof of a breach, so it asks and does not refuse) | shown |

An `objective_invalid` verdict (the `rpo` is set but cannot be read or the database names an environment that is
not declared and has no `rpo` of its own) is not "nothing to check": the check could not be made. Under
`acknowledge` or `refuse` it needs `acknowledge_objective_breach` as well (it asks and does not refuse, since
nothing is known to be breached), so a typo cannot quietly switch a strict enforcement off. Under `warn` it is
shown. A problem with some *other* setting is not an invalid `rpo`.

"Anything else" is `within`, `not_comparable` (an LSN target whose lower bound proves no breach) and
`no_objective` (nothing is set at all): with nothing to compare, the restore has nothing to enforce and says so.

#### The downtime budget at the gate

A restore costs downtime as well as data and the SLO allows only so much of it. The plan carries a second check,
`availability_budget` (`helpdesk-client --pitr-plan` prints it as `BUDGET CHECK`): what is left of the database's
downtime budget, set against the restore, which stands for its duration with the declared `rto` as an upper bound.
Its verdicts mirror the `rpo`'s (`within`, `may_exceed`, `exceeds`, `not_comparable`, `no_objective`,
`objective_invalid`, plus `ledger_unavailable` when what has been spent cannot be read) and what approving demands is
the database's separate `availability_enforcement`, `warn` unless set. Refusing applies only to an instance that is
serving; one that is already down asks for the acknowledgement instead. There is one `acknowledge_objective_breach`
for both checks and the recovery decision records which objectives stood in the way. All of it is in
[OBJECTIVES.md §5.4](OBJECTIVES.md#54-the-budget-at-the-gate).

The plan also shows how long this server's restores have actually taken (`Past restores`: the median and the longest
over the last 90 days from three samples and a p90 only from ten, from real incidents only, with the sample size) and
how many of them broke the declared `rto` (`RTO check`). With that history the budget check takes the restore to last
as long as the history says (the p90 or the longest while there are fewer than ten) and not as long as the `rto`;
without enough of it (fewer than three resolved restores of this server) the declared `rto` stands, as an
upper bound. The history is information: it never refuses a restore. See
[OBJECTIVES.md §5.5](OBJECTIVES.md#55-the-recovery-time-estimate).

A server that has not had three real restores can get a figure from **restore drills**, which are the practice restores of its backup
onto a copy you bring, verified and recorded by aiHelpDesk (`helpdesk-client --drill-record`).   

While there are fewer than three real restores, drills plan the restore instead (the `Restore drills` line, worded "demonstrated on a copy, not on
this server") and from three the real restores take over and the drills stay beside them, never mixed in.   

A drill breaking the `rto` raises `RTO CHECK (!)`, and a database with an objective that has no verified drill within
`drill_interval` (90 days unless set) shows `DRILL OVERDUE (!)`. Neither refuses anything. A drill does not charge the
availability budget and is not an incident. A drill reads shorter than a real restore of the same server (3 s against 35 s
on a small test database), so a drill-planned figure is a lower bound. See [RESTORE_OPS.md](RESTORE_OPS.md).

#### LSN targets and the lower bound

An LSN has no time attached until the WAL is read, so a restore to one has no exact span of history to set against
the `rpo`. It does have a lower bound. The segment of archived WAL that holds the target reached the repository at
a known time and nothing is archived before it is written, so the record at the target is at least that old: the
loss is **at least** the time from then to the end of the history (the instance's clock, for a running instance;
the end of the archive, for a down one). The plan prints it ("at least 16d 13h of history") and a lower bound that
already exceeds the `rpo` proves a breach: the verdict is `exceeds` and the enforcement applies, including `refuse`.

- A lower bound **within** the `rpo` proves nothing, because the real loss may be more. The verdict stays
  `not_comparable` and the detail says what is known.
- Measured to a running instance's clock, the bound has a 60-second allowance taken off for the difference between
  that clock and the repository's and assumes the two agree to within a minute. Measured to the end of the
  archive, both times come from the repository and nothing is taken off.
- A target in WAL that is **not archived yet** (a running instance, before the flush) has no segment to measure
  from. It has no bound and stays `not_comparable` and unenforced. Reading the WAL for the exact commit time
  would close that; it is not done yet.

The same rules as a chart, from the loss measured just before the stop to what approving demands:

```mermaid
flowchart TD
    A(["Loss measured just before the stop"]) --> B{"Can it be compared with the rpo?"}
    B -- "LSN target: no exact time span" --> L{"Lower bound from the target's archive segment?"}
    L -- "over the rpo: a breach is proven" --> E
    L -- "none (not archived yet) or within the rpo" --> N1["not_comparable<br/>shown, NOT enforced"]
    B -- "no rpo anywhere" --> N2["no_objective<br/>shown, not enforced"]
    B -- "rpo unreadable or environment not declared" --> I["objective_invalid"]
    B -- "yes" --> C{"Loss against the rpo"}
    C -- "within" --> W["within<br/>shown"]
    C -- "over, exact (running instance)" --> E["exceeds"]
    C -- "over, an upper bound (down instance)" --> M["may_exceed"]

    E --> EN{"enforcement"}
    EN -- "warn (the default)" --> OK["Proceeds<br/>breach shown"]
    EN -- "acknowledge" --> ACK["Needs acknowledge_objective_breach"]
    EN -- "refuse" --> REF["REFUSED<br/>even if acknowledged"]

    M --> MN{"enforcement"}
    MN -- "warn" --> OK
    MN -- "acknowledge or refuse" --> ACK

    I --> IN{"enforcement"}
    IN -- "warn" --> OK
    IN -- "acknowledge or refuse" --> ACK

    classDef go fill:#d7f0d7,stroke:#2e7d32,color:#000
    classDef ask fill:#fff0c2,stroke:#b8860b,color:#000
    classDef stop fill:#f6d0d0,stroke:#b71c1c,color:#000
    class OK,W,N1,N2 go
    class ACK ask
    class REF stop
```

Two things the chart does not show. A `may_exceed` or `objective_invalid` verdict never reaches `REFUSED`, even under
`refuse`: nothing is known to be breached, so it asks. And an enforcement that is unset means `warn`, but one that is
invalid or inherited by a database whose environment is not declared, means `acknowledge`, so a typo cannot quietly
weaken the check.

The plan prints what approving will demand (`Approving needs : --acknowledge-objective-breach` or `Approving :
REFUSED`) and adds the flag to the approve command it offers.

Read it before approving. A gate can be approved once: if the approval lacks a required acknowledgement the restore
refuses (nothing is stopped), but the gate is then used up and approving the same run again is refused by the Gateway
(HTTP 409, "not in `gate_pending` state"). The way on is a new triage run and approving its gate with the flag. This was
found by running it: the refusal used to say "approve the gate again".

#### **What waiting costs**   
The plan prices the restore and also says what putting the decision off costs, on two lines, because the clock does
not stop while the approval waits:

```
Waiting, budget    : estimated latest start to remain within budget, 
  		     under current assumptions: 14:17:00Z (in 4m12s), 
		     assuming a restore of 8m (the longest of 3 past restores)

Waiting, data      : the recovery target is fixed and the instance keeps 
		     taking writes, so the history a restore discards grows by 
		     a minute every minute: 18m 00s now, against an rpo of 30m 00s; 
		     estimated, under current assumptions, in 12m 00s it would exceed it
```

The budget line follows from when the ledger charges an incident, which for a PITR is not obvious:
 * `T0` is when the triage started
 * `now` is when an approver at the gate reads the plan
 * `approve` is when the gate is approved (the restore starts then)
 * `end` is when the restore's run completes and the incident closes
 * `restore` is how long the restore is planned to take, that is `end - approve`:

Here's how all of these points in time look together on a timeline:

```
                T0                    now                 approve                  end
                |-- triage + model ---|-- wait at gate ---|------ restore ----------|

the ledger
 -while waiting |.. nothing charged: not an outage yet ...|
 -once it ends  |============== charged in full: T0 -> end =========================|

real downtime                                                     |-- downtime -----|
(serving instance)
```

While the approval waits, nothing is charged, because the triage is not an outage (the restore is).   

When the restore runs and the incident ends, the ledger charges the whole span from `T0`, so the time already spent and any further wait
count in full.   

The `real` row is the downtime of a **serving** instance, which starts only when the restore stops it
(for an instance that is already down it began before `T0`, see [the two clocks](OBJECTIVES.md#two-clocks)).  

The quantities in the diagram are different measurements that share an endpoint:

| Quantity | Formula | Notes |
|---|---|---|
| Ledger charge | `end - T0` | The whole incident, charged only when it ends resolved as an outage (and counted from the start of the budget window if `T0` is before it). |
| Estimate (what past restores measure) | `end - approve` | The remediation hop. The plan uses it as the planned `restore` time. |
| Wait at the gate | `approve - (end of the triage)` | Inside the ledger charge, not inside the estimate. |
| Real downtime, serving instance | `serving again - stop` | At most `end - stop`. For a down instance it is `serving again - failure`, which starts before `T0`. |

The ledger and the estimate end at the same moment, the completion of the restore's run and differ only in where they
start: `T0` for the ledger, `approve` for the estimate. The restore fits in the budget when the ledger charge, `end -
T0`, plus what the other incidents have already spent, is no more than the budget. With the restore starting at `approve`
and lasting `restore`, that is, so the latest it can start is:

```
latest start = T0 + left - restore
```

where `left` is the budget less the other incidents, not counting this one.   

The worked example from the tests: 
- the incident is 5m old
- `left` is 33m12s 
- the restore is planned at 8m

So the latest start is `T0 + 25m12s`, which is `now + 20m12s`.

   

- **Budget**  
  An incident is charged from the start of its first run to the end of its last and counts as an outage
  only once a run has started. The triage that waits at the gate is not one (the restore is), so while the
  approval waits the open incident is not charged and what is left of the budget does not shrink.   

  Instead, it is charged in full, from its start, the moment the restore runs, so the time already spent and any further wait both count. The margin
  is therefore what is left, less the age of that incident, less how long the restore is taken to last (history or the
  declared `rto` as an upper bound) and the restore fits if it starts no later than `T0 + left - restore`.   

  The plan reads the open incident from the ledger: with exactly one that is not charged yet it takes that to be the one this restore
  is for and names it (so that an approver can check). Now, with several it says it does not know which and gives only an upper bound. An
  incident already charged as an outage is already in what is left and is not taken off twice.   

  The line is one of these: 
	 * an *estimated latest start* when there is margin
	 * *no remaining margin* when what is left is exactly what the restore needs
	 * *projected budget breach* when the restore or the open incident once charged, is taken to need more than is left (a forecast, not yet a breach)
	 * and *budget already overspent* when the ledger itself shows it  

  With no open incident in the ledger (a plan asked for outside an incident) it says there is no time already spent to count,
  and does not invent a deadline. It is the ledger's clock, not the downtime: for a serving instance the real downtime
  starts only when the restore stops it and the line says so. The latest start was checked against the ledger's own
  arithmetic: starting at it leaves the budget exactly used and one second later breaches it.

- **Data**   
  For a serving instance the target is fixed and the instance keeps taking writes, so the loss grows by a
  minute towards the `rpo`. The line says how long until it would pass it and how fast commits are landing
  when the count is exact. For an instance that is down nothing is being written, so the loss does not grow and waiting
  costs downtime, which is the budget line.

Both lines are information for the approver, not a deadline. The verdict is another matter: the `Budget check` (and
the restore's own check just before it stops anything) is made on what is left **less the age of the open incident**
that is charged when the restore runs. So a gate held open past its latest start no longer reads `within`: it reads
`exceeds`, asks for `--acknowledge-objective-breach` and under `refuse` a serving instance is refused. With several
open incidents, where which is this restore's is not known, the ledger's own figure stands.

##### Plan vs Actual

After the incident, the report sets the plan against what happened (`PLAN VS ACTUAL`): the recovery time, the data
lost at the stop and the budget. The three rows are measured at different points:

- **Recovery time**  
  This is final: how long the remediation hop took (from the approval to the restore resolving), against the figure the plan used and the rto in force.

- **Data loss**   
  This is *not* a count after the restore. It is measured immediately before the restore stops the instance,
  so it includes what accumulated while the gate waited. What was actually discarded is not counted afterwards.

- **Budget**   
  This is also final for the incident (similar to the recovery time): the ledger charges from the start of the entry run to the end of the last run,
  so the wait at the gate is in it and it is longer than the recovery time. The first figure is what the ledger had left
  *before* this incident was charged (not a forecast of what is left after the restore) and the plan's verdict on it.

```
═══ PLAN VS ACTUAL ═══  the plan of 21:47:14 against what happened
recovery time  planned 2m 00s (from the declared rto); took 1m 27s (33s under); within the rto of 30m 00s
data loss      planned 9s → within; at the stop 5m 46s → within (5m 37s more)
budget         6m 23s left before this incident (the plan said within); the incident was charged 7m 03s,
               so overspent by 40s → exceeds; the verdict changed
```

#### **A refused restore uses the gate up**   
A gate is approved once. The Gateway cannot know, when it takes an approval, whether the plan will ask for
`--acknowledge-objective-breach` (that depends on the loss and the budget measured at the moment before the stop), so
it accepts the approval and the restore tool decides. If the restore tool refuses because the acknowledgement is missing,
the instance is not stopped, but the gate is used up, the incident ends `needs_human` and a second approval of the same
gate gets a 409. The way on is to start the triage again and approve its new gate with the acknowledgement.

The plan says beforehand when the acknowledgement is needed (`Approving needs : --acknowledge-objective-breach` and
`BUDGET CHECK (!)` / `RPO CHECK (!)`) and an approver who follows it does not meet this. It is left this way on purpose:
the check that matters is the restore's own, made as the instance is about to stop and a pre-check at the Gateway would be
made on a verdict that can be stale by then. The wait the new gate costs is real, though: the incident stays open and the
new triage starts a new incident, which is another reason to read the plan before approving.

The incident that ended `needs_human` is not charged to the availability ledger (its downtime is not known) and is listed
under *Unconfirmed* in `vault budget`.

#### **Saying why and under which ticket**   
The approval can carry the reason it was given and the ticket it was given under:

```
helpdesk-client --pitr-approve <run_id> ... --acknowledge-objective-breach \
  --justification "batch corrupted the ledger; the on-call lead accepted the loss on the incident call" \
  --ticket INC-1234
```

Both are recorded in the gate's `recovery_decision` event, so they are inside the audit hash and `vault incidents`
prints the ticket on the gate line and the justification under it as the approver's words.   

The ticket is its own field (letters, digits and `. _ : # / -`, at most 64 characters) so it can be looked up and cannot carry prose. 

To look it up from the ticket side, `faulttest vault incidents --ticket INC-1234` lists the approvals given under it (time,
run, approver, target, justification), and `vault budget` prints `ticket INC-1234` on the line of the incident whose restore
was approved under one. Underneath, auditd takes `GET /v1/events?ticket=INC-1234` (an exact match: `INC-123` does not find
`INC-1234`) and the gateway's availability ledger carries `ticket` and `entry_run_id` on each entry. Two limits: only the
gate-stage decision carries the ticket, so the lookup returns the approval and the run to open next, and the ledger reads
the last 1000 recovery decisions of its window, so in a very busy window the oldest tickets may be missing from `vault budget`.
The justification is free text of up to 1000 characters, put on one line (a newline cannot forge a line of the narrative)
and with anything that looks like a password redacted, in the gate event and in the gate_acknowledged record alike.   

Neither is required unless you ask: set `HELPDESK_REQUIRE_BREACH_JUSTIFICATION=true` on the Gateway (Helm:
`gateway.requireBreachJustification`) and an approval that acknowledges an objective breach is refused, with nothing
changed, unless it carries a justification of at least 10 characters. Two limits: both are the operator's own words,
recorded and not verified and the Decision Hub takes them too (`reason`, `ticket`).

**The loss is measured again just before the instance is stopped**   
Not taken from the plan. A plan that said `within` can be approved minutes or hours later and a serving instance has gone on committing since, so the
restore carries the instance's clock forward by the time that has passed since it last asked (the archive flush
alone can take a minute and a half) and compares that. If the loss now breaches the objective, it refuses
**before stopping anything** and the refusal says so and how to proceed. A down instance is checked too.

**What is recorded**   
Every stage of the decision leaves a typed `recovery_decision` audit event:   
 * each plan that was shown
 * the gate approval or denial (who and which acknowledgements it carried) 
 * the restore's decision to proceed or refuse just before it stops anything
   *  with the reason and 
   * when the remediation hop finishes, how it ended and how long it took (the recovery duration: after the approval, covering the restore, the restart and the verification; not the downtime).   

Each carries a snapshot of the objectives that
were in force, with where each value came from and a digest of the `infrastructure.json` they were read from and
the option it was weighing with its measured loss and verdict. Refusals are recorded too, including the ones that
have nothing to do with the objective (the approved plan no longer matches, a standby, no room).   

The events are covered by the audit hash chain, so editing one afterwards breaks it. If one cannot be written (the audit service
is down) the restore is not held up for it, but the plan or result says `decision_unrecorded` and the log carries
an error, so a restore that ran without its decision on record cannot be mistaken for one that has it. They are
read back in `vault incidents <run>` (the RECOVERY DECISION section), in `vault journey --detail` and in the incident
narrative API. Fields: [AUDIT.md §4.6](AUDIT.md#46-recovery_decision-fields).

`acknowledge_objective_breach` is its own flag on the approval, like `allow_stop_serving`: it is not implied by
`acknowledge_data_loss` and does not imply it and the model has no argument for it. The Gateway passes it on and
records it in the `gate_acknowledged` event; the restore tool decides whether it was needed.

**3. Approve the plan you read**

```bash
curl -sX POST "$GW/api/v1/decisions/gate:$RUN_ID/resolve" \
  -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  -d '{
    "resolution":            "approved",
    "resolved_by":           "ops@example.com",
    "approval_mode":         "auto",
    "recovery_target":       {"type": "time", "value": "2026-10-28T14:05:00Z"},
    "plan_digest":           "3c7ae8cf0d79ffd9",
    "acknowledge_data_loss": true,
    "allow_stop_serving":    true
  }'
```

The same body goes to `POST /api/v1/fleet/playbook-runs/$RUN_ID/proceed-escalation`. `allow_stop_serving` is
needed only when the instance is serving. Leave it out for a database that is already down.

| The Gateway refuses with | Because |
|---|---|
| `400` needs the recovery target | the approval has none or it is malformed |
| `400` needs plan_digest | missing or not the 16-hex-character digest |
| `400` needs acknowledge_data_loss | not `true` |
| `409` cannot be changed once set | the target differs from the one the run was started with |
| `409` can only be reached through a gate | someone tried to run `pbs_pgbackrest_pitr_remediate` directly |

A refusal changes nothing: no state is written and no agent is called. Denying the gate
(`"resolution":"denied"`) needs none of these fields.

**4. After it.** The remediation's findings give the backup restored, the recovery point PostgreSQL logged
(`recovery stopping …`, `redo done at`, the new timeline), what was discarded and `saved_wal`.
Then:

- **Take a fresh full backup.** The database is on a new timeline.
- **Remove `saved_wal`** (`pg_wal.saved-<time>`, beside the data directory or in the pgBackRest repo volume on
  Kubernetes) once you are sure you do not need it. It holds the WAL that was in the data directory, including
  anything written after the target. It is never removed automatically ([BACKUP.md](BACKUP.md) has the open
  decision on who cleans these up).
- **If the target was wrong,** `restore_from_backup` restores to the end of the archive again: the backups and
  the archived WAL are untouched. See [§7](#7-limits) for what that cannot undo.

### The short way: `helpdesk-client`

```bash
export HELPDESK_GATEWAY_URL=$GW HELPDESK_CLIENT_API_KEY=$KEY
export HELPDESK_SYSADMIN_URL=$SYSADMIN HELPDESK_SYSADMIN_API_KEY=$SYSADMIN_KEY

# Read the plan the agent computes for that target (read-only). It prints the facts to decide on and,
# for a feasible plan, the exact approve command, digest included.
helpdesk-client --pitr-plan --pitr-server pgbackrest-db \
  --recovery-target-type time --recovery-target 2026-10-28T14:05:00Z

# Approve that plan for the triage run holding the gate.
helpdesk-client --user ops@example.com --pitr-approve plr_a3f7c1b2 \
  --recovery-target-type time --recovery-target 2026-10-28T14:05:00Z \
  --plan-digest 3c7ae8cf0d79ffd9 --acknowledge-data-loss --allow-stop-serving
```

Nothing is defaulted: a missing or malformed target, a digest that is not 16 hex characters or no
`--acknowledge-data-loss` is refused before anything is sent and the Gateway's own refusals are printed as
they come ([§4 table](#4-operating-it)). `--pitr-plan` prints no approve command for a plan that is not
feasible. Denying a gate does not need any of this.

## 5. A running instance

A dropped table leaves the database serving, so this is the common case. With `allow_stop_serving` the
restore does the following, **in this order**. Every step before the stop leaves the instance running and a
failure at any of them says so.

1. **Ask the instance about itself** (`psql`, local socket).   
   It refuses a standby, any replica in `pg_stat_replication`, `archive_mode` other than `on` or `always`, a running HA manager (Patroni, repmgr,
   `pg_auto_failover`, Stolon: matched by process name), an LSN target ahead of the instance's WAL position or
   a time target ahead of its own clock. Its position, timeline and clock are recorded as `pre_stop` in the
   result.

2. **Flush the archive**   
   `pg_switch_wal()`, then wait until no completed segment is waiting in
   `archive_status` and the archiver's `failed_count` has not moved. The target may be in WAL that had not
   been archived yet; this is why the plan of a serving instance can say `archive_flush_required: true` and
   still be feasible. If the flush cannot be confirmed, it refuses.

3. **Plan again from the repository**   
   Until the flushed WAL is in it (pgBackRest's asynchronous archive
   acknowledges a segment before it is there). The plan must be feasible, no longer need a flush and carry
   the approved digest.

4. **Stop it and keep it stopped:**  

   | Platform | How | Needs |
   |---|---|---|
   | Docker / Podman | clean `pg_ctl stop -m fast`, then `<runtime> stop`; the restore runs in a throwaway container from the instance's image on its volumes | the image carries `/etc/pgbackrest.conf` (or it is on a volume) |
   | systemd VM | `sudo systemctl stop <unit>` over SSH | a sudoers grant for `systemctl stop <unit>` (`testing/docker/setup-pgbackrest-vm.sh` adds it) |
   | Kubernetes | clean stop, then the StatefulSet is scaled to 0; the restore runs in a one-off pod on its volumes | the chart's RBAC (the same as `restore_from_backup`) |

   Then it confirms the instance no longer answers.

5. **Run the restore script**   
   It refuses a standby, a live postmaster or too little room beside the data
   directory for the saved WAL. If it refuses *before changing anything*, the instance is **started again**.
   If pgBackRest itself fails partway, the instance **stays stopped**, the error names `saved_wal` and the
   fix is to run the same restore again.

The instance is left stopped on success too: the playbook starts it with `restart_container` or
`restart_service` and PostgreSQL's recovery runs on startup and stops at the target. Two restores of the same
target cannot overlap: a second call (a model retrying a slow one) is refused while the first runs.

## 6. Checking where recovery stopped

`verify_restore_recovery` reads PostgreSQL's log after the restart. For a point-in-time restore it checks the
`recovery stopping …` line (which side of the target it fell on), `redo done at` and the new timeline.

| Status | Meaning | What to do |
|---|---|---|
| `verified` | stopped at the target, on the predicted timeline | nothing |
| `target_not_reached` | the archive ran out of WAL before the target; PostgreSQL shut down with `recovery ended before configured recovery target was reached` | the data directory is intact and **the instance is not running**. Repeat the restore with an **earlier** target; do not just restart |
| `mismatch` | PostgreSQL did not stop where the target says | stop and investigate; do not retry |
| `not_found` | no completed recovery in the log yet | call it again once the instance is up |
| `unverified` | no prediction on record (the agent restarted since the restore) | the recovery point is unconfirmed, not wrong |

For an LSN target, `verified` means PostgreSQL stopped at the first record that starts at or after the target, which is the target itself only when a record starts there. An LSN read right after a WAL switch (`pg_current_wal_lsn()` before anything is written) is the start of the segment and the first record begins after its page header, so the stop line reads `0/3C000028` for a target of `0/3C000000`; the result says how many bytes past the target the stop was. A stop *before* the target or redo that finished before it, is a `mismatch`.

`target_not_reached` and `mismatch` also raise objective-evidence signals
(`restore_target_not_reached`, `restore_recovery_mismatch`, [OBJECTIVE_EVIDENCE.md](OBJECTIVE_EVIDENCE.md)).
A feasible plan only says the target is *plausible*: a time target can only be placed by the repository's
per-segment times, so recovery can still run out of WAL, for example when nothing was committed between the
target and the last archived segment.

## 7. Limits

Stated plainly, so they are not discovered during an incident:

- **One instance.** A standby, an instance with replicas and one under an HA manager are refused: the
  restore forks the timeline and every replica would have to be rebuilt. Patroni and similar are detected by
  process name only.
- **Time and LSN only.** Named restore points and transaction IDs cannot be checked against the archive
  before PGDATA is overwritten, so they are not offered.
- **Whole-archive continuity.** The WAL must be continuous from the selected backup to the **end** of the
  archive, not just to the target. A gap after the target refuses the plan; a human decides.
- **The archive's newest timeline.** The restore pins it. Undoing an earlier point-in-time restore (a target
  on an older branch) is not supported.
- **Time is coarse.** A feasible time target is plausible, not certain ([§6](#6-checking-where-recovery-stopped)).
  An LSN is exact and must be a position the instance has passed. Take it on a quiet database right after the
  commit you want to keep.
- **Writes between the flush and the stop are discarded.** They are after the target by definition. They survive
  only in `saved_wal`: the saved WAL is not pushed to the archive.
- **A colocated deployment** (no infrastructure config) cannot be stopped and restored by this tool.
- **Remote repositories and multi-node ReadWriteOnce volumes** are as unsupported as for `restore_from_backup`
  ([PLATFORMS.md §6](PLATFORMS.md#6-not-supported-or-not-verified)).
- **Not wired into the data-loss chain.** `pbs_db_data_loss_triage`'s `pitr_decided` still never routes into
  this pair: a person starts the PITR triage directly with a target.
- **One agent replica.** The guard against overlapping restores is in-process.

## 8. What's verified

Recorded runs are in [PLATFORMS.md §5](PLATFORMS.md#5-verified-combinations).

| | Down instance | Running instance | With a live model |
|---|---|---|---|
| Docker fixture | time and LSN; a target never reached, then retried | yes | **yes** (`db-pitr-dropped-table`) |
| Kubernetes pod | yes, in-cluster | yes, in-cluster | **yes** (`db-pitr-dropped-table-k8s`) |
| systemd VM (Ubuntu, over SSH) | script tested | **yes** (live `sudo systemctl stop`, pgBackRest 2.60.0, services on a laptop) | yes, started and approved by hand (below) |

One live-model run per platform: it shows the chain works, not how reliably the model gets it right. The VM run was
manual, not a catalog fault: there is no `db-pitr-dropped-table-vm` yet. A table was created and populated, an
incremental backup taken, the target noted from the database's clock, a later table created and the first dropped;
the triage was started with `curl`, the plan read with `helpdesk-client --pitr-plan` and the gate approved with
`--pitr-approve ... --allow-stop-serving`. Checked by hand afterwards: the dropped table was back with its 5 rows,
the table created after the target was gone, the cluster was on timeline 45 and the log showed `recovery stopping
before commit`, `redo done`, `selected new timeline ID: 45`, `archive recovery complete`.

**Tests:**

```bash
go test ./...                                                       # unit: pure logic, gateway, harness, scripts in a real shell
go test -tags integration ./agents/sysadmin/ -run 'PITR|PlanPITR|RestoreToPIT'   # needs the Docker pgBackRest fixture
make integration-k8s K8S_SYSADMIN_API_KEY=<key>                    # needs minikube and the deployed agent (rebuild the image first)
```

`make faulttest-pitr` runs the Docker fault with a live model (it needs the host-process stack so the agents reach the fixture; [FAULTTEST.md §6.6](FAULTTEST.md#66-point-in-time-recovery-faults-pitr)).

`TestIntegration_PITRFault_DroppedTable_Catalog` runs the catalog fault end to end without a model.

## 9. When it refuses

| Message contains | Meaning |
|---|---|
| `no approved recovery target for this request` | the tool was called without a gate approval (a model on its own or a run that never passed the gate) |
| `plan changed since it was approved` | the repository changed or the digest is for another target or backup: plan again and re-approve |
| `still accepting connections … allow_stop_serving` | the instance is running and the approval did not allow stopping it |
| `standby`, `replica(s) are attached`, `archive_mode is`, `HA manager` | the instance is not one this tool may restore ([§7](#7-limits)) |
| `could not confirm the archive was flushed` | archiving is failing or too slow; fix archiving first. The instance was not stopped |
| `did not reach the archive after the flush` | the target's WAL is not in the repository. The instance was not stopped |
| `the plan is not_feasible` / `unverified` | the plan's `detail` says why (no backup before the target, a WAL gap, a target past the archive end) |
| `a point-in-time restore of … is already running` | do not retry; wait for the first call's result |
| `the restore refused (…) before changing anything … started again` | the script's safety check fired after the stop; nothing was changed and the instance is back |
| `This tool stopped the instance and it is still stopped` | pgBackRest failed partway: run the same restore again |

## 10. Why it is built this way

- **The digest excludes the end of the archive**   
  On a running instance the archive keeps growing between the
  plan and the restore, so a digest that included it would always drift. The digest is the *decision* (stanza,
  backup, target, timeline); the restore separately requires the archive to hold the target.
- **The saved WAL is not put back or pushed**   
  `restore_from_backup` copies the unarchived tail back and
  archives it because it wants the newest data. Here that WAL is exactly what is being discarded and replaying
  it would defeat the target.
- **`promote`, not `pause`**   
  pgBackRest's other target action leaves PostgreSQL read-only on the old timeline
  with no new timeline to verify.
- **Verification uses `redo done at` and the stop line**   
  Never the last restored segment: PostgreSQL reads
  ahead of the stop point, so that segment is later than where redo ended (found on a real capture).
- **The model gets one tool argument fewer, not a stricter prompt**   
  Telling a model not to choose a target would be a request. Leaving it nowhere to put one is a guarantee.

## Related

| Document | What it covers |
|---|---|
| [BACKUP.md §3](BACKUP.md#3-restore-from-backup-after-data-loss) | Restore-to-latest and the three layers |
| [MUTATION_TOOLS.md §1.15.1](MUTATION_TOOLS.md#1151-restore_to_point_in_time--restore-to-a-recovery-target) | The `restore_to_point_in_time` tool |
| [DECISIONS.md](DECISIONS.md) | Gates and the Decision Hub |
| [PLATFORMS.md](PLATFORMS.md) | Where each piece runs and what is verified |
| [FAULTTEST.md §6.6](FAULTTEST.md#66-point-in-time-recovery-faults-pitr) | The point-in-time recovery faults |
| [tools/sysadmin.md](tools/sysadmin.md) | Tool reference |
| [RESTORE_OPS.md](RESTORE_OPS.md) | Drilling a restore before you need one |
