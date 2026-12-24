READY: neither recording is a bug of the product. The check was wrong, and now takes both. No behaviour of the client changes.

Land `cloud/growpast-f` (two commits on `cloud/base-stack4-d`), or `cloud/growpast-wait14-b`: the same two on `cloud/base-wait14`, where six files conflicted. It passes the same checks (below), and its
only lint finding is that base's own: `internal/chunkstore/pool_room_test.go` needs gofmt. This report is the last commits of `growpast-f`. Do not land `growpast`, `-b`, `-c`, `-d`, `-e`, `-wait14`: earlier states.
Your note of 18:20 was found and followed. Once these land, take `recall-mixed-26-2` out of `expected` in `conform.sh`; I did not find the entry on the bases I had.

# For you to decide

**In `recall-mixed-26-2` a program does read bytes a dead client never committed, and the design allows it.** Not those the settle was asked for. If you want this stricter, it is a change of the protocol, not of the check.

| Time, us | Step (run with the owner's and purger's steps recorded) |
| --- | --- |
| 29,898,980 | client 40's daemon dies; its writes up to byte 67296 were never committed |
| 29,920,011 | its next daemon writes past them, finds them, and asks for a settle from byte 49152 |
| 29,927,863 | client 38, alive, has answered 53248; the purger zeroes from there, and is done by 29,931,143 |
| 29,934,503 | client 38's daemon dies, its bytes 49152 to 53248 not committed |
| 29,943,653 | client 40 commits size 69632 |

Client 40's old bytes were gone 12 ms before that commit. Client 38's are shown. `freeing-space.md` says so ("A client that dies may leave bytes under another's mark": a crash may keep a write no fsync covered), and `purge.tla` too, at `Looked`.

# The two recordings

1. **`recall-mixed-26-2`.** The recall model had no settle, and took every byte of a dead client as one no commit may show. It has both now.
2. **`recall-truncate-25-2`.** No program reads cut bytes. Client 32's truncate to 5280272 was refused. The check let it cut the file all the same, and so saw client 33's next truncate show cut bytes.
   By the owner's record the size went from 7545008 to 5974488, and to 5280272 only later, by another truncate.

Both came from one habit of the check: where a step has no line, it tries every moment, and it failed the run at the first order that broke the rule, though the run never took it. It now drops such an order and refuses a
run that no order explains, as `protocol-models.md` describes it. **The price:** a real exposure now reads "no step for line N", no longer "ExtensionNeverExposes broken".
The second commit closes a hole seen on the way: a truncate that did cut the file and was reported as refused passed the check.

# Every order

`TestADeadClientsBytesAreGoneBeforeAnySizeCoversThem` (`internal/fsclient/gaporders_test.go`, 3 s): 10 cases, 2,625 orders that depart at most twice from the first step ready. They hold a late or lost settle answer, a new purger with the old one's punch still
in flight, and a second client that writes below, over or past the bytes, or dies. No size covers the dead client's bytes, nor those of a client that died before it answered. In 145 orders the second client dies after its answer and its bytes stay, as in the recording.
With three departures 22,756 orders pass (run once, not in the test). Both bugs planted in the client (`unsettled`, `extendOverPurge`) fail it.
Only read, not run here: two owners at once, and a punch refused for its old term. `models/purge` checks those.

# Checks

| Check | Result |
| --- | --- |
| `recall-mixed-26-2` | passes on both branches; the base refuses it |
| `recall-truncate-25-2` | passes on `growpast-wait14-b`; `base-wait14` refuses it |
| Recall traces, seeds 0 to 39, final check | 318 of 318 pass on `growpast-wait14-b`; on `growpast-f` 317, and `recall-mixed-38-4` only with more time, see below |
| Fresh, 40 seeds from 493540098, on commit 1 before its last change | 316 of 318 pass; the base refuses the other two as well, see below |
| Fresh, 10 seeds from 366726006, on `growpast-wait14-b` | 80 of 80 pass |
| All 89 ci and negative configurations of recall | as they should; `ci-gap-settle` 188 s and `ci-gap-settle-fence` 57 s with 2 workers |
| The four new ones on the spec of `growpast-wait14-b` | as they should; its other configurations were not run |
| `conform.sh plants recall` | every planted bug refused: 17 on `growpast-f`; 20 on the later stack, before the check's last change |
| Purge traces, seeds 0 to 2 and scripted | pass |
| Whole `fsclient`, `node`, `cmd/rock-solid`, `frontend/fuse`, `tools`, `internal/trace` | pass; `fsclient` ran on commit 1, only its conformance tests changed since |
| Mixed, adoption and truncate runs, 100 seeds from 58127451 | pass |
| `scripts/lint.sh` | passes on `growpast-f` |

The disk filled up once with TLC's files: nine configurations and some traces failed with "No space left on device". All were run again; the table has the second runs.
Not run: `pathcost.sh` and `fault-cost.sh`, as the client sends nothing new; the deep configurations; packages that import `internal/trace` alone, which gained one constant.

# Older failures, not fixed

- `recall-mixed-493540098-3` (`RUN=TestConformRecallMixed FIRST=493540098 COUNT=1 scripts/conform.sh`): a commit is recorded as refused though another client saw it land. Not settled whether the client or the record is wrong. **Worth an issue:** a program could be told that a write failed which did not.
- `recall-truncate-493540121-2` (`RUN=TestConformRecallTruncate FIRST=493540121 COUNT=1`): an fsync answers with no error while the check still has writes of it uncommitted. Not looked into. **Worth an issue:** if the check is right, that fsync lost a write.
  The spec of `base-wait14` refuses both recordings as well.
- `recall-mixed-38-4` takes 357 s on the base and 387 s here, over the same 1.4 million states; the limit is 400 s. It ran out of time once, on a busy machine, so a slow runner may fail it.

# Where it meets other branches

`cloud/rejected2-d` and `base-room13` touch the same lines of `recall.tla` (`TruncateTo`, `CommitAnswer`), `conform_test.go`, `conform.sh`, `trace/file.go`, `recalldata/main.go` and `fsclient_test.go`. `growpast-wait14-b` holds the resolution: both sides kept.
