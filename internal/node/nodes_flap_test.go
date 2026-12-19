package node

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// flapWriter writes a block to each PG of the run's pool, one write out per PG under node 4's session, the write's ID in its
// data, sending the next one pause after an answer, or the same one again 300 ms after none, as a client does, and adds up how long
// each PG took no write. lost is the first acknowledged write a later answer shows gone; quiet starts no new write.
type flapWriter struct {
	r     *nodesRun
	at    core.NodeID
	table chunkstore.Table
	addr  map[uint32]core.NodeID
	ids   core.RequestID
	pgs   []flapPG
	// session is node 4's, and floor the session table's version once it took that one, which fences what its last one sent.
	session, floor uint64
	bad            map[chunkstore.Status]int
	pause          core.Tick
	lost           error
	quiet          bool
}

type flapPG struct {
	chunk core.ChunkID
	// id is the write out, 0 for none, read whether a read of the chunk is out instead, and acked and version the last one acknowledged.
	id, acked   core.RequestID
	read        bool
	version     uint64
	buf         core.IOBuf
	next, okAt  core.Tick
	oks         int
	stall, long core.Tick
}

// flapGap is the pause between two acknowledged writes of a PG that counts as a stall.
const flapGap = 500_000

// flapPause is a PG's pause between an answer and its next write.
const flapPause = 100_000

type metaDisk = meta.DiskEntry

func (w *flapWriter) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if ev.Kind == core.EvNetRecv {
		frame, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
		var rp chunkstore.Response
		if chunkstore.DecodeResponse(frame, data, &rp) == nil {
			w.answer(ctx, &rp, &ev.Msg)
		}
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
	}
	return acts
}

func (w *flapWriter) answer(ctx *core.Context, rp *chunkstore.Response, m *core.Msg) {
	now := w.r.s.Time()
	for i := range w.pgs {
		p := &w.pgs[i]
		if p.id != rp.ID {
			continue
		}
		if rp.Status != chunkstore.StatusOK {
			w.bad[rp.Status]++
			p.next = min(p.next, now+w.pause)
			return
		}
		switch {
		case p.read:
			if got := core.RequestID(binary.LittleEndian.Uint64(ctx.Pool.Bytes(m.Buf))); got != p.acked {
				w.lose(fmt.Errorf("at %d PG %d reads write %d, its last acknowledged is %d", now, i, got, p.acked))
			}
		case rp.Version <= p.version:
			w.lose(fmt.Errorf("at %d PG %d acknowledges write %d at version %d, not past write %d's %d", now, i, rp.ID, rp.Version, p.acked, p.version))
		}
		if !p.read {
			p.acked, p.version = p.id, rp.Version
			w.r.s.Detach(w.at.Node, p.buf)
			w.ok(p, now)
			p.oks++
		}
		// Each acknowledged write is read back before the next overwrites its block.
		if p.read {
			p.id, p.read, p.next = 0, false, now+w.pause
			return
		}
		w.ids++
		p.id, p.read, p.next = w.ids, true, now
	}
}

func (w *flapWriter) lose(err error) {
	if w.lost == nil {
		w.lost = err
	}
}

func (w *flapWriter) ok(p *flapPG, now core.Tick) {
	if gap := now - p.okAt; p.okAt != 0 && gap > flapGap {
		p.stall += gap
		p.long = max(p.long, gap)
	}
	p.okAt = now
}

// step sends what is due.
func (w *flapWriter) step() {
	now := w.r.s.Time()
	if l := w.r.leader(); l >= 0 {
		c := w.r.vs[l].h.Control()
		if c.Table().Epoch > w.table.Epoch {
			w.table = *c.Table()
			c.EachDisk(func(d metaDisk) { w.addr[d.ID] = core.NodeID{Node: d.Node, Loop: uint32(d.Device&0xff) + 1} })
		}
	}
	if n := w.r.ns[0].nl.N; n != nil && n.sess != nil && n.sess.Session() != 0 && n.sess.Session() != w.session {
		l := w.r.leader()
		if l < 0 {
			return
		}
		w.session, w.floor = n.sess.Session(), w.r.vs[l].h.Control().SessionTable().Version
		for i := range w.pgs {
			if p := &w.pgs[i]; p.id != 0 && !p.read {
				w.r.s.Detach(w.at.Node, p.buf)
				p.id = 0
			}
		}
	}
	oldest := w.ids + 1
	for i := range w.pgs {
		if p := &w.pgs[i]; p.id != 0 {
			oldest = min(oldest, p.id)
		}
	}
	for i := range w.pgs {
		p := &w.pgs[i]
		if now < p.next || p.id == 0 && (w.quiet || w.ids+1-oldest > chunkstore.RequestWindow) {
			continue
		}
		p.next = now + 300_000
		if p.id == 0 {
			w.ids++
			p.id = w.ids
		}
		w.send(core.PGID{Pool: runPool, Index: uint32(i)}, p, min(oldest, p.id))
	}
}

// check reads every PG's chunk back once no write is out.
func (w *flapWriter) check() {
	for i := range w.pgs {
		w.ids++
		w.pgs[i].id, w.pgs[i].read, w.pgs[i].next = w.ids, true, 0
	}
}

// idle reports whether nothing is out.
func (w *flapWriter) idle() bool {
	return !slices.ContainsFunc(w.pgs, func(p flapPG) bool { return p.id != 0 })
}

func (w *flapWriter) send(pg core.PGID, p *flapPG, oldest core.RequestID) {
	e := w.table.Entry(pg)
	k := slices.IndexFunc(e.Members, func(m chunkstore.Member) bool { return m.Mark == chunkstore.MarkUp })
	if k < 0 {
		return
	}
	fields := chunkstore.PGFields{Epoch: w.table.Epoch, PG: pg, Interval: e.Interval}
	u := chunkstore.Update{Kind: chunkstore.KindWrite, ID: p.id, Oldest: uint64(oldest), PG: fields, Session: w.session, Floor: w.floor, Incarnation: 1, Chunk: p.chunk, Len: core.BlockSize}
	to := w.addr[e.Members[k].Disk]
	w.r.s.Node(w.at.Node).Call(w.at, func(ctx *core.Context, acts []core.Action) []core.Action {
		a := core.Action{Kind: core.ActNetSend, Peer: to}
		if p.read {
			a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendRead(nil, &chunkstore.Read{ID: p.id, PG: fields, Chunk: p.chunk, Len: core.BlockSize, Floor: w.floor})))
			return append(acts, a)
		}
		a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendUpdate(nil, &u)))
		if p.buf == core.NoBuf {
			var err error
			if p.buf, err = ctx.Pool.AllocZeroed(core.BlockSize); err != nil {
				w.r.t.Fatal(err)
			}
		}
		binary.LittleEndian.PutUint64(ctx.Pool.Bytes(p.buf), uint64(p.id))
		a.Msg.Buf = p.buf
		return append(acts, a)
	})
}

type flapResult struct {
	stall, long                core.Tick
	changes, terms, downs, oks int
	stalls                     int
	held, damped               core.Tick
	log                        []string
}

// newFlapRun is a nodes run whose 3-copy pool takes writes, w its writer, past its first five of each PG once run steps it.
func newFlapRun(t *testing.T, seed uint64) (*nodesRun, *flapWriter) {
	r := newNodesRun(t, seed, loopPlants{})
	r.noMount = true
	for i, n := range devicesOn {
		for k := range n {
			r.s.Node(uint32(firstStore + i)).Disk(k).SetSlow(1)
		}
	}
	if err := r.setup(); err != nil {
		t.Fatal(err)
	}
	r.rep3()
	if err := r.settle(); err != nil {
		t.Fatal(err)
	}
	w := &flapWriter{r: r, addr: map[uint32]core.NodeID{}, bad: map[chunkstore.Status]int{}, pause: flapPause}
	r.s.AddNode(runClock, nil, func(n *sim.Node) { w.at = n.Start(w, nil) })
	p := r.vs[r.leader()].h.Control().Table().Pools[0]
	for i := range p.PGs {
		for x := uint32(0); ; x++ {
			ch := core.ChunkID{Volume: 1, Inode: 7, Index: x}
			if core.PGIndexOf(ch.Hash(), uint32(len(p.PGs))) == uint32(i) {
				w.pgs = append(w.pgs, flapPG{chunk: ch, buf: core.NoBuf})
				break
			}
		}
	}
	return r, w
}

// runFlap runs a 3-copy pool under writes for dur while a drive, storage disk 0 of node 4 and the disks of
// the voters in under(), hangs for hang out of every every.
func runFlap(t *testing.T, seed uint64, under func(r *nodesRun) []int, hang, every, dur core.Tick) flapResult {
	r, w := newFlapRun(t, seed)
	var res flapResult
	was, term, at := true, uint64(0), r.s.Time()
	look := func() {
		w.step()
		l := r.leader()
		if l < 0 {
			return
		}
		c := r.vs[l].h.Control()
		if x := r.vs[l].h.Shard().Raft().Term(); x != term {
			term = x
			res.terms++
			res.log = append(res.log, fmt.Sprintf("%.1f term %d voter %d", float64(r.s.Time())/1e6, x, l+1))
		}
		c.EachDisk(func(d metaDisk) {
			if d.Node == firstStore {
				if st, down := c.Detector().Down(d.ID); down {
					res.held += r.s.Time() - at
					if st.Damped {
						res.damped += r.s.Time() - at
					}
				}
				at = r.s.Time()
				if d.Up != was {
					was = d.Up
					res.changes++
					if !d.Up {
						res.downs++
					}
					st, _ := c.Detector().Down(d.ID)
					res.log = append(res.log, fmt.Sprintf("%.1f disk %d up %v %+v", float64(r.s.Time())/1e6, d.ID, d.Up, st))
				}
			}
		})
	}
	run := func(d core.Tick) {
		end := r.s.Time() + d
		for r.s.Time() < end && !r.stopped() {
			r.step()
			look()
		}
	}
	run(5_000_000)
	for i := range w.pgs {
		if w.pgs[i].oks < 5 {
			t.Fatalf("PG %d took %d writes before the stalls: refusals %v", i, w.pgs[i].oks, w.bad)
		}
		w.pgs[i].stall, w.pgs[i].long = 0, 0
	}
	end := r.s.Time() + dur
	for r.s.Time() < end {
		vs := under(r)
		set := func(on bool) {
			r.s.Node(firstStore).Disk(0).Hang(on)
			for _, v := range vs {
				r.s.Node(uint32(v) + firstVoter).Disk(0).Hang(on)
			}
		}
		res.log = append(res.log, fmt.Sprintf("%.1f hang", float64(r.s.Time())/1e6))
		set(true)
		res.stalls++
		run(hang)
		set(false)
		run(every - hang)
	}
	if r.stopped() || w.lost != nil {
		t.Fatal(r.inv.Check(), w.lost)
	}
	for i := range w.pgs {
		p := &w.pgs[i]
		w.ok(p, r.s.Time())
		res.stall += p.stall
		res.long = max(res.long, p.long)
		res.oks += p.oks
	}
	res.stall /= core.Tick(len(w.pgs))
	return res
}

// One drive under a group's only voter (every voter here, as the nodes run stands for one) and a storage
// disk, which hangs for 3 s every 15 s: each stall ends the leader's lease, so a new term's detector takes the
// disk over each time. From the second stall within flap_window the disk counts as failed and stays out for
// slow_disk_window (docs/design/failure-detection.md), so the PGs' writes wait out two of the four stalls at most.
func TestADriveThatStallsItsOnlyVoterTooStaysOutFromItsSecondStall(t *testing.T) {
	t.Parallel()
	const hang, every, stalls = 3_000_000, 15_000_000, 4
	r := runFlap(t, 1, func(*nodesRun) []int { return []int{0, 1, 2} }, hang, every, stalls*every)
	t.Logf("writes stalled %.1f s a PG in %d stalls, %d down marks, %d leader changes", float64(r.stall)/1e6, r.stalls, r.downs, r.terms-1)
	if r.stall > 2*(hang+2_000_000) {
		t.Fatalf("a PG's writes stalled %.1f s in %d stalls of %.0f s, the disk marked down %d times over %d leader changes: no leader remembers the last stall",
			float64(r.stall)/1e6, r.stalls, float64(hang)/1e6, r.downs, r.terms-1)
	}
}

// metaOwner is the storage node whose device leads a metadata group, or 0.
func (r *nodesRun) metaOwner() uint32 {
	for _, sr := range r.ns {
		for _, dm := range sr.dms {
			if dm.dl.D == nil {
				continue
			}
			for _, a := range dm.dl.D.metas {
				if a != nil && a.Err() == nil && a.Shard() != nil && a.Shard().Raft().Leader() == a.ReplicaID() {
					return sr.id
				}
			}
		}
	}
	return 0
}

// A flap run's writer writes under node 4's session with no mount to answer a metadata group's new
// owner, which asks the control plane to evict every session that does not re-register: its session
// outlives the takeover, as a fenced one would stall every PG's writes on no fault of the run's.
func TestAFlapRunsSessionOutlivesAMetadataTakeover(t *testing.T) {
	r, w := newFlapRun(t, 1)
	run := func(d core.Tick) {
		for end := r.s.Time() + d; r.s.Time() < end && !r.stopped(); {
			r.step()
			w.step()
		}
	}
	run(2_000_000)
	owner, session := r.metaOwner(), w.session
	if owner == 0 || session == 0 {
		t.Fatalf("no metadata owner (%d) or session (%d) to start from", owner, session)
	}
	for i := range r.ns {
		if id := r.ns[i].id; id != owner {
			r.s.Partition(owner, id, false)
			r.cuts = append(r.cuts, cut{owner, id, r.s.Time() + 10_000_000})
		}
	}
	run(12_000_000)
	if o := r.metaOwner(); o == owner || o == 0 {
		t.Fatalf("the metadata group's owner stayed on node %d, now %d", owner, o)
	}
	run(40_000_000)
	if r.stopped() || w.lost != nil {
		t.Fatal(r.inv.Check(), w.lost)
	}
	if w.session != session {
		t.Errorf("the writer's session %d gave way to %d, its writes refused %d times", session, w.session, w.bad[chunkstore.StatusRefused])
	}
}
