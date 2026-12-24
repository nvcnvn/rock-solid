# Review of the late copy of a request (#482)

Tip fb6394977, on main 099475670. 4 CPUs, 15 GB, Linux 6.18.44.

## Verdicts

| Commit | Verdict | Why |
| --- | --- | --- |
| 93d76df31 models/replay | LAND | Each property says what the text claims, and each rule taken away breaks one |
| edbb31147 meta, fsclient | FIX | The mark holds; the commit fails lint and one test of its package (B2, B3), and its run's checks stop at 256 KiB (M1) |
| 04d2e0766 models/connect | LAND | As models/replay |
| fb6394977 driver/tcp, loop | FIX | A dial can stop reading before it hears the hello it waits for (B1) |

## Blocking

**B1. A dial with frames waiting in the driver never reads its peer's hello.** Run. `internal/driver/tcp/driver.go:251` (`Read`), `hold.go` (`unload`).
A connection whose sender has no pool buffer, or 64 frames queued, is held: `Read` first queues the frames that wait and returns, unread, when it cannot. Since this commit nothing queued goes out before the hello is read, so nothing makes room, and the hello is not read because there is no room. After `holdLimit` (8 s) the link closes as `no_buffer`, every message queued on it is lost, and the peer is reported lost; the next dial may do the same. Before, the frames went out without a read. A store whose pool is full of writes that wait for a node that just came back is in this state.
Repro: `go test -run 'TestADialWithAFullQueue|TestADialFromAFullPool' ./internal/driver/tcp` (`corkfull_test.go`): both fail on the tip after 8,000 ms with nothing delivered, and both pass with `sendUnheard`, the behavior of before.
Suggested fix: read a dial whose hello is not heard though frames wait, and unload after. With this, both tests and the whole package pass, and `internal/loop`:

```diff
diff --git a/internal/driver/tcp/driver.go b/internal/driver/tcp/driver.go
index 8d3c5efc..dceaa055 100644
--- a/internal/driver/tcp/driver.go
+++ b/internal/driver/tcp/driver.go
@@ -248,7 +248,7 @@ func (d *Driver) Peers(visit func(id core.NodeID, from netip.Addr)) {
 func (d *Driver) Read(c loop.ConnID, scratch []byte) {
 	pool := d.L.Context().Pool
 	cs := d.conn(c)
-	if cs == nil || !d.unload(c) {
+	if cs == nil || !d.unheard(cs) && !d.unload(c) {
 		return
 	}
 	stash := cs.stash
@@ -276,6 +276,17 @@ func (d *Driver) Read(c loop.ConnID, scratch []byte) {
 			d.onFrame(c)
 			continue
 		case !more:
+			if cs.waiting() > 0 {
+				if d.unheard(cs) {
+					if !d.hold(c, nil) {
+						d.fail(c, trace.CloseNoBuffer)
+					}
+					return
+				}
+				if !d.unload(c) {
+					return
+				}
+			}
 			cs.held = false
 			return
 		}
@@ -290,6 +301,9 @@ func (d *Driver) Read(c loop.ConnID, scratch []byte) {
 	}
 }
 
+// unheard reports whether cs is a dial whose peer's hello was not read yet.
+func (d *Driver) unheard(cs *conn) bool { return cs.dialed && !d.peers[cs.peer].known }
+
 func (d *Driver) onFrame(c loop.ConnID) {
 	cs := &d.conns[c.Slot()]
 	switch {
```

`docs/design/modularity.md`, "A short pool holds a link back", then needs the exception.

**B2. `scripts/lint.sh` fails.** Run. `internal/fsclient/fsclient.go` is 1,001 lines (995 on main), from edbb31147 on; the limit is 1,000. Move something of one topic out, not a line. With that one step left out, the rest of lint passes.

**B3. `TestTheAdversaryCatchesAReadPastAWrite` fails from edbb31147 on.** Run, twice on the tip and once at edbb31147; it passes on main, caught at seed 1036. `internal/fsclient/runchecks_test.go:696`. The new request numbers change what each seed does, and none of the test's 101 seeds from 957 catches the plant now. The harness has not become weaker: over seeds 1058 to 1257 main and the tip each catch it once. Fix: start at 1159, which the tip catches.

## Minor

**M1. The runs' checks read only the first 256 KiB of the state. Fix it with edbb31147.** Run. `internal/fsclient/runchecks_test.go`, `each` and `exportChecked`: one `Scan`, `More` ignored. The defect is older, but a mark beside each record makes a state pass 256 KiB sooner. Then a file past the cut looks freed, and what is wrong past it is not seen, `invGone` included. Seed 870 of the commit's own new test fails so ("inode 0x11a3 was freed while ... has it open"); no unlink was applied and the leader still serves the file. `go test ./internal/fsclient -run '^TestALateCopyOfATxnChangesNothing$' -seed 870 -seeds.first=1`. With this it passes:

```diff
diff --git a/internal/fsclient/runchecks_test.go b/internal/fsclient/runchecks_test.go
index 572b7ded..6f39d2e8 100644
--- a/internal/fsclient/runchecks_test.go
+++ b/internal/fsclient/runchecks_test.go
@@ -24,12 +24,15 @@ func (r *fsRun) exportChecked() error {
 	if !r.ended || s == nil {
 		return nil
 	}
-	if err := s.Scan(nil, nil, 1<<20, &r.scan); err != nil {
-		return err
-	}
 	var c meta.ExportCheck
-	for _, kv := range r.scan.KVs {
-		c.Feed(kv.Key, kv.Value)
+	for from, more := []byte(nil), true; more; more = r.scan.More {
+		if err := s.Scan(from, nil, 1<<20, &r.scan); err != nil {
+			return err
+		}
+		for _, kv := range r.scan.KVs {
+			c.Feed(kv.Key, kv.Value)
+			from = append(append([]byte(nil), kv.Key...), 0)
+		}
 	}
 	if f := c.Findings(); len(f) > 0 {
 		return errors.New(strings.Join(f, "; "))
@@ -86,19 +89,24 @@ func (r *fsRun) each(f func(k *meta.Key, v []byte) error) error {
 	if s == nil {
 		return nil
 	}
-	if err := s.Scan(nil, nil, 1<<20, &r.scan); err != nil {
-		return err
-	}
-	for _, kv := range r.scan.KVs {
-		var k meta.Key
-		if meta.DecodeKey(kv.Key, &k) != nil || k.Space != meta.SpaceFS {
-			continue
-		}
-		if err := f(&k, kv.Value); err != nil {
+	for from := []byte(nil); ; {
+		if err := s.Scan(from, nil, 1<<20, &r.scan); err != nil {
 			return err
 		}
+		for _, kv := range r.scan.KVs {
+			var k meta.Key
+			if meta.DecodeKey(kv.Key, &k) != nil || k.Space != meta.SpaceFS {
+				continue
+			}
+			if err := f(&k, kv.Value); err != nil {
+				return err
+			}
+		}
+		if !r.scan.More {
+			return nil
+		}
+		from = append(append([]byte(nil), r.scan.KVs[len(r.scan.KVs)-1].Key...), 0)
 	}
-	return nil
 }
 
 func (r *fsRun) mtimeKept() error {
```

**M2. `TestALateCopyOfATxnChangesNothing` is not in `scripts/seeds.sh`.** Read. So only its 10 seeds ever run, and no sweep does; M1 needs 870. Add it with a row in `scripts/seed-times.tsv` (about 6 s a seed here).

**M3. The nightly conformance check gets a new failure.** Run. `RUN=TestConformRecallTruncate FIRST=8 COUNT=1 scripts/conform.sh`: `recall-truncate-8-4: no step for line 93 of 95`. A FLUSH whose commit was refused, as the size had moved, is answered with no error and no further commit. Main passes seed 8, and both pass 0 to 7, 9 to 15 and 100 to 129. The mark is not the cause: with it planted out the trace is byte for byte the same. The new numbers led the seed to it. I did not find out whether the trace check or the daemon is wrong.

**M4. Three rules and two lines have no test that fails without them.** Run, by mutation. The wire code of `ErrForgotten` (without it the daemon hears a dropped proposal and sends for ever), the refusal of request 0, the refusal of a mark that is no number: tests for these in `internal/meta/markreview_test.go`. Not covered still: `Dial` refusing a first frame that is no hello (`client.go:39`), and the `bug` line of `status` (`internal/ops/mounts.go:468`).

**M5. That the kernel numbers requests upward is now what keeps a waiting call from EIO.** Run: 800 requests from 4 CPUs on 6.18 rise in the order read. A patch proposed on the kernel list in 2025 numbers them per CPU; I could not learn whether any release has it. Under such a kernel a call numbered below an answered one in its slot fails with EIO (`TestACallNumberedBelowAnAnsweredOneFails`). Suggested: when a request that is not resent has a number below `lastID`, name no oldest from then on, and log it once.

**M6. Builds before and after this one do not run together.** Run (`TestAReplicaOfABuildWithNoMarksIsHaltedBesideTwoThatKeepThem`). Replicas of the two builds hold different states from the first mark on, and the hourly comparison halts the smaller side. The project allows it until v0.1.0; the commit message should say it, for whoever upgrades a test cluster node by node.

**M7. Late locks: what the documents say is true** (`TestALateCopyOfALockIsHeldUntilTheSessionsNextLockOfTheFile`). For a user: other nodes' lock requests of that file wait, or fail EAGAIN, while no process holds it, for as long as the mount lives if its node never locks the file again. No data is lost. No operator page tells it, nor how to end it (restart that pod).

**M8. Words.** `docs/checklist/later.md`: "nothing reads them" is not so: the hourly comparison hashes the records and marks, and an export and a new replica's snapshot carry them. 93d76df31 and 04d2e0766 each fail `scripts/model-gate.sh` alone, as their rows come with the code; the first message says so, the second does not.

## What I looked for and did not find

- **A waiting call refused.** A build that panics on one ran seeds 1 to 1000 with late copies and every other test of `internal/fsclient`, with crashes, adoptions, lapses, fences and moves: none. Read as well: replies are written to the kernel before the pass's messages leave, requests held in a lapse are served in order, resent ones name no oldest, a mount never seen before gets a new session, and the mark is per slot, so a request sent to two shards has two.
- **Replicas that differ, within one build.** The mark is written in the apply that removes the records, in the slot's own key range, so logs, snapshots, restores and moves of the slot carry it. The election seeds pass.
- **Two nodes that wait for each other.** `TestLoopsThatDialEachOtherAtAnyTimeKeepOrderAndHearEachOther` (new): 5,000 seeds of dials, breaks and passes in any order; both always hear each other, in order. With `sendUnheard` planted it finds a message out of order.
- **A slow peer.** A peer that accepts and says no hello, or half of one, holds the messages until the core gives up; the bound is the old 32 MiB a link, but they stay in the 64 MiB pool where the kernel's socket buffer took some before. No timer in the driver ends such a dial. Read.
- **Round trips.** A reconnect costs two before the first message, one before. An election loses one round trip per link it opens. Read.
- **The models.** Late delivery is reached in both. Nine mutations of rules with no negative each break a property: refusal at the mark, a mark that moves back, the key naming the current session, the oldest skipping a lower request, numbers out of order, a new request before the resent, records removed while a request is in hand, a hello heard before it is read, a closed connection still read.

## Numbers

- A create's apply on a replica: 5.9 to 7.0 us, median of 6, this machine: a fifth, as the commit says. No allocation.
- A year of a pod restarted each hour that changes 10 slots: 87,600 marks, 3.7 MB, as much again as the records already left (`TestWhatAYearOfHourlySessionsLeaves`).

## Checks

| Check | Result | Time |
| --- | --- | --- |
| 1. `scripts/lint.sh` | FAILED (B2); the rest of it passes | 8 s; 315 s |
| 2. 20 light packages, with `disklog`, `lsm`, `meta`, `raftshard`, `loop`, `driver/tcp`, `sim`, `ops` | PASSED | 2,323 s |
| 2. `internal/fsclient` | FAILED (B3), nothing else | 1,754 s |
| 2. `internal/frontend/fuse` | PASSED | 1 s |
| 2. `cmd/rock-solid` | PASSED | 312 s |
| 2. `internal/chunkstore` | PASSED | 2,681 s |
| 2. `internal/node` | PASSED | 631 s |
| 3. `scripts/models.sh ci replay connect` | PASSED, 9 configurations | 58 s |
| 3. `scripts/conform.sh`, scripted traces | PASSED | 4,245 s with the seeded ones |
| 3. `scripts/conform.sh`, seeds 0 to 9 | FAILED (M3), 1 trace; the gate does not run these | |
| 4. `scripts/pathcost.sh --check`, every model | PASSED | 157 s |
| 4. `scripts/fault-cost.sh` | PASSED | 93 s |
| 4. Election seeds (5 tests of `internal/meta`, per-commit counts) | PASSED | 1,022 s |
| 4. 1,000 seeds with late copies | FAILED, 1 seed (870, M1); passes with M1's fix | 3,725 s |
| 4. `CI=true scripts/fuse-review.sh kernel` | PASSED | 409 s |
| 5. 93d76df31 | builds; its models PASSED | 43 s |
| 5. edbb31147 | builds; `meta`, `sim`, `ops`, `cmd/rock-solid` PASSED, `fsclient` FAILED (B3) | 39 s; 2,400 s |
| 5. 04d2e0766 | builds; its models PASSED | 44 s |

The packages of check 2 ran on the tip's code with my first test files beside it, or on the tip alone.

## Not checked

- The merge status of the kernel patch in M5: the kernel's site is not reachable from here.
- `govulncheck`, the `deep` configurations, more than one real machine, RDMA.
- B1 on a running cluster: only on the driver's own stepped loops.
- The cause of M3.
