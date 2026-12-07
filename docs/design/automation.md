# Automation and overrides

## Automation and overrides

rock-solid does the routine work of a small cluster by itself, so an operator is not the loop that keeps it healthy: a silent disk is marked down, its members refilled, a blank drive formatted, metadata exported every day. But an automatic action is a guess about intent, and the operator often knows better: the node is coming back in five minutes, the drive is the wrong one, the upgrade must wait for Monday. So each automatic action follows four rules:

- **A named override.** Every automatic action has a way to stop, delay or force it, by name: a command (`node hold`, `node maintenance`, `node refill`, `disk drain`, `pg pin`), a flag (`--force`, `--end`), a pool setting or a chart value. An override at the control-plane leader commits with an [audit entry](operator-tools.md#actions); a chart value is in the Helm release's history. A hidden override, such as editing a DaemonSet the chart owns or a file on a node, is a bug in the automation, not an override.
- **It says why.** Each action taken, and each one held, shows in `status` and `explain` where the operator already reads: what it did or will do, why, when next (a time or a condition), and the override that would change it ("rebuild of 128 PGs on disk 1 starts 10:21:57 unless it returns"). A held action names what holds it: the hold and its deadline, a maintenance mark, or the reason nothing can act ("no disk can take them: the pool needs another storage node"). A deadline already past is never shown as the next step.
- **Nothing that loses data is automatic.** Declaring a disk lost, giving up a PG's lost chunks, restoring metadata and `--force` past a `safe-to-stop` no are only ever an operator's command, behind a confirm that names what is lost. Automation may wait forever rather than take one of them.
- **A command first, glue second.** Each automation is a `rock-solid` command or a rule the leader runs, so it works the same on hosts and in Kubernetes ([Safe operations](safe-operations.md#safe-operations)); the chart only calls the commands, and holds no rule of its own.

| Automatic action | Who acts | Override | Shows in |
| --- | --- | --- | --- |
| Mark a silent or stalled disk down | The leader's [failure detector](epochs.md#epoch-changes-and-failure-detection) | `node maintenance <node> --for` before a planned stop | `explain disk`: cause, flap damping |
| Refill a down disk's members after `refill_after` | Placement | `node hold --for` to wait longer, `node refill` to start now, the pool's `refill_after` | `status` "next", `explain disk` |
| End a maintenance mark or a hold when the node is back | The leader, at the first good heartbeat after `node_down_after` of silence ([Writes and `min_live`](pools.md#pools-and-redundancy)) | `--end`, the deadline; a node that never goes silent keeps its mark | `explain node`, `explain disk` |
| Retire a drive formatted again on the same device | The leader, at the new disk's first heartbeat | None: the old drive's data is gone | `explain disk` on the old ID: retired, and by which |
| Format a drive whose superblocks read zeros, refuse any other | The storage node at start | Zero the drive, or leave it out of the node's devices | `disk failed`, `status` |
| Place, replace and balance metadata voters and PG members | Placement | `pg pin`, `disk drain`, `disk undrain` | `explain pg`, `explain group` |
| Create pool 1 and set it again at each upgrade | The chart's pool hook (in-cluster) | The chart's `pool` values; `rock-solid pool` by hand | The hook's Job log |
| Export metadata daily, verified | The chart's CronJob | `metaExport.schedule` (`""` for none), `metaExport.every` | `status`: `export_failed`, `export_overdue` |
| Restart daemons whose spec or build changed, one at a time | `rock-solid upgrade`, starting only from Healthy and taking each node only once `safe-to-stop` answers yes | `--node` to take one, stopping the walk (it resumes), `--force` for one node, audited | `status`: each pod running an older spec, each daemon's build |
| Learn every storage node's address | The cluster map, from each node's own report | A `-peers` entry, which wins over the map | `explain node`: the address each peer is dialed at |

Four rows are not built yet: ending a mark or a hold when the node is back, retiring a drive formatted again, `rock-solid upgrade`, and learning addresses from the map; the [checklist](../checklist/phase-6-repair.md#phase-6-metadata-repair-automation-and-overrides) lists each, in the order an operator meets them. Until they are, the [install guide](../operator/how-to/install.md) says what an operator does by hand.

Rejected: automation that acts and reports nothing, which an operator learns about from its damage; and overrides of an action a running daemon takes as settings read only at start, which change nothing until a restart nobody remembers to do; a `-peers` entry is read at start because it overrides the address a daemon dials from its start. Whether a Kubernetes operator in the binary adds anything these commands do not is an [open question](roadmap.md#roadmap-and-open-questions).
