READY, with two things left to you: `deep-former-lost` to its end, and seeds beyond one times their count.

Branch `cloud/formerdisk2-b`, two commits on `cloud/base-tests9-c` (b271999d): dfffe205 (modelgaps2) and 9a5fc94c (#498). Not `cloud/formerdisk2`, an earlier state.
Mailbox: the notes of 09:30, 10:55 and 11:00 were found and followed. `cloud/rejected` merges with this; see the end.

# Findings

1. **#498's spec change did not see #498's own order. Fixed.** With the rule out and the late report held to between the two losses, the pushed spec (9dc7b71c)
   passes `PrimarySource` whole, 605,095 states. The older excuse for a last copy counted a disk the table no longer names as holding nothing. Its negative
   broke only when the report came after both losses. With the new excuse the same run breaks.
2. **There is now one excuse, `LostBy`:** no disk can prove the write but one the table rightly let go. `Forgotten`, `OnlyDoubted`, `FormerDoubt`, `Released`, `RotTook` and
   the extra ghost records are gone. It covers two orders, named in the spec and in `epochs.md`:
   - both reports came before the control plane heard of a loss;
   - every disk that held the write lost it, or a record below it, so none can prove what it still maps (the order that broke `deep-former-lost`).
3. **It is as narrow as it says.** With no excuse at all for a disk the table let go, `ci-former-lost` breaks (run on the form of the spec just before). It passes (840,016 states, final form) once the table may forget
   the disk only after the first loss, and takes no activated report alone while an ask stands, as the leader never does.
4. **Three Go tests asserted a table the leader does not make. Fixed in modelgaps2.** `next()` refuses a recovered report of an interval a member asked to end. A new
   test holds the tests' table equal to the leader's. With the report late, the "unfound" write is in fact read from disk 3, and the test now says so.
5. **An older write does not come back through `Left`.** Recovery asks a left disk for the version peering kept and takes no other. The new test
   `TestAnOlderCopyOnADiskThePGLeftIsNotReadAsTheNewest` covers a disk that left with the older write, also one that came back stale and left again. The primary
   checks this twice, and the plant `sourceUnproven` undid only one; it now undoes both, and the test then reads the old bytes.
6. **A named disk dead for good holds nothing up**, but for one case: after a give-up of a *stopped* PG, peering waits for every disk the table names, so for
   this one too, until `disk lost`. The commit said "peering waits for nobody new"; the docs and the message now name the case.
7. **MINOR, older than this change, not fixed:** recovery reads at most 32 left disks (`maxFormers`), the lowest IDs first. A PG that never recovers while more than 32
   disks pass through it would not read the others in that interval. Only read, not run.

**The three older tests #498 changed:** its changes were right, but the cause was finding 4, not the new rule. They sit in modelgaps2 now, and no rule was dropped.

**The rest of question 2.** A split, a give-up, a pool's deletion and a disk gone from the pool: #498's own test, read and mutated. A leader change: the next table is a function of
the last one and the reports alone, so it is the same as a late report. A table of the release before: the same encoding, and the late-report test starts from
the state it would hold. New: the placement test's random runs deliver activated reports late and check every table: a disk stays named until an interval without it recovers.

# Mutations

| Undone alone | Caught by |
| --- | --- |
| Past intervals' disks; those of the new entry instead of the old | `TestALateActivatedReport...`, `TestPlacementKeepsItsRules` |
| The ended interval's members; `Left` carried over; `Left` cleared on recovery; members kept out of `Left` | 2 to 3 tests each |
| The leader's or the tests' refusal of a report beside an ask | `TestAnAskHoldsOff...`; `TestTheTestsTable...` |
| Trace mapping: past intervals; the order of the fold | the late-report traces |
| `FormerNext`: the ask, the disk line, `Left`; `LostBy`: the condition on disks | `neg-former-lost-no-ask` or `neg-former-late-report` |

Conjuncts nothing noticed were removed. For the ask, the negative then passed whole. For the others it was stopped at 500 s, past the 26 steps at which it breaks. These were run on forms of the
spec shortly before the final one; the final one was not mutated again conjunct by conjunct.

**What each excuse lets through**, in distinct states it alone excuses in `PrimarySource`:

| Configuration | `FormerNext` | `LostBy`, no disk can prove it | `LostBy`, only a disk let go can |
| --- | --- | --- | --- |
| `ci-former-lost` (892,756) | 12,091 | 5,706 | 50 |
| `ci-former-unproven` (209,846) | 0 | 5,702 | 0 |

# Checks

Final spec and Go code. Several ran at once on 4 CPUs, so times are high.

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE` at the base | pass, govulncheck too | 4 min |
| `internal/chunkstore` whole, in 8 processes one after the other | 1,145 pass, 8 skip | 38 min |
| `internal/node`, `internal/meta`, `cmd/rock-solid`, `ops`, `trace`, `tools/tracedata`, `tools/votersdata` | pass | 10, 2, 5 min, seconds |
| `ci-former-lost` / `-unproven` / `-left` / `-source` / `-stale` | pass, 892,756 / 209,846 / 189,650 / 174,458 / 20,916 states | 475 / 201 / 220 / 269 / 18 s |
| `ci-unfound-disproved`, `ci-giveup-left`, `ci-sources-torn` | pass, 31,390 / 39,201 / 9,875 | 54 / 45 / 20 s |
| 17 other ci configurations that lose a record, or a header to rot (the older excuse is narrower there now) | pass; the slowest `ci-giveup-lose` | 22 to 1,109 s |
| The 10 negatives with former disks or `GiveWayUnclean`, `neg-unfound-ahead`, `neg-list-past-restart-image` | each breaks what it names | 5 to 340 s |
| The first commit alone: `ci-former-lost`, `ci-former-unproven`, its two negatives, its Go tests | pass | 931, 424, 21, 21, 148 s |
| checks-j's extra run with disk 3 restarting (`review_o_O3`), which broke at 28 steps | no break to depth 32, 3.2 million states, stopped by its time limit | 1 h |
| `scripts/pathcost.sh --check epoch`; `scripts/fault-cost.sh` | pass; `node-reboot` measured again over 72 seeds, within | 4 s; 3 min |
| `scripts/conform.sh`, epoch, `FIRST=991231 COUNT=20` | 59 traces pass | 26 min |
| Plants `forgetAtLateReport` (four orders), `oldReport`, `removeOnActivation`, `listImageHolder`, `sourceUnproven`, seeds 0 to 9 | each caught | under 17 min |

`readOldDisk` fired on none of those 10 seeds, so that run says nothing of it.

**Fresh seeds, first seed 302150:** no failure.
- `TestPlacementKeepsItsRules` at 3 times its count, 3,000 seeds. 23 other chunkstore tests of peering, moves, faults, rot, lost records, give-ups and splits at **once** their count.
- 10 node tests at 100 seeds each. The brief's `TestMountsRideOutNodeFaults` does not exist in the repository; I took those that put faults on nodes, among them
  `TestMountsWriteBackUnderTheLeadersGrants`, `TestTheSwarmRunKeepsItsInvariants` and `TestADriveThatKeepsFlickeringEndsOutAndLosesNoWrite`.
- `TestChunkClientsWriteAcrossPrimaryChangesAndAFence` at its count from 402150.

Two whole runs of `internal/chunkstore` were killed for lack of memory beside TLC; the row above is the run in parts after them.

# Not done

- `deep-former-lost` and `deep-former-faults`: not run at all here, as you asked for the first on another machine. The order that broke the first is now `ci-former-unproven`.
- Seeds at 3 times their count, but for one test: it did not fit in five hours. About 25 other chunkstore tests of `scripts/seeds.sh`, of the store, cleaner and clients, got no fresh seeds.
- `ci-former-unproven`'s time in `model-times.tsv`, 100 s, is an estimate.

# A merge with `cloud/rejected`

- Conflicts: `epochs.md` (Sources, one long paragraph, both texts wanted); `replica.go` (its plants moved to `replica_plants.go`, where `formerNewestOnly` goes);
  `epoch_unfound.tla`, `model-rules.tsv`, `model-times.tsv` (rows of both). `epoch.tla` merges by itself.
- No rule contradicts the other. A left disk that maps the kept version under gated ones serves it there, and `Proves` here counts it as able to.
- Run on the merged tree: `ci-former-under-gated`, `ci-former-unproven`, `neg-former-newest-only`, `neg-former-late-report` and the former-disk Go tests, all as they should.
  The merge itself is not pushed.
