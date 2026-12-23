package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// An fsync that failed excuses only the writes excused says it may have lost: a clean close after
// it still covers the others, and a read overlapping an excused write may find zeros or older
// words only where that write stood.
func TestTheCloseToOpenCheckExcusesOnlyTheWritesAFailedFsyncMayHaveLost(t *testing.T) {
	op := func(client uint32, at core.Tick, in, out [sim.OpWords]uint64) sim.Op {
		return sim.Op{Client: client, Invoke: at, Complete: at + 1, Done: true, Input: in, Output: out}
	}
	const file, enospc = 2 << 8, 28
	ops := []sim.Op{
		op(0, 0, [4]uint64{sim.FileOpen, oRDWR}, [4]uint64{0, 2}),
		op(0, 2, [4]uint64{sim.FileWrite | file, 0, 16, 7 << 32}, [4]uint64{0, 16}),
		op(0, 4, [4]uint64{sim.FileWrite | file, 16, 16, 7<<32 | 2}, [4]uint64{0, 16}),
		op(0, 5, [4]uint64{sim.FileWrite | file, 32, 16, 7<<32 | 4}, [4]uint64{0, 16}),
		op(0, 6, [4]uint64{sim.FileFsync | file}, [4]uint64{enospc}),
		op(0, 8, [4]uint64{sim.FileClose | file}, [4]uint64{}),
		op(1, 10, [4]uint64{sim.FileOpen, oRDONLY}, [4]uint64{0, 2}),
	}
	secondLost := func(_, w sim.Op) bool { return w.Input[1] == 16 }
	for _, c := range []struct {
		name    string
		in, out [sim.OpWords]uint64
		broken  bool
	}{
		{"zeros where the excused write stood", [4]uint64{sim.FileRead | file, 0, 48}, [4]uint64{0, 48, 7, 16}, false},
		{"a zero after the excused write", [4]uint64{sim.FileRead | file, 0, 48}, [4]uint64{0, 48, 7, 32}, true},
		{"older words where the excused write stood", [4]uint64{sim.FileRead | file, 16, 16}, [4]uint64{0, 16, 6, 32}, false},
		{"a zero before the excused write", [4]uint64{sim.FileRead | file, 0, 32}, [4]uint64{0, 32, 7, 8}, true},
		{"an older word where a write not excused stood", [4]uint64{sim.FileRead | file, 0, 16}, [4]uint64{0, 16, 6, 16}, true},
	} {
		if _, broken := sim.CloseToOpen(append(ops[:len(ops):len(ops)], op(1, 12, c.in, c.out)), secondLost); broken != c.broken {
			t.Errorf("%s: broken %v, want %v", c.name, broken, c.broken)
		}
	}
}

// An fsync binds the reads through handles opened after it as a close does, of the bytes its handle
// wrote so far, the writer's handle open still or never closed.
func TestTheCloseToOpenCheckHoldsAReadToAnFsyncBeforeItsOpen(t *testing.T) {
	op := func(client uint32, at core.Tick, in, out [sim.OpWords]uint64) sim.Op {
		return sim.Op{Client: client, Invoke: at, Complete: at + 1, Done: true, Input: in, Output: out}
	}
	const file = 2 << 8
	for _, c := range []struct {
		name    string
		opened  core.Tick
		in, out [sim.OpWords]uint64
		broken  bool
	}{
		{"the write", 10, [4]uint64{sim.FileRead | file, 0, 16}, [4]uint64{0, 16, 7, 16}, false},
		{"an older word", 10, [4]uint64{sim.FileRead | file, 0, 16}, [4]uint64{0, 16, 6, 16}, true},
		{"a short read", 10, [4]uint64{sim.FileRead | file, 0, 16}, [4]uint64{0, 8, 7, 8}, true},
		{"an older word past what it wrote", 10, [4]uint64{sim.FileRead | file, 8, 16}, [4]uint64{0, 16, 6, 24}, false},
		{"an older word through a handle opened before", 3, [4]uint64{sim.FileRead | file, 0, 16}, [4]uint64{0, 16, 6, 16}, false},
	} {
		if _, broken := sim.CloseToOpen([]sim.Op{
			op(0, 0, [4]uint64{sim.FileOpen, oRDWR}, [4]uint64{0, 2}),
			op(0, 2, [4]uint64{sim.FileWrite | file, 0, 16, 7 << 32}, [4]uint64{0, 16}),
			op(0, 6, [4]uint64{sim.FileFsync | file}, [4]uint64{}),
			op(1, c.opened, [4]uint64{sim.FileOpen, oRDONLY}, [4]uint64{0, 2}),
			op(1, 12, c.in, c.out),
		}, nil); broken != c.broken {
			t.Errorf("%s: broken %v, want %v", c.name, broken, c.broken)
		}
	}
}

// Close-to-open promises nothing to a handle opened before another node's write: with no open
// between, as SQLite's multiplex VFS keeps every chunk file of a database open, the handle reads
// its node's pages until the node's attributes of the file time out, a second in Tier 1, and at
// once only when they are never cached (strict). A lock revalidates only the file it locks, so the
// lock the VFS takes on its first chunk file leaves the others stale (#128).
func TestAHandleOpenAcrossAnotherNodesWriteReadsItsNodesPagesUntilTheirAttributesTimeOut(t *testing.T) {
	for _, c := range []struct {
		attrTTL uint64
		wait    core.Tick
		fresh   bool
	}{{1, 0, false}, {1, 1_000_001, true}, {0, 0, true}} {
		m := newMounts(t, 1, 2, func(d *daemon) { tier1(d); d.attrTTL = c.attrTTL })
		m.file("f", words(1, 0, sim.PageSize))
		a, b := m.proc(0), m.proc(1)
		m.do(a, func() { a.Open("f", oRDWR) })
		m.do(b, func() { b.Open("f", oRDONLY) })
		m.do(b, func() { b.Read(0, 8) })
		m.do(a, func() { a.Write(0, words(2, 0, sim.PageSize)) })
		m.do(a, a.Fsync)
		m.s.Advance(m.s.Time() + c.wait)
		if got := m.do(b, func() { b.Read(0, 8) }); (got == string(words(2, 0, 8))) != c.fresh {
			t.Errorf("attribute timeout %d s, read %d µs after the fsync: got %x, want the fsync's bytes %v", c.attrTTL, c.wait, got, c.fresh)
		}
	}
}
