# Progress: review of the kill suites (tip 62829f8dd)

Machine: 4 CPUs, 15 GB, Linux 6.18, PostgreSQL 16 (apt.postgresql.org has no 18 for it here).

| Run | Result | Time | Late cases | Phase: kills / met a call / counted as losing writes / PANICs / lost rows |
|---|---|---|---|---|
| kills-cloud.sh 1, round 1 | FAILED: late-read, late-read-open | 719 s | 4 of 6 pass | server 0/0/0/0/0; daemon 11/5/11/5/0; daemon (insert) 11/4/11/4/0; daemon 11/4/11/2/0; lapse 3/3/3/8/0; both 1/1/1/0/0 |
| kills-cloud.sh 4, rounds 2 to 5 | FAILED: late-read, late-read-open, nothing else | 2343 s | 4 of 6 pass | 12 daemon phases: 132 kills, 62 met a call, 44 PANICs; 0 lost rows in all 24 phases |
| late cases alone, regexp corrected to `sync -d` | PASSED | 50 s | 6 of 6 pass | |
| late cases alone, build that never buffers a write | FAILED, as it should | 116 s | 5 of 6 say "no crash lost a write" | |
| kills-cloud.sh 4, rounds 6 to 9 | FAILED: late-read, late-read-open, nothing else | 2353 s | 4 of 6 pass | 0 lost rows in all 24 phases |
| a PostgreSQL that cannot start | FAILED, as it should (server:start) | 268 s | | a Python traceback in the output |
| kills-cloud.sh 3, rounds 10 to 12 | FAILED: late-read, late-read-open, nothing else | 1909 s | 4 of 6 pass | 0 lost rows in all 18 phases |
| posix-kills-selftest.sh pgbench-kills, three times | PASSED, FAILED, FAILED | 692, 448, 444 s | | the plant was caught each time, twice by daemon:recovery, which the selftest does not accept |
| posix-kills-selftest.sh fsstress-kills | PASSED | 336 s | | caught by short:calls |
| fsstress-kills, no plant | FAILED: walk and tree of both phases | 303 s | | 10 files that lost writes read EIO; nothing else differs |
| fsstress-kills ended by TERM after 25 s | exit 130 after 7 s | | | no mount, process or run directory left |
| fsstress-kills, files synced on their mount before the walk | PASSED | 308 s | | so that is the fix |
| the same, one truncate in 4 answered and not done | PASSED, a miss | 203 s | | 333 lost truncates |
| the same, one rename in 4 answered and not done | FAILED, as it should (calls) | 218 s | | 371 lost renames |
| late cases, loss count corrected | PASSED | about 50 s | 6 of 6 pass | the line says 1, 1, 0, 1, 1, 1, 1 |
| a full pgbench-kills round, loss count and regexp corrected | PASSED | 629 s | 6 of 6 pass | 0 lost rows; new losses at 5, 4 and 8 of 11 daemon kills |
| interrupts | late cases: 2 of 3 left a root python3; server, daemon, fsstress: clean; selftest: left its cluster | | | |
| lint, tests of the changed packages | PASSED | 139 s, 369 s | | |

Finished: CLOUD-REPORT.md has the verdicts and the findings.

Found so far:
- BLOCKING (run): late-read and late-read-open cannot pass. The product prints `sync -d {}` since 58beea26d; scripts/posix-kills.py:278 looks for `sync {}`.
- (run) The new log line counts an old loss again at every later restart: in the late cases, which lose one file per kill, it says 1, 1, 1, 2, 3, 4.
- (run) A daemon phase now tests little: with #494 fixed PostgreSQL is down for most of it. A commit in 11 to 33 of its 56 to 101 seconds, and only 1 to 5 of its 11 kills met a server that had committed within the last 2 s.
- BLOCKING (run): fsstress-kills fails without a bug. A file that lost a write reads EIO until an fsync reported it (5849657a8), and nothing syncs fsstress's files before the walk.
- BLOCKING (run): the pgbench selftest fails when the planted bug stops PostgreSQL's recovery in a daemon phase, 2 times of 3.
