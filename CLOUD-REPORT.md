RUNNING: the cause of the EIO is found and its rule fixed; the seed comparison (4,000 runs), the last package tests and lint are still under way.

Base: origin/cloud/base-batch1224e. No note in the mailbox so far.

## So far

- **The create's EIO is right.** The run's rule was wrong, not the product, and #526's fix has no part in it. Details follow in the last report.
- **The two commits: LAND by reading**, but with them `internal/node` fails 4 tests on every run on this base, and on base-batch1224e-2, whose `internal/node` is the same:
  - three sweep tests that took for fixed which drive becomes which disk: fixed here;
  - `TestAPurgeFromBeforeARestoreFreesNothingOfTheRestoredFile/frozen`: a fault of the product that was there before; not fixed. Without the two commits the same test fails with seed 20 in place of its seed 0.
