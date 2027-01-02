package fsclient

import (
	"errors"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// cause is why the mount failed a request with an input/output error, or, for causeLost, with the errno of the lost writes.
type cause uint8

const (
	causeOther cause = iota
	causeSuspend
	causeSession
	causeLost
	causeUnfound
	causeChunk
	causeMeta
	causeHandover
	causeMemory
	causes
)

var causeNames = [causes]string{
	causeOther:    ops.FailedOther,
	causeSuspend:  ops.FailedSuspend,
	causeSession:  ops.FailedSession,
	causeLost:     ops.FailedLost,
	causeUnfound:  ops.FailedUnfound,
	causeChunk:    ops.FailedChunk,
	causeMeta:     ops.FailedMeta,
	causeHandover: ops.FailedHandover,
	causeMemory:   ops.FailedMemory,
}

// failures counts the requests failed of one cause, with the newest one's time, opcode and inode, and how many News told, when.
type failures struct {
	n, told    uint64
	at, toldAt core.Tick
	op         fuseproto.Opcode
	ino        uint64
}

// causeOf is the cause of a chunk call that ended in s.
func causeOf(s chunkstore.Status) cause {
	if s == chunkstore.StatusUnfound {
		return causeUnfound
	}
	return causeChunk
}

// causeOfMeta is the cause of a metadata call that ended in err.
func causeOfMeta(err error) cause {
	if errors.Is(err, meta.ErrFenced) {
		return causeSession
	}
	return causeMeta
}

// failFor is fail with the cause its facts give.
func (m *Machine) failFor(o *op, c cause, errno fuseproto.Errno, out *Output) {
	o.cause = c
	m.fail(o, errno, out)
}

// countFailure counts o, about to be answered errno, if a program sent it and errno says that something is wrong.
func (m *Machine) countFailure(o *op, errno fuseproto.Errno) {
	if errno != EIO && o.cause != causeLost {
		return
	}
	f := &m.failures[o.cause]
	f.n, f.at, f.op, f.ino = f.n+1, m.tick, o.req.Opcode, o.req.NodeID
}

// resume is what the mount did about a time its host slept: when, how long the host slept, or that only the marker of a restored
// or moved virtual machine told of it, the files whose attributes it had the kernel drop, and, of a take from a predecessor, the
// time slept that its state carried and the one the mount read.
type resume struct {
	at, slept, was, is core.Tick
	moved              bool
	files              uint32
}

// since is the resume that ctx's clocks show since the mount's Sleep. The time slept is the difference of two clocks read one after
// the other, so it may read a little below the Sleep's.
func (g *Mount) since(ctx *core.Context) resume {
	return resume{at: max(ctx.Now, 1), slept: core.Tick(max(int64(ctx.Slept-g.slept.Slept), 0)), was: g.slept.Slept, is: ctx.Slept, moved: ctx.Marker != g.slept.Marker}
}

// failureFacts fills f's failed requests, the last resume and the take from a predecessor.
func (g *Mount) failureFacts(now core.Tick, f *ops.Mount) {
	if g.m != nil {
		for c := range g.m.failures {
			if n := &g.m.failures[c]; n.n != 0 {
				f.Failed = append(f.Failed, n.fact(cause(c), n.n, now))
			}
		}
	}
	if g.resume.at != 0 {
		f.Resume = g.resume.fact(now)
	}
	if t := g.takeover; t.at != 0 {
		f.Takeover = &ops.MountTakeover{Host: *t.fact(now), SavedSleptUs: t.was, ReadSleptUs: t.is}
	}
}

func (n *failures) fact(c cause, count uint64, now core.Tick) ops.MountFailed {
	return ops.MountFailed{Why: causeNames[c], Count: count, AgeUs: now - min(n.at, now), Op: string(appendOpcode(nil, n.op)), Inode: n.ino}
}

func (r *resume) fact(now core.Tick) *ops.MountResume {
	return &ops.MountResume{AgeUs: now - min(r.at, now), SleptUs: r.slept, Moved: r.moved, DroppedFiles: r.files}
}

// newsEvery is how often the daemon's log names the requests failed of one cause.
const newsEvery core.Tick = 60_000_000

// News fills f as Fact does with what the daemon's log has yet to say of failed requests, a resume and a take from a predecessor,
// and reports whether there is any. One cause's requests are named at most once in newsEvery, Count being those since. It allocates
// nothing while there is none.
func (g *Mount) News(now core.Tick, f *ops.Mount) bool {
	f.Failed, f.Resume, f.Takeover = f.Failed[:0], nil, nil
	if g.m != nil {
		for c := range g.m.failures {
			if n := &g.m.failures[c]; n.n != n.told && (n.toldAt == 0 || now-n.toldAt >= newsEvery) {
				f.Failed = append(f.Failed, n.fact(cause(c), n.n-n.told, now))
				n.told, n.toldAt = n.n, max(now, 1)
			}
		}
	}
	if g.resume.at != g.resumeTold {
		f.Resume, g.resumeTold = g.resume.fact(now), g.resume.at
	}
	if t := g.takeover; t.at != 0 && !g.takeoverTold {
		f.Takeover, g.takeoverTold = &ops.MountTakeover{Host: *t.fact(now), SavedSleptUs: t.was, ReadSleptUs: t.is}, true
	}
	return len(f.Failed) > 0 || f.Resume != nil || f.Takeover != nil
}

// failed ends o, whose Read failed: a drain unanswered, which its owner asks again; an internal
// read of the shard's f key as a slot reservation that got no answer; any other request with its
// errno.
func (m *Machine) failed(o *op, out *Output) {
	if o.req.Opcode == opDrain {
		m.note(o, trace.FileRefused, o.req.NodeID, uint64(trace.FileDrain))
		n := m.node(o.req.NodeID)
		n.draining = false
		m.keep(n)
		m.end(o, out)
		return
	}
	if o.req.Opcode == opStill {
		m.done(o)
		return
	}
	if o.req.Opcode == opLostName {
		m.lookedFor(o, out)
		return
	}
	if o.req.Opcode == opSum {
		m.sumEnded(o, out)
		return
	}
	if o.req.Opcode == opVolume {
		m.use.recording = false
		m.internalDone(o, out)
		return
	}
	if o.req.Opcode == opSize {
		m.sizeEnded(o, out)
		return
	}
	if o.req.Opcode == opReadFree {
		m.alloc.SlotsFailed()
		m.internalDone(o, out)
		return
	}
	m.fail(o, o.errno, out)
}
