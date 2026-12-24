# Review of cloud/base-purgeblock (#418), tip f5627a656

## Verdicts

| Commit | Verdict |
|---|---|
| 584f071e8 models/purge: a purger leaves a file | LAND |
| 8c0e966de A chunk that can't be freed holds up only its own file's clean-up | **FIX** (finding 1; findings 2 to 6 are minor) |
| 9b7087bff conform: a purger that leaves a file | LAND |
| 267eafe87 docs: volume deletion | LAND |
| 76a38e500 models/purge: left though its punch landed | LAND |
| 17e14876f conform: an open of a fenced mount | LAND |
| f5627a656 docs: the alert rules | LAND |

I found no way for a late punch to free a later write. The branch no longer merges into main of 24 December (924065b8c)
by itself: `docs/design/sessions.md` conflicts. Nothing here was run on that merge.

## Blocking

**1. Past 4,096 stuck files, a long file that could be freed never is, nor is what lies behind it.**
`internal/meta/purger.go:620` and `:547`. Run: `TestReviewALongEntryBehindAStuckOneNotRememberedIsPurged` fails.

- The purger remembers the first 4,096 files it left (`purgeLeft`) and tries any other on every pass. A run stops before a
  long file (more than 256 chunks, 1 GiB). If the read held the end of the list, the next read starts at the next slot, not
  at the long file. The next pass meets the same stuck file first and stops at the same place.
- So during an outage with that many stuck files, a big file whose disks all serve keeps its space, and a write that
  extends it hangs: what #418 is about. `status` names an older stuck file, not this one.
- The purger never idles meanwhile. A call, made for each metadata message, takes 0.58 ms on average instead of 0.006 ms
  (`TestReviewACallOfAStarvedPurger`).
- `docs/design/stuck-purges.md:13` says such a file "is only tried more often", and the spec assumes that each entry gets its
  turn (`FairTurnsSpec`), which the code does not give here.
- Fix, tried: go on from where the run stopped. At `:547`,
  `case len(read) > 0 && (sv.scan.More || !bytes.Equal(read, sv.scan.KVs[len(sv.scan.KVs)-1].Key)):`.
  The test then passes, and a call takes 0.006 ms. So do the branch's own purger tests.
- It needs an outage and over 4,096 stuck files in one metadata group. It loses no data. On main the same outage stops every file.

## Minor

**2. The alert blames disks that are all there.** `internal/ops/drainwait.go:187`. Run:
`TestReviewAFileLeftOnAnActivePGIsNotBlamedOnItsDisks` fails. With every disk up and the PG healthy, `status` says "PG 1.0
does not serve; bring its disks back". A PG that is only slow gives this. The drain's text already tells the cases apart
(`drainPG`); do the same here. The rule's action (`rules.go:94`) and `troubleshoot.md:152` need the same case.

**3. "Give it up" gives up more than the chunk named.** `drainwait.go:185`. Read only. `pg give-up` reverts every unfound chunk of
the PG, those of live files too. For a deleted file nobody needs, that can cost other files their last writes. Say so in the
status text and in `troubleshoot.md:152`; the page it links to does.

**4. A slow group is waited for longer from then on.** `internal/node/purgewait.go:86`. Run:
`TestReviewAGroupThatServesAgainIsWaitedForASecondAgain` fails. The wait doubles and no answer brings it down; only an outage
of over 32 s halves it. After stalls of 2 s it stays at 4 s until the leader changes, and can reach 32 s. When that group
later goes silent, the other files wait that long, not a second. Fix: reset it after a punch answered within a second.

**5. "A fifth of the purger's time at most" holds for one slow group only.** `purgewait.go:18` and `stuck-purges.md:10`. Run:
`TestReviewGroupsThatAnswerReadsAndNoPunchLeaveThePurgerTime` fails: six groups that answer reads and no punch take 78%. Bound
the sum, or correct the text.

**6. A punch answered with an error still holds up its run.** `internal/node/purge.go:174`. Run, on the purger alone:
`TestReviewAPunchAnsweredWithAnErrorHoldsUpOnlyItsFile` fails. Only "unfound" and silence leave a file. "No space" abandons the
run each time, so the files read with it wait too. As on main, and a full disk is soon marked down, so it should be short. Fix:
treat it as unfound is.

**7. Smaller points.**
- Every retry sends up to 16 punches, 15 of them for chunks already freed: 1,470 of 1,568 in 30 s for 100 stuck files of 16
  chunks (`TestReviewWhatStuckEntriesCost`). By reading, each is a logged write on every copy.
- "N files wait so" stops at 4,096, and the time shown starts again with each new leader. By reading.
- That two writes beside both a fence and a crash are not checked is said only in a commit message. Say it in
  `docs/design/freeing-space.md`.

## The questions of the brief

- **A late punch.** Tested with one copy and with two: the primary restarts after the write, is down for
  long after it, or is down as the file is purged, or the purger fails over. The write stays in each
  (`TestReviewAPunchLeftFreesNothingLater`), and is lost when the old punch is not dropped. The purger waits until no punch of
  the file is in flight before it leaves it, so a new punch always names a higher oldest request.
- **Who remembers.** Nobody needs to: the list is in the metastore, and a new leader reads it from the start.
- **Hundreds of stuck files.** Up to 4,096 cost one wait a group and 0.006 ms a call. With 20,000, 15,904 are tried on each pass, in
  23 ms.
- **A write that extends a stuck file.** It looks again every 1 to 10 ms, with no limit. The program sees its write, fsync or close
  hang, not an error. Only lock requests can be interrupted, so a kill does not end the wait. By reading, and as on main.
- **The spec.** No rule accepts more than the code may do, except on purpose: why a file was left is not compared, and in the
  truncate run a punch that was given up and landed has no line. Both are in `protocol-models.md`.
- **Two writes beside a fence and a crash.** TLC ran two hours on `ci-skip-mark` with one fence added: no violation in 60.9 million
  states, every order of up to 41 steps, but it did not end (the smaller configurations end at 49 to 56 steps). So I know of no real
  order it hides and can't rule one out. Random simulation says little here: it did not find a planted late punch either.
- **The split documents.** No text lost, the links work, the index lists them.

## New rules taken out, one at a time

The branch's tests catch most. These they missed; the first four are caught by tests here:

| Rule taken out | Test |
|---|---|
| Progress stops at the first unfreed chunk (else its space is lost for good) | `TestReviewProgressStopsAtTheFirst...` (two) |
| A read of waiting files goes on past them | `TestReviewAnEntryAddedBehindWaitingOnesIsPurged` |
| No Txn for an empty run | `TestReviewARunOfOneLeftEntryProposesNoTxn` |
| The probe of a silent group | `TestReviewAFileLeftIsTriedAgainOnTheTableThatServesIt` |
| `PurgeAgain` and `newTable` on a new table; the check for `min_live`; 64 turns a call; the halved wait; `saw`; `Files` in `Pending` | none: another rule covers each, or only the time changes |

## Checks

4 CPUs, 15 GB. Several ran side by side, so the times are high.

1. **Lint: PASSED**, 140 s. With the tests of this review, against 099475670: PASSED, 318 s.
2. **Whole packages: PASSED.** internal/node 575 s, internal/chunkstore 1,682 s, internal/fsclient 1,478 s, the other 23 packages 1,861 s.
3. **models/purge: PASSED**, 74 of 75 configurations, the 12 with skip in their name first, 2,049 s. ci-fence, ci-list,
   ci-settle-cut and ci-runs hit 1,200 s while other checks ran, and passed when run again: 1,361, 1,112, 1,269 and 837 s.
   **ci-hole was not finished**: it was cut off twice, the second time after 330 s, with no violation. Run it before landing.
4. **Conformance: PASSED.** Scripts and seeds 0 to 39: 174 traces, 1,339 s. Plants: 18 of 18 caught, 856 s.
5. **Costs and seeds.** Fault cost PASSED, 182 s (`node-reboot` was measured again over 72 seeds, then within margin). Path cost
   PASSED, 18 s. 300 seeds each, from 0:
   - PASSED: the purge run of internal/node, 323 s; the two purge runs of internal/meta, 119 s; the truncate run, 1,054 s, closing
     silently, 1,153 s, and recreating files, 969 s.
   - **FAILED, on main (099475670) too:** `TestTheTruncateRunKeepsItsInvariantsWithXattrsAndLinks` at seed 45, with the same
     message on both: a file holds size 23976 after a write to 27512 was synced. The other 299 seeds pass. It is not this branch's, but it reads
     like a lost write and is not the known failure you named.
6. **Each commit builds: PASSED**, all seven, 8 to 41 s.

## Not checked

- govulncheck: its host is blocked here.
- A seeded "drain run" of internal/node: I found none. The truncate runs have drains.
- The kernel's side of an interrupted write, and any real cluster.
- models/purge/ci-hole.cfg to its end, and the deep configurations.
