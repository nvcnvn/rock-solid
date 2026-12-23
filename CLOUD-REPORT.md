# Review of cloud/base-swarm, af473ebdd (the 4 commits above 5f15d7422)

**Verdict: FIX.** The run is a good one: 200 fresh seeds without a false alarm, deterministic, and it finds bugs planted in the lock, the
fsync, the store and the session wait. But it can be green for a wrong reason in two ways, both with a small fix:
an invariant that breaks after the run settled is never reported, and what the commit job's `fdatasync` answered is
often never read again.

Machine: 4 CPUs, 15 GB. "Run" means I ran it, "read" that I only read the code. Test and plant commits of this branch start with
"review:" and never land.

## Findings

1. **BLOCKING, run. A failure after the run settled is swallowed.** `internal/node/swarm_run_test.go:210-258`: `run()` last calls `inv.Check()`
   inside `settle()`. The probe, the wait for the purges (up to `purgeWithin`) and the last checks come after, and the function returns nil
   without a last `inv.Check()`. So a purger's punch without its lease, a reply the kernel refuses or a node's wrong voter,
   recorded in that time, leaves the test green. The purge run (`nodes_purge_test.go:347`) and the write-back run
   (`nodes_wb_test.go:709`) both check at their end.
   Replay: `go test ./internal/node -run '^TestReviewSwarmReportsAnInvariantBrokenAfterItSettled$'` (fails 3 of 3 invariants).
   Fix: end `run()` with `return w.inv.Check()`, and join it to the errors returned after `settle()`. Seeds 0 to 39 pass with that check added.
2. **BLOCKING, run. The commit job seldom reads back what `fdatasync` answered.** `internal/node/swarm_files_test.go:192` and `:222`: a writer reads its
   file once, just after its open, then writes and syncs until the run ends; a reader's read is checked only after a writer's machine
   died (`settledAt`). At the end nobody reads. Over seeds 0 to 39: 22 have the job, 6 of those only readers and so no fsync at all; of the
   16 that sync, 8 make over 100 fsyncs and check 3 reads or fewer (seed 35: 2,749 fsyncs, 3 reads; seed 28: 1,254 and 2).
   With the books changed at half time to hold a synced write the file lacks, 6 of those 16 runs stay green (7, 20, 22, 32, 35, 36).
   Replay: `go test ./internal/node -run '^TestReviewSwarmNoticesALostSyncedWrite$' -seed 35`.
   Fix: once settled, read each commit file whole through both mounts and hold it to `synced` (`readSynced` in
   `review_swarm_readback_test.go`); it passes on seeds 0 to 39. It caught nothing more with the plants I tried (13, commits-on-own-log,
   recovers-nothing), so the gap is shown by the changed books alone. Also see that a run which draws the job has a writer: only even slots write.
3. **MINOR, run. Two counts that should show a check took effect cannot be 0.** `closes` counts every job's closes and the setup's, `names` every
   open and create. The 25 seeds of 0 to 39 without the file job count at least 242 closes, the 24 without the names job at least 255 names.
   So `short()` (`swarm_run_test.go:301`) would not notice a file or names job that did nothing. Fix: count the reads that
   `CloseToOpen` held to an earlier close, and the calls of the names job. (Today both do work: 33,869 such reads in 15 seeds.)
4. **MINOR, run. The exception for #476 is wider than its text.** `replacedBeside` (`swarm_open_test.go:42`) also takes a rename that failed, most often
   with ENOENT, which replaced nothing. On 20 of the fresh seeds that skip calls, asking for a rename that succeeded, failed EIO or never returned
   cuts the skips from 574 to 432 with all 20 green (seed 20025: 23 to 0). With `-swarm.open` only 1 of those 20 fails (20026), so most of what is
   skipped was no bug.
5. **MINOR, read. The older node runs lost a little of one check.** `nodes_run_test.go:737` (55a98191f) now accepts a disk the run slowed being down as
   `DownSlow`. `slowed` is set in every nodes run, one seed in 3, not only in the swarm run as the commit message says ("both off in the
   runs there are"). Fix: let only the swarm run set it, or say so in the message.
6. **MINOR, read. The "took effect" of a link is a little generous.** `hit` counts a link as lost though it was cut already or an end was down:
   14 of 85 in seeds 0 to 39 (run). A second cut of the same link also heals when the first is due (`step`), so the plan's printed length can be wrong.
7. **MINOR, read. An answer Porcupine cannot give in 10 s passes** (`swarm_names_test.go:152`, `!= Illegal`) and is not counted.
   It did not happen in seeds 0 to 39. Fix: fail, or count it.
8. **MINOR, read. Files that mix topics.** `swarm_jobs_test.go` holds what drives every process, the names job's calls, the whole log job and its
   model, and the printing of calls; `swarm_files_test.go` the file job and the commit job. Better: a file per job, each with
   its check. All are under 1,000 lines (405 at most); `internal/fsclient/mount.go` is at 997 and `locks.go` at 986, so the next line there needs a split.
9. **MINOR, run. `scripts/seeds.sh` runs it at 2.4 to 3.6 times its CPU.** One seed keeps up to 1.27 GB live after a collection, over the script's
   `GOMEMLIMIT=1GiB`, so the collector never rests: the 40 seeds took 656 s of CPU there (220 s of wall time, 2 processes) against about 176 s with no limit.
   Seeds 15 to 19: 71 s of CPU at 1 GiB, 20 s at 3 GiB. More than half of what a seed allocates is the nodes' buffer pools (`sim.NewPool`, 1.48 GB). The
   write-back run is no better (1.88 GB live), so this is not new. Fix: smaller pools for the nodes without a mount, or a higher limit for these
   tests; and take the 95 of `seed-times.tsv` again from a hosted run.
10. **MINOR, run. testing.md says too much and too little.** See answer 7.

## Answers

1. **Green for a wrong reason?** Yes, findings 1 to 4. The rest holds up. Seeds 0 to 39, no run ended early (all about 117 to 120 simulated seconds),
   no call swallowed:

   | Fault | Planned | Took effect | Seeds | While a call waited |
   | --- | --- | --- | --- | --- |
   | daemon killed | 71 | 55 | 16 | 67 |
   | machine dies | 57 | 52 | 21 | 51 |
   | storage node crashes | 30 | 26 | 11 | 28 |
   | voter crashes | 71 | 65 | 20 | 67 |
   | link lost | 88 | 85 (14 changed little) | 20 | 79 |
   | voter cut off | 42 | 37 | 14 | 33 |
   | everything restarts | 42 | 41 | 15 | 39 |

   The last column counts those due, also the few that hit a node already down.

   | Job | Seeds | What it did | What was compared |
   | --- | --- | --- | --- |
   | log | 16 | 34,339 locks, 2,958 handed to the other mount (13 seeds), 28,395 appends kept | 31,319 reads |
   | names | 16 | 18,581 creates, 8,661 renames and 12,278 unlinks that succeeded | every call placed in one order, but 692 skipped for #476 (14 seeds) |
   | file | 15 | 14,970 writes | 33,869 reads held to an earlier close, 16,092 of them to one of another group of processes |
   | commit | 22 (16 with a writer) | 15,286 fsyncs | 647 reads, 602 of them after a machine's death, in 6 seeds |

   Of 491,095 calls 59 were excused for EIO and 5,940 for ENOSPC, 5,641 of those in seed 17 (11% of its calls). 73 adoptions in 22 seeds, 12 past their lease.
   The checks over all seeds (`short`, the excused share) run only when no seed flag is set, so in `go test` over 16 seeds and not in a gate's sharded seeds.
2. **Does it find bugs?** Seeds 0 to 24, one process a seed. "Reached" is the seeds where the planted line changed what the code did.

   | Planted bug | Seen by | Reached | How it shows |
   | --- | --- | --- | --- |
   | frees-first (author's) | 10 | | a log record missing under the lock |
   | commits-on-own-log (author's) | 5 | | a read misses a synced write |
   | recovers-nothing (author's) | 5 | | a call never returns |
   | 2: fsync and close commit nothing | 25 | 25 | a commit file reads 0 bytes |
   | 3: the store answers before its log holds the write | 25 | 25 | a commit file reads zeros |
   | 13: only fsync and fdatasync commit nothing | 10 | not counted | a read misses a synced write |
   | 9: a lock ignores another session's live key | 9 | 18 | two holders of the log's lock |
   | 8: a session is fenced 2 s after its last renewal | 2 | 25 | two holders of the log's lock |
   | 10: a restarted daemon does not report a lost write | 1 | 3 | a read misses a synced write |
   | 1: an open always keeps the kernel's cache | 0 | 25 | |
   | 4: a primary serves reads without its lease | 0 | 23 | |
   | 5: a member ignores a write's session fence | 0 | not known: counted at every write | |
   | 6: a primary is active before every member answered | 0 | 25 | |
   | 7: a rename does not check what it replaces | 0 | 11 | |
   | 11: a restarted daemon forgets its locks | 0 | 5 | |
   | 12: a read does not wait for a write sent before it | 0 | 8 | |

   The three rates of the author hold exactly. Numbers 1 to 13 are `RSMUT` in this branch: `RSMUT=9 go test ./internal/node -run
   '^TestTheSwarmRunKeepsItsInvariants$' -seed 2`. An unseen bug may be harmless where it was reached: for 1 the kernel checks the attributes at each read
   and drops its pages itself. I did not settle that for the others.
3. **Honest?** Yes. Seeds 20000 to 20199: 200 of 200 pass, so there is no failure to judge.
4. **Deterministic?** Yes. Seeds 2, 7, 10, 19 and 20007: the hash over every call, its times and its answers, and the steps, are the same in two runs with
   GOMAXPROCS=1, one with 4 and one under `-race` with 3. No race was reported.
5. **Older runs?** They check what they did, but for finding 5. I compared the moved lines and found no other check gone. All 16 other
   seeded node runs of `scripts/seeds.sh` print the same log at 5f15d7422 and at the tip, seeds 0 and 1 each. Product code: `mount.go:425` hands a mount's
   planted bugs to the machine it makes, and `locks.go` adds one setter for a test's plant; both change nothing
   without a plant. They are right, and needed, as a mount makes its machine only at its first session. The two setters in `replica_lease.go` are the same.
6. **Cost.** 4.4 s of CPU a seed on average here, 5.1 s of wall time in the middle and 26.6 s at most with three side by side; up to 1.9 GB
   for one seed and 3.0 GB for five in one process without a memory limit. The 40 seeds are about 176 s of CPU here, 656 s under the
   limit of `seeds.sh` (finding 9), against the 95 of `seed-times.tsv`. Both are small beside that list's total of 47,036, so it fits the gate.
   `-swarm.reduce` works: seed 2 with frees-first comes down to one fault, the leader cut off for 5.9 s.
7. **Docs.** `testing.md`, "The swarm run", is plain and mostly true. Not true today: "What it answered is read back" (finding 2) and, for the file and names jobs,
   that the test fails when a check never took effect (finding 3). It should also say that those checks over all seeds run in `go test` only.
   "What it does not find yet" names three bugs; it could add those of the table above that were reached and not seen, first 4, 6 and 11.

## Checks

| Check, at af473ebdd | Result | Time here |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=5f15d7422 | pass (govulncheck skipped) | 13 min 39 s |
| `scripts/fault-cost.sh` | pass; `node-reboot` was out of margin over the first seeds and within it over 72 | 288 s |
| `internal/sim/...` | pass | 133 s |
| `internal/fsclient` | pass | 43 min beside other runs, 23 min of CPU |
| `internal/node` | pass, whole and alone (note) | 11 min 45 s, 8.3 GB at most; at 5f15d7422 it passes in 11 min 18 s with 8.0 GB |
| `internal/chunkstore` | pass in 8 parts, all 1,102 tests and fuzz seeds (note) | about 35 min, 2 to 3 parts at once |
| `cmd/rock-solid` | pass | 318 s |
| `internal/meta`, `ops`, `csi`, `frontend/fuse`, `loop/...`, `disklog`, `driver/tcp`, `driver/uring`, `lease`, `raftshard`, `chunkstore/storetest` | pass | |
| `internal/lsm` | pass | 32 min beside other runs |
| `tools/filehist`, `fuselayers`, `maelstrom`, `recalldata` | pass | |
| `scripts/seeds.sh TestTheSwarmRunKeepsItsInvariants`, JOBS=2 | 40 pass | 220 s |
| swarm run, seeds 20000 to 20199 | 200 pass | 5 min |
| swarm run with both fixes of findings 1 and 2 as a test, seeds 0 to 39 | 40 pass | |

Note: my first runs of `internal/node` and `internal/chunkstore` as one process were killed for lack of memory (6.5 and 8.8 GB, my other runs beside them), with
no test failed until then. `internal/node` I then ran again whole. `internal/chunkstore` I ran in parts split by test name with `GOMEMLIMIT=2500MiB`,
so it did not run here to its end as one plain `go test`.
No test failed, so nothing was compared three times with 5f15d7422.

## Not checked

- Whether the unseen bugs 4 to 7, 11 and 12 did harm in the runs that reached them, or were harmless there.
- The kernel's side of the new create, unlink and rename calls (`internal/sim/fusenames.go`) against a real kernel: I read it and ran its tests.
- The seed's time on the gate's own runners.
