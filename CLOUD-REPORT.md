READY: `cloud/lapsecreate-b`, one commit over d9af85a15 plus this report. #525 is a fault of the swarm test run, not of the product.

`cloud/lapsecreate` holds the same code with an older commit message, one sentence of which was wrong. Land `-b`.

## Cause

A client daemon that is killed with a call in hand hands the next daemon a state. Since #439's fix (8e0002a96) that state lists the
sessions under which the calls in hand were first sent, and the store finds a call's recorded answer by that session. The real daemon
writes and reads the list (`internal/frontend/fuse/state.go:404`, `daemon.go:203`). The swarm run has a stand-in that copies the state
field by field (`internal/node/swarm_mount_test.go`, `writeState` and `adopt`), and that copy never got the list.

The order, from a trace of the issue's seed at `base-delete7-c`:

1. Client 2 creates `s1` under session 1. The store makes inode 580 and records it. The daemon is killed before the answer.
2. The second daemon comes back past the lease and takes session 3. It is killed too, the create still waiting. Its state should say
   "requests up to 3914 were first sent under session 1"; the stand-in dropped that.
3. The third daemon asks for request 3914 under session 3. There is no record, so the create runs again: EEXIST.

So client 2's create made the file and was carried out twice. Client 0's create of the same name was rightly answered EEXIST.
With the list handed on, the third daemon asks under session 1 and the store answers from the record.

## Whether main has it

Main has the same fault in the test run, and the product on main hands the list on. I found your mailbox note, and used its seed:

| Seed 96821304 | Without the fix | With it |
| --- | --- | --- |
| d9af85a15 | fails | passes |
| main (ded3327aa) | fails | passes |

The issue's seed 328842101 at `base-delete7-c` fails without the fix and passes with it. It passes at d9af85a15 either way:
f5c6b2830 only moves the timing.

**Conflict:** the commit does not apply cleanly to main alone, as its lines sit beside the `Unreported` lines that land with roundland. On main I resolved
it by hand in a scratch copy. It needs no resolving on roundland or `base-delete7-c`.

**How often:** in 300 seeds without the fix, one dropped a list, and none gave the wrong answer.

## How #525, #439 and #444 meet

- **#439:** the daemon is restarted and its session was lost. The call goes again under its first session and gets the recorded answer. This holds for any number of restarts.
- **#525:** the same order with two restarts, seen only because the test run did not do what #439's fix does.
- **#444:** the daemon was not restarted but lost its session. A call in hand answers EIO, "may or may not have happened", as guarantees.md says. Still open, and not touched here.

One rule covers them: a recorded answer where there is one, EIO where the daemon cannot know. No order was found that answers a wrong certainty, so point 4 of the brief has no choice to make.

## Change

- The swarm run hands on the list, and also the places of the O_APPEND writes in hand (`fsclient.Append`), which it left out too. I know no order of the run in which the second shows; a try with a direct append of 64 parts did not reach one.
- `TestTheSwarmsDaemonsAnswerACallDoneTwoDaemonsAgoAsItWasDone`: create, unlink and rename, killed twice before the answer. 6 of 6 cases fail without the fix (errno 17 or 2), and pass with it.
- mkdir, symlink, mknod, link and rmdir do not exist in the swarm's simulated kernel. `TestACallResentByDaemonsThatLostTheirSessionsIsDoneOnce` in fsclient holds the kinds #439 names; it passes.
- No product code and no spec changed.

## Another failure, not fixed

    go test ./internal/node -run '^TestTheSwarmRunKeepsItsInvariants$' -seed 816644546 -seeds.first=816644268

"read of inode 5 ... 12288 bytes, want 65536". It fails with and without this fix. It is not data loss: the stored size is still 65536.
The daemon died with buffered writes, so the file reads EIO until an fsync reports the loss. A read that had 3 pages already then
returns short, as Linux does. The simulated kernel marks such a read (`StoppedShort`), and the commit job's check
(`syncTook`, `internal/node/swarm_commit_test.go`) does not look at the mark. That last step is from reading the code, not from a trace.
Likely fix: excuse a read so marked there. I found no open issue for it by title.

## Checks

| Check | Result |
| --- | --- |
| `scripts/lint.sh`, base at roundland | every check passed, on the final commit |
| `internal/node` whole, 191 tests, each in its own process | all pass, 679 s in all |
| Swarm run, 300 fresh seeds, first 50200740 | all pass |
| Swarm run without the fix, 300 seeds, first 816644268 | 1 failure, the one above |
| `scripts/fault-cost.sh` | passes, 99 s |
| `scripts/pathcost.sh --check`, all 7 models | passes, 106 s |
| `internal/frontend/fuse` whole; six resend and append tests of `internal/fsclient` | pass |

After the package tests and seeds ran, only the commit message was amended.

Not run: the conformance recordings, as no spec and no traced code changed; `internal/meta` and the rest of `internal/fsclient`, as neither was touched (a run of all of fsclient was cut off at 112 s with no result).

## Left

- The stand-in still copies the state by hand, so the next field added to `fuse.State` can be forgotten again. One hand-over function in fsclient, used by both the daemon and the test runs, would end that. It changes product code, so I left it to you.
- The short read above.
