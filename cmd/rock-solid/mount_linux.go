package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// mount is a node's FUSE mount, served on loop 0 beside the node's machine, a loop that hosts no
// MetaStore replica: node.Process decides when it mounts, adopts, is held and released, and mount
// makes the system calls and goroutines for it and logs.
type mount struct {
	*fuse.Daemon
	drv  *mountDriver
	pr   *node.Process
	path string
	// holder is the descriptor holder's socket, "" for none, and holding closes once the last hold
	// sent ended; a hold's end is mailed to loop 0.
	holder  string
	holding chan struct{}
	mail    *mail
	// stop stops the node. missing is why the daemon waits for the volume's record, as last logged.
	stop    func()
	missing string
}

func newMount(cfg nodeConfig, td *tcp.Driver, pr *node.Process) *mount {
	m := &mount{drv: &mountDriver{Driver: td}, path: cfg.MountPath, holder: cfg.Holder, pr: pr}
	m.Daemon = fuse.New(fuse.Config{Volume: cfg.Mount, Inc: rand.Uint64(), StateFailed: m.unhold})
	return m
}

// Owns reports whether timer t is the mount's.
func (m *mount) Owns(t core.TimerID) bool {
	return t == fsclient.MountTimer || t == fsclient.PollTimer || t == fuse.ReadyTimer || t == chunkstore.ClientTimer
}

// Initialized reports whether the kernel's INIT was answered.
func (m *mount) Initialized() bool {
	_, ok := m.Params()
	return ok
}

// OnEvent hands the daemon ev, serving its device on a ReadyTimer; a device that failed is closed.
func (m *mount) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, error) {
	if ev.Kind != core.EvTimer || ev.Timer != fuse.ReadyTimer {
		return m.Daemon.OnEvent(ctx, ev, acts), nil
	}
	acts, err := m.Serve(ctx, acts)
	if err == nil {
		return acts, nil
	}
	if errors.Is(err, fuse.ErrGone) {
		err = node.ErrMountGone
	} else {
		log.Printf("mount %s: %v", m.path, err)
	}
	log.Printf("mount %s is gone", m.path)
	m.drv.l.Close(m.drv.c)
	m.drv.on = false
	return acts, err
}

// do does the process's steps and logs what the pass left to log.
func (m *mount) do(ctx *core.Context, p *node.Process) {
	for i := 0; i < len(p.Steps); i++ {
		switch p.Steps[i] {
		case node.StepAttach:
			if err := m.attach(ctx); err != nil {
				p.Stop(err)
			}
		case node.StepHold:
			m.hold(ctx, p)
		case node.StepRelease:
			go func() { _ = m.release(m.holder, nil) }()
		case node.StepStop:
			m.stop()
		}
	}
	p.Steps = p.Steps[:0]
	m.logRefused()
	m.logMissing()
}

// hold hands the device and the daemon's state memfd to the holder off the loop, and mails the
// hold's end to the process, and the close of a landed hold's connection, as the holder restarts.
func (m *mount) hold(ctx *core.Context, p *node.Process) {
	state, err := m.State()
	if err != nil {
		log.Printf("mount %s: not held, trying again in a second: %v", m.path, err)
		p.HoldDone(ctx, err)
		return
	}
	m.holding = make(chan struct{})
	go func(holder string, dev int, done chan struct{}) {
		c, err := fuse.HoldOpen(holder, m.path, []int{dev, state})
		close(done)
		if err != nil {
			log.Printf("mount %s: not held, trying again in a second: %v", m.path, err)
		} else {
			log.Printf("mount %s: held by %s", m.path, holder)
		}
		m.mail.post(func(ctx *core.Context) { p.HoldDone(ctx, err) })
		if err != nil {
			return
		}
		_, _ = c.Read(make([]byte, 1))
		c.Close()
		log.Printf("mount %s: the holder %s closed its connection; holding it again", m.path, holder)
		m.mail.post(p.HolderLost)
	}(m.holder, m.Fd(), m.holding)
}

// release has holder drop the mount's descriptors, after the hold in flight, holding, if any.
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
// any reply that state would have covered; an error stops the mount.
func (m *mount) unhold(err error) error {
	if !m.pr.Unhold() {
		return nil
	}
	log.Printf("mount %s: %v; released from the holder, so it ends with this process", m.path, err)
	return m.release(m.holder, m.holding)
}

func (m *mount) logRefused() {
	if err := m.Refused(); err != nil {
		log.Printf("mount %s: the kernel refused a reply: %v", m.path, err)
	}
}

// logMissing logs why the daemon waits for its volume's record, once per reason.
func (m *mount) logMissing() {
	why := m.VolumeMissing()
	if why == m.missing {
		return
	}
	if m.missing = why; why != "" {
		log.Printf("mount %s: volume %d: %s; waiting for its record", m.path, m.Volume(), why)
	}
}

// fact is the mount as the node's facts show it at ctx.Now.
func (m *mount) fact(ctx *core.Context) ops.Mount {
	f := ops.Mount{Volume: m.Volume(), Path: m.path, State: "starting", LocksRefused: m.LocksRefused()}
	if h := m.History(); h.Took != 0 {
		f.SessionAgeUs, f.Previous = ctx.Now-min(h.Took, ctx.Now), h.Previous
		if h.Fenced != 0 {
			f.PreviousFencedAgeUs = ctx.Now - min(h.Fenced, ctx.Now)
		}
	}
	switch {
	case errors.Is(m.pr.Err, meta.ErrOldRelease):
		f.State, f.Error = "stopped", m.pr.Err.Error()
	case m.pr.Err != nil:
		f.State, f.Error = "attach failed", m.pr.Err.Error()
	case m.pr.Mounted():
		f.State = "mounted"
		if op, since := m.Oldest(); op != "" {
			f.Oldest, f.OldestAgeUs = op, ctx.Now-min(since, ctx.Now)
		}
		for l := range strings.Lines(string(m.Dump(nil))) {
			if len(f.InHand) == ops.MaxInHand {
				break
			}
			f.InHand = append(f.InHand, strings.TrimSpace(l))
		}
		if why := m.Refusing(); why != "" {
			f.State, f.Error = "refusing changes", why
		}
		if m.NodeLocalLocks() {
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
	dev, err := fuse.Mount(m.path, m.Volume())
	if err != nil {
		return err
	}
	if err := m.Attach(ctx, dev); err != nil {
		return errors.Join(fmt.Errorf("mount %s: %w", m.path, err), fuse.Unmount(dev, m.path))
	}
	c, err := m.drv.l.AddConn(dev.Fd, true)
	if err != nil {
		return errors.Join(fmt.Errorf("mount %s: %w", m.path, err), fuse.Unmount(dev, m.path))
	}
	m.drv.l.Own(c)
	m.drv.c, m.drv.on = c, true
	log.Printf("volume %d mounted at %s", m.Volume(), m.path)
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
