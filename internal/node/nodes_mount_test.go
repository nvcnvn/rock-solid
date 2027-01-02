package node

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// simMount is a run's Mount: an fsclient.Mount serving a simulated kernel's on node, as fuse.Daemon
// serves a device.
type simMount struct {
	tb     testing.TB
	sch    *sim.Scheduler
	node   uint32
	g      *fsclient.Mount
	out    fsclient.MountOutput
	kern   *sim.Mount
	frames [][]byte
	// dropped are the page drops that ended, for the pass at wbDropTimer.
	dropped []func(*core.Context)
	// mounted is set once the mount is attached to its kernel.
	mounted bool
	wbBye
	kernErr error
	// write is the daemon's write of its state, before the replies it covers.
	write func()
	// handed sees each session handed to the mount, with its lease's time left, replied each event
	// before the mount takes it, and flushed the output of each flush.
	handed  func(ctx *core.Context, id uint64, left core.Tick)
	replied func(c *core.Context, ev *core.Event)
	flushed func(c *core.Context)
	// asked, if set, sees each request before the mount takes it, and answers gives the frame the kernel
	// takes for each reply.
	asked   func(fr []byte)
	answers func(frame []byte) []byte
}

// wbBye is a mount's clean stop: unmounted once the kernel ended its connection, exited once its
// process stopped.
type wbBye struct{ unmounted, exited bool }

// mountRep is the mount a storeRep's node serves on its loop 0: start readies it at each boot of the
// node, adopt goes before the process's first pass, before ahead of each event and done after each pass.
type mountRep interface {
	Mount
	start(sr *storeRep, n *sim.Node, l0 core.NodeID)
	adopt(ctx *core.Context, acts []core.Action) []core.Action
	before(ctx *core.Context, ev *core.Event)
	done(ctx *core.Context)
	fact(now core.Tick, f *ops.Mount)
}

// detachPool is a node's pool as its mount frees from it: a buffer a send in the network still
// names is copied into that send first.
type detachPool struct {
	core.BufPool
	s    *sim.Scheduler
	node uint32
}

func (p detachPool) Free(b core.IOBuf) {
	p.s.Detach(p.node, b)
	p.BufPool.Free(b)
}

func (m *simMount) ctx(ctx *core.Context) *core.Context {
	c := *ctx
	c.Pool = detachPool{ctx.Pool, m.sch, m.node}
	return &c
}

func (m *simMount) fact(now core.Tick, f *ops.Mount)             { m.g.Fact(now, f) }
func (m *simMount) SetGrants(g *meta.GrantClient, writeBack int) { m.g.SetGrants(g, writeBack) }
func (m *simMount) SetSessions(t *chunkstore.SessionTable)       { m.g.SetSessions(t) }
func (m *simMount) Settled()                                     { m.g.Settled() }
func (m *simMount) Fenced() uint64                               { return m.g.Fenced() }
func (m *simMount) SetPools(pools []meta.PoolGrant)              { m.g.SetPools(pools) }
func (m *simMount) WantsTable() bool                             { return m.g.WantsTable() }
func (m *simMount) Ready() bool                                  { return m.g.Ready() }

// Quit serves what the kernel queued, which finds the ended connection, and commits what is owed, as
// fuse.Daemon.Quit does.
func (m *simMount) Quit(ctx *core.Context, acts []core.Action) []core.Action {
	c := m.ctx(ctx)
	acts = m.serve(c, acts, -1)
	m.out.Reset()
	if m.unmounted {
		m.g.Gone(c, &m.out)
	}
	m.g.Quit(c, 1_700_000_000_000_000_000+int64(c.Now)*1000, &m.out)
	return m.flush(c, acts)
}
func (m *simMount) Detached() bool              { return false }
func (m *simMount) Lives() bool                 { return m.mounted && !m.unmounted }
func (m *simMount) Owing(dst []uint64) []uint64 { return m.g.Owing(dst) }

func (m *simMount) Initialized() bool {
	_, ok := m.g.Params()
	return ok
}

func (m *simMount) Owns(t core.TimerID) bool {
	return t == fsclient.MountTimer || t == fsclient.PollTimer || t == fsclient.SyncTimer || t == chunkstore.ClientTimer || t == wbReadyTimer || t == wbDropTimer
}

func (m *simMount) SetSession(ctx *core.Context, id uint64, left core.Tick, acts []core.Action) []core.Action {
	m.handed(ctx, id, left)
	c := m.ctx(ctx)
	m.out.Reset()
	m.g.SetSession(c, id, left, &m.out)
	return m.flush(c, acts)
}

// Resumed ends the mount's lease, serves every request the kernel queued and hands the mount the
// resume, as fuse.Daemon.Resumed does.
func (m *simMount) Resumed(ctx *core.Context, acts []core.Action) []core.Action {
	acts = m.SetSession(ctx, 0, 0, acts)
	c := m.ctx(ctx)
	acts = m.serve(c, acts, -1)
	m.out.Reset()
	m.g.Resumed(c, &m.out)
	return m.flush(c, acts)
}

func (m *simMount) SetTable(ctx *core.Context, t *chunkstore.Table, delta *chunkstore.Delta, acts []core.Action) []core.Action {
	c := m.ctx(ctx)
	m.out.Reset()
	m.g.SetTable(c, t, delta, &m.out)
	return m.flush(c, acts)
}

func (m *simMount) SetMembership(ctx *core.Context, plans []meta.Group, disks []meta.DiskAddr, acts []core.Action) []core.Action {
	c := m.ctx(ctx)
	m.out.Reset()
	m.g.SetMembership(c, plans, disks, &m.out)
	return m.flush(c, acts)
}

// OnEvent hands the mount ev: for wbReadyTimer one request the kernel queued, else ev, serving
// every request the kernel queued first if ev is a meta answer, as fuse.Daemon.OnEvent does.
func (m *simMount) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, error) {
	c := m.ctx(ctx)
	if ev.Kind == core.EvTimer && ev.Timer == wbReadyTimer {
		return m.serve(c, acts, 1), nil
	}
	if ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		acts = m.serve(c, acts, -1)
	}
	m.replied(c, ev)
	m.out.Reset()
	if ev.Kind == core.EvTimer && ev.Timer == wbDropTimer {
		ended := m.dropped
		m.dropped = nil
		for _, end := range ended {
			end(c)
		}
	} else {
		m.g.OnEvent(c, ev, &m.out)
	}
	acts = m.flush(c, acts)
	m.drain()
	return acts, nil
}

// serve hands the mount up to limit requests the kernel queued, all of them for a limit below 0.
func (m *simMount) serve(c *core.Context, acts []core.Action, limit int) []core.Action {
	m.drain()
	for i := 0; i != limit && len(m.frames) > 0; i++ {
		fr := m.frames[0]
		m.frames = m.frames[1:]
		if m.asked != nil {
			m.asked(fr)
		}
		m.out.Reset()
		if err := m.g.Request(c, 1_700_000_000_000_000_000+int64(c.Now)*1000, fr, &m.out); err != nil {
			m.tb.Fatal(err)
		}
		acts = m.flush(c, acts)
	}
	return acts
}

// drain reads what the kernel queued, once the mount is attached.
func (m *simMount) drain() {
	if !m.mounted {
		return
	}
	for fr, ok := m.kern.Read(); ok; fr, ok = m.kern.Read() {
		m.frames = append(m.frames, fr)
	}
}

// flush has the mount write its replies to the kernel and make its actions.
func (m *simMount) flush(c *core.Context, acts []core.Action) []core.Action {
	m.g.Flush(c, &m.out, func(fsclient.Opener) *fsclient.Creds { return &fsclient.Creds{Call: fsclient.CallTruncate} }, m.write, m.reply)
	for _, dr := range m.out.Drops {
		end := func(bool) {
			m.dropped = append(m.dropped, func(c *core.Context) { m.g.DropDone(c, dr.Token, fsclient.DropSized, &m.out) })
		}
		if err := m.kern.Grant(dr.AppendDrop(nil), dr.Token, end); err != nil {
			m.tb.Fatal(err)
		}
	}
	if len(m.dropped) > 0 {
		acts = append(acts, core.Action{Kind: core.ActSetTimer, Timer: wbDropTimer, At: c.Now + 1})
	}
	m.flushed(c)
	return append(acts, m.out.Actions...)
}

func (m *simMount) reply(frame []byte) {
	if m.answers != nil {
		frame = m.answers(frame)
	}
	if err := m.kern.Write(frame); err != nil && !errors.Is(err, sim.ErrNoInode) && m.kernErr == nil {
		m.kernErr = fmt.Errorf("at %d: %w", m.sch.Time(), err)
	}
}

// mountServer makes a pass of its node's process for each request the kernel queued, with
// wbReadyTimer, as the loop's driver delivers fuse.ReadyTimer while the device holds requests.
type mountServer struct {
	m  *simMount
	sr *storeRep
}

// wbReadyTimer has the mount serve one request the kernel queued.
const wbReadyTimer core.TimerID = 0x77627264

// wbDropTimer brings the mount the ends of its page drops.
const wbDropTimer core.TimerID = 0x77626470

func (s *mountServer) Ready() bool { return len(s.m.frames) > 0 }

func (s *mountServer) Next(ctx *core.Context, acts []core.Action) []core.Action {
	s.sr.nl.Begin(ctx)
	return s.sr.nodeDone(ctx, s.sr.nl.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: wbReadyTimer}, acts))
}
