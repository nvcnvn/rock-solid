package fsclient

import (
	"errors"
	"flag"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const invExportCheck = "once the run is quiet, the shard's metadata passes an export's checks (meta.ExportCheck): entries, link counts, each slot's byte counter against its files' sizes and the shard's sum against the counters, orphans and purges"

// exportChecked runs the export check over the current state once the run has ended.
func (r *fsRun) exportChecked() error {
	s := r.current()
	if !r.ended || s == nil {
		return nil
	}
	var c meta.ExportCheck
	if err := r.scanAll(s, func(kv meta.KV) error { c.Feed(kv.Key, kv.Value); return nil }); err != nil {
		return err
	}
	if f := c.Findings(); len(f) > 0 {
		return errors.New(strings.Join(f, "; "))
	}
	return nil
}

// purged checks the chunks the daemon called writes of against the current state; a truncate
// lowers alloc_end below them, which the truncate run's own checks cover.
func (r *fsRun) purged() error {
	s := r.current()
	if s == nil || r.truncating {
		return nil
	}
	return purgeMisses(s.Scan, r.last, r.freed)
}

// notePurges is notePurges of s, on which the purger is about to run.
func (r *fsRun) notePurges(s *meta.Shard) {
	idx, _ := s.Applied()
	if err := notePurges(s.Scan, idx >= r.maxApplied, r.last, r.freed); err != nil && r.purgeErr == nil {
		r.purgeErr = err
	}
}

// settles notes that a daemon settles a file, or cuts one as its kernel undoes an io_uring's failed write, from which on
// the shard's leader runs its purger: a write past the entry either leaves waits for its end.
// Before that a run without truncates keeps every purge entry, so that purged sees what each one
// covers; after it, notePurges notes that.
func (d *daemon) settles() {
	d.r.purging = d.r.purging || slices.ContainsFunc(d.g.m.ops, func(o *op) bool { return o.look.settling || o.cuts })
}

// current is the state of an up replica that has applied every entry any replica has, if any.
func (r *fsRun) current() *meta.Shard {
	for _, m := range r.reps {
		if m.s == nil || !r.s.Node(uint32(m.i)).Up() {
			continue
		}
		if idx, _ := m.s.Applied(); idx >= r.maxApplied {
			return m.s
		}
	}
	return nil
}

// each calls f with each of the current state's keys decoded, as long as f returns nil.
func (r *fsRun) each(f func(k *meta.Key, v []byte) error) error {
	s := r.current()
	if s == nil {
		return nil
	}
	return r.scanAll(s, func(kv meta.KV) error {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) != nil || k.Space != meta.SpaceFS {
			return nil
		}
		return f(&k, kv.Value)
	})
}

// scanAll calls f with each of s's keys, as long as f returns nil: one Scan ends at meta.MaxScanBytes.
func (r *fsRun) scanAll(s *meta.Shard, f func(kv meta.KV) error) error {
	var from []byte
	for {
		if err := s.Scan(from, nil, 1<<20, &r.scan); err != nil {
			return err
		}
		for _, kv := range r.scan.KVs {
			if err := f(kv); err != nil {
				return err
			}
			from = append(append(from[:0], kv.Key...), 0)
		}
		if !r.scan.More {
			return nil
		}
	}
}

func (r *fsRun) mtimeKept() error {
	return r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeAttr || k.Inode&(1<<meta.SeqBits-1) == 0 {
			return nil
		}
		var a meta.Attr
		if err := meta.DecodeAttr(v, &a); err != nil {
			return err
		}
		if old, ok := r.mtimes[k.Inode]; ok && a.Mtime < old {
			return r.inodeErrorf(k.Inode, "inode %#x's mtime went from %d to %d", k.Inode, old, a.Mtime)
		}
		r.mtimes[k.Inode] = a.Mtime
		return nil
	})
}

func (r *fsRun) slotsKept() error {
	return r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeEntry {
			return nil
		}
		ino, mode, err := meta.DecodeEntry(v)
		if err != nil {
			return err
		}
		if mode != meta.ModeDir && ino>>meta.SeqBits != k.Inode>>meta.SeqBits {
			return r.inodeErrorf(ino, "file %#x has its entry %q in directory %#x", ino, k.Name, k.Inode)
		}
		return nil
	})
}

func (r *fsRun) noCycle() error {
	up := map[uint64]uint64{}
	if err := r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeParent {
			return nil
		}
		p, err := meta.DecodeParent(v)
		up[k.Inode] = p
		return err
	}); err != nil {
		return err
	}
	for _, dir := range slices.Sorted(maps.Keys(up)) {
		d := dir
		for range len(up) + 1 {
			if d = up[d]; d == dir {
				return fmt.Errorf("directory %x is its own ancestor", dir)
			}
		}
	}
	return nil
}

func (r *fsRun) dirsKept() error {
	up, in, subdirs, nlink := map[uint64]uint64{}, map[uint64]uint64{}, map[uint64]uint64{}, map[uint64]uint64{}
	if err := r.each(func(k *meta.Key, v []byte) error {
		switch k.Tag {
		case meta.InodeParent:
			p, err := meta.DecodeParent(v)
			up[k.Inode] = p
			return err
		case meta.InodeEntry:
			ino, mode, err := meta.DecodeEntry(v)
			if err != nil || mode != meta.ModeDir {
				return err
			}
			if p, ok := in[ino]; ok {
				return fmt.Errorf("directory %#x has entries in %#x and %#x", ino, p, k.Inode)
			}
			in[ino] = k.Inode
			subdirs[k.Inode]++
		case meta.InodeAttr:
			var a meta.Attr
			if err := meta.DecodeAttr(v, &a); err != nil {
				return err
			}
			if a.Mode&meta.ModeType == meta.ModeDir {
				nlink[k.Inode] = a.Nlink
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, dir := range slices.Sorted(maps.Keys(nlink)) {
		if n := nlink[dir]; n != 2+subdirs[dir] {
			return fmt.Errorf("directory %x has nlink %d and %d subdirectories", dir, n, subdirs[dir])
		}
		if dir != meta.RootInode && up[dir] != in[dir] {
			return fmt.Errorf("directory %x has P %x and its entry in %x", dir, up[dir], in[dir])
		}
	}
	return nil
}

// fenced reports a call on a handle opened before its daemon last took a new session, which fails.
func (r *fsRun) fenced(pr *runProc, op sim.Op) bool {
	return within(r.takes[pr.d.k], pr.openAt, op.Complete)
}

const enodev = 19

// seeUntold notes, per file of d's node, the windows in which its machine fails a cached handle's
// READ for another handle's untold loss (Machine.untoldCached), and any READ for one no fsync reported, at
// the end of each of d's passes.
func (r *fsRun) seeUntold(d *daemon) {
	m := d.g.m
	if m == nil {
		return
	}
	if r.untoldWin[d.k] == nil {
		r.untoldWin[d.k], r.adopt.unreported[d.k] = map[uint64][][2]core.Tick{}, map[uint64][][2]core.Tick{}
	}
	for ino, n := range m.nodes {
		r.window(r.untoldWin[d.k], ino, m.untoldCached(n, ino))
		r.window(r.adopt.unreported[d.k], ino, m.unreported.of(ino) != nil)
	}
}

// window opens ino's window in wins at now if on and none is open, and closes an open one if not.
func (r *fsRun) window(wins map[uint64][][2]core.Tick, ino uint64, on bool) {
	ws := wins[ino]
	switch open := len(ws) > 0 && ws[len(ws)-1][1] == 0; {
	case on && !open:
		wins[ino] = append(ws, [2]core.Tick{r.s.Time(), 0})
	case !on && open:
		ws[len(ws)-1][1] = r.s.Time()
	}
}

// besideUntold reports whether op, a call of pr, ran while its node's machine failed cached READs
// of its file for another handle's untold loss.
func (r *fsRun) besideUntold(pr *runProc, op sim.Op) bool {
	return slices.ContainsFunc(r.untoldWin[pr.d.k][pr.ino], func(w [2]core.Tick) bool { return overlaps(w, op.Invoke, op.Complete) })
}

// overlaps reports whether window w, open still if it ends at 0, overlaps [from, to].
func overlaps(w [2]core.Tick, from, to core.Tick) bool {
	return w[0] <= to && (w[1] == 0 || w[1] >= from)
}

// excused reports a call that failed with errno under a fault the run injected: EIO under a fault
// on the process's node or on a handle its daemon's new session fenced, or from a read or copy
// after one since the handle's open or last report, as a loss the handle holds fails those, or, in a
// sized run, from a write after one since the sum its mount had in flight at its start started, as
// the write waits for that sum and fails EIO when it fails with no sum read before, an
// adoption that resumed its session counting for a read only if it listed the handle Lost; from a
// read's GETATTR while its node resumed from a stop, or a successor took a state whose Sleep the
// node's clocks had slept past, as the drop fails a revalidation in hand, whose answer the kernel
// would discard (issues #188, #296, #561); ENOENT
// from the fstat sizing a mapping, which names no handle, of a file on a handle that session
// fenced, as its owner may have freed the file; EIO from a read through a cached handle while
// another handle of its file on the node held a loss untold; EIO or ENOSPC from an fsync, or a write that
// syncs, through a handle opened after a loss no fsync reported (lossPending) or told by a write alone,
// even one whose error the kernel dropped (toldTwice), or from a read of such a file through any; ENODEV from a mapped read of a handle the daemon
// opened for direct I/O, as it does while a handle of the file holds a loss; EIO or ENOENT on a file
// unlinked since its open while the replicas may hold a fence its daemon has not taken, as its
// owner may free the file while the daemon still serves it; EIO while a process of its mount
// relies on a lock of a session the mount left, as the mount then changes nothing, one whose unlock
// failed before that session was left included; and, for daemon 1, which runs no
// setup, ENOENT from an open overlapping a gap of the name it opened, or ESTALE where its walk
// again met another gap, as the kernel walks once more only; ENOSPC from any call but
// an open or a write that does not sync under a flush of its file refused since the handle's open or last report, and EIO in its
// place from a sync, a read or a copy once a successor that kept the buffers took the handle;
// ENOSPC from a write or copy of bytes a full disk refused while it ran (refusedThrough);
// in a sized run, ENOSPC from a write that adds more than the least room its mount's figures left while it ran (outgrows); and
// EFAULT from an append of a bad buffer (sim.Process.AppendDirect).
func (r *fsRun) excused(pr *runProc, op sim.Op, errno int32) bool {
	k, kind := pr.d.k, op.Input[0]&0xff
	if kind == sim.FileAppend && errno == sim.EFAULT {
		return true
	}
	since := pr.openAt
	if pr.reported < op.Invoke {
		since = max(since, pr.reported)
	}
	reads := kind == sim.FileRead || kind == sim.FileMapRead || kind == sim.FileCopy
	faulted := r.faulted
	if reads && !r.adopt.lostOpens[lostOpen{pr.client, pr.openAt}] {
		faulted = r.readFaulted
	}
	write := sim.Syncs(op)
	syncs := kind == sim.FileFsync || kind == sim.FileClose || write
	if errno == int32(EIO) && (faulted(k, op.Invoke, op.Complete) || r.fenced(pr, op) || reads && faulted(k, since, op.Complete) || r.leftLocked(k, op) || r.leftUnlocked(k, op) ||
		(syncs || reads) && r.letGoLost(k, pr.ino, since, op.Complete) || kind == sim.FileWrite && r.sizing && faulted(k, r.sumFrom(k, op.Invoke), op.Complete) ||
		pr.p.AttrErrno == int32(EIO) && within(r.adopt.woke[k], op.Invoke, op.Complete)) {
		return true
	}
	if errno == int32(ENOSPC) && (kind != sim.FileWrite || write) && kind != sim.FileAppend && kind != sim.FileOpen && within(r.refusedAt[k][pr.ino], since, op.Complete) {
		return true
	}
	if errno == int32(EIO) && (syncs || reads) && r.kept && within(r.refusedAt[k][pr.ino], since, op.Complete) && within(r.adopt.resumed[k], since, op.Complete) {
		return true // A successor knows that a handle has a loss to report, not its errno.
	}
	if errno == int32(ENOSPC) && r.refusedThrough(k, op) {
		return true
	}
	if errno == int32(ENOSPC) && kind == sim.FileWrite && r.sizing && r.outgrows(k, pr.ino, op) {
		return true
	}
	if errno == int32(EIO) && (kind == sim.FileRead || kind == sim.FileMapRead) && !pr.direct && r.besideUntold(pr, op) {
		return true
	}
	if (errno == int32(EIO) || errno == int32(ENOSPC)) && (kind == sim.FileFsync || write) && r.lossPending(k, pr.ino, pr.openAt, pr.openedAt, pr.op) {
		return true
	}
	if (errno == int32(EIO) || errno == int32(ENOSPC)) && syncs && r.toldTwice(pr, errno) {
		return true
	}
	if (errno == int32(EIO) || errno == int32(ENOSPC) && within(r.refusedAt[k][pr.ino], 0, op.Complete)) && reads && (r.lossPending(k, pr.ino, op.Invoke, op.Complete, pr.op) || r.lossPending(k, pr.ino, pr.openAt, pr.openedAt, pr.op) && !r.told(pr)) {
		return true
	}
	if errno == enodev && kind == sim.FileMapRead && pr.direct {
		return true
	}
	if errno == int32(ENOENT) && kind == sim.FileMapRead && pr.p.AttrErrno == int32(ENOENT) && r.fenced(pr, op) {
		return true
	}
	if (errno == int32(EIO) || errno == int32(ENOENT)) && r.freedUnder(pr, op) {
		return true
	}
	if errno != int32(ENOENT) && errno != int32(ESTALE) {
		return false
	}
	if op.Input[0]&0xff != sim.FileOpen {
		return false
	}
	need := 1
	if errno == int32(ESTALE) {
		need = 2
	}
	for _, g := range r.gaps[pr.name] {
		if g[0] <= op.Complete && (g[1] == 0 || g[1] >= op.Invoke) {
			if need--; need == 0 {
				return true
			}
		}
	}
	return false
}

// freedUnder reports a call on a file unlinked since its open while the replicas may hold a fence
// its daemon has not taken: its owner may free the file while the daemon still serves it. A file
// the state still links, as one opened inside its name's gap may be, was not freed.
func (r *fsRun) freedUnder(pr *runProc, op sim.Op) bool {
	if s := r.current(); s != nil {
		if a, _, _, ok := r.look(s, pr.ino); ok && a.Nlink > 0 {
			return false
		}
	}
	return slices.ContainsFunc(r.untaken[pr.d.k], func(u [2]core.Tick) bool {
		return u[0] <= op.Complete && (u[1] == 0 || u[1] >= op.Invoke)
	}) && slices.ContainsFunc(r.gaps[pr.name], func(g [2]core.Tick) bool {
		return g[0] <= op.Complete && (g[1] == 0 || g[1] >= pr.openAt)
	})
}

// closeToOpen checks the history for close-to-open, but in the mixed run, which checks it per
// range, and the truncate run, whose ghost checks it, and names a read that breaks it with the
// close it was held to.
func (r *fsRun) closeToOpen() error {
	if r.truncating || r.mix != nil {
		return nil
	}
	ops, at := r.reopened(r.unfaulted())
	b, broken := sim.CloseToOpen(ops, r.lostTo)
	if !broken {
		return nil
	}
	hist := r.hist.Ops()
	msg := appendOp(nil, at[b.Read], hist[at[b.Read]])
	if b.Close >= 0 {
		msg = appendOp(append(msg, "\nheld to "...), at[b.Close], hist[at[b.Close]])
	}
	msg = fmt.Appendf(msg, "\nwriter id %d, closes' end %d, checked from %d, excused %v", b.ID, b.End, b.From, b.Holes)
	ino, k := hist[at[b.Read]].Input[0]>>8, r.nodeOf[hist[at[b.Read]].Client]
	msg = fmt.Appendf(msg, "\nname %q's gaps %v; daemon %d's untaken fences %v; ", r.names[ino], r.gaps[r.names[ino]], k, r.untaken[k])
	if s := r.current(); s == nil {
		msg = append(msg, "no replica holds the current state"...)
	} else if a, _, pending, ok := r.look(s, ino); ok {
		msg = fmt.Appendf(msg, "the state has the inode: links %d, size %d, purge pending %v", a.Nlink, a.Size, pending)
	} else {
		msg = append(msg, "the state no longer has the inode"...)
	}
	return r.inodeErrorAt(ino, at[b.Read], "%s", msg)
}

// ownWrites checks that a read() on a node returns, over bytes a write on the same node had
// written when it was invoked, that write's words or a later writer's: the node's page cache holds
// what its own writes put there. A read or write a fault, a new session
// or a refused flush may have cut since the write is not checked, nor a mapped read, nor the
// truncate run's, nor, writing back, a read after a crash that aborted the mount the write went
// through, as its buffer died with the processes that wrote it, or after an adoption that resumed
// it, as the buffer died with the predecessor, nor, writing through, one whose first zero lies past
// the size a file a process held had at such a crash (crashLost). Nor is a read during which the kernel discarded an
// attribute answer that showed a change (droppedReads): a page another thread read back old in a
// write's fill window then stays cached, a Tier 1 limit until a kernel fix (issue #185,
// design/fill-window.md#what-tier-1-leaves-open). Nor are bytes of a page read back so during that write while the
// thread that took the new mtime has yet to drop it (ReadBack); a page whose READ went out after the write is checked. A read of a file its owner may have freed under a fence its daemon
// has not taken is checked: it may fail, and may not end at the size for the purge entry the free left.
func (r *fsRun) ownWrites() error {
	if r.truncating {
		return nil
	}
	ops := r.unfaulted()
	type wrote struct {
		ino, off, end, id uint64
		invoke, complete  core.Tick
		op                int
	}
	var writes [maxClients][]wrote
	for i, op := range ops {
		k, ino := r.nodeOf[op.Client], op.Input[0]>>8
		switch op.Input[0] & 0xff {
		case sim.FileWrite:
			if op.Done && op.Output[0] == 0 && op.Output[1] > 0 {
				writes[k] = append(writes[k], wrote{ino, op.Input[1], op.Input[1] + op.Output[1], op.Input[3] >> 32, op.Invoke, op.Complete, i})
			}
		case sim.FileRead:
			off, got, least, zero := op.Input[1], op.Output[1], op.Output[2], op.Output[3]
			// droppedReads holds off issue #185 until a kernel fix (tech-debts.md).
			if !op.Done || op.Output[0] != 0 || got == 0 || off >= copyAt || r.droppedReads[i] {
				continue
			}
			for _, w := range writes[k] {
				if w.ino != ino || w.off > off || off+got > w.end || op.Invoke <= w.complete ||
					r.readFaulted(k, w.invoke, op.Complete) || within(r.takes[k], w.invoke, op.Complete) || within(r.refusedAt[k][ino], w.invoke, op.Complete) ||
					r.writeBack && (within(r.aborts[k], w.invoke, op.Complete) || within(r.adopt.lossy[k], w.invoke, op.Complete)) ||
					least >= w.id && r.crashLost(k, w.ino, zero, w.invoke, op.Complete) {
					continue
				}
				if (least < w.id || zero < off+got) && !r.hist.ReadBack(i, least < w.id, off+got, w.op) {
					return r.inodeErrorAt(ino, i, "%s\nover a write of [%d, %d) by handle %d on its node", appendOp(nil, i, r.hist.Ops()[i]), w.off, w.end, w.id)
				}
			}
		}
	}
	return nil
}

// crashLost reports whether an abort on node k from from to to came while a process there held
// ino at a committed size at most zero, losing the writes past it: a later extension shows the
// chunks' bytes there, or zeros from a page the kernel cached before it. Issue #199, held off
// until it decides which.
func (r *fsRun) crashLost(k int, ino, zero uint64, from, to core.Tick) bool {
	for _, h := range r.held[k] {
		if h.ino == ino && h.size <= zero && h.at >= from && h.at <= to {
			return true
		}
	}
	return false
}

// lostTo reports whether a failed fsync or close may have lost a write its handle made before it:
// any, failing EIO; failing ENOSPC, one a flush its devices refused between the write and the
// failure's return overlaps, or one unfaulted ended at 0, as a crash lost it and one error reports
// both.
func (r *fsRun) lostTo(failed, write sim.Op) bool {
	off, n := write.Input[1], write.Output[1]
	return failed.Output[0] != uint64(ENOSPC) || n == 0 || r.refusedUnder(r.nodeOf[failed.Client], write.Input[0]>>8, off, off+n, write.Invoke, failed.Complete)
}

// unfaulted is the history with each read back of a copy reading nothing, as its words lie at
// other offsets (invCopyRead checks it); each read that succeeded asking for what it got if a fault on its
// node overlapped it, its daemon took a new session since its handle's open, the handle holds a
// loss to report, a crash's or a refused flush's since its open, or its file may have been freed
// under it (freedReads), as each may cut it short, every
// word it returned still checked; with each close of a handle its daemon's new
// session fenced failed, as the writes the fence failed did not land; and with each write through
// a handle an adoption listed Lost ending at 0, as the crash lost those past the committed size,
// while the fsync or close that failed as lost succeeds, unless the daemon wrote back or a fault
// excuses its EIO: it committed the attributes of the writes inside the size, which another
// node's open must see, and only a daemon writing through had them all on the chunks; one a
// fault excuses may have failed its commit, and promises nothing, as any failed close.
func (r *fsRun) unfaulted() []sim.Op {
	for _, d := range r.ds {
		for _, pr := range d.procs {
			pr.noteRead()
		}
	}
	ops := slices.Clone(r.hist.Ops())
	opened := make([]core.Tick, r.clients)
	for i := range ops {
		op := &ops[i]
		k := r.nodeOf[op.Client]
		lost := r.adopt.lostOpens[lostOpen{op.Client, opened[op.Client]}]
		switch kind := op.Input[0] & 0xff; {
		case kind == sim.FileOpen:
			opened[op.Client] = op.Invoke
		case (kind == sim.FileRead || kind == sim.FileMapRead) && op.Input[1] >= copyAt:
			op.Input[2], op.Output[1] = 0, 0
		case (kind == sim.FileRead || kind == sim.FileMapRead) && op.Output[0] == 0 && r.mayStopShort(i, opened[op.Client]):
			op.Input[2] = op.Output[1]
		case kind == sim.FileClose && within(r.takes[k], opened[op.Client], op.Complete):
			op.Output[0] = uint64(EIO)
		case kind == sim.FileWrite && lost:
			op.Input[1], op.Output[1] = 0, 0
		case r.adopt.failedAt[i] && !r.writeBack:
			op.Output[0] = 0
		}
	}
	return ops
}

// reopened is ops with an open of a handle's file put in before each read of it that a lapse of
// its node's lease bounds, and each operation's index in ops. No timeout the kernel holds reaches
// past the lease's end, nor, through a resume's drop, past a suspend, and every attribute reply
// it takes after that the daemon fetched once the lease ran again. So a read invoked after the
// lease ran out, through a handle whose open returned before, sees every close before it was
// invoked or the lease ran again, whichever came first, as a handle opened then would. Handles
// that wrote, and handles opened before their daemon took a new session, which fail, are left as
// they are, and mapped reads through a mapping made before such an open are dropped: the kernel
// serves a mapping's cached pages without asking the daemon (fuse_file_vm_ops' filemap_fault), as
// the design's exception for mapped pages says, while a mapping made after it is sized by an fstat
// that revalidates the attributes, and so drops changed pages, as a read does. A read beside another
// process's page drop is held to its handle's own open alone: the kernel finds the attributes that process
// stored current and reads the page it has yet to drop (docs/design/lock-page-drop.md).
func (r *fsRun) reopened(ops []sim.Op) ([]sim.Op, []int) {
	type handle struct {
		ino                       uint64
		open, done, since, mapped core.Tick
		wrote                     bool
	}
	out, at := make([]sim.Op, 0, len(ops)), make([]int, 0, len(ops))
	hs := map[uint32]*handle{}
	for i, op := range ops {
		k, h := r.nodeOf[op.Client], hs[op.Client]
		if h != nil && r.hist.BesideDrop(i) {
			if h.since > h.open {
				h.since = h.open
				out, at = append(out, openAt(op.Client, h.ino, h.open)), append(at, i)
			}
			out, at = append(out, op), append(at, i)
			continue
		}
		switch op.Input[0] & 0xff {
		case sim.FileOpen:
			delete(hs, op.Client)
			if op.Done && op.Output[0] == 0 {
				hs[op.Client] = &handle{ino: op.Output[1], open: op.Invoke, done: op.Complete, since: op.Invoke}
			}
		case sim.FileWrite:
			if h != nil {
				h.wrote = true
			}
		case sim.FileClose:
			delete(hs, op.Client)
		case sim.FileMapRead:
			if h != nil && h.mapped == 0 {
				h.mapped = op.Invoke
			}
			if h != nil && h.since > h.open && h.mapped < h.since {
				continue
			}
		case sim.FileRead:
			if h == nil || h.wrote || within(r.takes[k], h.open, op.Invoke) {
				break
			}
			var b core.Tick
			for _, l := range r.lapses[k] {
				if l[0] > max(h.since, h.done) && l[0] <= op.Invoke {
					b = op.Invoke
					if l[1] != 0 {
						b = min(b, l[1])
					}
				}
			}
			if b > h.since {
				h.since = b
				out, at = append(out, openAt(op.Client, h.ino, b)), append(at, i)
			}
		}
		out, at = append(out, op), append(at, i)
	}
	return out, at
}

// openAt is client's open of ino at t, returned at once.
func openAt(client uint32, ino uint64, t core.Tick) sim.Op {
	return sim.Op{Client: client, Invoke: t, Complete: t, Done: true, Input: [sim.OpWords]uint64{sim.FileOpen}, Output: [sim.OpWords]uint64{0, ino}}
}

// faulted reports whether a fault that may fail a system call was injected on client node k from
// invoke to complete: an adoption that resumed its session is one if it lost what was buffered.
func (r *fsRun) faulted(k int, invoke, complete core.Tick) bool {
	return within(r.faultAt[k], invoke, complete) || within(r.adopt.lossy[k], invoke, complete)
}

// readFaulted is faulted less the adoptions that resumed their session: a read through a handle
// none listed Lost has nothing to fail for, and under a mapping its EIO is a SIGBUS.
func (r *fsRun) readFaulted(k int, invoke, complete core.Tick) bool {
	return within(r.faultAt[k], invoke, complete)
}

// mayStopShort reports whether read i, through a handle opened at openAt, may have returned short
// of the size: a fault on its node overlapped it, its daemon took a new session since the open, the
// handle holds a loss to report, a crash's or a refused flush's since the open, and the kernel
// returned the pages it copied before a READ failed with it, the handle holds a failed let-go
// commit's loss, its file had a loss no fsync reported since the open, which fails every READ the kernel sends, or it
// may have been freed under it.
func (r *fsRun) mayStopShort(i int, openAt core.Tick) bool {
	op := &r.hist.Ops()[i]
	k := r.nodeOf[op.Client]
	lost := r.adopt.lostOpens[lostOpen{op.Client, openAt}] || within(r.refusedAt[k][op.Input[0]>>8], openAt, op.Complete)
	return r.faulted(k, op.Invoke, op.Complete) || within(r.takes[k], openAt, op.Complete) || lost && (r.wideLossExcuse || r.hist.StoppedShort(i)) ||
		r.hist.StoppedShort(i) && r.lossPending(k, op.Input[0]>>8, openAt, op.Complete, i) ||
		op.Output[1]%4096 == 0 && r.letGoLost(k, op.Input[0]>>8, openAt, op.Complete) || r.freedReads[i]
}

// within reports whether any of ts, in order, falls in [from, to].
func within(ts []core.Tick, from, to core.Tick) bool {
	i, _ := slices.BinarySearch(ts, from)
	return i < len(ts) && ts[i] <= to
}

// orphansKept checks that no file a process of a running daemon holds, not closing, is freed while
// the mount counts its handle under the mount's session. It counts the orphans freed.
func (r *fsRun) orphansKept() error {
	if r.current() == nil {
		return nil
	}
	clear(r.inodes)
	if err := r.each(func(k *meta.Key, v []byte) error {
		switch k.Tag {
		case meta.InodeAttr:
			r.inodes[k.Inode] = true
		case meta.SlotOrphan:
			r.orphaned[k.ID] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for ino := range r.orphaned {
		if !r.inodes[ino] {
			delete(r.orphaned, ino)
			r.frees++
		}
	}
	for _, d := range r.ds {
		if d == nil || !d.n.Up() || d.g.m == nil {
			continue
		}
		m := d.g.m
		for _, pr := range d.procs {
			if !pr.open || pr.closing || pr.ino == 0 || r.inodes[pr.ino] {
				continue
			}
			if h := m.handles[pr.p.Fh()]; h != nil && h.session == m.cfg.Session && h.session == d.live {
				return r.inodeErrorf(pr.ino, "at %d inode %#x was freed while daemon %d's client %d has it open", r.s.Time(), pr.ino, d.k, pr.client)
			}
		}
	}
	return nil
}

// The export check runs at the end of every run: a shard sum moved off its slots' counters after
// seed 0's run fails it.
func TestAShardSumOffItsCountersFailsTheRun(t *testing.T) {
	r := newFSRun(t, 0, plants{})
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	sum, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Tag: meta.SlotSum})
	if err != nil {
		t.Fatal(err)
	}
	var res meta.Result
	if err := r.current().State().Apply(&meta.Txn{Ops: []meta.Op{meta.Update(sum, 0, meta.Add, 1)}}, &res); err != nil {
		t.Fatal(err)
	}
	r.inv.Only(invExportCheck)
	if err := r.inv.Check(); err == nil || !strings.Contains(err.Error(), "sums") {
		t.Fatalf("a shard sum one byte off its counters: %v", err)
	}
}

// plantBudget is the seeds one test's plant scans may run past their first: the mount test spent it
// in 564 s on a hosted runner, so a change hiding every plant fails the package inside the gate's
// 30 minutes. That worst case is the sum over the package's plant tests: one more of them means
// measuring the package, plants off, in the gate's shape against its 1,800 s again.
const plantBudget = 200

// breaks reports whether err, a run's, is a failure of invariant inv, and err.
func breaks(err error, inv string) (bool, error) {
	return err != nil && strings.Contains(err.Error(), inv), err
}

// runFound runs each of a run's found seeds, which must keep its invariants.
func runFound(t *testing.T, seeds []uint64, run func(seed uint64) *fsRun) {
	for _, seed := range seeds {
		if err := run(seed).run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// kernelSeed sets the kernel's draw apart from the run's own.
const kernelSeed = 0x6b65726e656c

// drawKernel is the kernel a run's mounts play: a supported release, or in a sweep's range an
// older one a third of the time; and a quarter of the time the adversary's source.
func drawKernel(seed uint64) (sim.Kernel, *core.Rand) {
	r := core.NewRand(seed ^ kernelSeed)
	k := sim.Supported[r.Below(uint64(len(sim.Supported)))]
	if old := r.Below(uint64(3 * len(sim.Older))); seeds.Swept() && old < uint64(len(sim.Older)) {
		k = sim.Older[old]
	}
	if r.Chance(1, 4) {
		return k, r.Fork()
	}
	return k, nil
}

// A failure a sweep finds replays on the kernel it ran: the replay command a failing seed logs
// (seeds.Replay) draws the same kernel and adversary as the sweep's run of that seed did.
func TestASweptSeedReplaysOnItsKernel(t *testing.T) {
	first, one := flag.Lookup("seeds.first").Value.String(), flag.Lookup("seed").Value.String()
	defer func() {
		_ = flag.Set("seeds.first", first)
		_ = flag.Set("seed", one)
	}()
	for seed := uint64(900); seed < 1000; seed++ {
		_ = flag.Set("seed", "-1")
		_ = flag.Set("seeds.first", "900")
		swept, sweptAdv := drawKernel(seed)
		line := seeds.Replay(t, seed)
		_ = flag.Set("seeds.first", "-1")
		args := strings.Fields(line)
		for i, a := range args {
			if name, value, ok := strings.Cut(strings.TrimPrefix(a, "-"), "="); ok && a[0] == '-' {
				_ = flag.Set(name, value)
			} else if a == "-seed" {
				_ = flag.Set("seed", args[i+1])
			}
		}
		replayed, replayedAdv := drawKernel(seed)
		if swept != replayed || (sweptAdv == nil) != (replayedAdv == nil) {
			t.Fatalf("seed %d ran on %s (adversary %t) in a sweep's range, and its replay %q runs %s (adversary %t)",
				seed, swept.Name, sweptAdv != nil, line, replayed.Name, replayedAdv != nil)
		}
	}
}

// A process's last call that the run ended on is checked with the faults that excuse it, as one it
// stepped past is (issue #221): a writer on node 0 writes 11168 bytes and closes; a process on node
// 1 opens the file; the setup unlinks its name while the replicas fence node 1's session, which its
// daemon has not taken, so the owner frees the file; the process's mapped read finds page 1 cached
// and its READ of page 2 fails, so it returns the 520 bytes to 8192; the run ends before the process
// calls again. Close-to-open holds: the free cut the read short.
func TestARunEndingOnAReadItsFilesFreeCutShortKeepsCloseToOpen(t *testing.T) {
	r := newFSRun(t, 0, plants{})
	writer, reader := r.ds[0].procs[0], r.ds[1].procs[0]
	const ino = 0x47
	var b []byte
	call := func(pr *runProc, at core.Tick, in, out [sim.OpWords]uint64) {
		var e [sim.EventBytes]byte
		sim.PutEvent(&e, false, pr.client, uint64(at), at, in)
		b = append(b, e[:]...)
		sim.PutEvent(&e, true, pr.client, uint64(at), at+10, out)
		b = append(b, e[:]...)
	}
	call(writer, 10, [sim.OpWords]uint64{sim.FileOpen}, [sim.OpWords]uint64{0, ino})
	call(writer, 20, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 11168, 20 << 32}, [sim.OpWords]uint64{0, 11168})
	call(writer, 30, [sim.OpWords]uint64{sim.FileClose | ino<<8}, [sim.OpWords]uint64{0})
	call(reader, 50, [sim.OpWords]uint64{sim.FileOpen}, [sim.OpWords]uint64{0, ino})
	r.untaken[reader.d.k] = [][2]core.Tick{{100, 0}}
	r.gaps["a"] = [][2]core.Tick{{100, 0}}
	call(reader, 200, [sim.OpWords]uint64{sim.FileMapRead | ino<<8, 7672, 2272}, [sim.OpWords]uint64{0, 520, 20, 8192})
	h, err := sim.ReadHistory(b)
	if err != nil {
		t.Fatal(err)
	}
	r.hist = h
	reader.open, reader.ino, reader.name, reader.openAt, reader.op = true, ino, "a", 50, len(h.Ops())-1
	r.inv.Only(invCloseToOpen)
	if err := r.inv.Check(); err != nil {
		t.Fatalf("a read the free of its file cut short, the run's last: %v", err)
	}
}

// A process reads what its node wrote past the size, and the read ends at the size with no error: the run fails, also when
// its session's fence, which the daemon has yet to take, let the owner free the file.
func TestAReadOfAFreedFileThatEndsBeforeItsNodesWriteFailsTheRun(t *testing.T) {
	for _, fenced := range []bool{false, true} {
		r := newFSRun(t, 0, plants{})
		pr := r.ds[0].procs[0]
		const ino = 0x47
		var b []byte
		call := func(at core.Tick, in, out [sim.OpWords]uint64) {
			var e [sim.EventBytes]byte
			sim.PutEvent(&e, false, pr.client, uint64(at), at, in)
			b = append(b, e[:]...)
			sim.PutEvent(&e, true, pr.client, uint64(at), at+10, out)
			b = append(b, e[:]...)
		}
		call(10, [sim.OpWords]uint64{sim.FileOpen}, [sim.OpWords]uint64{0, ino})
		call(30, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 4592, 20 << 32}, [sim.OpWords]uint64{0, 4592})
		call(200, [sim.OpWords]uint64{sim.FileRead | ino<<8, 704, 4032}, [sim.OpWords]uint64{0, 3392, 20, 3392})
		if fenced {
			r.untaken[pr.d.k] = [][2]core.Tick{{100, 0}}
		}
		r.gaps["a"] = [][2]core.Tick{{100, 0}}
		h, err := sim.ReadHistory(b)
		if err != nil {
			t.Fatal(err)
		}
		r.hist = h
		pr.open, pr.ino, pr.name, pr.openAt, pr.op = true, ino, "a", 10, len(h.Ops())-1
		r.inv.Only(invOwnWrites)
		if err := r.inv.Check(); err == nil {
			t.Errorf("fenced %v: the check passes a read that ends before its node's write", fenced)
		}
	}
}

// A mount whose setup never ends after a late restart, whose processes so make no call, fails the
// mounts' run.
func TestAMountNeverReadyFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, 0, seeds.For(20, 59), func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{})
		r.unready = true
		r.inv.Only(invLive)
		return breaks(r.run(), "the setup of the mount of node")
	}) {
		t.Fatal("no seed failed on a mount never ready")
	}
}

const invHeldStored = "the size and ctime a node holds for a file are ones its owner stored together"

// storedPair is a file's size and the ctime stored with it.
type storedPair struct {
	ino, size uint64
	ctime     int64
}

// note takes what a Txn left of a file from rec, a replica's record.
func (r *fsRun) note(rec *trace.Record) {
	if f := &rec.Fields; trace.PurgeStep(f[1]) == trace.PurgeSize {
		r.stored[storedPair{f[0], f[2], int64(f[4])}] = true
	}
}

// heldStored notes a file whose size and ctime, as daemon d holds them, no Txn stored together. A drain
// cuts d's writes by the ctime they were sent under, which says whether d had taken the truncate only if the
// size it held with it is the one the file had then.
func (r *fsRun) heldStored(d *daemon) {
	if d.g.m == nil || r.unheld != nil {
		return
	}
	for _, ino := range slices.Sorted(maps.Keys(d.g.m.nodes)) {
		if a := &d.g.m.nodes[ino].attr; a.Mode&meta.ModeType == meta.ModeFile && !r.stored[storedPair{ino, a.Size, a.Ctime}] {
			r.unheld = r.inodeErrorf(ino, "daemon %d holds size %d and ctime %d of inode %#x at %d, which no Txn stored together", d.k, a.Size, a.Ctime, ino, r.s.Time())
			return
		}
	}
}

// A run keeps every purge entry only while nothing waits for one: state in, what a daemon has in hand; state out, whether the
// shard's leader runs its purger from then on.
func TestARunPurgesOnceADaemonSettlesOrCutsAFile(t *testing.T) {
	for _, c := range []struct {
		name string
		op   op
		want bool
	}{
		{"a file grows", op{}, false},
		{"a settle", op{look: look{settling: true}}, true},
		{"a kernel's undoing cuts", op{cuts: true}, true},
	} {
		r := newFSRun(t, 1, plants{})
		d := &daemon{r: r, g: &Mount{m: &Machine{ops: []*op{&c.op}}}}
		d.settles()
		if r.purging != c.want {
			t.Errorf("%s: the run purges %v, want %v", c.name, r.purging, c.want)
		}
	}
}
