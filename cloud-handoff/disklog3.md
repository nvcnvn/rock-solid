# Lane disklog, second fix round for B and C, and the old I/O error
Read $S/brief-common.md (S = /tmp/claude-0/s/292601881016/scratchpad), the part "ROUND 3: B and C" of $S/review-disklog-3.txt whole, then $S/disklog2-handoff.md (sections A2, B, C), $S/lessons/disklog*-*.md, then only the code each finding touches.
Worktree $S/disklog, branch wip/disklog, at 25f2c0a5d. First move it: the branch becomes the tip of wip/disklog-a (never change that branch) with 00558cd2a and 25f2c0a5d cherry-picked on top; settle the conflicts by meaning, the recovery rules overlap.
The reviewer's tests are in $S/review-disklog-3-tests.patch, and trial fixes of one condition each in the report; they are leads, not answers. For each, ask what else has the same shape before you take it.
1. **B:** F1 as wip/disklog-a already settles it: show that the reviewer's F1 tests and all 496 layouts pass, three starts each. F2: a bad free block beside a bad slot-segment head. F4: the error names what is true (a free block that takes neither read nor write), and the operator pages say what to do with that disk.
   Fold these into B's commit; it stays one commit and its message is corrected.
2. **C:** F3: nothing a header with a bad checksum says is believed unless a second thing agrees. List each field C takes from such a header and what now checks it. Fold into C's commit.
3. **F6:** each of the 11 conditions no test holds gets a test that breaks without it, or goes.
4. **F5, a commit of its own:** one bad block in the first 1 MiB of a recently opened segment whose first record is a whole chunk refuses every start with a bare "I/O error". Old, on main too, and the likeliest of all. A bad block costs what lies in it and no more; an error that stays names the block.
5. The two silent lives 6130222 and 6130261 (RV_FREE=1 RV_ROT=1) and 6120791: trace them. If the disk cannot know, say so with the argument in disk-recovery.md; if it can, it is a bug, a commit of its own.
Before you call it done: the walk, the 12 shapes, the review's lives (15,000, a third RV_HOSTS=1 RV_MIX=1), and the disks of 05fb4e19f and main, all with at least three starts in a row. Then the final checks of brief-common.
If fixing one of these opens another refusal or loss that you cannot close with a small rule, stop and say so: leaving B or C out is a fair answer.
Handoff: $S/disklog3-handoff.md; lessons: $S/lessons/disklog3-author.md.
