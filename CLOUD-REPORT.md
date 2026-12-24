READY PART 1: the review's M2 to M5 and the false sentence are one commit that can land alone, on cloud/base-batch1225m. The fix of #541 is still being worked on and comes on cloud/wake541-b, on top of that commit.

# What part 1 holds

- M2: `TestANodeIsSentNeitherTableWhileTheSessionTableHasNoBuffer` (internal/meta/restore_test.go). It fails with either of the two exits in `internal/meta/ctlhost.go` taken out (run, both).
- M3: the #508 excuse asks the pwrite's error, and excuses no other error beside it but another ENOSPC (cmd/rock-solid/mounts_linux_test.go).
- M4: a restore during a rolling upgrade, in docs/design/safe-operations.md and docs/operator/how-to/backup.md.
- M5: `standing` asks for a leader before it exports.
- The sentence on what an old interval orders, in the design and in the comment of models/voldel/voldel.tla, says what is true today. No step of the model changes.

# Checks of part 1

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE at the base | pass, the model gate's voldel path costs and the vulnerability check included |
| `go test ./internal/meta` | pass in 112 s |
| `go test ./internal/node -run 'TestARestoredVolumeKeepsItsChunks\|TestAVolumeBeingDeletedInTheExport'` | pass in 22 s |
| `TestAMountOnEachOfTwoNodesKeepsCloseToOpenAcrossAPauseAndAKill` on a real FUSE mount, once | pass in 38 s |

No note was in the mailbox. Not run for part 1: whole internal/node, seeds, conformance; no product code changes.
