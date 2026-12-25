package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Every two states a file had, in the order the store had them, compare that way, whatever the clocks of
// the two nodes that changed it, and each node's stat shows the stored size at once.
func TestStatesOfAFileCompareInTheirOrder(t *testing.T) {
	setattr := func(h *mount, ino uint64, s fuseproto.Setattr) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: s}))
	}
	for seed := range uint64(50) {
		r := rand.New(rand.NewPCG(sim.Salted(seed), 910000))
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		b := otherNode(h)
		b.entry(b.lookup(meta.RootInode, "f"))
		ns, fhs := []*mount{h, b}, []uint64{fh, b.open(ino).Fh}
		name, links := "f", 0
		states := []meta.Attr{h.attr(ino)}
		for range 40 {
			i := r.IntN(2)
			m, fh := ns[i], fhs[i]
			m.now = 1_000_000_000 + r.Int64N(4000) - 2000
			size := h.attr(ino).Size
			op := ""
			switch k := r.IntN(12); k {
			case 0, 1:
				op = "touch"
				m.ok(m.write(ino, fh, 0, []byte("x")))
			case 2, 3:
				op = "extend"
				m.ok(m.write(ino, fh, size, []byte("yy")))
			case 4:
				op = "raise"
				m.ok(m.write(ino, fh, uint64(r.IntN(12))*core.ChunkSize, []byte("z")))
			case 5:
				op = "truncate"
				setattr(m, ino, fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: r.Uint64N(size + 3)})
			case 6:
				op = "utimes"
				at := []int64{-5e9, 0, 1, 999_999_000, 1_000_001_000, 5e9}[r.IntN(6)]
				sec, nsec := split(at)
				setattr(m, ino, fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: sec, MtimeNsec: nsec})
			case 7:
				op = "chmod"
				setattr(m, ino, fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: uint32(r.IntN(0o1000))})
			case 8:
				op = "setxattr"
				m.ok(m.setxattr(ino, "user.a", []byte{byte(r.IntN(256))}, 0))
			case 9:
				op = "rename"
				to := fmt.Sprintf("r%d", r.IntN(1e9))
				m.ok(m.rename(meta.RootInode, name, meta.RootInode, to))
				name = to
			case 10:
				op = "link"
				links++
				m.ok(m.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: fmt.Appendf(nil, "l%d", links)}))
			case 11:
				op = "punch"
				m.ok(m.fallocate(ino, fh, 0, 1, fuseproto.FallocPunchHole|fuseproto.FallocKeepSize))
			}
			if a := h.attr(ino); a != states[len(states)-1] {
				states = append(states, a)
			}
			if r.IntN(2) == 0 {
				m.ok(m.sync(fuseproto.OpFsync, ino, fh))
				if a := h.attr(ino); a != states[len(states)-1] {
					states = append(states, a)
				}
			}
			for j, x := range ns {
				if x.m.node(ino).wrote {
					x.ok(x.sync(fuseproto.OpFsync, ino, fhs[j]))
					if a := h.attr(ino); a != states[len(states)-1] {
						states = append(states, a)
					}
				}
			}
			h.purgeNow(ino)
			if r.IntN(2) == 0 {
				for _, x := range ns {
					if s := x.sizeAnswered(ino); s != h.attr(ino).Size {
						t.Fatalf("seed %d after %s: a stat gives %d, stored %d", seed, op, s, h.attr(ino).Size)
					}
				}
			}
		}
		for i := range states {
			for j := i + 1; j < len(states); j++ {
				if early, late := &states[i], &states[j]; newer(early, late) || !newer(late, early) {
					t.Fatalf("seed %d: the later %+v is not told from the earlier %+v", seed, *late, *early)
				}
			}
		}
	}
}

// cutRun has two nodes write, append, truncate and fsync a file of up to cutSize bytes, stat, chmod, link
// and rename it and set its xattrs, in a random order from seed, each truncate's drains and purge coming
// some calls later. It returns the first byte that is not the last one written there, once both nodes
// fsynced and the purge ran, or "": a write by a node that took a cut, by its own truncate or its
// drain, is lost to no purge. A write past a cut by a node that has not taken it may be. With closes the
// nodes also close the file with no FLUSH and open it again, half the time once the close's commit ended.
func cutRun(t *testing.T, seed uint64, closes bool, p plants) string {
	const cutSize, unknown = 64, -1
	r := rand.New(rand.NewPCG(sim.Salted(seed), 422))
	h := newMount(t, Config{})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	b := otherNode(h)
	b.m.plant = p
	b.entry(b.lookup(meta.RootInode, "f"))
	ns, fhs := []*mount{h, b}, []uint64{fh, b.open(ino).Fh}

	var want [cutSize]int
	pending, cut := false, 0
	var knows, drained [2]bool
	drain := func(i int) (mark uint64) {
		m := ns[i]
		m.regs = nil
		m.m.Drain(&m.ctx, h.ask(ino), &m.out)
		m.serve()
		for range 3 {
			m.settle()
			m.chunksLand()
		}
		if len(m.regs) != 1 || m.regs[0].Reg != meta.RegDrained {
			t.Fatalf("seed %d: a node answered its drain with %+v", seed, m.regs)
		}
		knows[i], drained[i] = true, true
		return m.regs[0].Mark
	}
	purge := func() {
		e, ok := h.purgeOf(ino)
		if !ok {
			return
		}
		for i := range ns {
			if e.Settles || !drained[i] {
				if mark := drain(i); e.Settles {
					e.Start = max(e.Start, mark)
				}
			}
		}
		h.purges(ino, e)
		pending, cut, knows, drained = false, 0, [2]bool{}, [2]bool{}
	}
	wait := func(m *mount, done func() bool) {
		for range 20 {
			m.settle()
			m.chunksLand()
			if done() {
				break
			}
			if len(m.sent) == 0 && !slices.ContainsFunc(m.reads, func(rd Read) bool { return !rd.Poll }) {
				purge()
				m.pollOnce()
			}
		}
	}
	do := func(m *mount, u uint64) {
		wait(m, func() bool {
			return slices.ContainsFunc(m.replies, func(f []byte) bool { return binary.LittleEndian.Uint64(f[8:]) == u })
		})
		m.ok(u)
	}
	calls := 12
	if closes {
		calls = 14
	}
	h.held, b.held = true, true
	name := "f"
	for step := range 60 {
		i := r.IntN(2)
		m, fh := ns[i], fhs[i]
		m.now += 1000
		size := int(h.attr(ino).Size)
		switch k := r.IntN(calls); k {
		case 0, 1, 2, 3:
			off := size
			if k == 0 {
				off = r.IntN(cutSize)
			}
			n := min(1+r.IntN(8), cutSize-off)
			if n <= 0 {
				continue
			}
			for o := off; o < off+n; o++ {
				if want[o] = step + 1; pending && !knows[i] && o >= cut {
					want[o] = unknown
				}
			}
			do(m, m.write(ino, fh, uint64(off), bytes.Repeat([]byte{byte(step + 1)}, n)))
		case 4:
			do(m, m.sync(fuseproto.OpFsync, ino, fh))
		case 5:
			to := r.IntN(size + 1)
			do(m, m.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: uint64(to)}}))
			clear(want[to:])
			if e, ok := h.purgeOf(ino); ok && !e.Settles {
				pending, cut, knows, drained = true, int(e.Start), [2]bool{}, [2]bool{}
				knows[i] = true
			}
		case 6:
			do(m, m.setxattr(ino, "user.a", []byte{byte(step)}, 0))
		case 7:
			do(m, m.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: fmt.Appendf(nil, "l%d", step)}))
		case 8:
			to := fmt.Sprintf("r%d", step)
			do(m, m.rename(meta.RootInode, name, meta.RootInode, to))
			name = to
		case 9:
			do(m, m.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}))
		case 10:
			if pending && !drained[i] {
				drain(i)
			}
		case 11:
			if pending && drained[0] && drained[1] {
				purge()
			}
		case 12, 13:
			do(m, m.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: openWrites}))
			if k == 13 {
				if wait(m, func() bool { return m.m.handles[fh] == nil }); m.m.handles[fh] != nil || m.m.node(ino).wrote {
					t.Fatalf("seed %d: the last RELEASE left its handle or its writes", seed)
				}
			}
			u := m.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino, Flags: 2})
			do(m, u)
			o, err := fuseproto.DecodeOpen(m.ok(u))
			if err != nil {
				t.Fatal(err)
			}
			fhs[i], knows[i] = o.Fh, true
		}
	}
	purge()
	for i, m := range ns {
		do(m, m.sync(fuseproto.OpFsync, ino, fhs[i]))
	}
	size, data := int(h.attr(ino).Size), h.data[ino]
	for o, v := range want {
		if v > 0 && (o >= size || o >= len(data) || int(data[o]) != v) {
			return fmt.Sprintf("byte %d of a file of %d bytes is not what the write of step %d put there", o, size, v-1)
		}
	}
	return ""
}

func TestAWriteByANodeThatTookACutIsKept(t *testing.T) {
	for seed := range uint64(1000) {
		for _, closes := range []bool{false, true} {
			if s := cutRun(t, seed, closes, plants{}); s != "" {
				t.Fatalf("seed %d, closes %v: %s", seed, closes, s)
			}
		}
	}
}

func TestAReleaseDroppingItsWritesLosesOneInTheCutRun(t *testing.T) {
	for seed := range uint64(1000) {
		if s := cutRun(t, seed, true, plants{releaseDropsWrites: true}); s != "" {
			t.Logf("seed %d: %s", seed, s)
			return
		}
	}
	t.Error("the planted bug went unseen")
}

// It closes no file: unmarked, a settle's Txn is refused and sent again for ever behind a close.
func TestACutBroughtUnmarkedLosesAWriteInTheCutRun(t *testing.T) {
	for seed := range uint64(1000) {
		if s := cutRun(t, seed, false, plants{cutUnmarked: true}); s != "" {
			t.Logf("seed %d: %s", seed, s)
			return
		}
	}
	t.Error("the planted bug went unseen")
}
