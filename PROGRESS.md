# Review of cloud/base-purgeblock: progress

- Passed: lint, every package that imports a changed one, the skip models, each commit's build, the path cost, the fault
  cost, the purge plants (18 of 18 caught), the conformance of seeds 0 to 39, 300 seeds of the purge and truncate runs.
- Running: the five longest purge models, three more truncate runs, a TLC search of two writes beside a fence and a crash.
- One blocking finding: past 4,096 stuck files a long file, and what is behind it, is never purged
  (TestReviewALongEntryBehindAStuckOneNotRememberedIsPurged). Five minor ones.
