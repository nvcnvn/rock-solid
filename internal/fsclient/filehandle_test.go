package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Forged IDs: never a panic, a Read no router takes, or a Read outside the volume.
func TestFileHandleForgedHandlesReadOnlyTheVolume(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	ino, _ := h.create(d, "f")
	h.restart()
	r := rand.New(rand.NewPCG(432000, 1))
	at := []uint64{0, 1, 2, 1<<64 - 1, 1 << 40, 1<<40 - 1, 1 << 63, 1<<63 | 1, ino, d, ino + 1, 1<<64 - 1<<40}
	for range 20000 {
		at = append(at, r.Uint64(), r.Uint64()>>(r.Uint64N(64)))
	}
	lo := h.m.bound(nil, 0, 0)[:5]
	for _, a := range at {
		for _, name := range []string{".", ".."} {
			h.held = true
			u := h.lookup(a, name)
			for {
				rs := h.take()
				if len(rs) == 0 {
					break
				}
				for _, rd := range rs {
					var k meta.Key
					if err := meta.DecodeKey(rd.Start, &k); err != nil || !bytes.HasPrefix(rd.Start, lo) || bytes.Compare(rd.End, rd.Start) <= 0 {
						t.Fatalf("%q at %#x reads %x to %x: %v", name, a, rd.Start, rd.End, err)
					}
					h.answerRead(rd)
				}
				h.serve()
			}
			errno, _ := h.reply(u)
			known := a == 1 || a == d || a == ino && name == "."
			if (errno == 0) != known {
				t.Fatalf("%q at %#x: errno %d", name, a, errno)
			}
			h.replies = nil
			h.held = false
		}
	}
	if len(h.m.nodes) > 4 {
		t.Errorf("%d nodes left", len(h.m.nodes))
	}
	if h.m.Pending() != 0 {
		t.Errorf("%d requests left", h.m.Pending())
	}
}

// Random orders of LOOKUP "." and by name, OPEN, RELEASE, UNLINK, RENAME, FORGET, a second node's
// UNLINK, and a purge, over the answers in any order. The kernel half keeps the lookup counts. Checks:
// a "." answers its own node, never one whose keys were gone when it was sent, and once all is quiet
// the machine's lookup counts are the kernel's.
func TestFileHandleRaces(t *testing.T) {
	for _, c := range []struct {
		name       string
		dots, byNm bool
	}{{"dots only", true, false}, {"names only", false, true}, {"both", true, true}} {
		t.Run(c.name, func(t *testing.T) { handleRaces(t, c.dots, c.byNm) })
	}
}

func handleRaces(t *testing.T, dots, names bool) {
	var lost, opened, stale int
	for seed := uint64(432000); seed < 432000+500; seed++ {
		r := rand.New(rand.NewPCG(sim.Salted(seed), 210))
		h := newMount(t, Config{})
		o := h.beside(1)
		const files = 3
		var ino [files]uint64
		name := func(i int) string { return fmt.Sprintf("f%d", i) }
		kern := map[uint64]uint64{} // the kernel's nlookup
		fhs := map[uint64][]uint64{}
		for i := range files {
			n, fh := h.create(meta.RootInode, name(i))
			ino[i] = n
			kern[n]++
			fhs[n] = append(fhs[n], fh)
		}
		gone := func(n uint64) bool {
			return len(h.scanNow(Read{Start: h.m.key(nil, n, meta.InodeAttr, nil), End: append(h.m.key(nil, n, meta.InodeAttr, nil), 0), Limit: 1})) == 0
		}
		type sent struct {
			u, n uint64
			op   fuseproto.Opcode
			dead bool
		}
		var wait []sent
		h.held = true
		settle := func() {
			h.serve()
			for i := 0; i < len(wait); {
				w := wait[i]
				if !h.replied(w.u) {
					i++
					continue
				}
				wait = append(wait[:i], wait[i+1:]...)
				errno, b := h.reply(w.u)
				switch w.op {
				case fuseproto.OpLookup:
					if errno != 0 {
						lost++
						continue
					}
					e, _ := fuseproto.DecodeEntry(b[:128])
					if w.n != 0 && e.NodeID != w.n || w.dead {
						t.Fatalf("seed %d: \".\" at %#x (gone %v) answered %#x", seed, w.n, w.dead, e.NodeID)
					}
					kern[e.NodeID]++
					opened++
				case fuseproto.OpOpen:
					if errno != 0 {
						stale++
						continue
					}
					op, _ := fuseproto.DecodeOpen(b)
					fhs[w.n] = append(fhs[w.n], op.Fh)
				}
			}
		}
		answer := func() {
			if k := len(h.reads) + len(h.sent); k > 0 {
				if i := r.IntN(k); i < len(h.reads) {
					rd := h.reads[i]
					h.reads = append(h.reads[:i:i], h.reads[i+1:]...)
					h.answerRead(rd)
				} else {
					i -= len(h.reads)
					s := h.sent[i]
					h.sent = append(h.sent[:i:i], h.sent[i+1:]...)
					h.answerTxn(s)
				}
			}
			settle()
		}
		for range 40 {
			i := r.IntN(files)
			n := ino[i]
			step := r.IntN(12)
			if !dots && step <= 2 || !names && step == 3 {
				continue
			}
			switch step {
			case 0, 1, 2:
				wait = append(wait, sent{h.lookup(n, "."), n, fuseproto.OpLookup, gone(n)})
			case 3:
				wait = append(wait, sent{h.lookup(meta.RootInode, name(i)), 0, fuseproto.OpLookup, false})
			case 4:
				if kern[n] > 0 {
					wait = append(wait, sent{h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: n}), n, fuseproto.OpOpen, false})
				}
			case 5:
				if f := fhs[n]; len(f) > 0 {
					fhs[n] = f[1:]
					h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: n, Fh: f[0]})
				}
			case 6:
				if r.IntN(3) == 0 {
					h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name(i))})
				}
			case 7:
				if r.IntN(3) == 0 {
					o.lookup(meta.RootInode, name(i))
					o.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name(i))})
				}
			case 8:
				// The kernel evicts an inode with no request or handle of it out.
				busy := len(fhs[n]) > 0
				for _, w := range wait {
					busy = busy || w.n == n && w.op == fuseproto.OpOpen
				}
				if !busy && kern[n] > 0 {
					h.send(fuseproto.Request{Opcode: fuseproto.OpForget, NodeID: n, NLookup: kern[n]})
					kern[n] = 0
				}
			case 9:
				if a := h.attrOr(n); a != nil && a.Nlink == 0 && len(fhs[n]) == 0 {
					h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, n, meta.InodeAttr, nil))}})
				}
			case 10:
				h.rename(meta.RootInode, name(i), meta.RootInode, name(i))
			}
			for range r.IntN(4) {
				answer()
			}
		}
		for k := 0; len(h.reads)+len(h.sent)+len(h.chunks) > 0; k++ {
			for _, c := range h.chunks {
				h.chunks = nil
				h.answerChunk(c)
			}
			if answer(); k > 10000 {
				t.Fatalf("seed %d: never quiet", seed)
			}
		}
		if h.m.Pending() != 0 || len(wait) != 0 {
			t.Fatalf("seed %d: %d requests left, %d unanswered", seed, h.m.Pending(), len(wait))
		}
		for _, n := range ino {
			nd := h.m.nodes[n]
			var have uint64
			if nd != nil {
				have = nd.lookups
			}
			if have != kern[n] {
				t.Fatalf("seed %d: node %#x: the machine counts %d lookups, the kernel %d", seed, n, have, kern[n])
			}
		}
	}
	t.Logf("%d lookups answered, %d failed, %d opens failed", opened, lost, stale)
}

func (h *mount) attrOr(n uint64) *meta.Attr {
	kvs := h.scanNow(Read{Start: h.m.key(nil, n, meta.InodeAttr, nil), End: append(h.m.key(nil, n, meta.InodeAttr, nil), 0), Limit: 1})
	var a meta.Attr
	if len(kvs) == 0 || meta.DecodeAttr(kvs[0].Value, &a) != nil {
		return nil
	}
	return &a
}

// A directory whose parent key does not decode: LOOKUP ".." is EIO.
func TestFileHandleDotDotOfACorruptParentKeyIsEIO(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.restart()
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(h.m.key(nil, d, meta.InodeParent, nil), []byte("bad"))}})
	h.errno(h.lookup(d, ".."), EIO)
}

// A "." whose attributes were read before this node changed the file does not answer with them.
func TestFileHandleADotFetchedBeforeAChangeAnswersTheNewAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.held = true
	u := h.lookup(ino, ".")
	old := h.take()
	kvs := h.scanNow(old[0])
	h.held = false
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
	h.m.ReadDone(&h.ctx, old[0].Token, kvs, &h.out)
	h.serve()
	if e := h.entry(u); e.Attr.Mode&0o777 != 0o600 {
		t.Errorf("answered mode %o, want 600", e.Attr.Mode&0o777)
	}
}

// Two processes open one handle, another node changes the file between them: the first "." read the
// old attributes, and answered with them once the second is sent, the kernel would keep them and drop
// the second's newer ones (fi->attr_version, fs/fuse/inode.c).
func TestFileHandleADotFetchedBeforeALaterOneAnswersNoOlderAttributes(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	h.restart()
	h.held = true
	a := h.lookup(ino, ".")
	first := h.take()
	old := h.scanNow(first[0])
	n := h.beside(1)
	n.entry(n.lookup(meta.RootInode, "f"))
	n.ok(n.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o600}}))
	b := h.lookup(ino, ".")
	h.held = false
	h.m.ReadDone(&h.ctx, first[0].Token, old, &h.out)
	h.serve()
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	for _, u := range []uint64{a, b} {
		if e := h.entry(u); e.Attr.Mode&0o777 != 0o600 {
			t.Errorf("answered mode %o, want 600", e.Attr.Mode&0o777)
		}
	}
}

// A "." names its inode from the start, so another file's attributes read before it are not read again
// on its account.
func TestFileHandleADotInHandDelaysNoOtherFilesGetattr(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	g, _ := h.create(meta.RootInode, "g")
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: f})
	rs := h.take()
	h.lookup(g, ".")
	for _, rd := range rs {
		h.answerRead(rd)
	}
	h.serve()
	if !h.replied(u) {
		t.Error("the GETATTR waits for another file's \".\"")
	}
}

// Another node renames a file over the name between a LOOKUP's entry read and its attribute read,
// and holds the old file open: the name never went away, so the LOOKUP is not ENOENT.
func TestALookupOfANameReplacedMeanwhileIsNotENOENT(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	n := h.beside(1)
	old := n.entry(n.lookup(meta.RootInode, "f")).NodeID
	n.open(old)
	n.create(meta.RootInode, "g")
	h.restart()
	h.held = true
	u := h.lookup(meta.RootInode, "f")
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	n.ok(n.rename(meta.RootInode, "g", meta.RootInode, "f"))
	h.held = false
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	h.entry(u)
}
