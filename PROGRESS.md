# checks-j: interim results, all in CLOUD-REPORT.md now

- Check 1, `scripts/lint.sh` with `MODEL_GATE_BASE=7d0285cb1`: PASSED, 195 s (govulncheck skipped).
- Check 2: PASSED, 17 configurations.
- Check 3: PASSED, every importing package.
- Check 4: PASSED, 93 traces.
- Finding, run: the tests' `next()` takes a recovered report of an interval a member asked to end. The leader and the spec refuse it, so
  three of the new Go tests assert a table the leader never makes (`former_lost_review_test.go`).
- `PrimarySource`'s new excuse alone lets through 40 of 917,623 states, all of one order: the activated report after both losses.
- **BLOCKING, run**: `deep-former-lost`, a configuration of this commit, breaks `PrimarySource` in 29 steps. `review_r.tla` in
  `review-checks-j/` replays the order in 40 s: disks 1 and 2 restart past the first write's lost record, the interval decides, and
  disk 3 restarts past the second write's. The code calls the chunk unfound, which is right; the spec's excuse misses it.
