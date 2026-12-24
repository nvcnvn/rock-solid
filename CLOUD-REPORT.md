READY. One thing blocks lint, and it is the base's: docs/design/modularity.md is over the size limit there.

**Branch: cloud/pool542**, on origin/cloud/base-batch1225k (ab722cb44). Drop this last commit before landing.

| Commit | What |
| --- | --- |
| f20f4a562 | status names a drive that formats, and one that stops answering while it starts. Fixes #536 |
| daa86644b | upgrade restarts a node whose drives all still format |
| 04f389c8f | meta tests: the session table's fuzz test takes a table without its newest field (a gap of the base's ab722cb44, not of this task) |
| 3e899df4c | a pool is not sized while drives still format. Fixes #542 |

## The cause

A new drive becomes a disk of the cluster once its format is on it. Until then only its node knew of it. `pool` without
`-pg-count` counted the disks known at that moment, and that number stays: the new test gives 128 placement groups instead
of 512 without the fix.

## Your five decisions

1. **The report.** `NodeReport.Formatting`, a number at the end of the message. A report without it reads as 0; golden bytes are renewed.
2. **The refusal.** It names each node, how many drives, and both ways on:

       rock-solid: waiting: refused: pool 1: meta: with drives still under format the pool would get too few placement
       groups for good: 1 drive of node 2; run the command again once they are done, which rock-solid status shows, or give -pg-count

   A pool that exists, one given its count, and a node silent for 5 s hold nothing back. A new leader knows the counts at once, as every voter hears the reports.
3. **status.** `drive_formatting`, a note with the time so far. `drive_start_stuck`, Degraded, once a drive that formats *or recovers* left I/O unanswered for a minute; a long recovery that moves raises nothing. The facts gain `start_us` and `start_idle_us`.
4. **upgrade** goes by whether the node's own report names drives. It restarts such a node with no maintenance mark, and the restart begins the formats again.
5. **Messages.** `maintenance`, `hold` and `refill`: "the record holds no disk of the node yet: it has 4 drives under format and holds no data". The metadata group: "no node that holds metadata has a drive in the cluster, with 1 drive of node-2 still under format".

## The chart

- **The Job outlasts the format.** Its 20 restarts come 10 s to 5 minutes apart, 80 minutes in all (from Kubernetes' documented defaults, not run). No change to the Job but its comment.
- **helm install may not.** Helm waits 5 minutes for the Job, with or without `--wait`, then calls the release failed while the Job goes on (from Helm's documentation, not run). The guide says to add `--timeout 30m` for such drives, to leave out `--atomic`, and to run `helm upgrade` afterwards.

## Run by hand

A real voter and node over a 15 TB sparse loop device, formatted in about 40 s: `pool` was refused each second with the message above, `status`, `explain node` and `node hold` said what is quoted here, and the pool was set once the format had ended.

## Checks

| Check | Result |
| --- | --- |
| scripts/lint.sh, MODEL_GATE_BASE at the base | **stops at the size check**: docs/design/modularity.md is 62,489 bytes, over the limit of 61,440, and has that size on the base; I did not touch it. With that one file allowed in a scratch checkout, every check passes (7 minutes at most) |
| cmd/rock-solid, internal/meta, node, ops, chunkstore, disklog and the 15 other packages that import what I changed, whole | pass, 44 minutes |
| scripts/fuse-review.sh kernel | passes, 119 passes, none skipped, 7.5 minutes |
| Fresh seeds from 89071381250: 100 of each of internal/node's 26 seeded tests, 300 each of 3 of internal/meta, 3 of internal/disklog and upgrade's walk | all 4,700 pass, 54 minutes |
| scripts/fault-cost.sh | passes, 37 s |
| scripts/pathcost.sh --check | not run: no model changed |
| Conformance traces | not run: no model and no traced step changed |

## Left, and not checked

- **A pool is still sized without what nobody reports:** a node that has not started, a drive that something else holds (`drive_busy`), and in the first second a format that no report has named yet. In the run by hand that second answered "no disk has joined yet". docs/design/pools.md says so.
- **A leader that itself just restarted** has heard no node yet, so for up to a second it does not know the counts. Read, not run.
- **modularity.md has to be split** before any branch on this base passes lint.
- No Kubernetes, no Helm, no drive that really hangs: the hang is the simulator's.

Mailbox: looked four times, no note.
