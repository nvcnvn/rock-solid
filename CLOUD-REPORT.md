NOT READY, interim: lint and the recall conformance check fail on the branch alone; both have a small fix on this branch

1. Lint: `docs/checklist/phase-6-testing.md` is 62,106 bytes, over the 61,440 `scripts/sizes.sh` allows. The base faf6c4bc passes. The first trial commit moves one item to `phase-6-truncate.md`; lint then passes.
2. Conformance, `RUN='TestConformRecallMixed$' FIRST=0 COUNT=40 scripts/conform.sh`, which is in the gate's window: recall-mixed-0-2, recall-mixed-1 and recall-mixed-11-3 find no step, of the first 15 traces run. The undoing of a failed direct write has no trace record, so the recall model still holds the undone writes at the node's next commit. The second trial commit records it and ends the lines there; its run over the gate's window is going on.

First seeds drawn: `internal/fsclient` 779220853 (300 of each test), `internal/node` 661429952 (100 of each), conformance 640108601 (30).
No seeded test has failed so far. More is running.
