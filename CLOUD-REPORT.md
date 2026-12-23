# Cloud report: full disks drawn per seed, the mount run

No loss of acknowledged data was found, no seed failed, and none is left out.

## What was done

- The four `TestAMountsHistoriesKeepTheirInvariants…` runs (`WritingBack`, `AcrossCrashes`, `Copying`, `ClosingSilently`) draw their
  devices' disks from the seed, in `internal/fsclient/rundisks_test.go`. One seed in 3 gets one to three disks of 256 to 319 MiB, the
  smallest a node accepts. A filler holds each at its `write_limit`, and the pool then grants nothing.
- The harness never ran the merge and cleaner jobs a device hands its loop. Small disks now run them; without them a full log's
  cleaner stops and writes wait for ever. Big disks still run none, so that their seeds keep their schedule.
- The new excuse: `ENOSPC` from a write or copy whose own bytes a small disk refused, heard by its own daemon while the call ran.
  `TestAFullDiskExcusesOnlyTheWriteItRefused` has 12 cases it must not excuse, `TestADaemonNotesARefusalOnlyOfAWriteItAwaits` 5.
- A new check: no file's size passes the end of the writes no full disk refused.
- Two plants, `refusedAcked` and `refusedCounted`: both are caught at seed 2 of the default 1 to 20.
- The checklist item is ticked.

## Measured

- Seeds that fill a disk: 7 of the default 20, 17 of seeds 0 to 59. Every seed that draws a small disk fills it. The plants fail 16 and
  15 of those 17.
- Time of the default seeds, the four tests side by side on 4 CPUs, one run each, so differences are partly noise:

  | Test | Before | After |
  | --- | --- | --- |
  | AcrossCrashes | 82 s | 74 s |
  | WritingBack | 83 s | 73 s |
  | Copying | 44 s | 40 s |
  | ClosingSilently | 42 s | 41 s |

  The new tests add about 17 s to the package.
- Schedules: over seeds 1 to 16, writing through and back, every seed that draws no small disk has the same operations and step count
  as before. Every seed that draws one moved. Of the pinned seeds, 1543 (`docs/tech-debts.md`) would have moved, so it draws none. The
  found-seed tests and the older plants do not draw.

## Checks run, all passing

| Check | Time |
| --- | --- |
| 1,020 fresh seeds: 360 `WritingBack` from 5000000, 360 `AcrossCrashes` from 5100000, 150 `Copying` from 5200000, 150 `ClosingSilently` from 5300000 | 18 min 18 s |
| All tests of `internal/fsclient`, `internal/node` and `internal/sim`, in 18 parts, 4 at a time (960 pass, 5 skip themselves) | 9 min 20 s |
| `scripts/seeds.sh` with the four changed tests, 150 seeds each | 10 min 14 s |
| `scripts/lint.sh` after committing, the model gate included | 2 min 34 s |

## For the coordinator to look at

A write under a space grant that finds the log out of room is never answered "no space", though `docs/design/capacity.md` says it is
("Only the reserve free, nothing to clean", reaching the writer at its next `fsync`). I tried it with a temporary change, not kept: the
filler wrote under a grant until the log ran out, over seeds 2, 3 and 7. All 10 failed writes were answered `StatusRefused`, and none
`StatusNoSpace`. `Replica.fail` answers so, and asks for a new interval of the PG. This run has no control plane to give one, so the
PG's later writes waited, and 3 of the 9 runs failed the liveness check.

I did not find out what happens with a control plane. My guess is that the client sends the write again, and it fails again each
interval, until the disk is marked down or frees room. Either the page or the code should change. This is why no drawn disk refuses a
granted flush, and those refusals stay the made-up ones.

## Not checked

- Other seeded tests' per-commit seeds: `scripts/seeds.sh` ran only the four changed tests.
- `scripts/lint.sh --full`, the conformance check, TLC and the race detector.
- The branch starts from `5ef4e293`. main has moved since. The branch merges into it without conflicts, but no test ran on the merge.

## The machine and the instructions

- govulncheck could not reach `vuln.go.dev` and was skipped, as expected. Nothing else was missing.
- Waits: only for the checks above. Nothing queued.
- Every project instruction I used worked here.
