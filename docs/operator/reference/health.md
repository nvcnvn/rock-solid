# Health states

`rock-solid status` prints one state, the highest that applies, and exits with its code. The exporter's
`rock_solid_state` carries the same number.

| Exit | State | Means | What to do |
| --- | --- | --- | --- |
| 0 | HEALTHY | Every PG has all its copies, every metadata group all its voters, no rule fires, and every node that should be up either answered this machine or was heard by the control plane since it didn't | Nothing |
| 1 | DEGRADED | Fewer copies or voters than wanted somewhere, or a warning rule fires; every chunk still has two clean copies, or the one its pool keeps by choice | Follow the items; a down node's copies rebuild by themselves after `refill_after` |
| 2 | AT RISK | One more failure can lose acknowledged writes: a chunk with one clean copy in a pool of two or more, a copy or voter still needed on a failing disk, or the newest metadata export failed or is overdue | Stop nothing, drain nothing; restore the missing copies first |
| 3 | UNAVAILABLE | Some data can't be read or written: a PG below `min_live` or stopped, unfound chunks, a metadata group without a majority, the control plane without a leader past a failover (every mount's writes pause), a metadata restore still loading or unfinished, or a pool full | Bring the missing disks or nodes back; see [Read why the cluster is not healthy](../how-to/troubleshoot.md#other-states) |
| 4 | SAFETY CHECK FAILED | The auditor found a fact the protocol forbids | Take a support bundle first, then open an issue |
| 5 | NOT ENOUGH READ | No voter answered, and the nodes that did hold under half the disks: this machine can't tell a current cluster map from a stale one | Check this machine reaches the voters' admin ports |
| 64 | | The command line did not parse | |

A PG this machine has no report for, from its primary or the leader, is *unknown*: it is rated by what the
cluster map shows of its members and never counted healthy.

A node that stopped counts as up for about 5 more seconds. `status` doesn't read HEALTHY in that time: it says
DEGRADED, `node_silent`, for a node that doesn't answer. If only this machine can't reach the node, a firewall say,
`status` reads HEALTHY again once the control plane has heard from it, and lists it as *can't reach*. For that it waits
7.5 seconds and reads again, so each `status` takes that long until this machine reaches the node's admin port.

If a node this machine never reaches stops, `status` can still read HEALTHY for those 5 seconds. Before you stop another node, ask
`rock-solid node safe-to-stop <id>`: it says no while any other node that should be up doesn't answer.

## Rules

Each item under **now** and **coming up** is a rule, printed with its ID (`pg_short`, `member_down`,
`group_short`, `rebuild_pending`...). The ID is the `id` label of `rock_solid_rule` and of the
`RockSolidRule` alert, so a page, `status` and the exporter name the same thing. The full table, with the
state each raises and why, is in the design's
[Alerts and capacity](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/alerts.md#alerts-and-capacity).

## Safety check failed

The auditor checks what the nodes report against rules the protocol keeps at all times: at most one leader
per group and term, no write applied from a fenced session, tables only moving forward, and others.
`rock-solid audit` runs it alone and `--explain <check>` says what a check means. A failure is a bug in
rock-solid, not something an operator caused; [The auditor](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/operator-tools.md#the-auditor)
lists every check.

## Words status uses

| Word | Means |
| --- | --- |
| Cluster map | The control plane's record: pools, which disks hold each PG and their marks, disks, sessions |
| Node report | What one node says about itself on its admin port |
| Down | The cluster map marks the disk or node down. Nothing else makes it down |
| Can't reach | This machine got no answer from the node: may be your network, not the cluster. A CSI mount's daemon has no admin port and is never asked: its mount reads `not read` instead |
| Cut off | A mount whose session the cluster fenced; files opened before it fail with `EIO` |
| Halted | A metadata replica stopped, at an entry it can't apply, usually on an older build, or as its copy differs from the others' ([Two copies differ](../how-to/upgrade.md#two-copies-differ)) |
| Rebuild | Copying a down disk's data to a new member; *recovering* while it runs |

Times are absolute, in UTC; sizes are binary (GiB).
