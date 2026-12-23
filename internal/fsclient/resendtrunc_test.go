package fsclient

import (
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

// An open with O_CREAT and O_TRUNC of a file another node made cuts it once, though the cut's answer
// is lost and the request or the Txn goes again: what another node wrote after the cut stays.
func TestAnOpenThatTruncatesSentAgainCutsTheFileOnce(t *testing.T) {
	const old, later = 3, 5
	truncates := func(h *mount, ino uint64) func(t *meta.Txn) bool {
		k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino, Tag: meta.InodeAttr})
		if err != nil {
			t.Fatal(err)
		}
		return func(t *meta.Txn) bool { return t.Ops[0].Kind == meta.OpCheck && string(t.Ops[0].Key) == string(k) }
	}
	open := fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: 2 | oTrunc}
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
	again := func(h *mount, u uint64) uint64 {
		h.reads, h.sent, h.openers = nil, nil, nil
		h.restart()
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
	t.Run("the daemon restarts after the cut", func(t *testing.T) {
		h, ino, u, cut := start(t)
		h.apply(cut.Txn)
		writes(h, ino)
		u = again(h, u)
		h.until(never)
		opened(h, u, ino, later)
	})
	t.Run("the daemon restarts before the cut", func(t *testing.T) {
		h, ino, u, _ := start(t)
		u = again(h, u)
		h.until(never)
		opened(h, u, ino, 0)
	})
	t.Run("the daemon restarts after the cut and another node removed the file", func(t *testing.T) {
		h, _, u, cut := start(t)
		h.apply(cut.Txn)
		h.held = false
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
		h.held = true
		u = again(h, u)
		h.until(never)
		// The kernel walks the path again on ESTALE, and makes the file under a new request.
		h.errno(u, ESTALE)
	})
}
