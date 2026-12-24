READY: clientfix8, the fixes of what review-client8 found in #477, #478 and #504, on cloud/base-delete7-c. The one conformance failure is recall-truncate-19-2, which the brief names.

No mailbox note was found, at any look. The branch is the change's five commits with the fixes folded in, plus two new ones: the create's rule (finding 3) and the purge trace tool with its two scripts.

# Per finding

| | Done | Held by |
| --- | --- | --- |
| 1 | As tried: a SETATTR lets go of the file once its second read is sent. Folded into the #478 commit, with a second fix below | `TestADrainIsAnsweredWhileAChmodIsHeldInALapse`, `TestAChangeIsAnsweredWholeThoughTheFileIsClosedMeanwhile` |
| 2 | A node knows when all its uncommitted writes are ones a predecessor gave as `Lost` (`node.heard`); `commitLost` then ends the claim and tells nobody again. Folded into the #504 commit | `TestAHandleHearsOnceOfALossThroughRestarts` (6 orders of writes, fsyncs, restarts and the freeing; 3 have a second loss that must be told), `TestAToldLossOfAFreedFileIsNotCounted` |
| 3 | Half, as a commit of its own: no timeout when a later request already waits for the new file's attributes. The other half costs, see below | `TestACallThatMadeItsFileHidesNoCloseFromALaterOpen` (create and mknod); the review's test passes as well |
| 4 | A sentence in `guarantees.md`, at the item on `sendfile`, `splice` and `mmap` | none, read only |
| Section 4 | `drainInGrace`, `noDrain` and `clear(m.drains)` taken as one commit, unchanged | purge traces and plants |
| Trace script | Not taken: both shapes are still refused on base-wait14, see below | |
| `Model: none` | #504's line names the tests that hold its two rules. #478's names its own as well | lint's model gate |

Each new test fails with its rule taken out (run, one mutation at a time).

**What the lock still guarded for a plain SETATTR: that the mount remembers the file.** With the fix as tried alone, a chmod can answer mode 0, size 0 and 0 links, which the kernel takes for a broken inode (EIO). It takes a daemon restart, then a fence, the
close of a handle from before both while the chmod reads again, and that read failing: a successor never counted the kernel's lookups, so the close makes it forget the file. A LINK, which never held the lock, had this in the change as reviewed (run). `tookShown` now puts back the
attributes the call's own change left. I found nothing else it guarded: attributes older than a change of the node's own that lands meanwhile are refused by `took` (read).

**Finding 3, the half not done.** A LOOKUP that is on its way but has not read its name may name any file. Counting it, as `landedEntry` does, takes the timeout from every create and mknod answered while any other program looks up any path, so the next stat of
the new file is a round trip: the cost the brief says to stop at. So a LOOKUP whose entry read is still out as the CREATE is answered can lose its fresh size for up to 1 s, as before. A way that should cost an unraced create nothing (read, not
built): when a LOOKUP finds a file whose CREATE this mount answered after the LOOKUP was sent, invalidate the file's attributes in the kernel before answering it. `attribute-answers.md` says what is open.

**A sibling of finding 1, not fixed** (run). A CREATE of a file already there, with O_TRUNC or without, held in a lapse, also keeps the owner's drain unanswered until the lease runs; base-delete7-c answers both the CREATE and the drain. It needs the lock so that no
release closes the open it registered. A fix would let go of the lock while it is parked, then take it again and register again. That touches when an open is registered, so I left it to you. The harm is the same as finding 1's: freed space waits for the lapse to end.

# The two truncate shapes

Both are refused on cloud/base-wait14 (8eff800d9) and on cloud/growpast-wait14 (07cac7792), each at its last line, so no test was added. growpast's reports and commits are about a settle and a refused truncate and name neither shape. The code is right in both; the check lacks two steps:

- **Same size** (node 2 has uncommitted writes past the size node 1's truncate just set, and truncates to that size). `TruncateLands` takes a cut only for `a.s < size`; for `a.s = size` it wants the writes committed first, which the pending purge forbids. With `s <= size` in `TruncateTo` and
  `a.s <= size /\ a.s < a.c` in `TruncateLands` the trace passes (run, on that script alone; no model run was made of it).
- **Stale claim** (node 2 wrote below its size while the commit of that size was in flight, node 1 cuts, node 2 cuts further). The code still claims the whole size, 6 regions, and compares that. In the spec `CommitAnswer` leaves only the later write, so `DSize(n)` is 4. The same trace with 4 as the
  size compared passes (run). `CommitAnswer` needs to leave `dr.cl` at the committed size while a later write is outstanding, as 9d5076bef does for a truncate.

Once those steps are in, `TestReviewTruncatesTheRecallTraceCheckHasNoStepFor` can go into `TestConformScriptedRecall` as it is.

# Where it meets other branches

base-wait14 stands on the old base-client8. Its 40 commits after that rebase onto this branch with one conflict (run), in `commitLost` (`internal/fsclient/losses.go`), at 455a5b1a2. Its order with this rule:

```go
	n := m.nodes[o.req.NodeID]
	if n == nil || !n.wrote || !n.heard {
		if n != nil && n.wrote {
			m.unheard(o.req.NodeID, errno)
		}
		m.tellLoss(o, errno)
		m.tellNow()
	}
	if n != nil {
		lower(n, o.req.NodeID, 0, out)
		...
```

With that the tests of losses, buffers and this change pass there (run). When the successor starts to take kept writes back as its own, it must clear `node.heard` for them, or their loss would go untold.

# Checks

On the code of this tip (03161dc88; only this report comes after it), 4 CPUs, 3 or 4 at once. First fresh seed: 731905497 for the traces, 731915497 for the runs.

| Check | Result |
| --- | --- |
| `internal/fsclient`, `node` whole | pass: 1,843 s, 1,036 s |
| `internal/meta`, `internal/trace` and `tools/` | pass, 188 s |
| `internal/frontend/fuse`, `cmd/rock-solid` whole | pass, 369 s |
| `fuse-review.sh kernel` | pass, 525 s, 78 tests, none skipped |
| 1,000 fresh seeds of the mounts, lapse, truncate and adoption runs | pass |
| 300 fresh seeds of each other seeded run of `internal/fsclient` (22, the variants of those four too), 100 of four of `internal/node` that mount | pass; 11,000 seeds in all |
| Recall traces, seeds 0 to 39 and 10 fresh | 397 of 398 pass. recall-truncate-19-2 finds no step for line 169, as the brief expects. recall-mixed-30 took 515 s, -35-2 496 s, under `TLC_SECONDS=1200` |
| Purge traces, seeds 0 to 39 and 10 fresh, and the scripted ones | 211 of 211 pass, drainInGrace and noDrain too |
| `conform.sh plants purge`, `plants recall` | every plant caught |
| `fault-cost.sh`, `pathcost.sh --check recall` | pass: 101 s, 7 s |
| `lint.sh`, `MODEL_GATE_BASE` at origin/cloud/base-delete7-c, `pool_room_test.go` formatted in the tree only | every check passes, 158 s |

Lint failed twice before that in `rwx-bench.py --selftest`: I had started it under `nohup`, and that test needs SIGHUP not ignored. Nothing of the change.

# Not done

- The variants of the mounts, truncate and adoption runs had 300 seeds each, not 1,000: I read the brief's 1,000 as the four runs by name, and more would have taken about 3 hours.
- Findings 3 and 4 were not tried on a real kernel, beyond the kernel tests above. No TLC configuration ran, as no spec but the trace check's differs from the base.
- The base's gofmt failure in `internal/chunkstore/pool_room_test.go` still stops a gate of anything on it, unless the base's own branch has it fixed.
