# Fixes of the mount run's full disks, after the review

**The result is `cloud/fulldisks-3`**, on main at `09947567`: one commit that only moves code (`d8af7f0a`), one that is the work
(`1f93a8f1`), and this report, to drop before landing. `cloud/fulldisks-2` is an earlier state on an older main: ignore it. After it was
pushed, main changed a line inside the moved block, so it no longer rebased, and the seed times had to go into its commit.

**One check failed, and it fails on main too**: seed 102 of the write-back run. See "A failure on main" below. **Until it is fixed,
`scripts/seeds.sh` is red for every branch on this main.**

## Per finding

| Finding | Done |
| --- | --- |
| 1, excuse (blocking) | A refusal is excused only if the write added data, noted before the device takes it, and the disk was at its `write_limit` within the last 100 ms. `refuseEarlySmall` and `refuseOver` are in `TestPlantedFullDiskBugsFailTheMountsRun` as `refuseEarly` and `refuseOver`; each is caught in 17 of 17 full-disk seeds, writing through and back |
| 2, hardly any writes (blocking) | The disks give room back and fill again 14 to 24 times a run, and the pool grants again meanwhile. A refused writer goes on over what landed, then stops. Copies are refused in 15 of 17 seeds. Each of the four tests has a floor (`fullTally`) |
| 3, jobs never run | They now come due, 4 to 15 a run, as the filler turns the disk over. So the hook stays, and posts each install up to 20 ms later in a pass of its own. The commit message is corrected |
| 4, size check loose after a refused copy | The copy's end goes back to what the file reached before |
| 5, limit lowered for other errors | Only a call that returned `ENOSPC` lowers it |
| Structure | `refusedWrite` is now `takeBack` (the size) and `goOn` (what the writer does next). The hand-outs are in `runreps_test.go` |

I disagree with no finding.

## Numbers

17 full-disk seeds of 0 to 59, on the final code. Writes that succeed, small disks against big:

| Run | Least | Median |
| --- | --- | --- |
| Through | 0.67 | 0.89 |
| Back | 0.69 | 0.89 |
| Copying | 0.59 | 0.89 |

The catch rate of every older plant is in the commit message. In those 17 seeds one is below half, `lossKept` (5 against 12). I ran it and
the two next lowest over seeds 60 to 359 too. Over all 106 full-disk seeds none is below half: `lossKept` 54 and 74, `lossToOwnOnly` 40
and 60, `noAbandon` 59 and 63. `staleKept`, `handOutStale` and `handOutFirst` are too rare for 17 seeds to say anything. `handOutStale`
was 16 against 22 over 396 seeds on the older main; I did not repeat that.

**Cost**: the four tests take 81, 75, 43 and 39 s side by side, against 61, 54, 34 and 30 s without the change.

## Decisions

- **The disk's fill is judged when the refusal goes out, not when the write comes in.** The review's version did both on arrival. A write can
  wait at the device for a session table while the disk fills, which would then have been a false failure. Whether it adds data is noted on
  arrival, as asked.
- **No 512-block allowance.** The run notes the fill before and after every event, on the device's clock, so the 100 ms are exact.
- **All small disks of a run are full together.** Drawn apart, one of three was nearly always full, so the run hardly buffered, and
  `lossToOwnOnly` fell to 3 against 11.
- **With a small disk, copies land over 1 MiB of the file.** On the same three blocks a full disk takes them as overwrites. Big-disk seeds are
  unchanged.
- **The two new plants are in the harness**, at the device's door, not in `internal/chunkstore`, so no product code changes for them.
- **`TestTheMountRunDrawsFullDisks` is gone**: the floors check the same in the four runs themselves, at no extra time.

## A failure on main (not fixed here)

    go test ./internal/fsclient -run '^TestAMountsHistoriesKeepTheirInvariantsWritingBack$' -seed 102

It fails on plain main at `09947567`, at the same step (144309), with all disks big. Four opens on daemon 1 wait from 27.4 s to the end of
the run (`invLive`). In the state dump the daemon's lease has run out, 4 frames are held for that, and its loop has no timer set. Bisecting
gives `68e16346` ("a change a fenced node sent is refused by the shard's leader") as the first bad commit; that may only be where the
seed's schedule moved onto it. From reading only: the run's daemon renews its lease in its passes and sets a timer for it only while a
flush is refused, so an idle one with held frames never wakes. That would be the harness and not the product, as a node has timers of
its own. I did not prove it.

## Checks

All on this code: after the tests ran only the seed times, one number in the checklist and the message changed, and the test binary is the
same byte for byte.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, on `1f93a8f1` | pass, govulncheck skipped | 5 min 22 s |
| `go test -count=1 -timeout 60m ./internal/fsclient` | pass | 1,479 s, beside others |
| `internal/node`, `cmd/rock-solid`, `internal/frontend/fuse` | pass | 582, 305 and 0.3 s |
| Four runs, 300 fresh seeds each from 920000 | 1,200 pass; 92 of each 300 have small disks | 39 min, beside others |
| `scripts/seeds.sh`, across crashes, copying, closing silently, 150 seeds each | pass | 180, 185, 169 s |
| `scripts/seeds.sh`, writing back, 150 seeds | **seed 102 fails, as on main**; I ran seeds 103 to 150, some of which its process then skipped, by hand, and they pass | 171 s |

The new times are in `scripts/seed-times.tsv`, at 4 times these, as lint's note says.

## Not checked

- govulncheck (its host is blocked here), the race detector, the conformance check, TLC.
- In 7 of 34 full-disk runs, writing through and back, no daemon hears a refusal, since a file that has its blocks is only
  overwritten. Those runs still fill, empty and clean the disks.
- The write-back row's time is from a run in which one of its four processes stopped early.

## Waits

About 3 hours in all. Set-up took 50 s. The checks and measurements ran twice, because main moved under the first round: about an hour
and a half of it. Nothing waited on anything outside the machine.
