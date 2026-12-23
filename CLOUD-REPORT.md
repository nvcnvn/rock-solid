# Cloud checks C: base-flushfail

Checked on 2026-12-23 on one cloud machine: 4 CPUs, 15 GB, Linux, as root. Checks run side by side, so times are longer
than alone.

## cloud/base-flushfail at dfda5f3ae13cf147ba5b96252d53ac546385cfe9: FAILED, one lint finding; tests still running

Its own part is the ten commits above 8d91c2418.

| Check | Result | Time |
|---|---|---|
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | **failed** in staticcheck, below | 735 s |
| `scripts/fault-cost.sh` | passed, no row costs more | 177 s |
| `scripts/pathcost.sh --check compare epoch purge recall sessions voldel voters` | passed, no path costs more | 136 s |
| `scripts/models.sh ci checkpoint` | passed: `ci`, and 4 negatives each violating what it names | 79 s |

### The lint failure

    internal/loop/looptest/meta_late_test.go:24:2: this value of rep is never used (SA4006)

- It fails every time: 3 of 3 at the tip, staticcheck alone. The base passes 3 of 3; it does not have this file.
- Replay: `staticcheck ./internal/loop/looptest` with the version `scripts/lint.sh` pins, v0.8.2.
- It is the only finding of `staticcheck ./...`. Every step before it passed. Of the two after it, which lint did not
  reach, the license check passes run alone and govulncheck cannot run here.
- Lint is slow rather than stuck: `scripts/gate-branch-test.sh` alone took 504 s of it.

### Costs

- `scripts/fault-cost.sh` found `node-reboot` out of margin at first and in margin over 72 seeds, which decides:
  stopped 6.7 s (baseline 7.3), late 3.0 s (3.6), short 32.1 s (33.5). So the base was not measured.
- `scripts/pathcost.sh --check` alone prints its usage and exits 2: it needs models. These are all that have a path; the
  `checkpoint` model has none.
