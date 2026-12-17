# Automation and overrides

rock-solid does the routine work of a small cluster by itself, so an operator is not the loop that keeps it healthy: a silent disk is marked down and its members refilled, a blank drive formatted, metadata exported every day. But an automatic action is a guess about intent, and the operator often knows better: the node is back in five minutes, the drive is the wrong one, the upgrade must wait for Monday. This page holds the rules every automatic action follows and the list of them; each action's mechanism lives on the page it links.

## An automatic action, end to end

A disk goes silent, and the operator knows its node is rebooting:

1. The control-plane leader's [failure detector](failure-detection.md#failure-detection) marks the disk down. `explain disk` gives the cause and whether flap damping holds it.
2. `status` shows the next step and its time, with the override that would change it: "rebuild of 128 PGs on disk 1 starts 10:21:57 unless it returns".
3. The operator runs `rock-solid node hold <node> --for 30m`. The leader commits the hold with an [audit entry](operator-tools.md#actions), and `status` now names the hold and its deadline as what holds the rebuild.
4. The node comes back within the hold: its disk rejoins and nothing is refilled. Had it not, placement refills the disk's members once the hold ends; `node refill` starts them at once.

## The rules

Where a trade-off is hard, such as how often a disk may stall before it costs more than it gives, the operator chooses through a setting that takes effect on the running cluster, and the default is ours to pick. Each automatic action keeps four promises:

- **A named override.** It can be stopped, delayed or forced by name: a command (`node hold`, `node maintenance`, `node refill`, `disk drain`, `pg pin`), a flag (`--for`, `--end`, `--force`), a pool setting or a chart value. An override at the control-plane leader commits with an [audit entry](operator-tools.md#actions); a chart value is in the Helm release's history. A hidden override, such as editing a DaemonSet the chart owns or a file on a node, is a bug in the automation, not an override.
- **It says why.** Each action taken, and each one held, shows in `status` and `explain`, where the operator already reads: what it did or will do, why, when next (a time or a condition), and the override that would change it. A held action names what holds it: the hold and its deadline, a maintenance mark, or the reason nothing can act ("no disk can take them: the pool needs another storage node"). A deadline already past is never shown as the next step.
- **Nothing that loses data is automatic.** Declaring a disk lost (`disk lost`), giving up a PG's lost chunks (`pg give-up`), restoring metadata (`meta restore`) and `node maintenance --force` past a `safe-to-stop` no are operators' commands only. Automation may wait forever rather than take one of them. Each says what it gives up and asks to confirm before it acts: `disk lost` the disk's log and the chunks only it held, `pg give-up` the PG's interval and the chunks its primary reports unfound, `meta restore` every metadata change since the export was written, `node maintenance --force` the leader's preview of the PGs it leaves short. `--yes` skips the question for a script; with no terminal and no `--yes` the command refuses rather than read its input as an answer.
- **A command first, glue second.** Each automation is a `rock-solid` command or a rule the leader runs, so it works the same on hosts and in Kubernetes ([Safe operations](safe-operations.md#safe-operations)); the chart only calls the commands, and holds no rule of its own.

## When automation is wrong or stuck

| Case | What handles it | Checked by |
| --- | --- | --- |
| It would act against the operator's intent | The action's named override, audited | `cmd/rock-solid` `TestDryRunSendsThePreviewAlone`, `TestActionsNeedTheLeader` |
| It cannot act (no disk to refill on, a hold, a mark) | `status` names what holds it instead of a past deadline | `internal/ops` `TestStatusRebuildWithNowhereToGo` |
| A maintenance mark outlives the stop it was for | The mark ends at its deadline in a new interval | `models/epoch` `ci-maint-expiry.cfg`, `neg-expiry-keeps-interval`; `TestMaintenanceExpiryStartsInterval` |
| A refill would drop a chunk's only holder | Placement refills only beside it | `models/epoch` `ci-refills*.cfg`, `neg-refill-sole-holder`; `TestPlantedPeeringBugsBreakTheOracle` |
| An action would lose data | Not automatic: only an operator's command (`internal/meta/ctladmin.go`) reaches it | (no spec checks this yet) |

## What runs by itself

| Automatic action | Who acts | Override | Shows in |
| --- | --- | --- | --- |
| Mark a silent or stalled disk down | The leader's [failure detector](failure-detection.md#failure-detection) | `node maintenance <node> --for` before a planned stop | `explain disk`: cause, flap damping |
| Take a disk that keeps flickering out of use | The leader's [failure detector](failure-detection.md#failure-detection), at the pool's `flicker_limit` | `disk undrain` to take it back, the pool's `flicker_limit` (0 for never) and `flicker_window` | `status` from the third flicker, `explain disk`, an alert |
| Refill a down disk's members after `refill_after` | Placement | `node hold --for` to wait longer, `node refill` to start now, the pool's `refill_after` | `status` "next", `explain disk` |
| End a maintenance mark or a hold when the node is back (not built) | The leader, at the first good heartbeat after `node_down_after` of silence ([Writes and `min_live`](pools.md#pools-and-redundancy)) | `--end`, the deadline; a node that never goes silent keeps its mark | `explain node`, `explain disk` |
| Retire a drive formatted again on the same device | The leader, at the first report of the device's new log: the old disk is gone and its members refill at once | None: the old drive's data is gone | `explain disk` on the old ID: retired, and which disk its drive reports as |
| Format a drive whose superblocks read zeros, refuse any other | The storage node at start | Zero the drive, or leave it out of the node's devices | `disk failed`, `status` |
| Place, replace and balance metadata voters and PG members | Placement | `pg pin`, `disk drain`, `disk undrain` | `explain pg`, `explain group` |
| Create pool 1 and set it again at each upgrade | The chart's pool hook (in-cluster) | The chart's `pool` values; `rock-solid pool` by hand | The hook's Job log |
| Export metadata daily, verified | The chart's CronJob | `metaExport.schedule` (`""` for none), `metaExport.every` | `status`: `export_failed`, `export_overdue` |
| Restart daemons whose spec or build changed, one at a time | `rock-solid upgrade`, starting only from Healthy and taking the next node once the last is back and `status` reads Healthy | `--pause`, `--resume`, `--skip`; taking each node only once `safe-to-stop` answers yes, and `--force` for one node, audited, are not built | `status`: each pod running an older spec, each daemon's build |
| Learn every storage node's address (not built) | The cluster map, from each node's own report | A `-peers` entry, which wins over the map | `explain node`: the address each peer is dialed at |

The rows not built are checklist items: [Maintenance ends when the node is back](../checklist/phase-6-operating.md#phase-6-operating-the-cluster), [Rolling upgrade](../checklist/phase-6-restarts.md#phase-6-restarts-kubernetes-and-smb) and [Daemons learn storage nodes' addresses from the cluster map](../checklist/phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides). Until they are, the [install guide](../operator/how-to/install.md) says what an operator does by hand.

## Decisions

- **Every action reports itself.** Rejected: automation that acts and reports nothing, which an operator learns about from its damage.
- **Overrides take effect at once.** Rejected: overrides of an action a running daemon takes as settings read only at start, which change nothing until a restart nobody remembers to do. A `-peers` entry is the exception, read at start because it overrides the address a daemon dials from its start.
- **No Kubernetes operator yet.** Whether one in the binary adds anything these commands do not is an [open question](roadmap.md#roadmap-and-open-questions).

## Map

- Commands and their flags: `cmd/rock-solid/commands.go`, node actions in `cmd/rock-solid/nodeact.go`, the upgrade walk in `cmd/rock-solid/upgrade.go`.
- The disk record (down, lost, retired on a new log): `internal/chunkstore/disks.go`.
- What `status` says of a rebuild, a hold or a retired disk: `internal/ops/rebuild.go`.
- Chart values: `charts/rock-solid/values.yaml` (`pool`, `metaExport`); the export CronJob `charts/rock-solid/templates/metaexport.yaml`.
- Specs: `models/epoch` (maintenance expiry, refills).
