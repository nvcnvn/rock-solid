package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// mount is a node's FUSE mount, served on loop 0 beside the node's machine, a loop that hosts no
// MetaStore replica: the daemon mounts once the node's session has started and its shard map
// places every voter, and hands the daemon every session, table and membership the node takes.
type mount struct {
	d       *fuse.Daemon
	drv     *mountDriver
	path    string
	mounted bool
	// holder is the descriptor holder's socket, "" for none; held is set once the mount's
	// descriptor and state went to it, after the kernel's INIT, or are on their way, holdFailed
	// by a hold that failed, and holdAt is when hold tries again. holding closes once the last
	// hold sent ended.
	holder     string
	held       bool
	holdFailed atomic.Bool
	holdAt     core.Tick
	holding    chan struct{}
	// stop stops the node, and err is why: a mount that could not start. missing is why the
	// daemon waits for the volume's record, as last logged.
	stop    func()
	err     error
	missing string
}

func newMount(cfg nodeConfig, td *tcp.Driver) *mount {
	m := &mount{drv: &mountDriver{Driver: td}, path: cfg.MountPath, holder: cfg.Holder}
	m.d = fuse.New(fuse.Config{Volume: cfg.Mount, Inc: rand.Uint64(), StateFailed: m.unhold})
	return m
}

// takes reports whether ev is the mount's rather than the node's: a message or lost connection of
// a peer other than a control-plane voter, or one of the mount's timers.
func (m *mount) takes(ctls []core.NodeID, ev *core.Event) bool {
	switch ev.Kind {
	case core.EvNetRecv, core.EvPeerLost:
		return !slices.Contains(ctls, ev.Peer)
	case core.EvTimer:
		return ev.Timer == fsclient.MountTimer || ev.Timer == fsclient.PollTimer || ev.Timer == fuse.ReadyTimer || ev.Timer == chunkstore.ClientTimer
	}
	return false
}

func (m *mount) onEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if ev.Kind != core.EvTimer || ev.Timer != fuse.ReadyTimer {
		acts = m.d.OnEvent(ctx, ev, acts)
		m.logRefused()
		m.hold(ctx)
		return acts
	}
	acts, err := m.d.Serve(ctx, acts)
	m.logRefused()
	m.hold(ctx)
	if err != nil {
		if !errors.Is(err, fuse.ErrGone) {
			log.Printf("mount %s: %v", m.path, err)
		} else if m.holder != "" {
			go m.release(m.holder, m.holding)
		}
		log.Printf("mount %s is gone", m.path)
		m.drv.l.Close(m.drv.c)
		m.drv.on = false
	}
	return acts
}

// holdRetry is how long after a failed hold the mount tries again.
var holdRetry = core.TickFromDuration(time.Second)

// hold hands the device and the daemon's state memfd to the holder, once the kernel's INIT is
// answered, off the loop. A failure is logged and tried again on the first event holdRetry later,
// so a holder that starts after the node gets the mount; until then the mount does not outlive
// the process.
func (m *mount) hold(ctx *core.Context) {
	if m.holdFailed.Swap(false) {
		m.held, m.holdAt = false, ctx.Now+holdRetry
	}
	_, ok := m.d.Params()
	if m.holder == "" || m.held || !ok || ctx.Now < m.holdAt {
		return
	}
	m.held = true
	state, err := m.d.State()
	if err != nil {
		log.Printf("mount %s: not held, so it ends with this process: %v", m.path, err)
		m.holdFailed.Store(true)
		return
	}
	m.holding = make(chan struct{})
	go func(holder string, dev int, done chan struct{}) {
		defer close(done)
		if err := fuse.Hold(holder, m.path, []int{dev, state}); err != nil {
			log.Printf("mount %s: not held, so it ends with this process: %v", m.path, err)
			m.holdFailed.Store(true)
			return
		}
		log.Printf("mount %s: held by %s", m.path, holder)
	}(m.holder, m.d.Fd(), m.holding)
}

// release has holder drop the mount's descriptors, so a successor does not adopt a mount nobody
// can serve or an older list of its handles. It waits for the hold in flight, holding, which would
// otherwise reach the holder after it and leave the mount held.
func (m *mount) release(holder string, holding chan struct{}) error {
	if holding != nil {
		<-holding
	}
	err := fuse.Release(holder, m.path)
	if err != nil {
		log.Printf("mount %s: the holder keeps it: %v", m.path, err)
	}
	return err
}

// unhold releases the mount from its holder once a write of its state failed, on the loop before
// any reply that state would have covered, and holds it no more; an error stops the mount.
func (m *mount) unhold(err error) error {
	if m.holder == "" {
		return nil
	}
	log.Printf("mount %s: %v; released from the holder, so it ends with this process", m.path, err)
	holder := m.holder
	m.holder = ""
	return m.release(holder, m.holding)
}

func (m *mount) logRefused() {
	if err := m.d.Refused(); err != nil {
		log.Printf("mount %s: the kernel refused a reply: %v", m.path, err)
	}
}

// session hands the daemon the node's session and its lease, first in a pass, since a new one fails
// what the old one's chunk client holds and frees its buffers, which a send of this pass may still
// name.
func (m *mount) session(ctx *core.Context, n *node.Node, acts []core.Action) []core.Action {
	m.d.SetGrants(n.Grants(), mountWriteBack)
	m.d.SetSessions(n.Sessions())
	id, left := n.Session(ctx)
	if n.Settled() {
		m.d.Settled()
	}
	acts = m.d.SetSession(ctx, id, left, acts)
	m.logRefused()
	return acts
}

// take hands the daemon what the node output and its session, mounting once the daemon is ready,
// asks the node for the placement table while the chunk client waits for one, and starts a new
// session once an owner refused the mount's as fenced.
func (m *mount) take(ctx *core.Context, n *node.Node, out *node.Output, acts []core.Action) []core.Action {
	if s := m.d.Fenced(); s != 0 {
		n.Fenced(ctx, s, out)
	}
	acts = m.session(ctx, n, acts)
	acts = m.d.SetTable(ctx, out.Table, out.Delta, acts)
	if out.Member {
		acts = m.d.SetMembership(ctx, out.Plans, out.Disks, acts)
		m.d.SetPools(out.Grants)
	}
	m.logRefused()
	if m.d.WantsTable() {
		n.FetchTable(ctx, out)
	}
	n.GrantsDue(ctx, out)
	m.logMissing()
	if m.mounted || !m.d.Ready() {
		return acts
	}
	m.mounted = true
	if err := m.attach(ctx); err != nil {
		m.err = err
		m.stop()
	}
	return acts
}

// logMissing logs why the daemon waits for its volume's record, once per reason.
func (m *mount) logMissing() {
	why := m.d.VolumeMissing()
	if why == m.missing {
		return
	}
	if m.missing = why; why != "" {
		log.Printf("mount %s: volume %d: %s; waiting for its record", m.path, m.d.Volume(), why)
	}
}

// fact is the mount as the node's facts show it.
func (m *mount) fact() ops.Mount {
	f := ops.Mount{Volume: m.d.Volume(), Path: m.path, State: "starting", LocksRefused: m.d.LocksRefused()}
	switch {
	case m.err != nil:
		f.State, f.Error = "attach failed", m.err.Error()
	case m.mounted:
		f.State = "mounted"
		for l := range strings.Lines(string(m.d.Dump(nil))) {
			if len(f.InHand) == ops.MaxInHand {
				break
			}
			f.InHand = append(f.InHand, strings.TrimSpace(l))
		}
		if m.d.NodeLocalLocks() {
			f.Locks = "node-local until remount"
		}
	case m.missing != "":
		f.State, f.Error = "waiting for volume record", m.missing
	}
	return f
}

// attach mounts the volume and serves its device on the loop; a device the daemon has no buffer
// for or the loop cannot take is unmounted again, as nobody would serve it.
func (m *mount) attach(ctx *core.Context) error {
	dev, err := fuse.Mount(m.path, m.d.Volume())
	if err != nil {
		return err
	}
	if err := m.d.Attach(ctx, dev); err != nil {
		return errors.Join(fmt.Errorf("mount %s: %w", m.path, err), fuse.Unmount(dev, m.path))
	}
	c, err := m.drv.l.AddConn(dev.Fd, true)
	if err != nil {
		return errors.Join(fmt.Errorf("mount %s: %w", m.path, err), fuse.Unmount(dev, m.path))
	}
	m.drv.l.Own(c)
	m.drv.c, m.drv.on = c, true
	log.Printf("volume %d mounted at %s", m.d.Volume(), m.path)
	return nil
}

// mountDriver is loop 0's TCP driver, which also reports the mount's device readable to the
// machine; the daemon reads it itself, one request a read.
type mountDriver struct {
	*tcp.Driver
	l  *loop.Loop
	c  loop.ConnID
	on bool
	ev core.Event
}

func (d *mountDriver) Read(c loop.ConnID, in []byte) {
	if d.on && c == d.c {
		d.ev = core.Event{Kind: core.EvTimer, Timer: fuse.ReadyTimer}
		d.l.Deliver(&d.ev)
		return
	}
	d.Driver.Read(c, in)
}

func (d *mountDriver) Closed(c loop.ConnID) {
	if d.on && c == d.c {
		d.on = false
		return
	}
	d.Driver.Closed(c)
}
