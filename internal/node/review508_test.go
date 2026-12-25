package node

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// reviewRun is the write-back run's cluster with n files, a mount that writes through, and a process with each file open.
func reviewRun(t *testing.T, seed uint64, n int) (*wbRun, []*sim.Process) {
	w := newWbRun(t, seed)
	w.sr.nl.WriteBack = 0
	if err := w.volumes(); err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := w.commit("a file's create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(i)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
			return fs.Create(meta.RootInode, meta.RootInode, fileName(i), fileIno(i), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
		}); err != nil {
			t.Fatal(err)
		}
	}
	if !w.until(setupWithin, func() bool { return w.mounted && w.hadThreeVoters() }) {
		t.Fatal("the mount is not ready")
	}
	ps := make([]*sim.Process, n)
	for i := range ps {
		ps[i] = w.kern.Process(uint32(100 + i))
		ps[i].Open(fmt.Sprintf("f%d", i), 2)
		w.drain()
		if !w.until(setupWithin, func() bool { return !ps[i].Busy() }) || ps[i].Errno != 0 {
			t.Fatalf("open %d: errno %d", i, ps[i].Errno)
		}
	}
	return w, ps
}

// A pool whose disks its data fills to write_limit, and the leader crashes under it: how each write that adds data ends, and
// after how long, until 10 s after the crash and beyond.
func TestReview508AFullPoolAnswersAtOnce(t *testing.T) {
	for _, seed := range []uint64{0, 5, 10} {
		w, ps := reviewRun(t, seed, 1)
		p, off := ps[0], int64(0)
		write := func() (int32, core.Tick) {
			from := w.s.Time()
			off += 128 << 10
			p.Write(off, wbWords(1, off, 128<<10))
			w.drain()
			if !w.until(60*Interval, func() bool { return !p.Busy() }) {
				t.Fatal("a write hangs")
			}
			return p.Errno, w.s.Time() - from
		}
		for full := 0; full < 50; {
			if e, _ := write(); e == 28 {
				full++
				w.until(100_000, func() bool { return false })
			} else if e != 0 {
				t.Fatalf("errno %d", e)
			}
		}
		filled := off
		w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
		start := w.s.Time()
		errnos, longest, waited := map[int32]int{}, core.Tick(0), 0
		for w.s.Time() < start+30*Interval {
			e, d := write()
			errnos[e]++
			if longest = max(longest, d); d > 100_000 {
				waited++
			}
			w.until(20_000, func() bool { return false })
		}
		t.Logf("seed %d, filled by %d MiB of tries: after the crash by errno %v, the longest answer %d ms, %d over 100 ms", seed, filled>>20, errnos, longest/1000, waited)
	}
}

// The leader crashes, and once a storage node counts a mount not heard from, n processes write 128 KiB each, the most one
// WRITE carries, to files of their own through one mount.
func TestReview508ManyWaitingWriters(t *testing.T) {
	const n = 900
	w, ps := reviewRun(t, 0, n)
	w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
	if !w.until(20*Interval, func() bool {
		for _, sr := range w.ns {
			if sr.nl.N != nil {
				for _, g := range sr.nl.N.disks.Grants {
					if g.Grant >= meta.WritebackBuffer {
						return true
					}
				}
			}
		}
		return false
	}) {
		t.Fatal("no node counts a mount not heard from")
	}
	for i, p := range ps {
		p.Write(0, wbWords(uint64(i), 0, 128<<10))
		w.drain()
	}
	w.until(60*Interval, func() bool {
		for _, p := range ps {
			if p.Busy() {
				return false
			}
		}
		return true
	})
	errnos := map[int32]int{}
	for _, p := range ps {
		if p.Busy() {
			errnos[-1]++
		} else {
			errnos[p.Errno]++
		}
	}
	t.Logf("%d writes of 128 KiB by errno (0 ok, 28 ENOSPC, 5 EIO, -1 still open): %v", n, errnos)
}
