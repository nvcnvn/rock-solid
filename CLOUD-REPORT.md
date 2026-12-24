# Review of the kill suites (origin/cloud/base-killsuites, tip 62829f8dd)

## Verdicts

| Commit | Verdict | Why |
|---|---|---|
| 9e236caf9, the line of an adopted mount | FIX | blocking 4: it counts old losses again |
| c659191c6, the suites | FIX | blocking 1 and 2: both suites fail on a tree with no bug |
| ee63c2a2b, posix.yml and the selftest | FIX | blocking 3: the pgbench selftest failed 2 times of 3 |

The fix of #494 held: 12 rounds, 72 phases, 448 kills, 202 PANICs, 1,371,810 transactions seen to commit, 0 lost.
With blocking 1 and 4 corrected in a tree of mine, a whole pgbench-kills run passed (629 s); with 2 corrected, so did
fsstress-kills (308 s). I pushed none of these corrections.

## Runs

| Run | Result | Time |
|---|---|---|
| kills-cloud.sh, 1 + 4 + 4 + 3 rounds | FAILED each time, by late-read and late-read-open only (blocking 1) | 719, 2343, 2353, 1909 s |
| posix-kills-selftest.sh pgbench-kills, three times | PASSED, FAILED, FAILED (blocking 3) | 692, 448, 444 s |
| posix-kills-selftest.sh fsstress-kills | PASSED, by short:calls | 336 s |
| fsstress-kills | FAILED: walk and tree of both phases (blocking 2) | 303 s |
| scripts/lint.sh, MODEL_GATE_BASE=58beea26d | PASSED, govulncheck too | 139 s |
| go test ./internal/fsclient, in three parts side by side | PASSED | 369 s; in one part it met Go's limit of 10 minutes |
| go test ./cmd/rock-solid ./internal/frontend/fuse | PASSED | |

Machine: 4 CPUs, 15 GB, Linux 6.18, Ubuntu 24.04, PostgreSQL 16.16. NOT TESTED: PostgreSQL 18, as this machine's network
refuses PostgreSQL's package server; the `sync` of Ubuntu 26.04; a hosted runner; a real full disk; eight rounds in one run.

## Blocking

**1. late-read and late-read-open can never pass** (run: they failed in all 8 runs with the check unchanged). scripts/posix-kills.py:278 looks for
`-exec sync {} ';'`; since 58beea26d internal/ops/mounts.go:346 prints `-exec sync -d {} ';'`.
Repro: `KILLS_ROUNDS=0 scripts/posix.sh pgbench-kills`, which runs the late cases alone in 50 s.
Fix: `sync -d` in that regexp. Run: all six pass.

**2. fsstress-kills fails without a bug** (run: on both mounts in both phases, and the same in the selftest's run). Since
5849657a8 a file that lost a write reads EIO on its node until an fsync reported it. Nothing syncs fsstress's files before
the walk of scripts/posix-kills.sh:117-120, so md5sum fails on the mount that lost them. 10 files read EIO; no other file
differed, in bytes or attributes.
Fix: before line 117, `sudo find "$work/kills-$m/$d-$m" -type f -exec sync -d {} + 2>"$walks-lost.out" || true`, and print
how many failed. Run: PASSED.

**3. The pgbench selftest calls a caught bug missed** (run, 2 of 3). With fsync answered early PostgreSQL sometimes cannot
recover. The case daemon:recovery fails, pg_round returns 1, and the `&&` chain of posix-kills.sh:385-387 skips lapse and
both. scripts/posix-kills-selftest.sh:29 accepts only `(lapse|both):commits`, so it says "passed, or failed elsewhere". That
would be a false alarm on many nights.
Fix: accept `(daemon|lapse|both):(commits|recovery)`. Also go on after a failed recovery, as each phase has a new
database: at night one failed recovery now ends all the rounds after it (the `break` of line 387). Not run.

**4. The new log line reports old losses as new** (run). cmd/rock-solid/adopt_linux.go:44 counts every handle marked Lost,
and a handle keeps that mark over any number of restarts, until its own fsync or close. In the late cases, where a kill
loses one file at most, the line says 1, 1, 1, 2, 3, 4 files. In the pgbench phases it repeats the same number, such as
38 38 38 38 38, over five kills in a row. So after one crash a later harmless restart can tell the operator again that
writes were lost.
The suite's "kills that lost writes" is wrong for the same reason: it says 389 of 404 daemon kills. With the count
corrected one round said 17 of 33.
Fix: leave out a file that st.Unreported already lists with Fh 0 or Told. Run: 1, 1, 0, 1, 1, 1, 1. It then misses a new
loss of a file whose old one is still unreported; the comment should say so.

## Minor: what the suites do not see

- **A lost truncate** (run). With one truncate in 4 answered and not done, 333 of them, fsstress-kills PASSED (blocking 2
  corrected). A lost rename is seen: with one in 4 not done, 371, it failed by calls and stderr. My first plants dropped
  only resent truncates or renames and never fired, so a round may well kill no daemon during one.
  Fix: late cases that need no luck: a truncate, a rename, and an fsync that returned 0, each followed by a kill and a look
  from the other node. The last would also catch blocking 3's plant in seconds.
- **The ways of #494** are covered: fsync that says nothing (late-fsync, late-dsync), an old page (late-held, late-read), an
  old size through lseek (late-size). An old size through fstat is printed and not judged, which is the documented limit.
- **A daemon phase tests less than its comment says** (run; posix-kills.sh:381). With #494 fixed PostgreSQL is down for most
  of it: there was a commit in 705 of 2,910 seconds (24%), and 1 to 5 of the last 11 kills of a phase, 2.9 on average, met
  a server that had committed in that second or the one before. The "4 times in 10" was measured without the fix.
  Fix: kill only after a new commit was seen, or fail a phase with fewer than some number of such kills.
- **A phase of lapse or both is never judged** (read; :76). They have 1 to 3 kills, under the limit of 5.

## Minor: passing without having tested

Each was tried on the check alone, with input made by hand.

- posix-kills.sh:72: a log line whose wording changes counts as a kill that met a call, as anything but `0 ` at the start
  does. Fix: fail when the sed of line 52 does not give two numbers.
- posix-kills.sh:76: a phase with no kill at all passes.
- posix-kills.py:60: every create and write failing ENOSPC, or every create EACCES, passes. Fix: fail when no write
  succeeded, and on ENOSPC, EACCES and EROFS.
- posix-kills.py:181: one transaction in a whole phase passes. Fix: a floor, such as 1,000; the lowest here was 6,242.
- posix-kills.py, commits: a history row that is there twice, or without its row in seen, passes when its delta is 0, as in
  the insert load. The SQL of `gone_sql` counts the second, but its result is only printed.
- posix-kills.sh:84: an error of `find` is lost in the pipe, and is the same text in all three walks, so they compare equal.
  Fix: `set -o pipefail` in that bash -c.

These do fail, as they should: no kill of five met a call (check alone); a daemon gone before its kill (check alone); a
server that cannot start (run); a build that never buffers a write (run: 5 of 6 late cases say that no crash lost one).

## Minor: ends and leftovers

- **An interrupt in the late cases leaves a root python3 polling for ever** (run, 2 of 3 interrupts there;
  posix-kills.py:194 waits for a file that cleanup removed). Fix: leave the loop once the directory is gone.
- **A selftest stopped by TERM leaves its cluster running** (run). Its trap runs `sudo rm -rf` over the live mounts while
  posix.sh goes on. Fix: run posix.sh in the background, and on a signal end it and wait before the rm.
- Clean, with no mount, process or run directory left: the failed runs I looked at; TERM in fsstress-kills and in the server phase;
  SIGINT to the group in a daemon phase. Runs one after another did not disturb each other.

## Minor: the workflow

- It runs on push to gate/**, schedule and workflow_dispatch only, on hosted runners. Good.
- **A rerun can hide a real loss** (read). retry.yml reruns a failed posix run on a gate branch once, and land.sh takes the
  second result, printing one line. A loss that shows in some runs only can land that way. Fix: no rerun when a case
  `:commits`, `:recovery` or `:amcheck` failed.
- **Cost**, by this machine: one round is about 12 minutes for pgbench and 5 for fsstress, plus setup, in two more hosted
  jobs beside the posix job's 14 minutes. So a gate waits little longer. Eight rounds should take about 80 and 40 minutes,
  the selftests 12 and 6, inside the limits of 120 (watchdog) and 180 (job).
- **A failed selftest leaves nothing to look at at night** (read). It keeps its files under a mktemp directory that it
  removes, and the upload takes only runner.temp/posix. Fix: RS_POSIX_BASE from the environment for its base.
- land.sh:8 says it dispatches "posix's posix job alone"; that now starts the kills jobs too.

## Minor: output, names, text

- posix-kills.py:151 (run): with 16,199 commits lost, trace said "0 rows gone of 37672 inserted". It looks only at rows that
  PostgreSQL's log still has. Fix: say how many lost transactions have no record in the log.
- posix-kills.sh:262 (run): when the server never started, trace ends in a Python traceback, as pg-check.out is missing.
- The three daemon phases share one case name, so a failure does not say which load it was. Fix: daemon-update, daemon-insert.
- posix-kills.py:93 ignores pg_waldump's exit code and errors (read). `--save-fullpage` needs version 16, while the suite
  accepts 14 (read).
- The log line (read): "1 open files" is bad grammar, and the line names no file and no next step. Better: "N files lost
  writes in this crash; `rock-solid explain mount` names them once a read fails".
- docs/design/testing.md is true and short. docs/checklist/phase-6-testing.md: "about 6 times in 10" has the same trouble as
  :381, and the item is ticked while both suites fail. "It cannot see a write that is lost on both" should name truncates.
- The split is clear: the shell drives, the Python judges. trace, a third of the Python, judges nothing and could be a file
  of its own.
- For the wrapper: kills-cloud.sh prints no PostgreSQL version, as `xargs -I{} {} --version` cannot run the command.

## Rounds

"Counted as losing" is the suite's own number, too high by blocking 4. "Ended" counts recoveries that ended the server.
The first daemon phase of a round updates, the second inserts, the third updates. Late cases: 4 of 6 passed in every run.

| Round | Phase | Kills | Met a call | Counted as losing | PANICs | Ended | Seen to commit | Lost rows |
|---|---|---|---|---|---|---|---|---|
| 1 | server | 0 | - | 0 | 0 | 0 | 21746 | 0 |
| 1 | daemon | 11 | 5 | 11 | 5 | 0 | 11456 | 0 |
| 1 | daemon | 11 | 4 | 11 | 4 | 0 | 40704 | 0 |
| 1 | daemon | 11 | 4 | 11 | 2 | 0 | 6380 | 0 |
| 1 | lapse | 3 | 3 | 3 | 8 | 0 | 14539 | 0 |
| 1 | both | 1 | 1 | 1 | 0 | 0 | 17396 | 0 |
| 2 | server | 0 | - | 0 | 0 | 0 | 24438 | 0 |
| 2 | daemon | 11 | 4 | 10 | 2 | 1 | 17063 | 0 |
| 2 | daemon | 11 | 4 | 11 | 4 | 0 | 23921 | 0 |
| 2 | daemon | 11 | 8 | 11 | 3 | 0 | 10290 | 0 |
| 2 | lapse | 3 | 2 | 3 | 6 | 0 | 13747 | 0 |
| 2 | both | 1 | 1 | 1 | 0 | 0 | 21191 | 0 |
| 3 | server | 0 | - | 0 | 0 | 0 | 28993 | 0 |
| 3 | daemon | 11 | 5 | 11 | 2 | 0 | 8344 | 0 |
| 3 | daemon | 11 | 5 | 11 | 4 | 0 | 28540 | 0 |
| 3 | daemon | 11 | 5 | 11 | 4 | 0 | 21648 | 0 |
| 3 | lapse | 3 | 3 | 3 | 7 | 0 | 14632 | 0 |
| 3 | both | 1 | 1 | 1 | 0 | 0 | 22275 | 0 |
| 4 | server | 0 | - | 0 | 0 | 0 | 25081 | 0 |
| 4 | daemon | 11 | 4 | 10 | 3 | 1 | 21169 | 0 |
| 4 | daemon | 11 | 6 | 11 | 4 | 0 | 30255 | 0 |
| 4 | daemon | 11 | 6 | 10 | 6 | 0 | 31690 | 0 |
| 4 | lapse | 3 | 2 | 3 | 8 | 0 | 17805 | 0 |
| 4 | both | 1 | 1 | 1 | 0 | 0 | 18670 | 0 |
| 5 | server | 0 | - | 0 | 0 | 0 | 27451 | 0 |
| 5 | daemon | 11 | 7 | 10 | 4 | 0 | 15600 | 0 |
| 5 | daemon | 11 | 2 | 11 | 3 | 0 | 19291 | 0 |
| 5 | daemon | 11 | 6 | 11 | 5 | 1 | 8178 | 0 |
| 5 | lapse | 3 | 3 | 3 | 5 | 0 | 6242 | 0 |
| 5 | both | 1 | 1 | 1 | 0 | 0 | 18954 | 0 |
| 6 | server | 0 | - | 0 | 0 | 0 | 18084 | 0 |
| 6 | daemon | 11 | 7 | 11 | 5 | 0 | 17952 | 0 |
| 6 | daemon | 11 | 3 | 11 | 3 | 0 | 23976 | 0 |
| 6 | daemon | 11 | 5 | 5 | 2 | 0 | 8937 | 0 |
| 6 | lapse | 2 | 2 | 2 | 7 | 0 | 16081 | 0 |
| 6 | both | 1 | 1 | 1 | 0 | 0 | 16546 | 0 |
| 7 | server | 0 | - | 0 | 0 | 0 | 24214 | 0 |
| 7 | daemon | 11 | 4 | 11 | 2 | 0 | 11929 | 0 |
| 7 | daemon | 11 | 5 | 11 | 4 | 0 | 37183 | 0 |
| 7 | daemon | 11 | 9 | 10 | 3 | 0 | 13548 | 0 |
| 7 | lapse | 2 | 1 | 2 | 6 | 0 | 14585 | 0 |
| 7 | both | 1 | 1 | 1 | 0 | 0 | 15951 | 0 |
| 8 | server | 0 | - | 0 | 0 | 0 | 24914 | 0 |
| 8 | daemon | 11 | 5 | 11 | 2 | 0 | 12485 | 0 |
| 8 | daemon | 11 | 2 | 11 | 3 | 0 | 25707 | 0 |
| 8 | daemon | 11 | 6 | 10 | 3 | 0 | 23027 | 0 |
| 8 | lapse | 2 | 2 | 2 | 4 | 0 | 14374 | 0 |
| 8 | both | 1 | 1 | 1 | 0 | 0 | 16850 | 0 |
| 9 | server | 0 | - | 0 | 0 | 0 | 21960 | 0 |
| 9 | daemon | 11 | 8 | 11 | 2 | 0 | 10886 | 0 |
| 9 | daemon | 11 | 5 | 11 | 3 | 0 | 25684 | 0 |
| 9 | daemon | 11 | 6 | 11 | 4 | 1 | 21332 | 0 |
| 9 | lapse | 2 | 2 | 2 | 5 | 0 | 12562 | 0 |
| 9 | both | 1 | 1 | 1 | 0 | 0 | 17311 | 0 |
| 10 | server | 0 | - | 0 | 0 | 0 | 24096 | 0 |
| 10 | daemon | 12 | 8 | 11 | 5 | 0 | 12745 | 0 |
| 10 | daemon | 12 | 6 | 12 | 6 | 0 | 42064 | 0 |
| 10 | daemon | 12 | 5 | 12 | 2 | 0 | 10502 | 0 |
| 10 | lapse | 3 | 3 | 2 | 7 | 0 | 10684 | 0 |
| 10 | both | 1 | 1 | 1 | 0 | 0 | 20066 | 0 |
| 11 | server | 0 | - | 0 | 0 | 0 | 25221 | 0 |
| 11 | daemon | 12 | 7 | 12 | 7 | 1 | 22501 | 0 |
| 11 | daemon | 12 | 4 | 12 | 3 | 0 | 19566 | 0 |
| 11 | daemon | 12 | 7 | 12 | 5 | 1 | 13294 | 0 |
| 11 | lapse | 3 | 3 | 3 | 6 | 0 | 13249 | 0 |
| 11 | both | 1 | 1 | 1 | 0 | 0 | 19064 | 0 |
| 12 | server | 0 | - | 0 | 0 | 0 | 24342 | 0 |
| 12 | daemon | 12 | 9 | 12 | 2 | 2 | 10058 | 0 |
| 12 | daemon | 12 | 3 | 11 | 2 | 0 | 19478 | 0 |
| 12 | daemon | 11 | 9 | 10 | 5 | 4 | 24301 | 0 |
| 12 | lapse | 3 | 3 | 3 | 5 | 0 | 9631 | 0 |
| 12 | both | 1 | 1 | 1 | 0 | 0 | 17180 | 0 |

One more round, on the tree with blocking 1 and 4 corrected: PASSED, 0 lost rows; its daemon kills lost new writes 5, 4 and
8 times of 11.
