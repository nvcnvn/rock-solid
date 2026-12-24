READY

# Review of `keepbuild2` (#497, **A machine from entries** and **Leaving a session**): LAND, on top of `keepfix12`

`cloud/base-keep12-b..cloud/keepbuild2`, without the report commit. Nothing BLOCKING found: no answered write was dropped, cut or misplaced in silence, no loss told that did not happen, no byte of an ended session flushed.
Four MINOR findings, two with a fix I tried. It must not land without `keepfix12`: random runs meet that review's finding 1 here too (below). No mailbox note was there at any look.

**The two bugs of the base can land alone on main, ahead of kept buffers:** 8067916e and 7e8daca4 cherry-pick onto ded3327a without a conflict, and pass there ([below](#the-two-commits-for-main)).

## Findings

### 1. MINOR, run: a loss from an older release's state can go missing at the second successor

`internal/fsclient/adopt.go:95`. Before its first session a mount hands on the handles it was given, as they are. An older release says `Lost` and nothing else. If such a state is written beside a generation, the next successor reads `Lost` with neither `Untold` nor
`Unkept` as "nothing was lost", and the program's fsync answers 0.
- **Not reachable today:** `Mount.Flush` writes no state before the first session (read). **Switched on** could make it so, if the daemon writes a state when it makes the area.
- **Repro:** `TestReviewALossOfAnOlderStateOutlivesTwoSuccessors`, the one test here that fails.
- **Fix, tried:** there, `a.Untold = a.Untold || a.Lost && !g.resumedKept` for each handle. The test passes with it, and so do the 192 tests listed under Mutations.

### 2. MINOR, run, in the base and not in `keepfix12`: a drain whose answer fails leaves a claim with no entry

`internal/fsclient/fsclient.go:749`. The drain cuts the claim from the entry before it answers, and the machine drops its own with the reply. If the reply is an error that lasts, only the entry was cut, and `-kept`'s check goes red.
- **No harm found (read):** the owner refuses that answer for good only once the session is fenced, and what the entry lost is what another node's truncate cut.
- **Repro:** `go test ./internal/fsclient -run '^TestTheTruncateRunKeepsItsInvariantsRecreatingFiles$' -seed 93027064 -kept=true -seeds.first=93027049`. Fails on the base, on this change and on the two joined with `keepfix12`.
- **Fix, tried:** there, where the ask cuts and `o.step == drainAnswer`, `n.written = 0`, then `m.keep(n)`. The seed passes. Not `keep` alone: it would set the claim again after a purge may have run.

### 3. MINOR, run: rules nothing tested

65 changes of one line each, against the 192 fast tests nearby: 49 caught, 16 not.

| Taken out | Now |
| --- | --- |
| a fenced handle does not count as open (`adoptKept`) | a test here |
| `Unkept` with an entry lost nothing (`adopt.go:201`) | a test here |
| an open beside a handle still to be told is direct (`adopt.go:141`) | a test here |
| the log names a loss only if nobody hears of it (`adopt.go:216`) | a test here |
| `Unkept` on a handle being released (`adopt.go:57`): without it that loss is silent | a test here |
| an entry with no handle listed at all is dropped (`Mount.take`) | a test here |
| the state is written once a handle turns `O_DIRECT` | a test here |
| a size read older than a change is read again (`sizeStep`) | open |
| the state written once an undoing ended `Undoes` | open; costs a program one refused truncate |
| `ended` in `adoptKept` (twice), the clone of the handles, `Wrote` from an entry, `!unheld` in `dropKept`, `resumedKept` cleared, a new generation with no entry | another line does the same, or no harm (read) |

### 4. MINOR, read: the volume's usage waits for every size being read

`internal/fsclient/statfs.go:66`. The sum starts only at an instant when no file's size is being read, also a size that a write asked for and the sum does not need. After a restart with thousands of files written at once, `statfs` and every growing write wait for all of
them. It ends, as each file is read once. **Fix:** wait only for the sizes `sum` itself asked for.

## The brief's questions

1. **A write lost in silence:** none, run. The author's scripts crash at every step of writes, flushes, commits and appends. I added truncates (own, three ways), punches, zeroed ranges, allocations, closes, refused flushes and appends of two nodes in turn, each with two
   crashes. The two marks hold: an append fsynced before the crash is not cut by an undoing nobody can name either.
2. **A loss told wrongly or twice:** none. After a refused flush each handle is told once, whichever two steps a daemon dies at. An ended session's bytes are never flushed.
3. **The two bugs of the base:** fixed for every call I tried. Ten kinds of call, each stored and unanswered under two daemons in a row, all answer 0 at the third. **The volume can't pass its size:** 400 seeds of random calls, some three at once, with 3,964 restarts: never
   past it, and no call refused that fits a usage just read.
4. **Old and new states:** 400 random states each way between this change and main's reader, all read alike, those with a generation and all four marks too.
5. **Mutations:** finding 3.
6. **With nothing kept:** the state's bytes are the same. One state write more when a handle first turns `O_DIRECT` and when a direct write first fails. In a volume with a size, one metadata read more per file and restart. A buffered write takes 353 to 514 ns, 340 to 638 ns on the
   base, on a busy machine, with no allocation.

## The two commits for main

On ded3327a both bugs show (run): `ENOSPC` for an overwrite, a shrinking truncate and an fallocate inside the file, and `EIO` for the fsync. With the two commits:

| Check, on main | Result |
| --- | --- |
| `internal/fsclient` whole | passed; the mixed clients' floor holds, so c37575f6 is not needed there |
| 100 seeds from 93027049: the sized run, the adoption run with and without write-back, the resent calls | passed |
| `internal/frontend/fuse`, `cmd/rock-solid` | passed |
| `scripts/lint.sh`, `MODEL_GATE_BASE=origin/main` | passed, 158 s |

Not run there: `internal/node`, and the gate.

## Joined with `keepfix12`: `cloud/review-keepbuild2-b`

The seven commits on `cloud/keepfix12`, my tests, and the author's start of the random runs' wiring. One conflict, `kept_test.go`: take the change's side and rename `syncFirst`. The 192 tests and mine pass there with and without `-kept`, but for finding 1's.

The wiring had the gap its author named, a refusal that a crash swallows. It has two more rules now: a flush refused as its daemon died, or sent by a daemon already replaced, counts as no loss **if an entry holds its bytes**, and the run fails if neither a state nor an entry does.
With that, successors that take their predecessors' buffers pass 250 fresh seeds of the write-back run and of the silent-close run, and 350 of the mixed clients (first 93027049). One of these last, 93027210, first failed on my own rule, which was too strict, and passes since; the seeds before it ran under the stricter one.
The wiring is a start for **The mounts' random runs**, not for landing as it is.

## Checks, on `cloud/keepbuild2`

4 CPUs, side by side, so the times are long. First seed 93027049.

| Check | Result |
| --- | --- |
| `internal/fsclient`, 867 tests, in 30 parts | 859 passed, 8 skipped |
| The same with `-kept` | 858 passed, 9 skipped |
| 100 fresh seeds of each of its 27 seeded tests | 2,700 of 2,700 passed |
| The same with `-kept` | 2,695 passed, 5 failed (below) |
| `internal/node`, 210 tests | 209 passed, 1 skipped, 729 s in four parts. A first run beside too much else was killed for want of memory |
| `cmd/rock-solid`, `internal/frontend/fuse`, `internal/csi`, `tools/fuselayers` | passed |
| TLC, `keepbuf` and `loss`, ci and neg | 51 of 51, 611 s |
| Recall and purge traces, seeds 0 to 39 | 361: 335 the same bytes as the base's, not checked again; TLC accepts the other 26 |
| `scripts/pathcost.sh --check`, 7 models; `scripts/fault-cost.sh` | passed |

The five runs that fail with `-kept` all fail on the base too, and none is of this change. The seeds after each were run on:
- 93027136 in both runs that close silently (the adoption run and the mount's histories), and 93027079 in the histories writing back: a write with no entry. All pass joined with `keepfix12`, and the first passes with its line for the last review's finding 1 alone.
- 93027064, truncate run recreating files: finding 2, also when joined.
- 93027126, adoption run writing back: a read answers `EIO` 62 ms after the disks refused a flush of its file, a true loss that the run's list of excuses does not match. Passes joined. I did not find which rule misses it.

## Not checked

A real kernel, a real memfd, arm64, the `deep` configurations, lint on `cloud/keepbuild2` (its author's run) and on my branches beyond gofmt and vet. The reader of an area is not written, so tests hand the entries over.

## This branch

Tests alone, over `cloud/keepbuild2`: `review_keepbuild2_test.go`, and a hook in two test files (`noRoom`). All pass but finding 1's. Take the seven of finding 3, and the crash scripts if their 90 s are worth it.
Shared with other branches: `chunks_test.go` and `fsclient_test.go`, by a few lines each.
