package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	nodepkg "github.com/nvcnvn/rock-solid/internal/node"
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
	// The filler starts before fillFrom and writes fillLen at a time until its disk refuses it. It keeps
	// the disk full for up to fullFor, taking a block every fillGap as the run's deletes free some, then
	// deletes its oldest chunks until roomBlocks are free, and fills them again up to roomFor later. The
	// disks of a run are full together, as one full disk ends the pool's grants and so the buffering.
	fillFrom   = runFor / 3
	fillLen    = 1 << 20
	fillGap    = core.Tick(100_000)
	fullFor    = core.Tick(1_000_000)
	roomFor    = core.Tick(2_000_000)
	roomBlocks = core.BlocksPerChunk
	// sumFor is how long a primary goes by one sum of its disk's live blocks (chunkstore's fillEvery).
	sumFor = core.Tick(100_000)
	// jobFor is the most a merge step or cleaner job of a small disk's store takes.
	jobFor = core.Tick(20_000)
)

// The filler writes as a client of its own on no node of the run, to an inode no mount makes,
// under a purger's session, above every one a session table names, so no fence of the run's touches it.
const (
	fillInode   = 1 << 40
	fillSession = 1<<63 | fillShard
	fillShard   = 0xf111
)

var fillPeer = core.NodeID{Node: 1 << 20}

// diskDraw is the size of each device's disk, in blocks, when the small ones' fillers start, and the
// source of what they draw later, nil if all are big.
type diskDraw struct {
	blocks [3]uint64
	fillAt core.Tick
	rng    *core.Rand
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
	d.fillAt, d.rng = core.Tick(rng.Below(uint64(fillFrom))), core.NewRand(sim.Salted(rng.Uint64()))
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
	// fillRng is the fillers' source, and beats counts the heartbeats answered as a disk filled or
	// gave room back.
	fillRng *core.Rand
	beats   uint64
	// fullTo is until when the disks now full stay so, and refillAt when those that gave room back fill it.
	fullTo, refillAt core.Tick
	// jobs counts the merge steps and cleaner jobs the small disks' stores had due.
	jobs int
	// atLimit are the writes sent through that a small disk had reason to refuse for space (judge).
	atLimit map[sentWrite]bool
	// throughs are the writes sent through that a small disk so refused, as their daemons heard of
	// it, and copied, per inode, the end of the copies called on it that none refused.
	throughs []throughRefusal
	copied   map[uint64]int64
	// refuseEarly plants a small disk below its write_limit refusing one write in 8, and refuseOver
	// one at it refusing the writes that add no data too.
	refuseEarly, refuseOver bool
}

// sentID names a chunk write as its answer does, by its client node and ID, and sentWrite by its session
// too, as a restarted daemon may number from the start again.
type sentID struct {
	k  int
	id core.RequestID
}

type sentWrite struct {
	k       int
	session uint64
	id      core.RequestID
}

// throughRefusal is a write through of bytes from to to of inode ino from client node k, refused
// for space, and when k's daemon heard of it.
type throughRefusal struct {
	k             int
	ino, from, to uint64
	at            core.Tick
}

// chunkWrite is a chunk write a daemon sent under no grant, of bytes from to to of inode ino, in session.
type chunkWrite struct {
	ino, from, to uint64
	session       uint64
}

// diskFill is a small disk's filler: when it writes next, the chunk, offset and length of its last
// write, the oldest chunk it has not deleted, whether its last request is unanswered and deletes a
// chunk, whether the disk is full, and how often it filled.
type diskFill struct {
	at             core.Tick
	id             core.RequestID
	index, oldest  uint32
	off, n         uint32
	busy, deleting bool
	full           bool
	fills          int
}

func (dv *devRep) small() bool { return dv.blocks < runBlocks }

// limit is the write_limit of the device's disk, in blocks.
func (dv *devRep) limit() uint64 {
	return dv.blocks * uint64(chunkstore.DefaultWriteLimit(dv.blocks*core.BlockSize)) / 100
}

// sum notes when a small disk is at its write_limit, before and after each event its device takes.
func (dv *devRep) sum(ctx *core.Context) {
	if dv.small() && dv.opened && dv.d.Store().Fill() >= dv.limit() {
		dv.fullAt = max(ctx.Now, 1)
	}
}

// atLimit reports whether the disk was at its write_limit at any time a sum its primary goes by may be from.
func (dv *devRep) atLimit(ctx *core.Context) bool {
	return dv.fullAt != 0 && ctx.Now-dv.fullAt <= sumFor
}

// noteWrite notes, before the device takes it, whether ev is a daemon's write sent through that adds data
// to a small disk. It reports whether a planted bug has the device refuse it.
func (dv *devRep) noteWrite(ctx *core.Context, ev *core.Event) (core.RequestID, bool) {
	k := daemonOf(ev.Peer.Node)
	if !dv.small() || !dv.opened || ev.Kind != core.EvNetRecv || k < 0 {
		return 0, false
	}
	frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
	var u chunkstore.Update
	if kind, err := chunkstore.Peek(frame); err != nil || kind != chunkstore.KindWrite || chunkstore.DecodeUpdate(frame, data, &u) != nil || u.Granted {
		return 0, false
	}
	adds := !dv.d.Store().Overwrites(u.PG.PG.Pool, u.Chunk, u.Off, u.Len, u.Snapshot)
	if w := (sentID{k, u.ID}); adds {
		dv.adds[w] = u.Session
	} else {
		delete(dv.adds, w)
	}
	return u.ID, dv.r.refuseEarly && !dv.atLimit(ctx) && u.ID%8 == 3 || dv.r.refuseOver && dv.atLimit(ctx) && !adds
}

// refuseNow refuses write id of ev for space, as a planted bug of the device would.
func (dv *devRep) refuseNow(ctx *core.Context, ev *core.Event, id core.RequestID) {
	if ev.Msg.Buf != core.NoBuf {
		ctx.Pool.Free(ev.Msg.Buf)
	}
	a := core.Action{Kind: core.ActNetSend, Peer: ev.Peer, Reply: true}
	rp := chunkstore.Response{Kind: chunkstore.KindReply, ID: id, Status: chunkstore.StatusNoSpace}
	if err := chunkstore.Attach(ctx.Pool, &a.Msg, chunkstore.AppendResponse(nil, &rp), core.NoBuf); err != nil {
		panic(err)
	}
	dv.out.Actions = append(dv.out.Actions, a)
}

// judge takes action a of a small disk's device: if it refuses a daemon's write for space, the disk has
// reason to only when it was at its write_limit and the write added data, as it came in.
func (dv *devRep) judge(ctx *core.Context, a *core.Action) {
	k := daemonOf(a.Peer.Node)
	if a.Kind != core.ActNetSend || k < 0 {
		return
	}
	frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
	var rp chunkstore.Response
	if chunkstore.DecodeResponse(frame, data, &rp) != nil || rp.Kind != chunkstore.KindReply || rp.Status != chunkstore.StatusNoSpace {
		return
	}
	if session, adds := dv.adds[sentID{k, rp.ID}]; adds && dv.atLimit(ctx) {
		dv.r.atLimit[sentWrite{k, session, rp.ID}] = true
	}
}

// dueJob is a merge step or cleaner job of a device's store, and when it is done.
type dueJob struct {
	j  nodepkg.Job
	at core.Tick
}

// take takes the jobs a small disk's store has due, which its node's workers do off the loop. A big
// disk never holds enough for one.
func (dv *devRep) take(ctx *core.Context) {
	if !dv.small() {
		return
	}
	for j, ok := dv.d.Due(ctx); ok; j, ok = dv.d.Due(ctx) {
		dv.jobs = append(dv.jobs, dueJob{j, dv.r.s.Time() + core.Tick(dv.r.fillRng.Below(uint64(jobFor)))})
		dv.r.jobs++
	}
}

// install has the device install its jobs that are done, each in a pass of its own, so writes and other
// jobs come between a job and its install.
func (dv *devRep) install() {
	for i := 0; i < len(dv.jobs); i++ {
		if dv.r.s.Time() < dv.jobs[i].at {
			continue
		}
		j := dv.jobs[i].j
		dv.jobs = slices.Delete(dv.jobs, i, i+1)
		i--
		dv.r.s.Node(devAt(dv.i).Node).Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
			dv.sum(ctx)
			dv.out.Reset()
			j.Run(ctx.Pool)
			dv.d.Install(ctx, j, &dv.out)
			return dv.finish(ctx, acts)
		})
	}
}

// chunk is the filler's chunk index and the PG it is in, false if that PG is on another disk.
func (dv *devRep) chunk(index uint32) (core.ChunkID, chunkstore.PGFields, bool) {
	tbl := runTable()
	c := core.ChunkID{Volume: vol, Inode: fillInode, Index: index}
	pg := core.PGID{Pool: 1, Index: core.PGIndexOf(c.Hash(), uint32(len(tbl.Pools[0].PGs)))}
	return c, chunkstore.PGFields{Epoch: tbl.Epoch, PG: pg, Interval: 1}, tbl.Pools[0].PGs[pg.Index].Members[0].Disk == uint32(dv.i)+1
}

// fill has a small disk's filler make its next request, handed the device with no message of the network's.
func (dv *devRep) fill() {
	f, r, now := &dv.fl, dv.r, dv.r.s.Time()
	if !dv.small() || f.busy || !dv.opened || dv.table != r.key() {
		return
	}
	u := chunkstore.Update{Kind: chunkstore.KindWrite, Off: f.off, Len: fillLen, Session: fillSession}
	at := &f.index
	switch {
	case f.full && now >= r.fullTo:
		if f.oldest == f.index || dv.d.Store().Fill()+roomBlocks <= dv.limit() {
			if now >= r.refillAt {
				r.refillAt = now + core.Tick(r.fillRng.Below(uint64(roomFor)))
			}
			f.full, f.at = false, r.refillAt
			r.grant()
			return
		}
		at, u.Kind, u.Off, u.Len, u.Shard = &f.oldest, chunkstore.KindPunch, 0, core.ChunkSize, fillShard
	case now < f.at:
		return
	case f.full:
		u.Len = core.BlockSize
	}
	var here bool
	if u.Chunk, u.PG, here = dv.chunk(*at); !here {
		*at++
		return
	}
	f.id++
	f.busy, f.deleting, f.n = true, u.Kind == chunkstore.KindPunch, u.Len
	u.ID, u.Oldest = f.id, uint64(f.id)
	r.s.Node(devAt(dv.i).Node).Call(dv.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		buf := core.NoBuf
		if !f.deleting {
			var err error
			if buf, err = ctx.Pool.AllocZeroed(int(f.n)); err != nil {
				f.busy, f.at = false, now+fillGap
				return acts
			}
		}
		ev := core.Event{Kind: core.EvNetRecv, Peer: fillPeer}
		if err := chunkstore.Attach(ctx.Pool, &ev.Msg, chunkstore.AppendUpdate(nil, &u), buf); err != nil {
			panic(err)
		}
		dv.sum(ctx)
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
	f, r, now := &dv.fl, dv.r, dv.r.s.Time()
	frame, data := chunkstore.Frame(ctx.Pool, &a.Msg)
	var rp chunkstore.Response
	if err := chunkstore.DecodeResponse(frame, data, &rp); err != nil {
		panic(err)
	}
	f.busy = false
	switch {
	case rp.Status == chunkstore.StatusOK && f.deleting:
		f.oldest++
	case rp.Status == chunkstore.StatusOK:
		if f.off += f.n; f.off+fillLen > core.ChunkSize {
			f.off, f.index = 0, f.index+1
		}
	default:
		f.at = now + fillGap
		if rp.Status == chunkstore.StatusNoSpace && !f.full {
			if now >= r.fullTo {
				r.fullTo = now + core.Tick(r.fillRng.Below(uint64(fullFor)))
			}
			f.full, f.fills = true, f.fills+1
			r.grant()
		}
	}
	return true
}

// grant has each running daemon's next heartbeat answered with the grant of room, as a disk of the
// pool filled or gave room back.
func (r *fsRun) grant() {
	r.beats++
	r.tape.Record(0, 0, 0, "a small disk filled or gave room back: each daemon's grant is %d blocks", r.room())
	for _, d := range r.ds {
		if d.grants != nil {
			b := meta.SessionBeat{Request: 1 + r.beats}
			d.grants.Beat(&b)
			d.grants.Answer(&meta.SessionAnswer{Request: b.Request, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: 1, Grant: r.room()}}})
		}
	}
}

// room is the grant the control plane gives a daemon now, in blocks: none while a disk of the pool is
// at its write_limit, so its writes go through.
func (r *fsRun) room() uint64 {
	if slices.ContainsFunc(r.devs[:], func(dv *devRep) bool { return dv.fl.full }) {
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
	d.unanswered[d.upd.ID] = chunkWrite{uint64(d.upd.Chunk.Inode), from, from + uint64(d.upd.Len), d.upd.Session}
}

// heardFull notes a small disk's refusal for space, one it had reason to make, of a write the daemon
// awaits the answer of, as the daemon hears of it: a resend may land though an answer the network
// dropped refused it. Of one a device took it notes how far it reaches, for takeBack.
func (d *daemon) heardFull(ev *core.Event) {
	r, i := d.r, int(ev.Peer.Node)-int(devAt(0).Node)
	if ev.Kind != core.EvNetRecv || i < 0 || i >= len(r.devs) || r.fillRng == nil {
		return
	}
	frame, data := chunkstore.Frame(d.ctx.Pool, &ev.Msg)
	if chunkstore.DecodeResponse(frame, data, &d.rp) != nil || d.rp.Kind != chunkstore.KindReply || d.rp.Status == chunkstore.StatusRefused {
		return
	}
	w, ok := d.unanswered[d.rp.ID]
	delete(d.unanswered, d.rp.ID)
	if ok && d.rp.Status == chunkstore.StatusOK {
		for _, pr := range d.procs {
			if pr.ino == w.ino {
				pr.took = max(pr.took, int64(w.to))
			}
		}
	}
	if !ok || d.rp.Status != chunkstore.StatusNoSpace || !r.devs[i].small() || !r.atLimit[sentWrite{d.k, w.session, d.rp.ID}] {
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

// toldNothing reports whether op, pr's last call, a write a full disk refused, told of no loss: a mount tells one only
// as a WRITE that landed goes on as its FSYNC (syncWrite), and none of the call's did. The next sync has to tell it.
func (pr *runProc) toldNothing(op sim.Op) bool {
	return pr.took == 0 && op.Output[0] == uint64(ENOSPC) && pr.d.r.refusedThrough(pr.d.k, op)
}

// takeBack takes the bytes of pr's last call, a write or copy a full disk refused, out of what its file
// may reach, but for those of its WRITEs the devices took, which stay: each commits by itself. So do
// the bytes it returned short of the refusal, which the mount may have buffered.
func (pr *runProc) takeBack(op sim.Op) {
	reached, at := pr.d.r.sizes, op.Input[1]
	if op.Input[0]&0xff == sim.FileCopy {
		reached, at = pr.d.r.copied, op.Input[3]
	}
	reached[pr.ino] = max(pr.reach, pr.took)
	if n := op.Output[1]; n > 0 {
		reached[pr.ino] = max(reached[pr.ino], int64(at+n))
	}
}

// goOn has pr, whose last write a full disk refused and takeBack took back, write on to where its file may
// reach, most of which a full disk takes as overwrites, and no further, rather than send the refused write
// until the disk gives room back. It covers all of that, as close-to-open takes a closed writer to have
// written all its file holds: WRITEs that landed of this call, or of one a crash left unanswered, are in it.
func (pr *runProc) goOn(op sim.Op) {
	if op.Input[0]&0xff == sim.FileWrite {
		pr.size = max(pr.written, pr.d.r.sizes[pr.ino])
	}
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

// fullTally counts, over a test's runs with a small disk, those whose disk filled, the writes that
// succeeded after the run's first refusal, the writes that sync and the copies refused and the stores' jobs.
type fullTally struct {
	small, filled, after, synced, copies, jobs int
}

func (n *fullTally) add(r *fsRun) {
	if r.fillRng == nil {
		return
	}
	n.small, n.jobs = n.small+1, n.jobs+r.jobs
	if slices.ContainsFunc(r.devs[:], func(dv *devRep) bool { return dv.fl.fills > 0 }) {
		n.filled++
	}
	for _, op := range r.hist.Ops() {
		if !op.Done || len(r.throughs) == 0 || op.Invoke < r.throughs[0].at {
			continue
		}
		switch kind, errno := op.Input[0]&0xff, int32(op.Output[0]); {
		case kind == sim.FileWrite && errno == 0:
			n.after++
		case sim.Syncs(op) && errno == int32(ENOSPC) && r.refusedThrough(r.nodeOf[op.Client], op):
			n.synced++
		case kind == sim.FileCopy && errno == int32(ENOSPC):
			n.copies++
		}
	}
}

// met reports whether each run with a small disk filled one and ran 4 jobs on average, and they had, after a refusal, at least
// this many writes that succeeded, writes that sync refused and copies refused: a run that a full disk stops hides bugs.
func (n *fullTally) met(after, synced, copies int) bool {
	return n.small > 0 && n.filled == n.small && n.jobs >= 4*n.small && n.after >= after && n.synced >= synced && n.copies >= copies
}

// meet has a test's default seeds, which run took, and those from first on meet met.
func (n *fullTally) meet(t *testing.T, first uint64, after, synced, copies int, run func(seed uint64)) {
	t.Helper()
	ok := seeds.Meet(t, first, 15, func() bool { return n.met(after, synced, copies) }, run)
	t.Logf("small disks: %+v", *n)
	if !ok {
		t.Fatalf("small disks: want each filled, 4 jobs a seed, %d writes after a refusal, %d synced writes and %d copies refused", after, synced, copies)
	}
}

// Planted, a write a full disk refused that the mount answers as done breaks close-to-open, as a
// clean close, or the write itself if it syncs, covers bytes no disk holds, and one it fails but counts for the size its next commit
// sets raises the file's size over them. A disk that refuses a write before it reaches its write_limit, or
// at it one that adds no data, fails a write for no reason.
func TestPlantedFullDiskBugsFailTheMountsRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		name string
		p    plants
		disk func(r *fsRun)
		seed uint64
		n    int
		inv  string
	}{
		{"refusedAcked", plants{refusedAcked: true}, nil, 2, seeds.For(16, 60), invCloseToOpen},
		{"refusedCounted", plants{refusedCounted: true}, nil, 2, seeds.For(15, 60), invRefusedSize},
		{"refusedSyncAcked", plants{refusedSyncAcked: true}, nil, 2, seeds.For(15, 60), invCloseToOpen},
		{"refuseEarly", plants{}, func(r *fsRun) { r.refuseEarly = true }, 2, seeds.For(15, 60), invErrno},
		{"refuseOver", plants{}, func(r *fsRun) { r.refuseOver = true }, 2, seeds.For(15, 60), invErrno},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newDrawnRun(t, seed, c.p)
			r.writeBack = true
			if c.disk != nil {
				c.disk(r)
			}
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %s: the scan from seed %d broke no %q", c.name, c.seed, c.inv)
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
		for _, syncs := range []uint64{0, 1} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}}
			r.hist, r.throughs = sim.NewHistory(r.s, 1), []throughRefusal{c.w}
			pr := &runProc{d: &daemon{r: r}, p: &sim.Process{}, open: true, ino: ino}
			op := sim.Op{Invoke: 20, Complete: 30, Done: true, Input: c.in, Output: [sim.OpWords]uint64{uint64(c.errno), 0, 0, syncs}}
			if got := r.excused(pr, op, c.errno); got != c.wants {
				t.Errorf("%s, syncing %d: excused %v, want %v", c.name, syncs, got, c.wants)
			}
		}
	}
}

// A full disk that refused a WRITE of a call that syncs through a handle whose earlier writes a crash lost may have
// kept the loss from being told, or another WRITE of the call, which landed, told it: the call counts as its report, and
// the handle's next fsync may fail with it still. If none landed it is no report. With no loss, or an ENOSPC no disk of the run gave, that
// fsync has nothing to fail for.
func TestAFullDiskMayLeaveASyncedWritesLossToTheNextSync(t *testing.T) {
	const ino = 0x1c2
	for _, c := range []struct {
		lost, full  bool
		took        int64
		told, again bool
	}{
		{true, true, 1024, true, true},
		{true, true, 0, false, false},
		{true, false, 1024, false, false},
		{false, true, 1024, false, false},
	} {
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}}
		r.hist = sim.NewHistory(r.s, 1)
		d := &daemon{r: r}
		r.ds = []*daemon{d}
		pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, took: c.took}
		d.procs = []*runProc{pr}
		r.s.Advance(20)
		if c.lost {
			r.lose(pr, 0, false)
		}
		pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 4096})
		if c.full {
			r.throughs = []throughRefusal{{0, ino, 0, 1024, 25}}
		}
		r.s.Advance(30)
		pr.p.Errno = int32(ENOSPC)
		r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(ENOSPC), 0, 0, 1})
		if told := pr.lost && r.lostCall(pr); told != c.told || (r.adopt.err != nil) != (c.lost && !c.full) {
			t.Errorf("%+v: the call counts as a report of the loss: %v (%v)", c, told, r.adopt.err)
		}
		pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileFsync | ino<<8})
		r.s.Advance(40)
		r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(EIO)})
		if got := r.excused(pr, r.hist.Ops()[pr.op], int32(EIO)); got != c.again {
			t.Errorf("%+v: the next fsync's EIO excused %v", c, got)
		}
	}
}

// A device refused a flush of a handle's acknowledged bytes, or a crash lost them, and then a full disk refused every WRITE
// of a call that syncs through it, so none went on as the FSYNC that reports the loss. The handle's next fsync still has to:
// one that returns 0 is a loss nobody heard of. A call of which a WRITE landed may have reported it.
func TestARefusedSyncedWriteTellsNoEarlierLoss(t *testing.T) {
	const ino = 0x1c2
	for _, crash := range []bool{false, true} {
		for _, took := range []int64{0, 1024} {
			r := &fsRun{s: sim.New(1, sim.DefaultSettings()), clients: 1, nodeOf: []int{0}, reps: [3]*metaRep{{}, {}, {}}, writeBack: !crash}
			r.hist = sim.NewHistory(r.s, 1)
			d := &daemon{r: r}
			r.ds = []*daemon{d}
			pr := &runProc{d: d, p: &sim.Process{}, open: true, ino: ino, took: took}
			d.procs = []*runProc{pr}
			r.s.Advance(20)
			if crash {
				r.lose(pr, 0, false)
			} else {
				pr.owed = 10
			}
			check := func() {
				if pr.lost {
					r.lostCall(pr)
				}
				if r.writeBack {
					r.lossReported(pr)
				}
			}
			pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileWrite | ino<<8, 0, 4096})
			r.throughs = []throughRefusal{{0, ino, 1024, 2048, 25}}
			r.s.Advance(30)
			pr.p.Errno = int32(ENOSPC)
			r.hist.Complete(pr.op, [sim.OpWords]uint64{uint64(ENOSPC), 0, 0, 1})
			check()
			pr.op = r.hist.Invoke(0, [sim.OpWords]uint64{sim.FileFsync | ino<<8})
			r.s.Advance(40)
			pr.p.Errno = 0
			r.hist.Complete(pr.op, [sim.OpWords]uint64{0})
			check()
			if caught := r.lossErr != nil || r.adopt.err != nil; caught != (took == 0) {
				t.Errorf("lost by a crash %v, WRITEs taken up to %d: the fsync that returned 0 is caught %v", crash, took, caught)
			}
		}
	}
}

// A write a full disk refused lets its file reach past where it did before the call only as far as the
// devices took WRITEs of the call, and its writer writes on to there, over all that may be in the file.
func TestARefusedWriteReachesNoFurtherThanItsWRITEsThatLanded(t *testing.T) {
	const ino = 0x1c2
	for _, c := range []struct {
		name                     string
		reach, took, wrote, want int64
	}{
		{"none landed", 4096, 0, 0, 4096},
		{"its first two landed", 4096, 8192, 0, 8192},
		{"those that landed lie inside the file", 65536, 8192, 0, 65536},
		{"it returned short, its first WRITE buffered", 3848, 0, 248, 4096},
	} {
		r := &fsRun{diskRun: diskRun{copied: map[uint64]int64{ino: 1 << 20}}, sizes: map[uint64]int64{ino: 1 << 20}}
		pr := &runProc{d: &daemon{r: r}, ino: ino, size: 1 << 20, reach: c.reach, took: c.took}
		for kind, reached := range map[uint64]map[uint64]int64{sim.FileWrite: r.sizes, sim.FileCopy: r.copied} {
			op := sim.Op{Input: [sim.OpWords]uint64{kind | ino<<8, 3848, 840, 3848}, Output: [sim.OpWords]uint64{0, uint64(c.wrote)}}
			pr.takeBack(op)
			pr.goOn(op)
			if reached[ino] != c.want {
				t.Errorf("%s, call %d: the file may reach %d, want %d", c.name, kind, reached[ino], c.want)
			}
		}
		if pr.size != c.want {
			t.Errorf("%s: the writer goes on to %d, want %d", c.name, pr.size, c.want)
		}
	}
}

// A daemon notes a refusal only from a small disk that had reason to refuse, of a write it awaits the
// answer of, once.
func TestADaemonNotesARefusalOnlyOfAWriteItAwaits(t *testing.T) {
	for _, c := range []struct {
		name          string
		id            core.RequestID
		status        chunkstore.Status
		blocks        uint64
		reason, wants bool
	}{
		{"refused by a small disk", 7, chunkstore.StatusNoSpace, smallBlocks, true, true},
		{"by a big one", 7, chunkstore.StatusNoSpace, runBlocks, true, false},
		{"another write's, or a granted flush's", 8, chunkstore.StatusNoSpace, smallBlocks, true, false},
		{"done", 7, chunkstore.StatusOK, smallBlocks, true, false},
		{"refused, but not for space", 7, chunkstore.StatusRefused, smallBlocks, true, false},
		{"refused with no reason", 7, chunkstore.StatusNoSpace, smallBlocks, false, false},
	} {
		h := newMount(t, Config{})
		r := &fsRun{s: sim.New(1, sim.DefaultSettings()), diskRun: diskRun{fillRng: core.NewRand(1)}}
		for i := range r.devs {
			r.devs[i] = &devRep{r: r, i: i, blocks: c.blocks}
		}
		if c.reason {
			r.atLimit = map[sentWrite]bool{{0, 5, c.id}: true}
		}
		d := &daemon{r: r, ctx: &h.ctx, unanswered: map[core.RequestID]chunkWrite{}}
		for id, granted := range []bool{7: false, 8: true} {
			d.upd = chunkstore.Update{ID: core.RequestID(id), Session: 5, Chunk: core.ChunkID{Inode: 3}, Len: 8, Granted: granted || id < 7}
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
