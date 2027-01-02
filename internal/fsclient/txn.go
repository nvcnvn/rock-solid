package fsclient

import (
	"cmp"
	"errors"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// sendTxn sends o's Txn, naming the oldest request the mount waits for.
func (m *Machine) sendTxn(o *op, out *Output) {
	if o.fs.Txn.Replay != nil {
		o.mreq.Oldest = m.oldest()
		o.fs.Txn.Oldest = o.mreq.Oldest
		m.resends(o)
		if o.req.Opcode == fuseproto.OpCreate && !o.trunc {
			// The name being there fails only an O_EXCL one, so its check records nothing, and the create may go
			// again under its ID, unless a copy of it is under way, which the record keeps from making the file.
			o.fs.Txn.Ops[0].Final = o.req.Flags&oExcl != 0 || o.copied
		}
	}
	s := TxnSend{Token: m.token(o, 0, waitTxn), Txn: &o.fs.Txn}
	if o.req.Opcode == fuseproto.OpCreate && !o.trunc && !m.plant.noRegister {
		// The owner registers the open with the Txn (purge_create): the CREATE holds the file from here on, so that no
		// other open or close of it here comes between, and a re-registration finds it in flight.
		s.Opens, s.Session = o.child, o.session
		o.registers, o.fetch = o.child, m.seq
	}
	out.Txns = append(out.Txns, s)
}

// TxnDone settles TxnSend token with its Result or error.
func (m *Machine) TxnDone(ctx *core.Context, token uint64, r *meta.Result, err error, out *Output) {
	m.pool, m.tick = ctx.Pool, ctx.Now
	w, ok := m.waits[token]
	if !ok {
		return
	}
	delete(m.waits, token)
	o := w.o
	o.pending--
	if errResend(err) {
		// A metadata restore waits for the sessions before it to be fenced, so what one of them sent
		// must not reach the restored group: a mkdir would give lost files' inode numbers again. Only a
		// reservation is of no session.
		if o.req.Opcode == opReserveInodes || o.req.Opcode == opReserveSlots || cmp.Or(o.lsess, o.session) == m.cfg.Session {
			o.copied, o.twice = true, o.fs.Txn.Replay == nil
			m.sendTxn(o, out)
			return
		}
		err = meta.ErrFenced
	}
	if o.look.settling {
		m.settleDone(o, r, err, out)
		return
	}
	switch o.req.Opcode {
	case opReserveInodes:
		if err == nil && r.FailedCheck == -1 && len(r.Updated) == 1 {
			m.alloc.InodesReserved(o.slot, r.Updated[0])
		} else {
			m.alloc.InodesFailed(o.slot)
		}
		m.internalDone(o, out)
		return
	case opReserveSlots:
		if err == nil && r.FailedCheck == -1 && len(r.Updated) == 1 {
			m.alloc.SlotsReserved(r.Updated[0], m.cfg.SlotLimit)
		} else {
			m.alloc.SlotsFailed()
		}
		m.internalDone(o, out)
		return
	}
	if err != nil && m.settleAgain(o, err, out) {
		return
	}
	if errors.Is(err, meta.ErrForgotten) {
		m.forgottenCalls, o.settled = m.forgottenCalls+1, true
	}
	if err != nil {
		m.failFor(o, causeOfMeta(err), EIO, out)
		return
	}
	o.settled, o.replayed = true, r.Replayed
	o.earlier = r.Replayed && o.rebuilt > 0 && !(o.stamps() && meta.Stamped(r, o.rebuilt))
	if r.FailedCheck >= 0 {
		m.refused(o)
		o.registers = 0
	}
	if o.brought = r.Opened != nil; o.brought {
		v := r.Opened
		if m.plant.createOwnAttrs {
			v = meta.AppendAttr(nil, &o.attr)
		}
		start := len(o.vbuf)
		o.vbuf = append(o.vbuf, v...)
		o.got[0], o.scan = got{o.vbuf[start:len(o.vbuf):len(o.vbuf)], true}, o.scan[:0]
	}
	// A resent request's replayed failure indexes the Txn of a first send that may have been
	// another process's, which this one, rebuilt from what it read, need not match. That send
	// applied nothing, so the request runs again, under an ID whose record decides. A failure
	// replayed under that ID too answers a call that makes a name, whose Txn is the same each time.
	f := r.FailedCheck
	foreign := f >= 0 && o.foreign()
	if foreign && o.mreq.ID&1 == 0 {
		o.again, o.local = true, 0
		if o.req.Opcode == fuseproto.OpCreate && o.req.Flags&(oTrunc|oExcl) == oTrunc {
			o.mreq.ID |= 1
			o.opens, o.settled, o.step = true, false, createOpen
			m.run(o, out)
			return
		}
		m.rerun(o, EIO, out)
		return
	} else if f >= 0 && o.local != 0 {
		m.fail(o, o.local, out)
		return
	} else if foreign && o.trunc {
		m.fail(o, ESTALE, out)
		return
	} else if foreign && !made(o) {
		m.failFor(o, causeHandover, EIO, out)
		return
	} else if f >= 0 && o.earlier && !made(o) {
		// The failure is of a Txn o built before its last, whose checks need not be the last one's. As it applied nothing, and its record
		// keeps any other copy from doing so, the call goes on under an ID of its own.
		o.again, o.copied, o.rebuilt = true, false, 0
		m.rerun(o, ESTALE, out)
		return
	} else if f >= 0 {
		c := &o.fs.Txn.Ops[f]
		switch {
		case c.Absent && o.req.Opcode == fuseproto.OpCreate && o.req.Flags&oExcl == 0 && entryKey(c.Key):
			o.step = createOpen
			m.run(o, out)
		case !c.Final && m.plant.changedCommitClears && (o.req.Opcode == fuseproto.OpFlush || o.req.Opcode == fuseproto.OpFsync):
			m.committed(o, m.node(o.req.NodeID))
			m.empty(o, out)
		case !c.Final:
			if o.step, o.again, o.settled = 0, true, false; o.copied {
				o.rebuilt++
			}
			m.run(o, out)
		case c.Kind == meta.OpCheckEmpty:
			m.fail(o, ENOTEMPTY, out)
		case c.Absent:
			m.fail(o, EEXIST, out)
		default:
			m.fail(o, ENOENT, out)
		}
		return
	}
	if r.Replayed && o.trunc && (len(r.Updated) == 0 || r.Updated[len(r.Updated)-1] != o.child) {
		// The first send opened another file, which the name no longer holds: the kernel walks the path again.
		m.fail(o, ESTALE, out)
		return
	}
	if r.Replayed && made(o) && len(r.Updated) > 0 {
		if child := r.Updated[len(r.Updated)-1]; child != o.child {
			m.leaveMade(o, out)
			o.child, o.registers = child, 0
		}
		o.fresh = false
		m.readLeft(o, o.child, out)
		return
	}
	if o.foreign() && m.byAnother(o, out) {
		return
	}
	if o.fs.Txn.Ops[0].Kind == meta.OpCheckField {
		u := r.Updated
		for _, op := range o.fs.Txn.Ops {
			if op.Kind != meta.OpUpdate || len(u) == 0 {
				continue
			}
			if op.Off == meta.AttrMtime {
				o.attr.Mtime = meta.TimeOf(u[0])
			}
			u = u[1:]
		}
	}
	o.step = -1
	m.run(o, out)
}
