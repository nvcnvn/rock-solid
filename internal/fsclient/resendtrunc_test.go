package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"go.etcd.io/raft/v3"
)

// until answers what the machine sent until it sends a Txn that then reports true, which it returns
// unanswered.
func (h *mount) until(want func(t *meta.Txn) bool) TxnSend {
	h.t.Helper()
	for range 1000 {
		h.serve()
		switch {
		case len(h.openers) > 0:
			tok := h.openers[0].Token
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
		case len(h.reads) > 0:
			rd := h.reads[0]
			h.reads = h.reads[1:]
			h.answerRead(rd)
		case len(h.sent) > 0:
			s := h.sent[0]
			h.sent = h.sent[1:]
			if want(s.Txn) {
				return s
			}
			h.answerTxn(s)
		default:
			return TxnSend{}
		}
	}
	h.t.Fatal("the machine never rests")
	return TxnSend{}
}

func never(*meta.Txn) bool { return false }

// truncates reports a Txn that starts by checking ino's attributes, as a truncate of it does.
func truncates(h *mount, ino uint64) func(t *meta.Txn) bool {
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
	if err != nil {
		h.t.Fatal(err)
	}
	return func(t *meta.Txn) bool { return t.Ops[0].Kind == meta.OpCheck && string(t.Ops[0].Key) == string(k) }
}

var truncOpen = fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2 | oTrunc}

// An open with O_CREAT and O_TRUNC of a file another node made cuts it once, though the cut's answer
// is lost and the request or the Txn goes again: what another node wrote after the cut stays.
func TestAnOpenThatTruncatesSentAgainCutsTheFileOnce(t *testing.T) {
	const old, later = 3, 5
	creates := func(tx *meta.Txn) bool { return tx.Ops[0].Kind == meta.OpCheck && tx.Ops[0].Absent }
	open := truncOpen
	start := func(t *testing.T) (*mount, uint64, uint64, TxnSend) {
		h := newMount(t, Config{})
		ino, _ := h.create(meta.RootInode, "f")
		h.mkdir(meta.RootInode, "warm")
		a := h.attr(ino)
		a.Size = old
		h.setAttr(ino, a)
		h.held = true
		u := h.send(open)
		cut := h.until(truncates(h, ino))
		if cut.Txn == nil {
			t.Fatal("the open sent no truncate")
		}
		return h, ino, u, cut
	}
	writes := func(h *mount, ino uint64) {
		a := h.attr(ino)
		if a.Size != 0 {
			h.t.Fatalf("the first cut left size %d", a.Size)
		}
		a.Size, a.Mtime, a.Ctime = later, a.Mtime+1, a.Ctime+1
		h.setAttr(ino, a)
	}
	opened := func(h *mount, u, ino, size uint64) {
		h.t.Helper()
		if got := h.attr(ino).Size; got != size {
			h.t.Fatalf("the file holds %d bytes, want %d", got, size)
		}
		if e := h.entry(u); e.NodeID != ino || e.Attr.Size != size {
			h.t.Fatalf("the open answered inode %#x of size %d, want %#x of size %d", e.NodeID, e.Attr.Size, ino, size)
		}
	}
	again := func(h *mount, u uint64, lost bool) uint64 {
		h.reads, h.sent, h.openers = nil, nil, nil
		if lost {
			h.restartLost(u)
		} else {
			h.restart()
		}
		r := open
		r.Unique = u
		r.Unique = h.resend(r)
		return r.Unique
	}
	t.Run("the answer is lost", func(t *testing.T) {
		h, ino, u, cut := start(t)
		h.apply(cut.Txn)
		writes(h, ino)
		h.m.TxnDone(&h.ctx, cut.Token, nil, raft.ErrProposalDropped, &h.out)
		h.until(never)
		opened(h, u, ino, later)
	})
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("the daemon restarts after the cut, its session lost %t", lost), func(t *testing.T) {
			h, ino, u, cut := start(t)
			h.apply(cut.Txn)
			writes(h, ino)
			u = again(h, u, lost)
			h.until(never)
			opened(h, u, ino, later)
		})
	}
	t.Run("the daemon restarts before the cut", func(t *testing.T) {
		h, ino, u, _ := start(t)
		u = again(h, u, false)
		h.until(never)
		opened(h, u, ino, 0)
	})
	t.Run("the daemon restarts after the cut and another node removed the file", func(t *testing.T) {
		h, ino, u, cut := start(t)
		h.apply(cut.Txn)
		h.held = false
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		h.held = true
		u = again(h, u, false)
		h.until(never)
		// The open comes after the removal, and makes the file.
		made := h.names("f")
		if made == 0 || made == ino {
			t.Fatalf("f names %#x, want a new file", made)
		}
		opened(h, u, made, 0)
	})
	t.Run("the first send made the file, which another node removed and freed", func(t *testing.T) {
		h := newMount(t, Config{})
		h.held = true
		u := h.send(open)
		first := h.until(creates)
		if r := h.apply(first.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		h.held = false
		ino := h.entry(h.lookup(meta.RootInode, "f")).NodeID
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		f, a := meta.FS{Volume: vol}, h.attr(ino)
		if err := f.Free(ino, &a, nil); err != nil {
			t.Fatal(err)
		}
		if r := h.apply(&f.Txn); r.FailedCheck != -1 {
			t.Fatal(r)
		}
		h.held = true
		u = again(h, u, false)
		h.until(never)
		h.errno(u, ESTALE)
	})
	// The first send cut the name's file, or made it once its old one was gone, and another node then
	// renamed a file of its own over the name: that one is not what the first send opened, and its
	// bytes are not the empty file an open with O_TRUNC promises. The kernel walks the path again.
	for _, made := range []bool{false, true} {
		t.Run(fmt.Sprintf("another node renamed a file over the name, the first send made its file %t", made), func(t *testing.T) {
			h := newMount(t, Config{})
			o := h.beside(5)
			h.mkdir(meta.RootInode, "warm")
			holds := func(name string, size uint64) uint64 {
				ino, _ := o.create(meta.RootInode, name)
				a := h.attr(ino)
				a.Size = size
				h.setAttr(ino, a)
				return ino
			}
			f := holds("f", old)
			h.held = true
			u := h.send(open)
			want := truncates(h, f)
			if made {
				want = creates
				h.answerTxn(h.until(want))
				o.ok(o.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
			}
			first := h.until(want)
			if r := h.apply(first.Txn); r.FailedCheck != -1 {
				t.Fatal(r)
			}
			g := holds("tmp", later)
			o.ok(o.rename(meta.RootInode, "tmp", meta.RootInode, "f"))
			u = again(h, u, false)
			h.until(never)
			h.errno(u, ESTALE)
			if got := h.attr(g).Size; got != later {
				t.Fatalf("the renamed file holds %d bytes, want %d", got, later)
			}
			u = h.send(open)
			h.until(never)
			opened(h, u, g, 0)
		})
	}
	// The create went twice, so its failed check is recorded, and the name goes and comes back while the open
	// looks at it: the create went under both replay IDs and none is left for the cut. The kernel walks the path again on ESTALE and cuts the file
	// under a request of its own.
	for _, restarts := range []bool{false, true} {
		t.Run(fmt.Sprintf("no replay ID is left for the cut, the daemon restarts %t", restarts), func(t *testing.T) {
			h, ino, _, _ := start(t)
			h.until(never)
			u := h.send(open)
			unlink := func() {
				f := meta.FS{Volume: vol}
				a := h.attr(ino)
				if err := f.Unlink(meta.RootInode, []byte("f"), ino, &a, 1); err != nil {
					t.Fatal(err)
				}
				if r := h.apply(&f.Txn); r.FailedCheck != -1 {
					t.Fatal(r)
				}
			}
			h.m.TxnDone(&h.ctx, h.until(creates).Token, nil, raft.ErrProposalDropped, &h.out)
			h.answerTxn(h.until(creates))
			unlink()
			second := h.until(creates)
			f := meta.FS{Volume: vol}
			const other = 1 << 20
			if err := f.Create(meta.RootInode, 0, []byte("f"), other, &meta.Attr{Mode: meta.ModeFile | 0o666, Nlink: 1, Size: later, AllocEnd: 1}, nil, 1); err != nil {
				t.Fatal(err)
			}
			if r := h.apply(&f.Txn); r.FailedCheck != -1 {
				t.Fatal(r)
			}
			h.answerTxn(second)
			h.until(never)
			h.errno(u, ESTALE)
			if restarts {
				// Nothing is recorded under the second ID, so the open sent again cuts the file.
				u = again(h, u, false)
				h.until(never)
				opened(h, u, other, 0)
				return
			}
			if got := h.attr(other).Size; got != later {
				t.Fatalf("the file another node made holds %d bytes, want %d", got, later)
			}
		})
	}
}

// The cut of a set-id file of no bytes, whose Txn only drops the bits, is answered by its record too:
// the bits another node set since stay, and the inode's attributes hold no trace of its number.
func TestAnOpenThatTruncatesAnEmptySetIDFileSentAgainDropsTheBitsOnce(t *testing.T) {
	h := newMount(t, Config{})
	o := h.beside(5)
	h.mkdir(meta.RootInode, "warm")
	f, _ := o.create(meta.RootInode, "f")
	a := h.attr(f)
	a.Mode, a.UID = meta.ModeFile|0o6777, 0
	h.setAttr(f, a)
	h.held = true
	r := truncOpen
	r.UID, r.GID = 1000, 1000
	u := h.send(r)
	cut := h.until(truncates(h, f))
	if cut.Txn == nil {
		t.Fatal("no cut")
	}
	h.apply(cut.Txn)
	b := h.attr(f)
	if b.Mode != meta.ModeFile|0o777 || b.Nlink != a.Nlink || b.UID != a.UID || b.Size != 0 {
		t.Fatalf("the cut left %+v of %+v", b, a)
	}
	c := b
	c.Mode, c.Ctime = a.Mode, b.Ctime+1
	h.setAttr(f, c)
	h.reads, h.sent, h.openers = nil, nil, nil
	h.restart()
	r.Unique = u
	u = h.resend(r)
	h.until(never)
	if e := h.entry(u); e.NodeID != f || h.attr(f).Mode != a.Mode {
		t.Fatalf("inode %#x, mode %o", e.NodeID, h.attr(f).Mode)
	}
}
