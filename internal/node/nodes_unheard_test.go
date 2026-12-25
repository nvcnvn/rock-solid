package node

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// #508: a program writes 4 KiB every 20 ms to a pool of 256 MiB disks that holds a few MiB, while the control plane's
// leader crashes, or its disk holds the write of a change to the pool for longer than its lease stands, twice, or it crashes just after a mount
// that never speaks again took a session. Each new lease counts a whole write-back buffer for every mount it has not
// heard from, more than the disks may hold, so a write waits meanwhile: it fails never, and waits no longer than until
// the mount is heard from, or its session is fenced, and what the client's last wait between two sends adds.
func TestNoWriteFailsForSpaceWhileAPoolWithRoomCountsMountsNotHeardFrom(t *testing.T) {
	// A failover ends within 7.5 s (ops.Failover).
	const failoverWithin, retry = 8 * Interval, 4 * Interval
	for _, c := range []struct {
		name   string
		within core.Tick
		// fault begins the fault, and gives what goes on with it before each write.
		fault func(w *wbRun) func()
	}{
		{"the leader crashes", failoverWithin + 3*Interval + retry, func(w *wbRun) func() {
			w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
			return func() {}
		}},
		{"the leader's disk hangs", 2*failoverWithin + 3*Interval + retry, func(w *wbRun) func() {
			var d *sim.Disk
			var next core.Tick
			hangs := 0
			return func() {
				switch l := w.nodesRun.leader(); {
				case w.s.Time() < next:
				case d != nil:
					d.Hang(false)
					d, next = nil, w.s.Time()+3*Interval
				case l >= 0 && hangs < 2:
					w.onCtl(func(_ *core.Context, c *meta.Control) {
						disks := c.AppendDisks(nil)
						for i := range disks {
							disks[i].Node = c.Disks()[disks[i].ID-1].Node
						}
						if err := c.SetPool(runPool, chunkstore.PoolSpec{FlickerLimit: new(uint8(10 + hangs))}, disks); err != nil {
							t.Fatal(err)
						}
						d, next = w.s.Node(uint32(l)+firstVoter).Disk(0), w.s.Time()+2*Interval
						d.Hang(true)
						hangs++
					})
				}
			}
		}},
		{"a mount died before", failoverWithin + meta.DeadWait + 3*Interval + retry, func(w *wbRun) func() {
			w.crashLeaderAfterADeadMount(t)
			return func() {}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var longest core.Tick
			// When the leader crashes, a write waits at 62 of 100 seeds.
			seeds.Run(t, 0, 10, func(seed uint64) {
				w := newWbRun(t, seed)
				w.sr.nl.WriteBack = 0
				counted := false
				write := w.writer(t, func() { counted = counted || w.unheard() })
				for end := w.s.Time() + 5*Interval; w.s.Time() < end; {
					if e, _ := write(); e != 0 {
						t.Fatalf("seed %d: a write before the fault failed with errno %d", seed, e)
					}
				}
				goOn, waited := c.fault(w), core.Tick(0)
				counted = false
				for end := w.s.Time() + c.within + 5*Interval; w.s.Time() < end; {
					goOn()
					e, d := write()
					waited = max(waited, d)
					if e != 0 {
						t.Fatalf("seed %d: at %d a write to a pool with room failed with errno %d after %d ms", seed, w.s.Time(), e, d/1000)
					}
				}
				if !counted {
					t.Errorf("seed %d shows nothing: no node counted a mount not heard from", seed)
				}
				if waited > c.within || w.unheard() {
					t.Errorf("seed %d: a write waited %d ms, want at most %d, and a node still counts a mount not heard from: %v", seed, waited/1000, c.within/1000, w.unheard())
				}
				longest = max(longest, waited)
			})
			t.Logf("the longest write took %d ms", longest/1000)
			if seeds.Default() && longest < Interval/2 {
				t.Errorf("no write waited: the longest took %d ms", longest/1000)
			}
		})
	}
}

// crashLeaderAfterADeadMount has a mount that never speaks again take a session, and then crashes the control plane's leader for 30 s.
func (w *wbRun) crashLeaderAfterADeadMount(t *testing.T) {
	t.Helper()
	sessions := func() (n int) {
		w.onCtl(func(_ *core.Context, c *meta.Control) { n = len(c.SessionTable().Sessions) })
		return n
	}
	started := sessions()
	w.onCtl(func(_ *core.Context, c *meta.Control) {
		if !c.StartSession(firstStore+1, 508) {
			t.Fatal("no session started")
		}
	})
	if !w.until(setupWithin, func() bool { return sessions() > started }) {
		t.Fatal("the session did not commit")
	}
	w.s.CrashFor(uint32(w.nodesRun.leader())+firstVoter, 30*Interval)
}

// While a write to a pool with room waits for a mount that died with the control plane's leader, status says so, from the
// new leader's facts: how many mounts it waits for and, in the facts, how much they hold back, not that the pool is full.
// It stops saying so once the dead mount's session is fenced and the write went through.
func TestStatusSaysWhatWritesWaitForAfterAFailover(t *testing.T) {
	w := newWbRun(t, 0)
	w.sr.nl.WriteBack = 0
	var rules []string
	var pool ops.PoolState
	read := func() {
		in := ops.Input{Cluster: "sim"}
		for id := uint32(firstVoter); id < firstStore+uint32(len(devicesOn)); id++ {
			in.Reads = append(in.Reads, w.read(id))
		}
		st := ops.Assess(&in)
		rules = nil
		for _, it := range st.Now {
			if it.Rule == "writes_wait" || it.Rule == "pool_full" {
				rules = append(rules, it.Rule+": "+it.Text)
			}
		}
		pool = ops.PoolState{}
		if len(st.Pools) == 1 {
			pool = st.Pools[0]
		}
	}
	var next core.Tick
	said, watching := 0, false
	const waits = "writes_wait: pool 1 has room; its writes wait for 1 mount the control plane has not heard from yet"
	write := w.writer(t, func() {
		if !watching || w.s.Time() < next {
			return
		}
		next = w.s.Time() + Interval/2
		if read(); slices.Contains(rules, waits) && pool.WritesWait && pool.UnheardMounts == 1 && pool.Unheard == meta.WritebackBuffer && !pool.Full {
			said++
		}
	})
	ok := func() core.Tick {
		e, d := write()
		if e != 0 {
			t.Fatalf("at %d a write to a pool with room failed with errno %d", w.s.Time(), e)
		}
		return d
	}
	for end := w.s.Time() + 5*Interval; w.s.Time() < end; {
		ok()
	}
	if read(); pool.Pool != 1 || pool.WritesWait || pool.UnheardMounts != 0 || pool.Unheard != 0 {
		t.Fatalf("before the failover status gives %+v and %q", pool, rules)
	}
	w.crashLeaderAfterADeadMount(t)
	watching = true
	var longest core.Tick
	for end := w.s.Time() + meta.DeadWait + 20*Interval; w.s.Time() < end; {
		longest = max(longest, ok())
	}
	if longest < meta.DeadWait/2 || said < int(meta.DeadWait/2/(Interval/2)) {
		t.Errorf("a write waited %d ms, and %d reads of status in it, %d ms apart, said why", longest/1000, said, Interval/2/1000)
	}
	if read(); pool.Pool != 1 || pool.WritesWait || pool.UnheardMounts != 0 || pool.Unheard != 0 || len(rules) > 0 {
		t.Errorf("once the writes go on status gives %+v and %q", pool, rules)
	}
}

// writer has a process open a new file through node 4's mount, and returns a write of one new block of it 20 ms after
// the last, which gives the call's errno and how long it took, and calls look after each step.
func (w *wbRun) writer(t *testing.T, look func()) func() (int32, core.Tick) {
	t.Helper()
	if err := w.volumes(); err != nil {
		t.Fatal(err)
	}
	if err := w.commit("the file's create", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fileIno(0)); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
		return fs.Create(meta.RootInode, meta.RootInode, fileName(0), fileIno(0), &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
	}); err != nil {
		t.Fatal(err)
	}
	if !w.until(setupWithin, func() bool { return w.mounted && w.hadThreeVoters() }) {
		t.Fatal("the mount is not ready")
	}
	p := w.procs[0].p
	call := func(f func()) (int32, core.Tick) {
		from := w.s.Time()
		f()
		w.drain()
		if !w.until(2*meta.DeadWait, func() bool { look(); return !p.Busy() }) {
			t.Fatalf("at %d a call hangs", w.s.Time())
		}
		return p.Errno, w.s.Time() - from
	}
	if e, _ := call(func() { p.Open("f0", 2) }); e != 0 {
		t.Fatalf("the open failed with errno %d", e)
	}
	off := int64(0)
	return func() (int32, core.Tick) {
		w.until(20_000, func() bool { return false })
		off += core.BlockSize
		return call(func() { p.Write(off, wbWords(1, off, core.BlockSize)) })
	}
}
