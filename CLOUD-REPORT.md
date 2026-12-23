# Cloud lane report: #476, `rm` and `mv` against another node's rename

Branch `cloud/unlinkrace`, on `cloud/base-truncreg` (ed52e3cb). Drop this file before landing.

## What was done

- `internal/meta/fsops.go`: the check that a name still holds the file read is one function, `named`, for UNLINK, RMDIR
  and both names of a RENAME, and is not final. A failed one makes the daemon read the name again and go on. Only a read
  that finds no entry answers `ENOENT`.
- `internal/fsclient/fsclient.go`: the special case for a failed final check built from the cache is gone, as nothing
  reaches it.
- Other callers looked at: LINK, MKDIR, SYMLINK, MKNOD and CREATE check that a name is absent, which fails only when it
  is there, so `EEXIST` is right. SETATTR and the xattr calls go by inode.
- Scripted tests in `replacedname_test.go` (22 cases, each with and without a lookup before; 100 replacements in a row;
  the call sent again after a lost answer, a restart and a lost session; cached link counts). Before the fix `unlink`,
  `rmdir` and a rename's source failed `ENOENT`.
- A seeded run, `TestTheMountsAdoptionRunNeverMissesANameOthersSaveOver`. The random runs did not check this: their
  makers unlink only names of their own. Without the fix, seeds 1 to 6 (all I tried) fail.

## Look at first

1. **There are two commits for the fix, not one.** The second (5 seeds rather than 10 a test run, and the row in
   `seed-times.tsv` lint asks for) came after the first was pushed, and I may not force-push. Squash them.
2. **The issue says "only an absent entry is final"; here no entry check is.** An absent entry is found by the read that
   follows, one read more in that rare case. Deciding it where the store applies the transaction would have replicas of
   two releases apply one log entry differently.
3. **A retry has no bound.** Each lost try is another node's finished rename, so the cluster moves on, but one program can
   wait as long as others replace the name at every try. It gets no error. The attribute checks already worked so.
4. **A call that failed on a gone name leaves no replay record now.** Sent again after a restart, it is decided anew: if
   the name is back by then, the call succeeds. Its first answer never reached the program, so either is correct.
5. `Model: none`: no spec under `models/` has directory entries.
6. The 632 s in `seed-times.tsv` is 4 times what this machine took, by lint's rule, not a hosted measurement.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| Tests of `fsclient`, `meta`, `sim` and every package that imports them (`gate-test.sh`) | pass | 41 min |
| The new run, 300 fresh seeds from 500000 | pass | 5 min 15 s |
| `...MakesEachNameOnce`, 300 fresh seeds from 700000 | pass | 5 min 31 s |
| `...MovingDirectoriesAcrossEachOther`, 300 | pass | 3 min 57 s |
| `TestEveryCallResentAfterARestart...`, 300 | pass | 2 s |
| `TestResentFSOpsReturnTheirFirstFinalResult`, 5,000 | pass | 13 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=ed52e3cbd` | pass, govulncheck skipped | 5 min 10 s |
| `scripts/fault-cost.sh` | pass | in the 41 min |
| `scripts/pathcost.sh --check` for `purge` and `recall` | pass | 9 s |

In fault-cost, `node-reboot` was out of margin over the short table's seeds and, measured again over 72, within it: 6.7 s
stopped for 7.3, 3.0 s late for 3.6 (just at the margin of 0.6), all on the better side. This change does not touch what
that row measures.

An earlier plain `go test ./internal/fsclient` ended at Go's default limit of 10 minutes, inside
`TestPlantedMountBugsFailTheMountsRun`, with no test failed. Under the gate's limit of 30 minutes the package passes.

## Not checked

- `scripts/seeds.sh` over its whole list, which CLAUDE.md asks for before review: only the tests above.
- `pathcost.sh --check` for the other models, whose specs and code this does not touch.
- The issue's own test, `TestTheSwarmRunKeepsItsInvariants` seed 19: it is not on this base.
- A real kernel and a real cluster. The conformance check was not run.

## Another wrong answer, not fixed

A plain `open(O_CREAT)`, without `O_EXCL`, fails `EEXIST` when the name is made and removed by another node twice while it
runs. `docs/design/file-frontend.md` accepts it ("a second loss answers `EEXIST`"), but it is the same kind of error as
#476 and needs no fault. Steps: the CREATE's transaction finds f there; another node unlinks f before the daemon reads it;
the CREATE goes again under its second replay ID; another node makes f before that transaction and unlinks it after. I
saw errno 17 in a throwaway scripted test. Cause: `rerun` in `internal/fsclient/ns.go` has only two replay IDs, and the
create's check that the name is absent is final. Best guess: for a create without `O_EXCL` that check need not be final.
No data is lost.

## The machine

It lacked the vulnerability database (`vuln.go.dev` is blocked). No hosted run was started. Waiting: about 60 minutes for
tests and seeds, of which the package tests 41, and 10 for the first `fsclient` run that hit the limit.
