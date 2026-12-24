RUNNING: the cause is found and fixed, with specs and tests; the whole-package tests, seeds, models and lint are under way.

- **`frozen` is real data loss, and main has it.** A machine paused with its clocks frozen through a metadata restore frees chunks of files the restore brought back. Fixed in 9ae44cd5b, and a second, rarer way in 79e0eb713.
- **The three sweeps' tests** took for fixed which drive becomes which disk; the product is right. Fixed by the commit of cloud/ghostseed (4f7ec24d9), taken as it is.
