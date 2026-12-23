# Interim results: checks and second review of cloud/base-untoldloss-2 (tip eae4e9f39)

| Check | Result |
|---|---|
| internal/fsclient, whole | pass, 977 s |
| internal/frontend/fuse, whole | pass, 12 s |
| internal/ops, whole | pass, 4 s |
| cmd/rock-solid, whole | pass, 319 s |
| internal/node, whole | **FAIL**, 422 s: TestAStoppedClientProcessResumesWithItsLocksLeft and TestMountsWriteBackUnderTheLeadersGrants, both seed 17: a read fails EIO, which invWbErrno (internal/node/nodes_wb_test.go:45) does not allow |
| fuse-review.sh kernel (CI=true) | pass, 387 s, 93 tests and subtests, none skipped |
| lint.sh, MODEL_GATE_BASE=8d91c2418 | pass (govulncheck's host is refused here) |
| 300 seeds of each seeded test of internal/fsclient | 17 pass, 4 **FAIL**: CLOUD-REPORT.md |

Those two tests alone: pass at 8d91c2418 and d7599103, fail at 5849657a, 74267657c and eae4e9f39, so 5849657a brings the failure in.

Found so far, each run on kernel 6.18 or in internal/fsclient/review494_test.go:

- 74267657c: PostgreSQL never ends the loss by itself when the file is a segment of a table over 1 GB. The checkpoint asks segment 0's size
  before it writes to segment 1, gets EIO and fails before any fsync, again every second. A restart ends it.
- 5849657a, widened by eae4e9f39: a removal or a rename over the file lets a handle still open read the old bytes; since eae4e9f39 its fsync returns 0 too.
  A stale link count (a hard link made on another node) forgets the loss of a file that still has a name.
- eae4e9f39: a writer told by its own fsync goes on failing its reads while a reader that opened the file beside the loss keeps it open.
- The guide: an idle PostgreSQL makes no checkpoint, so the wait has no bound; data_sync_retry=on loses the rows silently; SQLite's -shm file is never synced.

Rules undone one at a time: 12 of 16 fail a test of the branch. No cache time while a loss is unreported (attrs.go:641) and no size
for an untold writer (losses.go:102) can be undone with all of internal/fsclient passing; review494_test.go catches both. Two more running.
300 seeds: the adoption runs writing back, copying and closing silently, the mounts' run writing back and the lapse run pass.
