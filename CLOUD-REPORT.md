READY: the create's EIO is right and the run's rule was wrong; it is fixed on cloud/ghostseed. **LAND** for the two commits of #526; their fix has no part in the EIO.

Base: origin/cloud/base-batch1224e. Two commits, then this report. They also apply cleanly to base-batch1224e-2. One note in the mailbox (four tests of internal/node are
drivetests'); I followed it. My second commit, 4f7ec24d9, had fixed three of those tests by then, and cloud/drivetests has taken it as it is: land it once.

## Cause of the EIO

A mount whose daemon was away past its lease comes back under a new session, and its processes' locks are gone. A process that took one still relies on it, so the mount answers
EIO to **every change, by any process**, until that process closes the file or unlocks it. That is the design ("Locks it lost", docs/design/sessions.md, #73).

Seed 8360425428, on the run's clock: the daemon of mount 1 is killed at 38.4 s for 19.7 s, with an appender holding the log's lock. Session 4 replaces session 3 at 58.209 s. The create
starts at 58.3189 s and gets EIO. The appender closes the log at 58.3227 s, and changes are served again. The run excused only calls under way as the session changed.

The first report has the times wrong: the plan counts from when the faults begin, 9.16 s in. The machine's death "at 52.4 s" and the kill "at 55.0 s" had not
happened yet, and the mount did change its session.

**What a program sees:** nothing new. It needs a daemon away for more than 10 s, a process of that mount holding a lock, and another process's change before the first lets go. `status` calls such a mount *refusing changes*.

**The fix (36a96f5bd):** the run excuses a create, unlink, rename, write or append beside such a lock, until its holder's unlock or close returned. It knows that from the processes' own calls, never from the mount.
It is not blind: with a mount planted that goes on refusing after the close, the scripted test sees the run fail, and 2 of 25 of the swarm's seeds find it (`keeps-left-locks` in `swarmPlants`).
Without the rule the test fails, with the two commits and without them. The write-back run and the client's mixed run already had this rule.

## Is it the two commits' doing? No

2,000 fresh seeds each, from 3660187739:

| | Failed | Which |
| --- | --- | --- |
| With the two commits | 2 | 3660189347: an unlink's EIO, this same rule, passes now. 3660188348: a short read, #533 |
| Without them | 3 | 3660188348, 3660188399, 3660189234: short reads, #533 |

The rule's gap shows in about 1 seed of 2,000, so its 1 against 0 says nothing by itself; that the commits have no part in it comes from the cause and the scripted test.
Replay: `go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed N -seeds.first=3660187739`

## Review of the two commits: LAND

- **Does a drive always open once its format ended? Yes** (read). Every completion of the format reaches `Device.settle`, and a log opened by recovery is `Formatted` from the start. A crash before the superblock is flushed formats anew under
  another ID nobody has heard; one between superblock and copy opens the same log. A failed write or flush is a failed drive; a failed trim is ignored, as before.
- **Does anything learn of a log ID sooner? No, for a data disk** (read). Facts, heartbeat, membership, metadata replicas and the chunk replica all start from `Opened`; the log writes no manifest before its format ended.
  A control-plane voter does name its new log to its peers before it formats: that is its protocol (docs/design/ctl-lost-log.md), and a crash there is harmless.
- **Finding, small: a format that hangs is told by nobody** (device.go:503; the device's part run, `status` read). With a flush that never returns, the drive is neither opened nor failed after an hour; its facts say `formatting`, `oldest_io_age_us` 3,600 s.
  `status` has a line for a failed drive only (internal/ops/rules.go:328). Before, such a drive was reported open. A recovery that hangs is as silent, so one rule for both would do. Not filed.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh` with these commits on base-batch1224e-2, MODEL_GATE_BASE there | passes |
| The same on my base | stops at an unused field, internal/chunkstore/client_lists_test.go:56, which is the base's and gone in -2 |
| internal/node whole | the 4 known tests failed; the 3 of the sweep pass with 4f7ec24d9, `TestAPurgeFromBeforeARestore…/frozen` is drivetests' |
| cmd/rock-solid, internal/frontend/fuse whole | pass |
| internal/fsclient whole | 1 fails, **on the base too, and not on main**: see below |
| Swarm run with the new rule, 300 seeds from 3518730209 | pass |
| On base-batch1224e-2 with these commits: the swarm run's default seeds and every plant of it, the new test, the 3 sweep tests | pass |
| Lock run, mixed clients, `TestAStoppedClientProcessResumesWithItsLocksLeft`, 100 seeds each from there | pass |

**For the batch's gate:** `go test ./internal/fsclient -run '^TestALossNotedByNobodyFailsTheMountsRuns$'` fails on base-batch1224e and on -2: none of its 25 seeds from 9 finds its plant any more. Another commit of the batch
moved it, not these two, which leave fsclient alone.

## Not checked

- Which commit of the batch moved that plant, and which seed finds it now.
- A real block device, and the short reads of #533.
- Conformance traces, `pathcost.sh`, `fault-cost.sh`: no model and no protocol path changed; the product gained a plant only.

Nothing is left to do.
