package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func BenchmarkReviewAStatBesideLosses(b *testing.B) {
	for _, k := range []uint64{0, 1000, MaxUnreported} {
		b.Run(fmt.Sprint(k), func(b *testing.B) {
			h := newMount(b, Config{Grants: granted(0, meta.WritebackBuffer), WriteBack: 8 << 20})
			ino, _ := h.create(meta.RootInode, "f")
			r := fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino}
			h.ok(h.send(r))
			for i := range k {
				h.m.lose(1<<40+i, EIO)
			}
			b.ReportAllocs()
			for i := 0; b.Loop(); i++ {
				r.Unique = uint64(2*i + 1<<20)
				h.out.Reset()
				h.m.timeouts(ino, meta.ModeFile)
				h.m.unreadable(ino)
			}
		})
	}
}

func BenchmarkReviewTheStateOfLosses(b *testing.B) {
	for _, k := range []uint64{0, 1000, MaxUnreported} {
		b.Run(fmt.Sprint(k), func(b *testing.B) {
			m := New(Config{})
			for i := range k {
				m.lose(1<<40+i, EIO)
			}
			var dst []Unreported
			for b.Loop() {
				dst = m.Unreported(dst[:0])
			}
		})
	}
}

func BenchmarkReviewAdoptingLosses(b *testing.B) {
	for _, k := range []uint64{1000, MaxUnreported} {
		b.Run(fmt.Sprint(k), func(b *testing.B) {
			for b.Loop() {
				m := New(Config{})
				for i := range k {
					m.lose(1<<40+i, EIO)
				}
			}
		})
	}
}
