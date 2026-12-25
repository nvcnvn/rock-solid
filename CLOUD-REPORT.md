RUNNING. So far: drives (#544 #532) DO NOT LAND yet: a fixed-seed test of internal/node fails; pool (#536 #542) LAND; cleaner (#543) LAND. Checks still run.

A draft; the findings are in the review tests on this branch and in the final report to come.

BLOCKING, run: `go test ./internal/node -run '^TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom$'` fails from 431fcb6ab (#544) on and passes
at its parent 4ef702f5a and on main 5ceeef18d. The product is not at fault: the test's four fixed seeds no longer make a write wait.
