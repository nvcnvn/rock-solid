READY: #532 is fixed, on cloud/drivebusy. Lint stops at an unused field in a chunkstore test, and 13 tests fail; all of that is on the base too (finding 1).

Base: origin/cloud/base-batch1224e (364db5852). Two commits (the fix, the guide), then this report. No note in the mailbox (looked four times).

## Who held the lock

The kernel, for the dead process. Its io_uring ring keeps the drive's file registered. `kill -9` and `wait` return at once, but a kernel worker (`iou_exit`, in `io_ring_exit_work`)
waits for the ring's writes and flushes before it drops the file, and with it the file's `flock` or the block device's `O_EXCL` claim.

Shown by a run, with 64 writes and flushes in flight beside four writers that flush: busy after 25 of 25 kills on a file, and 25 of 25 on a loop device. At that moment the
process was gone from `/proc`, no descriptor of any process named the drive, `/proc/locks` still listed the dead PID's `FLOCK`, and the worker's stack was in `io_ring_exit_work`.
It is not a child and not a living part of the process. The node already tried again for 2 s; the hold can last longer: 29 s in one run below.

## The rule

A drive that something else holds is tried again, every 100 ms, for as long as it is busy; any other refusal stands until the node's next start.

- **Where:** in the drive's own loop, which has nothing else to do until it has a drive. No goroutine. The node's other drives serve at once; before, the whole node stood still for up to 2 s.
- **Control plane:** hears neither opened nor failed. The disk is silent, so the detector's rule for silent disks says when it is down and refilled.
- **Shown:** facts have state `held`, the error with the path, and `held_us`. `status` has the note `drive_busy`, and from 30 s on the finding `drive_held`, with what to do.
- **Restart wait:** counts from a clock read after the claim, as a live holder may grant read leases until it lets go. `TestAHeldDeviceStartsOnceClaimedWithWhatItWasHandedMeanwhile` fails without that.
- **Absent, or no blocks: not the same loop.** What appears later may be a file still being copied, or a new drive nobody looked at. Its first blocks read as zeros, and a node formats such a drive.

## For you to decide

**A second daemon started by mistake** never has the drive open while the first runs, and `status` names the path. But it now goes on waiting, so **it takes the drive if the first
stops**, a restart of the first included; before, it gave up after 2 s. Two daemons still never have it open together. I could not tell a dead holder from a live one: `O_EXCL` names none, and a `flock`
names a PID that may be of another namespace. To close this, a node could stop waiting after some time, at the price of a restart for a drive the kernel holds longer.

## The 40 runs (`TestADriveThatShowedNoBlocksIsBackAtTheNextStart`, five at once)

| Load | Base | With the fix |
| --- | --- | --- |
| Four writers that flush | 39 pass, 1 fails (busy drive given up) | 40 pass |
| Twelve writers, base and fix taking turns | 35 pass, 5 fail (busy drive given up, all five) | 39 pass, 1 fails |

The one failure with the fix: the kernel held the drive for 29 s, the node then claimed it with no restart, and the test's own 30 s were over. With twelve writers 18 starts met a busy
drive at first try; 16 claimed it in that run, after 0 to 5 s but for the 29 s, and 2 were ended by the test first.

## Findings, none filed

1. **Failures on the base too, each run there:**
   - lint: `internal/chunkstore/client_lists_test.go:56`, field `name` is unused (staticcheck U1000).
   - internal/node: `TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile`, `TestStoppedGroupsHoldUpNoOtherChunkOfASweep`, `TestARefusedChunkIsAllASweepLeaves`, `TestAnUnfoundChunkIsAllASweepLeaves`.
   - internal/fsclient: `TestALossNotedByNobodyFailsTheMountsRuns` (its plant is caught by none of 25 seeds from 9).
   - cmd/rock-solid with `RS_FUSE_DIR` set: 8 metadata restore tests, such as `TestARestoredClusterServesEveryFileWrittenBeforeItsExport`. The restore ends "unfinished": "disk 1 of replica 1 has no loop in the membership".
   Replay: `go test <package> -run '^<test>$'`.
2. **A voter has the same 2 s** (`openDisk`, cmd/rock-solid/loops_linux.go, read). Past that it exits and its supervisor starts it again, so it comes back by itself. Left as it is. `inspect` waits 2 s and says that the disk is held.
3. **`disk failed` does not list a held drive** (read): the node has not given up on it. An install that waits for drives finds it in `status`.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | every step up to staticcheck passes, 3 min 23 s; staticcheck has the base's finding alone; govulncheck and the licenses, run by hand after it, pass |
| The two new tests of cmd/rock-solid | fail on the base, pass with the fix, and pass with the race detector |
| The same two on a loop device held with `O_EXCL` | pass (a changed copy, not committed) |
| cmd/rock-solid whole, as root | 215 pass, 6 min; the 16 that need FUSE run apart: 8 pass, 8 fail as on the base |
| internal/node, internal/ops, internal/driver/uring whole | pass, but for the four of finding 1 |
| fsclient, chunkstore, meta, csi, tcp, fuse, loop, which import internal/ops | pass, but for the one of finding 1 |
| 100 seeds from 6845532625 of each of the 26 seeded tests of internal/node | 2,600 pass, 86 min |

## Not checked

- A real drive, or one that hangs for good: loop devices and files only.
- `RS_RAW_DEVICE`'s tests of internal/driver/uring, which did not change.
- The conformance traces, `scripts/pathcost.sh --check` and `scripts/fault-cost.sh`: no message, step or model changed (`Model: none` in the commit). The simulated runs never hold a drive.

No other branch was named in the brief. Nothing is left to do but the decision above.
