# Checks of cloud/base-leaderstall2-2 (#425), interim

Tip b1226a6db. **FIX so far: one blocking finding.** `TestAVoterWhoseOpenFailsWithoutFormatExits` in cmd/rock-solid fails at
the tip each time and passes on main: it relies on an empty disk file opening, which the size-0 rule now refuses. A changed test
that keeps its purpose is on this branch.

Passed: lint, internal/node, internal/chunkstore, internal/fsclient, internal/meta, internal/driver, internal/sim, fault costs.
The seeds are running.
