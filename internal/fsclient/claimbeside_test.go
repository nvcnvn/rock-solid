package fsclient

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// saved is the state a daemon last wrote for its successor: it writes one after a step only where the machine says that it changed.
type saved struct{ handles []Handle }

func (s *saved) after(h *mount) {
	if h.m.changed {
		h.m.changed, s.handles = false, h.m.Handles(nil)
	}
}

func (s *saved) lost() bool {
	return slices.ContainsFunc(s.handles, func(a Handle) bool { return a.Lost })
}

// besideStore is a file of 4096 bytes that a process of h wrote to 8192, and a call that stores the size, store, on its way while a
// write to 3900, synced or not, is counted. The call's answer has come; the commit of a synced write has not gone.
func besideStore(t *testing.T, synced, refused bool, store func(h *mount, ino, fh uint64) uint64) (h, other *mount, ino, fh uint64, w fuseproto.Request, s *saved) {
	h, other, ino, fh = writtenPast(t)
	s = &saved{}
	s.after(h)
	h.held = true
	u := store(h, ino, fh)
	h.settleToTxn()
	if len(h.sent) != 1 {
		t.Fatalf("%d Txns in hand of the call", len(h.sent))
	}
	txn := h.takeSent()[0]
	if refused {
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
		h.answerTxn(txn)
		h.serve()
		h.settleToTxn()
		if len(h.sent) != 1 || h.replied(u) {
			t.Fatalf("a refused call has %d Txns in hand, answered %t", len(h.sent), h.replied(u))
		}
		txn = h.takeSent()[0]
	}
	w = fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Offset: 3800, Size: 100, Data: pattern(100)}
	if synced {
		w = dsyncReq(ino, fh, 3800, pattern(100), 0)
	}
	n := h.m.node(ino)
	counted := n.writes
	w.Unique = h.send(w)
	h.landChunks()
	if s.after(h); n.writes != counted+1 {
		t.Fatal("the write is not counted")
	}
	h.answerTxn(txn)
	h.serve()
	if s.after(h); !h.replied(u) || h.replied(w.Unique) == synced {
		t.Fatalf("the call is answered: %t, the write: %t", h.replied(u), h.replied(w.Unique))
	}
	return h, other, ino, fh, w, s
}

var sizeStores = map[string]func(h *mount, ino, fh uint64) uint64{
	"an fsync": func(h *mount, ino, fh uint64) uint64 { return h.sync(fuseproto.OpFsync, ino, fh) },
	"its own truncate down": func(h *mount, ino, _ uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 7000}})
	},
	"its own truncate up": func(h *mount, ino, _ uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 9000}})
	},
}

// A write is counted while a call that stores the size is on its way, which may first be refused, and another node then cuts the file to
// 1000. The node goes on claiming what that write reaches, and no more. A daemon that dies then has lost a write a program was told of
// only if that one was answered: a synced one was not.
func TestAWriteCountedBesideAStoreOfTheSizeIsAllTheNodeClaims(t *testing.T) {
	for name, store := range sizeStores {
		for i := range 4 {
			synced, refused := i&1 != 0, i&2 != 0
			t.Run(fmt.Sprintf("%s, synced %t, refused %t", name, synced, refused), func(t *testing.T) {
				h, other, ino, fh, w, s := besideStore(t, synced, refused, store)
				if s.lost() {
					t.Error("the state says that a crash loses a write, with every one inside the size stored")
				}
				h.sent, h.reads = nil, nil // What the synced write asks is lost with the daemon.
				other.resize(ino, 1000)
				stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
				for h.stepOnce() {
				}
				h.ok(stat)
				n := h.m.node(ino)
				if a := shown(n); n.attr.Size != 1000 || a.Size != 3900 {
					t.Errorf("the node shows %d bytes of a file of %d, not the 3900 its later write reaches", a.Size, n.attr.Size)
				}
				if lost := uncommitted(n); lost == synced {
					t.Errorf("a crash loses an answered write: %t", lost)
				}
				if !synced {
					return
				}
				h.held = false
				h.crash()
				for _, m := range []*mount{h, other} {
					m.m.Drain(&m.ctx, h.ask(ino), &m.out)
					m.serve()
				}
				h.purgeNow(ino)
				h.ok(h.resend(w))
				h.ok(h.datasync(ino, fh))
				if size := h.attr(ino).Size; size != 3900 {
					t.Errorf("the file has %d bytes after the write to 3900 was sent again", size)
				}
			})
		}
	}
}

// The write is counted before the call is refused, so the Txn sent again stores its size too, and the node claims none.
func TestAStoreRefusedOnceCoversTheWritesCountedMeanwhile(t *testing.T) {
	for name, store := range sizeStores {
		h, other, ino, fh := writtenPast(t)
		h.held = true
		u := store(h, ino, fh)
		h.settleToTxn()
		txn := h.takeSent()[0]
		w := h.write(ino, fh, 6000, pattern(100))
		h.landChunks()
		h.ok(w)
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
		h.answerTxn(txn)
		h.serve()
		if n := h.m.node(ino); h.replied(u) || shown(n).Size != 8192 || !uncommitted(n) {
			t.Fatalf("%s: refused, it is answered: %t, the node shows %d bytes, a crash loses a write: %t", name, h.replied(u), shown(n).Size, uncommitted(n))
		}
		for h.stepOnce() {
		}
		h.ok(u)
		h.held = false
		other.resize(ino, 1000)
		h.open(ino)
		if size := h.sizeAnswered(ino); size != 1000 {
			t.Errorf("%s: after another node cut the file to 1000 an open shows %d", name, size)
		}
	}
}

// A synced write is on its way to the disks, past the size the node's own truncate sets, as that goes. The truncate cut it, whichever
// is answered first, so once another node cut the file lower the node shows that size, and no fsync grows the file.
func TestAWriteTheNodesOwnTruncateCutClaimsNothing(t *testing.T) {
	h, other, ino, fh := writtenPast(t)
	h.held = true
	w := h.dsyncWrite(ino, fh, 6000, pattern(1000))
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 5000}})
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.landChunks()
	h.answerTxn(txn)
	h.serve()
	h.sent, h.reads = nil, nil
	if h.ok(u); h.replied(w) {
		t.Fatal("the write is answered with no commit")
	}
	other.resize(ino, 1000)
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	for h.stepOnce() {
	}
	h.ok(stat)
	if n := h.m.node(ino); n.attr.Size != 1000 || shown(n).Size != 1000 || uncommitted(n) {
		t.Errorf("the node shows %d bytes of a file of %d, a crash loses a write: %t", shown(n).Size, n.attr.Size, uncommitted(n))
	}
}

// The drain for another node's truncate ends the claim of the writes the truncate cut, and the daemon writes its state anew: one that dies
// next has lost none of them.
func TestADrainEndsTheLossOfACutWriteInTheState(t *testing.T) {
	for _, first := range []uint64{4096, 6500} {
		h, other, ino, fh := writtenPast(t)
		s := &saved{}
		h.ok(h.sync(fuseproto.OpFsync, ino, fh))
		h.ok(h.write(ino, fh, 8192, pattern(1000)))
		s.after(h)
		if !s.lost() {
			t.Fatal("the state says that a crash loses nothing, with a write past the size")
		}
		other.resize(ino, first)
		h.drainLosing(h.ask(ino), false)
		if s.after(h); s.lost() {
			t.Errorf("cut to %d: the state after the drain says that a crash loses a write", first)
		}
		if n := h.m.node(ino); n.claim != (claim{}) || !n.wrote || h.attr(ino).Size != first {
			t.Errorf("cut to %d: the node claims %+v, owes an mtime: %t", first, n.claim, n.wrote)
		}
	}
}

// A daemon dies once its LINK of f landed, and the kernel sends it again to the successor while a process there fsyncs a write past the end and
// writes on inside the file. The LINK holds no lock of f, and its answer comes before the fsync's. The fsync stored the size, so another node's
// lower truncate since shows to a process that opens f here.
func TestALinkAnsweredFromItsRecordBesideAnFsyncLeavesNoClaim(t *testing.T) {
	for _, linked := range []bool{false, true} {
		h, other, ino, fh := writtenPast(t)
		h.ok(h.datasync(ino, fh))
		link := fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("g")}
		link.Unique = h.send(link)
		h.ok(link.Unique)
		h.crash()
		h.held = true
		var relink []TxnSend
		if linked {
			h.resend(link)
			h.settleToTxn()
			relink = h.takeSent()
		}
		h.held = false
		h.ok(h.write(ino, fh, 8192, pattern(4096)))
		h.held = true
		sync := h.sync(fuseproto.OpFsync, ino, fh)
		for len(h.sent) == 0 && h.stepOnce() {
		}
		commit := h.takeSent()
		if len(commit) != 1 || linked && len(relink) != 1 {
			t.Fatalf("%d Txns of the fsync, %d of the link", len(commit), len(relink))
		}
		w := h.write(ino, fh, 0, pattern(512))
		h.landChunks()
		h.ok(w)
		for _, s := range relink {
			h.answerTxn(s)
			h.serve()
			for len(h.reads) > 0 {
				h.stepOnce()
			}
		}
		h.answerTxn(commit[0])
		h.serve()
		for h.stepOnce() {
		}
		h.held = false
		h.ok(sync)
		other.resize(ino, 1000)
		h.open(ino)
		if size := h.sizeAnswered(ino); size != 1000 {
			t.Errorf("a LINK answered meanwhile: %t: after another node cut the file to 1000 an open shows %d", linked, size)
		}
	}
}

// The mount's session ends between a commit's landing and its answer, with a write counted meanwhile past the size it stored. That write is lost
// and its handle told, so the answer leaves the node no claim on it (cutTo's cut of since): a commit of the next session would grow the file.
func TestAnAnswerAfterTheSessionsEndBringsBackNoClaim(t *testing.T) {
	h, _, ino, fh := writtenPast(t)
	h.held = true
	h.sync(fuseproto.OpFsync, ino, fh)
	h.settleToTxn()
	commit := h.takeSent()[0]
	w := h.write(ino, fh, 8192, pattern(1000))
	h.landChunks()
	h.ok(w)
	var landed meta.Result
	if err := h.s.Apply(commit.Txn, &landed); err != nil {
		t.Fatal(err)
	}
	h.m.SetSession(8, &h.out)
	h.serve()
	h.m.TxnDone(&h.ctx, commit.Token, &landed, nil, &h.out)
	h.serve()
	h.held = false
	fh = h.open(ino).Fh
	if size := h.sizeAnswered(ino); size != 8192 {
		t.Errorf("the node shows %d bytes of a file of 8192, after its session took the write past them", size)
	}
	h.errno(h.datasync(ino, fh), EIO)
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.datasync(ino, fh))
	if size := h.attr(ino).Size; size != 8192 {
		t.Errorf("an fsync of the next session makes the file %d bytes, not 8192", size)
	}
}

// A size stored covers the answered writes but not the end of a synced one, whose commit is to come: a lower size since leaves a crash no answered
// write to lose.
func TestASizeThatCoversTheAnsweredWritesEndsTheirClaimAlone(t *testing.T) {
	c := claim{written: 200, acked: 100, wctime: 3}
	if got := c.past(150); got != (claim{written: 200, wctime: 3}) {
		t.Errorf("a stored size of 150 leaves %+v of %+v", got, c)
	}
}
