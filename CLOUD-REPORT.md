# Last checks of cloud/base-leaderstall2-2 (issue #425)

Tip b1226a6db, eight commits on 099475670, on a machine of 4 CPUs and 15 GB, 2026-12-23 and 24 UTC.

**Verdict: FIX.** One blocking finding, in a test: `cmd/rock-solid` fails at the tip, every time, because the size-0 rule
broke a test nobody ran again. The product code holds up, and all 900 seeds pass. A changed test that settles it is on this branch,
and the whole package passes with it.

## Checks

| Check | Result | Seconds |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=origin/main` | PASSED, govulncheck skipped | 471 |
| internal/node | PASSED | 495 |
| internal/chunkstore | PASSED | 1215 |
| internal/fsclient | PASSED | 1278 |
| internal/meta | PASSED | 132 |
| internal/driver and below | PASSED | 96 |
| internal/sim and below | PASSED | 39 |
| cmd/rock-solid | **FAILED**, finding 1 alone; PASSED in 334 with the test changed | 299 |
| `scripts/fault-cost.sh` | PASSED; `leader-and-primary-die` 8.2 s stopped, 0 lost | 48 |
| `TestMountsWriteBackUnderTheLeadersGrants`, first 7300000000 | PASSED, 100 of 100 | 2104 |
| the same, 7300000100 | PASSED, 100 of 100 | 2243 |
| the same, 7300000200 | PASSED, 100 of 100 | 891 |
| the same, 7300000300 | PASSED, 100 of 100 | 950 |
| the same, 7300000400 | PASSED, 100 of 100 | 937 |
| the same, 7300000500 | PASSED, 100 of 100 | 1072 |
| `TestAStoppedClientProcessResumesWithItsLocksLeft`, first 7300000300 | PASSED, 100 of 100 | 917 |
| the same, 7300000400 | PASSED, 100 of 100 | 1126 |
| the same, 7300000500 | PASSED, 100 of 100 | 736 |

Failed seeds: none of 900; no run ended by its timeout, and none was run twice. Every check ran at b1226a6db in a clean worktree. The seconds are no
measure of the branch: my own tests shared the CPUs with lint, node and the first seed runs. The first two seed runs spent much of
their time collecting garbage, four seeds at once in a process of `GOMEMLIMIT=1GiB`; the other seven ran with `GOMAXPROCS=1`, one
seed at a time in each of four processes.

## Findings

### 1. BLOCKING, run: the size-0 rule breaks TestAVoterWhoseOpenFailsWithoutFormatExits

`cmd/rock-solid/ctl_linux_test.go:690`, broken by `internal/driver/uring/ring_linux.go:277`. The test gives a voter an empty
disk file so that its log fails at once inside `Run`. The ring now refuses that file, so `newCtl` returns the error first:
`newCtl refused the empty file before Run: ... size is not one or more whole blocks: 0 bytes`.

- Repro: `go test -count=1 -run TestAVoterWhoseOpenFailsWithoutFormatExits ./cmd/rock-solid`. Fails 3 of 3 at the tip, passes 3 of 3 on 099475670.
- It is the test alone. A voter with an empty disk file still exits with an error, now a clearer one.
- Fix, on this branch: the file gets one block, and the test hands the voter a disk of no blocks itself (`p.m.disk = &uring.Disk{}`). It passes,
  and still fails when such a voter stays up. A file of one block alone does not do: that log fails later, by another path, and the
  test then no longer sees the case it is about.

### 2. MINOR, run: two rules no test of the branch holds

| Rule | Line | Without it | Test, on this branch |
| --- | --- | --- | --- |
| The heartbeat left at a detector's start is a floor alone (`max`) | `internal/meta/diskrecord.go:74` | With a raw clock that runs a fifth faster, a silent node's disk is down 0.8 s early by the boot clock. All of internal/meta passes | `TestReviewASilentNodesDiskWaitsForTheBootClockToo` |
| The read-back fails 30 s after its last byte | `internal/node/nodes_wb_back_test.go:30` | With the error taken out, `TestADroppedAnswerFailsTheWriteBackRun` and seed 7300000027 pass; I did not run the whole package so | `TestReviewAReadThatHangsFailsTheReadBack` |

### 3. MINOR, run: the replay the newest commit names does not fail before it

b1226a6db says `-seed 7300000027` found the slow read-back. That seed fails on b1eff8021, the tip before the rebase, and passes there with the
change. On fa7ea3ab6, the commit's parent, it passes: main's newer commits moved what the seed does. The change is right, but the message should name
b1eff8021.

### 4. MINOR, run: the operator's page does not name a drive of size 0

`rock-solid disk failed` prints `uring: opening the device: uring: size is not one or more whole blocks: 0 bytes; it may have held rock-solid data`.
The words are clear enough, "0 bytes" above all. The row for that ending in `docs/operator/how-to/troubleshoot.md` ("A drive a node would not open") does not cover it, though, and
sends the reader to "a dead disk", where a restart may be all it takes. Suggested, in that row: "`0 bytes`: the drive shows no capacity; look at it with
`lsblk`, and restart the node once it shows its size".

### 5. MINOR, only read: the read-back's error can claim a wait that did not happen

`internal/node/nodes_wb_back_test.go:31`. `until` also returns false at once when the run stopped for another reason: the auditor's violation, a usage
table short of its index, a message storm. The error then says "no more for 30 s" and hides that reason. The old text hid it too. Return the reason first.

## Answers

**The heartbeat at a detector's new start.**

- *Can it keep a dead disk up for ever?* Only while commits fail more often than once a second, for ever. No mark could commit then either, so
  the line costs nothing that was to be had. The disk goes down one heartbeat after the last failure: with a failure each 0.9 s for a minute, 1.0 s after the
  last. It is the tightest of the waits there: a disk the leader had heard from waits `node_down_after`, 5 s, from each new start, on main too.
- *Can it make #425's failover slow again?* By 1 s at most for each failed commit. I failed one at each tenth of a second of the wait: the disk
  went down at the usual time, or 1 s after the failure if that is later. When the mark's own commit fails, the next mark comes 1 s after the
  detector starts again. At the lease's first detector the line changes nothing, as `quietNodes` already leaves that much.
- Tests: `internal/meta/quietrestart_review_test.go`.

**Size 0.** Refused at once, with no second look: `openDisk` tries again for 2 s, but for EBUSY alone. A drive that shows 0 for a moment stays
failed until the node starts again, while the node's other disks serve. After the restart it is back as the same disk with the same log.
`TestReviewADriveOfNoBlocksForAMomentIsBackAtTheNextStart` runs all of that with real processes.

**The rules undone.**

| Rule undone | Fails |
| --- | --- |
| The new line in `detect` | `TestADetectorStartedAgainGivesASilentNodeAHeartbeat` |
| It leaves 5 s in place of a heartbeat | the same test |
| Size 0 accepted | `TestOpenRefusesAFileNotInWholeBlocks`, `TestADeviceOfNoBlocksFailsAloneAndLeavesTheNodeRunning` |
| The daemon does not begin its device's loop | `TestADevicesRestartWaitCountsFromItsLoopsFirstEvent` (7 s for 4 s) |
| Loop 0 drops an export read | `TestTheFirstLoopRefusesAReadOfAGroupItDoesNotHost` |
| Loop 0 drops a Read | the same test, and two more |
| The read-back ends with no error when no byte comes | the run itself: its last check, `stuck`, reports the call with no answer |

**Does the read-back still catch a read that hangs?** Yes. I lost every read once 128 KiB, or 1 MiB, had been read, once between the kernel and the mount and once between the mount
and the chunk servers. All four runs failed 30 s after the last byte. What it no longer catches is a read-back that is slow but always moves: stalls
of up to 30 s each pass, however many.

## Not checked

- arm64, a real cluster, a real drive that reports 0 (an empty file stood in for it), and govulncheck, whose host this machine cannot reach.
- Seeds of other tests than the two asked for, but for what the packages run by themselves.
- What was reviewed before, on cloud/review-leaderstall2, beyond the packages and the fault costs above.
