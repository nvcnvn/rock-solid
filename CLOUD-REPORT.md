READY, with one last rebase owed: origin/cloud/untoldloss4 had not finished (its report still says RUNNING). `cloud/killsuites3-e` has that rebase on its newest state.

# The kill suites, after their review

## What stands where

- `cloud/killsuites3-d`, this branch: four commits on origin/cloud/untoldloss-3^ (65539af74). The runs below are of it.
- `cloud/killsuites3-e`: the same four on origin/cloud/untoldloss4-f^ (7871300d2), the other session's newest state. Its report
  still said RUNNING when I ended, so **a last rebase is owed**. The only conflict is the fake `gh` of scripts/land-test.sh,
  where both sides stay; `-e` has it resolved.
- `cloud/killsuites3`, `-b` and `-c` are earlier states of mine; they can go.

| Commit | What |
|---|---|
| cmd, fsclient: the line of an adopted mount | blocking 4 |
| posix.sh: fsstress and PostgreSQL on mounts whose daemons are killed | blocking 1 and 2, the late cases, the minor findings |
| posix.yml: the kill suites run on a gate branch | blocking 3, the selftest |
| land.sh, retry: a posix run that lost data is not rerun | point 3 of the brief |

## Findings of the review

| Finding | Done |
|---|---|
| Blocking 1, late-read never passes | It was fixed already: the regexp takes any command. All cases pass |
| Blocking 2, fsstress-kills fails without a bug | Each file is synced on its own mount before the walk; an error other than EIO fails as `:sync` |
| Blocking 3, the selftest calls a caught bug missed | It wants late-synced and one of `(daemon-*, lapse, both):(commits, recovery, amcheck)`. A failed recovery no longer ends the rounds |
| Blocking 4, old losses counted again | Left out by the state's own list; a new loss of such a file is missed, the comment says so. The line's words are new, and a second line says what reads do |
| A lost truncate is not seen | late-truncate and late-rename, answered before the kill and in flight at it; late-twice; late-synced |
| A daemon phase tests less than its comment says | A kill waits for a commit just logged, and the server is asked for the checkpoint that tells it of the loss |
| lapse and both are never judged | Judged: they go on until a kill met a call, or fail |
| `:72`, `:76`, `calls` on ENOSPC, EACCES, EROFS and no write, one transaction passing, history rows twice or alone, `:84` | All done, each shown to fail by input made by hand. Too few transactions fail as `:few`, which is no loss |
| An interrupt leaves a python3 polling | It ends once its directory is gone |
| A selftest stopped by TERM leaves its cluster | It ends posix.sh and waits for it first |
| A failed selftest leaves nothing | What it kept goes to RS_POSIX_BASE, which the workflow uploads |
| land.sh:8 | Says what it dispatches |
| trace: rows of no log, the traceback without a server | Both done; trace is a file of its own, posix-kills-trace.py |
| daemon phases share a name | daemon-update (two), daemon-insert, daemon-apart |
| The line's text, checklist | "1 open files" is gone; the checklist item says what is true, and lost its "6 times in 10" |
| pg_waldump's exit code, version 16 | Its error is printed when it gave no record; an older one is said to save no images |

## What the runs taught

- **Two of my own late cases passed with their bug planted.** A truncate sends a GETXATTR first and a rename a GETATTR, so
  those were in flight at the kill. The cases now read the caller's kernel stack (`/proc/self/task/*/stack`, root only) and
  kill once the call itself waits. Where that file cannot be read they fail as `:void`.
- **After a kill PostgreSQL stays up and fails every transaction** until its next checkpoint, up to half a minute. That is
  why 3 of 11 kills met a server that committed.

- **My first version of a stop of the storage node left a stopped `sudo` behind each run**, as sudo stops with its child. Found
  in the process list, fixed.
- **With #494's fix taken out** (one round of an earlier state): five late cases failed, and two of the three daemon phases, one
  by balances that do not add up, one by a damaged catalog. lapse and both passed. So a phase can still miss it; the late
  cases do not.

## Point 3: no rerun over a loss

`scripts/rerun.sh`, for retry.yml and land.sh, reads the failed steps' log. You named :commits, :recovery and :amcheck; I
added `:tree` (the two nodes read different bytes) and the `late-*` cases, as no machine's failure looks like them. It is one
regexp to narrow. Both refuse when a log can't be read. A false alarm of these cases needs a new commit to land.

## Mailbox

One found, notes/killsuites3.md, last read at 04:10 UTC.

1. late-size judges lseek alone; fstat is printed.
2. The window between the fsync that tells of a data file's loss and the server's end: done, as the phase `daemon-apart`. Eight
   more clients each update the one row of a table of their own, so they lose nothing and commit on. **13 windows in the three
   final rounds; all 13 had a commit within 1 s before the PANIC (99 to 208 of them), 10 had one within 0.5 s after it (up to 4).**
   No row and no mark was lost.
3. No notification was sent, as you asked.

## Runs

Machine: 4 CPUs, 15 GB, Linux 6.18, Ubuntu 24.04, PostgreSQL 16.16. Two runs went side by side most of the time.

| Run | Result | Time |
|---|---|---|
| pgbench-kills, 3 rounds | PASSED: 21 phases, 88 daemon kills, 73 met a call, 86 lost writes; 316,976 transactions and 26,331 marks seen to commit, 0 lost | 2,156 s |
| fsstress-kills, 2 rounds | PASSED: 57 kills, 56 met a call, 27 lost writes; 154,906 calls | 575 s |
| posix-kills-selftest.sh fsstress-kills, three times | every plant caught, each time | 411, 412, 392 s |
| posix-kills-selftest.sh pgbench-kills, three times | every plant caught, each time | 1,397, 1,026, 1,420 s |
| scripts/lint.sh, MODEL_GATE_BASE at the base, on `-d` and on `-e` | PASSED, govulncheck and the script tests too | |
| go test ./internal/fsclient | PASSED | 937 s, beside the suites |
| go test ./cmd/rock-solid ./internal/frontend/fuse | PASSED | 414 s |
| On `-e`: pgbench-kills, one round | PASSED: 33 kills, 90,783 transactions, 0 lost; 4 windows, all with commits before and after | 859 s |
| On `-e`: fsstress-kills, one round | PASSED | 317 s |
| TERM to a selftest, and to a suite in its late cases | nothing left: no mount, process or run directory | |

The pgbench rounds ran before the `sudo` fix, which only the fsstress cases reach; after the last run only a comment of the
selftest and the checklist's text changed. Outside daemon-apart every one of the 68 kills met a call and lost writes.
daemon-apart is judged by kills that lost a write, as at its low rate few meet a call in flight (5 of 20).

## Left

- The last rebase (above).
- NOT TESTED: a hosted runner; PostgreSQL 17 or 18 (this network has no package server for them); eight rounds in one run.
  Eight should take about 95 minutes, and the pgbench selftest up to 25 after them, inside the job's 180; the suite's own
  watchdog gives 144.
- Not done: naming the lost files in the daemon's line, which knows inodes alone; the log names each at its first failed read.
- What fsstress lost on both mounts alike is still unseen, but for what the late cases check.
- scripts/rerun.sh was tested with a fake `gh`. What it reads of GitHub, the log of a run's failed steps, it has not read for
  real, as I start no workflow.
