# fsclient: handoff after items 1 and 6
Worktree $S/fsclient, branch wip/fsclient, two commits on a72aec502: ed529f92d (item 1), b78184fc4 (item 6). Items 2 to 5 are not started.

## Item 1, attrjoin findings 1 and 2 (ed529f92d)
- `Request` (fsclient.go) notes a handle's O_DIRECT from a WRITE's open flags, but no longer from a mapped page's (`mapped`, undo.go).
- `undoesWrite` is false for a mapped page: with the note alone, a page that failed marked the file (`failed`), and the next program's ftruncate
  through io_uring got EIO for nothing. TestAProgramsTruncateAfterAMappedPageFailedCuts failed so.
- Tests in undoshared_test.go: the review's two, and a table of handles opened with, without, and changed by fcntl either way.
- Doc: failed-direct-writes.md. guarantees.md stands: what can be lost there did not change, and it never listed this case.

## Item 6, cutanswer findings 1 and 2 and the raise (b78184fc4)
- `foreign()` (nodes.go) is also true for a record that answers a SETATTR, FALLOCATE, WRITE, FLUSH or FSYNC built again (`o.again`).
- Narrower than the review's `o.replayed && o.again` for every call. Read: an unlink or rename whose failed check a record answers after a second
  lost answer would have got EIO in place of its own errno; an O_TRUNC open would have kept claims its own cut ends.
- `tookLeft`: a call of this process that sets the size keeps the `since` it built, else the node showed its cut writes again
  (TestATruncateBuiltAgainEndsTheNodesClaimWhenItsRecordAnswers read 9 bytes of 3).
- A raise whose room was cut goes again by `recommit` (no replay ID) in place of `rerun`, for a resent WRITE too: with `rerun` a second round
  gave EIO (TestAWriteWhoseRaisesAreCutBeforeTheirRecordsAnswerFailsNever, run).
- Tests: recordlate_test.go. The raise's fault was only read by the review; the script shows it, and needs a hole below the size.
- Cost, counted by a throwaway test, only after both a failed check and a lost answer: truncate or raise 1 read; flush 2 reads and 1 Txn; utimes
  that carries writes 3 reads and 1 Txn.
- Doc: file-frontend.md, "Whoever stores attributes another node changed ...".
- Left out: the review's cutorders_test.go. With late copies added, 12,000 orders did not reach the fault with the fix out. Three seeds failed with
  and without the fix (8799, 9014, 11314): its other node extends over a dead node's uncommitted bytes with a raw Extend, which looks at no gap.
  I read that as a fault of the harness and did not prove it.

## For items 2 to 5
- 2: `tookLeft` (nodes.go) now has a condition around the `since` lines. The review's `n.busy == o` goes into that same condition.
- 3: scripts/conform.sh line 60. A run on this tip printed "listed as expected to fail, passed: recall-truncate-2-3". The issue's text was not read.
- 4: the tests are in `git show origin/cloud/review-attrjoin:internal/fsclient/reviewattrjoin_test.go`; its two of the mapped page are taken over.
- 5: not looked at. TestReviewPlantsOfALateTruncate in that file writes the traces.

## Not checked
- No round, no deep or ci TLC run, no real mount, no hosted runner. Of the packages that use fsclient, node and cmd/rock-solid
  were not tested, but for the fault-cost table, a run of internal/node; frontend/fuse and driver/tcp pass.
- Read, not fixed: a rename built again can be answered by an earlier copy's recorded failure (ENOTEMPTY), whose check index names another op of
  the new build. It then builds again, and could go round for as long as the name stays away.
- No trace covers a late copy: `refused` records FileRefused though a copy of that build may still land, so the recall check would refuse such a run.
