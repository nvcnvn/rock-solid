package node

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A program writes to a pool of 256 MiB disks that holds a few MiB, and the control plane's leader
// crashes. The new leader counts the mount at a whole write-back buffer until it hears what the
// mount holds, so a write sent through is refused ENOSPC though the pool has room. That lasts two
// heartbeats at most, only while a node counts such a grant, and the writes go on after it.
func TestAfterAFailoverAPoolWithRoomRefusesWritesForTwoHeartbeatsAtMost(t *testing.T) {
	refused := 0
	for seed := range uint64(8) {
		w := newWbRun(t, seed)
		w.sr.nl.WriteBack = 0
		if err := w.volumes(); err != nil {
			t.Fatal(err)
		}
		if err := w.commit("the file's create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(0)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.Create(meta.RootInode, meta.RootInode, fileName(0), fileIno(0), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
		}); err != nil {
			t.Fatal(err)
		}
		if !w.until(setupWithin, func() bool { return w.mounted && w.hadThreeVoters() }) {
			t.Fatalf("seed %d: the mount is not ready", seed)
		}
		p := w.procs[0].p
		call := func(f func()) int32 {
			f()
			w.drain()
			if !w.until(setupWithin, func() bool { return !p.Busy() }) {
				t.Fatalf("seed %d: at %d a call hangs", seed, w.s.Time())
			}
			return p.Errno
		}
		if e := call(func() { p.Open("f0", 2) }); e != 0 {
			t.Fatalf("seed %d: the open failed with errno %d", seed, e)
		}
		off := int64(0)
		write := func() int32 {
			w.until(20_000, func() bool { return false })
			off += core.BlockSize
			return call(func() { p.Write(off, wbWords(1, off, core.BlockSize)) })
		}
		for end := w.s.Time() + 5*Interval; w.s.Time() < end; {
			if e := write(); e != 0 {
				t.Fatalf("seed %d: a write before the failover failed with errno %d", seed, e)
			}
		}
		w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
		var first, last core.Tick
		n := 0
		for end := w.s.Time() + 20*Interval; w.s.Time() < end; {
			unheard := w.unheard()
			e := write()
			if e == 0 {
				continue
			}
			if e != int32(fsclient.ENOSPC) || !unheard && !w.unheard() {
				t.Fatalf("seed %d: at %d a write failed with errno %d, and no node counts an unheard mount", seed, w.s.Time(), e)
			}
			if n++; first == 0 {
				first = w.s.Time()
			}
			last = w.s.Time()
		}
		if last-first > 2*Interval {
			t.Errorf("seed %d: writes were refused for %d ms", seed, (last-first)/1000)
		}
		t.Logf("seed %d: %d writes refused over %d ms", seed, n, (last-first)/1000)
		refused += n
	}
	if refused == 0 {
		t.Error("no write was refused: once a failover refuses none, have this test say so")
	}
}

// unheard reports whether a storage node counts a mount at a whole write-back buffer.
func (w *wbRun) unheard() bool {
	for _, sr := range w.ns {
		if n := sr.nl.N; n != nil {
			for _, g := range n.disks.Grants {
				if g.Grant >= meta.WritebackBuffer {
					return true
				}
			}
		}
	}
	return false
}
