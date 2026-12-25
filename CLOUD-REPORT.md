READY: a new pool with no `-pg-count` now waits for every drive its nodes have yet to open, and names a held one. Fixes #553.

Land the first commit of `cloud/pool553-b` (8e0974aee), on `cloud/base-batch1225z-2`. `cloud/pool553` holds the same change before a gofmt fix of one test's
imports: ignore it. No mailbox note was found.

## The cause
A node's report said nothing of a drive between its start and the first write of its format, nor of one that something else holds. The leader took silence for
"no more drives" and sized the pool by those that had joined. The reviewer's three tests failed on the base (run): 128 PGs in place of 256, 128 in place of 512,
and an empty report.

## What changed
- The report carries, as a new field at its end, each drive neither opened, failed nor under format: its device ID and, if it is held, its path and holder. It does so
  from the node's first report on. The count of drives under format could not say it alone: it names no drive, and the leader could not leave out disks it knows.
- The leader refuses a new pool with no `-pg-count` while there is such a drive, unless the disk record holds that device already, as the size counts it then. So a
  restarted node of a running cluster, or a held disk of it, blocks no pool.
- The daemon looks for the holder once, as it starts: a mount or a RAID or device-mapper volume on the drive or a partition, or a process that has it open (`cmd/rock-solid/driveholder_linux.go`).

## What an operator sees (run with the built daemon on loop devices)
All begin `rock-solid: waiting: refused: pool 1: meta: with drives yet to join the pool would get too few placement groups for good:`

| Case | Then |
| --- | --- |
| The first 64 MiB still being read | `2 drives of node 2 still being read; run the command again once they have joined, which rock-solid status shows, or give -pg-count` |
| Held by something else | `node 2 waits for /dev/loop2, which is mounted at <dir>; free a held drive that is its node's and take any other off the node's devices, then run the command again once they have joined, which rock-solid status shows, or give -pg-count` |
| Node killed (`kill -9`) before its second drive had joined, started again | the first line, then `1 drive of node 2 under format; ...`, then `pool 1 set`, 1 s after the drive opened, with 256 PGs for 2 drives |

With the wrong drive mounted, `-pg-count 64` made the pool at once, and so did the plain command once the drive was off the node. A known disk held as its node started
did not hold a pool back.

## The wire
- An older leader ignores the new field and waits for drives under format alone, or for none, as before: that count keeps its meaning. A node of an older build sends no
  list. Tested by cutting the message before each field (`TestAReportOfAnEarlierBuildSaysNoDriveHasYetToJoin`), not with two builds side by side.
- The error's text changed from "drives still under format" to "drives yet to join". A command line and a leader on different sides of the change print the refusal without
  "waiting:"; the exit status stays 1.

## Checks
On 8e0974aee, except internal/node whole and the daemon runs: those ran just before the commit, on the same code but for the order of one test's imports.

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passed |
| internal/node, internal/meta, internal/ops, cmd/rock-solid, whole | passed, 700 s, 133 s, 1 s, 410 s |
| Importers: internal/csi, driver/tcp, frontend/fuse, fsclient, loop/looptest, loop/nettest, tools/recalldata | passed; fsclient 1,408 s |
| FuzzDecodeNodeReport, 90 s | passed |
| 200 fresh seeds from 62970020 of each of internal/node's 26 tests in `scripts/seeds.sh` | 25 passed; one failed at one seed, below |

**A failure that is not this change's.** `TestMountsWriteBackUnderTheLeadersGrants` fails at seed 62970127: a write of client 3 ends in errno 5, against the invariant "every system
call succeeds, but ...". The base fails with the same call at the same time (run). The other 199 seeds pass. Not looked into; I did not search for an issue. Replay:
`go test ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 62970127 -seeds.first=62970020`

## Not checked
- The seeded runs make their pools with `Control.SetPool` and a PG count, so they never reach the refusal. They cover the longer report alone; the refusal has scripted tests and the daemon runs.
- The holder of a real md or device-mapper volume, and of a mounted partition: a test on a made-up /sys only. Inside a container the daemon sees no mount or process of the host that is not
  shared with it, and then says that it cannot see the holder; not run in Kubernetes, nor was the chart's Job.
- The holder is looked up once: if another takes the drive later, the refusal still names the first.
- internal/chunkstore's tests: only a test helper there imports internal/meta. `scripts/pathcost.sh --check`, `scripts/fault-cost.sh` and conformance traces: no protocol step or model changed.
- In the killed-node run I did not confirm that the kill fell inside the second drive's format rather than its read.
- A node not started yet, or silent for 5 s, is still not waited for, as before; `docs/design/pools.md` says so.
