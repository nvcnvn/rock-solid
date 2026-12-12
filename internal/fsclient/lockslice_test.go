package fsclient

import (
	"errors"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lockFacts is a lock run's error and the facts it names, for the steps of the run's tape it
// slices to.
type lockFacts struct {
	error
	facts sim.Facts
}

func (e lockFacts) Unwrap() error { return e.error }

// note records a step of node n's, on the run's file at owner's ID unless owner is 0, at the run's
// step. A read's or Txn's answer is a step on the file at 0, which a failure's facts name only
// when they name owner 0, so a slice shows the owners' requests and the nodes' faults.
func (r *lockRun) note(n int, owner uint64, format string, a ...any) {
	var ino uint64
	if owner != 0 {
		ino = r.ino
	}
	r.tape.Record(ino, owner, n, format, a...)
}

// uniqueName is request ID u as a step names it, marked when it is a resend.
func uniqueName(u uint64) string {
	if u&fuseproto.UniqueResend != 0 {
		return fmt.Sprintf("%d (resend)", u&^fuseproto.UniqueResend)
	}
	return fmt.Sprint(u)
}

// requestName is req as a step names it: its ID, its opcode and a lock request's type.
func requestName(req *fuseproto.Request) string {
	b := req.Opcode.AppendName(append([]byte(uniqueName(req.Unique)), ' '))
	switch req.Opcode {
	case fuseproto.OpGetlk, fuseproto.OpSetlk, fuseproto.OpSetlkw:
		b = append(b, [...]string{" F_RDLCK", " F_WRLCK", " F_UNLCK"}[req.Lock.Type]...)
		if req.OpFlags&fuseproto.LockFlock != 0 {
			b = append(b, " flock"...)
		}
	}
	return string(b)
}

// errnoNames are the lock run's answers' names.
var errnoNames = map[fuseproto.Errno]string{0: "0", EINTR: "EINTR", EAGAIN: "EAGAIN", EDEADLK: "EDEADLK", EIO: "EIO", ENOENT: "ENOENT", ESTALE: "ESTALE", EINVAL: "EINVAL"}

// errnoName is answer e's name, or its number.
func errnoName(e fuseproto.Errno) string {
	if s, ok := errnoNames[e]; ok {
		return s
	}
	return fmt.Sprint(int32(e))
}

// nodeOf is the index of node n.
func (r *lockRun) nodeOf(n *lockNode) int { return slices.Index(r.nodes, n) }

// ownerFacts is what a failure about owners ids names: their steps and their nodes', from the
// last step one of them relied on no lock and waited on nothing.
func (r *lockRun) ownerFacts(ids ...uint64) sim.Facts {
	f := sim.Facts{Inode: r.ino, Sizes: ids, From: core.Tick(r.steps), To: core.Tick(r.steps)}
	for _, o := range r.owners {
		if !slices.Contains(ids, o.id) {
			continue
		}
		f.From = min(f.From, o.free)
		if !slices.Contains(f.Nodes, o.node) {
			f.Nodes = append(f.Nodes, o.node)
		}
	}
	return f
}

// sessionFacts is what a failure about sessions names: the steps of the nodes that held them and
// of those nodes' owners, from the run's start.
func (r *lockRun) sessionFacts(sessions ...uint64) sim.Facts {
	var ids []uint64
	for _, s := range sessions {
		if n, ok := r.sessions[s]; ok {
			for _, o := range r.owners {
				if o.node == n {
					ids = append(ids, o.id)
				}
			}
		}
	}
	return r.ownerFacts(ids...)
}

// keyFacts is what a key of session's in mode left behind names: the owners the session's node's
// mount holds a lock of that mode for, or else every owner of the node.
func (r *lockRun) keyFacts(session uint64, mode uint8) sim.Facts {
	n, ok := r.sessions[session]
	if !ok {
		return r.sessionFacts(session)
	}
	var ids []uint64
	for _, l := range r.nodes[n].h.m.Locks(nil) {
		if l.Mode == mode && !slices.Contains(ids, l.Owner) {
			ids = append(ids, l.Owner)
		}
	}
	if len(ids) == 0 {
		return r.sessionFacts(session)
	}
	return r.ownerFacts(ids...)
}

// lockErrorf is fmt.Errorf's error naming facts f.
func lockErrorf(f sim.Facts, format string, a ...any) error {
	return lockFacts{fmt.Errorf(format, a...), f}
}

// sliced is err followed by the steps of the run's tape its facts name.
func (r *lockRun) sliced(err error) error {
	var lf lockFacts
	if !errors.As(err, &lf) {
		return err
	}
	b := []byte(err.Error())
	b = append(b, "\nthe steps it names:"...)
	for i, st := range r.tape.Slice(lf.facts) {
		b = fmt.Appendf(b, "\n  %d. at step %d: %s", i+1, st.At, st.What)
	}
	return errors.New(string(b))
}
