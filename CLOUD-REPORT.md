READY: verdict LAND. Nothing BLOCKING was found; finding 1 should be the next fix, and three sentences the change adds should be corrected.

# Review: writes leave room in a storage loop's pool (#362)

Reviewed: `eacc0767f` and `c36fcc183` on `cloud/base-roomlean`. Base below: `a85beaa8a`. Mailbox: looked four times, no note.
This branch adds tests alone. **Two of them fail on purpose** (findings 1 and 2), so do not land it as it is.

**Why LAND.** With the limits, writes that would fill every pool go on, also of mixed sizes, beside a slow member and beside a recovery. In the
recovery mixture every one of 111 writers was answered in the last 5 s; with the limits off, which is main's rule, 68 were not. No wait for ever was found. Both
failing tests fail on the base too.

## Findings

**1. MINOR for this landing, as the base has it too, but the one to fix next. Run. A well member fails a copy when reads hold its pool, and the PG's
interval ends.** `internal/chunkstore/store.go:1099` (`writeItems`), `internal/core/event.go:97`.
- A write longer than a log record is cut into buffers of its own before the one it came in is freed. So a 4 MiB copy, already taken in, needs 4 MiB
  more. `UseStored` skips the limits, but the pool can still be empty. The member then refuses the version, and the primary asks for a new interval.
- Repro: `TestReadsBesideLongWritesEndNoInterval`, 13 writers of 4 MiB a disk. An interval ends after 9 to 268 ms of simulated time in all four cases: 16 or 64 readers of
  128 KiB, 8 of 1 MiB, 4 of 4 MiB. On the base: 166 to 235 ms. With no readers none ended in 1.5 s. Writes of 1 MiB beside 64 readers did it too, writes of 128 KiB did not.
- What a user sees: writes to that PG are refused and sent again until the next interval. No acknowledged write is lost by it.
- Suggested fix, tried: cut from the end, shrinking the buffer it came in after each piece, so that only one piece (248 KiB) is needed beside it.
  The test then passes, and so do 30 seeds each of four seeded tests. In a scripted case of two disks that owe each other copies, answers in 2 s rose from 3 to 6 to 91 to 94.

```go
at := len(o.items)
for b := first; b <= last; b += s.maxWrite {
	o.items = append(o.items, item{entry: disklog.WriteEntry(pool, c, o.version, b, min(s.maxWrite, last-b+1)), buf: core.NoBuf})
}
for k := len(o.items) - 1; k > at; k-- {
	e := &o.items[k].entry
	buf, err := ctx.Pool.AllocFor(int(e.Count)*core.BlockSize, core.UseStored)
	if err != nil {
		return err
	}
	off := int(e.First-first) * core.BlockSize
	copy(ctx.Pool.Bytes(buf), ctx.Pool.Bytes(o.req.Buf)[off:])
	o.items[k].buf = buf
	ctx.Pool.Shrink(o.req.Buf, off)
}
o.items[at].buf, o.req.Buf = o.req.Buf, core.NoBuf
```

**2. MINOR, on the base too. Run. A primary reports one version less than it holds whole.** `internal/chunkstore/store_peer.go:94` (`gatedHeld`).
- A refused write stays in the chunk's list behind an earlier one. The next write takes its number and is logged everywhere, but the refused one's error stops the count before it.
- Repro: `TestAWriteThatTakesARefusedOnesNumberIsWholeAtItsPrimary`: disk 1 reports 1.1, disk 2 reports 1.2.
- By reading, no acknowledged write is at risk: the later write is answered only once the earlier one is, and then the refused one is gone. Peering may copy a chunk for nothing.
- Suggested fix, tried: skip `o.unsent` there as `o.dropped` is. The test passes.

**3. MINOR, read, wording.** Three sentences promise more than the code does:
- `internal/core/event.go:97`, "is never refused": it is, when the pool is empty (finding 1).
- `docs/operator/concepts/performance.md:33`, "so that reads always find memory": writes no longer take it, but reads can take it from each other. With 4 readers of
  4 MiB a disk, 78 of 218 reads were refused (run). Better: "so that writes never take all the memory reads need".
- The same line and `docs/design/modularity.md:208`, "at most 24 MiB of writes at a disk at a time": true of writes under way. A write that waits in the store has no second
  buffer yet and counts once, so by the arithmetic 11 waiting writes of 4 MiB (44 MiB) get in, and nearly 48 MiB of small ones.

**4. MINOR, run. A write can still be refused after its data crossed the network.** `store.go:1143`. The room for the second buffer is checked on arrival but not kept. A write that waited in the
store may find it gone: 6 such refusals in the recovery run. The client sends it again. By reading, on a nearly full disk the
refused write has also paid its tokens (`admission.go`, `admitWrite`).

**5. MINOR, read. A new message kind that carries a write gets `UseAny`, and no test notices.** `internal/chunkstore/admission.go:168`. The tests pin only the two kinds there are. Suggested: a test that lists every `Kind` with its use.
Uncounted today and harmless: a punch's merged edges (at most 8 KiB), and recovery images, which have their reserve.

**6. MINOR, read. No run of `internal/node` sets the limits** (`nodes_run_test.go:153`). I set them by hand, at 8 MiB for writes: only the write-back run reached them, and its 100 seeds passed.

**7. Not this change's. Run. The seed test of #98 is hollow**, on the base as well: `TestAWriteFailedBeforeItIsOrderedGivesBackItsNumber` passes with its bug planted. `TestReplicatedWritesSurviveFaults` catches that plant on the first seed tried.

## The brief's questions

1. **Waits for ever:** none found. Tried: sizes of 4 KiB to 4 MiB mixed, 30 to 60 MiB a disk; a member 10 and 20 times slower; a member down and recovered; pools split into pieces by reads. Long
   writes can wait: the slowest took 5.2 s beside the recovery and 7.2 s with a disk 20 times slower. A copy needs 4 MiB in one piece, and the limits count bytes, not pieces; I could not make that last.
   **The smallest pool:** 64 MiB. It is a constant (`cmd/rock-solid/loops_linux.go:21`), not a setting.
2. **The account:** right. `TestTheWritesAccountMatchesAPlainModel` compares it with a plain model over every use, shrink, keep, release, free, quarantine and the reserve: 3,000 seeds. A frame cut off in the
   middle gives its room back (`TestAWriteCutOffInTheMiddleGivesItsRoomBack`). A replaced connection goes through the same `drop` (read).
3. **Places that take a buffer:** findings 1 and 5.
4. **The second commit:** sound. The client can send the same write again while the first is in the list. The first was neither logged nor sent and its items have failed, so it is never applied, and
   the client had no answer that promised an order. The next write of the chunk takes the number. No member can hold it for the first one. In `models/epoch`, `Order` numbers, logs and sends in one step, so a write refused before it is no step: the `Model: none` line is right (read, no TLC run).
5. **Cost:** below.
6. **The operator's numbers:** 24 MiB is (64 - 16) / 2; see finding 3. 1.3 to 1.5 s: I measured 1,340, 1,379 and 1,469 ms. "35 to 50 MiB waiting" is 35, 50 and 52 in the test.

## The change's own tests, each with a line changed

| Line changed | Caught by |
| --- | --- |
| No limit at all | both pool tests, all three TCP room tests, the device loop's, the full-pools and the #362 measure |
| A client's write asks once its length | `TestAllocForLeaves...`, the full-pools test |
| `free` keeps the count | `TestAWritesBufferCounts...`, the slow-disk, recovery-chunk, reads-in-flight and full-pools tests |
| `Shrink` keeps the count | `TestAWritesBufferCounts...` |
| The limit counts free bytes | `TestAllocForLeaves...`, `TestReadsInFlightKeepNoWriteWaiting` |
| Copies as clients' writes; copies as anything | the device loop's and the full-pools test, both times |
| The gap between the limits below 4 MiB; no loop has limits | the device loop's test, both times |
| No frames in place; batches not counted | `TestCopiesToAMember...`, both times |
| Cut-up buffers not counted | the full-pools test, the #362 measure |
| The members' buffer not counted | the full-pools test |
| A refusal allocates | `TestAskingForWhatIsKept...` |
| The second commit taken out | `TestAWriteWithNoBuffer...` |
| No table asked for | `TestAWriteFromANewMount...`, its session case; its placement case was not seen to fail |
| `reset` forgets the use | none of the change's; only this branch's. Harmless today, as the connection ends with it |
| The number not given back | none of the change's; the fault run does (finding 7) |

## Checks

| Check | Result | Time |
| --- | --- | --- |
| 100 fresh seeds, first 49091863, of the 7 tests of `internal/chunkstore` that draw a small room (`drawRoom`) | PASSED, 700 | 648 s |
| `TestMountsWriteBackUnderTheLeadersGrants` with limits set by hand, 100 seeds, first 16402303 | PASSED | about 10 min |
| `scripts/pathcost.sh --check epoch`, `scripts/fault-cost.sh`, on the reviewed tip | PASSED | 10 s, 133 s |
| Benchmarks of the write path, base and tip | 0 allocations in both; no difference in time beyond the noise of a busy machine | |
| `scripts/lint.sh` on this branch's tests, base `cloud/base-roomlean` | PASSED | 158 s |

The 7: `TestReplicatedWritesSurviveFaults`, `...OnASmallMemberDisk`, `...InTwoPools`, `TestReplayBuildsScenario`, `TestNoPGServesReadsFromTwoPrimaries`, `TestNoFencedSessionsWriteIsApplied`,
`TestChunkClientsWriteAcrossPrimaryChangesAndAFence`.

## Not checked, and limits of the above

- Everything is the simulator's or the TCP driver's stepped tests. No real disk or network, and no node with a real control plane under this load.
- The simulator breaks a link when a pool is truly empty, where the TCP driver holds it for up to 8 s. The mixtures with a slow member, the split pools, the comparison with the limits off and the tries of the fix for finding 1's numbers
  ran with a patch, not pushed, that has the simulator wait there too. The pushed tests run on the simulator as it is.
- The simulated disks hold 1 GiB, so a run under full load lasts only a few seconds before they are full.
- Not run: whole packages, conformance traces (the author's report has both) and the nearly full disk of finding 4.
