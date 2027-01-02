package fsclient

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// losingNames is a mount whose daemon crashed with an acknowledged write to each file of names in its
// buffer, their writers since gone, and a second node's mount.
func losingNames(t *testing.T, names ...string) (h, o *mount, files map[string]uint64) {
	h = newMount(t, Config{Grants: granted(0, 16), WriteBack: 1 << 20})
	files = map[string]uint64{}
	fhs := map[string]uint64{}
	for _, n := range names {
		files[n], fhs[n] = h.create(meta.RootInode, n)
		h.ok(h.write(files[n], fhs[n], 0, []byte("old")))
		h.ok(h.sync(fuseproto.OpFsync, files[n], fhs[n]))
		h.ok(h.write(files[n], fhs[n], 0, []byte("new")))
	}
	h.crash()
	for _, n := range names {
		h.close(files[n], fhs[n], EIO)
	}
	return h, h.another(), files
}

func (h *mount) holdsLoss(ino uint64) bool { return h.m.unreported.of(ino) != nil }

// Another node puts a new file at the name an unlink or a rename takes away, after the call read which file the
// name held. The call goes on with the new file. The loss of the one it removed ends, and that of the first,
// which has another name here, stays: its next fsync reports it. So it is when the answer is lost to a change of leader,
// and the record that answers says not which file it was: the mount looks which has no name left.
func TestARemovalThatWentAgainLetsGoOfTheRemovedFilesLossAlone(t *testing.T) {
	calls := map[string]func(h *mount) uint64{
		"unlink": func(h *mount) uint64 { return h.unlink("f") },
		"rename": func(h *mount) uint64 { return h.rename(meta.RootInode, "over", meta.RootInode, "f") },
	}
	for name, call := range calls {
		for _, looked := range []bool{false, true} {
			for _, lost := range []bool{false, true} {
				h, o, files := losingNames(t, "f", "n")
				h.create(meta.RootInode, "over")
				if looked {
					h.lookup(meta.RootInode, "f")
				}
				h.held = true
				u := call(h)
				h.untilTxn()
				o.ok(o.rename(meta.RootInode, "f", meta.RootInode, "kept"))
				o.ok(o.rename(meta.RootInode, "n", meta.RootInode, "f"))
				first := h.sent[0]
				h.sent = nil
				h.answerTxn(first)
				h.serve()
				h.untilTxn()
				second := h.sent[0]
				h.sent, h.held = nil, false
				if lost {
					if res := h.apply(second.Txn); res.FailedCheck != -1 {
						t.Fatalf("%s: the second try failed: %+v", name, res)
					}
					h.m.TxnDone(&h.ctx, second.Token, nil, raft.ErrProposalDropped, &h.out)
				} else {
					h.answerTxn(second)
				}
				h.serve()
				h.ok(u)
				if !h.holdsLoss(files["f"]) || h.holdsLoss(files["n"]) {
					t.Errorf("%s, looked up %v, an answer lost %v: the loss of the file the name held first is kept: %v, of the one removed: %v",
						name, looked, lost, h.holdsLoss(files["f"]), h.holdsLoss(files["n"]))
				}
				h.lookup(meta.RootInode, "kept")
				h.errno(h.sync(fuseproto.OpFsync, files["f"], h.openAs(files["f"], rdwr).Fh), EIO)
			}
		}
	}
}

// An open whose answer from the owner is on its way as the file's last name goes gets a handle that reads the
// file still, so the loss stays and fails its reads and its fsync.
func TestALossOutlivesTheLastNameWhileAnOpenIsUnderWay(t *testing.T) {
	for name, call := range map[string]func(h *mount) uint64{
		"unlink": func(h *mount) uint64 { return h.unlink("f") },
		"rename": func(h *mount) uint64 { return h.rename(meta.RootInode, "over", meta.RootInode, "f") },
	} {
		t.Run(name, func(t *testing.T) {
			h, _, files := losingNames(t, "f")
			h.create(meta.RootInode, "over")
			h.crash()
			ino := files["f"]
			h.held = true
			open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: rdwr})
			registered, asked := h.reads, h.scanNow(h.reads[0])
			h.reads = nil
			u := call(h)
			for len(h.reads)+len(h.sent) > 0 {
				h.finishHeld(false)
			}
			h.ok(u)
			h.held = false
			for i, rd := range registered {
				if i == 0 {
					h.m.ReadDone(&h.ctx, rd.Token, asked, &h.out)
				} else {
					h.answerRead(rd)
				}
			}
			h.serve()
			errno, b := h.reply(open)
			if errno != 0 {
				t.Fatalf("the open answered errno %d", errno)
			}
			f, err := fuseproto.DecodeOpen(b)
			if err != nil {
				t.Fatal(err)
			}
			if e := h.readErrno(ino, f.Fh); e != EIO {
				t.Errorf("a read of the file with no name answered errno %d, want EIO", e)
			}
			h.errno(h.sync(fuseproto.OpFsync, ino, f.Fh), EIO)
		})
	}
}

// An open with O_CREAT finds a file that lost writes at its name. If it opens that file, its handle's fsync
// reports the loss, unless its O_TRUNC cut the lost bytes away. If the file is gone from the name by then, the
// open makes a new one, which lost nothing, and the first keeps its loss.
func TestAnOpenThatMayCreateOwesTheLossOfTheFileItOpened(t *testing.T) {
	const root = meta.RootInode
	for _, flags := range []uint32{rdwr, rdwr | oTrunc} {
		for _, moved := range []bool{false, true} {
			h, o, files := losingNames(t, "g")
			g := files["g"]
			h.held = true
			u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: root, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: flags})
			s := h.until(func(tx *meta.Txn) bool { return tx.Ops[0].Kind == meta.OpCheck && tx.Ops[0].Absent })
			o.ok(o.rename(root, "g", root, "f"))
			h.answerTxn(s)
			if moved {
				o.ok(o.rename(root, "f", root, "g"))
			}
			h.until(never)
			h.held = false
			b := h.ok(u)
			e, _ := fuseproto.DecodeEntry(b[:128])
			f, err := fuseproto.DecodeOpen(b[128:])
			if err != nil || (e.NodeID == g) == moved {
				t.Fatalf("flags %#o, moved away %v: opened %#x, the file that lost writes is %#x: %v", flags, moved, e.NodeID, g, err)
			}
			want := EIO
			if moved || flags&oTrunc != 0 {
				want = 0
			}
			h.errno(h.sync(fuseproto.OpFsync, e.NodeID, f.Fh), want)
			if moved && !h.holdsLoss(g) {
				t.Errorf("flags %#o: the file moved away lost its loss", flags)
			}
		}
	}
}
