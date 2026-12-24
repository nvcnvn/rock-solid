READY

# #497: **The mounts' random runs**, with kept buffers

Take `cloud/keepruns`. The report commit on top is dropped before landing. Base: `c37575f6`, the last code commit of `origin/cloud/keepbuild2`. `cloud/keepruns-wip` is an early state, not for landing.
No mailbox note was there at any look.

| # | Commit | What |
| --- | --- | --- |
| 1 | a write made again after its claim ended has its entry | **To be dropped**: the line of finding 1, as `keepfix12` has it. Seed 545046318 of the writing-back run fails without it with `-kept` |
| 2 | a drain whose read failed leaves the kept entry saying what the daemon still claims | A bug the runs found, in the kept buffers' code |
| 3 | random runs kill daemons that keep their buffers | Points 1 and 2 of the brief |
| 4 | each rule of a kept buffer's order of writes is planted out | Point 3; ticks the item |

Nothing is switched on for a real mount.

## Per point

1. **The runs.** The mounts' adoption run, the mixed clients' run and the truncate run each have a variant whose daemons keep their buffers (`runkeptseeds_test.go`; what it does is in `runkept_test.go`). A successor takes the entries that its predecessor's state counts, each buffer by `AllocAt` in a new pool over the same memory. One adoption in ten is by the release before; one run in four has an index of one place.
   - **What they hold.** An adoption that takes the entries excuses nothing any more: no failed call, no read of older bytes, no hold that "may have lost" its writes. `invKept`: a successor tells of no loss its predecessor's state does not name. The log under the lock says that no append is there twice.
   - **The refused flush, settled first.** The refusal is taken back if the daemon died before a state could tell of it and the entry still holds the bytes. With the entry gone and nobody told, it counts, and the run fails. Seed 7038 of the mixed clients' run passes with `-kept` (`TestARefusalNoDaemonLivedToTakeLosesNothing`).
2. **A crash between two stores.** A daemon dies before or after the n-th store to the area, state write, reply or send from a random moment on, n random. Over the 13 default seeds: 419 such crashes, 254 of them at a store, and 307 entries taken with bytes.
3. **The rows.** 21 of 22 open `keepbuf/neg-*` rows have a plant and a test. The random runs catch 11. Ten don't come from them: nine rows are scripts, and `neg-flush-unsettled` is the test of that rule, run with its plant. Most of those the runs meet too seldom: in about 20 seeds each, none caught `endedKept`, `entryNoCtime`, `noIncFence` or the checksum over the bytes, and one in 20 `appendForgotten`. An entry that goes late they do catch; the four scripts show each of its four harms.
   - `neg-giveup-keeps-generation` stays open: its rule is built with systemd's descriptor store, which has no code. It has no checklist item of its own, so its row names the parent item and will stop that one from being ticked.
   - Six plants lie in the tests' area, not in the daemon. For `neg-no-generation` that is a stand-in: the reader that has to refuse such entries is not written.
4. **Bugs.** See below.

## What the runs found

- **`fsclient.go`, `failed`, run, fixed (commit 2):** a truncate's drain ends the entry before it answers; if the reply is an error, the daemon went on claiming the size with no entry. Harmless in what I could construct, as the truncate had cut those bytes. Its sibling at `io.go`, `drain`, is finding 3, which `keepfix12` has; not taken here.
- **No answered write lost, none doubled, no false loss** in the kept buffers' code over the seeds below.
- **No bug of the base.**
- Two failures were the runs' own bookkeeping, corrected in commit 3: an `ENOSPC` after an older release's crash stood for the crash's loss too, and next point.
- **A state can say "not kept" of a file whose entry is there** (run): the file got a place in the index after that state was written, and the daemon died before the next one. The daemon handles it right, the entry wins. A reader or a log that goes by the mark alone would not (below).

## Checks

On commit 4's code (its message was reworded since), on 4 CPUs, several side by side, so the times are long.

| Check | Result |
| --- | --- |
| `internal/fsclient`, 874 tests, each in a process of its own, as is | 866 passed, 8 skipped, none failed, 735 s |
| The same with `-kept` | 865 passed, 9 skipped, none failed, 435 s |
| 200 fresh seeds of each new run, first 44951548 | 600 passed: truncate 454 s, mixed clients 439 s, adoption 337 s |
| 100 fresh seeds, first 424002727, with `-kept`, of the six older runs that adopt and write back (writing back, closing silently, copying, one name each, mixed clients, late copy) | 600 passed |
| The planted bugs' scans | In the package's runs above; each new plant is caught at its first seed |
| `internal/node` (1,095 s), `cmd/rock-solid` (343 s), `internal/frontend/fuse`, `internal/csi`, `internal/driver/tcp`, `tools/fuselayers` | Passed |
| Conformance, recall and purge, seeds 0 to 39 and 10 from 271501753 | All 463 traces are the same bytes as at `c37575f6`; TLC accepts the 93 of the fresh seeds. Those of 0 to 39 were not checked again |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at `c37575f6` | Passed, over a scratch commit that formats `internal/chunkstore/pool_room_test.go`, which is not gofmt-clean on the base |
| Seeds 545046318 (writing back) and 7038 (mixed clients), `-kept` | Pass |

Not checked: nothing ran on a real kernel or a real memfd. `scripts/pathcost.sh --check` and `scripts/fault-cost.sh` were not run by themselves: no protocol path changed.

## Joining

- **`keepfix12`:** drop commit 1. It changes what an entry of bytes holds (its end always), the drain's other branch, and `keptarea_test.go`, `kept_test.go`, `keptharm_test.go` too. I did not run the join. `put` in `runkept_test.go` tells a store that lets go from one that adds by comparing ranges and ends, which holds either way.
- **`latetxn3`, `cutback`, `staleattr2-b`** (from the last report's list) share `fsclient.go`, `io.go` and `scripts/model-rules.tsv` with this one. Here those two files get plants alone, but for commit 2.
- The file sizes: `run_test.go` is at its limit of 1,000 lines, `rundaemon_test.go` one below.

## Handoff for **Switched on**

The last report's handoff stands. What the runs add:

- **The reader decides three things the tests' area does for it now** (`area.succeed`, which is a short model of it): only entries of the state's generation count; a state that names none voids all, and the new generation is above every one before, also those an older release came after; a place `AllocAt` refuses gives `Entry{Index, Ino}` alone. Bring a test that hands the real reader a state with no generation beside whole entries, and point `neg-no-generation` at it.
- **A new pool over the memory, not the old one's bookkeeping:** a daemon that died between two stores leaves buffers no entry names, and they are free again only that way.
- **"Not kept" counts only for a file with no entry.** `adoptedLosses` in `cmd/rock-solid/adopt_linux.go` has to go by both, or it logs a loss that is none.
- **A successor may die before its first state.** The next one then reads the same old state, with entries the dead one may have changed. Nothing in the memory may change before that state but by the machine's own calls: no clearing of void entries first, no punch.
- With `-kept`, the older adoption runs that write back keep their buffers this way too, so a change of the wiring shows in them.

## Left

- **Switched on**, **Conformance** and the operator's pages, as in the checklist.
- The runs' seeds are in `scripts/seeds.sh` with 100, 50 and 50, and their rows in `scripts/seed-times.tsv` are my estimate from this machine (460, 300 and 220 s), not a hosted run's times.
