# Report: buffers that outlive the daemon

1. **It holds.** With the write-back buffers and an index entry per file in the state memfd, a daemon's crash loses no acknowledged write, a second crash during the successor's flush included. No interleaving in the brief breaks it once the rules in 3 and 4 hold.
2. The rule in one sentence: the successor takes each file's buffer as its predecessor had it and goes on, under the same session, by the rules of a daemon that never died.
3. **What must be true, order:** bytes, entry, answer; the entry goes after the flush and the commit are answered, and before anything that counts on them (the next write, an unlock, a drain's answer, a close); a refused flush's loss is in the state before its entry goes.
4. **What must be true, the rest:** the successor sends nothing until its incarnation is acknowledged, as today; an entry holds the end of the writes and their ctime; it counts only under the generation the newest state names, which covers a session's end and an older release at once.
5. **Smaller than the idea:** no checksum over the bytes (it would throw answered bytes away), no second descriptor, no change to the holder, no rule for the predecessor's late size commit.
6. **What it costs:** 23 ns per write beside 187 ns to copy 4 KiB; nothing measurable at 128 KiB; no more memory than today but a 2 MiB index. 1,500 kills over 507,937 answered writes lost none (amd64 alone).
7. **What is still lost, and told:** the node's own crash, the holder gone, more than a session lease (10 s) without a daemon, a flush the disks refuse, a rollback after a crash, files past 8,192 with unsaved writes at once.
8. **A, B and the size rule together are not enough** for PostgreSQL. They are if every process of the program stops in the instant its fsync fails, and the program runs on one node.
9. What a program with the file open can still do wrong: between the fsync that tells and its own stop, reads work again, so another of its processes reads the old page, changes it and logs it. Then recovery replays the old page. No rule in the file system closes that window.
10. All three stay needed for the losses in 7. The size rule is new work: only a size asked for through a handle can fail, since failing `stat` would also fail the `open` that lets anyone sync the file.

## Models

Four cloud CPUs, other runs beside each. Every negative breaks the property it names.

| Configuration | Distinct states | Time | Workers |
| --- | --- | --- | --- |
| loss/ci | 57,926 | 3 s | 4 |
| loss/deep | 941,150 | 13 s | 4 |
| loss, 11 negatives | | about 1 s each | 4 |
| keepbuf/ci | 767,854 | 25 s | 1 |
| keepbuf/ci-cut | 101,737 | 7 s | 1 |
| keepbuf/ci-unlink | 310,072 | 14 s | 1 |
| keepbuf/ci-refused | 226,836 | 11 s | 1 |
| keepbuf/ci-older | 281,840 | 12 s | 1 |
| keepbuf, 18 negatives | | 1 to 3 s each | 1 |
| keepbuf/deep (3 writes, truncate, session's end, refusal) | 150,652,614 | 5,269 s | 1 |
| keepbuf/deep-unlink (3 writes, unlink, session's end, refusal) | 54,809,493 | 1,725 s | 1 |
| keepbuf/deep-older (2 writes, all but a refusal, an older release) | 44,733,816 | 816 s | 2 |

A run with every fault at 3 writes was stopped at 72 million states, passing so far; the three deep ones above replace it.

`keepbuf` is a model of its own. Recall's daemon has no memory that outlives it, and a variable added there multiplies some 90 configurations; sessions has no file.

TLC found one rule I had not thought of: a successor that finds the size committed already, because its predecessor's commit landed and only the answer was lost, must still clear the entry (`neg-covered-kept`). Without that, a second crash raises the size over a later truncate.

## Where things are

- Design: `docs/design/kept-buffers.md`, a page of its own, as `file-frontend-ops.md` has 3 KB left. `lost-writes.md` is corrected and has a new section, "What the rules leave open".
- Measurement: `spikes/kept-buffers`.
- Build plan: the item "Write-back buffers that outlive the daemon" in `docs/checklist/phase-6-restarts.md`, seven commits with their tests. The size rule is the item "A size from before a loss fails too".
- Every negative of `keepbuf` is an open row on that item in `scripts/model-rules.tsv`: the build owes its plant.

## Open questions

- **A daemon that dies on what a buffer holds** dies again at each start. The mounter backs off past the lease, which ends it. A systemd unit that restarts every second renews the session each time, so nothing ends it. A count of starts per generation would.
- **A restart in time.** The buffers live as long as the lease, 10 s from the last renewal. How often a real node's daemon is back in time, a pulled image and a slow start included, is not measured.
- **Who pays for the memory after a crash.** The memfd's pages stay charged to the control group that touched them first. What Kubernetes does with that when the mounter's container restarts is not looked at.
- **The bound of 8,192 files** is from the buffer's size, not from a workload.

## What I could not check

- **arm64.** The order of stores rests on an argument there (a kill falls between two instructions, and the kernel orders the exit before the successor's reads). `spikes/kept-buffers` takes 20 s to run on such a machine; do that before the build.
- **The model leaves out**, by name in its header: a predecessor that still runs (the POSIX lock stands for that, and the spike tried it), the size kept after a refused flush while a writer's handle is open, and that a kept buffer is flushed in the end (no liveness property).
- **No conformance**, as there is no code: the spec follows my reading of `writeback.go`, `io.go` and `adopt.go`.
- The kernel's side of the size rule is read in Linux 6.18's source (`fuse_permission`, `fuse_file_llseek`), not tried on a mount.
- PostgreSQL's window between the panic and its backends' stop is from what I know of it, not measured.
- systemd's descriptor store: only what `spikes/fuse-restart` found. The repository has no code for it.
- `govulncheck` was skipped, as its database is not reachable from here.
