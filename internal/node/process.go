package node

import (
	"errors"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Mount is a FUSE mount a process serves on its first loop beside its node (fuse.Daemon): each
// call that takes acts appends the actions it made to them.
type Mount interface {
	SetGrants(g *meta.GrantClient, writeBack int)
	SetSessions(t *chunkstore.SessionTable)
	Settled()
	SetSession(ctx *core.Context, session uint64, left core.Tick, acts []core.Action) []core.Action
	// Resumed takes the node's resume from a stop, after the node ended its session's lease.
	Resumed(ctx *core.Context, acts []core.Action) []core.Action
	Fenced() uint64
	SetTable(ctx *core.Context, t *chunkstore.Table, delta *chunkstore.Delta, acts []core.Action) []core.Action
	SetMembership(ctx *core.Context, plans []meta.Group, disks []meta.DiskAddr, acts []core.Action) []core.Action
	SetPools(pools []meta.PoolGrant)
	WantsTable() bool
	// Ready reports whether the mount can serve: it holds a session and a shard map placing every voter.
	Ready() bool
	// Initialized reports whether the kernel's INIT was answered.
	Initialized() bool
	// Owns reports whether timer t is the mount's.
	Owns(t core.TimerID) bool
	// OnEvent hands the mount one of its events. An error ends the mount: ErrMountGone once the
	// kernel ended its connection.
	OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) ([]core.Action, error)
	// Quit starts committing what the mount's open files are owed, and Owing appends to dst the
	// inodes whose commits a stop still waits for.
	Quit(ctx *core.Context, acts []core.Action) []core.Action
	Owing(dst []uint64) []uint64
	// Detached reports whether the mount was off its path at Quit while its connection still lasts,
	// in which the kernel may send writes made before the unmount.
	Detached() bool
	// Lives reports whether a mount was attached whose connection the kernel has not ended, though
	// its device may have failed.
	Lives() bool
}

// ErrMountGone is a mount whose connection the kernel ended.
var ErrMountGone = errors.New("node: the mount's connection is gone")

// HoldRetry is how long after a failed hold a process tries again: a second.
const HoldRetry core.Tick = 1_000_000

// QuitWait is how long a process asked to quit waits for its mount's commits: less than the 10 s the
// CSI mounter gives a daemon before it kills it.
const QuitWait core.Tick = 8_000_000

// ByeWait is how long a process that stops for good tries to end its session once its mount's
// commits ended, and how far past QuitWait it runs at most: still less than the mounter's 10 s.
const ByeWait core.Tick = 1_000_000

// CacheTrust outlasts every attribute timeout the kernel holds once the mount's lease ended: 1 s,
// counted up to 22.6% slow, less than 0.1 s after the reply ("How a session ends" in
// docs/design/sessions.md).
const CacheTrust core.Tick = 1_500_000

// QuitTimer ends each of those waits.
const QuitTimer core.TimerID = 0x70717569

// Step is what a process's driver does for it after a call, off the machine.
type Step uint8

const (
	// StepAttach mounts the volume and serves its device; a failure is Stop.
	StepAttach Step = iota + 1
	// StepHold hands the mount's device and state to the holder, off the loop, then HoldDone.
	StepHold
	// StepRelease has the holder drop the mount, off the loop.
	StepRelease
	// StepStop stops the process: Err says why.
	StepStop
)

// Process is a node process's wiring on its first loop: its NodeLoop and the Mount served beside
// it, if any. A start with a descriptor holder takes back the mount a predecessor left with it
// before the node starts (Taking, Adopt); each pass hands the mount the node's session first but
// on a resume, whose clocks may have stood still, then the event to the mount or the node, a
// resume to the mount once the node ended its lease, then the mount's fence, session, table and
// membership. The process mounts once the mount is ready unless it adopted one, hands the mount to
// the holder once the kernel's INIT is answered, again HoldRetry after a hold failed or the holder
// restarted, and has the holder release a mount that ended, never ahead of a hold in flight. Steps
// are what the driver does, in order; it empties them.
type Process struct {
	NodeLoop
	Mount     Mount
	WriteBack int
	Holder    bool
	Steps     []Step
	// Err is why the process stopped.
	Err error

	// GaveUp are the inodes whose commits had not ended after QuitWait.
	GaveUp []uint64

	quitAt            core.Tick
	quitting, stopped bool
	// handed is set once a successor could take the mount from the holder, byeFrom and byeUntil when
	// the process says goodbye for its session and gives up, 0 before it leaves.
	handed                   bool
	byeFrom, byeUntil        core.Tick
	taken, mounted, ended    bool
	held, holding, releasing bool
	holdAt                   core.Tick
	plants                   procPlants
}

type procPlants struct {
	// resumeSession hands the mount the node's session first in a resume's pass too (#43),
	// releaseFirst releases a mount that ended ahead of the hold in flight (a0bae76f), and
	// keepHeld ignores a restarted holder's close. byeHandedOver is the sessions model's
	// neg-bye-handoff, a goodbye for a mount a successor may take, and byeThenServe serves the mount
	// on after the goodbye.
	resumeSession, releaseFirst, keepHeld, byeHandedOver, byeThenServe bool
}

// Taking reports, once, before the first Begin, whether the driver takes the mount back from the
// holder: on finding one held it calls Adopt, and Stop if it cannot adopt it.
func (p *Process) Taking() bool {
	if p.taken || p.N != nil {
		return false
	}
	p.taken = true
	return p.Mount != nil && p.Holder
}

// Incarnation is the incarnation a start adopting a mount resumes under: its time on
// CLOCK_BOOTTIME, above every earlier start's.
func Incarnation(ctx *core.Context) uint64 { return uint64(ctx.Now) }

// Adopt resumes session, the adopted mount's, under inc, once the mount adopted it: the process
// does not mount again.
func (p *Process) Adopt(session, inc uint64) {
	p.Cfg.Resume, p.Cfg.Incarnation, p.mounted, p.handed = session, inc, true, true
}

// Stop stops the process for err, mounting nothing more.
func (p *Process) Stop(err error) {
	if p.Err == nil {
		p.Err = err
	}
	p.mounted, p.stopped = true, true
	p.Steps = append(p.Steps, StepStop)
}

// Quit has the process stop once its mount committed what its open files are owed, at the next pass
// if they are owed nothing, not before a detached mount's connection ended, and after QuitWait at
// the latest. A process whose mount no successor can take ends its session first (leaves). It
// mounts nothing more.
func (p *Process) Quit(ctx *core.Context) {
	if p.quitAt == 0 {
		p.mounted, p.quitAt = true, ctx.Now+QuitWait
	}
}

func (p *Process) quit(ctx *core.Context, acts []core.Action) []core.Action {
	if p.quitAt == 0 || p.stopped {
		return acts
	}
	if !p.quitting {
		p.quitting = true
		acts = p.Mount.Quit(ctx, acts)
		acts = append(acts, core.Action{Kind: core.ActSetTimer, Timer: QuitTimer, At: p.quitAt})
	}
	owing := p.Mount.Owing(nil)
	if p.byeUntil == 0 && (len(owing) > 0 || p.Mount.Detached()) && ctx.Now < p.quitAt {
		return acts
	}
	if p.byeUntil == 0 && len(owing) == 0 && p.leaves() {
		p.byeFrom = ctx.Now
		if p.Mount.Lives() {
			p.byeFrom += CacheTrust
		}
		p.byeUntil = min(p.byeFrom, p.quitAt) + ByeWait
		p.N.Leave(ctx, p.byeFrom, &p.Out)
		acts = append(acts, core.Action{Kind: core.ActSetTimer, Timer: QuitTimer, At: p.byeUntil})
	}
	if ctx.Now < p.byeUntil && !p.N.Left() {
		return acts
	}
	p.GaveUp = owing
	p.Stop(nil)
	return acts
}

// leaves reports whether the process, as it stops, ends its session rather than leave it to its lease:
// only with its mount's connection ended, or one no holder ever had, which ends with the process.
// Otherwise a successor may take the mount and resume the session, which every program on it needs.
func (p *Process) leaves() bool {
	return !p.Mount.Lives() || !p.handed && !p.Mount.Detached() || p.plants.byeHandedOver
}

// said reports whether the process said goodbye, after which nothing may go under its session: the
// mount gets nothing more, so that it sends no request it holds again.
func (p *Process) said(ctx *core.Context) bool {
	return p.byeUntil != 0 && ctx.Now >= p.byeFrom && !p.plants.byeThenServe
}

// Mounted reports whether the process mounted or adopted its mount.
func (p *Process) Mounted() bool { return p.mounted && p.Err == nil }

// OnEvent makes a pass of ev, nil for a pass that only takes what Take handed the node; the
// driver called Begin first. It leaves the node's actions in Out.
func (p *Process) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m := p.Mount
	if m != nil && p.said(ctx) {
		return p.leave(ctx, ev, acts)
	}
	resumed := ev != nil && ev.Kind == core.EvResumed
	if m != nil && (!resumed || p.plants.resumeSession) {
		acts = p.session(ctx, acts)
	}
	nowhere := false
	if ev != nil {
		acts, nowhere = notHere(ctx, &p.sv, ev, acts)
	}
	switch {
	case ev == nil || nowhere, ev.Kind == core.EvTimer && ev.Timer == QuitTimer:
	case m != nil && p.mounts(ev):
		var err error
		if acts, err = m.OnEvent(ctx, ev, acts); err != nil && !p.ended {
			p.end(errors.Is(err, ErrMountGone))
		}
	default:
		p.N.OnEvent(ctx, ev, &p.Out)
	}
	if err := p.N.Err(); err != nil && p.Err == nil {
		p.Stop(err)
	}
	if m == nil {
		return acts
	}
	if resumed {
		acts = m.Resumed(ctx, acts)
	}
	return p.take(ctx, acts)
}

// leave makes a pass of a process that said goodbye: the node's part alone.
func (p *Process) leave(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	switch {
	case ev == nil, ev.Kind == core.EvTimer && ev.Timer == QuitTimer:
	case p.mounts(ev):
		if ev.Kind == core.EvNetRecv {
			free(ctx, &ev.Msg)
		}
	default:
		p.N.OnEvent(ctx, ev, &p.Out)
	}
	return p.quit(ctx, acts)
}

// mounts reports whether ev is the mount's: a message or lost connection of a peer other than a
// control-plane voter, or one of its timers.
func (p *Process) mounts(ev *core.Event) bool {
	switch ev.Kind {
	case core.EvNetRecv, core.EvPeerLost:
		return !slices.Contains(p.Cfg.Ctls, ev.Peer)
	case core.EvTimer:
		return p.Mount.Owns(ev.Timer)
	}
	return false
}

// session hands the mount the node's grants, session table and session with its lease's time left.
// It goes first in a pass, since a new session fails what the old one's chunk client holds and
// frees its buffers, which a send of the pass may still name.
func (p *Process) session(ctx *core.Context, acts []core.Action) []core.Action {
	n, m := p.N, p.Mount
	m.SetGrants(n.Grants(), p.WriteBack)
	m.SetSessions(n.Sessions())
	id, left := n.Session(ctx)
	if n.Settled() {
		m.Settled()
	}
	return m.SetSession(ctx, id, left, acts)
}

// take hands the mount what the node output, starting a new session once an owner refused the
// mount's as fenced and asking for the placement table while the mount waits for one, then
// mounts or holds.
func (p *Process) take(ctx *core.Context, acts []core.Action) []core.Action {
	n, out, m := p.N, &p.Out, p.Mount
	if s := m.Fenced(); s != 0 {
		n.Fenced(ctx, s, out)
	}
	acts = p.session(ctx, acts)
	acts = m.SetTable(ctx, out.Table, out.Delta, acts)
	if out.Member {
		acts = m.SetMembership(ctx, out.Plans, out.Disks, acts)
		m.SetPools(out.Grants)
	}
	if m.WantsTable() {
		n.FetchTable(ctx, out)
	}
	n.GrantsDue(ctx, out)
	if !p.mounted && m.Ready() {
		p.mounted = true
		p.Steps = append(p.Steps, StepAttach)
	}
	p.hold(ctx)
	return p.quit(ctx, acts)
}

// hold hands the mount to the holder once the kernel's INIT is answered, and not before holdAt, nor
// once the process set out to end the session a successor would need.
func (p *Process) hold(ctx *core.Context) {
	if !p.Holder || p.held || p.ended || p.byeUntil != 0 || !p.mounted || p.Err != nil || ctx.Now < p.holdAt || !p.Mount.Initialized() {
		return
	}
	p.held, p.holding, p.handed = true, true, true
	p.Steps = append(p.Steps, StepHold)
}

// HoldDone takes the end of the hold in flight: a failed one is tried again HoldRetry later.
func (p *Process) HoldDone(ctx *core.Context, err error) {
	p.holding = false
	if err != nil {
		p.held, p.holdAt = false, ctx.Now+HoldRetry
	}
	if p.releasing {
		p.releasing = false
		p.Steps = append(p.Steps, StepRelease)
	}
}

// HolderLost takes the close of the connection a landed hold left open: the holder restarted and
// holds the mount no more, so the process holds it again HoldRetry later.
func (p *Process) HolderLost(ctx *core.Context) {
	if !p.holding && !p.plants.keepHeld {
		p.held, p.holdAt = false, ctx.Now+HoldRetry
	}
}

// end ends the mount; one the kernel ended, gone, the holder drops, after the hold in flight,
// which would otherwise reach it after the release and leave it holding an ended connection.
func (p *Process) end(gone bool) {
	p.ended = true
	if !gone || !p.Holder {
		return
	}
	if p.holding && !p.plants.releaseFirst {
		p.releasing = true
		return
	}
	p.Steps = append(p.Steps, StepRelease)
}

// Unhold reports whether the holder must drop the mount now that a write of its state failed:
// a successor would adopt an older list of its handles. It holds the mount no more; the driver
// releases it after the hold in flight, before any reply that state would have covered.
func (p *Process) Unhold() bool {
	h := p.Holder
	p.Holder, p.releasing = false, false
	return h
}
