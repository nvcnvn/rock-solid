READY. Yes, an fsync did lose writes silently: a bug of the product that main still has and this base already fixes (`6847328d`, #504). No commit that landed was refused to a program as a lasting error while its node kept its session: there the recording was wrong, and is corrected.

Land `cloud/fsyncrec-c`: one commit (`aa859b25`) on `cloud/growpast-wait14-b`. It changes what the client records for the check, not what the client does. Do not land `cloud/fsyncrec` (an early report only) or `-b` (the same change under the wrong author).

**For you to decide: land `6847328d` on main ahead of the stack?** Until then main answers 0 to an fsync whose writes are gone. It cherry-picks onto today's main without a conflict; there its two tests pass, and so does the recording that main fails without it. Nothing else was run on that combination.

Both seeds take another path on this base and pass here, before and after the change. They still fail on `growpast-f` and on main, so I followed them on `growpast-f`.

# 1. `recall-truncate-493540121-2`: the check is right, the product lost writes

The refused step is the answer of an FSYNC (line 177 of 180): no error, with writes no commit carried.

| Time, us | Step |
| --- | --- |
| 5,475,813 | client 9 has acknowledged writes up to byte 11,342,832; the file's committed size is 9,700,104. An FSYNC comes |
| 5,481,276 | it sends the commit. The answer is lost, it sends it again |
| 5,495,398 | the commit is refused, correctly: it did not land. The client reads the file's attributes again |
| 8,363,524 | client 9's session is fenced; it has not heard of it |
| 8,468,388 | the read finds no attributes: the file was freed. The client drops its claim on the writes and answers the FSYNC 0 |

- **What a program sees:** it keeps a file open whose last name was removed, writes, and calls fsync or close while its node is cut off long enough to be fenced. The call says 0; the writes are gone, with the file. A file that still has a name is not hit by this.
- **Main has it:** the same seed fails there (line 175 of 178), and `TestASyncOfAFreedFileReportsTheWritesLostWithIt` and `TestAReleaseOfAFreedFileCountsTheWritesLostWithIt`, copied to main, fail: "errno 0, want 5".
- **The fix is the one of #504:** the FSYNC then answers EIO. With that change alone on `growpast-f`, and on main, the recording passes. I wrote no second test: those two script the same order (writes, file freed, fsync).
- That the last name was removed is concluded from the attributes being gone, not seen in the recording, which has no unlink.

# 2. `recall-mixed-493540098-3`: the record is wrong

The refused step is "commit refused, nothing changed" (line 170 of 178).

| Time, us | Step |
| --- | --- |
| 4,192,446 | client 9 writes 8 bytes and unlocks the file, which starts a commit of the mount's own |
| 4,363,202 | it sends the commit, size 0 to 8. It lands, the answer is lost (`raft proposal dropped`), the client sends it again |
| 4,926,833 | client 11 commits over size 8, so the first copy had landed |
| 5,032,684 | the second copy is refused, as the size is no longer 0. Recorded as "changed nothing" |
| 5,198,702 | client 9's session is fenced |

- **Cause:** the store remembers the answer to a kernel's call by its key. A commit the mount makes itself has no key, so the second copy meets what the first one did.
- **What a program sees:** nothing, while its node keeps its session: the client reads the attributes again and commits from them. The new test has the unlock and a later fsync succeed, no loss counted and the right size.
- **If the node is fenced before that second commit,** the next fsync says EIO although the bytes landed (run once as a script, not kept). The client cannot know, and an error too many is the safe side. I left it.
- **Main has it:** the same seed fails at the same line.
- **The correction:** such a refusal is recorded as "outcome not known". With it alone on `growpast-f` the recording passes, and that line is the only one that differs.
- **Its sibling:** the settle of a gap has no key either and had the same wrong record. Both are in `internal/fsclient/senttwice_test.go`.
- **The check stays strict:** it refused the two new scripts before the correction and takes them now. It must still refuse two others, and does: a settle that landed recorded as "changed nothing", and an fsync that says 0 after a commit of unknown outcome and no other.

# Checks, on `aa859b25`

| Check | Result |
| --- | --- |
| Both recordings' seeds on this branch | pass |
| Recall traces, seeds 0 to 39 | 318 of 318 pass |
| Recall traces, 20 fresh seeds from 195312460 | 160 of 160 pass |
| Purge traces, seeds 0 to 39, and 20 fresh from 195312460 | 160 of 160 and 80 of 80 pass |
| `conform.sh plants recall` | 22 of 22 planted bugs refused |
| Whole `fsclient` | passes, 1,901 s |
| `node`, `cmd/rock-solid`, `frontend/fuse`, `driver/tcp`, `tools`, `internal/trace` | pass; `node` 632 s |
| 100 fresh seeds from 195312460 of each of 12 truncate, mixed, adoption and write-back runs | 1,200 pass, 2,602 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | fails on the base's own fault: `internal/chunkstore/pool_room_test.go` needs gofmt. With that file formatted in a copy, every check passes |

Not run: the recall ci and negative configurations, as no spec changed; `pathcost.sh --check` and `fault-cost.sh` beyond what lint runs, as the client sends nothing new; the plants of the other models.

# Left

- `pool_room_test.go` needs gofmt before this stack can pass the gate. I left it to its branch.
- `recall-mixed-26-2` passes, so its entry in `expected` of `conform.sh` can go; it is still there on this base.
- No note was in the mailbox at any look.
