RUNNING. As it stands: DO NOT LAND 8025d09e3 (the last commit) without one more condition; the eleven commits below it can land.

No mailbox note was found so far. The tests named here are in `internal/fsclient/reviewattrjoin_test.go`.

1. **BLOCKING, worse than the base.** `internal/fsclient/fsclient.go:665`: a mapped page's writeback takes the O_DIRECT mark off a handle, now also when it is refused.
   `TestAMappedPageRefusedForALeftLockKeepsTheHandleDirect` fails here and passes on the base.
2. **FOLLOW-UP, as on main.** The same line with no lock left behind: `TestAMappedPageWrittenBackBeforeAnUndoingCutsNothingCommitted` fails on main too.
