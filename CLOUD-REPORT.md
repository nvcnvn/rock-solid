RUNNING: seeds and TLC still go; so far nothing blocks landing

Review of part 2 of `cloud/base-refill524` (55a4674c3, 71504144c). Branch `cloud/review-refill2`, on 71504144c: tests and this report, no product code.

# Findings

1. **FOLLOW-UP, run: a pool's split still leaves the chunk unfound (#524).** `internal/chunkstore/replica.go:594`: `splitOff` drops the recoveries of a pool whose `pg_count` changed before `dropRecoveries` sees them, so
   `LandCopy` is never called. Replay: `go test ./internal/chunkstore -run 'TestReviewACopyLandsWhateverEndsItsInterval/split'`, red on this branch.
