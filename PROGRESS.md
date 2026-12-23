# checks-h, interim

Interim results; CLOUD-REPORT.md in the last commit replaces them.

- lint with MODEL_GATE_BASE=7d0285cb1: passed.
- The first commit alone: builds, its own tests pass.
- BLOCKING, commit 1 (#419), run: after the second give-up of a PG whose two up disks each passed a different lost record,
  the disks hold different bytes under one version, nothing is unfound or lacking, and a block reads 11, 14, 11 as the primary moves.
  `go test -run 'TestReviewCopiesAgreeAfterASecondGiveUp|TestReviewASecondGiveUpKeepsTheWholeCopy' ./internal/chunkstore`
- MINOR, commit 2 (#405), run: `inspect` names a given-up record only before the node's start gave it up, never after.
  `go test -run TestReviewInspectNamesARecordTheNodeGaveUp ./cmd/rock-solid`
- The first give-up returned no wrong byte with status OK in any of the 64 pairs of lost records.
