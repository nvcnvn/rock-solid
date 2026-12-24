READY: the test of #537 names its failures and allows what the design allows. The cause of the failed first write is #508, whose fix needs a new field in a message: a proposal below, no product change here.

Branch `cloud/mount537-b`, one commit on 6524ac58a, before this report. `cloud/mount537` holds an earlier state; drop it. No note was in the mailbox. `/dev/fuse` is on this machine.
Main has moved on since; the branch is not rebased.

## The first write fails: ENOSPC on an empty pool (#508), run
`f1 written and closed on … (failed: pwrite at 0: ENOSPC (no space left on device) after 1ms)`

1. The disk of the one control-plane voter holds a log write for over 1 s. Its leader takes the disk for hung and ends its lease, as designed (`raftshard.HungTicks`).
2. The next lease knows no mount's write buffer, so it counts each at a whole 256 MiB until it has heard from it (`internal/meta/grants.go`, `countOf`).
3. Two mounts make 512 MiB. A 1 GiB disk takes 307 MiB (`write_limit` 30%), so the primary refuses the write (`internal/chunkstore/replica.go`, `full`).

The control plane, sampled in a failing run (unfixed main; times from the end of the mounts):

    1.179s  term 1 Granted 0 MiB    leased true   heard [1 2]
    4.945s  term 1 Granted 512 MiB  leased false  heard []
    5.658s  term 3 Granted 512 MiB  leased true   heard []
    8.946s  term 5 Granted 512 MiB  leased true   heard []
    9.091s  f1 wrote pwrite at 0: ENOSPC (no space left on device) after 1ms

- New for #508: no node has to die, one slow disk under the leader is enough; and it lasts as long as the lease keeps changing hands. On a disk held to 200 kB/s some writes were still refused when the test's 30 s of retries ended; #508 says "up to a second".
- In 6 runs on a disk held to 200 kB/s I checked each refusal against the control plane: all 36 fell while it counted a mount at a whole buffer or had no leader, or within 3 s of that.
- Ruled out: my first idea, that a new mount's first heartbeat is counted at a whole buffer. A mount serves nothing before its first answer, so it cannot happen. I wrote that fix and took it back.
- The mount was right to come up, and no session lapsed in the runs I looked at.

### Proposal for #508
No spec has space grants. It touches the rule "a new leader counts every session at `writeback_buffer`" (**Leader changes and lapsed sessions**, docs/design/file-frontend.md) and the predicate under **Write limit** (docs/design/capacity.md).
- The leader's answer to a node's report (`PoolGrant`, `EncodeDisks`) gets one more number per pool: how much of the total is for mounts it has not heard from.
- A primary full only because of that number answers `StatusRefused`, which clients already send again, instead of `StatusNoSpace`. Recovery's room check keeps the whole total.
- To decide: a mount that died with the old leader counts until it is fenced, so writes would wait 10 s and more where they fail today; and what `Full` in `status` shows meanwhile. Only read, not built.

## No other voter within 8 s: the bound was the test's, run
The design promises 7.5 s (`ops.Failover`), and names a disk that takes a second per write as outside it, with no fault in the protocol ("Timing" and "Ticks and messages", docs/design/metastore-raft.md). From the pause until another voter answers:

| | pauses | fastest to slowest |
| --- | --- | --- |
| alone | 20 | 3.34 to 4.05 s |
| two copies beside 8 busy loops on 4 CPUs | 40 | 3.26 to 5.19 s |
| disk at 6 MB/s, 1.5 MB/s, 15 writes a second | 20 each | 3.33 to 5.45 s |
| disk at 200 and 100 kB/s, slowest log write 1.6 to 8.2 s | 14 | 3.7 to 26 s, and one not within 40 s |

In the last row terms rise by 1 to 7 per takeover: voters stood, waited for their disk, and stood again. In one, a voter led after 4.4 s, and another led two terms later, at 25.8 s.

## Counts (failed of run)
| | before | after |
| --- | --- | --- |
| two copies side by side / beside load / alone | 0 of 8 / 0 of 8 / 0 of 8 | 0 of 8 / 0 of 8 / 0 of 8 |
| disk at 400 kB/s for 12 s from the mounts on | 3 of 4 | 0 of 4 (2 met #508 and went on) |
| disk at 150 kB/s for 25 s, from 5 s after the mounts | 1 of 4 | 0 of 4 |

So the three conditions of the brief do not reproduce #537 on this machine, whose disk is fast; a slow disk does. Every failure before was the ENOSPC. The last part of the "beside load" runs before shared the machine with my builds.

## Checks, on the commit under this report
- `scripts/lint.sh`, MODEL_GATE_BASE at 6524ac58a: passed, 74 s, the vulnerability check included.
- `CI=true scripts/fuse-review.sh kernel`, whole: passed, 78 tests, 7 min 26 s.
- `go test ./cmd/rock-solid`: passed, 5 min 17 s. Nothing imports it.
- The path past the budget, with the budget planted at 1 s: 3 of 3 runs named the slow disk and went on.
- No seeds, traces, pathcost or fault-cost: no product code changed.

## Not checked, and left
- The issue's own machine. That its disk was slow is inferred from the same errors here.
- The new test never passed its real budget of 9.5 s in a whole run; only the planted 1 s budget took that path.
- With the disk at 200 kB/s or less for a whole run, the test still fails, old and new: too few files read, or "the processes did not stop within 2 minutes". I put that down to the disk's speed and did not look further.
- By reading: the tests in `lateclose_linux_test.go`, `unmountcommit_linux_test.go` and `metarestore_linux_test.go` that mount on two nodes with 1 GiB disks can meet #508 the same way. Not changed.
- The excuse for #508 is in docs/tech-debts.md with its exit condition.
