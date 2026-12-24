# The log cleaner's run says "no space" with space left to free (#543)
Read briefs/common.md on origin/cloud/briefs first (`git show origin/cloud/briefs:briefs/common.md`): it holds the rules for every session. Your NAME is cleaner543. Start your branch cloud/cleaner543 at origin/cloud/base-batch1225m. Read issue #543: TestCleanerSurvivesCrashes, a seed of the gate's own range fails on main: "no ordinary write fails with NoSpace while the cleaner has a victim".
1. Replay it at the issue's commit and on your base, with both flags (-seed and -seeds.first). Then find what of the landings d9af85a15..3cec43761 brought it out, or whether it is older and another order of events shows it now: run the seed's scenario, not only the seed, on the commit before.
2. Is the invariant right? A write refused for want of room while the cleaner has a segment to clean: who gets the error in a real cluster, does a program see ENOSPC on a disk with room, or does the primary send again?
3. A scripted regression test first (the `seed-bug` skill), then the fix of the product or of the invariant, whichever is wrong.
4. 5,000 fresh seeds of TestCleanerSurvivesCrashes and 1,000 of the other cleaner and write-limit runs.
CHECKS: scripts/lint.sh with MODEL_GATE_BASE at your base; internal/disklog and internal/chunkstore whole; the hot path's benchmarks if the write path changed: no allocation, no slowdown.
REPORT: READY first, with `Fixes #543`; the cause in plain words; what you did not check.
