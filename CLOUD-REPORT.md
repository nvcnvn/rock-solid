READY: #540 is a fault of the test tool, not of the mount; the tool is patched, and the tests now have the symlinks they lacked

Base 3cec43761. Two commits to land, 41b2b8246 and a709d89b3, 8 files; drop the two CLOUD-REPORT.md commits after them. No code of a mount changes: outside
tests and scripts only the request encoder of the simulated kernel (internal/fuseproto/kernel.go) and internal/sim gain SYMLINK.

## Cause
fsstress draws a symlink's target 0 to 4095 bytes long (`len = random() % PATH_MAX`, ltp/fsstress.c:5359 of the pinned xfstests). Linux
answers `symlink("", name)` ENOENT itself, before it asks any file system. So one symlink in 4,096 fails so everywhere, with no daemon killed.

- Run, no rock-solid: 60,000 symlinks on ext4 and tmpfs under strace, 15 ENOENT, each with the target ""; no other call ENOENT, no "" that worked.
- Run, the nightly's options on tmpfs: the check of posix-kills.py reports the same ENOENT of symlink there.
- Read, the nightly's kept state: 12,408 symlinks, so 3 expected, 2 seen. That these two had empty targets is inferred: fsstress logs no target.
- Is the link there? No, in none of the three walks of either tree; the directories are. The call told the truth.
- "12-22 and 12-23 passed" shows no regression: the suite (8620dd80f) is not in ccf83c7cc. The nightly of 12-24 was its first.

## Commits
1. posix.sh patches fsstress to 1 to 4095 bytes, stops if the source no longer takes it, and rebuilds a tree built before. ENOENT of a symlink
   still fails a round (self-test case added). The patched binary, same seeds: 0 ENOENT in 60,000. "Fixes #540".
2. Tests. TestACallThatMakesANameSucceedsWhateverStepItsDaemonDiesAt: the daemon dies after each step of CREATE, MKDIR, SYMLINK, MKNOD, LINK
   below the root, a second call beside it, same session or a new one. It passes on main's code and fails with the plant of posix-kills-selftest.sh.
   The seeded adoption and late-copy runs had no symlinks, as the simulated kernel could not encode one: every second name is one now.
   The run of resent calls works below the root, with targets of any length.

## Checks (4 CPUs shared, so times are long; fresh seeds from 3739507, 500 of each)
| What | Result |
| --- | --- |
| lint.sh, MODEL_GATE_BASE=origin/main | passed, 159 s; on the tip before this report |
| fsclient, sim, meta, node, raftshard, cmd/rock-solid | passed: 1013, 33, 140, 875, 63, 339 s |
| chunkstore, lsm | passed with -timeout 120m, 3892 and 1871 s; a first run at low priority hit go test's 10 minutes, no test failed |
| the other packages that import sim, fuseproto or fsclient | passed |
| EveryCallResentAfterARestart, MakesEachNameOnce, ALateCopyOfATxn (changed here) | passed: 9, 1236, 1084 s |
| adoption run: NeverMissesAName, KeepsItsInvariants, WritingBack, Copying, ClosingSilently | passed: 1489, 1695, 1938, 1600, 881 s |
| recall and purge recordings, seeds 0 to 39 and scripted (368) | byte for byte those of main |
| the same and 10 fresh seeds (90) under TLC | 457 of 458 accepted; recall-mixed-6 had no verdict in 400 s on the loaded machine and was accepted alone with TLC_SECONDS=3000, in 1314 s |
| posix.sh fsstress-kills on Linux 6.18, before: 1 round, FSX_SEED=1 | passed: it drew no empty target; 23 short kills |
| after: 2 rounds, 41 short and 11 lapse kills, on a tree built before the patch | passed, no ENOENT |
| posix-kills-selftest.sh fsstress-kills | every plant was caught, 392 s |

## Not checked
- pathcost and fault-cost were not run, as no code of a mount changes. The pgbench-kills suite was not run.
- soak.sh uses the same fsstress binary, but not its log, so the patch changes nothing it checks (read).
- main moved by 24 commits meanwhile: both commits merge cleanly onto ccfa85b7b (git merge-tree), nothing was run there. The branch is not rebased.
- No coordinator's note was found, up to the end.
