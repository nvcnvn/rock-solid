package fsclient

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Every two states a file had, in the order the store had them, compare that way, whatever the clocks of
// the two nodes that changed it, and each node's stat shows the stored size at once.
func TestStatesOfAFileCompareInTheirOrder(t *testing.T) {
	setattr := func(h *mount, ino uint64, s fuseproto.Setattr) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: s}))
	}
	for seed := range uint64(50) {
		r := rand.New(rand.NewPCG(seed, 910000))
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
