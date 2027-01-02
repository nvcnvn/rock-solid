package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// grantHold is how long other answers wait for a lock's grant's drop, and then for its size: as long as the holder asks the kernel (sizeWait in internal/frontend/fuse).
const grantHold = core.Tick(10_000_000)

// granting reports a grant of a lock of ino that waits for the kernel's drop or size, for grantHold. Of
// the mount's root none does: the thread that asks opens it before it has named itself (grantAsks), and a directory has no pages to cut.
func (m *Machine) granting(ino uint64) bool {
	return ino != meta.RootInode && slices.ContainsFunc(m.locks, func(fl *fileLocks) bool { return fl.ino == ino && m.holdsAnswers(fl) })
}

func (m *Machine) holdsAnswers(fl *fileLocks) bool {
	return fl.busy != nil && !fl.busy.ended && fl.busy.step >= 4 && fl.busy.step <= 6 && m.tick < fl.holdEnds
}

// behindGrant has o, whose answer carries ino's attributes, wait while a lock of ino is granted, but for the request of the thread that asks
// for that grant. The kernel stores an answer's size first and cuts the page cache at it later, also once the lock is granted and its
// process's append is in the page but not yet sent: zeros would be stored in the record's place. A SETATTR of the size goes on: the kernel
// takes no other answer before its own, and cuts under the inode lock, which an append waits for. A CREATE that cuts the file goes on too: the
// file's READs and WRITEs wait for it, and the grant's drop for them.
func (m *Machine) behindGrant(o *op, ino uint64) bool {
	if m.plant.lockAnswersOthers || resizes(o) || o.trunc || !m.granting(ino) || m.asksForGrant(o, ino) {
		return false
	}
	m.grantBehind = append(m.grantBehind, o)
	return true
}

// asksForGrant reports whether o is the request of the thread that asks for a grant of a lock of ino.
func (m *Machine) asksForGrant(o *op, ino uint64) bool {
	return slices.ContainsFunc(m.locks, func(fl *fileLocks) bool {
		return fl.ino == ino && fl.asker != 0 && fl.asker == o.req.PID && m.holdsAnswers(fl)
	})
}

// letBehind runs the requests that waited for grants: those of a grant still to come wait again.
func (m *Machine) letBehind(out *Output) {
	ps := m.grantBehind
	m.grantBehind = nil
	for _, p := range ps {
		m.run(p, out)
	}
}

// grantAsks takes o if it is a grant's thread naming itself (fuseproto.GrantXattr), and reports whether it is: by its PID the thread's
// next request is told from others'. One in another PID namespace has none. A thread whose grant is not in hand, as one left from before
// the daemon's restart, is refused, so that it takes no other grant's place. Of two locks of a file, of both kinds, one thread asks at a
// time, as the cut of one's answer could come after the other's grant.
func (m *Machine) grantAsks(o *op, out *Output) bool {
	ino, token, ok := fuseproto.GrantOf(o.req.Name)
	if !ok || o.req.NodeID != meta.RootInode || o.step != 0 {
		return false
	}
	var own *fileLocks
	busy := false
	for _, fl := range m.locks {
		switch {
		case fl.ino != ino || fl.busy == nil || fl.busy.ended || fl.busy.step != 4:
		case fl.drop == token:
			own = fl
		case fl.asker != 0 && m.holdsAnswers(fl):
			busy = true
		}
	}
	switch {
	case own == nil || o.req.PID == 0 || o.req.UID != 0 || own.asker != 0 && own.asker != o.req.PID:
		m.fail(o, EOPNOTSUPP, out)
	case busy:
		m.grantBehind = append(m.grantBehind, o)
	default:
		own.asker, own.holdEnds = o.req.PID, m.tick+grantHold
		m.fail(o, ENODATA, out)
	}
	return true
}

// holdsEnd is when the first of the answers held goes on for want of its grant, 0 if none is held.
func (m *Machine) holdsEnd() core.Tick {
	if len(m.grantBehind) == 0 {
		return 0
	}
	end := core.Tick(0)
	for _, fl := range m.locks {
		if m.holdsAnswers(fl) && (end == 0 || fl.holdEnds < end) {
			end = fl.holdEnds
		}
	}
	return max(end, 1)
}

// sizing is what a lock request learns of its file's size while its grant waits.
type sizing struct {
	dropEnd DropEnd
	// grantSize is the size the mount showed as its grant asked for the drop, 0 for none, and grantLast the byte at the stored end, once
	// grantRead, which the READ whose raises is the grant read.
	grantRead bool
	grantSize uint64
	grantLast byte
	raises    *op
}

// DropDone takes the end of the Drop of token: the kernel holds no page of the file from before it.
func (m *Machine) DropDone(ctx *core.Context, token uint64, end DropEnd, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	w.o.pending--
	w.o.dropEnd = end
	m.run(w.o, out)
}

// raiseSize has the kernel, which could not be asked for the attributes, raise its size to the stored one before o is granted, by a
// store of the file's last byte. The byte is the one stored, read under the key, as a process without the lock can read the
// page in between the drops, and write it back whole through a mapping. It lies past every size the mount showed: a store within the kernel's
// size could undo such a process's write. A mount that showed none, as after its restart, stores it all the same. A size that went down, or whose
// last byte can't be read, stays as it is: then the kernel's attributes are dropped once more, so that it takes no answer to a request from before.
func (m *Machine) raiseSize(o *op, fl *fileLocks, out *Output) {
	ino := o.req.NodeID
	if o.lsess != m.cfg.Session {
		m.failFor(o, causeSession, EIO, out)
		return
	}
	if o.step == 5 {
		if m.older(o, ino) {
			m.fetch(o, ino, false, out)
			return
		}
		if n, ok := m.took(o, ino); ok && shown(n).Size > o.grantSize {
			o.step, o.grantSize, o.pending = 6, shown(n).Size, 1
			r := m.newOp()
			r.req, r.now = fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: o.req.Fh, Offset: o.grantSize - 1, Size: 1}, o.now
			r.fs.Volume, r.fs.Req, r.raises = m.cfg.Volume, nil, o
			m.run(r, out)
			return
		}
	} else if o.grantRead {
		o.step = 4
		if m.plant.lockZeroStored {
			o.grantLast = 0
		}
		out.Drops = append(out.Drops, Drop{Token: m.token(o, -1, waitDrop), Ino: ino, Size: o.grantSize, Last: o.grantLast})
		return
	}
	out.Replies = fuseproto.AppendInvalInode(out.Replies, ino, -1, 0)
	fl.dropped = true
	m.granted(o, fl, o.kept, out)
}
