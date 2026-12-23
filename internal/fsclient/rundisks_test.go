package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const invRefusedSize = "a write refused for space raises no file's size: none passes the end of the writes and copies called on it that no full disk refused"

const (
	// fullOdds is the odds against a run's seed drawing small disks.
	fullOdds = 3
	// A small disk has smallBlocks, 256 MiB, the least a node takes (chunkstore.ErrDiskTooSmall), to
	// smallSpan less a step more, by smallStep: its write_limit is 20%, 51 to 63 MiB.
	smallBlocks = 64 << 10
	smallSpan   = 16 << 10
	smallStep   = 1 << 10
	// The filler starts before fillFrom and writes fillLen at a time until its disk refuses it, then
	// a block every fillGap, which takes what the run's deletes free.
	fillFrom = runFor / 3
	fillLen  = 1 << 20
	fillGap  = core.Tick(100_000)
	// refusedWait is the most a writer waits, past its idle time, after a full disk refused it.
	refusedWait = core.Tick(50_000)
)

// The filler writes as a client of its own on no node of the run, to an inode no mount makes,
// under a session above every one a session table names, so no fence of the run's touches it.
const (
	fillInode   = 1 << 40
	fillSession = 1<<63 | 0xf111
)

var fillPeer = core.NodeID{Node: 1 << 20}

// diskDraw is the size of each device's disk, in blocks, and when the small ones' fillers start.
type diskDraw struct {
	blocks [3]uint64
	fillAt core.Tick
}

var bigDisks = diskDraw{blocks: [3]uint64{runBlocks, runBlocks, runBlocks}}

// drawDisks draws a run's disks from its seed, from a source of its own so a seed that draws none
// small keeps its schedule: in one seed of fullOdds one device's disk is small, and each other's with
// even odds. The seed pinned for a bug it found (1543, docs/tech-debts.md) draws none.
func drawDisks(seed uint64) diskDraw {
	rng, d := core.NewRand(seed^0xf014), bigDisks
	if seed == 1543 || !rng.Chance(1, fullOdds) {
		return d
	}
	one := int(rng.Below(uint64(len(d.blocks))))
	for i := range d.blocks {
		if i == one || rng.Chance(1, 2) {
			d.blocks[i] = smallBlocks + smallStep*rng.Below(smallSpan/smallStep)
		}
	}
	d.fillAt = core.Tick(rng.Below(uint64(fillFrom)))
	return d
}

// newDrawnRun is newFSRun with its devices' disks drawn from the seed, and invRefusedSize checked.
func newDrawnRun(t testing.TB, seed uint64, p plants) *fsRun {
	r := newFSRunOn(t, seed, p, 0, drawKernel, 0, drawDisks(seed))
	r.inv.Register(invRefusedSize, r.refusedSizes)
	return r
}

// diskRun is what a run keeps of its small disks.
type diskRun struct {
	// noRoom is set once a filler met its disk's write_limit: the control plane then grants the
	// pool's nodes nothing more, so their writes go through.
	noRoom bool
	// throughs are the writes sent through that a small disk refused for space, as their daemons
	// heard of it, and copied, per inode, the end of the copies called on it that none refused.
	throughs []throughRefusal
	copied   map[uint64]int64
	// until, when set, ends the run, its end unchecked, once it holds.
	until func() bool
}

// throughRefusal is a write through of bytes from to to of inode ino from client node k, refused
// for space, and when k's daemon heard of it.
type throughRefusal struct {
	k             int
	ino, from, to uint64
	at            core.Tick
}

// chunkWrite is a chunk write a daemon sent under no grant, of bytes from to to of inode ino.
type chunkWrite struct {
	ino, from, to uint64
}

// diskFill is a small disk's filler: when it writes next, the chunk, offset and length of its last
// write, whether that is unanswered, and whether the disk ever refused it for space.
type diskFill struct {
	at           core.Tick
	id           core.RequestID
	index        uint32
	off, n       uint32
	busy, filled bool
}

func (dv *devRep) small() bool { return dv.blocks < runBlocks }

// jobs runs the merge steps and cleaner jobs the device's store has due, as its loop's worker does.
// A big disk never fills enough to need them.
func (dv *devRep) jobs(ctx *core.Context) {
	for j, ok := dv.d.Due(ctx); ok; j, ok = dv.d.Due(ctx) {
		j.Run(ctx.Pool)
		dv.d.Install(ctx, j, &dv.out)
	}
}

// fill has a small disk's filler make its next write, handed the device with no message of the network's.
func (dv *devRep) fill() {
	f, r, now := &dv.fl, dv.r, dv.r.s.Time()
	if !dv.small() || f.busy || now < f.at || now >= runFor || !dv.opened || dv.table != r.key() {
		return
	}
	tbl := runTable()
	c := core.ChunkID{Volume: vol, Inode: fillInode, Index: f.index}
	pg := core.PGID{Pool: 1, Index: core.PGIndexOf(c.Hash(), uint32(len(tbl.Pools[0].PGs)))}
	if tbl.Pools[0].PGs[pg.Index].Members[0].Disk != uint32(dv.i)+1 {
		f.index++
		return
	}
	f.id++
	f.busy, f.n = true, fillLen
	if f.filled {
		f.n = core.BlockSize
	}
	u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: f.id, Oldest: uint64(f.id), Session: fillSession, Chunk: c, Off: f.off, Len: f.n,
		PG: chunkstore.PGFields{Epoch: tbl.Epoch, PG: pg, Interval: 1}}
	r.s.Node(devAt(dv.i).Node).Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		buf, err := ctx.Pool.AllocZeroed(int(f.n))
		if err != nil {
			f.busy, f.at = false, now+fillGap
			return acts
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: fillPeer}
		if err := chunkstore.Attach(ctx.Pool, &ev.Msg, chunkstore.AppendUpdate(nil, &u), buf); err != nil {
			panic(err)
		}
		dv.out.Reset()
		dv.d.OnEvent(ctx, &ev, &dv.out)
		return dv.finish(ctx, acts)
	})
}

// filled takes action a if it answers the disk's filler, and reports whether it did.
func (dv *devRep) filled(ctx *core.Context, a *core.Action) bool {
	if a.Kind != core.ActNetSend || a.Peer != fillPeer {
		return false
	}
	f := &dv.fl
	frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
	var rp chunkstore.Response
	if err := chunkstore.DecodeResponse(frame, data, &rp); err != nil {
		panic(err)
	}
	f.busy = false
	switch rp.Status {
	case chunkstore.StatusOK:
		if f.off += f.n; f.off+fillLen > core.ChunkSize {
			f.off, f.index = 0, f.index+1
		}
	case chunkstore.StatusNoSpace:
		f.filled, f.at = true, dv.r.s.Time()+fillGap
		dv.r.revoke()
	default:
		f.at = dv.r.s.Time() + fillGap
	}
	return true
}

// revoke has each running daemon's next heartbeat answered with no grant, once: a disk of the pool
// is at its write_limit, so the pool has no room to grant. A daemon started later is granted none.
func (r *fsRun) revoke() {
	if r.noRoom {
		return
	}
	r.noRoom = true
	r.tape.Record(0, 0, 0, "a disk is at its write_limit: the pool grants nothing more")
	for _, d := range r.ds {
		if d.grants != nil {
			b := meta.SessionBeat{Request: 2}
			d.grants.Beat(&b)
			d.grants.Answer(&meta.SessionAnswer{Request: 2, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: 1}}})
		}
	}
}

// room is the grant a daemon starting now holds, in blocks.
func (r *fsRun) room() uint64 {
	if r.noRoom {
		return 0
	}
	return meta.WritebackBuffer
}

// awaits notes the chunk write d.upd the daemon sends, until its final answer. A granted flush passes
// write_limit, so a disk that refuses one for space gives no excuse, and the run fails.
func (d *daemon) awaits() {
	if d.upd.Granted {
		return
	}
	from := uint64(d.upd.Chunk.Index)*core.ChunkSize + uint64(d.upd.Off)
	d.unanswered[d.upd.ID] = chunkWrite{uint64(d.upd.Chunk.Inode), from, from + uint64(d.upd.Len)}
}

// heardFull notes a small disk's refusal for space of a write the daemon awaits the answer of, as
// the daemon hears of it: a resend may land though an answer the network dropped refused it. One
// the run made up (refuse) is no disk's.
func (d *daemon) heardFull(ev *core.Event) {
	r, i := d.r, int(ev.Peer.Node)-int(devAt(0).Node)
	if ev.Kind != core.EvNetRecv || i < 0 || i >= len(r.devs) || !r.devs[i].small() {
		return
	}
	frame, data := chunkstore.Frame(d.ctx.Pool, &ev.Msg)
	if chunkstore.DecodeResponse(frame, data, &d.rp) != nil || d.rp.Kind != chunkstore.KindReply || d.rp.Status == chunkstore.StatusRefused {
		return
	}
	w, ok := d.unanswered[d.rp.ID]
	delete(d.unanswered, d.rp.ID)
	if !ok || d.rp.Status != chunkstore.StatusNoSpace || r.refusing[d.k][d.rp.ID] {
		return
	}
	r.tape.Record(0, 0, d.k, "daemon %d hears its write of [%d, %d) of inode %#x refused for space", d.k, w.from, w.to, w.ino)
	r.throughs = append(r.throughs, throughRefusal{d.k, w.ino, w.from, w.to, r.s.Time()})
}

// refusedThrough reports whether op, a write or copy on client node k, wrote bytes a small disk refused
// for space, sent through, and k's daemon heard so while op ran.
func (r *fsRun) refusedThrough(k int, op sim.Op) bool {
	from := op.Input[1]
	switch op.Input[0] & 0xff {
	case sim.FileWrite:
	case sim.FileCopy:
		from = op.Input[3]
	default:
		return false
	}
	for _, w := range r.throughs {
		if w.k == k && w.ino == op.Input[0]>>8 && w.from < from+op.Input[2] && from < w.to && w.at >= op.Invoke && w.at <= op.Complete {
			return true
		}
	}
	return false
}

// refusedWrite takes pr's last call, a write or copy, if a full disk refused bytes of it: none of
// those landed, so the file reaches no further for it. A writer then stops growing the file, but still
// writes over what the file may hold, which a full disk takes, and waits first.
func (pr *runProc) refusedWrite(op sim.Op) {
	r := pr.d.r
	if !r.refusedThrough(pr.d.k, op) {
		return
	}
	if op.Input[0]&0xff == sim.FileCopy {
		r.copied[pr.ino] = max(pr.reach, int64(op.Input[3]+op.Output[1]))
		return
	}
	r.sizes[pr.ino] = max(pr.reach, pr.written)
	pr.size = r.sizes[pr.ino]
	pr.wait = core.Tick(r.rng.Below(uint64(refusedWait)))
}

// refusedSizes checks that no file's committed size passes the end of every write and copy called
// on it that a full disk did not refuse.
func (r *fsRun) refusedSizes() error {
	return r.each(func(k *meta.Key, v []byte) error {
		if k.Tag != meta.InodeAttr || r.names[k.Inode] == "" {
			return nil
		}
		var a meta.Attr
		if err := meta.DecodeAttr(v, &a); err != nil {
			return err
		}
		if end := max(r.sizes[k.Inode], r.copied[k.Inode]); int64(a.Size) > end {
			return r.inodeErrorf(k.Inode, "inode %#x's size is %d, past %d, the end of the writes no disk refused", k.Inode, a.Size, end)
		}
		return nil
	})
}

// fills counts the run's disks at their write_limit.
func (r *fsRun) fills() int {
	n := 0
	for _, dv := range r.devs {
		if dv.fl.filled {
			n++
		}
	}
	return n
}

// The mount run fills disks in some seeds, and has a write through refused by one: over the
// write-back run's twenty seeds, 7 draw a small disk, and each fills one and has a daemon hear of a
// refusal, where the test stops it.
func TestTheMountRunDrawsFullDisks(t *testing.T) {
	var small, filled, refused []uint64
	for seed := uint64(1); seed <= 20; seed++ {
		if drawDisks(seed) == bigDisks {
			continue
		}
		small = append(small, seed)
		r := newDrawnRun(t, seed, plants{})
		r.writeBack = true
		r.until = func() bool { return len(r.throughs) > 0 }
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if r.fills() > 0 {
			filled = append(filled, seed)
		}
		if len(r.throughs) > 0 {
			refused = append(refused, seed)
		}
	}
	t.Logf("of seeds 1 to 20, %v draw a small disk, %v fill one and %v have a write refused by one", small, filled, refused)
	if len(filled) < 4 || len(refused) < 3 {
		t.Fatalf("of seeds 1 to 20, %v draw a small disk, %v fill one and %v have a write refused by one", small, filled, refused)
	}
}

// Planted, a write a full disk refused that the mount answers as done breaks close-to-open, as a
// clean close covers bytes no disk holds, and one it fails but counts for the size its next commit
// sets raises the file's size over them.
func TestPlantedFullDiskBugsFailTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{refusedAcked: true}, 2, seeds.For(16, 60), invCloseToOpen},
		{plants{refusedCounted: true}, 2, seeds.For(15, 60), invRefusedSize},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newDrawnRun(t, seed, c.p)
			r.writeBack = true
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}

// A full disk excuses ENOSPC alone, of a write or a copy alone, that wrote bytes it refused, and
// only if the daemon of that process's node heard so while the call ran.
func TestAFullDiskExcusesOnlyTheWriteItRefused(t *testing.T) {
	const ino = 0x1c2
	write := [sim.OpWords]uint64{sim.FileWrite | ino<<8, 4096, 4096}
	hit := throughRefusal{k: 0, ino: ino, from: 4096, to: 8192, at: 25}
	with := func(f func(w *throughRefusal)) throughRefusal {
		w := hit
		f(&w)
		return w
	}
	for _, c := range []struct {
		name  string
		in    [sim.OpWords]uint64
		errno int32
		w     throughRefusal
		wants bool
	}{
		{"its own write refused", write, int32(ENOSPC), hit, true},
		{"part of it refused", write, int32(ENOSPC), with(func(w *throughRefusal) { w.from, w.to = 8184, 9000 }), true},
		{"a copy to the bytes refused", [sim.OpWords]uint64{sim.FileCopy | ino<<8, 0, 4096, 4096}, int32(ENOSPC), hit, true},
		{"a copy from them", [sim.OpWords]uint64{sim.FileCopy | ino<<8, 4096, 4096, 65536}, int32(ENOSPC), hit, false},
		{"failed EIO", write, int32(EIO), hit, false},
		{"failed ESTALE", write, int32(ESTALE), hit, false},
		{"another file's write refused", write, int32(ENOSPC), with(func(w *throughRefusal) { w.ino++ }), false},
		{"another node's", write, int32(ENOSPC), with(func(w *throughRefusal) { w.k = 1 }), false},
		{"the bytes before it", write, int32(ENOSPC), with(func(w *throughRefusal) { w.from, w.to = 0, 4096 }), false},
		{"the bytes after it", write, int32(ENOSPC), with(func(w *throughRefusal) { w.from, w.to = 8192, 12288 }), false},
		{"refused before the call", write, int32(ENOSPC), with(func(w *throughRefusal) { w.at = 19 }), false},
		{"refused after its return", write, int32(ENOSPC), with(func(w *throughRefusal) { w.at = 31 }), false},
		{"an fsync", [sim.OpWords]uint64{sim.FileFsync | ino<<8}, int32(ENOSPC), hit, false},
		{"a close", [sim.OpWords]uint64{sim.FileClose | ino<<8}, int32(ENOSPC), hit, false},
		{"a read", [sim.OpWords]uint64{sim.FileRead | ino<<8, 4096, 4096}, int32(ENOSPC), hit, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist, r.throughs = sim.NewHistory(r.s, 1), []throughRefusal{c.w}
		pr := &runProc{d: &daemon{r: r}, p: &sim.Process{}, open: true, ino: ino}
		op := sim.Op{Invoke: 20, Complete: 30, Done: true, Input: c.in, Output: [sim.OpWords]uint64{uint64(c.errno)}}
		if got := r.excused(pr, op, c.errno); got != c.wants {
			t.Errorf("%s: excused %v, want %v", c.name, got, c.wants)
		}
	}
}

// A daemon notes a refusal only from a small disk, of a write it awaits the answer of, once.
func TestADaemonNotesARefusalOnlyOfAWriteItAwaits(t *testing.T) {
	for _, c := range []struct {
		name          string
		id            core.RequestID
		status        chunkstore.Status
		blocks        uint64
		madeUp, wants bool
	}{
		{"refused by a small disk", 7, chunkstore.StatusNoSpace, smallBlocks, false, true},
		{"by a big one", 7, chunkstore.StatusNoSpace, runBlocks, false, false},
		{"another write's, or a granted flush's", 8, chunkstore.StatusNoSpace, smallBlocks, false, false},
		{"done", 7, chunkstore.StatusOK, smallBlocks, false, false},
		{"refused, but not for space", 7, chunkstore.StatusRefused, smallBlocks, false, false},
		{"a refusal the run made up", 7, chunkstore.StatusNoSpace, smallBlocks, true, false},
	} {
		h := newMount(t, Config{})
		r := &fsRun{s: sim.New(1, sim.DefaultSettings())}
		for i := range r.devs {
			r.devs[i] = &devRep{r: r, i: i, blocks: c.blocks}
		}
		if c.madeUp {
			r.refusing[0] = map[core.RequestID]bool{7: true}
		}
		d := &daemon{r: r, ctx: &h.ctx, unanswered: map[core.RequestID]chunkWrite{}}
		for id, granted := range []bool{7: false, 8: true} {
			d.upd = chunkstore.Update{ID: core.RequestID(id), Chunk: core.ChunkID{Inode: 3}, Len: 8, Granted: granted || id < 7}
			d.awaits()
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: devAt(1)}
		rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: c.id, Status: c.status, Version: map[bool]uint64{true: 1<<32 | 1}[c.status == chunkstore.StatusOK]}
		if err := chunkstore.Attach(h.ctx.Pool, &ev.Msg, chunkstore.AppendResponse(nil, &rp), core.NoBuf); err != nil {
			t.Fatal(err)
		}
		d.heardFull(&ev)
		d.heardFull(&ev)
		if got := len(r.throughs); got != map[bool]int{true: 1}[c.wants] {
			t.Errorf("%s: %d refusals noted, want one: %v", c.name, got, c.wants)
		}
	}
}
