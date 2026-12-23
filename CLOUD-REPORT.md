# Cloud lane report: the mixed clients run with write-back

**Possible loss of acknowledged data: real, but already fixed on main.** Before 2fb344b1 (#219, 15 December), a writer
whose unlock sent a flush that was refused lost the write, and its next close returned 0. On this branch's base nothing
of the kind was found.

**Result.** The daemon was wrong, not the harness. The checklist item was out of date in two ways: the loss is fixed, and
the run has turned write-back on for one seed in three since 9fa29075 (21 December). So no code changed here, no new test
was needed (`TestAReleaseWhoseFlushFailsTellsTheWritersHandle` scripts the case), and the branch rewrites the item only.
It stays open for its adoption half.

## Replaying the old failure

At the commit named, put `r.writeBack = true` after `r := newMixRun(t, seed, plants{})` in
`TestTheMixedClientsRunKeepsItsInvariants`, then

    go test ./internal/fsclient -run 'TestTheMixedClientsRunKeepsItsInvariants$' -seed 2

At 2b052325 it fails as client 38 (the item said 22): a write under the lock at 4022529; an unlock from 4024266 to
4031254, returning 0, whose flush is refused at 4024316; a close at 4031254, returning 0. With `r.inv.Only(invLossReported)`
as well, 13 of seeds 0 to 19 fail at 727a2b89, the commit before the fix, and none at 2fb344b1.

**Correction to the commit message of the checklist change:** it says the client held the lock "on a second handle". The
history does not show that; it used one handle. The message could not be amended without a force-push.

That the unlock's own commit took the report and dropped it is 2fb344b1's account and fits this history; it was not
traced step by step on seed 2.

## Checks, on 5ef4e293's code

| Check | Result | Time |
| --- | --- | --- |
| Ten default seeds, write-back forced on for all | passed | 38 s |
| 300 fresh seeds, 7185000 to 7185299, as the run draws them | passed | 3 processes, about 8 min 45 s each |
| All 685 tests of `internal/fsclient`, in 4 parts | 682 passed, 3 skipped (their items are open), 0 failed | about 6 min |
| `scripts/lint.sh` on the checklist commit | passed, **without the vulnerability check** | 2 min 19 s |

Not run: `scripts/seeds.sh`; fresh seeds with write-back forced on for all (about 100 of the 300 drew it).

## What this machine lacked, and what did not work

- `vuln.go.dev` is blocked by the environment's network, so lint skips govulncheck.
- Waiting: this item's long runs waited about 15 minutes for the NFS measurements of `cloud/nfs185` to leave the CPUs.
