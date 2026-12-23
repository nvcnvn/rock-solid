# Progress: review of the kill suites (tip 62829f8dd)

Machine: 4 CPUs, 15 GB, Linux 6.18, PostgreSQL 16 (apt.postgresql.org has no 18 for it here).

| Run | Result | Time | Late cases | Phase: kills / met a call / counted as losing writes / PANICs / lost rows |
|---|---|---|---|---|
| kills-cloud.sh 1, round 1 | FAILED: late-read, late-read-open | 719 s | 4 of 6 pass | server 0/0/0/0/0; daemon 11/5/11/5/0; daemon (insert) 11/4/11/4/0; daemon 11/4/11/2/0; lapse 3/3/3/8/0; both 1/1/1/0/0 |

Found so far:
- BLOCKING (run): late-read and late-read-open cannot pass. The product prints `sync -d {}` since 58beea26d; scripts/posix-kills.py:278 looks for `sync {}`.
- (run) The new log line counts an old loss again at every later restart: in the late cases, which lose one file per kill, it says 1, 1, 1, 2, 3, 4.
