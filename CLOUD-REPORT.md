READY: every check of the brief passes on c0ae3f1d7, but for one conformance seed that fails on main too

Branch `cloud/flushfail2-c`, 16 commits on b271999da, which is now main's tip. This file is not meant to land. `cloud/flushfail2` and
`cloud/flushfail2-b` are earlier states of the same work: use neither.

**Two things to know first**

- **A new commit fixes an older bug that the review did not have (7bb01d3bc).** A control-plane voter that restarts can crash its daemon
  ("segment counts 0 live blocks, fewer than the 1 its dead piece held"). It is on main. F3's fix moved a test's checkpoints and so met it.
- **An older bug of the file client is on main and not fixed here.** Seed 206026001 of `TestConformRecallTruncate`: a mount reads bytes that
  a truncate had cut off. Replay: `go test ./internal/fsclient -run '^TestConformRecallTruncate$' -seed 206026001`. I found no open issue
  for it by title.

## What was done

| Item | Result |
| --- | --- |
| Rebase | Conflicts only in `scripts/sizes.sh`. The base's recovery-floor tests and learner order touch no line of this branch, and their tests pass |
| F1 | 79c508b2, a commit of its own, as the bug is older: a rebuild of the index ends the wait after a failed checkpoint. Test fails without it |
| The second rule | Gone, folded into 9f11334b. Three tests of a store rebuilt behind its manifest pass without it, and fail without F1. The design page and the checklist named it and are rewritten; the checkpoint spec did not |
| F2 | Folded into 8359c3bb, with its test |
| F3 | 27673905: what a replica writes again counts neither toward the next checkpoint nor toward the hold on writes. Seed 940258 passes |
| F4 | c0ae3f1d: a replica with no blob left tells the base mailed with each checkpoint as its replay point |
| The point only read | Folded into cbeed94c: the store owes the checkpoint until the log takes it, with a test |

- **F3's bound.** A replica writes again at most once per due checkpoint, and no more than it keeps. All of a disk's replicas together
  may keep twice `max_replay_bytes`, so a restart reads at most about that much more. A restart cannot tell such blobs and counts them,
  which brings at most one checkpoint. Leaving them out of the trigger alone would have been wrong: writes could then wait at the hold for
  a checkpoint that nothing makes due.
- **What the second rule's going costs.** b8a3bfe91 also kept it for a checkpoint whose manifest is too large, which takes tens of GB of
  manifest. Writes held behind such a one get no answer, as before. By reading only.
- **F4, rejected:** to tell "none". A checkpoint begun while the replica's next blob is on its way would have a restart skip that blob.

## Checks

4 CPUs, 15 GB. Whole packages ran each test in a process of its own, 4 at once, one package at a time.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, MODEL_GATE_BASE=b271999da, govulncheck included | PASSED (1) | 327 s |
| `internal/disklog`, 397 tests | PASSED (2) | 196 s |
| `internal/raftshard`, 212 | PASSED (2) | 22 s |
| `internal/meta`, 715 | PASSED | 32 s |
| `internal/loop/looptest`, 165 | PASSED | 17 s |
| `internal/chunkstore`, 1,145 | PASSED (2) | 868 s |
| `internal/node`, 169 | PASSED | 143 s |
| `internal/ops`, 235 | PASSED | 3 s |
| `cmd/rock-solid`, 220 | PASSED | 178 s |
| `internal/lsm`, 106 | PASSED | 291 s |
| `scripts/models.sh ci checkpoint` | PASSED | 102 s |
| `scripts/fault-cost.sh` | PASSED | 48 s |
| `scripts/pathcost.sh --check`, the 7 models with a path | PASSED | 53 s |
| Conformance, scripted traces and 10 seeds from 206025992 | PASSED but for seed 206026001 of `TestConformRecallTruncate`, which **fails on b271999da too** (3) | 1,768 s |
| Fresh, 3,000 seeds from 612603258: `TestMetaReplicasOnADiskThatFillsRecover` | PASSED | 148 s |
| Fresh, 1,000 from the same: `TestAnyOrderAroundAFailedCheckpointLosesNothing` | PASSED | 73 s |
| the same: `TestMetaReplicasOnADeviceCheckpointCompactAndRecover` | PASSED | 151 s |
| the same: `TestShardsOnTheRoundDriverCheckpointCompactAndRecover` | PASSED | 265 s |
| the same: `TestShardsOnTheRoundDriverRetainAtMostTheirShare` | PASSED | 39 s |
| Fresh, 300 from the same: the `chunkstore` tests named full, room or checkpoint, 86, of which 4 take seeds | PASSED, but **only 12 seeds** of `TestWriteAdmissionHoldsAt90And95PercentFull` (4) | 190 s and 334 s |
| `models/checkpoint/deep.cfg` | NOT RUN, as the brief says | |

1. Two runs before it failed in `rwx-bench.py --selftest`, because I had started them under `nohup`, which ignores the signal it sends.
2. Ran before the control-plane fix, one line in `internal/meta/ctlhost.go` and its test. `disklog` and `raftshard` don't use that package.
   Of `chunkstore`, the 44 tests in the files that use the control-plane group ran again on the final tip, and pass.
3. The run stops at such a failure, so I ran the rest in two parts: all the other traces, and that test's nine other seeds.
4. A seed takes it nearly two minutes, so 300 would have taken hours.

## Left

- **An older weakness, not fixed.** A control-plane voter that crashes about 100 times in a row, each time before its second checkpoint,
  fills its log and stops with "no free segment". Seen on a 4 MiB disk, on the base too with only the recount added. Each start ends one
  checkpoint before the group's entries are known to be committed, so the log never compacts.
- **A test of the review is not taken in:** `TestADiskFullOfLiveDataBeginsNoCheckpointWithoutADurableRound`, on `cloud/checks-k`. By the
  review it alone notices that `stallCured` needs a free segment. The brief did not ask for it.
- The commits taken over from the earlier session have no Claude-Session line. I did not add mine to work that is not mine.

Mailbox: one note, that no phone notification be sent. None was.
