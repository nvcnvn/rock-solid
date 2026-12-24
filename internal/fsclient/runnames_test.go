package fsclient

import (
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// rename gives the file named name a new name and no inode, so a request that may still apply to
// the old one touches no file the processes open; it returns the new name, or "" for none.
func (r *fsRun) rename(name []byte) string {
	for i := range r.files {
		if f := &r.files[i]; f.name == string(name) {
			f.name, f.ino = f.name+"'", 0
			return f.name
		}
	}
	return ""
}

// churn has daemon d unlink file f and create it again, as setup does, while processes of both
// daemons may have it open, or sends a create the last churn parked. A file with no inode has
// none to unlink, and an adopting daemon's setup waits for the root's Txn.
func (r *fsRun) churn(d *daemon, f *runFile) {
	switch {
	case r.recreates:
		return
	case f.ino != 0:
		d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(f.name)}, createStep(f.name))
	case !d.parked:
		return
	}
	d.parked = false
	if !d.waiting {
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, d.next) })
	}
}

// createStep is setup's CREATE of name in the root directory.
// createStep makes file a by CREATE, which commits alloc_end 1, and b by MKNOD, which leaves it 0,
// so the runs write both a file's first chunk without a raise and one past alloc_end.
func createStep(name string) fuseproto.Request {
	op := fuseproto.OpCreate
	if strings.HasPrefix(name, "b") {
		op = fuseproto.OpMknod
	}
	return fuseproto.Request{Opcode: op, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644)}
}
