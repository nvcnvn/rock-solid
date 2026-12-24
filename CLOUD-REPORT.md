RUNNING: the work is done in nine commits on cloud/base-stack2; the last seeds and purge/recall `ci` configurations still run, and nothing of this branch has failed.

Passed so far: lint (with `internal/meta/ctlhost.go` one line shorter: the base has it at 1,001 lines, which `scripts/sizes.sh` refuses), `internal/fsclient`,
`frontend/fuse`, `meta`, `node`, `cmd/rock-solid`, `tools`, every negative configuration, the recall and purge plants, and conformance but for
`purge-truncate-35` (line 237) and `purge-truncate-39` (line 92), which fail at the same lines on the base with byte-identical traces.
