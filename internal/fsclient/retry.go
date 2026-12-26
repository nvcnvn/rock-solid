package fsclient

import "github.com/nvcnvn/rock-solid/internal/fuseproto"

// rerun sends o, whose first send failed, from step 0 again under a replay ID of its own, its
// unique with bit 0 set, which the kernel never sets in a request's: the first ID's record would
// answer the failed check again. A resent request's failure decided before the store answers
// asks that ID's record. A second loss answers errno.
func (m *Machine) rerun(o *op, errno fuseproto.Errno, out *Output) {
	if o.mreq.ID&1 != 0 && !o.opens {
		m.fail(o, errno, out)
		return
	}
	o.mreq.ID |= 1
	o.opens = false
	o.step, o.settled = 0, false
	m.run(o, out)
}

// recommit sends o, whose record holds another Txn than its last, a commit or a raise (foreign), from step 0 again under no replay ID, as
// the mount's own commits go. An ID of its own could hold a record too, of a second daemon that died in this or of a second lost answer, and
// fail a call that lost nothing. Its Txn compares what it changes, so it may reach the store twice.
func (m *Machine) recommit(o *op, out *Output) {
	o.fs.Req, o.step, o.settled = nil, 0, false
	m.run(o, out)
}

// remake has CREATE o, whose name another node's file held and lost, make the name again, under the same
// replay ID unless its failed check was final, and so recorded.
func (m *Machine) remake(o *op, out *Output) {
	o.again = true
	if o.fs.Txn.Ops[0].Final {
		o.copied = false
		m.rerun(o, ESTALE, out)
		return
	}
	o.step = 0
	m.run(o, out)
}

// unsure reports a request the kernel resent after a restart, or one whose Txn went again (copied),
// failing before the store recorded an answer: the first send may have made the change that fails
// it, or may make it yet, so its record decides, or the failure's keeps it from applying. A LINK
// answers the attributes it read, so it needs them.
func (m *Machine) unsure(o *op) bool {
	if o.req.Unique&fuseproto.UniqueResend == 0 && !o.copied || o.settled || o.local != 0 {
		return false
	}
	switch o.req.Opcode {
	case fuseproto.OpUnlink, fuseproto.OpRmdir, fuseproto.OpRename, fuseproto.OpSetxattr, fuseproto.OpRemovexattr:
		return true
	case fuseproto.OpLink:
		return o.attr.Nlink > 0
	}
	return false
}

// probe sends a Txn under o's replay key that fails unless the record answers, and then errno.
func (m *Machine) probe(o *op, errno fuseproto.Errno, out *Output) {
	dir := o.req.NodeID
	if o.req.Opcode == fuseproto.OpRename {
		dir = o.req.NewDir
	}
	o.local, o.step, o.child, o.over = errno, 3, 0, 0
	m.build(o, o.fs.Resent(dir, o.req.NodeID, o.req.Name), out)
}

// onName reports a call that tries again for as long as other nodes change its name.
func onName(o *op) bool {
	switch o.req.Opcode {
	case fuseproto.OpUnlink, fuseproto.OpRmdir, fuseproto.OpRename, fuseproto.OpCreate:
		return true
	}
	return false
}

// modeSticky is S_ISVTX.
const modeSticky = 0o1000

// sticky reports that o, a retry, may remove or move a file of dir only if its caller owns the file: the kernel
// checked the sticky bit on the one it looked up, not on the one the name holds since. On ESTALE it looks the
// name up again and checks that one, as only it knows whether the caller has CAP_FOWNER.
func (m *Machine) sticky(o *op, dir uint64) bool {
	d, uid := &m.node(dir).attr, uint64(o.req.UID)
	return o.again && uid != 0 && uid != d.UID && (d.Nlink == 0 || d.Mode&modeSticky != 0)
}
