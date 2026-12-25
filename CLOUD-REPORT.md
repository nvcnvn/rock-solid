READY. The pages (#466, #490) stand on cloud/base-batch1225v, with the review's five findings settled. #522's fix comes before them and can land alone: cloud/pagesfix6-part1, READY PART 1.

Take `cloud/pagesfix6-d`: the twelve commits below and this report. `cloud/pagesfix6`, `-b` and `-c` are earlier states. The mailbox had no note.

| Commit | What |
| --- | --- |
| d87ee02bc | peerpages: a model of peering's answers in pages and missing lists in parts |
| e56a15e1e | chunkstore, peerpages: a missing list that waited is not logged behind the PG's writes |
| ddfc4ae62 | docs: a disk whose log is full has a page of its own |
| 2557f1435 | chunkstore, peerpages: peering's answers come in pages and missing lists go in parts |
| a1c83b2f3 | sim: a machine's pass can take time |
| 0bf7938b2 | looptest: an I/O that finished during a long pass is not judged by the pass's length |
| 75d6896a9 | chunkstore: a pass of a disk's loop does one step of peering |
| a8ecd4d85 | chunkstore: a copy that counts after its pool split numbers the disk's answer anew |
| 8ee955bde | chunkstore: a page of a peering answer names the chunk it goes on behind |
| 21404a82d | chunkstore: a missing list costs what its chunks do, however many requests are outstanding |
| 7c8da80b0 | docs/operator: what a build that changes a wire stops while its first node is up |
| 1ba96d6f2 | fsclient tests: a scan and a count of the mounts' runs fit peering in pages |

## Findings

**1. #522 has a likelier way in than the issue names, and it is fixed too. (run)** A member's acknowledgment takes over a second, so the primary sends the list again, under a table it adopted meanwhile. The member lacks that table, so the copy waits while writes go on, and is then logged behind them. An acknowledged write is lost with every link in order and nothing restarted. `TestACopyOfAListThatWaitedForATableIsNotLoggedBehindAWrite` fails on the base.

**2. The way #522 names is ruled out by the control plane, as I read it. (read)** It needs a primary that restarts on a table older than the one it ran on. Since 9503b77be, which the base has, the leader sends none (epochs.md, Restarts). It would take a voter of an older release. I fixed it all the same: the rule is a few lines and does not lean on another one.

**3. The rule.** A member takes a list only of the newest peering it heard an ask of, and only acknowledges a copy of the last list it logged. The review's fix, dropping a lost peer's waiting lists, leaves finding 1 open, as no connection breaks there. In the model: a write after activation, `BeforeWrites`, `neg-list-twice`, `neg-older-list`.

**4. The rule hides two older ones.** An older list can no longer land between two pages, nor mix its parts with a newer one's. The answer's number still counts lists, as a second guard. `neg-silent-list`, `neg-two-decisions` and their tests turn the new rule off to show the old one.

**5. A PG's limit is about 80,000 chunks, not 100,000. (run)** The decision is the longest step: 0.38 to 0.62 s for 100,000 chunks that were all overwritten, past the half second a step may take. epochs.md and performance.md say 80,000 now, and 10 million small files on 3 disks instead of 13 (calculated from it).

## 1. Rebase

Two of the eight commits were in the base already and are left out: the link's queue limit (08ab52d8d) and the file for comparing traces (7c14d11f3).

| Conflict | Settled so |
| --- | --- |
| `replica.go`, `replica_test.go`: the base has a room per link (`LinkRoom`), the pages their sizes | Both. Copies take 12 MiB of a link at most, pages and parts about 1 MiB |
| `nodes_purge_test.go`: seeds of two planted bugs | The base's |
| `swarm_held_test.go`: seeds of the disk held down | The base's four, with its note on #514. They pass |
| `liveness_test.go`, `sizes.sh` | Both sides' lines; the smaller limits |

No conflict, but read against the pages:

- **One copy of a given-up chunk counts** (`chosen`): it reads each answer's decision and lost flag, which come from the last page. Only a logged list changes them, and that changes the answer's number.
- **A marker behind a lost record ends no doubt** (`keepDoubts`) and **`unbroken`** run as the store opens, before any page.

## 2. The review's findings

| Finding | What was done |
| --- | --- |
| 1 | #522, above |
| 2, a copy that counts after a split | As the review tried it |
| 3, a page names the chunk it goes on behind | As the review tried it; every page grows by 16 bytes. The model has no such step: its pages have fixed places |
| 4, a list's cost | One scan of the resend table a list. 25,000 chunks with 512 requests: 846 ms before, 38 ms now, for the whole pass. 100,000 chunks: 2.1 s before, 0.25 to 0.28 s now, with 0 or 512 requests |
| 5, upgrade.md | "builds after 2026-12-25", and that every PG with a disk of the first node stops until it is put back |

## 4. The restart

256 PGs, as a PG count is a power of two, three nodes, 700,000 chunks a member; node 1 leads every PG. The indexes were filled directly, not by writes. Time from the restart, of which 4 s are the restart wait:

| | PGs active | Links closed for a full queue |
| --- | --- | --- |
| Base | 0 of 256 after 60 s | 118 |
| With the pages | all after 9.2 s | 0 |

At 50,000 chunks, where whole answers fit: 6.5 s on the base, 5.2 s here. These and the times of finding 4 come from throwaway tests, not in the branch.

## Checks

Machine: 4 shared CPUs, 15 GB. First fresh seed 6041100. After the suites, only tests changed: one case in `peer_link_test.go` and the last commit. Those were run again.

| Check | Result | Time |
| --- | --- | --- |
| lint on the final commit, base at cloud/base-batch1225v | pass; no vulnerability check, its host is not reachable here | about 7 min |
| internal/chunkstore whole | 1,278 pass; 1 failed: a case of `peer_link_test.go` 128 bytes over its small link, as pages grew. Made smaller, it passes | 1,382 s |
| internal/node whole | 227 pass | 256 s |
| internal/sim, internal/loop | pass | 62 s |
| internal/meta, cmd/rock-solid whole; ops, raftshard, csi, frontend | pass | 263 s |
| internal/fsclient whole | 2 failed, no invariant broken: a scan for a planted bug and a count, both down to the seeds drawn. The last commit has the numbers; both pass | 375 s |
| 22 seeded chunkstore runs with restarts, splits or lost records, 500 fresh seeds each | 11,000 seeds pass | 3,754 s |
| Epoch conformance: scripted; resend seeds 0 to 39 and 20 fresh | pass | 1,161 s |
| The same: primary changes and replacements, seeds 0 to 39 and 20 fresh | pass | about 17 min |
| `scripts/models.sh ci peerpages` | 1,049,767 states; ten negatives break what they name | 55 s |
| epoch: ci-peering, ci-split and the five negatives on lists and activation. epoch.tla did not change | pass | 561 s |
| `pathcost.sh --check epoch`, `fault-cost.sh` | pass | 48 s |
| Each commit vets and keeps the size limits | yes, but for the last, which lint covers | |

## Left

- **For landing:** the pages' commit changes the messages between nodes. If it lands later than 2026-12-25, change the date in upgrade.md.
- A write or a recovery copy that an earlier run of the primary sent could wait for a table as the lists did. It needs the older table of finding 2, and epochs.md (Restarts) relies on the new interval against it. Read, not tried.
- The base's #514 (a chunk unfound while a disk is held down) comes up more often with the pages, as their author reported. Not measured again.
- Not run: peerpages' `deep` configuration with the new write, the conformance plants, fresh seeds of internal/node, the kernel tests, arm64, real disks and TCP, a cluster of two builds.
