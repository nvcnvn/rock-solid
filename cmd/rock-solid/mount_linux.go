package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"golang.org/x/sys/unix"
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
	// adoptOlder is -adopt-older-state.
	adoptOlder bool
	mail       *mail
	// stop stops the node. missing is why the daemon waits for the volume's record, waiting why it
	// has not mounted, since when, and logged the reason last logged, at loggedAt.
	stop                     func()
	heldTo                   heldTo
	missing, waiting, logged string
	since, loggedAt          core.Tick
	losses                   []fsclient.Loss
	news                     ops.Mount
	forgotten                uint64
	detached                 bool
	callersLogged            bool
	unorderedLogged          bool
	// dropper makes the mount's drops, and dropped are those that ended, for the loop's next pass.
	dropper *fuse.Dropper
	dropped []dropEnd
}

// heldTo is where the daemon tells the mounter that started it whether the holder has its mount (csi.HeldFD), 0 for no mounter.
type heldTo int

func (h heldTo) say(b byte) {
	if h != 0 {
		_, _ = unix.Write(int(h), []byte{b})
	}
}

// logAfter is how long a mount waits before its log says why, and stuckAfter how long it may take
// to start before its facts call it stuck: the CSI mounter's wait.
const logAfter, stuckAfter core.Tick = 5_000_000, 30_000_000

func newMount(cfg nodeConfig, td *tcp.Driver, pr *node.Process) *mount {
	m := &mount{drv: &mountDriver{Driver: td}, path: cfg.MountPath, holder: cfg.Holder, adoptOlder: cfg.AdoptOlderState, pr: pr}
	if fd, err := strconv.Atoi(os.Getenv(csi.HeldFD)); err == nil {
		m.heldTo = heldTo(fd)
	}
	m.Daemon = fuse.New(fuse.Config{Volume: cfg.Mount, Inc: rand.Uint64(), StateFailed: m.unhold, Drop: m.drop})
	m.dropper = fuse.NewDropper(m.holder, m.path)
	m.dropper.Says = m.lockPromise
	return m
}

// dropEnd is the end of a drop (fsclient.Machine.DropDone).
type dropEnd struct {
	token uint64
	end   fsclient.DropEnd
}

// lockPromise logs why the mount's locks lack a part of their promise, "" for none.
func (m *mount) lockPromise(why string) {
	if why == "" {
		log.Printf("mount %s: a lock taken here now learns the file's size from the kernel's own request", m.path)
		return
	}
	log.Printf("mount %s: a lock taken here can leave the node with an old size of a file that another node changed, if that one cut it or a process reads it without the lock, as %s (docs/operator/how-to/troubleshoot.md)", m.path, why)
}

// drop makes dr beside the loop and mails its end.
func (m *mount) drop(dr fsclient.Drop) {
	m.dropper.Drop(dr, func(err error) {
		log.Printf("mount %s: the kernel did not drop its pages of inode %#x, whose lock waits; trying again in a second: %v", m.path, dr.Ino, err)
	}, func(end fsclient.DropEnd) {
		m.mail.post(func(*core.Context) { m.dropped = append(m.dropped, dropEnd{dr.Token, end}) })
	})
}

// drops hands the daemon the drops that ended.
func (m *mount) drops(ctx *core.Context, acts []core.Action) []core.Action {
	for _, d := range m.dropped {
		acts = m.DropDone(ctx, d.token, d.end, acts)
	}
	m.dropped = m.dropped[:0]
	return acts
}

// Owns reports whether timer t is the mount's.
func (m *mount) Owns(t core.TimerID) bool {
	return t == fsclient.MountTimer || t == fsclient.PollTimer || t == fsclient.SyncTimer || t == fuse.ReadyTimer || t == chunkstore.ClientTimer
}

// Initialized reports whether the kernel's INIT was answered.
func (m *mount) Initialized() bool {
	_, ok := m.Params()
	return ok
}

// Quit notes whether the mount is off its path, then has the daemon commit what is owed.
func (m *mount) Quit(ctx *core.Context, acts []core.Action) []core.Action {
	m.detached = !csi.Mounted(m.path)
	return m.Daemon.Quit(ctx, acts)
}

// Detached reports whether the mount was off its path at Quit and the kernel has not ended its
// connection yet, as it does once the last file is closed and written back.
func (m *mount) Detached() bool { return m.detached && m.Serving() }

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
	if err := m.Halted(); err != nil && p.Err == nil {
		p.Stop(fmt.Errorf("mount %s: stopped for a successor to adopt it: %w", m.path, err))
	}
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
			if n := len(p.GaveUp); n > 0 {
				log.Printf("mount %s: volume %d: stopped after %v with writes to %d files not committed yet: inodes %#x", m.path, m.Volume(), node.QuitWait.Duration(), n, p.GaveUp[:min(n, 32)])
			} else if inos := m.Open(nil); p.Err == nil && m.Detached() {
				log.Printf("mount %s: volume %d: stopped after %v with files still open on the unmounted mount: inodes %#x", m.path, m.Volume(), node.QuitWait.Duration(), inos[:min(len(inos), 32)])
			}
			m.stop()
		}
	}
	p.Steps = p.Steps[:0]
	m.logRefused()
	m.logLosses()
	m.logFailed(ctx)
	m.logCallers()
	m.logUnordered()
	m.logWaiting(ctx)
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
		if err == nil {
			m.dropper.Held.Store(true)
			m.heldTo.say('1')
		}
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
		m.dropper.Held.Store(false)
		m.heldTo.say('0')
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
	defer m.heldTo.say('0')
	defer m.dropper.Held.Store(false)
	return m.release(m.holder, m.holding)
}

func (m *mount) logRefused() {
	if err := m.Refused(); err != nil {
		log.Printf("mount %s: the kernel refused a reply: %v", m.path, err)
	}
}

// logCallers logs once that the daemon could not read which call a truncate came from.
func (m *mount) logCallers() {
	if why := m.Callers(); why != "" && !m.callersLogged {
		m.callersLogged = true
		log.Printf("mount %s: cannot always tell a program's truncate from the kernel's own after a failed O_DIRECT write, so one may fail with EIO: %s", m.path, why)
	}
}

// logUnordered logs once that the kernel numbers the mount's requests out of order.
func (m *mount) logUnordered() {
	if m.Unordered() && !m.unorderedLogged {
		m.unorderedLogged = true
		log.Printf("mount %s: this kernel does not number its FUSE requests in order, which rock-solid relies on: a call may have failed with EIO, and the metadata store now keeps a record of every change this mount makes; please report the kernel's version", m.path)
	}
}

// logFailed logs the calls the mount failed with an input/output error, by reason, and the stops of the host it came back from.
func (m *mount) logFailed(ctx *core.Context) {
	if m.News(ctx.Now, &m.news) {
		for l := range strings.Lines(ops.FailedLines(m.news.Failed, m.news.Resume, m.news.Takeover, time.Now())) {
			log.Printf("mount %s: volume %d: %s", m.path, m.Volume(), strings.Join(strings.Fields(l), " "))
		}
	}
}

// logLosses logs each file whose writes were lost with no program that could have written them left to tell.
func (m *mount) logLosses() {
	m.losses = m.Losses(m.losses[:0])
	for _, l := range m.losses {
		if l.Unread {
			log.Printf("mount %s: volume %d: inode %#x lost writes no fsync has reported, so reads of it fail (%v) until one does; sync reports it: %s", m.path, m.Volume(), l.Ino, unix.EIO, ops.SyncLost(m.path, l.Ino))
			continue
		}
		log.Printf("mount %s: volume %d: writes to inode %#x were lost with no program left to tell (%v)", m.path, m.Volume(), l.Ino, unix.Errno(l.Errno))
	}
	if n := m.Forgotten(); n > m.forgotten {
		log.Printf("mount %s: volume %d: forgot the lost writes of %d files, the oldest past the %d files it keeps: no fsync reports them", m.path, m.Volume(), n-m.forgotten, fsclient.MaxUnreported)
		m.forgotten = n
	}
}

// logWaiting logs why the daemon has not mounted once it has waited logAfter, again when the
// reason changes and each stuckAfter it lasts.
func (m *mount) logWaiting(ctx *core.Context) {
	m.missing = m.VolumeMissing()
	why := ""
	if !m.pr.Mounted() && m.pr.Err == nil {
		why = m.Waiting()
	}
	if why == "" {
		m.waiting, m.logged, m.since = "", "", 0
		return
	}
	if m.since == 0 {
		m.since = ctx.Now
	}
	if m.waiting = why; ctx.Now-m.since < logAfter || why == m.logged && ctx.Now-m.loggedAt < stuckAfter {
		return
	}
	m.logged, m.loggedAt = why, ctx.Now
	log.Printf("mount %s: volume %d not mounted after %s: waiting for %s", m.path, m.Volume(), (ctx.Now - m.since).Duration().Round(time.Second), why)
}

// fact is the mount as the node's facts show it at ctx.Now.
func (m *mount) fact(ctx *core.Context) ops.Mount {
	f := ops.Mount{Volume: m.Volume(), Path: m.path, State: "mounted"}
	m.Fact(ctx.Now, &f)
	switch {
	case errors.Is(m.pr.Err, meta.ErrOldRelease):
		f.State, f.Error = "stopped", m.pr.Err.Error()
	case m.pr.Err != nil:
		f.State, f.Error = "attach failed", m.pr.Err.Error()
	case m.pr.Mounted():
	case m.missing != "":
		f.State, f.Error = "waiting for volume record", m.missing
	case m.since != 0 && ctx.Now-m.since >= stuckAfter:
		f.State, f.Error = "stuck starting", m.waiting
	default:
		f.State, f.Error = "starting", m.waiting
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
	if err := m.dropper.Attach(dev); err != nil {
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
