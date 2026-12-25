RUNNING: all checks but the fresh seeds are done, and nothing in them stands against landing; the seeds need until about 14:00 UTC on 2026-12-25

# keepjoin2: the kept buffers (#497) on `base-batch1225h-2`

Take `cloud/keepjoin2-b`, 24 commits on `cloud/base-batch1225h-2`; the report commits on top are dropped before landing. (`cloud/keepjoin2` is an earlier state: its scan for the plant `answeredFirst` fails.)
**No mount keeps anything yet: "switched on" is left out,** as code it needs does not exist ([below](#switched-on-left-out)).

**The brief's base lacks what commits 3 to 12 stand on.** `kept.go`, both specs, the design page and the checklist item are the 12 commits of `keepfix12`, which were in `base-fix12` and are in no batch. I brought them over first, and with
them "docs: the file frontend in Kubernetes gets a page of its own", which the checklist's links name. So a gate of this branch also runs the ci and neg configurations of `keepbuf` and `loss`.

**Commits 1 and 2 of keepjoin:** the base has them (`9ec91136e`, `b981f4e99`); each line they add is there.

No mailbox note was there at any look.

## What the join changed

| Commits | Change |
| --- | --- |
| 1 to 7, 10 to 13 (`keepfix12`; the Kubernetes page) | the same patches, but for context |
| 8 `2906b906d`, the layout | the message and the operator's upgrade page say what a rolling upgrade does |
| 9 `f8decdc28`, the order of writes | conflicts in `losses.go`, `fsclient_test.go`, `writeback_test.go`. `commitLost` keeps the base's rule that a loss is told once, and then writes the state before the entry goes. **New:** `sizeStored` has the entry follow |
| 14 `993657b77`, `O_DIRECT` in the state | context alone |
| 15 `bb0b5f097`, taking over a mount | **new:** the fix of finding 1 |
| 16 to 19, 21 to 23 | the same patches |
| 20 `48133ba8a`, the plants | a conflict in `commitLost`; new first seeds, the shares measured |
| 24 `9e79337ce` | new: tests, and a sentence in `kept-buffers.md` |

`io.go`, `dump.go`, `fsclient.go`, `txn.go`, the run tests and `model-rules.tsv`, where the brief expected conflicts, merged by themselves. I read each against the base's changes.

## Findings, both made by the join alone

1. **A program could be told the same loss twice, run, fixed in commit 15** (`internal/fsclient/adopt.go`, `adopt`). The base tells a loss once by a mark, "each handle heard" (#504). `adoptKept` calls a lost handle both lost and written, which cleared that mark. So after
   two restarts and the file freed, an fsync that had failed already failed again. `TestAHandleHearsOnceOfALossThroughRestarts` now runs with a full index too, and fails without the fix.
2. **A successor could show an old size, run, fixed in commit 9** (`internal/fsclient/io.go`, `sizeStored`). The base ends a node's claim on the size at its own truncate; the entry did not follow. After a crash the next daemon showed that size over another node's lower cut.

## Where the size rules meet kept writes

`internal/fsclient/keptsize_test.go`, with a crash before or after the step:

| Case | What holds |
| --- | --- |
| A truncate or fallocate of the node's own, over kept writes | It ends the claim on the size, in the entry too, before the answer |
| A kept write past the size another node cut to | The next daemon's reads stop at the cut before the drain; the drain ends the claim; an fsync brings no size back; nothing is told as lost |
| A settle's drain with a kept entry | It cuts nothing. Each daemon's answer marks the end the entry holds, and bytes and size are stored after the purge |

The first fails without the line in `sizeStored`; the others if the successor takes a wrong ctime, and the third if a settle cuts the entry. A settle that names no space never reaches an entry: the call starts over (read).
Beside these, 3,000 random orders of the batch-f review's test (`TestReviewOwnSizesUnderCutsInAnyOrder`, not committed here) with crashes that keep the buffers put in: none fails, and 2 of 300 do with that line taken out.

## The plants' scans

Only `answeredFirst` no longer caught (27 seeds from 0). Five others caught late. All ten start at a seed that catches now, with the share of 40 seeds measured; the checks are the same. **`answeredFirst` is rarer than its row said:** 8 of 100
seeds, where it said 3 of 12. `clearedUntold` stays at seed 201: 7 of the 10 seeds from there catch.

## A rolling upgrade from main

Run, 400 random states: main and this branch write the same bytes, and each reads the other's alike, so both ways nothing changes. Main's reader also takes 400 states that name a generation and reads past the tail. So once mounts keep their buffers, going back after
a crash loses what was kept, and says so, as a crash does today. In the message of commit 8 and in `docs/operator/how-to/upgrade.md`.

## "Switched on", left out

The checklist item owes it as code of its own, not as a default to turn. Missing (read, by search):
- the reader of a real area: `decodeEntry` exists, but nothing reads an index, takes the buffers at their places or voids another generation's entries. The tests' area does it for the runs;
- the memfd mapped shared, the POSIX lock before the state is read, the punch of a dropped area, the loop's smaller pool, the calls in `Daemon.Adopt` and `adoptedLosses`, the chart's note on memory;
- its tests, which the item names: kills under a checked writer on amd64 and arm64, a second daemon refused, a dropped area that holds no page, and #494's PostgreSQL run. This machine has no arm64.

It wants a brief and a review of its own. The handoffs in `keepbuild2`'s and `keepruns`' reports still stand. `-kept`, the tests' area, is as near as the checks below come to "on".

## Checks

On `9e79337ce` unless named; 4 CPUs, several side by side, so the times are long.

| Check | Result |
| --- | --- |
| Fresh seeds from 851909445 of each of the 30 seeded tests of `internal/fsclient`, 500 as is and 500 with `-kept`; the three runs that keep their buffers anyway once | running, in rounds of 25 seeds over all tests: 14,248 of 28,500 passed so far, 2 failed, one seed as is and with `-kept`, on the base too (below) |
| `internal/fsclient` whole, 929 tests, as is and with `-kept` | none failed. As is, the slow 81 ran before the last seeds moved: only the plants' scan failed, and it passes since |
| `internal/node` (219 tests), `cmd/rock-solid` (232) | passed |
| Every other package of `internal/` and `tools/`, `internal/sim` among them | passed |
| TLC, ci and neg | keepbuf 37 of 37, loss 15 of 15, 797 s |
| Recordings (recall, purge, resend), seeds 0 to 39 and 20 fresh from 587399322 | 818, all the same bytes as the base's |
| TLC on the 280 of the fresh seeds | 279 accepted, one of them alone in 481 s, past the limit of 400. **`purge-truncate-587399339` is refused, on the base too** |
| `scripts/conform.sh plants recall`, `plants purge` | passed. `keepbuf` and `loss` have no trace check yet, which is the item **Conformance** |
| `scripts/pathcost.sh --check`, every model with a path; `scripts/fault-cost.sh` | passed |
| `scripts/fuse-review.sh kernel`, real `/dev/fuse`, kernel 6.18 | passed, no test skipped |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | passed, 13 min 49 s |

**The refused recording:** `CONFORM_DIR=<dir> go test ./internal/fsclient -run '^TestConformPurgeTruncate$' -seed 587399339 -seeds.first=587399322`, then `scripts/conform.sh <dir>/purge-truncate-587399339.trace`: no step for line 339 of 406, a settle put while another
node writes past the size. `syncjoin-c`'s `purgedata` refuses it too. I did not look for the cause.

**The failing seed, on the base too:** `go test ./internal/fsclient -run '^TestTheMountsSizedRunKeepsItsInvariants$' -seed 851909692 -seeds.first=851909670`: a write is refused `ENOSPC` where the run finds the volume has room. The base fails at the same instant, with the same call, and
`-kept` changes nothing. The parts it ended were run on behind it. I did not look for the cause.

## Not checked

- A real memfd, arm64, the `deep` configurations.
- TLC on the recordings of seeds 0 to 39, as they are the base's bytes.
- Each commit by itself: each is formatted and passes `go vet`, tests too; the tests ran on the tip alone.

## Meeting `attrfix-b`

It stands on the same base, and a trial merge conflicts in `internal/fsclient/io.go` and `writeback.go`. What the join has to carry over (read):
- **`unclaim` replaces `sizeStored`, and a commit calls it too** when the node wrote on. Each call that changes the claim needs `m.keep(n)` after it, or finding 2 is back, now for commits too. `TestASuccessorShowsALowerCutAfterItsNodesOwnTruncate` and the check of `-kept` show it for a truncate; the commit's needs a test.
- **Its state lists files whose writes are "heard" (`Heard`).** A successor with entries has to clear that mark for a file whose entry it takes, as that loss is not told yet; `adoptKept` runs before `adoptUnreported`.

A mistyped script of mine left five small log files in `/` of this cloud machine, none in the repository. The machine's safety check refused their removal, so they are still there.
