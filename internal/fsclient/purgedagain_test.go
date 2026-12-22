package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A file truncated a second time to the byte its first purge had reached keeps that size, whatever
// another node appended before: the first purge, longer than one turn, ends in one removal behind
// another file's, the file grows back to the same chunks, node B appends, node A truncates, and B's
// fsync once the purge ran must not grow the file over the bytes the purge zeroed.
func TestATruncateToWhereAnEarlierPurgeStoodKeepsItsSize(t *testing.T) {
	const cutAt = meta.PurgeProgress * core.ChunkSize
	r := newTruncRun(t, 0, plants{})
	attrs, start := map[uint64]meta.Attr{}, map[uint64]uint64{}
	var behind bool
	step := func() {
		for _, d := range r.ds {
			if d != nil {
				for _, pr := range d.procs {
					pr.failed = true
				}
			}
		}
		r.settle()
		for a := range r.nodes() {
			for b := range r.nodes() {
				r.s.Heal(a, b)
			}
		}
		cs := r.s.Choices()
		r.s.Take(cs[r.rng.Below(uint64(len(cs)))])
		r.tend()
		if s := r.current(); s != nil {
			was := len(start)
			for _, f := range r.files {
				a, p, pending, ok := r.look(s, f.ino)
				if delete(start, f.ino); ok && pending {
					start[f.ino] = p.Start
				}
				attrs[f.ino] = a
			}
			behind = behind || was == 2 && len(start) == 0
		}
	}
	until := func(what string, done func() bool) {
		t.Helper()
		for from := r.s.Time(); !done(); step() {
			if r.s.Time() > from+runFor {
				t.Fatalf("%s took over %d: attributes %v, purges %v", what, runFor, attrs, start)
			}
		}
	}
	until("the mounts' setup", func() bool {
		return r.s.Time() >= runFor && r.ds[1] != nil && r.ds[0].ready && r.ds[1].ready && r.files[0].ino != 0 && r.files[1].ino != 0
	})
	a, b, other := r.ds[0].procs[0].p, r.ds[1].procs[0].p, r.ds[0].procs[1].p
	call := func(p *sim.Process, f func()) {
		t.Helper()
		d := r.ds[0]
		if p == b {
			d = r.ds[1]
		}
		d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, f) })
		until("a call", func() bool { return !p.Busy() })
		if p.Errno != 0 {
			t.Fatalf("a call failed with errno %d", p.Errno)
		}
	}
	first, long := r.files[0], r.files[1]
	if first.ino > long.ino {
		first, long = long, first
	}
	purged := func() bool { return len(start) == 0 }
	grow := func() {
		for c := int64(0); c <= meta.PurgeProgress+1; c = max(1, int64(attrs[long.ino].AllocEnd)) {
			call(a, func() { a.Write(c*core.ChunkSize, make([]byte, 8)) })
		}
		call(a, a.Fsync)
	}
	call(a, func() { a.Open(long.name, 2) })
	call(b, func() { b.Open(long.name, 2) })
	call(other, func() { other.Open(first.name, 2) })
	call(other, func() { other.Write(0, make([]byte, 8)) })
	// The first growth takes node A's raise step to its most, so that the later ones allocate the same chunks.
	grow()
	call(a, func() { a.Truncate(10) })
	until("the first purge", purged)
	grow()
	behind = false
	call(a, func() { a.Truncate(10) })
	call(other, func() { other.Truncate(4) })
	// With no node holding it open, its purge owes no drain and is ready at the long one's next turn.
	call(other, other.Close)
	until("the purges", purged)
	if !behind {
		t.Fatal("the long purge did not end in one removal with the other file's")
	}
	grow()
	call(b, func() { b.Write(int64(attrs[long.ino].Size)+8192, make([]byte, 8)) })
	call(a, func() { a.Truncate(cutAt) })
	until("the last purge", purged)
	call(b, b.Fsync)
	if attrs[long.ino].Size != cutAt {
		t.Fatalf("a file truncated to %d is %d long after another node's fsync of what it wrote before the truncate", cutAt, attrs[long.ino].Size)
	}
}
