# Review of e96e9196d: the epoch model's slow checks made faster (#317)

**Verdict: LAND.** Nothing blocking. No sign that the faster checks check less: every changed operator is the old one, four pairs of
configurations agree to the last count, and each removed configuration's behaviors are held by those that remain.

Machine: 4 CPUs, 15 GB, 2 TLC workers a run, two runs at once, `epoch.tla` of 8d91c2418 ("base") and of e96e9196d ("tip").
The scratch modules are in `models/epoch/review/`; `run.sh CFG` there replays one.

## Checks

| Check | Result | Time |
| --- | --- | --- |
| `scripts/lint.sh`, `MODEL_GATE_BASE=8d91c2418` | passed (the vulnerability check is skipped outside CI) | 101 s |
| Old and new operators side by side, 9 configurations | equal | 20 to 632 s each |
| Four pairs of configurations, base and tip, with coverage | equal | table below |
| 12 negatives at the tip | each fails by the property it names | 7 to 527 s each |

## 1. Is every changed operator equal to the old one for all states?

Yes.

- **PrimDisk, PrimNode** (run, all inputs): `prim.tla` compares old and new over every member list of 0 to 4 of 4 disks, repeats
  included, every mark of every disk and three hostings, one with every disk gone: 82,863 cases, no difference. An empty list or
  one with none up gives 0 in both. `FirstUp` is undefined with none up, and both callers ask `NoneUp` first.
- **Leads, OwnCopy, OpenGrant, Elect** (read): each is a conjunct moved or repeated. `Recover`, `FullLate` and
  `GoneRefusesRecovery` hold `Leads` of the same node and PG, `RecoverLate` and `CopyMaps` (so `RecoverOver` and
  `RecoverReplay`) hold `OwnCopy(n, c, x)`, and `Elect` holds `Raft`; `A /\ B` is `B` where B implies A. `OpenGrant` has the same
  conjuncts in another order. No guard named first can be undefined where the old order was defined: `Leads` reads `pr`, `tbl`
  and `ivs` at a node's own table, `OwnCopy` reads only records `dec` holds whole. `FairSpec` names the actions themselves,
  unchanged.
- **The same, run**: `epoch_eq.tla` holds the old `Protocol`, `Choices`, `Leads`, `OpenGrant`, `PrimDisk` and `PrimNode` beside the
  new, steps by either, and checks on every step that old and new `Protocol` agree and old and new `Choices` agree. It passes on
  `ci-twice-back` (62,794 states), `ci-transfer` (99,786), `ci-held-reply` (54,309), `ci-full-moved` (19,764), `ci-header-rot`
  (14,885), `ci-lone-clean-maint` (11,363), `ci-gates` (6,450), `ci-full-source` (6,168) and `ci-held-live` (2,937).
- **Controls**: the same check with one step taken out of the old side must fail, or it proves nothing of that step. It fails for
  `Recover` (on `ci-held-live`), `FullLate` (`ci-full-source`), `Elect` (`ci-transfer`) and `OpenGrant` (`ci-gates`), each on a
  configuration above. `RecoverReplay` and `GoneRefusesRecovery` are caught too, but on neg-replay-clears-later-list's plan and on
  `ci-refills`, which I did not run to the end with both sides whole; `RecoverOver` is met in the third pair below. No run of mine
  took `RecoverLate`: for it there is only the reading.

## 2. Four configurations at both commits

| Configuration | States generated | Distinct | Depth | Base | Tip |
| --- | --- | --- | --- | --- | --- |
| `ci-restarts-moved` | 1,297,819 | 252,076 | 29 | 1,062 s | 753 s |
| `ci-stays-new-in2` | 1,132,543 | 259,004 | 27 | 1,161 s | 847 s |
| `ci-refills-stay` | 4,754,046 | 954,989 | 31 | 1,753 s | 1,206 s |
| `ci-transfer` (Raft, two clocks) | 189,993 | 99,786 | 44 | 117 s | 88 s |

All three numbers are the same at both commits, for each. The coverage too: `assigncmp.py` counts how often TLC evaluated each
assignment of a primed variable, matched by its text, and no count differs (247 to 249 assignments, of which 73, 64,
117 and 29 were taken, in the table's order). So no step became unreachable or is taken twice. `ci-refills-stay` takes the late copies (`RecoverOver`, 3,880 evaluations of
its assignment); none of the four takes `GoneRefusesRecovery`, `RecoverReplay` or `RecoverLate`. The times are with coverage on and vary with what ran beside them.

## 3. The merged ci-restarts-at1 to -at3

Nothing fell between them.

- The eight old and four new configurations differ only in SPECIFICATION and Plans: every constant, invariant and property is the
  same (compared by diff).
- `restarts.py` transcribes the step filters and lists every order of plan steps, one restart of node 1, 2 or 3, and the first
  version ordered: of ReplicaThenMaint's 136 histories the old eight hold 136 and the new four 136. Leaving out any one of the four
  loses 15 to 48. All 11 histories of Restarted and all 6 of Reformatted are in the new -at1.
- "Only ReplicaThenMaint is checked in the last three" is right. Reformatted's flags hold no "restart". Restarted's plan has no
  change, `step` moves only while `step <= Len(plan.m)`, so it stays 1. All have one fault at most, so no behavior restarts twice.
- "aimed", "aimed1" and "stop2" change nothing else here: their other uses are in Format, Fill and Freeze, which these plans never take.

I did not run the four merged configurations myself.

## 4. The four removed configurations

- **ci-resend-recovered-late**: right, and proved by running. Its cfg differs from ci-resend-trim's parts in SPECIFICATION and
  Plans, and the parts check one invariant more (`StaleOnlyHeard`). TrimPlans' recovered plan with no Trim step gives 447,640
  distinct states, 3,329,312 generated, depth 32: what the removed configuration gives too, on the tip's
  `epoch.tla`. With `RecoveryForgetsIds` planted, the removed
  one breaks `AppliedOnce` (205 s) and so does ci-resend-trim (277 s).
- **ci-resend-fence**: right. The cfgs differ in SPECIFICATION, Plans and MaxFormat (1, now 0), which the plan, having no
  "format", never uses. The removed configuration as it was, and the trim plan with no Trim step and MaxFormat 0, both
  give 821,340 distinct states, 6,613,865 generated, depth 31. With `FenceNotCarried`, the
  bug its plan catches (neg-resend-fence), planted in the parts, ci-resend-fence-trim passes (765 s) and
  ci-resend-fence-trim-in2 breaks `AppliedOnce` (330 s), as it should: the counterexample first orders the write in interval 2. So
  -in2 is the part that must not go.
- **ci-refills-two-second, ci-refills-down-restart-second**: right (read). The cfgs differ in Plans alone, by which of
  Partial2's two writes is sent. The writes differ in `blk` alone, each is alone in its plan, so the write's index is 1 in both,
  and the spec uses a block number only for equality and as an index over all of `1..Blocks[c]`. Run for the first pair:
  both writes' plans give 230,988 distinct states, 1,363,813 generated, depth 32. The second pair is only read.

## 5. Negatives and plants

- No doc, script, workflow, rule row or other configuration names a removed file. The one near miss, `ci-resend-fence*.cfg` in
  `docs/design/chunkstore.md:73`, still matches the three trim parts, which check what it says.
- Run at the tip, each failing by the property on its first line: resend-fence, resend-recovery-ids (`AppliedOnce`),
  resend-recovery-whole-range (`AckedOnMinLive`), recover-from-listed (`MergesOnKept`), recovery-covers-at-read,
  recovery-read-old-disk (`NothingCommittedDropped`), full-only-at-decision (`FoundRecovered`; TLC says only "temporal", and it is
  the one property checked), replay-clears-later-list (`ReadsAcked`), remove-before-recovered (`RemovalKeepsCopies`),
  abort-keeps-term, transfer-keeps-lease (`OneLeaseholder`), fresh-grant-no-table-check (`OneReader`).
- The claim that no planted bug loosens a condition now named first is right: `Leads`, `OwnCopy`, `Raft` and `OpenGrant`'s moved
  conjunct hold no `Bug(...)` (read).

## 6. What no configuration reaches, before and after

No blocker, none of it new.

- **Trimming with a restart**: "trim" is only in TrimPlans and ResendFenceTrimPlans, and neither has "restart", so no
  configuration checks that a watermark outlives one (read).
- **A fenced session with late copies or late refusals**: ResendFencePlans has neither "late" nor "past" (read).
- **Raft elections with lease expiry left open**: every plan with "raft" runs with `Clocks = TRUE`, so `Elect`'s `lapse` branch is
  never true (read).
- **ReplicaThenMaint with two restarts**: MaxFault is 1 (read).
- `ci-twice-back` takes no Recover or late step and `ci-refills-together` no Recover step (coverage). The first file's comment says
  as much of the case it cares about; `docs/design/epochs.md:174` names it on the recovery row, where it checks missing lists alone.

## Findings

1. **MINOR** (run) `models/epoch/epoch.tla:3347`, `:3350`, `:3378`, `:3391`: spec mutation (`scripts/specmut.sh`) can no longer test five
   guards. It drops one guard at a time, and `Leads` in FullLate and GoneRefusesRecovery, `OwnCopy` in RecoverLate and CopyMaps,
   and `Raft` in Elect now stand twice, so dropping either leaves the other: both mutants survive for ever, and `specmut` lists
   four more mutants (392, was 388). Replay: put TRUE for `OwnCopy(n, c, x)` in RecoverLate and run `ci-twice-back`: at the base
   the state space grows from 62,794 to 66,906 states, at the tip it stays 62,794. No verdict I ran changes by it: that mutant passed
   `ci-twice-back` at the base too, as `Leads` dropped from FullLate passed `ci-full-source`. `Leads` in Recover stood twice already.
   Fix: have `specmut` skip the guards of `Protocol` and `Choices` and drop the inner one together with its copy, or say in the
   comment at `:3338` that these survivors are expected.
2. **MINOR** (run) `models/epoch/epoch_split.tla:15`, `:16`, `:22`, `:23`: `SpecAt2`, `SpecAt3`, `SpecAt1Node2` and `SpecAt1Others`
   have no configuration left. Fix: delete them, with `NextAt2` and `NextAt3`, and the comments on them.

## Not checked

- The commit's seconds, and the deep configurations' states and times (deep-gates, deep-bounce).
- The state counts of the table's other configurations, which are the author's.
- Negatives beyond the twelve; the gate runs them all.
- `RecoverLate` in a run (item 1).
