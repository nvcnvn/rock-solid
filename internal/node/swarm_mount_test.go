package node

import (
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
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

// sent notes the losses the mount holds and the chunk writes of its output.
func (m *swarmMount) sent(c *core.Context) {
	m.see(m.g, m.w.s.Time())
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
	if m.leaseEnd != 0 && !m.w.awake(m.node) && m.w.s.Time() >= m.leaseReal {
		return true
	}
	return len(m.leaves) > 0 && m.leaves[len(m.leaves)-1] >= from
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

// unfoundDown reports whether read op touches a chunk its primary left unfound at a version no disk up at the leader holds whole,
// while one is down: the copy on that disk may be newer and acknowledged, so the read fails EIO until it is back. A version
// lost for good fails the run at its end.
func (w *swarmRun) unfoundDown(op sim.Op) bool {
	l := w.nodesRun.leader()
	if op.Input[0]&0xff != sim.FileRead || l < 0 {
		return false
	}
	disks := w.vs[l].h.Control().Disks()
	if !slices.ContainsFunc(disks, func(d meta.DiskEntry) bool { return !d.Up }) {
		return false
	}
	var kept []chunkstore.ChunkVersion
	var up []*Device
	for _, sr := range w.ns {
		for _, dm := range sr.dms {
			d := dm.dl.D
			if d == nil || d.Replica() == nil || !slices.ContainsFunc(disks, func(e meta.DiskEntry) bool { return e.Log == d.log && e.Up }) {
				continue
			}
			up = append(up, d)
			for pg := range w.pgs {
				kept = d.Replica().UnfoundKept(core.PGID{Pool: runPool, Index: pg}, kept)
			}
		}
	}
	ino, first, last := op.Input[0]>>8, op.Input[1]/core.ChunkSize, (op.Input[1]+max(op.Input[2], 1)-1)/core.ChunkSize
	return slices.ContainsFunc(kept, func(k chunkstore.ChunkVersion) bool {
		at := uint64(k.Chunk.Index)
		return uint64(k.Chunk.Inode) == ino && first <= at && at <= last &&
			!slices.ContainsFunc(up, func(d *Device) bool { return d.Store().Whole(runPool, k.Chunk) >= k.Version })
	})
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
