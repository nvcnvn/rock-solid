READY: a write waits for mounts that a new control-plane leader has not heard from, and fails for space only when the pool is full. `Fixes #508` is in the commit.

Branch `cloud/space508-b`, one commit on `cloud/base-batch1225j` (3caae46b3) before this report. Drop `cloud/space508`: its node tests fail, see "Excuses" below. No note was in the mailbox.

## Cause and fix
A new leader counts each mount at a whole 256 MiB write-back buffer until it has heard from it, and the storage nodes refused writes for space on that total.
- The leader's answer to a node's report has a new last field: per pool, how much of the total is for mounts not heard from (`internal/meta/grants.go`, `Control.Unheard`; `nodewire.go`, `EncodeDisks`).
- A primary at its limit only with that part answers `StatusRefused` (`internal/chunkstore/fill_view.go`, `refuseFull`). The total itself, recovery's room check and the grants' cap are as they were.
- A mount counts as heard from at its second heartbeat, once it echoes a grant of this leader. The first is not enough: a late answer of the old leader may still reach it, and the total keeps it at a whole buffer until then.

## The worst wait
| | longest write seen | bound |
| --- | --- | --- |
| The leader crashes, or its disk hangs for 2 s twice (80 simulated runs each) | 4.0 s | |
| A mount died just before the leader (80 runs) | 28.5 s | 35 s |

- The 35 s is 7.5 s to replace the leader, 20 s (`dead_wait`) to fence the dead mount, two reports, and the client's longest pause of 3.2 s.
- It is no bound in two cases. A leader that keeps losing its lease starts the count over each time. A storage node that is up but does not acknowledge the fence holds it until it is marked down (read, not run).
- A write that waits gives its room on the link back: 14 MiB of waiting writes, more than the 12 MiB a link takes, left another placement group's writes under 1 s for 20 s (run).

## The brief's questions
- **Operator (3):** `status` has a rule `writes_wait`: "pool 1 has room; its writes wait for 2 mounts the control plane has not heard from yet". `explain pool` gives the amount held back, `explain disk` the last write that had to wait, `facts` the fields `unheard_mounts`, `unheard_blocks` and `writes_wait`. `Full`, the available figure and so `df` and CSI's `GetCapacity` leave the part out; before, `status` said "full". guarantees.md has the operator's lines.
- **FUSE mount (4):** it sends again for as long as it takes, at pauses of 0.1 to 3.2 s (run). A direct write takes the same path (read). A flush under a grant is never refused for space.
- **The daemon dies meanwhile (read, not run):** the program stays in its `write()`, and the successor gets the request again from the kernel and sends it again. With no descriptor holder it gets "Transport endpoint is not connected". Killing the program does not end the wait. An unmount gives up after 8 s and names the files, as for any write that waits. If the mount's own session is fenced, the write fails with `EIO`.
- **Who checks the same total (read):** a copy writes as `write()` does, so it waits too. `fallocate` and a truncate up check only the volume's size. `statfs` showed 0 available and now shows the room.
- **Rolling upgrade (5):** an old node ignores the field and refuses as before; an old leader sends none, which reads as 0, so a new node refuses as before. Golden bytes and an old body are tests.
- **Model:** none. No spec has space grants; the commit's `Model:` line gives the promises and their tests.

## Excuses for this bug that are gone
- The two-node mount test's, with its tech-debts entry.
- The purge run wrote again after the error, and the swarm run let calls fail with it. Now it fails both runs.
- In the write-back run every refusal for space was this bug: over its default seeds the fix left none. One seed in five now has a `write_limit` of 11%, which real data reaches (94 refusals).

## On a real disk
The two-node mount test through the kernel, its disk held to 400 kB/s for 12 s from the mounts on, 4 runs each: the base had 33 `ENOSPC` in 4 of 4 runs, which its excuse hid; the fix had none.

## Checks
All passed at the end. "Earlier" is f6fc59f6e, from which only `internal/node`'s tests and one design page differ.

| Check | On | Time |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | final | 94 s |
| `internal/node`, with `fault-cost.sh`, and `internal/ops` | final | 15 min |
| `cmd/rock-solid`, with its race tests | final | 6 min 29 s |
| `fuse-review.sh kernel`, CI=true | final | 7 min 16 s |
| `pathcost.sh --check`, all 7 models | final | 74 s |
| `internal/chunkstore`, `meta`, `fsclient` and the packages that import a changed one | earlier | 17 min for chunkstore, 18 for fsclient |
| 500 seeds of each grant and write-limit run in chunkstore and meta (4 tests), from 901334178 | earlier | 26 min |
| 500 seeds of `TestMountsWriteBackUnderTheLeadersGrants`, from 922493100 | final | |
| 100 seeds each of the swarm, purge, status and new failover runs, from 922493100 | final | |

- chunkstore first ran into its 30 min limit beside the seed runs, with no failed test; it passed alone in two halves.
- The new failover test fails at seeds 0, 0 and 3 of its three cases with the primary's new half taken out.

## Not checked, and left
- No two real releases side by side; the encoding tests stand for that.
- No conformance traces: no model is touched.
- A mount whose answers take longer than a heartbeat every time might never echo a grant, and would count as not heard from for as long. Only read; before, it made the pool look full for as long.
- The client's pause doubles up to 3.2 s, so a write can end up to that much after the room is back. Left as it is for every refusal.
- I met no other branch: the brief names none.
