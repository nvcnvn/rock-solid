# Checks and review of cloud/base-leaderstall2 (issue #425)

Tip b1eff8021 above 5f15d7422, on a machine of 4 CPUs and 15 GB, 2026-12-23. The commits before this one hold the tests named `TestReview…` below.

**Verdict: FIX.** One blocking finding, a one-line fix. The rest of the change holds up: every check passes, and I found no case with two primaries and no live, slow node marked down sooner than `node_down_after` allows.

## Checks

| Check | Result | Seconds |
| --- | --- | --- |
| `go test` internal/node | pass | 586 |
| `go test` internal/fsclient | pass | 1419 |
| `go test` internal/meta | pass | 164 |
| `go test` internal/chunkstore | pass | 2528 |
| `go test` internal/sim/seeds | pass | 73 |
| `go test` cmd/rock-solid | pass | 305 |
| `scripts/lint.sh`, `MODEL_GATE_BASE=5f15d7422` | pass, govulncheck skipped | 570 |
| `scripts/fault-cost.sh` | pass; `leader-and-primary-die` 8.2 s stopped (baseline 8.6), 0 lost | 125 |
| `scripts/seeds.sh` of the branch's four seeded tests, 100 seeds each (not asked for) | pass | 135 |

All packages ran with `-count=1 -timeout 60m`. The times are not a measure of the branch: two packages, and my mutants, shared the CPUs. fsclient, seeds and cmd ran in a second clean worktree at the same commit.

## Findings

### 1. BLOCKING, run: a device of size 0 stops the whole storage node

`internal/node/loops.go:65`. `DeviceLoop.Begin` takes "`Blocks` is 0 and `Err` is nil" for "not claimed yet" and panics. A device that opens but has no blocks looks the same: an empty file, an unmapped LUN, or a failed drive that reports capacity 0. `uring.Open` accepts it, since 0 is a whole number of blocks. The daemon then panics at its first pass, its healthy disks go with it, and it does so again at each restart. On 5f15d7422 only that device is reported failed and the other disks serve.

- Replay: `go test -count=1 -run TestReviewADeviceOfNoBlocks ./cmd/rock-solid`. Fails here with `panic: node: a device's loop began before its device was claimed`; passes on 5f15d7422 with the file copied there.
- Fix: refuse size 0 in `internal/driver/uring/ring_linux.go:277` (`if size == 0 || size%core.BlockSize != 0`), so `Err` is set. I ran that: the test, `TestANodeStartsItsDevicesAndTakesItsDisksAndTablesOverTCP`, `TestAStartThatFailsReturnsItsError` and internal/driver/uring pass. A flag the caller sets once the device is claimed would say it more directly than `Blocks`.

### 2. MINOR, run: rules that no test of the branch holds

Each line was taken out alone, and no test of the rule failed. The tests on this branch pass at b1eff8021 and fail without the line; take them over.

| Rule | Line | Without it | Test |
| --- | --- | --- | --- |
| Half of the nodes is not most | `internal/meta/diskrecord.go:141` | One of two silent nodes is claimed dead, which the design page rejects | `TestReviewOneSilentNodeOfTwoIsNotClaimed` |
| A cut is noted as reports arrive | `internal/meta/ctlhost.go:469` | A voter that was cut off claims the last live node not back yet | `TestReviewTheCutIsNotedAsReportsArrive` |
| A node that speaks to the new leader gets the grace again | `internal/meta/members.go:167` | A live node's disk is marked down while its heartbeats still go to the old leader | `TestReviewANodeThatSpeaksToTheNewLeaderKeepsItsDiskUp` |
| A new interval resends no sooner than 100 ms after the last send | `internal/chunkstore/client.go:206` | Tables in quick succession each cause a resend | `TestReviewANewIntervalWaitsOutTheRetryAfterTheLastSend` |
| The daemon begins each device's loop | `cmd/rock-solid/node_linux.go:344` | The restart wait counts from the first membership again, so 2916a45d's gain is lost in the real daemon, with cmd/rock-solid's tests all green | none written |
| Loop 0 answers an export read | `internal/node/loops.go:103` | It is dropped again | none written |

The first three survive all of internal/meta and the branch's tests in internal/node, the fifth all of cmd/rock-solid, the sixth all of internal/node. For the fourth, all of internal/chunkstore and internal/fsclient has one failure, `TestPlantedReadAfterFailBreaksTheLockRead`: its planted bug is pinned to a seed, which any change of the sends shifts, so it says nothing of the rule.

### 3. MINOR, only read: two sentences of the design are no longer true

- `docs/design/alternatives.md:111` still lists "sending to every voter" as rejected because it multiplies a node's messages. Storage nodes now do that. It should say what is still rejected (following every voter) and why reports go to all.
- `docs/design/failure-detection.md:5` says the detector counts on `CLOCK_BOOTTIME` alone. A quiet node's silence counts on both clocks, as the page itself says further down. The grace already did before this branch.

## Answers

**1. Who waits for whom, and what bounds it.**

- A client's write waits for a new table. The table waits for a new leader (the old one's lease, 3.2 to 4.3 s, 7.5 s at most) and for the dead primary's disk to be marked down.
- The mark comes `node_down_after` (5 s) after the node's last report to the new leader, on the slower of its two clocks, and never sooner than one heartbeat after the lease began. Without such a report, or when the voter was itself cut off or stopped, the old bound stays: 13.5 s of grace.
- The new primary then waits in peering until the members' read-lease grants lapse. The branch does not touch that, so a wrong mark costs a pause and not a second primary.
- The client goes again at the new table, or 100 ms after its last send if the primary is the same.
- *A slow live node:* one report within the 5 s is enough, as under a leader that did not change, and its report to the new leader brings the grace back (`Spoke`). The case left is a live node whose link to the new leader alone was cut just before the lease. The page says so, and `TestANodeCutFromTheNewLeaderAloneComesBackOnceTheCutHeals` holds its return.
- *Two primaries:* the one change near a lease is the restart wait, now counted from the loop's first pass. In the daemon that is after `openDisk` took the exclusive claim, so any earlier run that granted on that disk has ended, and `WaitEnd` still takes the slower clock. A device that failed to open is never opened again in that process, so no wait starts before its claim.
- *Only read, no test:* `detect` gives `Quiet` the old report times again when a commit answered with an error restarts the detector. If the leader also stood still for 5 s just before, and that answer comes before the nodes' queued reports, live disks would be marked down until their next heartbeat. It takes two faults at once.

**2. 0c01645a6: the hang was the test's.** `Process.take` (`internal/node/process.go:237`) hands the mount the disks of every membership, one a second. `Mount.SetMembership` passes them to `Client.SetAddr`, and a write with no address looks again every 100 ms in `pump`. The test's bare client copied the list once. A real mount does not miss it: a lost answer comes again a second later, a leader that leaves a disk out does not make the mount forget it, and a moved disk's address is overwritten. The new test covers only the late address; `TestReviewAWriteFindsADiskWhoseAddressCameLateLeftOrMoved` (internal/fsclient) adds answers lost for 30 s, a new leader's answer without the disk, and a disk that moved. It passes: the write goes within 100 ms of the address, or within the 2 s resend after a move. It feeds the mount directly; I did not run these through a whole cluster.

**3. b1eff8021: yes, it fails without #438's fix.**

| Goodbye's guard (63d0b02ad) | #438's fix | `TestAReadAskedFor…` | `TestTheFirstLoopRefuses…` |
| --- | --- | --- | --- |
| in | in | pass | pass |
| in | out | **pass** | fail |
| out | out | fail | fail |

So the message is right: with the guard, only the new test holds the fix. Both should stay.

**4. The liveness list is right.** Against 5f15d7422 it gains exactly the branch's four seeded tests, each once, and loses none; the other changed lines are alignment. Each reason matches its test. All four are in `scripts/seeds.sh` and `scripts/seed-times.tsv` too. The branch and cloud/base-goodbye conflict in this file, so whichever lands second must keep both sides' entries.

**5. Undoing the product change, 32 mutants.**

| Mutant | Fails |
| --- | --- |
| Report to the followed voter only | `TestAHeartbeatReportsToEveryVoter`, `TestAMachineThatDies…`, two more |
| No move to a voter that answers with a membership | `TestANodeFollowsTheVoterThatAnswersUnderALease` |
| A client always, or never, asks around (2) | `TestAClientReportsToEveryVoterOnlyWhileItsOwnIsSilent` |
| The new leader forgets who fell silent; a report's raw time not kept (2) | `TestAMachineThatDies…` |
| No cut-off rule; a node heard before the cut claimed (2) | `TestAVoterThatWasCutOffClaimsNobodySilent`, `TestAStopOfTheWholeNetwork…` |
| Clients count for the cut; the cut not weighed at the lead (2) | `TestAVoterThatWasCutOffClaimsNobodySilent` |
| Raw clock, boot clock, own stop, one heartbeat left (4) | `TestANewLeaderCountsANodesSilenceOnBothClocksAndNotItsOwnStop` |
| The detector counts a quiet disk on the boot clock alone | `TestADiskWhoseNodeFellSilentBeforeTheFailoverGetsNoGrace` |
| No resend at a new interval; the interval sent not kept (2) | `TestARestartedPrimarysNewIntervalSendsEachWaitingWriteOnce` |
| Restart wait from the membership, or from the latest pass (2) | `TestTheRestartWaitCountsFromTheLoopsStart`, `TestAWriteWaitsOut…` |
| No panic before the claim | `TestADevicesLoopDoesNotBeginBeforeItsDeviceIsClaimed` |
| Loop 0 drops requests, always or beside a mount (2) | `TestAReadAskedFor…`, `TestTheFirstLoopRefuses…` |
| A Txn is dropped | `TestADeviceLoopAnswersWhatComesBeforeItsDeviceStarts` |
| The six of finding 2 | none, but for the pinned seed named there |
| `Quiet` on a disk already heard; `Spoke` not restarting the count; the resend putting off a write already due (3) | none, and I count them as no change in behavior: the first cannot happen at a detector's start, the second is covered by the grace, the third moves a send by 100 ms at most |

Without the resend at a new interval, `TestAWriteWaitsOutOneRestartWait…` still passes at up to 8.5 s, under its 9 s bound, so only the unit test holds that gain.

**6. Docs, operator guide, baseline.** Plain, by topic, and true but for finding 3. The operator page's "usually 3 to 6 seconds" and "about 8 seconds more" agree with the design's table and the runs. The baseline's new row is within its margin here, and `scripts/fault-cost.sh --commits` accepts the branch.

## Not checked

- No real cluster or real power loss: the simulation and local processes only.
- arm64, and fresh seeds beyond the 400 above.
- The rest of `scripts/seeds.sh`.
- A landing on today's main, in full. Main is at 09947567, 21 commits on. The two merge with no conflict, and on that merge internal/node, internal/fsclient, internal/meta and internal/sim/seeds pass; internal/chunkstore, cmd/rock-solid, lint and the fault costs were not run there.
- govulncheck, whose host this machine cannot reach.
