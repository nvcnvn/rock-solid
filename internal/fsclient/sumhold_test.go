package fsclient

import (
	"bytes"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A call that grows a file waits for the volume's usage or record, which a metadata group without a
// leader does not answer. It holds the file for none of that: an owner's drain of it is answered, so
// the mount is not evicted, and the call ends as it would have once the group answers.
func TestACallThatWaitsForTheVolumesUsageHoldsNoFile(t *testing.T) {
	key := func(k meta.Key) []byte {
		b, err := meta.AppendKey(nil, &k)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	usage := [][]byte{key(meta.Key{Space: meta.SpaceFS, Volume: vol, Tag: meta.SlotSum}), key(meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})}
	for _, c := range []struct {
		name string
		call func(h *mount, ino, fh uint64) uint64
	}{
		{"a zero range", func(h *mount, ino, fh uint64) uint64 {
			return h.fallocate(ino, fh, 4096, 12288, fuseproto.FallocZeroRange)
		}},
		{"an allocation", func(h *mount, ino, fh uint64) uint64 { return h.fallocate(ino, fh, 0, 16384, 0) }},
		{"a truncate up", func(h *mount, ino, _ uint64) uint64 {
			return h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 16384}})
		}},
		{"a write", func(h *mount, ino, fh uint64) uint64 { return h.write(ino, fh, 12288, make([]byte, 4096)) }},
	} {
		for i, late := range usage {
			// The record decides only once the size the mount knows is too small.
			h := newMount(t, Config{Size: [...]uint64{1 << 20, 8192}[i]})
			h.ctx.Now = 1
			ino, fh := h.create(meta.RootInode, "f")
			h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(usage[1], meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: 1 << 20}))}})
			h.held = true
			u := c.call(h, ino, fh)
			var kept []Read
			answer := func() {
				for len(h.reads)+len(h.sent)+len(h.chunks) > 0 {
					rds, txns, chunks := h.reads, h.sent, h.chunks
					h.reads, h.sent, h.chunks = nil, nil, nil
					for _, rd := range rds {
						if bytes.Equal(rd.Start, late) {
							kept = append(kept, rd)
							continue
						}
						h.answerRead(rd)
					}
					for _, s := range txns {
						h.answerTxn(s)
					}
					for _, ch := range chunks {
						h.answerChunk(ch)
					}
					h.serve()
				}
			}
			answer()
			if len(kept) != 1 || h.replied(u) {
				t.Fatalf("%s: %d reads of the usage out, the call answered %v, want it waiting for one", c.name, len(kept), h.replied(u))
			}
			h.regs = nil
			h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
			h.serve()
			answer()
			if len(h.regs) != 1 || h.regs[0].Reg != meta.RegDrained {
				t.Errorf("%s: a drain asked meanwhile was answered with %+v, want one answer", c.name, h.regs)
			}
			last := kept
			h.held, kept = false, nil
			for _, rd := range last {
				h.answerRead(rd)
			}
			h.serve()
			h.ok(u)
			if c.name != "a write" {
				if got := h.attr(ino).Size; got != 16384 {
					t.Errorf("%s: the file ends at %d, want 16384", c.name, got)
				}
			}
			if busy := h.m.nodes[ino].busy; busy != nil {
				t.Errorf("%s: a request still holds the file", c.name)
			}
		}
	}
}

// While a fallocate that let go of its file waits for the volume's usage, the file changes under it.
// The call then acts on the file as it is by then: its size reaches the call's end and never
// drops, the bytes a truncate cut stay zero, and it waits for that truncate's purge.
func TestAFallocateSeesWhatChangedWhileItWaited(t *testing.T) {
	const old = 8192
	key := func(k meta.Key) []byte {
		b, err := meta.AppendKey(nil, &k)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sum, rec := key(meta.Key{Space: meta.SpaceFS, Volume: vol, Tag: meta.SlotSum}), key(meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	for _, mode := range []uint32{fuseproto.FallocZeroRange, 0} {
		off := uint64(0)
		if mode != 0 {
			off = 4096
		}
		for _, change := range []string{"nothing", "truncated elsewhere", "extended elsewhere", "written here", "cut here", "a second fallocate", "unlinked and freed", "restored", "a new session"} {
			h := newMount(t, Config{Size: 12000})
			h.ctx.Now = 1
			h.create(meta.RootInode, "e")
			before := h.exported()
			ino, fh := h.create(meta.RootInode, "f")
			fh2 := h.open(ino).Fh
			h.ok(h.write(ino, fh, 0, pattern(old)))
			h.ok(h.sync(fuseproto.OpFsync, ino, fh))
			h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(rec, meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: 1 << 20}))}})
			h.ctx.Now += StatfsCache + 1
			h.held = true
			u := h.fallocate(ino, fh, off, 16384-off, mode)
			var kept []Read
			hold := true
			drainAll := func() {
				for i := 0; i < 500; i++ {
					if len(h.reads) > 0 && hold && (bytes.Equal(h.reads[0].Start, sum) || bytes.Equal(h.reads[0].Start, rec)) {
						kept, h.reads = append(kept, h.reads[0]), h.reads[1:]
						continue
					}
					if !h.step() {
						return
					}
				}
			}
			drainAll()
			if len(kept) == 0 || h.replied(u) {
				t.Fatalf("mode %d, %s: not waiting: %d kept, replied %v", mode, change, len(kept), h.replied(u))
			}
			if b := h.m.nodes[ino].busy; b != nil {
				t.Errorf("mode %d, %s: the file is held while the call waits", mode, change)
			}
			var others []uint64
			purge := false
			switch change {
			case "truncated elsewhere":
				h.m.Drain(&h.ctx, &meta.DrainAsk{Term: 3, ID: 1, Volume: vol, Inode: ino}, &h.out)
				h.serve()
				drainAll()
				h.emptiedElsewhere(ino)
				purge = true
			case "extended elsewhere":
				a := h.attr(ino)
				a.Size, a.Mtime = 40000, a.Mtime+1
				h.setAttr(ino, a)
			case "written here":
				others = append(others, h.write(ino, fh2, 0, bytes.Repeat([]byte{7}, 100)))
				drainAll()
			case "cut here":
				others = append(others, h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 1000}}))
				drainAll()
				if !h.replied(others[0]) {
					t.Errorf("mode %d, %s: the truncate waits", mode, change)
				}
				purge = true
			case "a second fallocate":
				others = append(others, h.fallocate(ino, fh2, 0, 20000, 0))
				drainAll()
			case "unlinked and freed":
				h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, ino, meta.InodeAttr, nil))}})
			case "restored":
				h.restored(before, 2)
				h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(rec, meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: 1 << 20}))}})
			case "a new session":
				h.m.SetSession(99, &h.out)
				h.serve()
			}
			hold = false
			h.reads = append(kept, h.reads...)
			drainAll()
			if purge {
				if h.replied(u) && h.attr(ino).Size > 1000 {
					t.Errorf("mode %d, %s: extended to %d over a pending purge", mode, change, h.attr(ino).Size)
				}
				h.purgeNow(ino)
				for range 5 {
					h.ctx.Now += 100_000
					drainAll()
				}
			}
			h.held = false
			if !h.replied(u) {
				t.Errorf("mode %d, %s: never answered", mode, change)
				continue
			}
			errno, _ := h.reply(u)
			for _, o := range others {
				h.ok(o)
			}
			if n := h.m.nodes[ino]; n != nil && n.busy != nil {
				t.Errorf("mode %d, %s: a request still holds the file", mode, change)
			}
			if change == "unlinked and freed" || change == "restored" || change == "a new session" {
				if errno == 0 {
					t.Errorf("mode %d, %s: the call succeeded", mode, change)
				}
				continue
			}
			want := map[string]uint64{"extended elsewhere": 40000, "a second fallocate": 20000}[change]
			if want == 0 {
				want = 16384
			}
			if got := h.attr(ino).Size; errno != 0 || got != want {
				t.Errorf("mode %d, %s: errno %d, size %d, want %d", mode, change, errno, got, want)
			}
			b := otherNode(h)
			data := b.read(ino, b.open(ino).Fh, 0, 16384)
			exp := append(pattern(old), make([]byte, 16384-old)...)
			switch change {
			case "truncated elsewhere":
				clear(exp)
			case "cut here":
				clear(exp[1000:])
			case "written here":
				copy(exp, bytes.Repeat([]byte{7}, 100))
			}
			if mode != 0 {
				clear(exp[4096:])
			}
			if !bytes.Equal(data, exp) {
				i := 0
				for i < len(exp) && i < len(data) && data[i] == exp[i] {
					i++
				}
				t.Errorf("mode %d, %s: %d bytes read, first wrong at %d", mode, change, len(data), i)
			}
		}
	}
}

// emptiedElsewhere has another node truncate ino to nothing.
func (h *mount) emptiedElsewhere(ino uint64) {
	old := h.attr(ino)
	a := old
	a.Size = 0
	a.Mtime++
	f := meta.FS{Volume: vol}
	if err := f.Truncate(ino, &old, &a, nil); err != nil {
		h.t.Fatal(err)
	}
	h.apply(&f.Txn)
}
