# Lane disklog: what the review of the disk log found
Read $S/brief-common.md. Worktree $S/disklog, branch wip/disklog, at 05fb4e19f: a stack of 42 commits that waits to land on main.
The review is `git show origin/cloud/review-logjoin:CLOUD-REPORT.md` (read it whole) and its tests are on that branch in internal/disklog/review_*_test.go.
It read four commits that are not on your branch yet, 5095b67e2^..66983feba (#531, #559), but its finding 1 comes from the stack itself.
Read docs/design/disk-recovery.md first.

**Item 1, first and alone, on the stack as it is. Finding 1: an acknowledged write is gone with no word.** It is worse than main and holds up the landing.
From 8f15ffc19 (410a61f05 on older branches): PassLost writes a dead header with one LSN over two places; power goes with one of them landed; the next start ends
the log at a dead header of a record that is not lost, and the write whose place it was is neither lost nor in doubt. The review's direction is untried: a dead
header whose LSN is replayed marks a place that hid an unknown record. Beware TestANewRecordIsReplayedBesideADeadHeaderOfItsLSN. Look at every way the pair can be
cut, with three places as well as two, both commit depths, and a second cut in the start that repairs the first. A refusal to open or a needless doubt after a plain
power cut is no better than the bug: say what your fix costs there. Commit it, with its test and disk-recovery.md, as its own commit directly on 05fb4e19f.
**Item 2.** Cherry-pick 5095b67e2^..66983feba on top; keep their messages. Item 1 has to hold with them too.
**Item 3. Finding 2:** the write over a lost record is no longer one sector, so a cut that lands its last sector alone drops an acknowledged record.
**Item 4. Finding 3:** a disk is refused though each loss on it has a place of its own; the review's `case h.ents != nil: return 0` in rank is a lead, not proven. It must end seeds 9426115132 and 9426115241.
**Item 5. Finding 4:** a start reads every bad block of a chunk slot; the first bad block settles it.
**Item 6. Finding 6:** one line on docs/operator/how-to/upgrade.md about the format change, and a scripted test for each of the three rules of finding 7 that no test holds.
Finding 5 is a loud refusal that main has too: leave it, unless item 1's fix settles it.
Each of 3 to 5 is a commit of its own, after the four. Run also: TestATornAndRottedDiskOpensAtEveryStart and the review's many-lives and starts-cut runs, 500 fresh seeds each
(keep those runs as tests where they earn their time), all of internal/disklog, and internal/chunkstore's rot and lost-record runs, 100 fresh seeds each.
