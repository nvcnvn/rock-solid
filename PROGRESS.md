# Interim results of the review of the late copy of a request (#482)

- Found, with failing tests in `internal/driver/tcp/corkfull_test.go`: a dial that has frames waiting in the driver before its peer's hello is read is not read, so the hello is never heard; after 8 s it closes as `no_buffer` and every message queued is lost.
- `scripts/lint.sh` fails: `internal/fsclient/fsclient.go` is 1,001 lines since edbb31147. The rest of lint passes with that one step left out.
- `models/replay` and `models/connect`: every `ci` and `neg` configuration as expected; 12 mutations and reachability checks as expected.
- The other checks run.
- Seed 870 of `TestALateCopyOfATxnChangesNothing` fails on the tip: "inode 0x11a3 was freed while ... has it open". It is the run's own check: `fsRun.each` and `exportChecked` (`internal/fsclient/runchecks_test.go`) read one scan, which stops at 256 KiB, and ignore `More`. With both reading on, the seed passes. Past 256 KiB every such check is blind.
- Light packages: passed. `scripts/pathcost.sh --check`: passed. Linux 6.18 numbers requests upward in the order they are read (800 requests from 4 CPUs).
- Done: CLOUD-REPORT.md has the result.
