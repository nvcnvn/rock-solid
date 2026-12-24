# Fixes for the review of large direct writes (#453, #457, #475, #488)

Branch `cloud/dsyncone-4`: three commits on 099475670, then this file. Drop this file before landing.

## The findings

| Finding | What was done | Test that fails without it |
| --- | --- | --- |
| 1, blocking: growth by `O_DIRECT` uncounted on other nodes | A direct raise commits the size as of the raise before it (`node.raised`, set in the raise's answer in `io.go`), at most two raises late. `count` in `writeback.go` lowers it with `written`, which the review's version did not: an undone call's bytes would have gone into the next raise | `TestAnotherNodesDirectGrowthCountsInTheVolumesSize`; `TestAFailedDirectWriteOfOneNodeLeavesTheSize`, now three calls; on real mounts, 13 s, `TestDirectGrowthCountsInTheVolumesSizeOnTheOtherNode`, added to `fuse-review.sh` |
| 1, the design pages | True again: `file-frontend.md`, `freeing-space.md`, `capacity.md` | |
| 2: `EIO` for a program that did nothing wrong | `undone` clears `n.failed`. The guide no longer says "that several nodes write" | `TestAnUndoneDirectWriteLeavesNothingBehind` |
| 3, 4 and question 3 | A line each in `failed-direct-writes.md`, and one for a call long enough to raise twice | |
| 5: the state still lists a loss | `undone` sets `m.changed` | `TestAnUndoneDirectWriteLeavesNothingBehind` |
| 6 | Was fixed in the base already | |
| Question 6, the line no test holds | It was the condition `n.attr == o.attr` that c53862ffa had already dropped. It is now never added: commit 2 has the line without it. Without the line itself, `TestATruncateOfAnUntoldCallerOfTheNodesOwnBytesIsTaken` fails | |
| Question 7, the model | `Raise` commits any part of its node's claims, or none. That is a freedom and not a rule, so it has no negative and no row in `model-rules.tsv` | the 36 negatives still fail |
| The random run | `TestUndoingADirectCallKeepsBothNodesBytesAndSizes`: 100 seeds in `go test`, 2,000 in `seeds.sh`, each with and without write-back | |

## Look at first

1. **One fix outside the brief, in commit 2: `tools/purgedata`.** The first conformance run of `purge` on the branch failed seed 8 of the
   truncate run, then 29 and 38 of seeds 0 to 49. Seed 8, the one I tried there, fails on c53862ffa and on its commit 2 too, and with the old spec, so
   neither finding 1's fix nor the new spec is the cause. `purgedata` should end a trace before a settle whose bytes no write in it explains. It
   counted writes that a truncate had cut since, and the settling node's own. An `ftruncate` through a handle takes one step more since
   commit 2, which moves the run's schedules onto such seeds. With the fix a trace can end earlier than before, so it checks less of those seeds.
2. **Main fails other seeds of that run, before this branch.** Of seeds 50 to 149 on 099475670: 71, 109, 117, 128 and 134 find no step, and 63
   gave no verdict in 400 s. The fix clears 71 and 134. I did not look into 109, 117 and 128 (a `scan` twice, an `answer` once).
3. **`ci-settle-cut` grew** from the 13.5M states its commit names to 20.2M: 1,772 s here with 2 workers beside other runs, so by its
   312 s on the M4 Pro it should stay under 600 s there, but I could not measure that. `model-times.tsv` is unchanged, as its times are the M4 Pro's.
4. **Finding 5 has an older sibling, not fixed:** a program's `ftruncate` that cuts the node's uncommitted writes doesn't set `m.changed`
   either, so a daemon crash right after it can give a false `EIO` at the next `fsync`. Seen in a test of the machine: `Lost` goes from true to
   false with `changed` false.
5. The 70 s in `seed-times.tsv` is from this machine, not a hosted runner.

## Checks

The packages, kernel tests, seeds and costs ran on 49e2b6f3. The branch differs from it in `tools/purgedata` and commit 2's message alone; lint and
conformance ran on the final code, but for the last row, on 49e2b6f3 too.

| Check | Result | Time |
| --- | --- | --- |
| `go test -count=1 -timeout 60m`: `internal/fsclient` | pass | 1,591 s |
| `internal/node` | pass | 583 s |
| `cmd/rock-solid` (its mount tests skip here and run below) | pass | 306 s |
| `internal/frontend/fuse`, `internal/meta`, `internal/sim/seeds` | pass | 108 s |
| `CI=true scripts/fuse-review.sh kernel` | pass, no test skipped | 463 s |
| `scripts/lint.sh`, `MODEL_GATE_BASE=099475670` | pass; govulncheck skipped, its host is refused here | 334 s |
| `scripts/pathcost.sh --check purge recall` | pass | 13 s |
| `scripts/fault-cost.sh` | pass | 105 s |
| 300 seeds each of the mixed clients run, the undoing run and the sized run, the first two being those with direct writes | pass | 1,305 s |
| `scripts/models.sh ci purge/...`: 28 `ci` and 36 negative configurations | all as expected, the longest 1,772 s | about 3 h beside the rest |
| Conformance, not asked for: 60 seeds of each of the three `purge` runs | 180 of 180 | 1,638 s |
| `scripts/conform.sh plants purge` | every plant caught | 432 s |
| The recall model's truncate run and the scripted `purge` traces | pass | 283 s |

The review's tests again, on the fixed code: both of its real-mount tests pass, with 1,152 MiB in the 1,024 MiB volume against 1,536 before, and so do
its random run over 1,600 seeds and three of the six others. Three fail, as they should: `...AnotherNodesDirectGrowthCountsInTheVolumesSize` takes 108
chunks where its limit is 96, which the review said needs widening; `...ALaterFailedCallShowsNoBytesOfAnUndoneOne` and
`...AnUntoldUndoingOnAFileOfOneNode` show findings 4 and 3, which are now written down and not changed.

Not checked: a kernel other than 6.18, arm64, `ptrace_scope` 3, and a gate run.

## Range-diff against c53862ffa, without tests

```diff
1:  348c5150 = 1:  348c5150 fsclient: a large direct append under a lock lands whole, and once
2:  b1414d89 ! 2:  7348544f fsclient: the kernel's truncate after a failed direct write cuts that write alone
    @@ Commit message
         the logs out, as this truncate lowers a log's allocation. Its adversary
         keeps the WRITEs of one call in the order the kernel queues them.
     
    +    An ftruncate through a handle now takes a step more, which moves the
    +    truncate run's schedules, and three of its seeds 0 to 49 failed the purge
    +    model's conformance check. The fault is purgedata's, not the protocol's: it
    +    is to end the lines before a settle whose bytes no write of the trace
    +    explains, and took for one a write that a truncate had cut before, or one
    +    of the settling node's own. It counts neither now. Seeds 71 and 134 failed
    +    so before this commit.
    +
         Fixes #457
         Fixes #475
     
    @@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
      			was = shown(n).Size
      		}
     @@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
    + 			n.reported, n.hidden, n.owed = 0, false, false
      		}
      		if cut {
    - 			n.written, n.lowered = min(n.written, s.Size), m.seq
    -+			if n.attr == o.attr {
    -+				n.others = min(n.others, s.Size)
    -+			}
    +-			n.written, n.lowered = min(n.written, s.Size), m.seq
    ++			n.written, n.others, n.lowered = min(n.written, s.Size), min(n.others, s.Size), m.seq
      		}
      		if o.carry {
      			m.committed(o, n)
    @@ scripts/fuse-review.sh: echo "== kernel tests"
      	TestMkdirEndsBesideAClientFromBeforeARestore TestAHolderThatExitsMailsHolderLost \
      	TestARestoredClusterServesEveryFileWrittenBeforeItsExport TestARestoreAfterMoreWritesListsTheNewerChunksNoRestoredInodeNames \
      	TestARestoreGivesNoFileOrVolumeAnIDUsedBefore TestARestoreUnderAPausedClientAndVolumeCreatesHandsOutNoExportedID \
    +
    + ## tools/purgedata/main.go ##
    +@@ tools/purgedata/main.go: type module struct {
    + 	// raised are the records of the writes whose chunk a Txn just raised the allocation for.
    + 	raised map[int]bool
    + 	// settlers are, for each file, the calls that sent a settle of it since its last one, as the spec has them.
    +-	// stale is where the last of them found bytes.
    ++	// stale is where the last of them found bytes, and settler its session.
    + 	settlers map[uint64][]string
    + 	stale    map[uint64]uint64
    ++	settler  map[uint64]uint64
    + 	// resized are the sizes the calls of each session set files to.
    + 	resized map[resize]bool
    + 	// resent are the sessions that sent a request's Txn last, by its replay key as PurgeTxn has it, where the key names
    +@@ tools/purgedata/main.go: type module struct {
    + 	handles map[resize]int
    + 	// commits are the commits of writes sent and unanswered.
    + 	commits []resize
    +-	// recs are the records read, bytes the last byte of each write a client sent, and cut that the lines end at a settle
    ++	// recs are the records read, wrote the writes sent that no truncate has cut since, and cut that the lines end at a settle
    + 	// of bytes that the spec's writes, of one byte each, do not have.
    + 	recs  []trace.Record
    +-	bytes map[uint64][]uint64
    ++	wrote []write
    + 	cut   bool
    + 	// owned is the line of the newest owner's start, and freed the files a Txn of an earlier term freed since.
    + 	owned int
    +@@ tools/purgedata/main.go: func fileStep(r *trace.Record, step trace.FileStep) bool {
    + 
    + func (m *module) read(recs []trace.Record) error {
    + 	recs = once(recs)
    +-	m.recs, m.bytes = recs, map[uint64][]uint64{}
    ++	m.recs, m.wrote = recs, nil
    + 	m.places, m.chunks = []uint64{0}, 1
    + 	for i := range recs {
    + 		r := &recs[i]
    +@@ tools/purgedata/main.go: func (m *module) read(recs []trace.Record) error {
    + 	m.fenced, m.acked = map[uint64]bool{}, map[uint64]bool{}
    + 	m.was, m.raised, m.settlers = map[uint64][]past{}, map[int]bool{}, map[uint64][]string{}
    + 	m.resent = map[uint64]uint64{}
    +-	m.handles, m.resized, m.stale, m.drains = map[resize]int{}, map[resize]bool{}, map[uint64]uint64{}, map[uint64]uint64{}
    ++	m.handles, m.resized, m.stale, m.settler, m.drains = map[resize]int{}, map[resize]bool{}, map[uint64]uint64{}, map[uint64]uint64{}, map[uint64]uint64{}
    + 	for _, ino := range m.files {
    + 		f := created(recs, ino)
    + 		m.now[ino], m.created = &f, append(m.created, fmt.Sprint(f.end))
    +@@ tools/purgedata/main.go: func (m *module) read(recs []trace.Record) error {
    + 			if f.pending && f.settles && was[ino] != f {
    + 				settlers = m.settlers[ino]
    + 				delete(m.settlers, ino)
    +-				last := m.at(m.stale[ino]) - 1
    +-				if !slices.ContainsFunc(m.bytes[ino], func(b uint64) bool { return b >= m.at(f.start) && b <= last }) {
    ++				if !m.explained(ino, f.start) {
    + 					m.cut = true
    + 					return
    + 				}
    + 			}
    ++			if o := was[ino]; o.pending && !o.settles && !f.pending {
    ++				m.wrote = slices.DeleteFunc(m.wrote, func(w write) bool { return w.ino == ino && w.at >= m.at(o.start) })
    ++			}
    + 			if was[ino] != f {
    + 				m.was[ino] = append(m.was[ino], past{len(m.out), was[ino]})
    + 			}
    +@@ tools/purgedata/main.go: func (m *module) byteOf(i int) uint64 {
    + 		}
    + 	}
    + 	b := m.at(end) - 1
    +-	m.bytes[w.Fields[0]] = append(m.bytes[w.Fields[0]], b)
    ++	m.wrote = append(m.wrote, write{w.Fields[1], w.Fields[0], b})
    + 	return b
    + }
    + 
    ++// explained reports whether the spec has a byte that the last settle of file ino, from start on, may have found: one
    ++// past the settler's own writes, which it does not look at.
    ++func (m *module) explained(ino, start uint64) bool {
    ++	from := m.at(start)
    ++	for _, w := range m.wrote {
    ++		if w.ino == ino && w.session == m.settler[ino] {
    ++			from = max(from, w.at+1)
    ++		}
    ++	}
    ++	return slices.ContainsFunc(m.wrote, func(w write) bool { return w.ino == ino && w.at >= from && w.at < m.at(m.stale[ino]) })
    ++}
    ++
    + // committer is the session of a Txn that names none and left file ino at size: a commit of the mount's own, as a last
    + // close's, keeps no replay record. It is 0 unless the one session with such a commit in flight sent it.
    + func (m *module) committer(ino, size uint64) uint64 {
    +@@ tools/purgedata/main.go: func (m *module) fileStep(n int, r *trace.Record) error {
    + 	case step == trace.FileResize:
    + 		m.resized[resize{session, ino, r.Fields[3]}] = true
    + 	case step == trace.FileSettles:
    +-		m.stale[ino] = r.Fields[4] >> 1
    ++		m.stale[ino], m.settler[ino] = r.Fields[4]>>1, session
    + 		s := fmt.Sprintf("<<%q, %d, %s>>", node(session), m.at(r.Fields[3])-1, boolTLA(r.Fields[4]&1 != 0))
    + 		if !slices.Contains(m.settlers[ino], s) {
    + 			m.settlers[ino] = append(m.settlers[ino], s)
3:  c53862ff ! 3:  f62d86ec fsclient: a failed direct write takes nothing another node wrote and has not synced
    @@ Commit message
         the program wrote at that place, and one machine keeps it too, as the call
         then extends nothing. It also stays when it was committed before the
         truncate: by another process's fsync, or part by part with O_DSYNC. To
    -    keep that rare, the raise of alloc_end in the middle of a direct call no
    -    longer commits the size written so far.
    +    keep that rare, the raise of alloc_end in the middle of a direct call
    +    commits the size as of the raise before it, not the size written so far.
    +    Only a call long enough to raise twice can leave a part so.
    +
    +    It can't commit no size at all. Other nodes would then not count a file
    +    that grows without an fsync: on two real mounts a volume of 1 GiB took
    +    1.5 GiB. Now the second node is refused at 128 MiB over, which is the two
    +    raises of 16 chunks the first may be ahead by. Without O_DIRECT it is one.
     
         A truncate whose caller can't be told now fails once with EIO after any
         failed direct write of the file, if it would cut at all: it may be the
         kernel's, and would reach the other nodes. Before, only one that cut bytes
    -    the kernel had not heard of did.
    +    the kernel had not heard of did. Once a failed write's undoing has come,
    +    that is over: the next truncate is the program's, and the mount's saved
    +    state lists no loss for the bytes the failed call left.
     
         The mixed clients run checks the logs for purged chunks again, as no
    -    undoing lowers their allocation.
    +    undoing lowers their allocation. A new seeded run has two nodes make random
    +    direct calls, some failing in part, beside fsyncs, stats, truncates and
    +    fallocates, and checks every page and size.
     
         Fixes #488
     
    -    Model: none, the kernel's undoing is no step at the store any more: it sends nothing, and a program's truncate stays the only one that ends other nodes' claims, as recall has it. The bytes it leaves past the end are a dead client's to the purge model.
    +    In models/purge a raise may now commit only some of its node's claims, or
    +    none. Every ci configuration holds and every negative still fails by its
    +    own property. It takes a freedom, not a rule, so it has no negative. The
    +    undoing is no step at the store: it sends nothing, and what it leaves past
    +    the end is a dead client's to that model.
     
         Co-Authored-By: Claude Opus 5.6 <noreply@anthropic.com>
     
    @@ cmd/rock-solid/mount_linux.go: func (m *mount) logWaiting(ctx *core.Context) {
      	switch {
      	case errors.Is(m.pr.Err, meta.ErrOldRelease):
     
    + ## docs/design/capacity.md ##
    +@@ docs/design/capacity.md: The PVC size, from the volume's record, caps the sum of its files' sizes. A moun
    + 
    + **`statfs`.** Before the first answer from the control-plane leader names the pool, available is the rest of the PVC size. The sum serves `statfs` and the size check for `statfs_cache` (5 s); a `statfs` past it waits for a new sum, and a failed one answers from the last, `EIO` before any.
    + 
    +-**The size check.** A write or `SETATTR` that extends a file past the size fails `ENOSPC` before the daemon looks at its grant, unless it goes past the largest file, 2³² chunks, which is `EFBIG` whatever room is left. One past the cache starts a sum and is checked against the last, with everything the mount extended files by since that sum began, until the new one ends. One those figures refuse waits for the 
    ++**The size check.** A write or `SETATTR` that extends a file past the size fails `ENOSPC` before the daemon looks at its grant, unless it goes past the largest file, 2³² chunks, which is `EFBIG` whatever room is left. One past the cache starts a sum and is checked against the last, with everything the mount extended files by since that sum began, until the new one ends. One those figures refuse waits for the 
    + 
    + **Logical size, not allocated.** The counters count logical size, so a sparse extension, by `truncate -s` or a write past the end, counts in full, as in CephFS's quotas, where ext4 and NFS count allocated blocks and let a sparse file outgrow free space. Counting allocated bytes instead was rejected: `alloc_end` is a high-water mark with holes below it, so it would need a count of each file's written chunks kept
    + 
    +
      ## docs/design/failed-direct-writes.md ##
     @@
      # Failed direct writes
    @@ docs/design/failed-direct-writes.md
     +**What the failed call stored stays in its chunks.** Past the end nobody reads it, and a later write that leaves a gap over it finds it and has the file settled, as after a client that died ([Freeing space](freeing-space.md#freeing-space)). It can be read, at its place in the file, in these cases:
     +
     +- The end lies past it: another node had written further before the call. One machine gives the same, as the call then extends nothing.
    -+- It was committed before the truncate, by an `fsync` or close of another process of the node, or by an `O_DSYNC` call part by part. The raise of `alloc_end` in the middle of a direct call therefore commits no size.
    ++- It was committed before the truncate, by an `fsync` or close of another process of the node, or by an `O_DSYNC` call part by part.
    ++- The call was long enough to raise `alloc_end` twice. A raise in the middle of a direct call commits only what the node had written by the raise before it, so one raise commits no part of the call. It can't commit nothing: other nodes would not count a growing file in the [volume's size](capacity.md#a-filesystem-volumes-size-is-a-quota) until its `fsync`.
     +- The kernel had heard a larger size, by a stat during the call or since the node's last moved append.
     +- The daemon restarted before the truncate.
    ++- The caller [can't be told](#a-caller-that-cant-be-told), so the undoing gets `EIO`: the part that landed and its size stay, also in a file one node alone writes.
    ++- A later call over the same range fails too, and its size is committed or its caller can't be told: where that call's own part did not land, an earlier undone call's bytes show. A `WRITE` counts the rest of its call in flight as written, so it does not look there.
    ++- Another node's write looked at its gap while the failed call ran: the settle spares what lies below the mark of the node whose call it was, which the undoing then lowers.
     +
     +A call that failed promises nothing about its own range. Nothing acknowledged goes, on this node or another.
      
    @@ docs/design/failed-direct-writes.md: Such a truncate fails with `EIO` if its han
      - **Refusing every truncate that may be the kernel's**: `EIO` renews no size in the kernel, nor does `FUSE_NOTIFY_INVAL_INODE`, so a program's retry would fail for good.
     
      ## docs/design/file-frontend.md ##
    +@@ docs/design/file-frontend.md: The daemon buffers writes under its [space grant](#space-grants) and acknowledge
    + 
    + Once write-shared mode tells the daemon that a file is not shared, a flush is to cover whole blocks wherever the daemon holds a block's other bytes or they lie past the end of file, which are zero on disk ([Freeing space](freeing-space.md#freeing-space)), and the daemon is to keep a file's last partial block after flushing it, until a recall or a drain, so a small new file and each append go out as whole blocks
    + 
    +-**`alloc_end`** and its hole bound the chunks a later [purge](freeing-space.md#freeing-space) must delete, so no chunk is written at or past it, or in the hole: a chunk write there first commits a raise, in steps that double up to 16 chunks, with the size written so far, which lets other nodes watch a large file grow. Outside write-shared mode no extending write commits the size on its own, since close-to-open 
    ++**`alloc_end`** and its hole bound the chunks a later [purge](freeing-space.md#freeing-space) must delete, so no chunk is written at or past it, or in the hole: a chunk write there first commits a raise, in steps that double up to 16 chunks, with the size written so far, or for a direct write [by the raise before](failed-direct-writes.md#what-the-kernels-truncate-does), which lets other nodes watch a large file
    + 
    + **The PVC size** is checked first and answers `ENOSPC`: it bounds a file's logical size, while the grant bounds new physical space, which an overwrite needs too. Mapped writes cannot be granted, since the kernel sends them at writeback, so a refusal reaches `msync` or `fsync`.
    + 
     @@ docs/design/file-frontend.md: A flush can still fail: the log has no segment the cleaner can free, the session
      - **Each handle that was open on the file hears once**, at its next `fsync` or `close()` (the kernel's `FUSE_FLUSH`): `ENOSPC` for space, `EIO` otherwise. A handle told at `fsync` is not told again at `close()`, which is `errseq_t`'s rule for local filesystems, extended to `close()` as NFS does. A handle holds one error to report, the latest, as `errseq_t` does; a successor that [adopts](file-frontend-ops.md#da
      - **Until a handle is told, a `READ` through it fails** with the error without taking it, a copy's from it included: the daemon no longer holds the bytes, and the kernel does not either once it dropped the pages, which it does for every range a `copy_file_range` wrote (`__fuse_copy_file_range`), so serving the chunks would hand back the bytes from before an acknowledged write with no error, as the soak cluster 
    @@ docs/design/file-frontend.md: A flush can still fail: the log has no segment the
      - **Two reads end short with no error before the report**, both answered by the kernel without the daemon: one that copied cached pages before a `READ` failed returns the bytes it copied (`filemap_read`, which serves cached reads for FUSE and most Linux filesystems), and the next `read()` from there sends the `READ` again and gets the error; and after a crash or a new session, one past the committed size, which
      - **A want of pool memory is not a failure**: a flush the chunk client cannot copy keeps its bytes in the buffer and goes again on its loop's next pass, delaying the `fsync` that waits for it.
     
    + ## docs/design/freeing-space.md ##
    +@@ docs/design/freeing-space.md: Three things free a volume's space: a **purge** frees the chunks of a file that
    + **A file grows past its allocation.** Each inode records its allocation, the chunks that may hold data: those below `alloc_end` but for one hole, a run of chunks below it that hold none. `alloc_end` is one past the highest chunk that may hold data, or past a hole that ends the allocation, which a raise that fills the hole leaves (below).
    + 
    + 1. A `CREATE` commits `alloc_end` as 1 (a `MKNOD` as 0), so a small new file's first write needs no raise: its create, its data and its size at close are its three durable writes, and a purge of a file never written punches a chunk that is not there, which succeeds.
    +-2. Before a daemon writes a chunk the allocation does not hold, it raises the allocation in a transaction that also commits the size already written. A write at or past the allocation's end (`alloc_end`, or the start of a hole that ends there) raises it by a step from that end, 1 chunk at the file's first raise, doubling up to 16; the chunks it skips, with such a hole, become the hole. A write into the hole spl
    ++2. Before a daemon writes a chunk the allocation does not hold, it raises the allocation in a transaction that also commits the size already written, or for a direct write the size written by the raise before ([Failed direct writes](failed-direct-writes.md#what-the-kernels-truncate-does)). A write at or past the allocation's end (`alloc_end`, or the start of a hole that ends there) raises it by a step from that
    + 3. Only then does it send the chunk write.
    + 
    + A file from before the last metadata restore takes one more step before a raise, which [clears](#a-restored-file-grows-over-cleared-chunks) the chunks it adds.
    +
      ## docs/operator/concepts/guarantees.md ##
     @@ docs/operator/concepts/guarantees.md: line is linked; this page says what to expect.
        can fall short of where the record went.
    @@ docs/operator/concepts/guarantees.md: line is linked; this page says what to exp
        ([Failed direct writes](https://github.com/nvcnvn/rock-solid/blob/main/docs/design/failed-direct-writes.md#failed-direct-writes))
      - **A large `O_DIRECT` append cut by a daemon restart can land in the wrong place,** when the call is so
        large that Linux had not sent all of it yet (about 8 MiB). The next `fsync` fails with `EIO`; write the
    -@@ docs/operator/concepts/guarantees.md: line is linked; this page says what to expect.
    - - **On an `O_DIRECT` file that several nodes write, some programs' `ftruncate` can fail with `EIO`:** those
    -   that call it through io_uring, and every program on a node where `kernel.yama.ptrace_scope` is 3. After a
    -   failed write Linux sends a truncate of its own that looks the same, and there the daemon can't tell the two
    +   record again.
    +-- **On an `O_DIRECT` file that several nodes write, some programs' `ftruncate` can fail with `EIO`:** those
    +-  that call it through io_uring, and every program on a node where `kernel.yama.ptrace_scope` is 3. After a
    +-  failed write Linux sends a truncate of its own that looks the same, and there the daemon can't tell the two
     -  apart. Read the file's size (`fstat`), then call it again. The mount's log and its `callers` fact
     -  (`rock-solid facts <node>`) say when a whole node is affected.
    -+  apart. Read the file's size (`fstat`), then call it again. Once the system has refused the daemon that
    ++- **On an `O_DIRECT` file, some programs' `ftruncate` can fail with `EIO`:** those that call it through
    ++  io_uring, and every program on a node where `kernel.yama.ptrace_scope` is 3. After a failed write Linux
    ++  sends a truncate of its own that looks the same, and there the daemon can't tell the two apart. Read the file's size (`fstat`), then call it again. Once the system has refused the daemon that
     +  look at a program, the mount's log and its `callers` fact (`rock-solid facts <node>`) say so.
        In those same cases, and for 32-bit programs, one very rare loss is left. All of this must happen: the file
     -  is open with `O_DIRECT`; another node adds to it and syncs; a write past the old end then fails on this node;
    @@ internal/fsclient/io.go: func (m *Machine) write(o *op, data []byte, out *Output
      // raised moves a WRITE on: its wait for the file's purge, its alloc_end raise, by 1, 2, 4, … up
     -// to 16 chunks a file, committing the size written so far, then its chunk write.
     +// to 16 chunks a file, committing the size written so far, then its chunk write. A direct WRITE's
    -+// commits no size: it may count a part of its own call, which the kernel undoes if the call fails.
    ++// commits the size as of the raise before it: what came since may be a part of its own call, which the
    ++// kernel undoes if the call fails.
      func (m *Machine) raised(o *op, out *Output) {
      	ino := o.req.NodeID
      	n := m.node(ino)
     @@ internal/fsclient/io.go: func (m *Machine) raised(o *op, out *Output) {
    - 		inc := max(n.step, 1)
      		b := a
      		b.Raise(o.req.Offset/core.ChunkSize, (o.req.Offset+uint64(o.req.Size)-1)/core.ChunkSize, inc)
    --		b.Size = max(a.Size, n.written)
    -+		if o.req.Flags&openDirect == 0 {
    -+			b.Size = max(a.Size, n.written)
    + 		b.Size = max(a.Size, n.written)
    ++		if o.req.Flags&openDirect != 0 {
    ++			b.Size = max(a.Size, min(n.written, n.raised))
     +		}
      		o.step = writeRaise
      		if m.clears(o, n, &b, out) {
      			return
    +@@ internal/fsclient/io.go: func (m *Machine) raised(o *op, out *Output) {
    + 			m.bring(n, &n.attr, &o.attr)
    + 		}
    + 		m.answered(o, trace.FileCommitted, o.attr.Size)
    +-		n.step = min(maxRaise, max(n.step, 1)*2)
    ++		n.step, n.raised = min(maxRaise, max(n.step, 1)*2), n.written
    + 		m.landed(o, n, out)
    + 	}
    + }
    +
    + ## internal/fsclient/nodes.go ##
    +@@ internal/fsclient/nodes.go: type node struct {
    + 	wrote     bool
    + 	lastWrite int64
    + 	writes    uint64
    +-	step      uint64
    ++	// step is how many chunks its next raise of the allocation adds, raised what written was at its last, or the least since.
    ++	step, raised uint64
    + 	// dropped is set once a reply may have dropped the kernel's pages of it (dropping); reads then
    + 	// holds the bytes the READs received since the last write-through WRITE asked for. size and
    + 	// mtime are what the kernel holds, as the replies and its own writes set them, unless it
    +@@ internal/fsclient/nodes.go: type node struct {
    + 	// kernel, shift how far past the kernel's offset the node's last O_APPEND call under a lock went, whose
    + 	// last WRITE ended at the offset next.
    + 	others, told, shift, next uint64
    +-	// failed is set by an O_DIRECT WRITE that failed, until a truncate that may be its undoing fails (undoes).
    ++	// failed is set by an O_DIRECT WRITE that failed, until its undoing, or a truncate that may be it fails (mayUndo).
    + 	failed bool
    + 	// refetch is set when the session lease runs again while the file is open, or the node takes a
    + 	// lock key of it, until a fetch sent since takes its attributes: its next READ fetches them first.
     
      ## internal/fsclient/ns.go ##
     @@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
    @@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
      			m.fail(o, EIO, out)
      			return
      		}
    -@@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
    - 			n.reported, n.hidden, n.owed = 0, false, false
    - 		}
    - 		if cut {
    --			n.written, n.lowered = min(n.written, s.Size), m.seq
    --			if n.attr == o.attr {
    --				n.others = min(n.others, s.Size)
    --			}
    -+			n.written, n.others, n.lowered = min(n.written, s.Size), min(n.others, s.Size), m.seq
    - 		}
    - 		if o.carry {
    - 			m.committed(o, n)
     @@ internal/fsclient/ns.go: func (m *Machine) setattr(o *op, out *Output) {
      			m.empty(o, out)
      			return
    @@ internal/fsclient/undo.go: func (m *Machine) asksCall(o *op, out *Output) bool {
     +	if !o.asked || o.creds.Call != CallWrite || m.plant.undoCuts {
     +		return false
     +	}
    -+	n.written = min(n.written, o.from+n.shift)
    ++	n.written, n.failed, m.changed = min(n.written, o.from+n.shift), false, true
     +	return true
     +}
     +
    @@ internal/fsclient/undo.go: func (m *Machine) asksCall(o *op, out *Output) bool {
     +	return true
      }
     
    + ## internal/fsclient/writeback.go ##
    +@@ internal/fsclient/writeback.go: func (m *Machine) count(o *op, n *node) {
    + 	if o.step == writeChunk {
    + 		n.wb.landed = max(n.wb.landed, end)
    + 	}
    ++	n.raised = min(n.raised, n.written)
    + 	if end >= n.written {
    + 		n.written, n.wctime = end, o.wctime
    + 	}
    +
      ## internal/ops/mounts.go ##
     @@ internal/ops/mounts.go: import (
      // record, mounted, refusing changes, attach failed and stopped (its release below the format
    @@ internal/ops/mounts.go: import (
      // fenced that one (0 if it never did, as when it resumed it); and InHand,
      // while mounted, the daemon's state line by line: its session and lease, the Reads and Txns it
     
    + ## models/purge/purge.tla ##
    +@@ models/purge/purge.tla: Advance(w, st) == IF st = "done" THEN writes \ {w} ELSE (writes \ {w}) \cup {[w
    + \* Before writing a chunk the allocation does not hold, past alloc_end or in its hole, the
    + \* daemon raises it in a MetaStore transaction, with any other chunks beside it: the code raises the
    + \* end by doubling steps and keeps one hole, so a write that opens a wider one fills the old. It
    +-\* commits the size its claims reach, under the check the transaction makes on the attributes.
    ++\* commits the size its claims reach, or only some of them, or none, under the check the transaction
    ++\* makes on the attributes: a direct write's leaves out what its node wrote since its last raise, which
    ++\* may be a part of a call that fails.
    + \* A live node reads again until the check holds; one whose lease ran out sends no new
    + \* transaction, so its write ends when the one it built fails.
    + \* A write past a gap looks at it before its chunk write (Look): once that is acknowledged, its
    +@@ models/purge/purge.tla: Raise(w) ==
    +           ELSE IF h[3] # aver[w.i]
    +           THEN /\ writes' = (writes \ {w}) \cup {[w EXCEPT !.av = aver[w.i]]}
    +                /\ UNCHANGED <<size, alloc, aver, ghost, flags>>
    +-          ELSE LET c == Claims(w.n, w.i)
    +-                   hi == Max(size[w.i], Mark(w.n, w.i))
    ++          ELSE \E m \in {0, Mark(w.n, w.i)} \cup {x.b + 1 : x \in Claims(w.n, w.i)} :
    ++               LET hi == Max(size[w.i], m)
    ++                   c == {x \in Claims(w.n, w.i) : x.b < hi}
    +                IN /\ ~(ExtendFinishesPurge /\ entry[w.i] # None)
    +                   /\ Clearing => Cleared(w, h)
    +                   /\ \E cs \in IF Clearing THEN {w.clear.cs} ELSE Adds(w, h) : alloc' = [alloc EXCEPT ![w.i] = @ \cup cs]
    +
      ## scripts/fuse-review.sh ##
     @@ scripts/fuse-review.sh: echo "== kernel tests"
      ! grep -- '--- SKIP' "$work/fuse.out" || { echo "fuse-review: internal/frontend/fuse skipped a test as root" >&2; exit 1; }
      tests=$(echo TestAMountCreatesWritesReadsAndUnlinksThroughTheKernel TestAMountNobodyServesLeavesNothingMounted \
      	TestAMountOnEachOfTwoNodesKeepsCloseToOpenAcrossAPauseAndAKill TestWhatIsWrittenAfterAFilesLastFlushIsSeenOnTheOtherNodeOnceClosed \
     -	TestALargeDirectAppendUnderALockLandsWhole TestAFailedDirectWriteCutsNothingOfTheOtherNodes TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted TestAMountWhoseStateWriteFailsIsReleasedBeforeItsReplies \
    -+	TestALargeDirectAppendUnderALockLandsWhole TestAFailedDirectWriteCutsNothingOfTheOtherNodes TestAFailedDirectWriteLeavesTheOtherNodesUnsyncedPage TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted TestAMountWhoseStateWriteFailsIsReleasedBeforeItsReplies \
    ++	TestALargeDirectAppendUnderALockLandsWhole TestAFailedDirectWriteCutsNothingOfTheOtherNodes TestAFailedDirectWriteLeavesTheOtherNodesUnsyncedPage \
    ++	TestDirectGrowthCountsInTheVolumesSizeOnTheOtherNode TestWhatAPodWroteLastIsSeenAfterItsVolumeIsUnmounted TestAMountWhoseStateWriteFailsIsReleasedBeforeItsReplies \
      	TestMkdirEndsBesideAClientFromBeforeARestore TestAHolderThatExitsMailsHolderLost \
      	TestARestoredClusterServesEveryFileWrittenBeforeItsExport TestARestoreAfterMoreWritesListsTheNewerChunksNoRestoredInodeNames \
      	TestARestoreGivesNoFileOrVolumeAnIDUsedBefore TestARestoreUnderAPausedClientAndVolumeCreatesHandsOutNoExportedID \
    +
    + ## scripts/seed-times.tsv ##
    +@@ scripts/seed-times.tsv: internal/fsclient	TestTheTruncateRunKeepsItsInvariants	383
    + internal/fsclient	TestTheTruncateRunKeepsItsInvariantsClosingSilently	550
    + internal/fsclient	TestTheTruncateRunKeepsItsInvariantsRecreatingFiles	102
    + internal/fsclient	TestTheTruncateRunKeepsItsInvariantsWithXattrsAndLinks	128
    ++internal/fsclient	TestUndoingADirectCallKeepsBothNodesBytesAndSizes	70
    + internal/lease	TestNoLeaseOutlastsItsGrant	18
    + internal/loop/looptest	TestMetaReplicasOnADeviceCheckpointCompactAndRecover	130
    + internal/loop/looptest	TestRoundsKeepTheirRules	7
    +
    + ## scripts/seeds.sh ##
    +@@ scripts/seeds.sh: internal/fsclient TestTheHandOnRunLosesNoWriteUnderTheLock 2000
    + internal/fsclient TestLockersRetryingInStepOnTwoNodesGetThrough 1000
    + internal/fsclient TestTheMixedClientsRunKeepsItsInvariants 50
    + internal/fsclient TestTheMountsSizedRunKeepsItsInvariants 30
    ++internal/fsclient TestUndoingADirectCallKeepsBothNodesBytesAndSizes 2000
    + internal/node TestAuditorQuietOnPassingSeeds 300
    + internal/node TestAuditorQuietOnAHaltedReplica 150
    + internal/node TestStatusTellsTheTruthAcrossFaults 40
```
