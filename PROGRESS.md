# Interim results: checks and second review of cloud/base-untoldloss-2 (tip eae4e9f39)

| Check | Result |
|---|---|
| internal/fsclient, whole | pass, 977 s |
| internal/frontend/fuse, whole | pass, 12 s |
| internal/ops, whole | pass, 4 s |
| cmd/rock-solid, whole | pass, 319 s |
| internal/node, whole | **FAIL**, 422 s: TestAStoppedClientProcessResumesWithItsLocksLeft and TestMountsWriteBackUnderTheLeadersGrants, both seed 17: a read fails EIO, which invWbErrno (internal/node/nodes_wb_test.go:45) does not allow |
| fuse-review.sh kernel, lint, 300 seeds | running |

Those two tests alone: pass at 8d91c2418 and d7599103, fail at 5849657a, 74267657c and eae4e9f39.
So the failure comes in with 5849657a, a commit of the other review.
