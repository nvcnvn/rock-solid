package node

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// wbProc is a process of the mount: it opens a file and either, as the file's one writer, writes
// it whole and past its end in up to 128 KiB writes, or reads it, fsyncing or reading up to three
// times, then closes it, idle up to 2 ms between calls.
type wbProc struct {
	w      *wbRun
	p      *sim.Process
	client uint32
	// op is the index of its last call in the history, -1 before the first.
	op int
	// reader is the read-back's process, which makes no call before it (readBack).
	open, closing, reader bool
	writing               bool
	file                  int
	ino                   uint64
	id                    uint64
	written, size, backAt int64
	// back is where it is in the read-back (wbProc.readNext).
	left, back int
	wake       core.Tick
	// openAt is when it opened the file it holds, and reported when its last fsync or close
	// failed since.
	openAt, reported core.Tick
}

func (pr *wbProc) Ready() bool {
	return pr.w.started && pr.w.s.Time() >= pr.w.idleUntil && (!pr.reader || pr.w.readingBack) && pr.w.errnoErr == nil && !pr.p.Busy() && pr.w.s.Node(pr.w.sr.id).Context().Now >= pr.wake
}

func (pr *wbProc) Next(ctx *core.Context, acts []core.Action) []core.Action {
	h := pr.w.hist
	before := len(h.Ops())
	pr.next()
	if len(h.Ops()) > before {
		pr.op = before
	}
	pr.wake = ctx.Now + core.Tick(pr.w.rng.Below(2000))
	pr.w.drain()
	return acts
}

func (pr *wbProc) next() {
	w, p, rng := pr.w, pr.p, pr.w.rng
	if pr.op >= 0 && !pr.took(w.hist.Ops()[pr.op]) {
		return
	}
	if pr.reader || w.draining && !pr.owing() {
		pr.readNext()
		return
	}
	switch {
	case !pr.open:
		pr.file, pr.open, pr.left, pr.ino, pr.id, pr.openAt, pr.reported = int(rng.Below(wbFiles)), true, int(rng.Range(1, 4)), 0, 0, w.s.Time(), 0
		flags := uint32(0)
		if w.writers[pr.file] == nil && !w.quiet && rng.Chance(1, 2) {
			w.ids++
			w.writers[pr.file], pr.id, pr.written, flags = pr, w.ids, 0, 2
			pr.size = w.sizes[pr.file] + 8*int64(rng.Below(wbGrow/8))
		}
		p.Open(fmt.Sprintf("f%d", pr.file), flags)
	case pr.id != 0 && pr.written < pr.size && (pr.left == 0 || rng.Chance(7, 8)):
		n := min(pr.size-pr.written, 8*int64(rng.Range(1, 16<<10)))
		p.Write(pr.written, wbWords(pr.id, pr.written, int(n)))
		pr.writing = true
	case pr.left > 0:
		pr.left--
		if pr.id != 0 && rng.Chance(1, 2) {
			if pr.written/8%2 == 0 {
				p.Fdatasync()
			} else {
				p.Fsync()
			}
			return
		}
		p.Read(8*int64(rng.Below(uint64(w.sizes[pr.file]+sim.PageSize)/8)), 8*int(rng.Range(1, 8<<10)))
	default:
		p.Close()
		pr.closing = true
	}
}

// took takes the result of op, its last call, and reports whether it goes on: it stops at a
// call that failed unexcused.
func (pr *wbProc) took(op sim.Op) bool {
	w, p := pr.w, pr.p
	kind := op.Input[0] & 0xff
	if p.Errno != 0 && !pr.excused(op, kind) {
		w.errnoErr = fmt.Errorf("client %d's %+v failed with errno %d", pr.client, op, p.Errno)
		return false
	}
	if pr.silent(op, kind) {
		w.errnoErr = fmt.Errorf("client %d's %+v passes over the loss of inode %d's writes at %d, which no fsync reported", pr.client, op, pr.ino, w.droppedAt[pr.ino])
		return false
	}
	stopped := w.hist.StoppedShort(pr.op)
	cut := kind == sim.FileRead && p.Errno == 0 && pr.cut(op, stopped)
	if stopped && !cut {
		w.errnoErr = fmt.Errorf("client %d's %+v stopped at a READ that failed with errno %d", pr.client, op, w.hist.StoppedBy(pr.op))
		return false
	}
	switch {
	case kind == sim.FileOpen && p.Errno == 0:
		pr.ino = op.Output[1]
	case kind == sim.FileOpen:
		pr.open = false
		if pr.id != 0 {
			w.writers[pr.file] = nil
		}
	case kind == sim.FileWrite:
		pr.writing = false
		if p.Errno == 0 {
			pr.written = int64(op.Input[1] + op.Output[1])
			w.sizes[pr.file] = max(w.sizes[pr.file], pr.written)
		} else if p.Errno == int32(fsclient.ENOSPC) {
			w.enospc++
		}
		if p.Errno != 0 && pr.written >= w.sizes[pr.file] {
			pr.size = pr.written
		}
	case cut:
		w.cut = append(w.cut, pr.op)
	case kind == sim.FileFsync && p.Errno != 0:
		pr.reported = w.s.Time()
	case kind == sim.FileClose:
		if pr.id != 0 {
			w.writers[pr.file] = nil
		}
		pr.open, pr.closing = false, false
	}
	if w.quiet && pr.id != 0 && pr.written >= w.sizes[pr.file] {
		pr.size = pr.written
	}
	return true
}

// excused reports whether op of kind may fail as it did: a write ENOSPC while a device refused a
// write through for space, any call EIO once the node took a new session since the handle opened,
// a read EIO of a chunk lost unheard (#226) or whose attribute request the mount failed over a resume (dropsAttrs), a read or fsync EIO beside a loss no fsync reported (lossHeld), and an fsync or close once a flush of its file failed since the handle opened or last failed.
func (pr *wbProc) excused(op sim.Op, kind uint64) bool {
	w, e := pr.w, pr.p.Errno
	if kind == sim.FileWrite && e == int32(fsclient.ENOSPC) && slices.ContainsFunc(w.noSpaceAt, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete }) {
		return true
	}
	if e == int32(fsclient.EIO) && (pr.mayEIO(op) || kind == sim.FileRead && pr.dropsAttrs(op) || (kind == sim.FileRead || kind == sim.FileFsync) && w.lossHeld(pr.ino, op) || kind == sim.FileRead && w.lostUnheard(pr.ino, op.Input[1], op.Input[2])) {
		return true
	}
	since := max(pr.openAt, pr.reported)
	return (kind == sim.FileFsync || kind == sim.FileClose) && (e == int32(fsclient.EIO) || e == int32(fsclient.ENOSPC)) && pr.ino != 0 &&
		slices.ContainsFunc(w.failedAt[pr.ino], func(t core.Tick) bool { return t > since && t <= op.Complete })
}

// cut is cutShort of op, for a loss of its file the mount held or a chunk lost unheard, each of which excuses a
// read's EIO.
func (pr *wbProc) cut(op sim.Op, stopped bool) bool {
	return cutShort(op, pr.mayEIO(op), stopped, func(off, n uint64) bool { return pr.w.lossHeld(pr.ino, op) || pr.w.lostUnheard(pr.ino, off, n) })
}

// cutShort reports whether read op, answered without an error, came back short of a failure the run excuses: any
// once its node took a new session (newSession), or, when the kernel stopped it at a failed READ (stopped), an EIO of
// the bytes it did not read that lost excuses.
func cutShort(op sim.Op, newSession, stopped bool, lost func(off, n uint64) bool) bool {
	off, n, got := op.Input[1], op.Input[2], op.Output[1]
	return got < n && (newSession || stopped && lost(off+got, n-got))
}

// lostUnheard reports whether a read of n bytes at off in inode ino touches a chunk lost unheard, #226, or one left only
// under a write peering took back (underTakenBack): each stays unfound until an operator gives it up, as the run's quiet time does,
// so the read-back after it excuses none of the second kind.
func (w *wbRun) lostUnheard(ino, off, n uint64) bool {
	var kept []chunkstore.ChunkVersion
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Replica() != nil {
				for pg := range w.pgs {
					kept = d.Replica().UnfoundKept(core.PGID{Pool: runPool, Index: pg}, kept)
				}
			}
		}
	}
	for _, k := range kept {
		if uint64(k.Chunk.Inode) == ino && uint64(k.Chunk.Index) >= off/core.ChunkSize && uint64(k.Chunk.Index) <= (off+max(n, 1)-1)/core.ChunkSize &&
			(lostUnheard(k, len(w.wiped) > 0, w.whole(k.Chunk), w.acked) || !w.readingBack && underTakenBack(k, len(w.wiped) > 0, w.heldCopies(k.Chunk), w.acked)) {
			return true
		}
	}
	return false
}

// whole is the newest version of chunk c each store's disk holds whole.
func (r *nodesRun) whole(c core.ChunkID) []uint64 {
	var vs []uint64
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Store() != nil {
				vs = append(vs, d.Store().Whole(runPool, c))
			}
		}
	}
	return vs
}

// lostUnheard reports whether k, a chunk a primary's decision left unfound at the version it kept, is #226's: a wipe
// destroyed every copy of the kept version, as no disk holds it or a later one whole, and no write of the chunk was
// answered OK with it or a later version, which would make the loss an acknowledged write's. A primary that activated
// the version served it, so a reader may have seen it, and peering can't tell, so the chunk stays unfound until an
// operator gives it up (docs/design/epochs.md).
func lostUnheard(k chunkstore.ChunkVersion, wiped bool, whole []uint64, acked map[chunkstore.ChunkVersion]bool) bool {
	for a := range acked {
		if a.Chunk == k.Chunk && a.Version >= k.Version {
			return false
		}
	}
	return wiped && !slices.ContainsFunc(whole, func(v uint64) bool { return v >= k.Version })
}

// heldCopy is a disk's copy of a chunk: its newest whole version, and the version the disk lists it for, 0 for none.
type heldCopy struct{ whole, listed uint64 }

// heldCopies is the copies of chunk c on the stores' disks.
func (r *nodesRun) heldCopies(c core.ChunkID) []heldCopy {
	var hs []heldCopy
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Store() != nil && d.Store().Index() != nil {
				h := heldCopy{whole: d.Store().Whole(runPool, c)}
				if ch, _ := d.Store().Index().Chunk(runPool, c); ch.ListedIn != 0 {
					h.listed = ch.Listed
				}
				hs = append(hs, h)
			}
		}
	}
	return hs
}

// underTakenBack reports whether k, a chunk a primary's decision left unfound at the version it kept, lies only under
// writes that decision took back: a wipe destroyed each clean copy of the kept version before the disks that logged a
// later write over it, and so were listed for it, were refilled. No disk can serve the kept version, but no
// acknowledged write is lost: none is above the kept version, such a disk holds each one's bytes, and an operator's give-up keeps its copy. A disk that holds
// the kept version, or a later one it is not listed for, is a source the primary should have found.
func underTakenBack(k chunkstore.ChunkVersion, wiped bool, copies []heldCopy, acked map[chunkstore.ChunkVersion]bool) bool {
	held := uint64(0)
	for _, h := range copies {
		if h.whole == k.Version || h.whole > k.Version && h.listed != k.Version {
			return false
		}
		held = max(held, h.whole)
	}
	for a := range acked {
		if a.Chunk == k.Chunk && a.Version > k.Version {
			return false
		}
	}
	return wiped && held > k.Version
}

// wbGrow is the most a writer grows its file past the size it found.
const wbGrow = 4 << 20

// wbWords is n bytes at off as handle id writes them for sim.CloseToOpen.
func wbWords(id uint64, off int64, n int) []byte {
	b := make([]byte, n)
	for i := 0; i+8 <= n; i += 8 {
		binary.LittleEndian.PutUint64(b[i:], id<<32|uint64(off+int64(i))/8)
	}
	return b
}
