# The whole-cluster swarm run: the review's findings fixed

Branch `cloud/swarm-2`, six commits on 5b5a3237 (gate/goodbye) and this report. The machine: 4 CPUs, 15 GB.

| Commit | What |
| --- | --- |
| sim: a mount's processes create, unlink and rename files | as reviewed |
| sim/metamorphic: Reduce takes any slice | as reviewed |
| node tests: the simulated mount and the voters in files of their own | rebased, finding 5 |
| node tests: the stopped leader's and the fenced voter's run check their invariants at their end | finding 1, elsewhere |
| node tests: only a storage node's buffer pool holds what a device needs | finding 9 |
| node: one seeded run of the whole cluster, its faults and settings drawn per seed | the rest, the fifth commit and both doc commits |

**The rebase.** The split of 9aa01e502 stays. `simMount` (`nodes_mount_test.go`) took from `nodes_wb_mount_test.go` what both runs need, with `wbBye`,
`Quit`, `Lives` and `Owing` as 0ef9274a4 has them; what only the write-back run looks at stays there. The write-back, clean stop, resume, stopped storage and
stopped client runs print the same logs, line for line, at 5b5a3237 and after the move, and again after the smaller pools.

## Findings

| # | Fixed how | Test |
| --- | --- | --- |
| 1 | `run` checks every invariant after everything else (`play`). Two other seeded runs of the package had a wider hole, checking no invariant after their setup: `TestNodesRunAStoppedLeadersSuccessorMarksNoLiveDiskDown` and `TestNodesRunAFencedVoterFirstInANodesListMarksNoLiveDiskDown`. Both check now. The rest end with a check. | `TestTheSwarmRunSeesWhatBreaksAtItsEnd`; the reviewer's test passes |
| 2 | `readSynced`: once settled, each commit file is read whole through both mounts, from the kernel's pages and again from the disks. A draw with the commit job has a writer. | the same test; `TestTheSwarmRunDrawsEveryFeature`; the reviewer's six green seeds (7, 20, 22, 32, 35, 36) now fail with the books changed |
| 3 | `closeReads` counts the file job's reads held to an earlier close, `names` only the names job's calls | `short()` over the default seeds |
| 4 | Only a rename that succeeded, failed EIO or never returned excuses an ENOENT. Seeds 0 to 39 skip 528 calls, 692 before. To delete it: the row, `issue476`, `replacedBeside` and its `if`. | the seeds |
| 5 | Only the swarm run sets `slowDown`, without which a disk marked down as slow fails a nodes run as it did | the nodes runs |
| 6 | A cut link cut again stays cut for the longer of both and counts once; one with an end down is cut but not counted; a restart counts if it hit a node | the seeds |
| 7 | No answer within a minute fails the run | |
| 8 | A file per job, each with its check: `swarm_log`, `swarm_names`, `swarm_files`, `swarm_commit`; `swarm_jobs` drives them, `swarm_calls` prints | |
| 9 | Below | |
| 10 | testing.md rewritten where it was wrong: the read-back, the counts judged only in a plain `go test`, what is not found | |

**Finding 9.** Every node, the voters and the empty node 0 too, took 32 MiB and two devices' reserves, 90 MiB in all, at each start. Now a voter takes 8 MiB (its log's recovery
needs 4.5), a client's node no reserve, a storage node the reserve of its own devices. CPU of seeds 15 to 19, one process:

| | GOMEMLIMIT=1GiB | no limit |
| --- | --- | --- |
| before | 110 s | 19 s |
| after | 24 to 25 s | 21 s |

No schedule changed, so it helps every nodes run. The 40 seeds in `scripts/seeds.sh` take 185 s of CPU with its build, 656 s for the reviewer. The operator fixture is written
again for it: only pool figures change. The limit is as it was. The 95 of `seed-times.tsv` is still the author's: take it again from a hosted run.

## The fifth commit (the wait for a disk held down)

Its bound was right and its scope was not. It waited while a held disk stopped any group, and gave every call of the run up to 80 s more. Three planted bugs, node 6 held down:

| Planted | At the fifth commit | Now |
| --- | --- | --- |
| placement never refills the held disk's members | fails | fails |
| the refilled members never get their chunks | fails | fails |
| another group, with no held disk, stops for 30 s | **passes** | fails |

So a bug that stops a group for good was found, one that ends by itself was hidden. Now every call first has its 20 s. Only if each process still at work is at a file whose
own group is stopped with a held disk (a file of the run is one chunk, so one group) does the run wait on, 60 s at most, then 20 s for the calls. Tests:
`TestADiskHeldDownHidesNoOtherStop`, `TestTheSwarmRunWaitsOutADiskHeldDown`. Still hidden: a stop of the held group itself that ends within that time.

## The three bugs reached and never seen

| Bug | Where it was reached, seeds 0 to 24 | Done |
| --- | --- | --- |
| 4, reads without the lease | Harmless: at none of 1,122 such moments was another primary active in a newer interval. No fault cuts a storage node off while clients reach it. | One line in "What it does not find yet" |
| 6, active before every member answered | Not harmless everywhere: in 5 seeds the primary no longer led that interval before a member had persisted the decision. The run did not look. | `checkDecided`, looking every 200 us; finds it in 24 of 25 seeds |
| 11, a restarted daemon forgets its locks | Adopted with a lock listed in 5 seeds; once its process went on relying on the lock. No call showed it. | The log job asks its daemon for the lock it holds; finds it in 1 of 25 seeds (10) |

Bug 11 also showed that a plant set before each step missed a restarted daemon's first step, in which it adopts. Plants are now also set as a mount starts.

## Checks

On the final code. Other runs went beside each but `internal/node`.

| Check | Result | Time here |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=5b5a3237 | pass, govulncheck skipped | 413 s |
| `internal/node`, whole and alone | pass, 3.6 GB at most (the reviewer: 8.3 GB) | 582 s |
| `internal/sim/...` | pass, before the fixture's rewrite, which it does not read | 57 s |
| `internal/fsclient` | pass | 1,339 s |
| `cmd/rock-solid` | pass | 303 s |
| `scripts/seeds.sh TestTheSwarmRunKeepsItsInvariants`, 40 seeds, JOBS=2 | pass | 86 s |
| fresh seeds 30000 to 30199 | 200 pass | 401 s |
| more fresh seeds, 40000 to 40099 | 100 pass | 372 s |
| the two older runs of finding 1 in `scripts/seeds.sh`, 4 and 100 seeds | pass | 19 s |
| planted, seeds 0 to 24: frees-first, commits-on-own-log, recovers-nothing | 10, 5, 5, the author's rates | |
| planted: activates-early, forgets-locks | 24, 1 | |
| seeds 7, 10, 19 with GOMAXPROCS 1 and 4, seed 7 under `-race` | the same steps and counts, no race | |

No seed failed without a planted bug, so there is no product bug and no false alarm to report.

Not run: `internal/chunkstore`, which gains one test-only setter, and `scripts/fault-cost.sh`, as no fault or protocol path changes.
