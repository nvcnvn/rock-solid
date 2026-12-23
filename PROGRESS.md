# checks-j: interim results

- Check 1, `scripts/lint.sh` with `MODEL_GATE_BASE=7d0285cb1`: PASSED, 195 s (govulncheck skipped).
- Check 2: `ci-former-source` passed in 193 s; the others are running, two workers each.
- Check 3: `storetest`, `looptest`, `nettest`, `driver/tcp`, `driver/uring`, `csi`, `ops` passed; the others are to come.
- Check 4: not started.
- Review: counting what the excuse in `PrimarySource` and `NoStranded` lets through, taking out each new conjunct, and running every replica plant under the new Go tests.
