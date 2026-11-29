package looptest

import (
	"bytes"
	"fmt"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// recorded is a loop with a ring of ringRecords and a kept ring of keptRecords, its machine noting
// an Adopt of epoch i at its i-th event.
func recorded(t *testing.T, ringRecords, keptRecords int) (*loop.Loop, *trace.Ring, *trace.Ring) {
	t.Helper()
	ring, err1 := trace.NewRing(make([]byte, ringRecords*trace.RecordSize))
	kept, err2 := trace.NewRing(make([]byte, keptRecords*trace.RecordSize))
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	s := sim.New(1, sim.Settings{PoolBytes: 1 << 20})
	node := s.AddNode(sim.DefaultClock, nil, func(*sim.Node) {})
	var l *loop.Loop
	epoch := uint64(0)
	m := sim.MachineFunc(func(_ *core.Context, ev *core.Event, out []core.Action) []core.Action {
		if ev.Kind == core.EvResumed {
			epoch++
			l.Note(trace.Record{Name: trace.OutAdopt, Fields: [trace.MaxFields]uint64{epoch}})
		}
		return out
	})
	l = loop.New(loop.Config{Pool: sim.NewPool(1<<20, 0), Trace: ring, Kept: kept}, NewKernel(s, node.ID()), m, &Wire{})
	return l, ring, kept
}

// deliver hands l n events, every tenth a Resumed and the rest timers.
func deliver(l *loop.Loop, n int) {
	for i := range n {
		ev := core.Event{Kind: core.EvTimer, Timer: core.TimerID(i)}
		if i%10 == 9 {
			ev = core.Event{Kind: core.EvResumed}
		}
		l.Deliver(&ev)
	}
}

// A ring far too small to hold a second of records still loses none the recorder persists: they
// are copied into the kept ring as they are made, and its drain reads every one in order.
func TestRecorderKeepsProtocolRecords(t *testing.T) {
	l, ring, kept := recorded(t, 64, 512)
	var b []byte
	from := uint64(0)
	for round := range 4 {
		deliver(l, 1000)
		b, from = kept.Drain(b, from, trace.Record{})
		if ring.Added() <= uint64(ring.Len()) {
			t.Fatalf("round %d: the ring never overran", round)
		}
	}
	var want []byte
	for i := 1; i <= 400; i++ {
		want = fmt.Appendf(want, "0 0 event pass=0 Resumed\n0 0 output pass=0 Adopt epoch=%d\n", i)
	}
	if !bytes.Equal(b, want) {
		t.Fatalf("drained %d bytes, want the 400 Resumed and Adopt pairs:\n%.400s", len(b), b)
	}
	if err := trace.Check(b); err != nil {
		t.Fatal(err)
	}
}

// A peer lost at every pass, as a send to a down peer is, reaches the kept ring once a second for
// each of the first 64 nodes lost in that second, however many are down, so they cannot crowd out
// of a recorder's second the records it keeps the ring for; the PeerLosts of the nodes past them
// are counted in a gap line.
func TestRecorderKeepsAPeerLostASecond(t *testing.T) {
	const lostBudget = 64
	for _, down := range []int{2, 16, 17, 32, 100} {
		ring, err1 := trace.NewRing(make([]byte, 64*trace.RecordSize))
		kept, err2 := trace.NewRing(make([]byte, 4096*trace.RecordSize))
		if err1 != nil || err2 != nil {
			t.Fatal(err1, err2)
		}
		in := newInstantOn(t, &proposer{}, loop.Config{Trace: ring, Kept: kept})
		peers := []core.NodeID{{Node: 3, Loop: 1}}
		for i := range down {
			peers = append(peers, core.NodeID{Node: uint32(3 + i)})
		}
		for range 3 {
			for range 1000 {
				for _, p := range peers {
					in.l.Deliver(&core.Event{Kind: core.EvPeerLost, Peer: p})
				}
			}
			in.s.Advance(in.s.Time() + 1_000_000)
			in.l.Pass()
		}
		in.l.Deliver(&core.Event{Kind: core.EvResumed})
		b, _ := kept.Drain(nil, 0, trace.Record{})
		n, lost := bytes.Count(b, []byte(" PeerLost ")), uint64(0)
		for _, line := range bytes.Split(b, []byte("\n")) {
			if _, g, ok := bytes.Cut(line, []byte(" Gap lost=")); ok {
				v, err := strconv.ParseUint(string(g), 10, 64)
				if err != nil {
					t.Fatal(err)
				}
				lost += v
			}
		}
		want := 3 * min(down, lostBudget)
		if n != want || ring.Added() < uint64(3000*len(peers)) {
			t.Fatalf("%d nodes down: the kept ring took %d of the %d records' PeerLosts, want %d:\n%.300s", down, n, ring.Added(), want, b)
		}
		if want := uint64(3000 * max(down-lostBudget, 0)); lost != want {
			t.Fatalf("%d nodes down: gap lines count %d PeerLosts lost, want %d", down, lost, want)
		}
	}
}

// Records the kept ring overwrote before a drain read them become one gap line counting them,
// before the records it still holds.
func TestRecorderGapLine(t *testing.T) {
	l, _, kept := recorded(t, 64, 8)
	deliver(l, 100)
	b, from := kept.Drain(nil, 0, trace.Record{Tick: 7, Loop: 3})
	lines := bytes.SplitAfter(b, []byte("\n"))
	if from != 20 || len(lines) != 10 || string(lines[0]) != "7 3 output pass=0 Gap lost=12\n" {
		t.Fatalf("drained to %d:\n%s", from, b)
	}
	if b, _ = kept.Drain(nil, from, trace.Record{}); len(b) != 0 {
		t.Fatalf("a drain with nothing new gave %q", b)
	}
	deliver(l, 10)
	if b, _ = kept.Drain(nil, from, trace.Record{}); string(b) != "0 0 event pass=0 Resumed\n0 0 output pass=0 Adopt epoch=11\n" {
		t.Fatalf("a drain after one more pair gave %q", b)
	}
}

// BenchmarkLoopWriteTraced runs a write through a loop to durable, a round of one proposal, with
// the rings off and on: each records several records, and with the rings on a write allocates
// nothing. The on run reports the records a write makes and the ns each adds over the off run,
// a figure run-to-run noise swamps on this rig, for checking against the bar per write.
func BenchmarkLoopWriteTraced(b *testing.B) {
	var off float64
	for _, on := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[on], func(b *testing.B) {
			var cfg loop.Config
			if on {
				ring, err1 := trace.NewRing(make([]byte, trace.DefaultRecords*trace.RecordSize))
				kept, err2 := trace.NewRing(make([]byte, 4096*trace.RecordSize))
				if err1 != nil || err2 != nil {
					b.Fatal(err1, err2)
				}
				cfg.Trace, cfg.Kept = ring, kept
			}
			round := newInstantRigOn(b, 1, cfg)
			if n := testing.AllocsPerRun(100, round); on && n != 0 {
				b.Fatalf("a traced write allocates %v times", n)
			}
			b.ReportAllocs()
			for b.Loop() {
				round()
			}
			ns := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
			if !on {
				off = ns
				return
			}
			records := float64(cfg.Trace.Added()) / float64(b.N+101)
			b.ReportMetric(records, "records/op")
			if off > 0 {
				b.ReportMetric((ns-off)/records, "ns/record")
			}
		})
	}
}
