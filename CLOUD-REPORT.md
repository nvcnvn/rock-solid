NOT READY, interim: lint fails on the branch alone, as `docs/checklist/phase-6-testing.md` is 62,106 bytes, over the 61,440 `scripts/sizes.sh` allows

The base faf6c4bc (59,152 bytes) passes; the third commit takes it over (61,056 after the second). The commit below this one moves the item
"A failed direct write leaves what other nodes wrote" unchanged to `phase-6-truncate.md`, and `scripts/sizes.sh` passes. The rest of lint is running on it.

First seeds drawn: `internal/fsclient` 779220853 (300 of each test), `internal/node` 661429952 (100 of each), conformance 640108601 (30).
No seed has failed so far, among them all fresh seeds of the undoing, mixed clients, sized, truncate and swarm runs. More are running.
