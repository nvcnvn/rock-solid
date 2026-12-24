READY: the run's rule is corrected and still catches a planted fault. The checks pass but for five failures the base has too: four tests of internal/node and lint's file sizes.

# #533: a read of 64 KiB is answered with 4 KiB

**The swarm run's rule was wrong, not the product.** Main has it too: the seed fails the same way at origin/main (run). No product code changes.

Branch: `cloud/shortread-b`, on `cloud/base-batch1225f-3` as the note in the mailbox asked (found one, 01:05). `cloud/shortread` is the same two commits on the older base and is superseded.

## What happened (run: the seed, with each request and reply of the mount printed)
Inode 7 is a file of the commit job, 65,536 bytes long since before the faults began. No call made it longer. All on mount 1 (node 8), simulated time:

| Time | What |
| --- | --- |
| 49.64 s | client 11 opens the file, read only |
| 49.67 s | its read of 64 KiB sends a READ of page 0; the daemon answers only at 55.89 s (why it took 6 s was not looked into) |
| 53.07 s | client 10, on the same mount, writes page 15; the daemon buffers it and answers. No fsync follows |
| 55.89 s | page 0 is answered, and the kernel sends a READ of page 1 |
| 59.85 s | the daemon is killed, and the buffered write of page 15 dies with it |
| 62.47 s | the next daemon adopts the mount, same session (5); its lease runs again from 62.56 s |
| 63.53 s | it answers the READ of page 1 with EIO: the file lost a write that no fsync reported yet |

The kernel then returns the 4,096 bytes it has and no error, as Linux does (`filemap_read`). The next read gets the EIO.

- The EIO is the design ("a file that lost writes reads EIO on its node until an fsync reported the loss", 9c4c26acb). It is not the lease fix of batch f: the session never changed and no answer came past a lease.
- What a user sees: a short read, then EIO, after a daemon crash that lost unsynced writes of that file. It is what a bad sector in mid-read gives on any Linux file system. No byte returned was wrong.
- The run excuses this EIO when it comes at the first page. It judged by the errno the caller sees, so here it took the read for a success that lacked 60 KiB.

## What changes
1. `node tests: the swarm run takes a read that stops short as the failure it met` (Fixes #533). The simulated kernel keeps the errno (`History.StoppedBy`), and `swarmProc.took` judges the read by it: it needs an excuse like any EIO, and the bytes returned are still checked.
   - The old rule was also blind: in the file job a daemon that answers EIO for no reason passed, as long as the kernel had a page before.
   - Scripts in `swarm_short_test.go`: lost write (commit and file job), nothing lost (must fail, both jobs), old bytes before the stop (must fail). All three tests failed before the rule.
   - Plant `reads-stop-short`: found on 20 of seeds 0 to 24; with the old rule on 17, missing 9, 20 and 24, where only the file job runs.
2. `node tests: the write-back run takes a read that stops short at a loss as it takes its EIO`. The sibling, found by reading: `cutShort` did not count a held loss as an excuse, and an unexcused stop went unseen. Scripted; no seed is known to have failed by it.

`mayStopShort` of the fsclient run has the right rule already (runchecks_test.go; read).

No spec change: no protocol step is involved, and lint's model gate agrees.

## Checks, on the tip without this report
Times are on 4 shared CPUs.

| Check | Result |
| --- | --- |
| The seed of #533 | passes |
| Swarm run, 500 fresh seeds from 379163159985 | pass, 1,494 s |
| Swarm run, 500 fresh seeds from 72174584624, on the older base | pass, 915 s |
| `scripts/lint.sh` without `sizes.sh` | passes, 189 s |
| `scripts/sizes.sh` | FAILS on the base too: docs/design/protocol-models.md (61,737 bytes) and internal/sim/scheduler.go (1,003 lines); neither is changed here |
| `internal/fsclient` whole | passes, 2,082 s |
| `internal/node` whole | 4 failures, those the mailbox names as cloud/drivetests': TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile, TestARefusedChunkIsAllASweepLeaves, TestAnUnfoundChunkIsAllASweepLeaves, TestStoppedGroupsHoldUpNoOtherChunkOfASweep. They fail on the older base without my commits as well (run twice) |
| `internal/sim/...`, `tools/filehist` | pass |
| Conformance, recall and purge, seeds 0 to 19 and 10 fresh from 379163159985 | pass, 3,737 s and 1,298 s |
| Seeds from 379163159985: TestAResumedProcessEndsItsLeaseBeforeItsMountsSession (100), TestAStoppedClientProcessResumesWithItsLocksLeft (100), TestACleanStopAroundAFaultLosesNothing (200) | pass |
| Seeds from 379163159985: TestMountsWriteBackUnderTheLeadersGrants (100) | pass, 1,464 s. An earlier run over 200 hit the test's 30 minute limit on the loaded machine, with no invariant broken in it |
| 200 seeds from 379163159985 of each of the 27 seeded tests of internal/fsclient | pass |
| The other packages that import internal/sim (cmd, core, disklog, driver/tcp, driver/uring, lease, loop, lsm, meta, raftshard, chunkstore) | pass, 6,318 s |

## Not checked
- What a log read of the swarm run returned before it stopped is not held to the log's records: that hold counts as lost, as after a plain EIO.
- `pathcost.sh --check` and `fault-cost.sh` were not run by themselves: no product code changes.
- That Linux returns the bytes copied before a failed READ was read from the simulator's kernel model and known behaviour, not run on a real kernel.
