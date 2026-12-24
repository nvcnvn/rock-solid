READY: #526 is fixed, on cloud/ghostdisk-b. One swarm seed fails with the fix and passes on the base; what fails there happens 47 s after the last format (finding 1).

Take **cloud/ghostdisk-b**, not cloud/ghostdisk: lint refused `groupcommit.go` over its size limit, so `Formatted` moved to `superblock.go`, and a pushed
branch is not rewritten. Base: origin/cloud/base-roundland (d9af85a15). Two commits, then this report. No note in the mailbox (looked five times).

## Cause

A store serves from the moment its format begins. `Device.settle` took that for the end of the format and reported the drive opened. The control
plane gave its log a disk ID. A kill before the superblock was flushed left a blank drive, which the next start formats under another log ID: another disk.

## What was done

- **The log says it, not the store.** `disklog.Log.Formatted` is true once the superblock and its copy are flushed, or the format failed. `settle` waits for it.
  `Store.Serving` keeps its meaning. I looked at each reader outside tests: live, replica, replica_peer, sweep, giveup, left and `inspect` in cmd. All but `inspect` belong
  to a replica, which starts only after the drive is reported open; `inspect` opens a store and never formats one.
- **A format that fails late** is now a failed drive that never held data. Before, it was a failed replica of a disk in use.
- **Facts:** `store_phase` of a drive under format is empty, as its field's comment says; it read "serving".
- **Does the drive always open?** Yes. The loop calls the device after each disk completion, also when the log has no event.
  `TestADeviceOnALoopReportsTheDiskItFormattedOpened` holds it on a loop.
- **Guide** (its own commit): what a disk ID with no drive behind it is.

| Test (internal/node) | With only the wait in `settle` taken out |
| --- | --- |
| `TestACrashDuringAFormatLeavesOneDiskRecorded`: a crash after each action of the format, unflushed writes kept or lost, with and without trims | 2 disks recorded, 20 cases |
| `TestADriveIsReportedOpenedOnceItsFormatIsFlushed` | reported open while neither superblock is durable |
| `TestADriveThatFailsDuringItsFormatIsNeverOpened`: each write and flush of the format fails once | reported open, never failed |

The first and third leave out the trims in the middle, which are alike. `TestTwoStartsOverAFormatCutShortDrawDifferentLogIDs` does too now: it stops at every step until the
drive is open, which became 4,100 steps and took 524 s; now 3 s.

## The brief's questions

- **What waits longer (read, but for the facts):** a new drive joins when its format ends. For a file that is two flushes; a raw drive trims every segment first, so a pool's first
  table waits for that. Heartbeats go on: they come from the node's own loop. `explain node` shows the drive as `formatting`, neither failed nor missing. Plain `status`
  has no line for it, before or after this change. The guide's times were not measured again; its example runs on files.
- **Metadata side (read): nothing is announced early.** A control-plane voter starts its replica, and so answers, votes and reports, only once its boot round is durable, and
  the log writes no round before its format ended (`FormatCtlHost`, `CtlHost.OnEvent`). A metadata replica on a data disk is placed only on an opened drive, and starts after its
  boot round and the round after the manifest that names it (`RoundShard.Durable`).
- **Ghost disks a cluster has already (read):** nothing to do. The next format's report retires the ghost: no copies go there, `status` leaves it out, and `explain disk N` says
  "retired" and names the drive's real disk. `disk remove` accepts it and changes nothing; an ID never leaves the record. If the drive never came back on that node, the
  ghost stays down, and `disk lost N` ends it. The guide did not say so; now it does. The issue says `status` lists the ghost; by the code it does so only while it is not retired.

## Findings, none filed

1. **The swarm run, seed 8360425428:** a `create` on mount 1 answers EIO at 58.3 s, after its machine died at 52.4 s and its daemon was killed at 55.0 s, though the mount kept one session.
   `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 8360425428 -seeds.first=8360425340`
   It passes on the base. Printed in that run: all four formats end at 11.009 s and no drive is formatted later, so the fix did nothing after that but move the schedule. Over 400 seeds
   from 8360425340 the fix fails this one, the base none. The cause is not known; #525 is near it (a daemon that died twice) but shows another wrong answer.
2. **A drive left out after `kill -9` on a busy disk** (internal/driver/uring/ring_linux.go:263, run). The next start finds the file's lock still held, "device or resource busy", reports
   the drive failed and does not try again until the node's next start. Under heavy flush load: 6 of 40 runs with the fix, 2 of 40 on the base. Likely (not checked) the killed
   process's I/O in the kernel still holds the file.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | passes, 2 min 40 s |
| Every test of node, fsclient, cmd/rock-solid, chunkstore, loop, disklog, lsm, meta, ops, raftshard, uring, metamorphic, as root | pass, 76 min; built as `Formatted` moved between files, the code the same |
| 100 seeds from 8360425340 of each of the 49 seeded tests of node and fsclient | pass, but finding 1 |
| `TestADriveThatShowedNoBlocksIsBackAtTheNextStart`, 40 times, five at once | 40 pass; the base passes 40 too, on this fast disk |
| The same beside CPU load | 40 pass; the base too |
| The same beside four writers that flush all the time | **ghost disks: 0 of 40 with the fix, 29 of 40 on the base**; the other failures are finding 2 |
| `scripts/fault-cost.sh`; `scripts/pathcost.sh --check` for every model with a path | pass |

## Not checked

- A real block device: the trims ran on the simulated disk only.
- Conformance traces: no model changed, and the epoch model's `Format` has no format cut short (`Model: none` in the commit).
- The race detector, and the getting-started workflow.

No file here is one another branch was named for. Nothing is left to do.
