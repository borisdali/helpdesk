# aiHelpDesk: Replaying a real failure on a clone

> **DRAFT, written while v0.37 is being built.** The flow chart and the stage list are the design as it stands. Each stage says whether it exists yet. The sections marked *to write* are filled in once the command names settle (see [Where it stands](#where-it-stands) for what exists today).

A real incident happened. You changed a playbook because of it. **Would the new version have done better and can you believe the answer?**

aiHelpDesk answers that by taking the incident, running the same failure again on a **copy** of the database, once with the playbook that is active and once with the one you changed and then saying how far that copy and that rerun were from the original. The comparison is only as good as the copy, so most of this page is about proving the copy.

This page is the map. The commands are in [VAULT.md](VAULT.md#vault-capture), the restore drills in [RESTORE_OPS.md](RESTORE_OPS.md), the license in [FAULTTEST.md](FAULTTEST.md), the incident record in [INCIDENTS.md](INCIDENTS.md).

---

## The flow

```mermaid
flowchart TD
    I(["A real incident<br/>handled by a playbook"]) --> B["Bundle and source facts<br/>version, size, settings of the database<br/>taken while it was failing"]
    I --> CAP["<b>Capture</b><br/>propose the incident as a fault<br/>by reference to a catalog fault<br/>with the criteria a replay is judged by"]
    B --> CAP
    CAP --> AP{"A dba_lead<br/>approves?"}
    AP -- "rejects" --> X1(["Kept as a record"])
    AP -- "approves" --> EXP["<b>Export</b><br/>a catalog entry with its own fault id<br/>so its results are its own"]

    D["<b>Drill</b><br/>restore your backup onto a copy<br/>you bring, verified by aiHelpDesk"] --> CL["<b>The clone</b>"]
    CL --> LIC{"<b>License</b><br/>is this target a verified clone<br/>of the source?"}
    EXP --> LIC
    LIC -- "refused" --> X2(["Nothing is injected"])
    LIC -- "licensed or a lab database" --> FC["<b>Clone fidelity</b>, before the replay<br/>is the database like the original?<br/>version, settings, size"]
    LIC -- "licensed or a lab database" --> FE["<b>Environment fidelity</b>, before the replay<br/>is what it runs on like the original?<br/>CPU, memory, disk, limits"]:::planned
    FC -. "advisory: it never<br/>blocks the replay" .-> RUN
    FE -. "advisory" .-> RUN
    RUN["<b>Replay</b><br/>inject the fault on the clone<br/>run the playbook version A,<br/>then version B"]:::planned

    RUN --> FS["<b>Scenario fidelity</b>, after the replay<br/>did it play out like the original?<br/>playbooks, class, restore, objectives"]

    FC --> VERD{"Same scenario,<br/>and a clone you can<br/>stand behind?"}
    FE --> VERD
    FS --> VERD
    VERD -- "scenario void or a different<br/>major version" --> X3(["The result is void"])
    VERD -- "otherwise, with the limits stated" --> AB["<b>A against B</b><br/>on the same clone, same model<br/>by the capture's criteria"]:::planned
    AB --> PR["<b>Promote or not</b><br/>recorded, with a rollback trigger"]:::planned

    classDef planned stroke-dasharray: 5 5
```

A dashed box does not exist yet. A solid one is built and tested on the v0.37 branch. The clone and environment checks are **advisory and come before the replay**: they say whether the copy is worth running on and they never allow or refuse the replay (only the license does that). The scenario check needs the replay's run, so it comes after.

---

## Where it stands

| Stage | What it does | Command | Status |
|---|---|---|---|
| Bundle and source facts | Records the database's version, size, extensions and a few settings when the incident's bundle is taken | automatic, with `HELPDESK_AUTO_INCIDENT_BUNDLE=true` | built |
| Capture | Proposes an incident as a fault; a `dba_lead` approves or rejects | `vault capture`, `list`, `show`, `approve`, `reject` | built |
| Export | Writes an approved capture as a catalog fault with its own id | `vault capture export` | built |
| Drill | Proves a backup restores onto a copy you bring | `helpdesk-client --drill-record` ([RESTORE_OPS.md](RESTORE_OPS.md)) | built (v0.36) |
| License | Refuses to run a fault that changes data on anything that is not a verified clone | the injector, before every injection | built |
| Clone fidelity | Is the database like the original | `vault capture fidelity-clone` | built |
| Scenario fidelity | Did the replay play out like the original | `vault capture fidelity-scenario` | built |
| Environment fidelity | Is the host like the original | `vault capture fidelity-env` | **planned** (the umbrella says *not on record* for it) |
| The three together | One status line per dimension, no combined score, one flag for a void scenario or a different major version | `vault capture fidelity` | built |
| Replay itself | Run a captured fault on a clone against a chosen playbook version | | **planned** |
| A against B | Better or worse on the same clone | | **planned** |
| Promotion record and rollback trigger | | | **planned** |

---

## Sections to write

1. **Capture.** *To write.* What a capture holds (the incident by reference, never a script), how a fault is chosen, the criteria a replay is judged by, who may approve, why export gives it its own id. Today's reference: [VAULT.md](VAULT.md#vault-capture).
2. **The clone and the license.** *To write.* What a drill proves, what the license checks and refuses, the lab exemption. The license is a **safety** gate at injection time: identity only and it refuses. Fidelity is **validity**: it reports and never allows or refuses anything and it never loosens the license.
3. **The three fidelity dimensions.** *To write.* One table: the question each asks, what it reads, what it cannot see.

   | Dimension | Asks | Reads | Cannot see |
   |---|---|---|---|
   | Clone | Is the database like the original? | the source's facts from the incident, the clone's read now with the same query | the host; the data's content |
   | Environment | Is what it runs on like the original? | planned: the host's own CPU, memory, disk and limits, read where the database runs | anything not read on the database's host |
   | Scenario | Did it play out like the original? | the two incidents' records | how well it went; that is the next report |

4. **What a replay cannot tell you.** *To write.* Workload, data volume, timing across different hardware and anything the incident did that the fault does not do. The original's timings are the fidelity reference, never the baseline: A and B are compared with each other on the same clone.
5. **A worked example.** *To write.* The PITR lab run, from incident to report, with real output.
6. **After v0.37.** *To write.* What generalizes next: faults with parameters, clones for Kubernetes and VM targets, compound failures.

## Decisions this page rests on

- **No combined score.** Each dimension is shown with its own status. One overall flag is raised only for the cases that make a result meaningless: a void scenario or a different major version.
- **Not on record is a stated limit, not a failure.** A dimension that cannot be read says so and is carried into the comparison as a limit.
- **The report never decides identity.** Whether a connection is a clone is the license's answer, printed by the report, so the two cannot disagree.
- **Facts come from one query.** The same allowlisted query reads the source when the incident is bundled and the clone when it is compared. Nothing is parsed from a bundle's text, which can hold query text.
