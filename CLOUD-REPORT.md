LAND

Review of 21556ae18 "control plane, chunkstore: a write waits for mounts a new leader has not heard from" (#508), on `cloud/base-batch1225o`. No finding blocks. One should be fixed soon: a write that waits can hold back `fsync` on the same mount. No note was in the mailbox.

"Run" means that a test here shows it, "read" that I only read the code. The tests are `TestReview508*` in `internal/chunkstore`, `internal/meta` and `internal/node`. They are the review's, not to land as they are: the first one fails on purpose, and most of the others only log.

## Findings
**1. FOLLOW-UP (run): a waiting write holds back granted flushes to the same placement group.** `internal/chunkstore/client.go:413`.
- A mount's request ID may run at most 4,096 (`RequestWindow`) past its oldest unanswered write of that placement group. A write that waits stays unanswered, so once the mount has sent 4,096 more requests anywhere, every later write it makes to that group stops: overwrites, and flushes of data the program was told is written.
- A user sees `fsync` or `close` hang as long as the waiting write does, up to about 35 s. At 1,000 writes a second it starts after 4 s.
- `TestReview508AWaitingWriteHoldsNoGrantedFlush`: with 4,106 small writes beside, the flush had not ended after 20 s. With the refusal for space put back (plant `unheardNoSpace`, which stands for the base) it took 2 ms. With 100 writes beside it took 2 ms both ways.
- Nothing is lost or refused, and I see no deadlock, as heartbeats do not pass through this window (read). Any other long refusal does the same already; new is that one leader change can do it to every group of a nearly full pool.
- `docs/design/capacity.md:122` says the program's "other calls and other PGs' writes go on". The first half is wrong past the window.
- A possible fix: give a write refused this way a new ID when it is sent again. That touches the resend rule, so it needs the epoch model's view first.

**2. FOLLOW-UP (run): no test holds the leader's facts.** `internal/node/facts.go:624`. With the line that fills `unheard_mounts`, `unheard_blocks` and `writes_wait` taken out, `internal/ops`, `internal/meta` and node's Facts, Status and failover tests all pass. The ops tests set the fields by hand, so `status` could stop saying why writes hang and nobody would notice.

**3. FOLLOW-UP (read): the new failover test is not in the list of `scripts/seeds.sh`**, so the gate and the sweep never run it on other seeds than its default 4 a case. 300 fresh ones passed here.

**4. NIT (run): two rules of `Control.assumed` have no test** (`internal/meta/grants.go`): the `assumed` flag, and `e.buffered` in the known part. `TestReview508WhatAMountSaidIsNotUnheard` passes, fails with either taken out, and can be taken over as it is.

**5. NIT (run): "within 35 s" is no bound if a storage node that is up never acknowledges the fence.** `internal/ops/rules.go:57` and `docs/operator/concepts/guarantees.md` give it as one. 600 s after the failover the dead mount still held back 256 MiB. `writes_wait` stays on meanwhile, so the operator is told. The base refused for space as long.

**6. NIT (read): a short time in which `status` names another cause.** Until the new leader has fresh fills, about a second or two, `writes_wait` is off and `pool_not_ready` is on. After a lease regained by the same leader, `Full` clears only 1 point below the limit, and hides `writes_wait` until then.

## The brief's questions
1. **Promises: none weaker.** Admission still goes by the whole total (`full` with unheard is the base's function), so a primary admits nothing the base refused (read). The leader's cap on grants uses the figure before grants, which did not change. The answer computes the total and the unheard part at the same moment. The only effect on flushes is finding 1.
2. **The endless wait: not there for a late mount** (run). The author feared a mount whose answers always take longer than a heartbeat. With the real session and grant clients, answers 1.2 to 8 s late, mixed ones and half of all messages lost, the new leader had heard from the mount after 20 s at most. Such a mount takes only the answer to its last heartbeat, so it loses its lease, writes nothing, asks for the same each time and so echoes it.
   - A mount that names no pool counts as heard from at its first heartbeat (read).
   - A fence nobody acknowledges: finding 5.
   - A leader change every 2 to 8 s: writes can go on for part of each term. With one every second the mount was not heard from in any of 120 s, as the commit says.
   - A pool full of data: `ENOSPC` still comes. In 3 failovers every write got it, the longest after 1.2 s; the base's longest was 0.3 s.
3. **An old leader's late answer does not pass for a new one's.** The echo must name this leader lease. With that check, or the wait for the second heartbeat, taken out, tests of the change fail (run). A restarted mount starts with no issuer, so it cannot pass either (read).
4. **The wire holds.** The base's decoder reads the new body and ignores the field; the new one reads the old body as nothing held back (run). A cut inside the field, more parts than pools and a last part of 0 are refused (tests of the change). `FuzzDecodeDisks` ran 5 minutes with no failure.
5. **What a waiting write holds:** its buffer in the mount's pool and its place in the ID window (finding 1), but no room on the link (test of the change) and no buffer at the storage node (read). 900 processes that write 128 KiB each through one mount got `EIO` for want of pool on 133 writes, but the same number on the base, so that is not new. Two writes to one block are ordered by the kernel's file lock, unless the program sends them at once itself (read). A drain says that it waits for a disk, so the mount is not evicted (read). I ran no `close` or unmount beside a waiting write.
6. **Operators:** findings 2, 5 and 6. `Full`, `df` and CSI's `GetCapacity` use the figure without the unheard part (read). `writes_wait` can come and go at each leader change of a nearly full pool; the base raised `pool_full`, a graver rule, at the same moments.
7. **Mutations:** 25, one at a time; 17 failed a test.

   | Taken out, and no test failed | What it means |
   | --- | --- |
   | The `assumed` flag; `e.buffered` | Finding 4 |
   | The leader's facts | Finding 2 |
   | `min(unheard, blocks)` in `SetGrants` | Only guards against a leader that sends more than the total, which ours never does |
   | `unheard > 0` before `waits` | No difference: without an unheard part the two figures are the same |
   | `d.Blocks != 0` in `waits`; `pg.ready` in `WritesWait` | Untested; they matter only before the leader knows every disk |
   | The wording of `explain disk`'s line | Untested text |

   The kernel killed the `chunkstore` tests of the `unheard > 0` mutant for lack of memory. Its change is in `internal/meta`, which those tests of admission do not judge.
8. **`Model: none` is a fair reason.** It names both promises, to whom, and tests. I confirmed that the failover test and both `chunkstore` tests of the change fail without the refusal's new half. It does not mention finding 1.

## Checks
First fresh seed 567761565. All passed.

| Check | Time |
| --- | --- |
| `internal/meta` whole | 115 s |
| `internal/chunkstore` whole, 1,210 tests in two halves | about 55 min, beside other runs |
| 300 seeds `TestNoGrantedFlushIsRefusedForSpace` | 39 s |
| 300 seeds `TestWritesPassTheWriteLimitOnlyWhereAdmitted` | 664 s |
| 300 seeds `TestNoGrantIsRaisedWhileARefillCopies` | 191 s |
| 300 seeds `TestARefillLeavesTheGrantsTheirRoomOnTheRealGroup` | 194 s |
| 300 seeds of the new failover test, each of its 3 cases | 309 s |
| 300 seeds `TestMountsWriteBackUnderTheLeadersGrants` | 1,430 s |
| 300 seeds `TestTheSwarmRunKeepsItsInvariants` | 546 s |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | 124 s |

The first `chunkstore` run stopped at Go's default limit of 10 minutes, with no failed test; the two halves are the run that counts.

## Not checked
- Real kernels, disks and FUSE mounts: everything ran in the simulator or in unit tests.
- Finding 1 through a whole mount: it is shown at the chunk client, not with an `fsync` call.
- Two real releases side by side, conformance traces, `pathcost.sh` and `fault-cost.sh`.
- `internal/fsclient`, `cmd/rock-solid` and the rest of `internal/node`, which the brief did not ask for.
