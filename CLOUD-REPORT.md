READY: an owner no longer counts the time its own loop holds a mount's connection back as the mount's silence. Fixes #529 and #530.

**Is it a regression of `ded3327aa..d9af85a15`?** The runs show it since `eb83865ce`, a commit of tests alone. It is not where the bug began.

- Bisected with both seeds (64445190635, 128849019919): they pass at `ded3327aa`, `91531d7e3^`, `91531d7e3`, `af17f2542` and `113b50788`, and fail at `eb83865ce` and `d9af85a15`. With the fix both pass.
- `eb83865ce` gives one write-back run in four (seed % 4 = 3) the daemon's limits on what writes may hold of a pool. Before it, no run of whole nodes made a connection wait for a buffer.
- The product has held connections back since `25c318dc8` (12-04), once the whole pool was taken. `91531d7e3` (#362) made it start sooner, at 24 MiB of clients' writes under way at a disk. So #362 makes the eviction easier to reach on a real cluster (read, not measured).
- The rates are too low to tell the commits apart. Over the same 240 fresh seeds with the limits (every 4th from 37415086003), none failed at `ded3327aa`, at `d9af85a15` or with the fix. Another 246 mixed seeds at `d9af85a15` (200 from 24988119000, 46 from 60336411000): none.

Mailbox: one note, on #530 and this regression question, answered above.

## The cause

A storage loop with no buffer for a client's write stops reading that client's connection. It asks for a buffer every 10 ms and closes the connection after 8 s; the client then sends the same write first again. The mount's re-registration uses the same connection and waits behind the write, unread. The owner of the metadata group runs on that same loop, and counted the time as the mount's silence.

Seed 64445190635, in seconds of the simulator's clock (those marked ~ are converted from a node's own clock):

| Time | Step |
| --- | --- |
| 26.6 | Node 6's storage process stops for 17.7 s. It led group 8 (term 2). Node 5's writes wait for its copies and keep their buffers |
| 26.9 | Node 5's loop 1 has no buffer left for clients' writes and holds the mount's connection |
| ~30.8 | Node 5 (replica 1) leads group 8 in term 3, starts its grace period and asks session 1 to register again. The mount hears it and sends its first file's re-registration to the right loop, behind the held write |
| 30.8 to 41.7 | Node 5 asks every 100 ms. The mount hears every ask, and has that one step in flight |
| 34.9 | 8 s are over: node 5 closes the connection. The mount sends the write again at once, and it is held again. The re-registration follows 1 s later, behind it |
| ~41.7 | 10 s under the leader lease: node 5 asks to evict session 1 |
| 42.9 | The second hold ends in a close, a third begins |
| 44.3 | Node 6 goes on; buffers come free |
| ~46.3 | Node 5 reads the re-registration and answers it, 4.6 s too late |

- **The shard map** names groups 7 and 8 throughout, at the mount and in both nodes' facts (version 4).
- **Not #332.** There the map had dropped the group and the mount ignored the asks. Its fix has no gap in this case: no map changed and no replica was dropped.

## What a user sees

Before: while a storage process was stopped or a disk hung, and clients kept writing, a healthy machine could lose its mount session. Its programs got EIO and lost what they had not fsynced. The wait of a truncate's drain (30 s) could end the same way.

After: the session stays. While the owner has no buffers, new opens in that metadata group wait, and so do the metadata calls of a mount whose write is held. Both waited before too.

## The change

- `internal/meta/openreg.go` (`progress`, `drainAsks`): an owner counts silence per mount, and only while its loop reads the mount's connection. A silent mount is still evicted after a lease (or `recall_timeout`) of time in which it was read.
- `internal/driver/tcp/hold.go` (`Driver.Unread`) tells the owner; `internal/sim/network.go` does the same in the simulator; `internal/node/device.go` and `cmd/rock-solid/node_linux.go` connect them.
- `models/asks`: an owner may hold a node's connection back. New `ci-held.cfg`, and `neg-held-counts.cfg`, which evicts a healthy node; its plant is `heldCounts`.
- The sibling was the drain's wait. I found no other count of a mount's silence in `internal/meta` (read).

## Checks

4 CPUs. The tests, seeds, traces and cost checks ran on 182dfba49. f8cdb6a7f, after it, changes only a comment of the spec and a sentence of the design; lint, `asks/ci`, `asks/ci-held` and `asks/neg-held-counts` ran again there.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at d9af85a15 | pass, on both commits | 167 s |
| The 4 new tests | pass; the 3 of `internal/meta` were seen failing before the fix, the driver's tests a new function | |
| `go test` of `cmd`, `internal`, `tools`, all packages | pass | 41 min |
| `TestAStoppedStorageProcessResumesEveryLoop`, 200 seeds from 24988119000 | pass | 646 s |
| The same, 240 seeds with the limits, every 4th from 37415086003 | pass | |
| Every seeded test of `internal/meta`, 100 seeds each from 24988119000 | pass | 132 s |
| Every other seeded test of `internal/node`, 100 seeds each from 24988119000 | pass, 2,200 seeds | 2916 s, beside the rate runs |
| `models/asks`: `ci`, `ci-barred`, `ci-held`, `deep` pass; the 7 negatives fail | as expected, each negative by the property it names | `deep` 259 s with 1 worker |
| Purge traces (`TestConform.*Purge`), seeds 0 to 39, and 10 from 137671 | pass | 441 s, 125 s |
| `scripts/fault-cost.sh`; `scripts/pathcost.sh --check purge sessions` | pass, no baseline moved | 37 s, 8 s |

`models/asks` has no trace mapping, so no recording checks it. The purge traces cover the code I changed in `openreg.go`.

## Left, and not checked

- Nothing ran on real disks, a real network or a real cluster.
- A mount's metadata calls still wait behind its own held writes, for as long as the pool is full. A connection of its own for metadata would end that (rejected here for its cost); #474 is close to it.
- The time between a close and the next hold still counts, some milliseconds for each 8 s. A pool that stays full for many minutes could still end in an eviction (worked out, not run).
- The owner looks at the connection once per loop pass, so a hold that begins or ends within a pass is counted wrong by at most that pass.
- **A gap that stays, found by the model:** a restart of the mount's daemon, a hold and a lost message within one wait can still evict a healthy mount. The control plane excuses a session for a lease after it kept it from serving, and a hold can stretch the owner's count past that. The model breaks the same way with the old rule, so this change did not bring it. The spec and the design say so; no configuration or issue covers it. Starting the count again at the end of a hold would close it, but would keep a wedged mount for ever on a disk so busy that its writes are held every few seconds.
- The first commit's message says `Fixes #529` and does not name `eb83865ce`, as the note came after the push and a pushed branch is not rewritten.
