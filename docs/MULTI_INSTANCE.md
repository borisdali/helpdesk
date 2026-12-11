# Running more than one aiHelpDesk instance

This page is about **aiHelpDesk's own availability**: running several copies of a component, in containers, on
VMs or as K8s pods, so that one going down or being upgraded, does not stop the service. It is not about
the availability of the target databases that aiHelpDesk looks after, which is this page: [HA_DR.md](HA_DR.md).

**Scope**   
`auditd` is ready for multi-writer access as of v0.37 release. The other components are not yet. They are listed
[at the end](#not-yet-assessed) so that nothing is implied.

## What running several `auditd` requires

* **A PostgreSQL backend**   
 (`HELPDESK_AUDIT_DB=postgres://…` or `governance.auditd.dsnSecret` in the chart). Every
  instance points at the same database. It must be a server dedicated to `auditd`'s storage, never one aiHelpDesk
  also monitors or restores, so that a target-database outage cannot take the audit trail down with it.

* **SQLite is for one instance**   
  Appending is safe between processes on one host (they queue on the file's
  write lock), but not across hosts or over a network share, whose file locks are not reliable. The chart
  refuses to render more than one replica or a rolling update, with SQLite.

* A load balancer or Service in front. No sticky sessions are needed: nothing a client asks of one instance
  depends on having asked another.

Adding instances adds **availability**, not write throughput. The audit log is a hash chain and each event names
the one before it, so appends are serial by nature: every instance takes the same database lock for the moment
it appends.

## What was wrong and what is true now

Two things in `auditd` assumed a single process and both are fixed in v0.37.

| Concern | Before v0.37 | Since v0.37 |
|---|---|---|
| **The audit chain** | Each instance read the chain's tip from the database once, at startup and kept it in memory. Two writers forked the chain and so did the old and new Pod of a rolling update. The chain then failed verification with a "broken chain link", which looks like tampering | Every append is one transaction that takes a database lock (a PostgreSQL advisory lock; a write lock on SQLite) and reads the tip inside it. No instance trusts a tip it remembers. Tested with several writers at once on both databases |
| **Waiting for an approval** | An agent waiting on one instance was woken only through that instance's memory. An approval, denial or expiry that went through another instance never reached it and the wait ran to its timeout while the approval was already given | The waiter also re-reads the approval from the database every 2 seconds. On one instance the wake-up is still immediate; through another it arrives within about 2 seconds |

## What is the same on every instance

* **Everything stored in the database**: events, approvals, incidents, playbooks, site notes, the ledger. Any
  instance answers for all of it.
* **The approval expiry worker** runs on each instance every minute. It is idempotent (it expires what is past
  its time, whichever instance gets there first), so running several does no harm.

## What is still per instance

* **Real-time notification over the Unix socket (`-socket`)**   
  An instance sends a new event to the clients
  connected to *its* socket, so a client of one instance never sees events recorded through another. This is the
  legacy path for the auditor and secbot on a shared volume. With a PostgreSQL backend the chart already has them
  read over HTTP (`-audit-service`), which reads the database and so sees every event whichever instance wrote it.
  Do not run socket-mode consumers against more than one instance.

* **A client that retries an event it has already stored**   
  It gets an error from the second instance as from the
  first, because the event id is unique. The id is consumed, so ids in `audit_events` are not contiguous; the
  chain does not depend on them.

## Rolling updates

The chart defaults to **one replica and `Recreate`**, which stops the old Pod before the new one starts, so there
are never two writers. That is right for SQLite and always safe.

With PostgreSQL you may use more:

```yaml
governance:
  auditd:
    dsnSecret: helpdesk-auditd-dsn
    replicas: 2
    strategy: RollingUpdate
```

**The upgrade *from* a version older than v0.37 must still use `Recreate`**   
The Pod being replaced is the one
that caches the chain's tip and it keeps writing until it is stopped. Move to `RollingUpdate` on the upgrade
after that one. The chart refuses unsafe combinations when it renders (`replicas` above 1 or `RollingUpdate`
without `dsnSecret`) and falls back to the safe defaults when the values are missing, as they are on a release
upgraded with `--reuse-values`.

For Docker Compose or VMs: run the instances against the same `HELPDESK_AUDIT_DB`, point the gateway's
`HELPDESK_AUDIT_URL` at the load balancer and upgrade them one at a time, only once every instance is on v0.37 or
later.

## Checking it

```bash
faulttest vault chain --audit-url http://auditd-lb:1199     # state: valid, with every problem listed otherwise
```

To see the guarantee hold, record events through two instances at once and verify. The same test runs in the
repository's suite; against PostgreSQL it needs a database it may create:

```bash
HELPDESK_TEST_PG_ADMIN_DSN="postgres://postgres:…@localhost:15434/postgres?sslmode=disable" \
  go test ./internal/audit/ -run 'ManyWriters|PostgreSQLWriter|WaitForResolution'
```

Do not point that at a database that holds history: the tests create and drop their own.

## If a chain has already forked

An `auditd` older than v0.37 still writing, an overlap during an upgrade or a process opened on the database
directly leaves a **fork**: two events naming the same predecessor, both present, every hash valid. It is not
tampering and verification says so. It cannot be repaired without rewriting history, so an administrator
**acknowledges** it, with a reason, by appending a checkpoint. The chain then reports valid with an explained
fork, naming who accepted it and why. See [AUDIT.md §10](AUDIT.md#10-chain-verification). Acknowledging does not
stop a writer that is still running: find it first.

## Not yet assessed

Nothing below is claimed to be safe to run as several instances. Each needs its own look at what it keeps in
memory or on local disk:

* the **gateway** (sessions, playbook runs in flight, any in-process cache);
* the **agents** (database, Kubernetes, sysadmin, incident);
* the **fleet-runner**, **govbot** and **faulttest** scheduled jobs (what happens if two start together);
* the **auditor** and **secbot** (socket mode is per instance, above);
* start-up on an empty database with several instances starting at once (the schema is created idempotently,
  but it has not been tried concurrently).

## See also

| Document | What it covers |
|---|---|
| [AUDIT.md §10](AUDIT.md#10-chain-verification) | Chain verification, forks, broken links and acknowledging a fork |
| [VAULT.md](VAULT.md#vault-chain) | The `vault chain` command |
| [HA_DR.md](HA_DR.md) | Availability and recovery of the *target databases*, as distinct from aiHelpDesk itself |
| [ARCHITECTURE.md](ARCHITECTURE.md) | The components and how they talk to each other |
| [AIGOVERNANCE.md](AIGOVERNANCE.md) | The controls that rely on the audit trail |
