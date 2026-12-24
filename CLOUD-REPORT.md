RUNNING: FIX first, as far as found. Two tests of internal/fsclient fail at the tip and pass one commit before it.

- BLOCKING: `TestNoCommitRaisesTheNodesOwnTruncateOverALowerOne` and `TestALockHandsOverATruncatesSize` (`truncshown_test.go`) fail since 4657f4326.
- Base's, fails the gate all the same: `TestALossNotedByNobodyFailsTheMountsRuns`; its first seed 9 catches nothing now, seed 2 does.
- FOLLOW-UP: a dial made while the pool is full loses its message at once (`internal/driver/tcp/reviewbatchf_test.go`).
- FOLLOW-UP: no recording holds the recall check's rule for a settle that a truncate overtook (`internal/fsclient/reviewbatchf_test.go`).
