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
	// truncates counts the cuts seen, words the words of reads checked against them, and settles the
	// settles, which cut nothing.
	truncates, words, settles int
	settling                  map[uint64]bool
}

// cut is a purge entry from size the current state took at at, for the truncate called at asked,
// its purge seen ended at purged, 0 until.
type cut struct {
	at, asked, purged core.Tick
	size              uint64
}

// ghostWrite is a write of the truncate run: its history operation, its bytes, the call and
// completion of the last truncate its process made before it, and when an fsync or close of its
// handle that returned after it did, 0 until one did. A write an fsync or close failed after is lost for
// good, as with errseq_t a later one returning 0 covers only the writes since, unless it failed
// ENOSPC and no flush a device refused since the write overlaps it: that fsync or close flushed it.
type ghostWrite struct {
	op, daemon    int
	ino           uint64
	off, end      uint64
	called, under core.Tick
	synced        core.Tick
	lost          bool
}

// look reads the attributes of ino, and its purge entry if there is one, from s.
func (r *fsRun) look(s *meta.Shard, ino uint64) (a meta.Attr, p meta.Purge, pending, ok bool) {
	k, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	if s.Scan(k, append(k, 0), 1, &r.scan) != nil || len(r.scan.KVs) != 1 || meta.DecodeAttr(r.scan.KVs[0].Value, &a) != nil {
		return a, p, false, false
	}
	k, _ = meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	if s.Scan(k, append(k, 0), 1, &r.scan) == nil && len(r.scan.KVs) == 1 {
		p, err := meta.DecodePurge(r.scan.KVs[0].Value)
		return a, p, err == nil, true
	}
	return a, p, false, true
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
		was, seen := g.size[ino]
		start, had := g.start[ino], g.pending[ino]
		g.size[ino], g.start[ino] = a.Size, p.Start
		if pending && a.Size > p.Start && g.err == nil {
			g.err = r.inodeErrorf(ino, "inode %#x's size %d at %d passes its pending purge from %d", ino, a.Size, now, p.Start)
		}
		if settles := pending && p.Settles; settles {
			if !g.settling[ino] {
				g.settles++
			}
			g.settling[ino], pending = true, false
		} else {
			delete(g.settling, ino)
		}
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
			cs = append(cs, cut{at: now, asked: asked, size: p.Start})
			g.cuts[ino] = cs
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
		if n := len(cs); n > 0 && cs[n-1].purged == now && cs[n-1].at >= settleFrom && now-cs[n-1].at > purgeWait && g.slow == nil {
			g.slow = r.inodeErrorf(ino, "inode %#x's purge from %d, cut at %d, ended at %d", ino, cs[n-1].size, cs[n-1].at, now)
		}
	}
	g.inos = live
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
		case sim.FileFsync, sim.FileClose:
			for _, w := range r.tg.byIno[op.Input[0]>>8] {
				if wo := r.hist.Ops()[w.op]; w.synced == 0 && !w.lost && wo.Client == pr.client && wo.Done && wo.Output[0] == 0 && wo.Output[1] == wo.Input[2] && wo.Invoke >= pr.openAt {
					if ok || op.Output[0] == uint64(ENOSPC) && !r.refusedUnder(pr.d.k, w.ino, w.off, w.end, wo.Invoke, op.Complete) {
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
		pr.file, pr.open, pr.left, pr.id = i, true, int(rng.Range(2, 8)), 1
		pr.name, pr.openAt, pr.linger, pr.truncCalled, pr.truncAt = r.files[i].name, r.s.Time(), 0, 0, 0
		p.Open(pr.name, 2)
	case pr.left == 0:
		p.Close()
		pr.closing = true
	default:
		pr.left--
		size := r.sizes[pr.ino]
		switch k := rng.Below(8); {
		case k < 3:
			off := 8 * int64(rng.Below(uint64(size+2*sim.PageSize)/8))
			if rng.Chance(1, 16) {
				off = int64(rng.Range(1, 3))*core.ChunkSize - 8*int64(rng.Below(sim.PageSize/8))
			}
			n := 8 * int64(rng.Range(1, 1024))
			r.ids++
			w := &ghostWrite{op: len(r.hist.Ops()), daemon: pr.d.k, ino: pr.ino, off: uint64(off), end: uint64(off + n), called: pr.truncCalled, under: pr.truncAt}
			r.tg.writes[r.ids] = w
			r.tg.byIno[pr.ino] = append(r.tg.byIno[pr.ino], w)
			r.tape.Record(pr.ino, uint64(off+n), pr.d.k, "client %d on daemon %d: write %d bytes at %d of %s (inode %#x)", pr.client, pr.d.k, n, off, pr.name, pr.ino)
			p.Write(off, words(r.ids, off, int(n)))
			r.sizes[pr.ino] = max(size, off+n)
		case k == 3:
			to := 8 * int64(rng.Below(uint64(size+sim.PageSize)/8))
			r.tape.Record(pr.ino, uint64(to), pr.d.k, "client %d on daemon %d: truncate %s (inode %#x) to %d", pr.client, pr.d.k, pr.name, pr.ino, to)
			p.Truncate(to)
		case k == 4:
			p.Fsync()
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

// checkRead checks what pr's read at off returned, in a handle opened after the cuts it is checked
// against: no word another node's write wrote before a cut lies at or past the cut's size, and no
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
// after c: one called before and returned after c may have committed before it, unaware of it.
// A write called while an earlier cut's purge is pending is excused even when its node already took
// that cut, which the ghost cannot tell, so a loss inside a purge's window goes unseen; a late
// ask's cut comes after the purge, which this does not excuse.
func (r *fsRun) mayCut(w *ghostWrite, o uint64, cuts []cut) bool {
	invoke := r.hist.Ops()[w.op].Invoke
	return slices.ContainsFunc(cuts, func(c cut) bool {
		return c.size <= o && (c.at >= invoke || !(c.purged != 0 && c.purged < invoke || w.under >= c.at && (w.called >= c.at || w.called == c.asked)))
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
		m.sv.Punched(d.Token, d.Status == chunkstore.StatusOK || d.Status == chunkstore.StatusUnfound)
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
	r.tg = truncGhost{size: map[uint64]uint64{}, start: map[uint64]uint64{}, pending: map[uint64]bool{}, cuts: map[uint64][]cut{}, explained: map[int]bool{}, settling: map[uint64]bool{},
		writes: map[uint64]*ghostWrite{}, byIno: map[uint64][]*ghostWrite{}}
	return r
}

// The truncate run: both nodes' processes write, truncate down and up, fsync and read the same
// files under the mount run's faults, writing back on odd seeds, so that writes land at their
// flush, but each fence only once its daemon's lease ran out, while the shard's leader purges: no
// read in a handle opened after a truncate the state applied finds a word the other node wrote
// before it at or past its size, none finds zero where a write an fsync covered stood, with none
// failing between, unless a truncate could cut it, and after a truncate the size grows only by
// what writes and truncates since reach, never past a pending purge's start, which is the size of
// a truncate of the file called by then, nor does the size an fsync or close returning 0 leaves
// fall short of a write it covered, the daemons taking some drain asks again once their purge
// ran. Once faults heal, each purge ends within purgeWait of its
// last cut, and a call that may wait for a purge is timed from its end. Writing back, devices
// refuse some buffered flushes for space.
func TestTheTruncateRunKeepsItsInvariants(t *testing.T) {
	var truncates, words, refused, settles int
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack = seed%2 == 1
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		truncates, words, settles = truncates+r.tg.truncates, words+r.tg.words, settles+r.tg.settles
		for _, m := range r.refusedAt {
			for _, ts := range m {
				refused += len(ts)
			}
		}
	})
	if seeds.Default() && (truncates < 1400 || words < 2150000 || refused < 30 || settles < 1) {
		t.Fatalf("%d truncates seen, %d words read, %d buffered flushes refused, %d settles", truncates, words, refused, settles)
	}
}

// Each truncate bug the purge model plants fails the truncate run: a drain that leaves the node's
// writes past the cut, which a later commit grows the file over once the purge zeroed them
// (neg-no-cut); an extension that does not wait for the purge (neg-extend-over-purge); a purge
// that does not wait for the openers' drains (neg-no-drain), writing back, with writes landing at
// their flush; a drain ask with no purge pending that cuts the writes acknowledged since
// (neg-drain-late-ask), caught on about 94 seeds in 100. Writing through, the run catches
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
// loss, not this one's, whose write had landed. Seed 0 reads such a write back as zero.
func TestAFlushLostWhileALossIsOwedFailsTheTruncateRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	if n := seeds.For(23, 59); !seeds.Catch(t, &budget, 0, n, func(seed uint64) (bool, error) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack, r.zeroOwed = true, true
		r.inv.Only(invTruncCut)
		return breaks(r.run(), invTruncCut)
	}) {
		t.Errorf("the scan from seed 0 broke no %q", invTruncCut)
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
