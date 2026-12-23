package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A request sent before a restore, its answer lost, whose connection's loss the client notices only
// once it has a new session and the restored group's map, fails: sent again to the restored group a
// mkdir would make its slot's counter anew, and the slot's lost files' inode numbers with it, and a
// lock would leave the key of a session that is gone. One whose session goes on is sent again.
func TestNothingSentBeforeARestoreReachesTheRestoredGroup(t *testing.T) {
	const root = meta.RootInode
	for _, c := range []struct {
		name string
		req  func(ino, fh, dir uint64) fuseproto.Request
		// dead has a client that died leave bytes past the size, which the request settles first.
		dead bool
	}{
		{name: "mkdir", req: func(_, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: root, Name: []byte("n"), Mode: 0o755}
		}},
		{name: "create", req: func(_, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: root, Name: []byte("n"), Mode: uint32(meta.ModeFile | 0o644)}
		}},
		{name: "symlink", req: func(_, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSymlink, NodeID: root, Name: []byte("n"), NewName: []byte("to")}
		}},
		{name: "unlink", req: func(_, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: root, Name: []byte("f")}
		}},
		{name: "rmdir", req: func(_, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: root, Name: []byte("d")}
		}},
		{name: "rename", req: func(_, _, dir uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: root, Name: []byte("f"), NewDir: dir, NewName: []byte("g")}
		}},
		{name: "link", req: func(ino, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: root, OldNodeID: ino, Name: []byte("l")}
		}},
		{name: "chmod", req: func(ino, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}
		}},
		{name: "truncate", req: func(ino, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 40}}
		}},
		{name: "setxattr", req: func(ino, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetxattr, NodeID: ino, Name: []byte("user.a"), Data: []byte("v"), Size: 1}
		}},
		{name: "fsync", req: func(ino, fh, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}
		}},
		{name: "flock", req: func(ino, fh, _ uint64) fuseproto.Request {
			return lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, true)
		}},
		{name: "fcntl lock", req: func(ino, fh, _ uint64) fuseproto.Request {
			return lk(fuseproto.OpSetlk, ino, fh, 1, 0, 9, fuseproto.LockWrite, false)
		}},
		{name: "settle", dead: true, req: func(ino, _, _ uint64) fuseproto.Request {
			return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 16384}}
		}},
	} {
		for _, session := range []uint64{7, 8} {
			h := newMount(t, Config{})
			dir := h.mkdir(root, "d")
			ino, fh := h.create(root, "f")
			g, out := h.gate(7)
			h.ok(h.write(ino, fh, 0, make([]byte, 100)))
			if c.dead {
				h.deadWrite(ino, 8192)
			}
			at := core.NodeID{Node: 77, Loop: 1}
			mapped := func(group uint64) {
				g.SetMembership(&h.ctx, []meta.Group{{ID: 1}, {ID: group, Start: []byte{meta.SpaceVolume}, Voters: []meta.Replica{{ID: 1, Node: at.Node, Disk: 9}}}}, []meta.DiskAddr{{Disk: 9, At: at}}, out)
			}
			sent := func(group uint64) (n int) {
				for i := range out.Actions {
					a := &out.Actions[i]
					if to, kind, _, ok := meta.Peek(&a.Msg); a.Kind == core.ActNetSend && ok && kind == meta.KindTxn && to == group {
						n++
					}
				}
				return n
			}
			mapped(2)
			h.held = true
			u := h.send(c.req(ino, fh, dir))
			for len(h.sent) == 0 && len(h.reads) > 0 {
				rs := h.reads
				h.reads = nil
				for _, rd := range rs {
					h.answerRead(rd)
				}
				h.serve()
			}
			if len(h.sent) != 1 {
				t.Fatalf("a %s sent %d Txns", c.name, len(h.sent))
			}
			for _, w := range h.m.waits {
				if w.o.look.settling != c.dead {
					t.Fatalf("a %s settles: %v", c.name, !c.dead)
				}
			}
			g.txn(&h.ctx, h.sent[0])
			if sent(2) != 1 {
				t.Fatalf("the %s's Txn did not go to its group's leader", c.name)
			}
			g.SetSession(&h.ctx, session, meta.SessionLease, out)
			mapped(3)
			replies := out.Replies
			out.Replies = nil
			out.Reset()
			g.OnEvent(&h.ctx, &core.Event{Kind: core.EvPeerLost, Peer: at}, out)
			if session == 7 {
				if sent(3) != 1 {
					t.Errorf("a %s whose session goes on was not sent again", c.name)
				}
				continue
			}
			if n := sent(3); n != 0 {
				t.Errorf("a %s from before the restore was sent to the restored group", c.name)
				continue
			}
			h.out.Replies = append(replies, out.Replies...)
			h.serve()
			h.errno(u, EIO)
		}
	}
}
