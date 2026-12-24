# checks-h, interim

The final results are in CLOUD-REPORT.md; this file is the last interim state.

- Passed: lint, every package of check 2, fault-cost, pathcost, the scripted conformance traces, the first commit alone.
- Still running: the longer TLC configurations, the seeded tests, the conformance plants.
- BLOCKING, commit 1 (#419), run: after the second give-up of a PG whose two up disks each passed a different lost record,
  the disks hold different bytes under one version, nothing is unfound or lacking, and a block reads 11, 14, 11 as the primary moves.
  `go test -run 'TestReviewCopiesAgreeAfterASecondGiveUp|TestReviewASecondGiveUpKeepsTheWholeCopy' ./internal/chunkstore`
- MINOR, commit 2 (#405), run: `inspect` names a given-up record only before the node's start gave it up, never after.
  `go test -run TestReviewInspectNamesARecordTheNodeGaveUp ./cmd/rock-solid`
- MINOR, commit 2, run: a record that may lie at either of two places is logged as given up at both.
  `go test -run TestReviewOneLostRecordIsNamedAtOneBlock ./internal/disklog`
