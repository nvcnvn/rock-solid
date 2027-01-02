// Package fuse is the FUSE frontend's driver: it mounts a volume on /dev/fuse and serves its
// device with the filesystem client's Mount on the node's event loop.
package fuse

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// ReadyTimer is never armed but delivered by the loop's driver when the device has requests to read.
const ReadyTimer core.TimerID = 0x66726479

// ReadBuffer is the smallest buffer that holds any request the kernel sends under MaxWrite: the
// kernel refuses a read of /dev/fuse into less with EINVAL.
const ReadBuffer = fsclient.MaxWrite + 4096

// batch is the most requests one Serve reads, so a busy mount leaves the loop its other work.
const batch = 64

// ErrGone is a device whose connection the kernel ended: the mount was unmounted or aborted.
var ErrGone = errors.New("fuse: the mount's connection is gone")

// Device is a mount's /dev/fuse descriptor, non-blocking: each read takes one request, each write
// one reply.
type Device struct{ Fd int }

// Read reads one request into b, 0 when none waits. The kernel answers ECONNABORTED, not ENODEV, to a
// read that had a request in hand as the connection ended, which it drops.
func (d Device) Read(b []byte) (int, error) {
	n, err := unix.Read(d.Fd, b)
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
		return 0, nil
	case err == unix.ENODEV || err == unix.ECONNABORTED:
		return 0, ErrGone
	case err != nil:
		return 0, err
	}
	return n, nil
}

// Write writes one reply. ENOENT, a reply to a request the kernel no longer waits for, as an
// interrupted one, is no error.
func (d Device) Write(b []byte) error {
	_, err := unix.Write(d.Fd, b)
	switch {
	case err == nil, err == unix.ENOENT:
		return nil
	case err == unix.ENODEV:
		return ErrGone
	}
	return err
}

// Config is a daemon's mount: its volume, the pool its chunks go to, 0 to take the pool and
// case_index from the volume's record, and Inc, which names this start of the process and differs
// between starts (meta.NewClient).
type Config struct {
	Volume uint32
	Pool   core.PoolID
	Inc    uint64
	// StateFailed is called on a failed write of the mount's state, before any reply that state
	// would have covered, and makes sure no successor adopts the mount, as by having its holder
	// drop it: a successor would adopt an older list of the handles the kernel holds. An error,
	// or none set, stops the mount with no further reply.
	StateFailed func(error) error
	// Drop makes a drop of the mount beside the loop, whose end is DropDone's, also once the
	// connection is gone and the device closed.
	Drop func(fsclient.Drop)
}

// Daemon serves one mount on one event loop: it reads the device's requests into the filesystem
// client's Mount, writes the replies it frames, reads the /proc credentials it asks for, and hands
// it the node's sessions, tables and membership.
type Daemon struct {
	cfg     Config
	g       *fsclient.Mount
	dev     Device
	buf     core.IOBuf
	out     fsclient.MountOutput
	refused error
	broken  error
	// halted says that broken is a state no successor may miss (writeState).
	halted bool
	// punched is why the memory of a dropped area could not be given back (Refused).
	punched error
	creds   fsclient.Creds
	callers string
	// state is the mount's state memfd, -1 until State makes it or Adopt keeps its predecessor's;
	// st and sbuf are its contents, last those of its other slot.
	state int
	// memfd is the state's before it holds one, and kept the kept area behind it, nil for none.
	memfd int
	kept  *Kept
	st    State
	sbuf  []byte
	last  []byte
	// plant.lockInOneCopy writes a changed lock into one slot whatever the version of the other's.
	plant struct{ lockInOneCopy bool }
}

// New is a daemon of cfg's mount, with no session, shard map or device yet. The volume's one data
// group spans every slot.
func New(cfg Config) *Daemon {
	return &Daemon{cfg: cfg, g: fsclient.NewMount(fsclient.Config{Volume: cfg.Volume, Pool: cfg.Pool, Mount: 1, SlotLimit: 1<<32 - 1}, cfg.Inc), state: -1, memfd: -1, buf: core.NoBuf}
}

// Ready reports whether the daemon can serve: it holds a session and a shard map that places
// every voter's loop.
func (d *Daemon) Ready() bool { return d.g.Ready() }

// WantsTable reports that the daemon holds no placement table, or its chunk client waits for a newer one.
func (d *Daemon) WantsTable() bool { return d.g.WantsTable() }

// SetPools takes the pools' figures of the node's membership answer (fsclient.Mount.SetPools).
func (d *Daemon) SetPools(pools []meta.PoolGrant) { d.g.SetPools(pools) }

// VolumeMissing says why the mount still waits for its volume's record (fsclient.Mount.VolumeMissing).
func (d *Daemon) VolumeMissing() string { return d.g.VolumeMissing() }

// Waiting says why the mount cannot serve yet (fsclient.Mount.Waiting).
func (d *Daemon) Waiting() string { return d.g.Waiting() }

// SetSessions takes the newest session table the node holds (fsclient.Mount.SetSessions).
func (d *Daemon) SetSessions(t *chunkstore.SessionTable) { d.g.SetSessions(t) }

// SetGrants makes the mount buffer WRITEs under the node's space grants g (fsclient.Mount.SetGrants).
func (d *Daemon) SetGrants(g *meta.GrantClient, writeBack int) { d.g.SetGrants(g, writeBack) }

// Refused takes the last error the device gave a reply since the last call, nil if none: the
// kernel failed that request and the mount serves on. EINVAL is not among them: the kernel gives
// it a frame it cannot take, before it finds the request, which then never ends; only an encoder
// bug writes one, so Serve returns it and the mount ends.
func (d *Daemon) Refused() error {
	err := cmp.Or(d.refused, d.punched)
	d.refused, d.punched = nil, nil
	return err
}

// Params are the INIT parameters the mount negotiated, false before the kernel's INIT.
func (d *Daemon) Params() (fuseproto.Params, bool) { return d.g.Params() }

// NodeLocalLocks reports a mount whose INIT left locks to the node's kernel (fsclient.Mount.NodeLocalLocks).
func (d *Daemon) NodeLocalLocks() bool { return d.g.NodeLocalLocks() }

// Fact fills f with what the mount knows of itself at now (fsclient.Mount.Fact).
func (d *Daemon) Fact(now core.Tick, f *ops.Mount) {
	d.g.Fact(now, f)
	f.Callers = d.callers
}

// Losses appends to dst the writes the mount lost with no process left to be told since its last call.
func (d *Daemon) Losses(dst []fsclient.Loss) []fsclient.Loss { return d.g.Losses(dst) }

// News fills f with the requests failed, a resume and a take that the daemon's log has yet to name (fsclient.Mount.News).
func (d *Daemon) News(now core.Tick, f *ops.Mount) bool { return d.g.News(now, f) }

// Forgotten is how many losses no fsync reported the mount let go of (fsclient.Mount.Forgotten).
func (d *Daemon) Forgotten() uint64 { return d.g.Forgotten() }

// Unordered reports that the kernel numbered one of the mount's requests below an earlier one's.
func (d *Daemon) Unordered() bool { return d.g.Unordered() }

// Open appends to dst the inode of each file the kernel has open, once each.
func (d *Daemon) Open(dst []uint64) []uint64 {
	for _, h := range d.g.Handles(nil) {
		if !slices.Contains(dst, h.Ino) {
			dst = append(dst, h.Ino)
		}
	}
	return dst
}

// Fd is the device's descriptor.
func (d *Daemon) Fd() int { return d.dev.Fd }

// Volume is the mount's volume.
func (d *Daemon) Volume() uint32 { return d.cfg.Volume }

// Attach makes dev the device the daemon serves, taking the buffer it reads requests into. Its pages are
// mapped, and locked where the limit allows: the kernel fails a request with EIO, resending it to no
// successor, when the daemon is killed as the copy to its buffer takes a page fault (fuse_dev_do_read).
func (d *Daemon) Attach(ctx *core.Context, dev Device) error {
	b, err := ctx.Pool.Alloc(ReadBuffer)
	if err != nil {
		return fmt.Errorf("fuse: a buffer to read requests into: %w", err)
	}
	buf := ctx.Pool.Bytes(b)
	clear(buf)
	_ = unix.Mlock(buf)
	d.dev, d.buf = dev, b
	return nil
}

// Adopt makes dev, a mount a predecessor served and the holder gave back with st, read from memfd
// state, the device the daemon serves, under incarnation inc of st's session, which the node
// resumes too (fsclient.Mount.Resume). It refuses saved parameters other than its own with
// fsclient.ErrParams, and writes FUSE_NOTIFY_RESEND before any read of the device: the kernel
// requeues every request the predecessor read and never answered, ahead of the rest. It then reads
// the device dry, so the mount holds every resent request before it serves one, and serves them in
// the order the kernel first sent them (fsclient.Mount.Resume); as it holds them all, the read makes
// no actions. Adopted, the daemon keeps state as its own and writes on from st's Seq, so a crash
// before its first hold leaves the holder its list, not the predecessor's; state is -1 for none.
func (d *Daemon) Adopt(ctx *core.Context, dev Device, st *State, state int, inc uint64) error {
	if err := fsclient.Adopt(&st.Params); err != nil {
		return err
	}
	if err := d.Attach(ctx, dev); err != nil {
		return err
	}
	d.g.Resume(st.Session, inc, st.Params, st.Handles, st.Locks, st.Floor)
	d.g.ResumeSleep(st.Sleep)
	d.g.ResumeFirstSent(st.FirstSent)
	d.g.ResumeAppends(st.Appends)
	d.g.ResumeUnreported(st.Unreported)
	d.state, d.st.Seq, d.sbuf = state, st.Seq, AppendState(nil, st)
	if err := dev.Write(fuseproto.AppendResend(nil)); err != nil {
		return err
	}
	_, err := d.serve(ctx, nil, -1)
	return err
}

// Resent counts the waiting requests the kernel resent (fsclient.Mount.Resent).
func (d *Daemon) Resent() int { return d.g.Resent() }

// Settled takes the node's word that the resumed session's older incarnations are fenced
// (fsclient.Mount.Settled).
func (d *Daemon) Settled() { d.g.Settled() }

// Session is the session the mount serves under, 0 before the node's first.
func (d *Daemon) Session() uint64 { return d.g.Session() }

// SetSession hands the mount the node's session and its lease's time left
// (fsclient.Mount.SetSession), first in a pass.
func (d *Daemon) SetSession(ctx *core.Context, session uint64, left core.Tick, acts []core.Action) []core.Action {
	d.out.Reset()
	d.g.SetSession(ctx, session, left, &d.out)
	return d.flush(ctx, acts)
}

// Resumed takes the node's resume from a stop (fsclient.Mount.Resumed), reading the device dry
// first; a read's error is left for the next Serve, as the device stays broken. The node ended its
// session's lease on the resume, so the mount holds what the dry read takes until a SetSession
// gives it a lease again.
func (d *Daemon) Resumed(ctx *core.Context, acts []core.Action) []core.Action {
	d.g.SetSession(ctx, 0, 0, &d.out)
	acts, _ = d.serve(ctx, acts, -1)
	d.out.Reset()
	d.g.Resumed(ctx, &d.out)
	return d.flush(ctx, acts)
}

// Fenced is the session an owner refused as fenced since the last call, 0 if none
// (fsclient.Mount.Fenced).
func (d *Daemon) Fenced() uint64 { return d.g.Fenced() }

// SetTable hands the mount placement table t or a delta of the one it holds.
func (d *Daemon) SetTable(ctx *core.Context, t *chunkstore.Table, delta *chunkstore.Delta, acts []core.Action) []core.Action {
	d.out.Reset()
	d.g.SetTable(ctx, t, delta, &d.out)
	return d.flush(ctx, acts)
}

// SetMembership hands the mount the disks' loops and, when not nil, the shard map's groups.
func (d *Daemon) SetMembership(ctx *core.Context, plans []meta.Group, disks []meta.DiskAddr, acts []core.Action) []core.Action {
	d.out.Reset()
	d.g.SetMembership(ctx, plans, disks, &d.out)
	return d.flush(ctx, acts)
}

// OnEvent hands the mount a meta answer, a chunk reply, either client's timer or a lost peer,
// reading the device dry before a meta answer (fsclient.Mount.OnEvent); a read's error is left for
// the next Serve.
func (d *Daemon) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	if ev.Kind == core.EvNetRecv && ev.Msg.Group() {
		acts, _ = d.serve(ctx, acts, -1)
	}
	d.out.Reset()
	d.g.OnEvent(ctx, ev, &d.out)
	return d.flush(ctx, acts)
}

// Serve reads and serves up to batch requests from the device; ErrGone once the kernel ended the
// connection.
func (d *Daemon) Serve(ctx *core.Context, acts []core.Action) ([]core.Action, error) {
	return d.serve(ctx, acts, batch)
}

// Quit reads the device dry, which finds a connection the kernel ended, then starts committing what
// the mount's open files are owed before the daemon stops (fsclient.Mount.Quit).
func (d *Daemon) Quit(ctx *core.Context, acts []core.Action) []core.Action {
	acts, _ = d.serve(ctx, acts, -1)
	d.out.Reset()
	d.g.Quit(ctx, time.Now().UnixNano(), &d.out)
	return d.flush(ctx, acts)
}

// Serving reports whether the device is attached and the kernel has not ended its connection.
func (d *Daemon) Serving() bool { return d.buf != core.NoBuf && d.broken == nil }

// Halted is why the daemon must stop, as it could neither write its state nor have the holder drop the mount, nil while
// it need not: a successor goes on from the state before.
func (d *Daemon) Halted() error {
	if !d.halted {
		return nil
	}
	return d.broken
}

// Lives reports whether the kernel still holds the mount, as it does one whose device failed the
// daemon, which a successor may take from the holder.
func (d *Daemon) Lives() bool { return d.buf != core.NoBuf && !errors.Is(d.broken, ErrGone) }

// Owing appends to dst the inodes a stop still waits for (fsclient.Mount.Owing).
func (d *Daemon) Owing(dst []uint64) []uint64 { return d.g.Owing(dst) }

// serve reads and serves up to limit requests from the device, or all it holds for a limit below 0;
// none before Attach. Once the kernel ended the connection it reads the device no more, whose
// descriptor the driver closes, and has the mount release what is open (fsclient.Mount.Gone).
func (d *Daemon) serve(ctx *core.Context, acts []core.Action, limit int) ([]core.Action, error) {
	for i := 0; i != limit && d.broken == nil && d.buf != core.NoBuf; i++ {
		buf := ctx.Pool.Bytes(d.buf)[:ReadBuffer]
		n, err := d.dev.Read(buf)
		if errors.Is(err, ErrGone) {
			d.broken = err
			d.out.Reset()
			d.g.Gone(ctx, &d.out)
			return d.flush(ctx, acts), err
		}
		if err != nil {
			return acts, err
		}
		if n == 0 {
			break
		}
		d.out.Reset()
		err = d.g.Request(ctx, time.Now().UnixNano(), buf[:n], &d.out)
		acts = d.flush(ctx, acts)
		if err != nil {
			return acts, err
		}
	}
	return acts, d.broken
}

// flush reads what the mount asked of each process, rewrites the mount's state if it
// changed, writes the replies it framed and appends its actions to acts.
func (d *Daemon) flush(ctx *core.Context, acts []core.Action) []core.Action {
	d.g.Flush(ctx, &d.out, d.opener, func() { _ = d.writeState() }, d.write)
	if d.halted {
		return acts
	}
	if d.kept != nil {
		d.punched = cmp.Or(d.punched, d.kept.giveBack())
	}
	for _, dr := range d.out.Drops {
		d.cfg.Drop(dr)
	}
	return append(acts, d.out.Actions...)
}

// DropDone takes the end of the drop of token.
func (d *Daemon) DropDone(ctx *core.Context, token uint64, end fsclient.DropEnd, acts []core.Action) []core.Action {
	d.out.Reset()
	d.g.DropDone(ctx, token, end, &d.out)
	return d.flush(ctx, acts)
}

// opener reads the credentials of p's process from /proc, or the call its thread waits in, nil when
// it cannot, as once it exited. A process's
// capabilities count only in the daemon's user namespace: root of a namespace of its own holds
// them over that namespace's objects, not the mount's.
func (d *Daemon) opener(p fsclient.Opener) *fsclient.Creds {
	pid := p.PID
	proc := "/proc/" + strconv.FormatUint(uint64(pid), 10)
	if p.Call {
		return &fsclient.Creds{Call: d.callOf(pid, func() ([]byte, error) { return os.ReadFile(proc + "/syscall") })}
	}
	b, err := os.ReadFile(proc + "/status")
	if err != nil || pid == 0 || !parseStatus(b, &d.creds) {
		return nil
	}
	ns, err := os.Readlink(proc + "/ns/user")
	if err != nil {
		return nil
	}
	if self, err := os.Readlink("/proc/self/ns/user"); err != nil || ns != self {
		d.creds.Override = false
	}
	return &d.creds
}

const capDacOverride = 1

// parseStatus takes the supplementary groups of a /proc/<pid>/status and whether its effective
// capabilities hold CAP_DAC_OVERRIDE into c; false unless it holds both lines, well formed.
func parseStatus(b []byte, c *fsclient.Creds) bool {
	c.Groups, c.Override = c.Groups[:0], false
	var groups, caps bool
	for line := range bytes.Lines(b) {
		k, v, _ := bytes.Cut(line, []byte(":"))
		switch string(k) {
		case "Groups":
			for f := range bytes.FieldsSeq(v) {
				g, err := strconv.ParseUint(string(f), 10, 32)
				if err != nil {
					return false
				}
				c.Groups = append(c.Groups, uint32(g))
			}
			groups = true
		case "CapEff":
			e, err := strconv.ParseUint(string(bytes.TrimSpace(v)), 16, 64)
			if err != nil {
				return false
			}
			c.Override, caps = e&(1<<capDacOverride) != 0, true
		}
	}
	return groups && caps
}

// write writes reply frame to the device, unless the mount broke: once its state could not be
// written, a successor would adopt a state that does not cover the reply.
func (d *Daemon) write(frame []byte) {
	if d.broken != nil {
		return
	}
	switch err := d.dev.Write(frame); {
	case errors.Is(err, unix.EINVAL):
		d.broken = fmt.Errorf("fuse: the kernel refused a reply's frame: %w", err)
	case err != nil && !errors.Is(err, ErrGone):
		d.refused = err
	}
}
