package fsclient

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invTruncCut = "an extension never exposes a byte a truncate cut off, nor loses one written under it"

// truncGhost is what the truncate run knows of its files beyond the history: per inode, the size
// the current state last held, whether a purge entry was pending, and the truncates the state
// applied; each write by its ID, and each inode's writes.
type truncGhost struct {
	err error
	// facts are what err names, for the steps of the run's tape it slices to.
	facts   sim.Facts
	size    map[uint64]uint64
	start   map[uint64]uint64
	pending map[uint64]bool
	cuts    map[uint64][]cut
	// explained are the truncates, by history index, that each explain a cut taken.
	explained map[int]bool
	writes    map[uint64]*ghostWrite
	byIno     map[uint64][]*ghostWrite
	// inos are the inodes a process or a name held that the current state still has: a call of a
	// crashed node's may still cut one that none holds now.
	inos []uint64
	// slow is the first purge from settleFrom that ended past purgeWait after its last cut.
	slow error
	// turns is, by file and daemon, the time drains have waited their turn.
	turns map[uint64]*[maxClients]turn
	// truncates counts the cuts seen, words the words of reads checked against them, and settles the
	// settles, which cut nothing, and clears the punches the daemons sent; settle is each file's last.
	truncates, words, settles, clears int
	settle                            map[uint64]cut
	// attr is each file's attributes in the current state, and changed when they last changed.
	attr    map[uint64]meta.Attr
	changed map[uint64]core.Tick
}

// cut is a purge entry from size the current state took at at, for the truncate called at asked,
// its purge seen ended at purged, 0 until.
type cut struct {
	at, asked, purged core.Tick
	size              uint64
	// ctime is the file's then, and took when each daemon first held attributes of it or later, 0 until then.
	ctime int64
	took  [maxClients]core.Tick
}

// turn is the time drains of a file waited in one daemon for a WRITE or another request that held the
// file before them: from is when one that still waits came, 0 for none, and sum the waits that ended since the
// file's last cut.
type turn struct{ from, sum core.Tick }

// noteTurns notes the drains of d that wait their turn.
func (d *daemon) noteTurns() {
	g, now := &d.r.tg, d.r.s.Time()
	for ino, on := range g.pending {
		if s, ok := g.settle[ino]; !on && (!ok || s.purged != 0) {
			continue
		}
		waits := slices.ContainsFunc(d.g.m.ops, func(o *op) bool {
			return o.req.Opcode == opDrain && o.req.NodeID == ino && o.step == 0
		})
		if g.turns[ino] == nil {
			g.turns[ino] = &[maxClients]turn{}
		}
		switch t := &g.turns[ino][d.k]; {
		case waits && t.from == 0:
			t.from = now
		case !waits && t.from != 0:
			t.sum, t.from = t.sum+now-t.from, 0
		}
	}
}

// waited is how long the drains of ino's last cut waited their turn in the daemon where they waited
// longest, at most purgeWait. The requests ahead of a drain, each of a few round trips, are as many as the
// processes writing past the file's end there, which no bound of the purge's own steps covers.
func (g *truncGhost) waited(ino uint64) core.Tick {
	var most core.Tick
	if ts := g.turns[ino]; ts != nil {
		for _, t := range ts {
			most = max(most, t.sum)
		}
	}
	return min(most, purgeWait)
}

// noteTaken notes, for each file a process of d's holds, the cuts whose ctime the attributes d's machine
// holds have reached. That a drain ended does not tell: one whose read failed took nothing.
func (d *daemon) noteTaken() {
	for _, pr := range d.procs {
		n := d.g.m.nodes[pr.ino]
		if n == nil {
			continue
		}
		cs := d.r.tg.cuts[pr.ino]
		for i := range cs {
			if c := &cs[i]; c.took[d.k] == 0 && n.attr.Ctime >= c.ctime {
				c.took[d.k] = d.r.s.Time()
			}
		}
	}
}

// ghostWrite is a write of the truncate run: its history operation, its bytes, the call and
// completion of the last truncate its process made before it, and when an fsync or close of its
// handle that returned after it did, 0 until one did, or it itself did if it syncs. A write an fsync, a close
// or a write that syncs failed after is lost for
// good, as with errseq_t a later one returning 0 covers only the writes since, unless it failed
// ENOSPC and no flush a device refused since the write overlaps it: that fsync or close flushed it.
type ghostWrite struct {
	op, daemon    int
	ino           uint64
	off, end      uint64
	called, under core.Tick
	synced        core.Tick
	lost          bool
	// torn says that its daemon died before it returned, and that what the daemon had buffered of it may be lost.
	torn bool
	// direct says that it went out as several WRITEs at once, each committed by itself.
	direct bool
	// died is when its daemon crashed, 0 until then, and size the largest its file had from its call
	// to that, or as a Txn the daemon had sent committed it later: no client committed its bytes past it.
	died core.Tick
	size uint64
}

// lateLand is how long past a crash a chunk write the daemon had sent may still land.
const lateLand = core.Tick(20_000)

// look reads the attributes of ino, if s holds it, and its purge entry if there is one.
func (r *fsRun) look(s *meta.Shard, ino uint64) (a meta.Attr, p meta.Purge, pending, ok bool) {
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	ok = s.Scan(k, append(k, 0), 1, &r.scan) == nil && len(r.scan.KVs) == 1 && meta.DecodeAttr(r.scan.KVs[0].Value, &a) == nil
	k, _ = meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	if s.Scan(k, append(k, 0), 1, &r.scan) == nil && len(r.scan.KVs) == 1 {
		p, err := meta.DecodePurge(r.scan.KVs[0].Value)
		return a, p, err == nil, ok
	}
	return a, p, false, ok
}

// watch adds ino, if not 0, to the inodes observe looks at.
func (g *truncGhost) watch(ino uint64) {
	if ino != 0 && !slices.Contains(g.inos, ino) {
		g.inos = append(g.inos, ino)
	}
}

// observe notes, for each file a process or a name held that still exists, each cut the current state took: a
// purge entry that appeared, or whose start moved down, as a truncate's does, whether or not the
// size went down, since a truncate also cuts the bytes its node wrote but had not committed; and
// the end of its purge. Each cut takes a truncate of the file to its start called by then that took
// no other, and none left fails the run, since the checks below excuse what a cut zeroes. It checks each larger size: after a cut, only a write or truncate that
// had not returned before it may grow the file past the cut, and not past a purge still pending.
func (r *fsRun) observe() {
	s := r.current()
	if s == nil {
		return
	}
	g, now := &r.tg, r.s.Time()
	for _, f := range r.files {
		g.watch(f.ino)
	}
	for _, d := range r.ds {
		for _, pr := range d.procs {
			g.watch(pr.ino)
		}
	}
	live := g.inos[:0]
	for _, ino := range g.inos {
		a, p, pending, ok := r.look(s, ino)
		if !ok {
			continue
		}
		live = append(live, ino)
		if g.attr[ino] != a {
			g.attr[ino], g.changed[ino] = a, now
		}
		was, seen := g.size[ino]
		start, had := g.start[ino], g.pending[ino]
		g.size[ino], g.start[ino] = a.Size, p.Start
		if a.Size > was {
			r.covers(ino, a.Size)
		}
		if pending && a.Size > p.Start && g.err == nil {
			g.err = r.inodeErrorf(ino, "inode %#x's size %d at %d passes its pending purge from %d", ino, a.Size, now, p.Start)
		}
		last, settled := g.settle[ino]
		switch settles := pending && p.Settles; {
		case settles && (!settled || last.purged != 0):
			g.settles++
			g.settle[ino] = cut{at: now, size: p.Start}
			delete(g.turns, ino)
		case !settles && settled && last.purged == 0:
			last.purged = now
			g.settle[ino] = last
			g.late(r, ino, last)
		}
		pending = pending && !p.Settles
		g.pending[ino] = pending
		cs := g.cuts[ino]
		if pending && (!had || p.Start < start) {
			asked := now
			if i := r.unexplained(ino, p.Start, now); i >= 0 {
				g.explained[i], asked = true, r.hist.Ops()[i].Invoke
			} else if g.err == nil {
				g.err = r.inodeErrorf(ino, "inode %#x took a purge from %d at %d that no truncate to %d called by then and explaining no other cut asks for", ino, p.Start, now, p.Start)
			}
			g.truncates++
			cs = append(cs, cut{at: now, asked: asked, size: p.Start, ctime: a.Ctime})
			g.cuts[ino] = cs
			delete(g.turns, ino)
		}
		if seen && a.Size > was && len(cs) > 0 && g.err == nil {
			if c, bound := cs[len(cs)-1], r.grown(ino, cs[len(cs)-1]); a.Size > bound {
				g.facts = r.grewPast(ino, a.Size, c)
				g.err = r.sliced(g.facts, r.inodeErrorf(ino, "inode %#x grew from %d to %d at %d, past the %d its cut from %d at %d and the writes and truncates since reach",
					ino, was, a.Size, now, bound, c.size, c.at))
			}
		}
		for j := range cs {
			if !pending && cs[j].purged == 0 {
				cs[j].purged = now
			}
		}
		if n := len(cs); n > 0 && cs[n-1].purged == now {
			g.late(r, ino, cs[n-1])
		}
	}
	g.inos = live
}

// late notes c, a purge of ino that just ended, if it is the first from settleFrom past purgeWait, less
// the time its drains waited their turn.
func (g *truncGhost) late(r *fsRun, ino uint64, c cut) {
	if c.at >= settleFrom && c.purged-c.at-g.waited(ino) > purgeWait && g.slow == nil {
		g.slow = r.inodeErrorf(ino, "inode %#x's purge from %d, put at %d, ended at %d", ino, c.size, c.at, c.purged)
	}
}

// grewPast is what a growth of ino to size past cut c names: the sizes; the daemons of the writes
// called before c that ended at size; and from the first of those writes, or the call of the
// truncate c is for if that was earlier, to now.
func (r *fsRun) grewPast(ino, size uint64, c cut) sim.Facts {
	f := sim.Facts{Inode: ino, Sizes: []uint64{size, c.size}, From: c.at, To: r.s.Time()}
	for _, w := range r.tg.byIno[ino] {
		if at := r.hist.Ops()[w.op].Invoke; w.end == size && at <= c.at {
			f.From = min(f.From, at)
			if !slices.Contains(f.Nodes, w.daemon) {
				f.Nodes = append(f.Nodes, w.daemon)
			}
		}
	}
	f.From = min(f.From, c.asked)
	return f
}

// unexplained is the history index of the last truncate of ino to size called by tick by that
// explains no cut yet, or -1: in flight, returned or lost to a crash, its Txn takes at most one cut.
func (r *fsRun) unexplained(ino, size uint64, by core.Tick) int {
	last := -1
	for i, op := range r.hist.Ops() {
		if op.Input[0] == sim.FileTruncate|ino<<8 && op.Input[1] == size && op.Invoke <= by && !r.tg.explained[i] {
			last = i
		}
	}
	return last
}

// sliced is err followed by the steps of the run's tape that f names.
func (r *fsRun) sliced(f sim.Facts, err error) error {
	b := []byte(err.Error())
	b = append(b, "\nthe steps it names:"...)
	if len(f.Nodes) == 0 {
		b = fmt.Appendf(b, " (no write ended at %d)", f.Sizes[0])
	}
	steps := r.tape.Slice(f)
	if len(steps) == 0 {
		b = append(b, " (no recorded step matches)"...)
	}
	for i, st := range steps {
		b = fmt.Appendf(b, "\n  %d. at %d: %s", i+1, st.At, st.What)
	}
	return errors.New(string(b))
}

// grown is the most a file may hold after cut c: its size, or the end of a write or the size of a
// truncate of the file that had not returned when c was taken.
func (r *fsRun) grown(ino uint64, c cut) uint64 {
	bound := c.size
	for _, op := range r.hist.Ops() {
		if op.Input[0]>>8 != ino || op.Done && op.Complete <= c.at {
			continue
		}
		switch op.Input[0] & 0xff {
		case sim.FileWrite:
			bound = max(bound, op.Input[1]+op.Input[2])
		case sim.FileTruncate:
			bound = max(bound, op.Input[1])
		}
	}
	return bound
}

// truncNext is the truncate run's next call of pr: on a file no other process of its daemon has
// open, writes of fresh IDs, at times past the size and one time in 16 in a later chunk, truncates
// to a smaller or larger size, fsyncs and reads, a few calls an open.
func (pr *runProc) truncNext() {
	r, p, rng := pr.d.r, pr.p, pr.d.r.rng
	if ops := r.hist.Ops(); pr.op < len(ops) && ops[pr.op].Client == pr.client && ops[pr.op].Done {
		op := ops[pr.op]
		ok := op.Output[0] == 0
		switch op.Input[0] & 0xff {
		case sim.FileRead:
			if ok {
				r.checkRead(pr, op.Input[1])
			}
		case sim.FileFsync, sim.FileClose, sim.FileWrite:
			write := op.Input[0]&0xff == sim.FileWrite
			if write && !sim.Syncs(op) {
				break
			}
			for _, w := range r.tg.byIno[op.Input[0]>>8] {
				if write && ok && w.op != pr.op {
					continue
				}
				if wo := r.hist.Ops()[w.op]; w.synced == 0 && !w.lost && wo.Client == pr.client && wo.Done && wo.Output[0] == 0 && wo.Output[1] == wo.Input[2] && wo.Invoke >= pr.openAt {
					if ok || op.Output[0] == uint64(ENOSPC) && !w.torn && !r.refusedUnder(pr.d.k, w.ino, w.off, w.end, wo.Invoke, op.Complete) {
						w.synced = op.Complete
						if ok {
							r.checkSynced(w)
						}
					} else {
						w.lost = true
					}
				}
			}
		case sim.FileTruncate:
			if ok {
				pr.truncCalled, pr.truncAt = op.Invoke, op.Complete
			}
		case sim.FileOpen:
			if op.Input[1]&oTrunc != 0 {
				panic("the truncate run opened with O_TRUNC, a truncate its history does not record, so observe would fail its cut")
			}
		}
	}
	switch {
	case !pr.open:
		i := int(rng.Below(2))
		if r.files[i].ino == 0 || slices.ContainsFunc(pr.d.procs, func(q *runProc) bool { return q.open && q.file == i }) {
			return
		}
		pr.file, pr.open, pr.left, pr.id, pr.edge = i, true, int(rng.Range(2, 8)), 1, 0
		pr.name, pr.openAt, pr.linger, pr.truncCalled, pr.truncAt = r.files[i].name, r.s.Time(), 0, 0, 0
		p.Open(pr.name, 2)
	case pr.left == 0:
		pr.close()
	default:
		pr.left--
		size := r.sizes[pr.ino]
		switch k := rng.Below(8); {
		case k < 3 || pr.edge != 0:
			off := 8 * int64(rng.Below(uint64(size+2*sim.PageSize)/8))
			if rng.Chance(1, 16) {
				off = int64(rng.Range(1, 3))*core.ChunkSize - 8*int64(rng.Below(sim.PageSize/8))
			}
			n := 8 * int64(rng.Range(1, 1024))
			if r.edges {
				if off = pr.edge; off == 0 {
					pr.edge = int64(rng.Range(1, 3)) * core.ChunkSize
					off = pr.edge - n
				} else if rng.Chance(1, 4) {
					off -= n
				} else if pr.edge < 4*core.ChunkSize && rng.Chance(1, 2) {
					pr.edge += core.ChunkSize
					off = pr.edge - n
				} else {
					pr.edge = 0
				}
			}
			r.ids++
			w := &ghostWrite{op: len(r.hist.Ops()), daemon: pr.d.k, ino: pr.ino, off: uint64(off), end: uint64(off + n), called: pr.truncCalled, under: pr.truncAt, size: r.tg.size[pr.ino]}
			r.tg.writes[r.ids] = w
			r.tg.byIno[pr.ino] = append(r.tg.byIno[pr.ino], w)
			r.tape.Record(pr.ino, uint64(off+n), pr.d.k, "client %d on daemon %d: write %d bytes at %d of %s (inode %#x)", pr.client, pr.d.k, n, off, pr.name, pr.ino)
			if w.direct = r.ids%2 == 1 && !r.zeroOwed && (!r.edges || rng.Chance(1, 8)); w.direct {
				p.WriteSynced(off, words(r.ids, off, int(n)), sim.PageSize)
			} else {
				p.Write(off, words(r.ids, off, int(n)))
			}
			r.sizes[pr.ino] = max(size, off+n)
		case k == 3 && r.recreates && rng.Chance(1, 2):
			r.tape.Record(pr.ino, 0, pr.d.k, "client %d on daemon %d: create %s (inode %#x) over itself with O_TRUNC", pr.client, pr.d.k, pr.name, pr.ino)
			p.Recreate(pr.name)
		case k == 3:
			to := 8 * int64(rng.Below(uint64(size+sim.PageSize)/8))
			r.tape.Record(pr.ino, uint64(to), pr.d.k, "client %d on daemon %d: truncate %s (inode %#x) to %d", pr.client, pr.d.k, pr.name, pr.ino, to)
			p.Truncate(to)
		case k == 4:
			syncEither(p, r.sizes[pr.ino])
		default:
			p.Read(8*int64(rng.Below(uint64(size+sim.PageSize)/8)), 8*int(rng.Range(1, 1024)))
		}
	}
}

// refusedUnder is whether a device refused, between since and until, a flush of daemon k's that
// overlaps bytes off to end of inode ino.
func (r *fsRun) refusedUnder(k int, ino, off, end uint64, since, until core.Tick) bool {
	for i, at := range r.refusedAt[k][ino] {
		if rg := r.refusedRange[k][ino][i]; at >= since && at <= until && rg[0] < end && off < rg[1] {
			return true
		}
	}
	return false
}

// covers notes that inode ino grew to size. That commits the bytes below it of every write but those
// of a crashed daemon, unless the Txn may be its own or that of one that crashed before it, landing late:
// size is the end of a write of theirs, or of a WRITE the kernel split one into, at a page's end or,
// direct, whole pages from its start, or that of a truncate that never returned.
func (r *fsRun) covers(ino, size uint64) {
	cut := slices.ContainsFunc(r.hist.Ops(), func(op sim.Op) bool {
		return op.Input[0] == sim.FileTruncate|ino<<8 && op.Input[1] == size && !op.Done
	})
	ws := r.tg.byIno[ino]
	for _, w := range ws {
		if w.died == 0 || cut || slices.ContainsFunc(ws, func(x *ghostWrite) bool {
			return x.died != 0 && x.died <= w.died && (size == x.end || x.off < size && size < x.end && (size%sim.PageSize == 0 || (size-x.off)%sim.PageSize == 0))
		}) {
			w.size = max(w.size, size)
		}
	}
}

// died notes that daemon k crashed at at.
func (g *truncGhost) died(k int, at core.Tick) {
	for _, w := range g.writes {
		if w.daemon == k && w.died == 0 {
			w.died = at
		}
	}
}

// stale reports whether no read called at called may show byte o of w: its daemon crashed before
// that, as a read under way then may have read it first, with the byte past the size, and no write or
// truncate that reaches past it may have looked at its gap before the byte landed. One called by
// lateLand past the crash may have, unless it was committed before w's call, or its own daemon
// crashed no later than w's. Nor is it stale under a later write that failed, whose range is no
// gap, until #409: what the disk held there shows once the size covers it, as one WRITE of a direct call
// has it do over another that failed or is still out.
func (r *fsRun) stale(w *ghostWrite, o uint64, called core.Tick) bool {
	if w.died == 0 || called <= w.died || o < w.size {
		return false
	}
	ops := r.hist.Ops()
	from, until := ops[w.op].Invoke, w.died+lateLand
	if slices.ContainsFunc(r.tg.byIno[w.ino], func(x *ghostWrite) bool {
		return x.off <= o && o < x.end && ops[x.op].Invoke > from && (x.lost || x.direct && !(ops[x.op].Done && ops[x.op].Output[0] == 0) || r.refusedUnder(x.daemon, x.ino, x.off, x.end, ops[x.op].Invoke, r.s.Time()))
	}) {
		return false
	}
	if slices.ContainsFunc(r.tg.byIno[w.ino], func(x *ghostWrite) bool {
		return x.end > o && ops[x.op].Invoke <= until && (x.synced == 0 || x.synced > from) && (x.died == 0 || x.died > w.died)
	}) {
		return false
	}
	return !slices.ContainsFunc(ops, func(op sim.Op) bool {
		return op.Input[0] == sim.FileTruncate|w.ino<<8 && op.Input[1] > o && op.Invoke <= until && !(op.Done && op.Complete < from)
	})
}

// checkRead checks what pr's read at off returned: no word a crashed client left past the size
// (stale), and, in a handle opened after the cuts it is checked against, no word another node's write wrote before a cut lies at or past the cut's size, and no
// word an fsync or close of a write's handle covered before the open is zero or short of what the
// read asked for, unless a cut at or below it came while the write was in flight, its call's tick
// included, or before the writer's node took it, by a truncate of its own process or the end of
// its purge; a read that stopped short at a failed READ is checked only on what it returned.
func (r *fsRun) checkRead(pr *runProc, off uint64) {
	if r.tg.err != nil {
		return
	}
	data, ino, cs := pr.p.Data, pr.ino, r.tg.cuts[pr.ino]
	for i := 0; i+8 <= len(data); i += 8 {
		o := off + uint64(i)
		v := binary.LittleEndian.Uint64(data[i:])
		r.tg.words++
		if v == 0 {
			continue
		}
		w := r.tg.writes[v>>32]
		if w == nil || v&(1<<32-1) != o/8 {
			r.tg.err = r.inodeErrorf(ino, "client %d read word %#x at %d of inode %#x, which no write put there", pr.client, v, o, ino)
			return
		}
		wo := r.hist.Ops()[w.op]
		if !(r.kept && w.daemon == pr.d.k) && r.stale(w, o, r.hist.Ops()[pr.op].Invoke) { // An adopted mount's kernel keeps the pages.
			r.tg.err = r.inodeErrorf(ino, "client %d read at %d of inode %#x the word of write %d, whose daemon crashed at %d with the size at most %d", pr.client, o, ino, v>>32, w.died, w.size)
			return
		}
		for _, c := range cs {
			if w.daemon != pr.d.k && c.size <= o && wo.Done && wo.Complete < c.at && c.at < pr.openAt {
				r.tg.err = r.inodeErrorf(ino, "client %d read at %d of inode %#x the word of write %d, which returned at %d before the cut to %d at %d", pr.client, o, ino, v>>32, wo.Complete, c.size, c.at)
				return
			}
		}
	}
	asked := off + r.hist.Ops()[pr.op].Input[2]
	if r.hist.StoppedShort(pr.op) {
		asked = 0
	}
	for _, w := range r.tg.byIno[ino] {
		if w.synced == 0 || w.synced >= pr.openAt {
			continue
		}
		for o := max(w.off, off); o < min(w.end, off+uint64(len(data))); o += 8 {
			if !bytes.Equal(data[o-off:o-off+8], make([]byte, 8)) {
				continue
			}
			if !r.mayCut(w, o, cs) {
				r.tg.err = r.inodeErrorf(ino, "client %d read zero at %d of inode %#x, which write %d covered, synced at %d before the open at %d", pr.client, o, ino, w.op, w.synced, pr.openAt)
				return
			}
		}
		for o := max(w.off, off+uint64(len(data))); o < min(w.end, asked); o += 8 {
			if !r.mayCut(w, o, cs) {
				r.tg.err = r.inodeErrorf(ino, "client %d read %d bytes at %d of inode %#x, short of %d, which write %d covered, synced at %d before the open at %d", pr.client, len(data), off, ino, o, w.op, w.synced, pr.openAt)
				return
			}
		}
	}
}

// mayCut reports whether one of cuts may have cut byte o of w: one at or below it that came while
// w was in flight, its call's tick included, or before w's node took it, by a truncate of its own
// process or the end of its purge. Its process's truncate took c if it was c's own, or was called
// after c: one called before and returned after c may have committed before it, unaware of it. Its
// node took c too once it held its attributes (cut.took); a late ask's cut comes after the purge, which
// this does not excuse.
func (r *fsRun) mayCut(w *ghostWrite, o uint64, cuts []cut) bool {
	invoke := r.hist.Ops()[w.op].Invoke
	return slices.ContainsFunc(cuts, func(c cut) bool {
		return c.size <= o && (c.at >= invoke || !(c.purged != 0 && c.purged < invoke || c.took[w.daemon] != 0 && c.took[w.daemon] < invoke || w.under >= c.at && (w.called >= c.at || w.called == c.asked)))
	})
}

// checkSynced checks that the size the current state holds covers w, which an fsync or close just
// returned 0 after, unless a cut may have cut its end: a drain ask that came once the file's purge
// ran must not cut the node's claim on writes acknowledged since.
func (r *fsRun) checkSynced(w *ghostWrite) {
	s := r.current()
	if s == nil || r.tg.err != nil {
		return
	}
	if a, _, _, ok := r.look(s, w.ino); ok && a.Size < w.end && !r.mayCut(w, max(a.Size, w.off), r.tg.cuts[w.ino]) {
		r.tg.err = r.inodeErrorf(w.ino, "inode %#x holds size %d once write %d, to %d, was synced at %d", w.ino, a.Size, w.op, w.end, w.synced)
	}
}

// punch sends the punches the purger asked for through the replica's purge client, one of the
// purger's session and term, numbering its requests from the term up.
func (m *metaRep) punch(ctx *core.Context, acts []core.Action) []core.Action {
	for _, p := range m.punches {
		if m.pc == nil || m.pterm != p.Incarnation {
			m.pterm = p.Incarnation
			m.pc = chunkstore.NewClient(chunkstore.ClientConfig{Session: p.Session, Incarnation: p.Incarnation, IDBase: core.RequestID(p.Incarnation << 32)})
			for i := range 3 {
				m.pc.SetAddr(uint32(i)+1, devAt(i))
			}
			t := runTable()
			m.pcout.Reset()
			m.pc.SetTable(ctx, t, &m.pcout)
			acts = m.punched(acts)
		}
		off := uint64(p.Off)
		m.pcout.Reset()
		f := chunkstore.File{Pool: 1, Volume: core.VolumeID(p.Volume), Inode: core.InodeID(p.Inode)}
		if off == core.ChunkSize {
			m.sv.Punched(p.Token, true)
		} else if m.pc.Punch(ctx, p.Token, f, uint64(p.Index)*core.ChunkSize+off, core.ChunkSize-off, &m.pcout) != nil {
			m.sv.Punched(p.Token, false)
		}
		acts = m.punched(acts)
	}
	return acts
}

// punched hands the purger the answers to its punches.
func (m *metaRep) punched(acts []core.Action) []core.Action {
	for _, d := range m.pcout.Done {
		m.sv.Punched(d.Token, d.Status == chunkstore.StatusOK)
	}
	return append(acts, m.pcout.Actions...)
}

// truncJitter is the most a message of the truncate run takes past the network's least, so that a
// write sent before a cut can land after its purge's punch, the window neg-no-drain needs.
const truncJitter = core.Tick(2000)

// askAgainOdds is the share of drain asks the truncate run's daemons take a copy of again,
// ReclaimGap and up to askAgainAfter more later.
const (
	askAgainOdds  = 4
	askAgainAfter = 4 * meta.ReclaimGap
)

// newTruncRun is the mount's run with the truncate workload in place of close-to-open's, and the
// shard's leader running its purger.
func newTruncRun(t testing.TB, seed uint64, p plants) *fsRun {
	r := newFSRunJitter(t, seed, p, truncJitter)
	r.truncating, r.purging, r.tape = true, true, sim.NewTape(r.s)
	r.tg = truncGhost{size: map[uint64]uint64{}, start: map[uint64]uint64{}, pending: map[uint64]bool{}, cuts: map[uint64][]cut{}, explained: map[int]bool{}, settle: map[uint64]cut{}, turns: map[uint64]*[maxClients]turn{}, attr: map[uint64]meta.Attr{}, changed: map[uint64]core.Tick{},
		writes: map[uint64]*ghostWrite{}, byIno: map[uint64][]*ghostWrite{}}
	return r
}

// The truncate run: both nodes' processes write, truncate down and up, fsync and read the same
// files under the mount run's faults, the files from before a metadata restore on two seeds in four,
// writing back on odd seeds, so that writes land at their
// flush, but each fence only once its daemon's lease ran out, while the shard's leader purges: no
// read in a handle opened after a truncate the state applied finds a word the other node wrote
// before it at or past its size, none finds a word a crashed client left past the size, none finds
// zero where a write an fsync covered stood, with none failing between, unless a truncate could cut
// it, and after a truncate the size grows only by
// what writes and truncates since reach, never past a pending purge's start, which is the size of
// a truncate of the file called by then, nor does the size an fsync or close returning 0 leaves
// fall short of a write it covered, the daemons taking some drain asks again once their purge
// ran. Once faults heal, each purge ends within purgeWait of its last cut, a call that may wait for a
// purge is timed from its end or the file's last change, and none waits longer than callWait. Writing back, devices refuse some
// buffered flushes for space.
func TestTheTruncateRunKeepsItsInvariants(t *testing.T) {
	var truncates, words, refused, settles, clears int
	run := func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack, r.restored = seed%2 == 1, seed%4 >= 2
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		truncates, words, settles, clears = truncates+r.tg.truncates, words+r.tg.words, settles+r.tg.settles, clears+r.tg.clears
		for _, m := range r.refusedAt {
			for _, ts := range m {
				refused += len(ts)
			}
		}
	}
	seeds.Run(t, 1, 10, run)
	if !seeds.Meet(t, 11, 25, func() bool {
		return *keptMounts || truncates >= 1200 && words >= 1900000 && refused >= 10 && settles >= 1 && clears >= 200
	}, run) {
		t.Fatalf("%d truncates seen, %d words read, %d buffered flushes refused, %d settles, %d clears", truncates, words, refused, settles, clears)
	}
}

// The truncate run whose processes truncate their open files by a CREATE with O_TRUNC too, as the
// kernel sends for a name another node just renamed the file to, keeps its invariants. A flush of
// such a CREATE that goes to the file's directory (#416) fails it.
func TestTheTruncateRunKeepsItsInvariantsRecreatingFiles(t *testing.T) {
	run := func(seed uint64, p plants) error {
		r := newTruncRun(t, seed, p)
		r.writeBack, r.recreates = true, true
		return r.run()
	}
	seeds.Run(t, 1, 5, func(seed uint64) {
		if err := run(seed, plants{}); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	if !seeds.Catch(t, nil, 1, seeds.For(37, 40), func(seed uint64) (bool, error) {
		return breaks(run(seed, plants{flushesDir: true}), invPurgeMisses)
	}) {
		t.Errorf("planted, no seed broke %q", invPurgeMisses)
	}
}

// Each truncate bug the purge model plants fails the truncate run: a drain that leaves the node's
// writes past the cut, which a later commit grows the file over once the purge zeroed them
// (neg-no-cut); an extension that does not wait for the purge (neg-extend-over-purge); a purge
// that does not wait for the openers' drains (neg-no-drain), writing back, with writes landing at
// their flush; a drain ask with no purge pending that cuts the writes acknowledged since
// (neg-drain-late-ask), caught on about 94 seeds in 100; a gap that holds bytes gone over without a
// settle (neg-extend-unsettled), which shows a crashed client's; the kernel's truncate after an io_uring's failed write
// taken for a program's where the write had no O_DIRECT. Writing through, the run catches
// no-drain about once in 300 seeds; meta's TestAPurgeOfAnOpenFileWaitsForItsDrain has it.
func TestPlantedTruncateBugsFailTheTruncateRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p         plants
		seed      uint64
		n         int
		writeBack bool
	}{
		{plants{noCut: true}, 0, seeds.For(59, 59), false},
		{plants{extendOverPurge: true}, 0, seeds.For(59, 59), false},
		{plants{lateAskCuts: true}, 19, seeds.For(4, 40), false},
		{plants{noDrain: true}, 3, seeds.For(18, 300), true},
		{plants{shortRead: true}, 0, seeds.For(40, 40), false},
		{plants{unsettled: true}, 7, seeds.For(7, 20), true},
		{plants{undoFlagAlone: true}, 11, seeds.For(11, 60), true},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newTruncRun(t, seed, c.p)
			r.writeBack = c.writeBack
			r.inv.Only(invTruncCut)
			return breaks(r.run(), invTruncCut)
		}) {
			t.Errorf("planted %+v, writing back %v: the scan from seed %d broke no %q", c.p, c.writeBack, c.seed, invTruncCut)
		}
	}
}

// A call that settles its file again and again, each purge ending in time, fails the truncate run.
func TestACallThatSettlesForEverFailsTheTruncateRun(t *testing.T) {
	r := newTruncRun(t, 0, plants{settlesOn: true})
	r.inv.Only(invLive)
	if ok, err := breaks(r.run(), invLive); !ok {
		t.Fatalf("broke no %q: %v", invLive, err)
	}
}

// The truncate run's found seeds, kept as sweep inputs: each must keep the run's invariants. The
// scripted tests named in phase-6-testing.md's found-seeds item are their bugs' regression tests.
func TestTheTruncateRunKeepsItsInvariantsOnItsFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{5039, 4024, 93, 4561, 5623, 8506, 4715, 4960, 10871} {
		if err := newTruncRun(t, seed, plants{}).run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// A flush the devices took while a refusal of its file's is still owed to the writer's handle, but
// lost, fails the truncate run: the handle's failed fsync after it reports the refused flush's
// loss, not this one's, whose write had landed. Seed 4 reads such a write back as zero.
func TestAFlushLostWhileALossIsOwedFailsTheTruncateRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(17, 60); !seeds.Catch(t, &budget, 4, n, func(seed uint64) (bool, error) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack, r.zeroOwed = true, true
		r.inv.Only(invTruncCut)
		return breaks(r.run(), invTruncCut)
	}) {
		t.Errorf("the scan from seed 4 broke no %q", invTruncCut)
	}
}

// Planted, a raise of alloc_end after the chunk write past it leaves, at a daemon crash between
// them, a chunk that neither alloc_end nor the purge entry of its file covers; seed 1 catches it.
func TestARaiseAfterItsChunkWriteFailsTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(56, 59); !seeds.Catch(t, &budget, 1, n, func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{raiseAfterWrite: true})
		r.inv.Only(invPurgeMisses)
		return breaks(r.run(), invPurgeMisses)
	}) {
		t.Fatalf("the scan from seed 1 broke no %q", invPurgeMisses)
	}
}

// strayPurge puts p as ino's purge entry in every replica's state, as a product bug writing one no
// truncate asked for would, and has observe look.
func (r *fsRun) strayPurge(t *testing.T, ino uint64, p meta.Purge) {
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	stray := meta.Txn{Ops: []meta.Op{meta.Put(k, meta.AppendPurge(nil, p))}}
	for _, m := range r.reps {
		if m.s != nil {
			if err := m.s.State().Apply(&stray, &meta.Result{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.observe()
}

// A purge entry no truncate asked for fails the truncate run, since its checks excuse the zeros a
// cut leaves: a file exists that nothing has truncated, and a purge entry from its size appears in
// every replica's state, as a product bug writing one to the wrong inode would leave it.
func TestAPurgeNoTruncateAskedForFailsTheTruncateRun(t *testing.T) {
	r := newTruncRun(t, 0, plants{})
	ino := func() uint64 { return r.files[0].ino }
	for {
		if _, seen := r.tg.size[ino()]; ino() != 0 && seen {
			break
		}
		r.settle()
		if r.s.Time() >= runFor || !r.s.Step() {
			t.Fatal("the run ended before the state held its first file")
		}
		r.tend()
	}
	if slices.ContainsFunc(r.hist.Ops(), func(op sim.Op) bool { return op.Input[0] == sim.FileTruncate|ino()<<8 }) || r.tg.pending[ino()] {
		t.Fatalf("inode %#x was truncated or has a purge pending before the stray entry", ino())
	}
	r.strayPurge(t, ino(), meta.Purge{Start: r.tg.size[ino()], End: 1})
	if r.tg.err == nil {
		t.Fatalf("a purge entry of inode %#x from %d that no truncate asked for passed the truncate run", ino(), r.tg.size[ino()])
	}
}

// A cut not purged in time fails the run while its file exists, and not once the file was deleted, though the run knows its name's inode still.
func TestACutOfADeletedFileIsNotPending(t *testing.T) {
	r := newTruncRun(t, 0, plants{})
	for r.files[0].ino == 0 || r.s.Time() <= settleFrom+purgeWait {
		if !r.s.Step() {
			t.Fatal("the run ended early")
		}
		if r.files[0].ino == 0 {
			r.tend()
		}
	}
	r.ended = true
	f := &r.files[0]
	late := func() error {
		r.tg.settle, r.tg.turns, r.tg.cuts = nil, nil, map[uint64][]cut{f.ino: {{at: settleFrom - 1, size: 8}}}
		return r.settled()
	}
	if late() == nil {
		t.Errorf("a cut of inode %#x pending past purgeWait passed the run", f.ino)
	}
	f.ino += 1 << 40
	if err := late(); err != nil {
		t.Errorf("a cut of a file that is gone fails the run: %v", err)
	}
}

// staleTruncated is a file of r whose every truncate returned, those to its current size each with a
// cut taken, its purge ended, and that holds no pending purge: a purge entry from its size now is one no truncate asks for.
func (r *fsRun) staleTruncated() (ino, size uint64, ok bool) {
	for _, f := range r.files {
		ino := f.ino
		size, seen := r.tg.size[ino]
		if ino == 0 || !seen || r.tg.pending[ino] || len(r.tg.cuts[ino]) == 0 {
			continue
		}
		matched, open := false, false
		for i, op := range r.hist.Ops() {
			if op.Input[0] != sim.FileTruncate|ino<<8 {
				continue
			}
			if !op.Done || op.Output[0] != 0 || op.Input[1] == size && !r.tg.explained[i] {
				open = true
			}
			matched = matched || op.Input[1] == size
		}
		if matched && !open {
			return ino, size, true
		}
	}
	return 0, 0, false
}

// A purge entry from a file's size, after every truncate of it returned and the one to that size
// took its cut and purged, is one no truncate asks for, as a truncate's Txn applied twice would
// leave: it fails the truncate run.
func TestAStrayPurgeAtAnOldTruncatesSizeFailsTheTruncateRun(t *testing.T) {
	for seed := uint64(0); seed < 8; seed++ {
		r := newTruncRun(t, seed, plants{})
		for r.s.Time() < runFor && r.tg.err == nil {
			r.settle()
			if !r.s.Step() {
				break
			}
			r.tend()
			ino, size, ok := r.staleTruncated()
			if !ok {
				continue
			}
			r.strayPurge(t, ino, meta.Purge{Start: size, End: size/core.ChunkSize + 2})
			if r.tg.err == nil {
				t.Fatalf("seed %d: a purge entry of inode %#x from %d at %d, whose truncates all returned and purged, passed the truncate run", seed, ino, size, r.s.Time())
			}
			return
		}
	}
	t.Fatal("no seed reached a file whose truncates all returned and purged")
}

// waitFrom is when a call or request on ino that began at from has waited since, as live counts
// it: one that may wait for the file's purge, purges, from the end of the file's last purge or the
// last change of its attributes, as either has a call that sets the size look and try again, and
// not at all, false, while a purge is pending, as settled bounds that. One that waited longer than
// callWait from settleFrom waits from its start, as it may do so for ever.
func (r *fsRun) waitFrom(ino uint64, purges bool, from core.Tick) (core.Tick, bool) {
	if !purges || r.s.Time()-max(from, settleFrom) > callWait {
		return from, true
	}
	for _, c := range r.lastPurges(ino) {
		if c.purged == 0 {
			return 0, false
		}
		from = max(from, c.purged)
	}
	return max(from, r.tg.changed[ino]), true
}

// lastPurges is ino's last cut and its last settle, of those it had.
func (r *fsRun) lastPurges(ino uint64) []cut {
	cs := r.tg.cuts[ino]
	cs = slices.Clone(cs[max(len(cs), 1)-1:])
	if c, ok := r.tg.settle[ino]; ok {
		cs = append(cs, c)
	}
	return cs
}

// settled checks that no purge entry of a file a process or a name holds, cut or settled from
// settleFrom on, was pending longer than purgeWait after its last cut or settle. A file deleted since, whose name's next create
// is still to come, has none: observe looks at no file that is gone.
func (r *fsRun) settled() error {
	if r.tg.slow != nil || !r.ended {
		return r.tg.slow
	}
	s := r.current()
	check := func(ino uint64) error {
		if s != nil {
			if _, _, pending, ok := r.look(s, ino); !ok && !pending {
				return nil
			}
		}
		for _, c := range r.lastPurges(ino) {
			if c.purged == 0 && r.s.Time()-max(c.at, settleFrom)-r.tg.waited(ino) > purgeWait {
				return r.inodeErrorf(ino, "inode %#x's purge from %d has been pending since %d", ino, c.size, c.at)
			}
		}
		return nil
	}
	for _, f := range r.files {
		if err := check(f.ino); err != nil {
			return err
		}
	}
	for _, d := range r.ds {
		for _, pr := range d.procs {
			if err := check(pr.ino); err != nil {
				return err
			}
		}
	}
	return nil
}
