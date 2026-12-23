# Review: write-back buffers that outlive the daemon (#497)

**Verdict: FIX FIRST.** The idea holds: under every fault tried, a kept buffer flushed under the same session loses nothing and harms no other node. Two things must change before the first commit, both in the design's text and the build plan, not in the idea: an append the kernel sends again is stored twice (1), and the planned interface cannot keep the order "loss told, then entry gone" (2). Settle 3 with them, as it changes the same layout.

"Run" means a TLC run, a Go test or a program here; "read" means only read.

## Blocking

**1. An `O_APPEND` write under a lock is stored twice.** `docs/design/kept-buffers.md:73`, `internal/fsclient/io.go:217` (`appending`). Run.
- The daemon, not the kernel, places an append made under a lock: at the end of the file as it knows it. If it dies after the entry and before the answer, the kernel sends the write again. The successor's end now counts the kept copy, so the record goes after itself. Today the crash drops the first copy, so this would be a new corruption, with no error.
- Repro: `TestAnAppendResentToAKeptBuffersSuccessor` gives the real machine what the entry holds: `aaaabbbbbbbb`, where today gives `aaaabbbb`. It asserts both, so the build must turn `twice` into `once`. In the spec: `neg-append-again`. An append under no lock keeps the kernel's offset and is safe.
- Fix, three rules: the entry names the last append's request number and place, and a resent one takes that place; the entry stays, though nothing is owed, until that append is answered (`neg-append-forgotten`, a second crash); the place counts under any generation, as the kernel never reuses a request number on a mount (`neg-append-generation`). `ci-append` and `ci-append-drop` pass with them.

**2. The plan's interface cannot tell of a loss before the entry changes.** `docs/checklist/phase-6-restarts.md`, "The layout" ("set an entry, clear one"); `internal/fsclient/mount.go:639` (`Flush`), `writeback.go:145` (`flushDone`). Run.
- The state is written once the machine's call has returned. In that same call a refused flush is told, its buffer freed, and the write waiting behind it buffered. An entry set at once replaces the lost bytes' entry while no state tells of them, and the freed buffer can go to another file. A crash there loses an acknowledged write silently, which is `neg-clear-before-loss`.
- Repro: `TestAWriteIsBufferedBeforeTheStateTellsOfARefusedFlush`. The same holds for `commitLost` and for leaving a session.
- Fix: a third call in the interface that writes the state now, made before the entry changes and the buffer is freed. Sends and answers already leave after the state, so nothing else moves.

## Minor

**3. The state cannot say which handle was never told.** `kept-buffers.md:91` lists files; `internal/fsclient/adopt.go`, `Handles`. Run: `TestTheStateCannotTellAnUntoldHandleBesideAKeptWrite`. A handle with an old loss to report, on a file that now has a kept write, looks the same in the state as one that lost nothing. "Its handles then not lost" would drop its `EIO`. Another handle's `fsync` did report that loss, hence minor. Fix: one mark per handle in the tail, in the first commit.

**4. The size rule does not cover `O_APPEND`.** `docs/design/lost-writes.md`, "A size asked for through a handle fails too". Run on a real mount, Linux 6.18.44: `spikes/kept-buffers/sizerule`, `results.txt`.
- As designed: `lseek(SEEK_END)`, `SEEK_DATA` and a cached read past the timeout send a `GETATTR` with a handle and fail; `stat`, `fstat` and `open` send one without and are answered.
- Not covered: any `open`, `stat` or `fstat` gives the kernel the short size, timeout 0 or not, and the next `O_APPEND` write, through a handle opened before the loss too, lands on the lost page without asking. The page names only `stat` and `fstat`.
- `mmap`: a page the kernel holds stays readable after the loss; after a `stat` it is gone and a touch faults (`SIGBUS`).
- Fix: say so. Failing the `WRITE` would stop every logger that never syncs.

**5. The memory stays on the mounter pod's bill.** `kept-buffers.md:109` ("No more memory"). Run with two memory cgroups. This machine has the memory controller on cgroup v1, so v2 itself is untried.
- 34 MiB touched in container "old": after its crash and removal the pod still pays 34 MiB and the new container 0, also after it writes every page again. With the pod limited to 40 MiB, 20 MiB of private memory in the new container was OOM-killed. With the pod gone its parent pays until the holder lets go.
- Fix: say that the pod's limit needs 34 MiB for each busy mount beyond the daemon's own, and punch the area (`fallocate`) when a successor drops it.

**6. A daemon that dies on what a buffer holds.** The rule I would take: the header counts starts. A successor adds one before it reads any entry; it goes back to 0 once an adopted entry is gone or the daemon has served for `session_lease`. The start that finds 3 drops everything, as leaving a session does: one state write that tells of the losses and names a new generation, before it looks at a buffer.
- Why all files: no start can tell which buffer killed the last one. Why 3: the mounter's backoff (1, 2, 4, 8, 16 s) passes the lease soon after, so the rule matters only under systemd.
- It is a counter, but dropping is a protocol step, so I modelled it for any reason to drop: `ci-giveup` passes, `neg-giveup-keeps-generation` fails as it should.
- "Nothing ends it" in the author's report is half true: once another node waits, the control plane evicts a daemon that keeps restarting (`internal/meta/sessions.go:268`, `asks/neg-bar-each-restart`). Alone on its file, nothing does.

**7. The order test lacks requests.** The checklist's `TestAnEntryIsGoneBeforeAnythingCountsOnItsFlush` names a write, an unlock, a drain and a close. Add a punch, the node's own truncate, a copy into the file and a release's commit that failed. Read. The own truncate resent after a crash holds: `TestATruncateResentToAKeptBuffersSuccessorHolds`, run.

**8. The spec was behind the code in one place.** Its comment said that a late commit's incarnation is not checked. The leader refuses it once a successor is served (`internal/meta/floor.go`). `LeaderRefuses` now has both; without it the old configurations still pass.

## What was attacked

| # | Attack | Result |
| --- | --- | --- |
| 1 | The spec's daemon against ours | Missing and added: appends, a write sent through beside a commit (`ci-beside`), writes under no lock (`ci-nolock`), giving up. A raise of `alloc_end` that commits the size is the state after a landed commit. Punch, copy and `commitLost` follow the flush's order (7, 2) |
| 2 | The order of stores | Holds, but for 1 and 2. No reuse lets an old entry name new bytes when the order is kept |
| 3 | The other node | Holds: lock, truncate, unlink, the session's end, in every order. Inode numbers are never reused (`metastore-keys.md`), so a new file cannot take an old entry. A drain waits 30 s for a silent mount, past the lease. Rename over a file is its unlink |
| 4 | Two losses in a row | Two and three daemon crashes, and the session's end between them: holds. A leader's change is only read: late `Txn`s are refused, grants are counted at the full share until heard |
| 5 | Upgrade and back | `ci-older` passes. Today's decoder reads past a generation behind the losses: `TestAGenerationBehindTheLossesIsReadPast`, run |
| 6, 7 | The successor that dies, memory, the size rule | 4, 5, 6 |
| 8 | Guards and conjuncts | Below |

Four wider runs also pass: append, truncate, refusal and beside; two appends, give-up and the other node; append, session's end, unlink and the other node (3,963,554 states); append, truncate, give-up, an older release and 3 crashes (4,417,776).

### What no configuration tests

`specmut` over both original specs (98 and 43 guards), and 32 conjuncts of effects by hand. Most survivors are budgets or guards another one implies. Those that are rules:

- **keepbuf, a close before the file is settled.** It survives, as every write was under a lock. Under none it breaks `NoChunkOfDeletedInode`: the missing negative is `neg-close-unsettled` on `ci-nolock`.
- **keepbuf, a commit refused by its compare, taken as done**, and **a commit that does not compare the size.** Both survive; I expect a third size to show them, not tried: `neg-commit-changed-clears`, `neg-commit-size-unchecked`.
- **keepbuf, a drain asked again after its purge** must cut only older claims: the spec asks once. The code has the plant (`lateAskCuts`).
- **loss, a read and a size through a handle not told, once another handle was**: dropping `mark[q]` survives in both. Missing: `neg-untold-handle-reads`, `neg-untold-handle-size`.
- Good news: a refused flush that keeps the claim on the size, which the code does and the spec's header leaves out, breaks nothing.

## The build plan

Each commit can be reviewed alone but **Adoption**, which is three: the pool that takes a buffer at its place with the grant's count; a machine from entries; leaving a session. The tests say state in and state out. Missing: 1, 2, 3, 6 and 7, a second crash before a resent append's answer, and the negatives above.

**What I would cut**, for the smallest build that keeps the promise:

- **"A size from before a loss fails too"**, from this work. Once a crash loses nothing it guards only a session's end and a refused flush, and 4 shows it leaves appends open.
- **The time of the last write** in the entry: a successor already uses the time of the `FSYNC` or `FLUSH` that commits (`adopt.go`).
- **The end of the writes on the disks**: after a refused flush at a successor the loss is told, and the committed size will do.
- **systemd's descriptor store** in the design page: no code uses it. The counter of 6 can wait with it, as the mounter's backoff ends the loop.
- **Conformance** can follow **Switched on**, if the random runs with every plant come before it.

Not to cut: the two copies, the generation, the POSIX lock, the bound with its "not kept" list.

## Runs

- `scripts/lint.sh`, `MODEL_GATE_BASE` at the parent of "models: loss": passed on the author's tip and on this branch. `govulncheck` could not reach its database.
- The author's tip: `loss` ci and 11 negatives, `keepbuf` 5 ci and 18 negatives, all as expected. This branch: `keepbuf` 10 ci and 22 negatives, all as expected.
- `go test ./internal/fsclient` (1,509 s beside other runs; a first try hit Go's 10 minute limit under load) and `./internal/frontend/fuse`: passed.

## Not checked

- arm64; memory on cgroup v2; PostgreSQL on a mount; `scripts/seeds.sh`, as no code changed.
- The three deep configurations of `keepbuf`, against the extended spec too: its new constants are off in them, but their state counts will differ from the author's.
- Commit 913d8fbb speaks of four rules for the append. The fourth, noting the place before a write is sent through, fell once the leader's refusal of late commits was in the spec.
- The four rows added to `scripts/model-rules.tsv` are open on the build's item, like the others.
