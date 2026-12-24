READY: LAND. I found no way to lose a write, land one twice or stall one through the new lists, `InheritMade` or `Relayed`. What is left is two missing tests and two notes, none of which blocks the gate.

# Review of cloud/base-batch1224c: the client's lists, `InheritMade`, `Relayed`, the join

Reviewed at 0b1fd12cd, against `cloud/base-batch1224b`. No note was in the mailbox. My tests are `internal/chunkstore/review_batchc_test.go`, both pass. I fixed nothing. To land them, register the random one in `scripts/seeds.sh` and in the liveness registry; I did not run lint on them.

# Findings

**1. MINOR, run: no test holds the line that keeps an old client's lists apart from the new one's.** `client.go:316` (`m.pgs = nil` in `InheritMade`).
A mount abandons its old client before the new one writes, so there the line does nothing. A device does not: the purger's or sweeper's last client goes on beside the one that inherits from it (`node/purge.go:123`).
Without the line both clients write into the same lists, and the new one panics or names wrong writes. All the author's client tests I ran pass with the line gone, and so does my random run, which always abandons the old client.
Fix: take `TestReviewAClientThatInheritsSharesNoList`, which fails without it.

**2. MINOR, run: two more lines have no test in the client's own tests.** My random run fails for both.

| Mutant | What a user would get |
| --- | --- |
| `client.go:466`: a write refused for buffers keeps the slots of its first chunks | nothing visible; the mount's memory grows a little at each refusal |
| `client.go:315`: a pool no table named yet is inherited as known | the new client counts over the whole pool for good, so one stopped PG stalls all of it, as in #503 |

Fix: take `TestReviewAClientsListsMatchAPlainList`, under 0.15 s a seed.

**3. NOTE, run at the client, not reachable today: a pool number must never be given again.** `client.go:300`: once a table named a pool, the client never looks at its PG count again. If pool 1 was made with 2 PGs, deleted, and made again with 1, the client counts over halves.
A write then named itself the oldest while an older one of the same PG had no answer, which is the lost write of #503's danger. `InheritMade` carries that past a new session. A new number with as many PGs or more is safe.
Nothing deletes a pool now (read): `meta/ctl.go` only ever puts pools. But `placement.go` already drops a pool that its inputs lack, so whoever adds the deletion may miss this. Fix: a sentence in `docs/design/chunkstore.md` beside "counted over the PG as its pool was made".

**4. NOTE, read: `Relayed` looks at the decisions of every run of the primary.** `trace_epoch.tla:213` takes any decision of the node and interval; `OwnCopy` in `epoch.tla` also asks `x.r = run[n]`. Two decisions of one interval by two runs, one that listed the chunk and one that did not, would let a real copy pass as a relayed one.
None of the 49 seeded traces I scanned has two decisions of one interval by one node, as a restarted primary asks for the next interval. Fix: `x.r = run[l.n]` in `Relayed`, after a run of the traces.

# The brief's questions

**1. The lists: every invariant holds.** `TestReviewAClientsListsMatchAPlainList` makes 500 random calls a seed on a real client with 3 pools of 1 to 8 PGs, and compares it after each call with a plain list of the unanswered parts in the order asked for.
- Calls: writes, punches and reads of up to 4 chunks; an `Alloc` that fails at the first or second chunk; answers, refusals with and without a newer table, unfound, stale, answers given twice; `DropPunch`; tables that name a pool, split one or stop a PG; `Abandon`; a new client with and without `InheritMade`; a lost peer; the timer. IDs are used up in jumps, so windows fill.
- Checked: each slot is in one place only, free slots too; IDs rise in `writes`; each PG's links, order, first queued write and count; `waiting` and `Pending`; no write waits while its window has room; the oldest ID a send names, against the PGs the client knows and against those the pool was truly made with; each completion; each buffer held.
- 3,000 fresh seeds from 64771853 pass: 120,776 final answers, 54,964 refusals, 293,081 late or repeated answers, 107,283 tables, 30,983 splits, 31,790 failed writes, 21,829 new clients, 120,669 dropped punches. At the end of each seed every write left is sent and answered.

**2. Order and lost writes: none found.**
- Two writes of one chunk always share a made PG, so the later one has the higher ID and never goes first; the random run checks this at every first send, also across `regroup`. One old PG's writes are divided in their order, those with an ID first.
- A write asked for behind one that waits goes to the end of the list and gets no ID before it.
- Answers to a replaced client name IDs at or below the new one's first. The run gives them to the new client, and they change nothing.
- That an acknowledged write landed, once, is shown against real disks by the author's `TestAMountsWritesLandOnceAcrossSplits`, 200 fresh seeds.

**3. `InheritMade`.** An old client that never saw a table hands over nothing, not even the pools it has writes for, and the new one learns from its own first table: right, and run. For a number given again, see finding 3.
A device takes over from the client it made last, not from the one that knows most. If that one ended before a pool appeared, the next counts over the whole pool: the safe limit the pages describe (read).

**4. `Relayed`: a primary's disk that recorded the write and lost it is still refused.**

| Plant | Verdict |
| --- | --- |
| A listed primary's own copy is recorded as recovered but never logged (`Relay: true` always), seed 0 of the primaries and the resend runs | both refused, at lines 535 and 337 |
| The relayed write claims the later version instead of none | refused, both orders |
| The disk's own refill after the old write's end is taken out of the scripted trace, with one more interval behind it | refused at that interval's decision |
| The primary logs a relayed write its disk did not need (`Relay: false` always), scripted | passes, and should: the disk still lists the chunk and is refilled |

- Without a later interval the third plant passes, as the check of a "reported" line does nothing when no member was marked down. That was so before.
- The third plant was judged with the old primary back as primary and as member; the same longer runs with nothing taken out pass.
- The check cannot see from the record whether the store logged. The record has a field to spare (`replica_recover.go`, `OutRecovered`), which could carry `Relay` for the check to compare. Not needed to land.

**5. The join: right in every place.** `git range-diff`:

| Commit | Difference | Right? |
| --- | --- | --- |
| f2aee6d81 (client) | in `liveness_test.go`, neighbor lines alone | yes |
| 04a083b34 (lock's release) | neighbor lines in `conform_test.go`; `conform.sh` lists the late-writer trace and both cut-twice traces | yes: all five recall baselines pass and every recall plant is caught |
| 2baa713e3 (truncate holds its size) | gone, as the base has it as ed470ffb0, with the same change and other neighbors | yes |
| CLOUD-REPORT | gone | yes |
| the nine others | none | yes |

# Checks

| Check | Result | Time |
| --- | --- | --- |
| 200 fresh seeds from 591998897 of each of 11 seeded tests that drive a client: `TestAMountsWritesLandOnceAcrossSplits`, `TestAClientKeepsItsRequestIDRules`, `TestP7SplitsAPoolWithWritesInFlight`, `TestChunkClientsWriteAcrossPrimaryChangesAndAFence`, `TestChunkClientsNextHolderOnAnOldTable`, `TestNoChunkOfADeletedVolumeOutlivesItsSweep`, `TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume`, `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles`, `TestTheSwarmRunKeepsItsInvariants`, `TestAMountsHistoriesKeepTheirInvariantsAcrossCrashes`, `TestTheTruncateRunKeepsItsInvariants` | 2,200 pass | 34 min, 3 processes |
| `TestReviewAClientsListsMatchAPlainList`, 3,000 fresh seeds from 64771853 | pass | 3 min |
| `scripts/conform.sh plants recall` | baselines pass, each plant caught | about 3 min |
| Conformance: `primaries-11` (one real late copy) and both scripted late-relay traces | pass | 30 s |
| `go vet` of `internal`, `cmd`, `tools` | pass | 1 min |
| `BenchmarkClientWrite`, 5 runs of 1 s each, idle, median (range) | base 3.35 µs (3.21 to 4.51), branch 3.32 µs (3.24 to 4.03), 0 allocations | 1 min |
| `BenchmarkClientRead`, the same | base 4.78 µs (3.12 to 5.00), branch 3.43 µs (3.10 to 4.15), 0 allocations: no slower; the spread is this machine's | |

**Thirteen mutants of the new code.** "Theirs" are the author's scripted client tests and `TestAClientKeepsItsRequestIDRules`; the four that pass them also pass `TestAMountsWritesLandOnceAcrossSplits`, `TestPlantedClientBugs...`, `TestChunkClientsWriteAcross...` at 8 seeds and the two `InheritMade` tests of `fsclient` and `node`. "Mine" is the random run at 300 seeds.

| Mutant | Theirs | Mine |
| --- | --- | --- |
| window one ID narrower | fails | fails |
| `leave` keeps the link to the first queued write | fails | fails |
| `leave` keeps the next write's link back | fails | fails |
| `leave` does not count a waiting write off | fails | fails |
| `regroup` gives no IDs | fails | fails |
| `DropPunch` gives IDs while it still removes | fails | passes: it only wastes IDs |
| an answer gives no IDs | fails | fails |
| `join` keeps an old next link | fails | fails |
| an answered slot is freed twice | fails | fails |
| `Abandon` keeps the lists | passes | fails; no caller uses a client after it |
| `InheritMade` keeps the old lists | passes | passes; finding 1's test fails |
| a failed `Alloc` keeps its slots | passes | fails, finding 2 |
| `InheritMade` takes unnamed pools as named | passes | fails, finding 2 |

# Not checked

- `scripts/lint.sh`, whole packages, TLC configurations and a full conformance range: the brief asked for none, and the author ran them on `cloud/waitfix14`.
- An old release beside this one, and any of this through a mounted file system.
- `cloud/sendbound`, which the author says meets the same loops.
