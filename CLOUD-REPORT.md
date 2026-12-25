LAND

Reviewed: `git diff 12bf62519 bee430dce`, the repairs of #553's fix alone. Nothing BLOCKING. The wait for a node that a new leader has not heard always ends, and with three real
voters it does what it says. What is left are cases where a pool is still made too small in silence, each as on main, which never waits. Two findings are worse than main, F4 and F5:
new code, met rarely, and neither touches data. No mailbox note was found.

The tests are in the commits below this one: `internal/meta/poolfixreview_test.go`, `cmd/rock-solid/poolfixreview_linux_test.go`. Seven are red on purpose, one for each of F1 to F7, so do not
land the files as they are. Replay: `go test ./internal/meta -run '^NAME$'`, or `./cmd/rock-solid` for F4 and F5.

## Findings

**F1. FOLLOW-UP, as on main, run. A new leader takes a node that fell silent long ago for one it heard.** `internal/meta/ctladmin.go:109` asks only whether the node is in `h.nodes`. A follower never
takes old entries out (`ctlhost.go:582`, in `handOut`, which a voter with no Control does not reach), so until the new leader's first step or report, up to 100 ms, `unheard` is empty. `rock-solid pool` asks the
voters again every 0.2 s while there is no leader, so it can well arrive then. It takes nodes down for more than 5 s and then a change of leader.
`TestReviewANewLeaderForgetsNodesLongSilent`: nodes last heard 64 s ago, no refusal, 128 PGs. Direction: compare `n.heard` in `unheard`, or drop old entries in `lead`.

**F2. FOLLOW-UP, as on main, run. A node heard less than 5 s ago counts as heard though it died since.** Its last report names no new drives, and the restarted node has not reported yet. A new leader is
no safer, as it heard the node while it followed. Three real voters, node killed, leader stopped: `pool 1 -preset none` took effect 3.8 s after the kill (4.1 s in an earlier run), 128 PGs, where the node came back
with three drives that call for 512. `TestReviewANodeRestartedWithNewDrives` shows it with one voter. The leader cannot know better from reports alone. "What it does not see" in
`docs/design/pools.md` should name it: only a node with no disk, or one silent for `node_down_after`, is named there. The troubleshooting page's "start it first" is the right advice.

**F3. FOLLOW-UP, as on main, run in the state machine only. A leader that itself stood still for 5 s forgets every node and sizes by the record.** After a paused VM or a stopped process both the bound from the
lead and the nodes' reports have run out, though no node was silent. The detector doubts silence after such a stop (`cutoff.go`); `sized` does not. `TestReviewALeaderThatStoodStillSizesNoPool`: 128 PGs, where 12 drives call for 512.
Direction: start the bound again when the voter notes that it was cut off.

**F4. FOLLOW-UP, worse than main, run. The cut at 256 bytes goes through the quoted mount point.** `cmd/rock-solid/driveholder_linux.go:29` shortens the text after `shellWord` quoted it. A drive given by its
/dev/disk/by-id path and a mount point of 172 bytes print with a quote left open; one of 182 bytes, with nothing to quote, prints as the path of another directory, and nothing says that it was cut. kubelet's own mount
points are about 130 to 140 bytes (counted by hand), so an ordinary one still fits. `TestReviewALongMountPointIsNotCutToAnother`. Direction: leave a mount point out, or mark the cut, when it does not fit.

**F5. FOLLOW-UP, worse than main, run. A search stuck in one stat keeps the node from stopping.** `Run` waits for the search (`node_linux.go`, `p.jobs.Wait`), which looks at its context only between processes. A descriptor
named under /dev on a mount that answers nothing hangs it, as the name filter lets /dev through. `TestReviewAStuckSearchDoesNotKeepANodeFromStopping` runs the search alone: still going 10 s after its context
ended. That the daemon then hangs is read. Older than the repair: at 12bf62519 the same stat would have hung the start (read), so this is better than it was. It needs a dead mount under /dev.

**F6. NIT, run.** The refusal of a leader that heard nobody names every node, joined by "and": 1.4 KB for 98 nodes. Held drives stop at 8 names; so should these. `TestReviewTheRefusalNamesFewNodes` (its limit of 1,000 bytes is my choice).

**F7. NIT, run.** `sized` goes before the checks of `SetPool`, so pool 0, which is reserved, is told to wait while a drive is pending, and is refused for itself only later. By reading, "too few failure domains" is hidden
the same way. Older than the repair; the new wait adds a case. `TestReviewAReservedPoolIsNotToldToWait`.

**F8. NIT, read. Words.**
- With only a new leader's wait, the refusal says "with drives yet to join" and "once they have joined", though there may be no such drive and a dead node never joins. That it ends after 5 s is only on the page.
- The page has no entry for the short form, "which something else holds" with nothing after it, which the first reports carry until the search ends.
- `$'...'` is read by bash and zsh, not by every `sh`.
- The rest is true and plain, and the text for an unseen holder is word for word the same in the refusal and on the page.

**F9. FOLLOW-UP, read. No seeded run reaches `CtlHost.sized`.** Those of internal/node set their pools with `Control.SetPool`, and none of internal/meta sends the command. So the seeds below show that the repair broke nothing
else; they say nothing about the wait itself.

## The questions

1. **Refused for ever: no.** The bound starts at the read of the control record, once a term. A leader that lost its lease and took it again in its term kept it and sized after 5 s (run). Each change of leader starts it anew, so only a
   leadership that never lasts 5 s, with a node that never reports, would refuse on. `ctx.Now` never goes back, and a jump ahead ends the bound early (F3), never late. A drive moved to a node of another number is refused by the
   record, as on main, and its old node holds a pool back for the 5 s alone. A node whose disks are all removed is not waited for (existing test). **Anything else held up: no**, read: `sized` has one caller, the pool
   command, and passes a pool that exists or a `-pg-count`. **Too small in silence:** F1, F2, F3, and a node that needs more than 5 s to come up, which the page says.
   **Three real voters:** node killed and leader stopped, node back at once or after 3 s with two more drives: refused, naming the drives, then 512 PGs, in both of two runs each.
2. **The race: none found.** 12 nodes under -race, two held drives each, let go of, removed or kept at different moments of the search, a third of them stopped during it: no race, no drive left as held, no slow stop. By reading: the answer
   goes to loop 0 as mail, `HeldBy` drops it for a drive no longer held, the node machine exists before any mail runs, and `Run` waits for the search before it closes the loops. The existing held-drive tests also pass under -race.
3. **Parsing and quoting:** apart from F4, clean. 12,255 names through bash, which read each back as it was, all in printable characters; 1.8 million malformed mountinfo texts, no panic, no control character.
   Invisible letters such as U+3164 pass as they are (read).
4. **Words:** F8.

## Checks

On bee430dce, 4 CPUs, parts side by side on a busy machine.

| Check | Result |
| --- | --- |
| internal/meta, whole | 788 passed, 1 skipped, 174 s |
| internal/ops, whole | 248 passed, 4 s |
| internal/node, whole | 237 passed, 1 skipped, 1,558 s |
| cmd/rock-solid, whole | 234 passed, 23 skipped, 490 s |
| internal/chunkstore, whole | 1,250 passed, 8 skipped, 3,018 s |
| internal/fsclient, whole | 905 passed, 8 skipped, 2,121 s |
| internal/csi, driver/tcp, frontend/fuse, loop/looptest, loop/nettest, tools/fuselayers, tools/recalldata | passed, 252 s at most |
| 300 fresh seeds from 789295980: 14 runs of internal/meta, 22 of internal/node | passed |
| 40 fresh seeds from 789295980: the 4 dearest runs of internal/node, below | passed |
| scripts/lint.sh, MODEL_GATE_BASE at 2f9c456e1 | passed, 232 s |

The first run of lint failed in `rwx-bench.py --selftest`, which waits for a Ctrl-C to end a process: I had started it in the background, where a shell turns that signal off. With the signal on it passed.

## Not checked

- **Fewer seeds than asked:** 40 and not 300 of TestMountsWriteBackUnderTheLeadersGrants, TestAResumedProcessEndsItsLeaseBeforeItsMountsSession, TestAStoppedClientProcessResumesWithItsLocksLeft and
  TestAStoppedStorageProcessResumesEveryLoop, which at 300 take about 20,000 cpu-seconds. Not run at all: the 7 seeded runs that have no control plane or only encode and decode.
- lint on my own tests, but for gofmt and go vet.
- F1 and F3 with a real daemon; a leader change in the middle of a pool command; a real Kubernetes pod.
- The daemon tests that need a real mount directory (among the 23 skipped). No round and no TLC, as the brief says.

The session took 1 h 45 min, not the hour aimed for; the seeds were the most of it.

Tokens: session=013d73b0-4bdf-5a34-8771-8afdbdef568f fresh=218131 cached=4574592 out=42522
