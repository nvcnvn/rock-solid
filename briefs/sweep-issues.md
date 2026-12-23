# The open issues the seed sweep filed, with their comments (public text, copied 2026-12-24)

## #489 sweep: TestMountsWriteBackUnderTheLeadersGrants fails at eea375531a87
The seed sweep's range 2051997344 at eea375531a877809df8fa57dd7a91444ec724f15 failed `TestMountsWriteBackUnderTheLeadersGrants` in `internal/node` (the fleet's chunk box-2051997344-1798049686).

### box-2051997344-1798049686, seed 43561082661

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-eea375531a87 eea375531a877809df8fa57dd7a91444ec724f15 && cd ../replay-eea375531a87
go test ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 43561082661 -seeds.first=43561082640
```

Replayed twice on the same runner: failed both times.

<details><summary>The log's last lines</summary>

```
--- FAIL: TestMountsWriteBackUnderTheLeadersGrants (9.62s)
    nodes_run_test.go:526: pool placed at 7169135
    nodes_wb_test.go:920: seed 43561082661: at 113026195 a process still holds a file open
    seeds.go:70: replay: go test ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 43561082661 -seeds.first=43561082640
FAIL
FAIL internal/node TestMountsWriteBackUnderTheLeadersGrants over part 4/8 of 40 seeds
```
</details>


### comment 2026-12-23T19:58:51Z
Triage: **no-model-trace**. `TestMountsWriteBackUnderTheLeadersGrants` seed 43561082661 at eea375531a87 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/node -run '^TestMountsWriteBackUnderTheLeadersGrants$' -seed 43561082661`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T21:57:34Z
Triage of `TestMountsWriteBackUnderTheLeadersGrants` seed 43561082661 at eea37553:
- at eea37553, twice: fail, fail (deterministic); pool placed at 7169135
- seed 43561082661 at main 09947567: fail; pool placed at 7169135
- seed range 9 (40 seeds, 410 s) at main 09947567: pass
- same invariant at main: yes, by seed 43561082661 only

## #455 sweep: TestAuditorQuietOnAHaltedReplica fails at 35f7423b5298
The seed sweep's range 2148033972 at 35f7423b5298a1ed697092d410006bb3ddde5db1 failed `TestAuditorQuietOnAHaltedReplica` in `internal/node` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51308415137)).

A gate's fresh seeds found this on 94964d6865b4ad434b6e5283c372005094bdf089, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 322205095952

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-35f7423b5298 35f7423b5298a1ed697092d410006bb3ddde5db1 && cd ../replay-35f7423b5298
go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322205095952 -seeds.first=322205095800
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestAuditorQuietOnAHaltedReplica (0.57s)
    nodes_run_test.go:554: pool placed at 7376842
    nodes_run_test.go:737: settling from 22956483, settled at 22958694
    nodes_audit_test.go:276: seed 322205095952, halted leader: the run failed: invariant "every running replica holds the committed epoch and session version within three heartbeats": at 25961162 device 0x400 holds epoch 1 and session version 0, below the 5 and 0 committed
        state:
        every node's facts, once a simulated second before the failure and at each store's stop, in /tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322205095952-1037396971:
          t000021.045259
          t000022.049868
          t000023.050686
          t000024.053603
          t000025.054437
          t000025.961966  the first sight of "every running replica holds the committed epoch and session version within three heartbeats": at 25961162 device 0x400 holds epoch 1 and session version 0, below the 5 and 0 committed
          t000028.059346
          t000029.061940
          t000030.065861
          t000031.066206
          t000032.068309
          t000032.961618  now
          rock-solid facts --diff --from /tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322205095952-1037396971/t000025.054437,/tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322205095952-1037396971/t000025.961966
          rock-solid status --from /tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322205095952-1037396971/t000025.961966
    seeds.go:70: replay: go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322205095952 -seeds.first=322205095800
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/node	0.594s
FAIL
FAIL internal/node TestAuditorQuietOnAHaltedReplica over 1 seeds
```
</details>


### comment 2026-12-23T11:58:28Z
Triage: **no-model-trace**. `TestAuditorQuietOnAHaltedReplica` seed 322205095952 at 35f7423b5298 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322205095952`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T20:28:22Z
**Seen again 2 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-23 20:28 | 163354059996 | 5f15d742281e2360211e43690f448ff18b82f220 | 2051997352 | 2 of 2 | `go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 163354059996 -seeds.first=163354059900` | `invariant "the auditor confirms no violation"` |
| 2026-12-23 20:36 | 322130326426 | 5f15d742281e2360211e43690f448ff18b82f220 | 2147535509 | ? of 2 | `go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322130326426 -seeds.first=322130326350` | `invariant "the auditor confirms no violation"` |

The newest, whole:

The seed sweep's range 2147535509 at 5f15d742281e2360211e43690f448ff18b82f220 failed `TestAuditorQuietOnAHaltedReplica` in `internal/node` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51427592210)).

A gate's fresh seeds found this on 54cb53a0ca95dfdacef42665ac3586b2fbc5721b, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 322130326426

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-5f15d742281e 5f15d742281e2360211e43690f448ff18b82f220 && cd ../replay-5f15d742281e
go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322130326426 -seeds.first=322130326350
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestAuditorQuietOnAHaltedReplica (0.42s)
    nodes_run_test.go:526: pool placed at 8379996
    nodes_run_test.go:709: settling from 25180186, settled at 29876341
    nodes_audit_test.go:276: seed 322130326426, halted leader: the run failed: invariant "the auditor confirms no violation": at 31267022 the auditor confirmed 1 violations:
        audit of sim at 0001-01-01 00:00:00 UTC, leader node-3 in term 4: 7 passed, 1 unknown, 1 failed
          passed   AtMostOneLeader       
          passed   DiskIsItsLog          
          passed   NothingAheadOfCommit  
          FAILED   OneReader             PG 1.0: disk 4 on node-4 (interval 3) and disk 2 on node-5 (interval 5) both hold read leases at once
          unknown  NoFencedWriteApplied  node-4 holds no session table yet; node-6 holds no session table yet; node-5 holds no session table yet
          passed   NoFenceWhileLeased    
          passed   TablesForward         
          passed   ReportsHold           
          passed   NamedHalted           
        unknown proves nothing either way: the reads could not rule out skew, a restart or a missing leader read
        → rock-solid audit --explain <check>
        
        state:
        every node's facts, once a simulated second before the failure and at each store's stop, in /tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322130326426-1990094070:
          t000027.053466
          t000028.056798
          t000029.058022
          t000030.060076
          t000031.061088
          t000031.267022  now
          rock-solid status --from /tmp/rock-solid-facts-TestAuditorQuietOnAHaltedReplica-seed322130326426-1990094070/t000031.267022
    seeds.go:70: replay: go test ./internal/node -run '^TestAuditorQuietOnAHaltedReplica$' -seed 322130326426 -seeds.first=322130326350
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/node	0.437s
FAIL
FAIL internal/node TestAuditorQuietOnAHaltedReplica over 1 seeds
```
</details>


### comment 2026-12-23T21:53:43Z
Triage of `TestAuditorQuietOnAHaltedReplica` seed 322205095952 at 35f7423b:
- at 35f7423b, twice: fail, fail (deterministic); invariant "every running replica holds the committed epoch and session version within three heartbeats"
- seed 322205095952 at main 09947567: fail; invariant "every running replica holds the committed epoch and session version within three heartbeats"
- seed range 9 (150 seeds, 111 s) at main 09947567: pass
- same invariant at main: yes, by seed 322205095952 only

## #442 sweep: TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen fails at 672f115e8c67
The seed sweep's range 2148225688 at 672f115e8c6746dfad8a3dbc604b47a78c5583b4 failed `TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen` in `internal/meta` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51281141297)).

A gate's fresh seeds found this on 35f7423b5298a1ed697092d410006bb3ddde5db1, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 4296451377303

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-672f115e8c67 672f115e8c6746dfad8a3dbc604b47a78c5583b4 && cd ../replay-672f115e8c67
go test ./internal/meta -run '^TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen$' -seed 4296451377303 -seeds.first=4296451376000
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen (0.30s)
    openrun_test.go:761: seed 4296451377303: invariant "a session whose group kept a majority is never evicted": at 21351458 the owner on node 0 (term 6) evicted session 22 of client 1 for a lease of asks to re-register: its grace period started at 19859157, it last asked the session to re-register at 21324120, its leader lease holds
        the steps it names:
          1. at 19859157: node 0 owns the group in term 6, its grace period starts
          2. at 19859157: node 0 is cut off from node 5 (one way false)
          3. at 19860157: node 0 takes table version 19: it waits on 3 sessions
          4. at 19860157: node 0 (term 6) waits on session 22 to re-register
          5. at 19860157: node 0 (term 6) asks session 22 to re-register
          6. at 19861207: node 0's leader lease in term 6 holds
          7. at 19957198: node 0 (term 6) asks session 22 to re-register
          8. at 20002199: node 0's link to node 5 heals
          9. at 20048326: node 0 (term 6) asks session 22 to re-register, 15 times to 21324120
          10. at 21351458: node 0 (term 6) asks to evict session 22
          11. at 21351458: node 4 crashes
    seeds.go:70: replay: go test ./internal/meta -run '^TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen$' -seed 4296451377303 -seeds.first=4296451376000
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/meta	0.329s
FAIL
FAIL internal/meta TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen over 1 seeds
```
</details>


### comment 2026-12-23T11:07:16Z
Triage: **no-model-trace**. `TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen` seed 4296451377303 at 672f115e8c67 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/meta -run '^TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen$' -seed 4296451377303`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T21:58:08Z
Triage of `TestAnOrphanIsNeverFreedWhileALiveSessionHasItOpen` seed 4296451377303 at 672f115e:
- at 672f115e, twice: fail, fail (deterministic); invariant "a session whose group kept a majority is never evicted"
- seed 4296451377303 at main 09947567: fail; invariant "a session whose group kept a majority is never evicted"
- seed range 9 (2000 seeds, 82 s) at main 09947567: pass
- same invariant at main: yes, by seed 4296451377303 only

## #441 sweep: TestStatusTellsTheTruthAcrossFaults fails at 825e0e6bbb58
The seed sweep's range 2148391947 at 825e0e6bbb587ce8cb1f68b91efc6df425ee8992 failed `TestStatusTellsTheTruthAcrossFaults` in `internal/node` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51286298140)).

A gate's fresh seeds found this on 82a52f2ddc0b5ab32212778d660405f43f31569a, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 85935678003

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-825e0e6bbb58 825e0e6bbb587ce8cb1f68b91efc6df425ee8992 && cd ../replay-825e0e6bbb58
go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85935678003 -seeds.first=85935677880
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestStatusTellsTheTruthAcrossFaults (0.85s)
    nodes_run_test.go:552: pool placed at 7386216
    nodes_run_test.go:735: settling from 27781590, settled at 29707607
    nodes_status_test.go:642: seed 85935678003: invariant "status tells the truth": at 13329650 status lies:
          rule 2: pg_peering "4 PGs peering" names "rock-solid explain pg 1.0", which no fault affected
        its summary: One more failure can lose acknowledged writes. 1 PG with one clean copy of some chunk.
        ground truth: broken [PG 1.1 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.2 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.4 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.6 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 control plane: no leader since 13329650 control plane: voter node-3 is down or paused since 13329650 disk 4 on node-5 serves nothing since 11612942]; affected [(member slots uneven across disks) disk 3 disk 4 group (metadata) group control-plane node node-3 node node-5 pg 1.1 pg 1.2 pg 1.3 pg 1.4 pg 1.5 pg 1.6 pg 1.7 pool 1]
        state:
        every node's facts, once a simulated second before the failure and at each store's stop, in /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85935678003-3827169814:
          t000010.011073
          t000011.011681
          t000012.011896
          t000013.012937
          t000014.014495  the first sight of "status tells the truth": at 13329650 status lies:
          rule 2: pg_peering "4 PGs peering" names "rock-solid explain pg 1.0", which no fault affected
        its summary: One more failure can lose acknowledged writes. 1 PG with one clean copy of some chunk.
        ground truth: broken [PG 1.1 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.2 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.4 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 PG 1.6 has 1 live members, below min_live 2, disks [4] serving nothing since 11612942 control plane: no leader since 13329650 control plane: voter node-3 is down or paused since 13329650 disk 4 on node-5 serves nothing since 11612942]; affected [(member slots uneven across disks) disk 3 disk 4 group (metadata) group control-plane node node-3 node node-5 pg 1.1 pg 1.2 pg 1.3 pg 1.4 pg 1.5 pg 1.6 pg 1.7 pool 1]
          t000035.047133
          t000036.047265
          t000037.048355
          t000038.049223
          t000039.049578
          t000039.710584  now
          rock-solid facts --diff --from /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85935678003-3827169814/t000013.012937,/tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85935678003-3827169814/t000014.014495
          rock-solid status --from /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85935678003-3827169814/t000014.014495
    seeds.go:70: replay: go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85935678003 -seeds.first=85935677880
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/node	0.923s
FAIL
FAIL internal/node TestStatusTellsTheTruthAcrossFaults over 1 seeds
```
</details>


### comment 2026-12-23T09:41:50Z
Triage: **no-model-trace**. `TestStatusTellsTheTruthAcrossFaults` seed 85935678003 at 825e0e6bbb58 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85935678003`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T12:44:50Z
**Seen again 3 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-23 12:44 | 85902879483 | 24bfff1aac3a9de880dd437dc0ff7be8544e4a6b | 2147571985 | ? of 2 | `go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85902879483 -seeds.first=85902879400` | `invariant "status tells the truth"` |
| 2026-12-23 12:58 | 85902879614 | 24bfff1aac3a9de880dd437dc0ff7be8544e4a6b | 2147571985 | ? of 2 | `go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85902879614 -seeds.first=85902879400` | `invariant "status tells the truth"` |
| 2026-12-23 15:00 | 85900375799 | 24bfff1aac3a9de880dd437dc0ff7be8544e4a6b | 2147509389 | ? of 2 | `go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85900375799 -seeds.first=85900375560` | `invariant "status tells the truth"` |

The newest, whole:

The seed sweep's range 2147509389 at 24bfff1aac3a9de880dd437dc0ff7be8544e4a6b failed `TestStatusTellsTheTruthAcrossFaults` in `internal/node` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51343521821)).

A gate's fresh seeds found this on 6d426810648d9b030b68bfb95d0525f3a5deb7aa, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 85900375799

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-24bfff1aac3a 24bfff1aac3a9de880dd437dc0ff7be8544e4a6b && cd ../replay-24bfff1aac3a
go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85900375799 -seeds.first=85900375560
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestStatusTellsTheTruthAcrossFaults (0.79s)
    nodes_run_test.go:542: pool placed at 7336584
    nodes_run_test.go:725: settling from 30153219, settled at 32573281
    nodes_run_test.go:725: settling from 42576786, settled at 46169679
    nodes_run_test.go:725: settling from 71189231, settled at 72302744
    nodes_status_test.go:642: seed 85900375799: invariant "status tells the truth": at 69861635 status lies:
          rule 1: the state is healthy while PG 1.0 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.2 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.4 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.6 has 1 live members, below min_live 2, disks [1] serving nothing
        its summary: Whether the data is safe is not known: PG 1.0 has a member up in the cluster map on disk 1, which node-5 did not report to this collector.
        ground truth: broken [PG 1.0 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.1 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.2 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.3 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.4 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.5 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.6 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.7 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 disk 1 on node-5 serves nothing since 68618997 disk 2 on node-5 serves nothing since 68618997 disk 4 on node-4 serves nothing since 68618997]; affected [(grants counted on the pool) disk 1 disk 2 disk 3 disk 4 group (metadata) group control-plane node node-1 node node-3 node node-4 node node-5 node node-6 pg 1.0 pg 1.1 pg 1.2 pg 1.3 pg 1.4 pg 1.5 pg 1.6 pg 1.7 pool 1]
        state:
        every node's facts, once a simulated second before the failure and at each store's stop, in /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85900375799-4167750766:
          t000066.105322
          t000067.107188
          t000068.107810
          t000069.113937
          t000070.114987  the first sight of "status tells the truth": at 69861635 status lies:
          rule 1: the state is healthy while PG 1.0 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.2 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.4 has 1 live members, below min_live 2, disks [1] serving nothing; PG 1.6 has 1 live members, below min_live 2, disks [1] serving nothing
        its summary: Whether the data is safe is not known: PG 1.0 has a member up in the cluster map on disk 1, which node-5 did not report to this collector.
        ground truth: broken [PG 1.0 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.1 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.2 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.3 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.4 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.5 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 PG 1.6 has 1 live members, below min_live 2, disks [1] serving nothing since 56888251 PG 1.7 has 0 live members, below min_live 2, disks [2 4] serving nothing since 68618997 disk 1 on node-5 serves nothing since 68618997 disk 2 on node-5 serves nothing since 68618997 disk 4 on node-4 serves nothing since 68618997]; affected [(grants counted on the pool) disk 1 disk 2 disk 3 disk 4 group (metadata) group control-plane node node-1 node node-3 node node-4 node node-5 node node-6 pg 1.0 pg 1.1 pg 1.2 pg 1.3 pg 1.4 pg 1.5 pg 1.6 pg 1.7 pool 1]
          t000078.119498
          t000079.122074
          t000080.123407
          t000081.123727
          t000082.126896
          t000082.304075  now
          rock-solid facts --diff --from /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85900375799-4167750766/t000069.113937,/tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85900375799-4167750766/t000070.114987
          rock-solid status --from /tmp/rock-solid-facts-TestStatusTellsTheTruthAcrossFaults-seed85900375799-4167750766/t000070.114987
    seeds.go:70: replay: go test ./internal/node -run '^TestStatusTellsTheTruthAcrossFaults$' -seed 85900375799 -seeds.first=85900375560
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/node	0.823s
FAIL
FAIL internal/node TestStatusTellsTheTruthAcrossFaults over 1 seeds
```
</details>


### comment 2026-12-23T21:55:50Z
Triage of `TestStatusTellsTheTruthAcrossFaults` seed 85935678003 at 825e0e6b:
- at 825e0e6b, twice: fail, fail (deterministic); invariant "status tells the truth"
- seed 85935678003 at main 09947567: fail; invariant "status tells the truth"
- seed range 9 (40 seeds, 18 s) at main 09947567: pass
- same invariant at main: yes, by seed 85935678003 only

## #423 sweep: TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther fails at 82ba2bc5d182
The seed sweep's range 2148071293 at 82ba2bc5d182e64d907042b3cefe10c58cf24026 failed `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` in `internal/fsclient` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51245087494)).

A gate's fresh seeds found this on 87226d18f77d1416eacb5f46f673b741ff01e97b, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 322210694014

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-82ba2bc5d182 82ba2bc5d182e64d907042b3cefe10c58cf24026 && cd ../replay-82ba2bc5d182
go test ./internal/fsclient -run '^TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther$' -seed 322210694014 -seeds.first=322210693950
```

<details><summary>The log's last lines</summary>

```
        node 3 up gen 0 boot 5983532
          timer 1919971956 loop 0 at boot 6008617
          timer 1920234105 loop 0 at boot 6008617
          device 0 opened table 94489280532
        node 4 up gen 0 boot 5913417
          timer 1920234105 loop 0 at boot 6009142
          timer 1919971956 loop 0 at boot 6009142
          device 1 opened table 94489280532
        node 5 up gen 0 boot 5859115
          timer 1920234105 loop 0 at boot 6008905
          timer 1919971956 loop 0 at boot 6008905
          device 2 opened table 94489280532
        node 6 up gen 2 boot 5462946
          timer 1668050548 loop 0 at boot 6581404
          timer 1718973285 loop 0 at boot 5601974
          daemon 0 ready session 19 live 19 inc 0 lease-end 6303250 state-session 0
          process 12 fh 0 node 0x0 in open since 4999033
          process 13 fh 12 node 0x47 in write since 4966490
          process 14 fh 0 node 0x0 in open since 5034224
          process 15 fh 0 node 0x0 in open since 4996128
          mount inc 8 session 19 resumed 0 resumed-inc 0 settled dead 0 fenced 0 lease-until 6303250 waiting 0
          read sent token 81 slot 3 start "\x03\x00\x00\x00\x05\x00\x00\x00\x00\x00\x00\x00\x00\x13\x00\x00\x00\x00\x00\x00\x00G"
          read sent token 112 slot -2 start "\x03\x00\x00\x00\x05\x00\x00\x00\x00\x00\x00\x00G\x01"
          read sent token 119 slot -2 reg open session 19 term 0 start "\x03\x00\x00\x00\x05\x00\x00\x00\x00\x00\x00\x00\x82\x01"
          lapse holds txns 0 writes 0 frames 0 refused 0
          machine session 19 lease-left 924004 blocked 0 parked 0 behind 0
          op WRITE 0x6a node 0x47 fh 12 step 14 pending 1 waits read session 19
          op LOOKUP 0xa0 node 0x1 fh 0 step 2 pending 1 waits read session 19
          op OPEN 0xb0 node 0x82 fh 0 step 1 pending 1 waits read session 19
          op OPEN 0xc2 node 0x82 fh 0 step 0 pending 0 session 19
          handle fh 12 node 0x47 open 0x60 session 19
          kernel queued
          kernel processing WRITE 0x6a node 0x47 LOOKUP 0xa0 node 0x1 OPEN 0xb0 node 0x82 OPEN 0xc2 node 0x82
          kernel closing fh
         (kernel 6.6.164, adversary false)
    seeds.go:70: replay: go test ./internal/fsclient -run '^TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther$' -seed 322210694014 -seeds.first=322210693950
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/fsclient	0.836s
FAIL
FAIL internal/fsclient TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther over 1 seeds
```
</details>


### comment 2026-12-23T04:56:45Z
Triage: **no-model-trace**. `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` seed 322210694014 at 82ba2bc5d182 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Recall conformance, cache modes** (docs/checklist/phase-7.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/fsclient -run '^TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther$' -seed 322210694014`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T22:01:30Z
Triage of `TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther` seed 322210694014 at 82ba2bc5:
- at 82ba2bc5, twice: fail, fail (deterministic); invariant "an orphaned inode is never freed while a live session has it open"
- seed 322210694014 at main 09947567: pass
- seed range 9 (150 seeds, 175 s) at main 09947567: pass
- same invariant at main: not seen

## #411 sweep: TestNoSessionIsFencedWhileItsClientsLeaseRuns fails at 7e3660dc4865
The seed sweep's range 2147660736 at 7e3660dc48653d27a4880e2d087abe80e242977d failed `TestNoSessionIsFencedWhileItsClientsLeaseRuns` in `internal/meta` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51208156419)).

A gate's fresh seeds found this on 585904b2b3c0ce33db3cfa89b2cfb932e5cd37d3, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 4295321478233

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-7e3660dc4865 7e3660dc48653d27a4880e2d087abe80e242977d && cd ../replay-7e3660dc4865
go test ./internal/meta -run '^TestNoSessionIsFencedWhileItsClientsLeaseRuns$' -seed 4295321478233 -seeds.first=4295321472000
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestNoSessionIsFencedWhileItsClientsLeaseRuns (0.05s)
    sessions_test.go:545: seed 4295321478233: 1 calls sent by 130000000 still unanswered after the quiet period: heartbeat 5 sent at 111510000;
    seeds.go:70: replay: go test ./internal/meta -run '^TestNoSessionIsFencedWhileItsClientsLeaseRuns$' -seed 4295321478233 -seeds.first=4295321472000
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/meta	0.065s
FAIL
FAIL internal/meta TestNoSessionIsFencedWhileItsClientsLeaseRuns over 1 seeds
```
</details>


### comment 2026-12-23T01:27:32Z
Triage: **no-model-trace**. `TestNoSessionIsFencedWhileItsClientsLeaseRuns` seed 4295321478233 at 7e3660dc4865 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/meta -run '^TestNoSessionIsFencedWhileItsClientsLeaseRuns$' -seed 4295321478233`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T22:03:03Z
Triage of `TestNoSessionIsFencedWhileItsClientsLeaseRuns` seed 4295321478233 at 7e3660dc:
- at 7e3660dc, twice: fail, fail (deterministic); seed 4295321478233: 1 calls sent by 130000000 still unanswered after the quiet period: heartbeat 5 sent at 111510000;
- seed 4295321478233 at main 09947567: pass
- seed range 9 (2000 seeds, 30 s) at main 09947567: pass
- same invariant at main: not seen

## #408 sweep: TestNoPGServesReadsFromTwoPrimaries fails at 7e3660dc4865
The seed sweep's range 2148397812 at 7e3660dc48653d27a4880e2d087abe80e242977d failed `TestNoPGServesReadsFromTwoPrimaries` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51205899914)).

A gate's fresh seeds found this on bb292ebdf2f4fcb8b44e8640c29cdbc1ac43b4b2, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 1074198906333

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-7e3660dc4865 7e3660dc48653d27a4880e2d087abe80e242977d && cd ../replay-7e3660dc4865
go test ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1074198906333 -seeds.first=1074198906000
```

<details><summary>The log's last lines</summary>

```
          62. at 14646870: disk 3 logs 4.1
          63. at 14649172: disk 2 takes member write 4.1
          64. at 14650172: disk 2 logs 4.1
          65. at 14699780: disk 1 hears disk 1 hold 1.11 whole, log 1.11, list 0
          66. at 14717004: disk 1 hears disk 3 hold 4.1 whole, log 4.1, list 0
          67. at 14721482: disk 1 hears disk 2 hold 4.1 whole, log 4.1, list 0
          68. at 14721482: disk 1 decides interval 5 of PG 0
          69. at 14721482: disk 1's decision keeps 1.11
          70. at 14721482: disk 1's decision has disk 3 list 1.11
          71. at 14721482: disk 1's decision has disk 2 list 1.11
          72. at 15494628: node 0's time daemon slews CLOCK_BOOTTIME by +9.744%
          73. at 15653309: disk 2 hears disk 1 hold 1.11 whole, log 1.11, list 0
          74. at 15787101: node 1's raw clock steps to -0.89% of real time
          75. at 16710486: node 2 is cut off from node 0 (one way false)
          76. at 16710486: node 0 is cut off from node 2 (one way false)
          77. at 16710486: node 2 is cut off from node 1 (one way false)
          78. at 16710486: node 1 is cut off from node 2 (one way false)
          79. at 16710486: node 2 is cut off from node 3 (one way false)
          80. at 16710486: node 2 is cut off from node 4 (one way false)
          81. at 19478827: disk 2 hears disk 2 hold 4.1 whole, log 4.1, list 4294967308
          82. at 20113027: node 1's time daemon slews CLOCK_BOOTTIME by -8.333%
          83. at 21527918: node 2's link to node 0 heals
          84. at 21527918: node 0's link to node 2 heals
          85. at 21527918: node 2's link to node 1 heals
          86. at 21527918: node 1's link to node 2 heals
          87. at 21527918: node 2's link to node 2 heals
          88. at 21527918: node 2's link to node 3 heals
          89. at 21527918: node 2's link to node 4 heals
          90. at 22361665: disk 2 hears disk 2 hold 4.1 whole, log 4.1, list 4294967308
          91. at 22381318: disk 2 hears disk 3 hold 4.1 whole, log 4.1, list 4294967308
          92. at 22381318: disk 2 decides interval 8 of PG 0
          93. at 22381318: disk 2's decision keeps 1.11
          94. at 22381318: disk 2's decision has disk 2 list 1.11
          95. at 22381318: disk 2's decision has disk 3 list 1.11
          96. at 22392395: disk 2 activates interval 8 of PG 0
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1074198906333 -seeds.first=1074198906000
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	0.676s
FAIL
FAIL internal/chunkstore TestNoPGServesReadsFromTwoPrimaries over 1 seeds
```
</details>


### comment 2026-12-23T00:48:13Z
Triage: **no-model-trace**. `TestNoPGServesReadsFromTwoPrimaries` seed 1074198906333 at 7e3660dc4865 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`, `tools/recalldata`), so no model checks this run. Owed by: **Spec conformance of the untraced protocols** (docs/checklist/phase-4.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1074198906333`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-23T20:50:20Z
**Seen again 1 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-23 20:50 | 1073767754698 | fe264b86114c8fdcfc7ae6c0f8d9a00d47029d82 | 2147535509 | ? of 2 | `go test ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1073767754698 -seeds.first=1073767754500` | `invariant "every chunk's history of client writes, punches and reads is linearizable"` |

The newest, whole:

The seed sweep's range 2147535509 at fe264b86114c8fdcfc7ae6c0f8d9a00d47029d82 failed `TestNoPGServesReadsFromTwoPrimaries` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51427592210)).

A gate's fresh seeds found this on 54cb53a0ca95dfdacef42665ac3586b2fbc5721b, and the seed fails at main's tip too: the gate did not blame the change for it.

### gate-fresh-0, seed 1073767754698

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-fe264b86114c fe264b86114c8fdcfc7ae6c0f8d9a00d47029d82 && cd ../replay-fe264b86114c
go test ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1073767754698 -seeds.first=1073767754500
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestNoPGServesReadsFromTwoPrimaries (2.41s)
    replica_reads_test.go:818: invariant "every chunk's history of client writes, punches and reads is linearizable": every chunk's history of client writes, punches and reads is linearizable: no order fits operation 203, kind 1 of {1 7 58} at 917504+65536, invoked at 5587905, done true at 10327037 with [0x200000002 0x0]
        the steps it names:
          1. at 5675518: disk 1 orders write 204 as 2.2
          2. at 5677518: disk 1 logs 2.2
          3. at 5682538: disk 2 takes member write 2.2
          4. at 5684518: disk 2 logs 2.2
          5. at 5690892: disk 3 takes member write 2.2
          6. at 5691892: disk 3 logs 2.2
          7. at 5696929: disk 1 hears disk 1 hold 2.2 whole, log 2.2, list 0
          8. at 5720672: disk 1 hears disk 3 hold 2.2 whole, log 2.2, list 0
          9. at 10280386 to 10292383: steps 7 to 8 again
          10. at 10292383: disk 1 decides interval 4 of PG 2
          11. at 10292383: disk 1's decision keeps 2.2
          12. at 10327037: disk 1 activates interval 4 of PG 2
          13. at 10328197: the client hears write 204 acknowledged as 2.2
          14. at 10521793: disk 1 decides interval 5 of PG 2
          15. at 12421110: disk 2 hears disk 2 hold 2.2 whole, log 2.2, list 0
          16. at 12453957: disk 2 decides interval 7 of PG 2
          17. at 12480842: disk 2 activates interval 7 of PG 2
          18. at 21328480: disk 2 decides interval 8 of PG 2
          19. at 21360318: disk 2 activates interval 8 of PG 2
          20. at 28545514: disk 2 decides interval 9 of PG 2
          21. at 28562128: disk 2 activates interval 9 of PG 2
          22. at 34080831: disk 2 decides interval 10 of PG 2
          23. at 36142396: disk 1 decides interval 12 of PG 2
          24. at 36480273: disk 1 decides interval 13 of PG 2
          25. at 37265719: disk 2 decides interval 14 of PG 2
          26. at 37304879: disk 2 activates interval 14 of PG 2
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestNoPGServesReadsFromTwoPrimaries$' -seed 1073767754698 -seeds.first=1073767754500
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	2.460s
FAIL
FAIL internal/chunkstore TestNoPGServesReadsFromTwoPrimaries over 1 seeds
```
</details>


### comment 2026-12-23T22:00:32Z
Triage of `TestNoPGServesReadsFromTwoPrimaries` seed 1074198906333 at 7e3660dc:
- at 7e3660dc, twice: fail, fail (deterministic); invariant "an activated primary has a source of each chunk it kept, or calls it unfound"
- seed 1074198906333 at main 09947567: pass
- seed range 9 (500 seeds, 132 s) at main 09947567: pass
- same invariant at main: not seen

## #391 sweep: TestGiveUpsUnderFaultsLoseOnlyWhatIsLost fails at af3bf9a78448
The seed sweep's range 2147779391 at af3bf9a78448bd41821bac3c0a75b0fd4f5fc229 failed `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51123689789)).

A gate's fresh seeds found this on 68ec5c84833f4408d071b4bacc4e0bfdf687857f, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 429555878362

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-af3bf9a78448 af3bf9a78448bd41821bac3c0a75b0fd4f5fc229 && cd ../replay-af3bf9a78448
go test ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 429555878362 -seeds.first=429555878200
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestGiveUpsUnderFaultsLoseOnlyWhatIsLost (2.66s)
    giveup_test.go:239: seed 429555878362: 2 calls sent by 2244549190 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 2244549190; PG {1 0}'s request, a write false, 1 sent at 2244549190;
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 429555878362 -seeds.first=429555878200
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	2.739s
FAIL
FAIL internal/chunkstore TestGiveUpsUnderFaultsLoseOnlyWhatIsLost over 1 seeds
```
</details>


### comment 2026-12-22T18:05:21Z
Triage: **no-model-trace**. `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` seed 429555878362 at af3bf9a78448 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`), so no model checks this run. Owed by: **Spec conformance of the untraced protocols** (docs/checklist/phase-4.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 429555878362`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-22T21:27:31Z
Triage of `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` seed 429555878362 at af3bf9a7:
- at af3bf9a7, twice: fail, fail (deterministic); seed 429555878362: 2 calls sent by 2244549190 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 2244549190; PG {1 0}'s request, a write false, 1 sent at 2244549190;
- seed 429555878362 at main 09947567: fail; seed 429555878362: 2 calls sent by 2244549190 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 2244549190; PG {1 0}'s request, a write false, 1 sent at 2244549190;
- seed range 9 (200 seeds, 197 s) at main 09947567: pass
- same invariant at main: yes, by seed 429555878362 only

### comment 2026-12-23T16:52:06Z
**Seen again 1 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-23 16:52 | 858993465202 | c27a3b4814288bb6be060511aa4cef6f96f5d0c7 | 4294967326 | 2 of 2 | `go test ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 858993465202 -seeds.first=858993465200` | `seed 858993465202: 2 calls sent by 2119540690 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 2119540690; PG {1 0}'s request, a write false, 1 sent at 2119540690;` |

The newest, whole:

The seed sweep's range 4294967326 at c27a3b4814288bb6be060511aa4cef6f96f5d0c7 failed `TestGiveUpsUnderFaultsLoseOnlyWhatIsLost` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51375329410)).

The full run of the gate's seeds on main (12 landings in 520d8eb0febe..c27a3b481428): a test failing here broke in that range of landings, and gates keep its last passing range.

### full-part-0, seed 858993465202

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-c27a3b481428 c27a3b4814288bb6be060511aa4cef6f96f5d0c7 && cd ../replay-c27a3b481428
go test ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 858993465202 -seeds.first=858993465200
```

Replayed twice on the same runner: failed both times.

<details><summary>The log's last lines</summary>

```
--- FAIL: TestGiveUpsUnderFaultsLoseOnlyWhatIsLost (14.32s)
    giveup_test.go:239: seed 858993465202: 2 calls sent by 2119540690 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 2119540690; PG {1 0}'s request, a write false, 1 sent at 2119540690;
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestGiveUpsUnderFaultsLoseOnlyWhatIsLost$' -seed 858993465202 -seeds.first=858993465200
FAIL
FAIL internal/chunkstore TestGiveUpsUnderFaultsLoseOnlyWhatIsLost over part 0/6 of 200 seeds
```
</details>


## #389 sweep: TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles fails at 77363feb414a
The seed sweep's range 2147976264 at 77363feb414af51b0378b760334b93e7b01260d7 failed `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles` in `internal/node` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51118100946)).

A gate's fresh seeds found this on af3bf9a78448bd41821bac3c0a75b0fd4f5fc229, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 85919050725

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-77363feb414a 77363feb414af51b0378b760334b93e7b01260d7 && cd ../replay-77363feb414a
go test ./internal/node -run '^TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles$' -seed 85919050725 -seeds.first=85919050560
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles (2.55s)
    nodes_run_test.go:532: pool placed at 7196508
    nodes_purge_test.go:284: files written at 13684871
    nodes_purge_test.go:348: purged at 124230763 after 3 failovers, 2559 punches over the network, 2559 naming a floor
    nodes_purge_test.go:562: seed 85919050725: 112651 steps, 124 s simulated
    nodes_purge_test.go:571: seed 85919050725: invariant "every purge entry is consumed and its chunks freed": a write of the mount's was answered 1
        state:
        every node's facts, once a simulated second before the failure and at each store's stop, in /tmp/rock-solid-facts-TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles-seed85919050725-2101323764:
          t000009.007140
          t000010.009925
          t000011.012349
          t000012.012764
          t000013.015604
          t000013.684871  the first sight of "every purge entry is consumed and its chunks freed": a write of the mount's was answered 1
          t000120.148034
          t000121.148794
          t000122.150038
          t000123.150885
          t000124.151997
          t000124.230763  now
          rock-solid facts --diff --from /tmp/rock-solid-facts-TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles-seed85919050725-2101323764/t000013.015604,/tmp/rock-solid-facts-TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles-seed85919050725-2101323764/t000013.684871
          rock-solid status --from /tmp/rock-solid-facts-TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles-seed85919050725-2101323764/t000013.684871
    seeds.go:70: replay: go test ./internal/node -run '^TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles$' -seed 85919050725 -seeds.first=85919050560
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/node	2.567s
FAIL
FAIL internal/node TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles over 1 seeds
```
</details>


### comment 2026-12-22T17:53:23Z
Triage: **no-model-trace**. `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles` seed 85919050725 at 77363feb414a (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`), so no model checks this run. Owed by: **Purge and session conformance** (docs/checklist/phase-6.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/node -run '^TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles$' -seed 85919050725`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-22T21:27:06Z
Triage of `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles` seed 85919050725 at 77363feb:
- at 77363feb, twice: fail, fail (deterministic); invariant "every purge entry is consumed and its chunks freed"
- seed 85919050725 at main 222e1413: fail; invariant "every purge entry is consumed and its chunks freed"
- seed range 9 (40 seeds, 32 s) at main 222e1413: pass
- same invariant at main: yes, by seed 85919050725 only

### comment 2026-12-23T22:02:56Z
Triage of `TestPurgersOnStorageNodesFreeUnlinkedAndTruncatedFiles` seed 85919050725 at 77363feb:
- at 77363feb, twice: fail, fail (deterministic); invariant "every purge entry is consumed and its chunks freed"
- seed 85919050725 at main 09947567: pass
- seed range 9 (40 seeds, 18 s) at main 09947567: pass
- same invariant at main: not seen

## #364 sweep: TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup fails at 473fa3682b2d
The seed sweep's range 2147909214 at 473fa3682b2d688db4dc843477495d50c331248d failed `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51041377672)).

A gate's fresh seeds found this on 543d04067e5e8dd0ff0882faf01e9974e0a9ecd1, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 644372764645

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-473fa3682b2d 473fa3682b2d688db4dc843477495d50c331248d && cd ../replay-473fa3682b2d
go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644372764645 -seeds.first=644372764200
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup (1.18s)
    left_drops_test.go:216: seed 644372764645: 2 calls sent by 11543588 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 11543588; PG {1 0}'s request, a write false, 1 sent at 11543588;
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644372764645 -seeds.first=644372764200
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	1.228s
FAIL
FAIL internal/chunkstore TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup over 1 seeds
```
</details>


### comment 2026-12-22T11:56:49Z
Triage: **outside-model**. TLC on the run's trace `real-leftdown-644372764645` against `models/epoch`: ok 2345 lines, 163s

Steps:
- the trace, at 473fa3682b2d: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644372764645` (failed again)
- its check: `KEEP=$keep scripts/conform.sh $dir/real-leftdown-644372764645.trace` (verdict in `$keep/check/real-leftdown-644372764645/verdict`)

### comment 2026-12-22T21:10:47Z
**Seen again 2 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-22 21:10 | 1288490197462 | 1dfa26d494b0dfaabca06fe40d5d15e47fe7bd98 | 4294967324 | 2 of 2 | `go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 1288490197462 -seeds.first=1288490197200` | `seed 1288490197462: 1 calls sent by 12159519 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 12159519;` |
| 2026-12-23 02:47 | 644535538666 | 82ba2bc5d182e64d907042b3cefe10c58cf24026 | 2148451794 | ? of 2 | `go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644535538666 -seeds.first=644535538200` | `seed 644535538666: 1 calls sent by 12811008 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 12811008;` |

The newest, whole:

The seed sweep's range 2148451794 at 82ba2bc5d182e64d907042b3cefe10c58cf24026 failed `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51223518186)).

A gate's fresh seeds found this on 2c56813ec5d2a231803b4a5836412eea8e604f47, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 644535538666

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-82ba2bc5d182 82ba2bc5d182e64d907042b3cefe10c58cf24026 && cd ../replay-82ba2bc5d182
go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644535538666 -seeds.first=644535538200
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup (1.16s)
    left_drops_test.go:216: seed 644535538666: 1 calls sent by 12811008 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 12811008;
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644535538666 -seeds.first=644535538200
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	1.201s
FAIL
FAIL internal/chunkstore TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup over 1 seeds
```
</details>


### comment 2026-12-22T21:27:21Z
Triage of `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` seed 644372764645 at 473fa368:
- at 473fa368, twice: fail, fail (deterministic); seed 644372764645: 2 calls sent by 11543588 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 11543588; PG {1 0}'s request, a write false, 1 sent at 11543588;
- seed 644372764645 at main 222e1413: fail; seed 644372764645: 2 calls sent by 11543588 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 11543588; PG {1 0}'s request, a write false, 1 sent at 11543588;
- seed range 9 (300 seeds, 47 s) at main 222e1413: fail; seed 2938: 1 calls sent by 12640442 still unanswered after the quiet period: PG {1 3}'s request, a write false, 7 sent at 12640442;; `go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 2938 -seeds.first=2700`
- same invariant at main: yes, by seed 644372764645 only

### comment 2026-12-22T22:55:45Z
**Seen again 1 times**, newest last; each replay runs at its row's commit.

| Date (UTC) | Seed | Commit | Range | Replays that failed | Replay | What broke |
| --- | --- | --- | --- | --- | --- | --- |
| 2026-12-22 22:55 | 644544903899 | b6e90a47b846866c2629b3b9d71b8715084b2e37 | 2148483011 | ? of 2 | `go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644544903899 -seeds.first=644544903300` | `seed 644544903899: 1 calls sent by 10015608 still unanswered after the quiet period: PG {1 2}'s request, a write false, 5 sent at 10015608;` |

The newest, whole:

The seed sweep's range 2148483011 at b6e90a47b846866c2629b3b9d71b8715084b2e37 failed `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/51184979455)).

A gate's fresh seeds found this on 50430e8f3fc3a1ea244b1b5c6fa71928dc9e60a5, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 644544903899

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-b6e90a47b846 b6e90a47b846866c2629b3b9d71b8715084b2e37 && cd ../replay-b6e90a47b846
go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644544903899 -seeds.first=644544903300
```

<details><summary>The log's last lines</summary>

```
--- FAIL: TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup (1.31s)
    left_drops_test.go:216: seed 644544903899: 1 calls sent by 10015608 still unanswered after the quiet period: PG {1 2}'s request, a write false, 5 sent at 10015608;
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup$' -seed 644544903899 -seeds.first=644544903300
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	1.363s
FAIL
FAIL internal/chunkstore TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup over 1 seeds
```
</details>


### comment 2026-12-23T22:07:38Z
Triage of `TestALeftMemberDownAtItsMovesEndKeepsAcknowledgedWritesOnTheRealGroup` seed 644372764645 at 473fa368:
- at 473fa368, twice: fail, fail (deterministic); seed 644372764645: 2 calls sent by 11543588 still unanswered after the quiet period: PG {1 0}'s request, a write true, 0 sent at 11543588; PG {1 0}'s request, a write false, 1 sent at 11543588;
- seed 644372764645 at main 09947567: pass
- seed range 9 (300 seeds, 69 s) at main 09947567: pass
- same invariant at main: not seen

## #331 sweep: TestPeeringKeepsAcknowledgedWritesAcrossPrimaries fails at 1e927baa20e5
The seed sweep's range 2147545625 at 1e927baa20e5d35d7493d2f41a7918b85c0efbdd failed `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/50794135096)).

A gate's fresh seeds found this on 028d5030f21972934e9d9260ebcf8ffe5bfeb966, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 1073772812590

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-1e927baa20e5 1e927baa20e5d35d7493d2f41a7918b85c0efbdd && cd ../replay-1e927baa20e5
go test ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries$' -seed 1073772812590 -seeds.first=1073772812500
```

<details><summary>The log's last lines</summary>

```
          4536. at 2201815920: node 3's chunk_recover to node 2 goes twice
          4537. at 2201992903: node 0's time daemon stops slewing CLOCK_BOOTTIME
          4538. at 2202235512: node 3's chunk_recover to node 2 goes twice
          4539. at 2202344154: step 4538 again
          4540. at 2202355196 to 2202575191: steps 4538 to 4538 again
          4541. at 2203523874: step 4538 again
          4542. at 2203857528: node 1's time daemon stops slewing CLOCK_BOOTTIME
          4543. at 2204921765: node 3's chunk_recover to node 2 goes twice
          4544. at 2205318151: node 3's time daemon slews CLOCK_BOOTTIME by -14.008%
          4545. at 2205484537: node 3's chunk_recover to node 2 goes twice
          4546. at 2206108523: node 0's chunk_lease_request to node 3 goes twice
          4547. at 2206717402: node 3's chunk_recover to node 2 goes twice
          4548. at 2208195486: step 4547 again
          4549. at 2209610037: step 4547 again
          4550. at 2209732949: node 2's chunk_lease_request to node 3 goes twice
          4551. at 2210150439: node 3's chunk_recover to node 2 goes twice
          4552. at 2210551674: step 4551 again
          4553. at 2210669353 to 2210998606: steps 4551 to 4551 again
          4554. at 2211443121 to 2212229962: steps 4551 to 4551 again
          4555. at 2213374821: node 3's chunk_grant to node 0 goes twice
          4556. at 2213715448: node 1's chunk_grant to node 2 goes twice
          4557. at 2214124178: node 3's chunk_recover to node 2 goes twice
          4558. at 2214352952: node 0's chunk_lease_request to node 1 goes twice
          4559. at 2214512996: node 3's chunk_recover to node 2 goes twice
          4560. at 2215297547: step 4559 again
          4561. at 2215450900: step 4559 again
          4562. at 2215897274: node 3's chunk_heartbeat to node 2 goes twice
          4563. at 2216016349: node 3's chunk_recover to node 2 goes twice
          4564. at 2216028192: step 4563 again
          4565. at 2216286838 to 2216510694: steps 4563 to 4563 again
          4566. at 2216980781 to 2219329165: steps 4563 to 4563 again
          4567. at 2219399117: step 4563 again
          4568. at 2220268357: node 3's chunk_lease_request to node 1 goes twice
          4569. at 2220984061: node 3's chunk_recover to node 2 goes twice
          4570. at 2221136535: node 3's time daemon slews CLOCK_BOOTTIME by +4.965%
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries$' -seed 1073772812590 -seeds.first=1073772812500
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	25.512s
FAIL
FAIL internal/chunkstore TestPeeringKeepsAcknowledgedWritesAcrossPrimaries over 1 seeds
```
</details>


### comment 2026-12-21T12:33:54Z
Triage: **not-reproduced**. `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` seed 1073772812590 passed on its replay at 1e927baa20e5 on Darwin arm64, so no trace of it stands for the failure, and no model checked one. The failure may depend on the runner, its architecture, -race, or a non-determinism.

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimaries$' -seed 1073772812590`.

### comment 2026-12-21T21:33:06Z
Triage of `TestPeeringKeepsAcknowledgedWritesAcrossPrimaries` seed 1073772812590 at 1e927baa:
- at 1e927baa, twice: fail, fail (deterministic); the cluster did not settle: PGs [{1 0} {1 1} {1 2} {1 3}]
- seed 1073772812590 at main 09947567: pass
- seed range 9 (500 seeds, 129 s) at main 09947567: pass
- same invariant at main: not seen

## #330 sweep: TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne fails at 1e927baa20e5
The seed sweep's range 2147545625 at 1e927baa20e5d35d7493d2f41a7918b85c0efbdd failed `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne` in `internal/chunkstore` ([run](https://github.com/nvcnvn/rock-solid/actions/runs/50794135096)).

A gate's fresh seeds found this on 028d5030f21972934e9d9260ebcf8ffe5bfeb966, and the seed fails at main's tip too: the gate passed over it.

### gate-fresh-0, seed 1073772812590

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-1e927baa20e5 1e927baa20e5d35d7493d2f41a7918b85c0efbdd && cd ../replay-1e927baa20e5
go test ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne$' -seed 1073772812590 -seeds.first=1073772812500
```

<details><summary>The log's last lines</summary>

```
          4536. at 2201815920: node 3's chunk_recover to node 2 goes twice
          4537. at 2201992903: node 0's time daemon stops slewing CLOCK_BOOTTIME
          4538. at 2202235512: node 3's chunk_recover to node 2 goes twice
          4539. at 2202344154: step 4538 again
          4540. at 2202355196 to 2202575191: steps 4538 to 4538 again
          4541. at 2203523874: step 4538 again
          4542. at 2203857528: node 1's time daemon stops slewing CLOCK_BOOTTIME
          4543. at 2204921765: node 3's chunk_recover to node 2 goes twice
          4544. at 2205318151: node 3's time daemon slews CLOCK_BOOTTIME by -14.008%
          4545. at 2205484537: node 3's chunk_recover to node 2 goes twice
          4546. at 2206108523: node 0's chunk_lease_request to node 3 goes twice
          4547. at 2206717402: node 3's chunk_recover to node 2 goes twice
          4548. at 2208195486: step 4547 again
          4549. at 2209610037: step 4547 again
          4550. at 2209732949: node 2's chunk_lease_request to node 3 goes twice
          4551. at 2210150439: node 3's chunk_recover to node 2 goes twice
          4552. at 2210551674: step 4551 again
          4553. at 2210669353 to 2210998606: steps 4551 to 4551 again
          4554. at 2211443121 to 2212229962: steps 4551 to 4551 again
          4555. at 2213374821: node 3's chunk_grant to node 0 goes twice
          4556. at 2213715448: node 1's chunk_grant to node 2 goes twice
          4557. at 2214124178: node 3's chunk_recover to node 2 goes twice
          4558. at 2214352952: node 0's chunk_lease_request to node 1 goes twice
          4559. at 2214512996: node 3's chunk_recover to node 2 goes twice
          4560. at 2215297547: step 4559 again
          4561. at 2215450900: step 4559 again
          4562. at 2215897274: node 3's chunk_heartbeat to node 2 goes twice
          4563. at 2216016349: node 3's chunk_recover to node 2 goes twice
          4564. at 2216028192: step 4563 again
          4565. at 2216286838 to 2216510694: steps 4563 to 4563 again
          4566. at 2216980781 to 2219329165: steps 4563 to 4563 again
          4567. at 2219399117: step 4563 again
          4568. at 2220268357: node 3's chunk_lease_request to node 1 goes twice
          4569. at 2220984061: node 3's chunk_recover to node 2 goes twice
          4570. at 2221136535: node 3's time daemon slews CLOCK_BOOTTIME by +4.965%
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne$' -seed 1073772812590 -seeds.first=1073772812500
FAIL
FAIL	github.com/nvcnvn/rock-solid/internal/chunkstore	6.595s
FAIL
FAIL internal/chunkstore TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne over 1 seeds
```
</details>


### comment 2026-12-21T12:04:22Z
Triage: **not-reproduced**. `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne` seed 1073772812590 passed on its replay at 1e927baa20e5 on Darwin arm64, so no trace of it stands for the failure, and no model checked one. The failure may depend on the runner, its architecture, -race, or a non-determinism.

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne$' -seed 1073772812590`.

### comment 2026-12-21T21:35:27Z
Triage of `TestPeeringKeepsAcknowledgedWritesAcrossPrimariesAtMinLiveOne` seed 1073772812590 at 1e927baa:
- at 1e927baa, twice: fail, fail (deterministic); the cluster did not settle: PGs [{1 0} {1 1} {1 2} {1 3}]
- seed 1073772812590 at main 09947567: pass
- seed range 9 (500 seeds, 120 s) at main 09947567: pass
- same invariant at main: not seen

## #329 sweep: TestRestartsKeepTheHeldWritesOfPGsDecidedApart fails at 95513ed92092
The seed sweep's range 1116323976 at 95513ed92092dfb46a550092d1cd757d3fe35d42 failed `TestRestartsKeepTheHeldWritesOfPGsDecidedApart` in `internal/chunkstore` (the fleet's chunk sys2-1116323976-1797850709).

### sys2-1116323976-1797850709, seed 429762868067

Replay, at the commit (a seed draws other events on other code):

```
git worktree add --detach ../replay-95513ed92092 95513ed92092dfb46a550092d1cd757d3fe35d42 && cd ../replay-95513ed92092
go test ./internal/chunkstore -run '^TestRestartsKeepTheHeldWritesOfPGsDecidedApart$' -seed 429762868067 -seeds.first=429762868000
```

Replayed twice on the same runner: failed both times.

<details><summary>The log's last lines</summary>

```
--- FAIL: TestRestartsKeepTheHeldWritesOfPGsDecidedApart (11.50s)
    held_restarts_test.go:226: after a restart the disk reports {1 2 29} whole at 70000000c, want 70000000d
    seeds.go:70: replay: go test ./internal/chunkstore -run '^TestRestartsKeepTheHeldWritesOfPGsDecidedApart$' -seed 429762868067 -seeds.first=429762868000
FAIL
FAIL internal/chunkstore TestRestartsKeepTheHeldWritesOfPGsDecidedApart over part 1/8 of 400 seeds
```
</details>


### comment 2026-12-21T11:44:00Z
Triage: **no-model-trace**. `TestRestartsKeepTheHeldWritesOfPGsDecidedApart` seed 429762868067 at 95513ed92092 (failed again) leaves no protocol trace a mapping tool reads (`tools/tracedata`, `tools/leasedata`, `tools/votersdata`), so no model checks this run. Owed by: **Spec conformance of the untraced protocols** (docs/checklist/phase-4.md).

Replay, at the commit: `CONFORM_DIR=$dir go test -count=1 ./internal/chunkstore -run '^TestRestartsKeepTheHeldWritesOfPGsDecidedApart$' -seed 429762868067`; a run that leaves a trace writes `$dir/*.trace`.

### comment 2026-12-21T21:36:11Z
Triage of `TestRestartsKeepTheHeldWritesOfPGsDecidedApart` seed 429762868067 at 95513ed9:
- at 95513ed9, twice: fail, fail (deterministic); after a restart the disk reports {1 2 29} whole at 70000000c, want 70000000d
- seed 429762868067 at main c7eacdd1: fail; after a restart the disk reports {1 2 29} whole at 70000000c, want 70000000d
- seed range 9 (400 seeds, 104 s) at main c7eacdd1: pass
- same invariant at main: yes, by seed 429762868067 only

### comment 2026-12-22T21:32:21Z
Triage of `TestRestartsKeepTheHeldWritesOfPGsDecidedApart` seed 429762868067 at 95513ed9:
- at 95513ed9, twice: fail, fail (deterministic); after a restart the disk reports {1 2 29} whole at 70000000c, want 70000000d
- seed 429762868067 at main 09947567: fail; after a restart the disk reports {1 2 29} whole at 70000000a, want 70000000d
- seed range 9 (400 seeds, 112 s) at main 09947567: pass
- same invariant at main: not seen
