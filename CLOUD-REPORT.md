RUNNING. Handoff from the cloud coordinator to a new coordinator session on the Mac. State of 2026-12-26, 02:50 UTC (09:50 +07).

This page and `cloud-handoff/` are the last commit of `claude/cool-knuth-i9xqca`; drop every commit that touches only them before landing. The cloud session goes on working and pushes
here, so fetch before you act and read this page again. `$S` in the files of `cloud-handoff/` is a folder of the cloud machine that you can't reach; what matters of it is in that folder.

# Do first
1. **Do not ship batch1225z (w, x, y, z; `05fb4e19f`), nor resume the old "Checklist run" session, which was about to.** Its commit `8f15ffc19` (#405) can lose an acknowledged write with no word, which main does not do:
   two log headers unreadable at a start, and a power cut in that start. The repair is `8abb982d7`; its review is done and says DO NOT LAND as it is (below). Set the lane's note to that.
2. Read the project's handoff folder, newest first: `resume-2026-12-25b.md` and `later.md`. They hold what this page can't know.
3. See what the power cut left: `git worktree list`, `git status` in each. Only on the Mac, never pushed: `nextup` (dd6863bfc), `batch1225aa` (3517dcc7c), and the session `pagesz` that was moving peering in pages onto z (branch `pagesjoin`,
   brief `brief-pagesz.md`, stopped about 15 minutes in). The scratchpad under /private/tmp may be gone after the restart; commits are safe in the repository.
4. The runners: `scripts/dev/rs-ci.sh status`, and `up` if the VM is down. A probe job waits for `rs-mac`: https://github.com/nvcnvn/rock-solid/actions/runs/51883842655

# Who does what, so nothing is done twice
| Cloud session (keeps going) | Mac session |
|---|---|
| disklog: the repair of `8abb982d7`, its second review, then #531 and #559 with their review's findings | landing: everything that needs `lane.py ship` and `land.sh` |
| fsclient: #556 and #550 with their reviews' findings, and the review of that lane | #551, #524, #553, peering in pages (#466, #490), #454, the two unfiled bugs below |

If the cloud session has pushed nothing here for three hours, take its half over too: the briefs are `cloud-handoff/disklog.md` and `fsclient.md`.

# State of each piece
| Piece | Commits | Verdict | Left to do |
|---|---|---|---|
| z | `05fb4e19f`, 42 commits on be0e73cf8 | waits for the disk log repair | Its owed model checks are done: all 379 configurations its models affect have passed. Passes are cached at GitHub, and the repair changes no model, so they stand. |
| disk log, data loss | `8abb982d7` on z | DO NOT LAND as it is | It loses nothing silently in 15,000 damaged-disk histories (z: 11). Two regressions against z, both small: a start names records lost that never existed, and starts after thousands of bad blocks take over 20 s. An author is on them, brief `disklog2.md`; the amended commit is what the landing waits for. `review-disklog.txt`. |
| #531, #559 | `5095b67e2^..66983feba` | LAND, with follow-ups | goes on top of the repair; `cloud/review-logjoin` |
| #556 | `9c07aa929`, `76bb8e83e` | LAND | on this branch, with fixes for the two older losses of synced writes its review found |
| #550 | `5d522e527^..8025d09e3` | blocker repaired here, not reviewed | on this branch, with the repair and the review's follow-ups |
| #553 | `12bf62519`, `bee430dce` | LAND | follow-ups F1 to F5: `cloud/review-poolfix`. Seven of its tests are red on purpose. |
| #520, #524, #554 | `d4e4b8e0e`, `55a4674c3`, `71504144c` | LAND | a pool's split still leaves #524: call `LandCopy` where `splitOff` drops recoveries (tried by the reviewer), or leave #524 open; `cloud/review-refill2` |
| #551 | `a1d23b0de`, `ae3d653ec` | DO NOT LAND | ask that a write's entries lie in rising LSN order, else doubt (tried by the reviewer); `cloud/review-midpart` |
| #454 | `456e6e624` | DO NOT LAND | after a fence the mount refuses every change while a file stays open; needs design; `cloud/review-adoptfloor` |
| #466, #490 | `cloud/pagesjoin-c` | not reviewed | move it onto z, then review |
| sturdy seeds | `cloud/sturdyseeds` | part 1 ready | not reviewed; its last checks were running |

# Bugs with no issue yet
- **`O_DSYNC` and `close`:** a program that writes with `O_DSYNC` and never calls `fsync` can close a file cleanly though data another program wrote to it was lost. Script and replay: `cloud/sturdyseeds`, CLOUD-REPORT.md. The cure needs one more bit of saved state.
- **Truncate to the size a file has:** unsynced bytes that a crash left past the end can show after it, on main too. Nothing synced is lost. The obvious cure puts a purge on every such truncate. `fsclient2-handoff.md`, step 0.
- **A disk that opened is refused later** ("log corrupt"), on main too, in 1 to 2% of the review's damaged-disk histories; in a silent form an old record is replayed behind a new write. With the cloud session, after the repair. `review-disklog.txt`, findings 3 and 4.
- **A rotted newest header behind a record with bad data:** an acknowledged record is gone with no word, on main too. With the cloud session. Finding 5.

# This branch
`claude/cool-knuth-i9xqca` = z, then #556 and #550 with their fixes, and `8abb982d7`. It is a backup and a place to pick from, not a branch to land: neither lane has passed its review.

# What the cloud session changed outside its machine
It pushed this branch and started `try` runs of model checks at `05fb4e19f` on hosted runners, plus the one probe on `rs-mac`. No issue, comment, pull request or gate.
