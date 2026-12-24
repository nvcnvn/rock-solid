READY: #430 is fixed. #503 is a fault of the mount: found, proven and proposed, not fixed, as the fix is not small. It lands after purgeblock2.

# cloud/sweepvols: #430 fixed, #503 found and proposed

Base: cloud/base-stack2-b (fc769c17) with the eight commits of cloud/purgeblock2-d (6cd909dd, its report left out) picked on top, as
the brief asks #430 to use its helper. They picked and merge without a conflict. So this branch lands after them; a rebase drops
the picked ones. purgeblock2-e has the same text in every file I share with it (compared). No note in the mailbox (looked for notes/sweepvols.md at each step). cloud/sweepvols holds the first milestone, cloud/sweepvols-b
the final state (a commit was rewritten).

| Commit | What |
| --- | --- |
| chunkstore, node: a chunk that can't be freed ... | the fix of #430, its tests, docs |
| ops, node: status says which chunk ... | `sweep_stalled`, as the issue's "nothing that says why" |
| node tests: the swarm run gives a call its time ... | the run's half of #503 |

## 1. #430

**Cause.** All sweeps of a disk share one client. It sent an unfound or unanswered punch again for ever, and may name no request more than
4,096 past its oldest unanswered one, so then it stopped for every volume. Nearer than the issue says: 16 stuck chunks stopped the rest of their own volume.

**The test given.** It fails on the base (run: 4,112 punches, 84 chunks left). It checks the outcome, chunks left on a disk, but plays the
host by hand, and is of package chunkstore, whose insides it uses, so it can't live in internal/node. It is in
internal/chunkstore/sweep_stuck_test.go, now with the client's `Unfound` and also asserting that volume 1 is not called swept. For the host's own code
I added TestStoppedGroupsHoldUpNoOtherChunkOfASweep (internal/node): two of four disks down, a third node rebooted meanwhile. With the old waiting
(the purger's plant `waitsAlways`) 93 of 131 chunks of healthy groups stay; now none.

**Fix.** The sweep leaves a chunk and goes on. The waits (patience, silent groups, probes, one group tried at a time) are purgeblock2-d's, moved into
`punchWaits` in purgewait.go and used by both hosts.

**Must hold**
- *Never gone with a chunk left:* a pass that found a chunk never reports (test, with the plant `leftIsGone`; run).
- *A late punch harms nothing:* volume IDs come from a counter that a restore only raises (metastore-keys.md, meta/restore.go: read). In a listed volume no write is ordered (read).
- **One harm found and closed (run):** a metadata restore brings a volume back while a paused node still sweeps it by its old table. Giving up
  its 16 punches let it send 16 more, and TestARestoredVolumeKeepsItsChunksWhicheverNodesStoodStill lost 16 of 112 chunks. A punch is now given up only
  once the control plane answered twice since it was sent.
- *A decision to look at:* what a restore can't save was "at most 16 chunks a disk for each volume". It is now 16 more for each
  placement group that had stopped answering before the nodes stopped. I changed safe-operations.md and the operator's backup.md to say so.
- *A restart in between:* in the node test.

## 2. #503: the mount's fault, and beside it one of the run's

**The mount holds a healthy file's calls behind a sick one's.** At heldDraw(6), seed 7: an fsync of inode 6 (PG 5, active) and a read of inode 2 (PG 7,
active; it flushes the handle's page first) each wait for one chunk write. Both writes sit in `Client.queued`, never sent. The mount's client took request 6151; its oldest
unanswered one is 2055, a write of inode 5 on PG 6, stopped by the held-down disk. 6151 - 2055 = 4,096, `RequestWindow` (`Client.pump`, internal/chunkstore/client.go).
It is #430's stall in the mount: **one write that waits stops every write, and so every fsync and close, of its mount after 4,096 later ones**, on all files and
all placement groups, until that group serves again. 4,096 fsyncs are seconds of a busy database.

Evidence (all run). Seeds 0 to 23, nodes 5 and 6: with the run's half fixed, 4 of 48 fail (node 6, seeds 7, 9, 10, 19), each exactly 4,096 past. With `RequestWindow` at 1<<20 in a scratch build all four pass.

**The run's half.** At node 6, seed 11 a group served again 0.11 s before the 20 s limit, and the run called its process hung. Each process now has 20 s from when its own
file's group last stood still for a held-down disk. The three existing plants (no refill, no recovery, another group stops) still fail the run, and so do the four draws above: the mount's fault is not excused.

**Test for the mount's fault.** Fails on the base: "4096 of 4196 writes to a healthy placement group completed beside one that waits". Not committed, as it would stop the gate.

```go
// A mount writes to two files. The placement group of the first has no primary, as its disks are held down, so its
// write waits. Every write to the second, whose group is healthy, is answered as it is sent, and completes.
func TestAWriteThatWaitsHoldsUpNoOtherPlacementGroupsWrites(t *testing.T) {
	tbl := rtable(2, 2)
	for i := range tbl.Pools[0].PGs[0].Members {
		tbl.Pools[0].PGs[0].Members[i].Mark = MarkDown
	}
	h := newTClient(t, tbl)
	chunk := func(pg uint32) uint64 {
		return uint64(chunkIn(core.PGID{Pool: testPool, Index: pg}, 2, 0).Index) * core.ChunkSize
	}
	h.write(1, chunk(0), []byte("stuck"))
	const writes = RequestWindow + 100
	for i := range writes {
		h.write(uint64(i+2), chunk(1), []byte("x"))
		_, as := h.updates()
		for _, a := range as {
			h.answer(a, Response{Kind: KindReply, Version: MakeVersion(1, 1)})
		}
	}
	if n := len(h.done); n != writes {
		t.Fatalf("%d of %d writes to a healthy placement group completed beside one that waits", n, writes)
	}
}
```

**Proposal (read and reasoned, not built).** Not small: it changes what keeps a resent write from being applied twice, so I did not write it.
1. A write names as `Oldest` the lowest unanswered ID *of its own placement group*, and the window counts from that. The disks already keep the
   watermark per group and session (resend.go), and the window is only there to bound one group's entries, so its purpose stays.
2. `Client.pump` skips a queued write whose group's window is full rather than stop at the queue's head.
3. The risk is a split. `Index.trim` raises the watermark in the group's ancestors too, which is right only while `Oldest` is the session's: with one per group it
   would mark the sibling half's unanswered write stale, and a write would be lost while its client is told nothing. So trim must raise the group's own watermark only and leave the
   ancestors' entries to the session's fence. A client and a primary that hold tables from either side of a split must not mix either; I did not check that the split epoch rules it out.
4. The spec seems to allow it: `Trim(d, i)` in models/epoch trims any single write whose client heard its answer, not only a prefix. It needs a run with a split and a
   trim together, and a negative configuration for the ancestors' rule.
5. TestAClientTakesNoIDPastTheWindow asserts today's stall (`n != RequestWindow`) and changes with it. A second stuck group, and 4,096 to the *same* group, still wait, which is right.

Rejected: a new ID for the write that waits (its old copy may be ordered, and the bytes would then land twice, over a newer write); a wider window (the stall comes later, and a chunk's entries must
fit its recovery frame); a client for each group (one session incarnation may have only one).

## Checks, on the final tip unless said

First fresh seed of every run: 907470574.

| Check | Result |
| --- | --- |
| scripts/lint.sh, MODEL_GATE_BASE at cloud/base-stack2-b | passes, 1 min 54 s; the vulnerability check ran |
| All tests of internal/node | pass, 650 s, on the tip but for the last change of internal/ops (where the item points); its new tests ran again after it |
| All tests of the 14 other packages that import chunkstore, node or ops | 13 pass (chunkstore 1,833 s, fsclient 1,049 s, cmd/rock-solid 428 s). internal/ops failed on my own `sweep_stalled`, which pointed at a disk that its page calls healthy. It points at the placement group now, internal/ops passes whole, and so do cmd/rock-solid's status, explain, facts and docs tests |
| TestNoChunkOfADeletedVolumeOutlivesItsSweep, TestADiskLostMidCopyLeavesNoChunkOfADeletedVolume, 300 fresh seeds each | pass |
| TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles, 200 | pass |
| TestTheSwarmRunKeepsItsInvariants, 150 | pass |
| TestStatusTellsTheTruthAcrossFaults, TestMountsWriteBackUnderTheLeadersGrants, 100 each | pass (all seeds: 1,368 s, 3 at once) |
| Purge conformance (no model touched, but the purger's waits moved): seeds 0 to 39, 10 fresh, the scripted traces | fresh and scripted pass; 4 traces of 0 to 39 are rejected, none by my commits, below |
| scripts/fault-cost.sh; scripts/pathcost.sh --check voldel purge | pass |

**purge-truncate traces rejected**, replay `RUN=TestConformPurgeTruncate FIRST=<seed> COUNT=1 scripts/conform.sh`:
- 35 and 39 are rejected on cloud/base-stack2-b itself.
- 12 and 22 pass there and are rejected with only the eight picked commits on it.
- All four pass on cloud/purgeblock2-d on its older base. So look at them where purgeblock2 meets this base; cloud/purgeblock2-scan13 changes that check, and I did not run it.

## Meeting points
- cloud/purgeblock2-d: purge.go and purgewait.go (the waits moved into `punchWaits`), drainwait.go (`leftWhy` split out of `purgeLeft`). New commits there would need a hand.
- cloud/untoldloss4-h: one textual conflict in internal/node/swarm_jobs_test.go (a field added to `swarmProc`). Not its losses.
- cloud/roomlean: no file of mine conflicts.

## Left
- The mount's fault of #503: the proposal above. The issue stays open, and the commit does not say "Fixes".
- `status` names one stuck volume a disk, the longest waiting.
