NOT READY, interim: lint and the recall conformance check fail on the branch alone; both have a small fix on this branch, the last of which is still being checked

1. Lint: `docs/checklist/phase-6-testing.md` is 62,106 bytes, over the 61,440 `scripts/sizes.sh` allows. The base faf6c4bc passes. The first trial commit moves one item to `phase-6-truncate.md`; lint then passes (914 s).
2. Conformance in the gate's own window, `RUN='TestConformRecallMixed$' FIRST=0 COUNT=40 scripts/conform.sh`: seeds 0, 1 and 11 find no step, and seed 34 breaks ExtensionNeverExposes once those are fixed. Both are the check's, not the daemon's: the undoing of a failed direct write had no trace record, and a write counted in one region of the model where it covers several. The second and third trial commits fix them; seeds 0, 1 and 34 pass, the windows 0 to 39 and 640108601 to 640108630 are running.

Purge traces: 640108625 (no verdict in 400 s) and 640108627 (no step for line 103) fail, on the base too, where 640108618 fails as well.
`internal/node` (744 s) and `internal/fsclient` (1,574 s) pass whole, and so does `pathcost.sh --check purge recall`.
First seeds drawn: `internal/fsclient` 779220853 (300 of each test), `internal/node` 661429952 (100 of each), conformance 640108601 (30).
No seeded test has failed so far, each having run at least a tenth of its seeds. More is running.
