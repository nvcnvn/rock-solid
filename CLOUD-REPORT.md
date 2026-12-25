DO NOT LAND: the gate would refuse it. `TestEveryFreedChunkIsInAStoppedDisksList` passes on the base and fails here, as its five fixed seeds no longer show anything. The rules of #522 are sound; a change of that test's seeds is all that is missing.

# Review of cloud/base-batch1225y-2's last two commits (#522)

I found no way to log a list behind a write, to acknowledge one that is not durable, or to lose one a member needs in a state the control plane can reach.
No note was in the mailbox.

## Findings

| | What | Where | Shown by | Against main |
| --- | --- | --- | --- | --- |
| **BLOCKING** | The fixed seeds 1 to 5 of a test read no freed chunk any more, so it fails: "0 chunks read zeros and 40 data: the runs prove nothing" | `internal/chunkstore/heldchunks_run_test.go:178` | Run, every time: `go test ./internal/chunkstore -run '^TestEveryFreedChunkIsInAStoppedDisksList$'`; passes at 23df85e4c | Worse, in the test alone. Over seeds 1 to 60, 33 show freed chunks here and 35 on the base, and none is missing from a list on either. Only seeds 2 and 6 changed. Seeds 7 and 8 show them on both, so 8 seeds in place of 5 would do |
| FOLLOW-UP | An ask first heard late, from the loop the primary's disk had before its restart, becomes "the newest heard". The live peering's asks and lists are then ignored without an answer, and the PG stays inactive until its next interval | `replica_heard.go:32`, `replica_peer.go:189` and `:527` | Run, handing disk 2 the messages: `TestReviewALateAskFromThePrimarysFormerLoopStopsNoPeering` fails; passes with `olderList` planted, which is main's behaviour | Worse, but it stops the PG and loses nothing. It needs three things at once: a restart onto an older table, which the control plane's leader does not send; another loop for the disk; and an ask that outlived its process |
| NIT | `heard` keeps an entry for each interval newer than the member's table, and drops them only when it adopts a table | `replica_heard.go:36`, `:63` | Run: `TestReviewWhatAMemberHeardStaysSmallWhileItsTableStandsStill` fails with 1,000 entries after 1,000 intervals | New, small: some tens of bytes for each PG and interval. The newest interval of each PG would do |

For the FOLLOW-UP, two ways out (neither tried): note only asks that come from the PG's primary as the member's table and addresses name it, or have a member that ignores the live primary's list ask for the next interval.

**The base, not this change, and it needs a look before it lands.** Three tests fail here, at 23df85e4c and at 88a357763, "a drive is formatted only if its first 64 MiB read
as zeros", the first commit over main, and pass on main (e90a94864). The first two are in the per-commit run, so they would fail a gate too:
- `TestTheTruncateRunKeepsItsInvariants` (`truncrun_test.go:602`): 14 buffered flushes refused, 30 wanted.
- `TestReviewDumpsCutLineReachesAFailureDump` (`review_cut_test.go:36`): none of 6 failure dumps names the cut pass. I did not look for the cause.
- `TestRotAmongFaultsIsRepairedOrTrulyLost`, on fresh seeds: a store stops with "disk holds no valid superblock but is not blank", where its invariant says it must not. Three seeds, each run on all four commits:
  `go test ./internal/chunkstore -run '^TestRotAmongFaultsIsRepairedOrTrulyLost$' -seed 724692809 -seeds.first=724692252`, and the same with 724692855 and 724692810, and with 724693023 and 724692856. I did not look into whether the store or the invariant is wrong: if the store, a drive whose format a crash cut short stays refused until an operator zeros it.

## The seven questions

1. **Only acknowledged:** holds. Run, in `replica_heard_review_test.go`: copies of a list under way are logged once and acknowledged after the log has it; the copy of a failed one is logged again; after a rebuild in place, a copy of a logged list and of one under way are both refused, and the member asks for the next interval; a newer peering's empty list is logged, and a copy of the older one is not answered.
2. **Refused though the only one:** just the FOLLOW-UP. A primary restarted twice on an older table activates 4.003 s after the second restart, with the rule and without it: the restart wait of about 4 s the design names (run). An ask is noted before it waits for a table (read). An ID used by two runs of a primary could stop a PG or have a list acknowledged that was not logged, but it takes the same 23 random bits, the same count and an older table (read, `replica.go:392`).
3. **The three others need no new rule** (read). `q.local`: a PG activates only once its own list is acknowledged, and that list is not sent again after; a rebuild has the PG ask for a new interval. A give-up's drop names its interval, and both the drop and its replay skip a chunk that holds anything later. A former member is sent no list.
4. **`heard`:** within an interval it grows by one ID for each new peering, not for a retry, so hours of peering add nothing (read). A table that stands still: the NIT.
5. **Order:** holds for one address. A named connection ends the one before it, with what was read and not decoded; frames held for room go out in order; device messages take no mailbox between loops (read). `internal/driver/tcp` and `models.sh ci connect` pass (run). Between two addresses there is no order: the FOLLOW-UP.
6. **Upgrade:** no message changed, and either release works with the other (read). A member on the older release still logs a waiting copy, so #522 is cured only once every member runs this one. Worth a line in the release notes.
7. **The model:** `BeforeWrites` says what the code promises. It leaves out that an ask can come late from another address. I added that step to a scratch copy: all three invariants still hold (1,751,935 states, 58 s), because a list exists only if the member had heard its ask. The model checks no progress, so it cannot show the FOLLOW-UP. It also logs a list in one step; the code matches as a member answers no peering while a list is on its way to the log (`store_peer.go:39`, read).

## Checks, on 8666aa4e3

| Check | Result | Time |
| --- | --- | --- |
| `scripts/models.sh ci peerpages` | pass, all ten negatives break what they name | 79 s |
| Epoch conformance, scripted and the sweep seeds | pass | 876 s |
| The same, primary changes and resends, seeds 0 to 39 | pass | 836 s |
| The same, 20 fresh seeds from 146029013 | pass | 420 s |
| `internal/chunkstore` whole | **1 failure, the BLOCKING one** | 1,837 s |
| `internal/fsclient` whole | **2 failures, both the base's** | 968 s |
| `internal/node`, `internal/meta`, `internal/loop` whole | pass | 620, 104, 12 s |
| 1,000 fresh seeds from 724692252 of each of 18 chunkstore runs with restarts, splits, lost records or primary changes | 18,000 seeds pass | about 2 h |
| `TestRotAmongFaultsIsRepairedOrTrulyLost`, the same seeds | **3 seeds fail, all the base's** | 336 s |
| `internal/ops`, `cmd/rock-solid`, `driver/uring`, `frontend/fuse`, `storetest`, `looptest` whole | pass | about 6 min |
| `scripts/pathcost.sh --check epoch`; peerpages has no path cost | pass | 4 s |
| `scripts/fault-cost.sh` | pass, nothing lost | |
| `scripts/lint.sh`, base at 23df85e4c | pass | 318 s |

## Not checked

- `deep` of peerpages, the conformance plants, the `posix` suites, and a cluster of two releases.

This branch adds only `internal/chunkstore/replica_heard_review_test.go`: five tests that pass and the two that fail as above. Do not land it as it is.
