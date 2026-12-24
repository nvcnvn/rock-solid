READY

# Review of the kept buffers' first commits (#497): FIX first

`cloud/base-ctl11..cloud/base-keep12-b`. One finding is BLOCKING, with a one-line fix. The rest is MINOR. With nothing kept I found no change of an answer, a cost or a crash's outcome,
so no user meets any of this today. No mailbox note was there at any look.

**The base under it is not clean either**, and that stops a gate whatever is done here: see [The base](#the-base).

## Findings

### 1. BLOCKING, run: a write made again after its claim ended gets no entry

`internal/fsclient/kept.go`, `keepTo`. When nothing is owed it calls `k.Clear(&n.entry)`, which sets `Index` to 0 and leaves every other field. The next claim is compared with those old
fields (`e != n.entry`). If end, ctime and shift are the same, it counts as set already: no entry, and no mark that the file is not kept. The write is answered.

- **When:** a write sent through past the size, its claim ended by a loss (a session left, a commit that failed), and the program writes the same range again. That is what a program does after such an error.
- **What it would cost once a mount keeps buffers:** the daemon dies, the successor finds no claim on the size, and the answered write is cut off with nobody told (`neg-answer-before-entry`).
- **Repro:** `TestAWriteMadeAgainAfterALossHasItsEntry` (`review_keep12_test.go`), fails on the change. Found by a fresh seed:
  `go test ./internal/fsclient -run '^TestAMountsHistoriesKeepTheirInvariantsWritingBack$' -seed 545046318 -kept=true`. The seed passes without `-kept` and on the base.
- **Fix, tried and not pushed:** after the `Clear`, `n.entry = Entry{Ino: n.entry.Ino}`. The test, the seed and that run's 100 seeds with `-kept` pass with it.

### 2. MINOR, run: `go test ./internal/fsclient -kept` is red on this tip

`TestPlantedWriteBackBugsFailTheMountsRun`, plant `lossToOwnOnly`: its scan from seed 0 no longer meets the plant in its first 5 seeds. The area has a pool of its own, which shifts the run; with the area on the
loop's pool it is caught again, so no rule is broken. But this is the command meant to be run after each merge. **Fix:** first seed 5, which catches it both ways (49de8f4a here).

### 3. MINOR, run: a drain whose reply finds the file gone leaves a claim with no entry

`internal/fsclient/io.go:764` ends the entry before the answer; the branch at `io.go:786` leaves `n.written` and calls no `keep`. The file is gone, so nothing is lost, but the machine and its entry disagree until the next
commit, and `-kept`'s check fails there. Repro: `TestADrainRefusedLeavesTheEntryAsTheMachinesClaim`. **Fix:** `m.keep(n)` in that branch, or end the claim there too.

### 4. MINOR, run: a kill between an entry's end and the next state write leaves "lost" with nothing lost

A commit ends the entry in the step, and the state is written at the end of the pass. In between, the state in the memfd still says `Lost`, with neither `Untold` nor `Unkept`. The same holds after a drain's cut, until its reply.
`kept-buffers.md` ("A handle's marks") reads as no loss there; the author's handoff says "a Lost handle with no entry is a loss to tell", which would give a false `EIO` after such a kill.
Repro of the state: `TestTheStateBesideAnEndedEntryCallsNothingLost`. **Fix:** settle it in the page before **A machine from entries**: only a mark, or an entry that can't be read, is a loss.

### 5. MINOR, run and read: where the specs and the code differ

- `Ent` in `keepbuf.tla` holds the end of the writes whenever it holds bytes. `kept.go:65` leaves it out when it is inside the committed size (`TestAnEntryOfBytesHoldsTheirEnd`). I found no harm: a truncate that could lower the size under those bytes always
  drains the node. But the conformance item will stop at it. **Fix:** hold it, or say so in the spec.
- Read: no step for a commit that fails or finds the file gone (`commitLost`: state, entry, then the unlock). `AckRefused` has the same order for a flush. **Fix:** a line in the spec's head, or a step.
- `ci-append*` have no fence and no other node. I ran `ci-append` with one of each and 2 crashes: 6,227,312 states, no error, 6 min 40 s. Worth a `ci` or `deep` configuration of its own.

`loss.tla` says what the code does, as far as I read.

### 6. MINOR, run: two tests play a resend the kernel cannot make

`resentFsync` (a join of the coordinator's) sends an `FSYNC` beside an append, and beside a truncate, of the same file. In Linux 6.18 `fuse_fsync`, `fuse_cache_write_iter` and `do_truncate` each hold the inode lock until the answer, so no two are in hand at once.
A close's `FUSE_FLUSH` takes no such lock and commits the same. **Fix:** send that (`resentFlush`, 90257699 here); both tests still pass.

### 7. MINOR, run: rules that can be taken out with every test green

45 changes of one line each, against the tests that guard them: 31 are caught. The 14 others:

| Taken out | Now |
| --- | --- |
| `keep` after a raise that commits the size (`io.go:334`) | a test in 90257699 |
| a left session's locks noted before its state is written (`fsclient.go`, `SetSession`) | a test in 90257699 |
| no fall back to an entry's older copy (`fuse/kept.go`, `decodeEntry`) | a test in 90257699 |
| the layout's number (`statekept.go`) | a test in 90257699 |
| **the entry's number stored last (`fuse/kept.go:108`)** | open: `TestACutEntryLeavesTheLastWholeOne` cuts in an order it writes down itself, so `put` may store in any. Have `put` go through a list of spans, as `stateWrites` does |
| the tail first when a state names a generation (`state.go:400`) | open: the tests pass `true` themselves; no mount names one yet |
| `Unkept` on an unheld handle, `listFirst`'s look at the place, `AllocAt` at `maxLive` | open, small |
| `keep` in the drain's reply, for a file gone, in `release`; a full index tried again for the same claim | nothing owed is left there, or it does no harm |

The 14th only costs a state write more (`saved` in `tellNow`).

## What I looked at and found right

- **The joins:** `commit` ends the claim by `commitLost` (state, then entry); the `keep` after it has nothing left to do. The rows of both tables of `scripts/` match the configurations.
- **Every assignment** of `written`, `wrote`, `wctime`, `shift` and `wb`: all but findings 1 and 3 reach `keep` before what counts on them. `shift` moves as an append is placed, before its entry; the state lists the append until then.
- **`SetSession` looks each node up again after `dropLocks`:** a node dropped meanwhile would panic, also with nothing kept. Read: `dropLocks` runs lock requests alone, and only a `RELEASE` or a `FORGET` drops a file's node.
- **An append sent again:** the shortcut with no state write is safe, as a successor serves what was resent in the order it was first sent.
- **The successor's pool and grant:** no overlap, crossing or reserve block found; the blocks an entry names are those the live daemon counted, a flush in flight included.
- **Cost with nothing kept:** a buffered write takes 220 to 320 ns on the tip and 208 to 326 ns on the base, on a busy machine, with no allocation; 272 to 351 ns with an entry.

## Checks

On `cloud/base-keep12-b`, side by side on 4 CPUs, so the times are long.

| Check | Result |
| --- | --- |
| `internal/fsclient` whole | passed, 1,941 s; with `-kept` failed by finding 2 alone, 1,950 s |
| `internal/core`, `internal/meta`, `internal/frontend/fuse` | passed, 125 s |
| 100 fresh seeds from 545046275 of 18 seeded runs of `internal/fsclient` that write back, lock or undo, both ways | 3,600 runs, one failed: finding 1 |
| Every `ci` and `neg` configuration | keepbuf 36 of 36 in 374 s, loss 15 of 15 in 31 s |
| Traces of recall and purge, seeds 0 to 39 | 361 files, the same bytes as the base's |
| `scripts/conform.sh` on them | all but two accepted, which the base fails too |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | stops at the base's gofmt; passed with that file formatted, 531 s |

## The base

Neither is of this change; both are in `cloud/base-ctl11`.

- **gofmt:** `internal/chunkstore/pool_room_test.go:61` needs it, since 59d36407. Lint fails there.
- **Two recall traces are rejected** on the base, and not on main: `RUN=TestConformRecallTruncate FIRST=19 COUNT=1 scripts/conform.sh` (`recall-truncate-19-3`, no step for line 169, `truncated`) and the same with `FIRST=25`
  (`recall-truncate-25-2`, **`ExtensionNeverExposes` broken** by line 342, `truncate`). Both fail already below f0898beb. I did not look for the cause; the second may be a bug that shows cut bytes.

## Not checked

The `deep` configurations, arm64, a real memfd mapping, `scripts/pathcost.sh` and `scripts/fault-cost.sh` beyond what lint runs, and lint on this branch's own test commits (gofmt and vet passed on them).

## This branch

| Commit | Take it? |
| --- | --- |
| a5cb0ad4 | findings 3, 4 and 5: three tests that fail, to show them |
| 90257699 | tests that pass: findings 6 and 7 |
| 49de8f4a | finding 2 |
| d502b498 | finding 1: fails until the fix; `TestAWriteMadeAgainAfterALossHasItsEntry` belongs with it |
