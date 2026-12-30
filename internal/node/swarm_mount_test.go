package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const swarmWriteBack = 8 << 20

// swarmMount is one of the swarm run's mounts: a client daemon with a holder, its kernel and the
// processes on it. A killed daemon's successor adopts the kernel's mount once the holder held it; a
// machine's death, or a kill before that, ends the kernel and its processes, and the next start mounts
// anew with new processes.
type swarmMount struct {
	*simMount
	w  *swarmRun
	k  int
	sr *storeRep
	// procs are the kernel's processes; one that does nothing more leaves its place to a new kernel's.
	procs []*swarmProc
	// held is set once the holder holds the mount, st the state its daemon last wrote.
	held bool
	st   struct {
		session, floor uint64
		params         fuseproto.Params
		handles        []fsclient.Handle
		locks          []fsclient.Lock
		sleep          fsclient.Sleep
		sent           []fsclient.FirstSent
		appends        []fsclient.Append
		unreported     []fsclient.Unreported
	}
	// lossWindows excuse a read or fsync through a handle opened after the loss.
	lossWindows
	// session is the mount's session, leaseEnd when, on the node's CLOCK_BOOTTIME, its lease surely
	// still runs, and leaves each time the mount left a session or its lease ran out.
	session  uint64
	leaseEnd core.Tick
	// leaseReal is leaseEnd in the run's time, which passes while a stopped node's clock stands.
	leaseReal core.Tick
	leaves    []core.Tick
	// woke is each time the mount's node resumed from a stop.
	woke []core.Tick
	// took is each time the mount took a session after one it left, whose locks its processes may still rely on.
	took []core.Tick
	// adoptions counts the starts that adopted the mount, and lapsed those of them that took a new
	// session; resumed is set from one until its session's first renewal.
	adoptions, lapsed int
	// adopted is when each did.
	adopted []core.Tick
	resumed bool
	// lost are the file handles an adopted state listed Lost: writes the daemon had answered died with
	// it, which their next fsync or close reports; lostAt is when each such handle's file was last adopted,
	// whose READs through any cached handle fail EIO until every one has reported.
	lost   map[uint64]bool
	lostAt map[uint64]core.Tick
	// writing is the chunk of each write sent and not yet answered.
	writing map[core.RequestID]core.ChunkID
	upd     chunkstore.Update
	rp      chunkstore.Response
}

// sent notes the losses the mount holds, the reads that meet an unfound chunk and the chunk writes of its output.
func (m *swarmMount) sent(c *core.Context) {
	m.see(m.g, m.w.s.Time())
	for _, p := range m.procs {
		if p.op >= 0 && p.p.Busy() && m.w.unfoundDown(m.w.hist.Ops()[p.op]) {
			p.unfound = p.op + 1
		}
	}
	for i := range m.out.Actions {
		a := &m.out.Actions[i]
		if a.Kind != core.ActNetSend || a.Msg.Group() {
			continue
		}
		frame, data := chunkstore.Frame(c.Pool, &a.Msg)
		if k, err := chunkstore.Peek(frame); err == nil && k == chunkstore.KindWrite && chunkstore.DecodeUpdate(frame, data, &m.upd) == nil {
			m.writing[m.upd.ID] = m.upd.Chunk
		}
	}
}

// answered notes a device's answer to a chunk write.
func (m *swarmMount) answered(c *core.Context, ev *core.Event) {
	if ev.Kind != core.EvNetRecv || ev.Msg.Group() {
		return
	}
	frame, data := chunkstore.Frame(c.Pool, &ev.Msg)
	if chunkstore.DecodeResponse(frame, data, &m.rp) != nil || m.rp.Kind != chunkstore.KindReply {
		return
	}
	switch c, ok := m.writing[m.rp.ID]; {
	case !ok:
	case m.rp.Status == chunkstore.StatusOK:
		m.w.acked[chunkstore.ChunkVersion{Chunk: c, Version: m.rp.Version}] = true
		delete(m.writing, m.rp.ID)
	}
}

func (m *swarmMount) newKernel() {
	n := m.w.s.Node(m.node)
	m.kern = sim.NewMount(func() core.Tick { return n.Clock().Read(m.w.s.Time()).Mono }, m.w.hist)
	m.procs = m.w.newProcs(m)
	m.held, m.mounted, m.session, m.leaseEnd, m.resumed = false, false, 0, 0, false
	m.leaves, m.lost, m.lostAt = append(m.leaves, m.w.s.Time()), map[uint64]bool{}, map[uint64]core.Tick{}
	m.lossWindows = lossWindows{}
}

func (m *swarmMount) start(sr *storeRep, n *sim.Node, l0 core.NodeID) {
	m.sr, m.node, m.frames = sr, n.ID(), nil
	m.g = fsclient.NewMount(fsclient.Config{Volume: 1, Mount: uint32(m.k) + 1, SlotLimit: 1 << 20}, n.Fork().Uint64())
	// A restarted daemon adopts within its first step.
	m.w.planted()
	sr.nl.WriteBack, sr.nl.Holder = m.w.draw.writeBack, true
	if !m.held {
		m.newKernel()
	}
	n.AddActor(l0, &mountServer{m.simMount, sr})
	for _, p := range m.procs {
		n.AddActor(l0, p)
	}
}

// adopt has a start take back the mount its predecessor left with the holder, as fuse.Daemon.Adopt does.
func (m *swarmMount) adopt(ctx *core.Context, acts []core.Action) []core.Action {
	if !m.sr.nl.Taking() || !m.held {
		return acts
	}
	inc := Incarnation(ctx)
	m.g.Resume(m.st.session, inc, m.st.params, m.st.handles, m.st.locks, m.st.floor)
	m.g.ResumeSleep(m.st.sleep)
	m.g.ResumeFirstSent(slices.Clone(m.st.sent))
	m.g.ResumeAppends(slices.Clone(m.st.appends))
	m.g.ResumeUnreported(slices.Clone(m.st.unreported))
	for _, h := range m.st.handles {
		if h.Lost {
			m.lost[h.Fh], m.lostAt[h.Ino] = true, m.w.s.Time()
		}
	}
	m.adoptions, m.adopted, m.resumed, m.leaseEnd = m.adoptions+1, append(m.adopted, m.w.s.Time()), true, 0
	if err := m.kern.Write(fuseproto.AppendResend(nil)); err != nil {
		m.tb.Fatal(err)
	}
	acts = m.serve(m.ctx(ctx), acts, -1)
	m.sr.nl.Adopt(m.st.session, inc)
	return acts
}

func (m *swarmMount) before(*core.Context, *core.Event) {}

func (m *swarmMount) done(ctx *core.Context) {
	p := &m.sr.nl
	for i := 0; i < len(p.Steps); i++ {
		switch p.Steps[i] {
		case StepAttach:
			m.mounted = true
		case StepHold:
			m.writeState()
			m.held = true
			p.HoldDone(ctx, nil)
		case StepStop, StepRelease:
			m.w.fail(fmt.Errorf("at %d mount %d's process stops: %v", m.w.s.Time(), m.k, p.Err))
		}
	}
	p.Steps = p.Steps[:0]
	m.drain()
}

func (m *swarmMount) writeState() {
	m.st.session, m.st.floor = m.g.Session(), 0
	m.st.params, _ = m.g.Params()
	m.st.handles, m.st.sleep = m.g.Handles(m.st.handles[:0]), m.g.Sleep()
	m.st.sent, m.st.appends = m.g.FirstSent(m.st.sent[:0]), m.g.Appends(m.st.appends[:0])
	m.st.unreported = m.g.Unreported(m.st.unreported[:0])
	if m.st.locks = m.g.Locks(m.st.locks[:0]); len(m.st.locks) > 0 {
		m.st.floor = m.g.LockFloor()
	}
}

// noteSession notes the session handed to the mount. A successor's is handed with no lease until its
// first renewal, which ends nothing the mount relied on.
func (m *swarmMount) noteSession(ctx *core.Context, id uint64, left core.Tick) {
	if other := id != 0 && m.session != 0 && id != m.session; other || left == 0 && m.leaseEnd != 0 {
		m.leaves = append(m.leaves, m.w.s.Time())
		if other {
			m.took = append(m.took, m.w.s.Time())
		}
		if other && m.resumed {
			m.lapsed++
		}
	}
	m.leaseEnd = 0
	if id != 0 {
		m.session = id
	}
	if left > 0 {
		m.leaseEnd, m.leaseReal, m.resumed = ctx.Now+left/4*3, m.w.s.Time()+left/4*3, false
	}
}

// relies reports whether the mount held its session, its lease running, from from until now.
func (m *swarmMount) relies(from core.Tick) bool {
	now := m.w.s.Time()
	return !m.left(from) && m.w.s.Node(m.node).Clock().Read(now).Boot < m.leaseEnd
}

// left reports whether the mount left a session or its lease ran out since from. A node that stands still or whose daemon is
// down says so only once it goes on, and its clock may stand too, so there the run's time counts the lease.
func (m *swarmMount) left(from core.Tick) bool {
	if (m.resumed || m.leaseEnd != 0 && !m.w.awake(m.node)) && m.w.s.Time() >= m.leaseReal {
		return true
	}
	return len(m.leaves) > 0 && m.leaves[len(m.leaves)-1] >= from
}

// Resumed notes the resume of the mount's node from a stop.
func (m *swarmMount) Resumed(ctx *core.Context, acts []core.Action) []core.Action {
	m.woke = append(m.woke, m.w.s.Time())
	return m.simMount.Resumed(ctx, acts)
}

// dropsAttrs reports whether op is a read whose attribute request failed errno EIO as its node resumed from a stop meanwhile: the mount
// drops the kernel's attributes then, as dropped says of this file's, and an older request's answer would have the kernel read on with old pages (Mount.Resumed).
func (m *swarmMount) dropsAttrs(op sim.Op, errno int32, dropped bool) bool {
	return dropped && op.Input[0]&0xff == sim.FileRead && errno == int32(fsclient.EIO) && slices.ContainsFunc(m.woke, func(t core.Tick) bool { return t >= op.Invoke && t <= op.Complete })
}

// refuses reports whether op, a change, ran while a process of the mount relied on a lock it asked for under a session the
// mount had left: until that process's unlock or close, the mount answers every process's changes EIO.
func (m *swarmMount) refuses(op sim.Op) bool {
	switch op.Input[0] & 0xff {
	case sim.FileCreate, sim.FileUnlink, sim.FileRename, sim.FileLink, sim.FileWrite, sim.FileAppend, sim.FileTruncate, sim.FilePunch:
	default:
		return false
	}
	for _, p := range m.procs {
		var asked core.Tick
		for _, o := range m.w.hist.Ops() {
			if o.Client != p.client || o.Invoke > op.Complete {
				continue
			}
			switch kind := o.Input[0] & 0xff; {
			case kind == sim.FileLock && o.Input[1] == 1:
				asked = o.Invoke
			case (kind == sim.FileLock || kind == sim.FileClose) && o.Done && o.Complete < op.Invoke:
				asked = 0
			}
		}
		if asked != 0 && slices.ContainsFunc(m.took, func(t core.Tick) bool { return t >= asked && t <= op.Complete }) {
			return true
		}
	}
	return false
}

// unfoundDown reports whether read op touches a chunk its primary left unfound at a version no up member can serve, while a
// member is down: the copy on that disk may be newer and acknowledged, so the read fails EIO until it is back. A version
// acknowledged and lost fails the run at its end.
func (w *swarmRun) unfoundDown(op sim.Op) bool {
	if op.Input[0]&0xff != sim.FileRead {
		return false
	}
	for at := op.Input[1] / core.ChunkSize; at <= (op.Input[1]+max(op.Input[2], 1)-1)/core.ChunkSize; at++ {
		if w.unfoundIn(op.Input[0]>>8, at) {
			return true
		}
	}
	return false
}

// unfoundIn is unfoundDown of chunk at of file ino, by the primary's own table, as no voter may lead.
func (w *swarmRun) unfoundIn(ino, at uint64) bool {
	c := core.ChunkID{Volume: 1, Inode: core.InodeID(ino), Index: uint32(at)}
	disks := map[uint32]*Device{}
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			if d := dm.dl.D; d != nil && d.Replica() != nil {
				disks[d.Replica().Disk()] = d
			}
		}
	}
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			d := dm.dl.D
			if d == nil || d.Replica() == nil || len(d.Replica().Table().Pools) == 0 {
				continue
			}
			pgs := d.Replica().Table().Pools[0].PGs
			pg := core.PGID{Pool: runPool, Index: core.PGIndexOf(c.Hash(), uint32(len(pgs)))}
			for _, k := range d.Replica().UnfoundKept(pg, nil) {
				if k.Chunk != c || w.ackedAbove(k) {
					continue
				}
				down, source := false, false
				for _, m := range pgs[pg.Index].Members {
					if m.Mark == chunkstore.MarkDown {
						down = true
					} else if o := disks[m.Disk]; o != nil {
						whole := o.Store().Whole(runPool, c)
						ch, _ := o.Store().Index().Chunk(runPool, c)
						source = source || whole == k.Version || whole > k.Version && (ch.ListedIn == 0 || ch.Listed != k.Version)
					}
				}
				if down && !source {
					return true
				}
			}
		}
	}
	return false
}

// ackedAbove reports whether a write above version k of its chunk was acknowledged.
func (w *swarmRun) ackedAbove(k chunkstore.ChunkVersion) bool {
	for a := range w.acked {
		if a.Chunk == k.Chunk && a.Version > k.Version {
			return true
		}
	}
	return false
}

// calling reports whether a process of the mount waits for a call.
func (m *swarmMount) calling() bool {
	for _, p := range m.procs {
		if p.p.Busy() {
			return true
		}
	}
	return false
}

// A read may fail EIO for its attribute request only if its node resumed from a stop during it.
func TestAReadFailsForItsAttributesOnlyOverAResume(t *testing.T) {
	m := &swarmMount{woke: []core.Tick{300}}
	for _, c := range []struct {
		name     string
		kind     uint64
		from, to core.Tick
		errno    int32
		dropped  bool
		ok       bool
	}{
		{"over the resume", sim.FileRead, 100, 500, int32(fsclient.EIO), true, true},
		{"its file's attributes kept", sim.FileRead, 100, 500, int32(fsclient.EIO), false, false},
		{"its attributes came", sim.FileRead, 100, 500, 0, true, false},
		{"begun after it", sim.FileRead, 310, 500, int32(fsclient.EIO), true, false},
		{"ended before it", sim.FileRead, 100, 290, int32(fsclient.EIO), true, false},
		{"a write", sim.FileWrite, 100, 500, int32(fsclient.EIO), true, false},
	} {
		if got := m.dropsAttrs(sim.Op{Invoke: c.from, Complete: c.to, Input: [sim.OpWords]uint64{c.kind}}, c.errno, c.dropped); got != c.ok {
			t.Errorf("%s: excused %t", c.name, got)
		}
	}
}
