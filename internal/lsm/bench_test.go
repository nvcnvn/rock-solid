package lsm

import (
	"encoding/binary"
	"flag"
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var benchEntries = flag.Int("lsm.entries", 1_000_000, "entries in the tree BenchmarkCollection collects with")

// fileModel adds files in the MetaStore memory spike's model: per file a 92-byte attribute record
// and a directory entry, 20 to 50 files per directory, names 8 to 32 bytes, in create order.
func fileModel(t testing.TB, tr *Tree, files int, seed uint64) {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 0))
	key := func(inode uint64, tag byte, name []byte) []byte {
		k := []byte{0x02, 0, 0, 0, 1}
		k = binary.BigEndian.AppendUint64(k, inode)
		return append(append(k, tag), name...)
	}
	attr := make([]byte, 92)
	name := make([]byte, 32)
	for dir, made := uint64(0), 0; made < files; dir++ {
		for f := range min(20+r.IntN(31), files-made) {
			ino := dir<<40 | uint64(2+f)
			for i := range name {
				name[i] = 'a' + byte(r.IntN(26))
			}
			dirent := binary.BigEndian.AppendUint64(nil, ino)
			if err := tr.Put(key(dir<<40|1, 'd', name[:8+r.IntN(25)]), append(dirent, 1)); err != nil {
				t.Fatal(err)
			}
			for i := range attr {
				attr[i] = byte(r.Uint32())
			}
			if err := tr.Put(key(ino, 'a', nil), attr); err != nil {
				t.Fatal(err)
			}
			made++
		}
	}
}

// A run of the spike's file model takes near the 135 B per file its prefix-compressed blocks of 16
// entries did (MetaStore memory spike, F4).
func TestRunBytesPerFile(t *testing.T) {
	const files = 100_000
	tr := newTree(t, 1<<20)
	fileModel(t, tr, files, 1)
	memtable := float64(tr.MemtableBytes()) / files
	newFakeLog().checkpoint(t, tr, nil)
	perFile := float64(tr.RunBytes()) / files
	t.Logf("memtable %.0f B per file, run %.1f B per file", memtable, perFile)
	if perFile > 145 {
		t.Fatalf("run takes %.1f B per file", perFile)
	}
}

func benchTree(b *testing.B) (*Tree, [][]byte) { return benchTreeRanges(b, 0) }

// benchTreeRanges is four layers of 50,000 random keys, three flushed, each layer also removing
// the given number of narrow ranges between the keys.
func benchTreeRanges(b *testing.B, ranges int) (*Tree, [][]byte) {
	tr := newTree(b, 1<<20)
	r := rand.New(rand.NewPCG(9, 9))
	var keys [][]byte
	f := newFakeLog()
	for layer := range 4 {
		for range 50_000 {
			k := binary.BigEndian.AppendUint64(nil, r.Uint64())
			keys = append(keys, k)
			put(b, tr, nil, string(k), "value-of-some-length")
		}
		for range ranges {
			lo := r.Uint64() >> 1
			if err := tr.DeleteRange(binary.BigEndian.AppendUint64(nil, lo), binary.BigEndian.AppendUint64(nil, lo+1<<20)); err != nil {
				b.Fatal(err)
			}
		}
		if layer < 3 {
			f.checkpoint(b, tr, nil)
		}
	}
	return tr, keys
}

func BenchmarkGetWithRanges(b *testing.B) {
	tr, keys := benchTreeRanges(b, 1000)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, ok := tr.Get(keys[i%len(keys)]); !ok {
			b.Fatal("missing key")
		}
		i += 7919
	}
}

func BenchmarkFloorWithRanges(b *testing.B) {
	tr, keys := benchTreeRanges(b, 1000)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, _, ok := tr.Floor(keys[i%len(keys)]); !ok {
			b.Fatal("missing key")
		}
		i += 7919
	}
}

func BenchmarkIterNextWithRanges(b *testing.B) {
	tr, _ := benchTreeRanges(b, 1000)
	var it Iter
	tr.Iter(&it)
	it.SeekGE(nil)
	b.ReportAllocs()
	for b.Loop() {
		if !it.Next() {
			it.SeekGE(nil)
		}
	}
}

func BenchmarkGet(b *testing.B) {
	tr, keys := benchTree(b)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, ok := tr.Get(keys[i%len(keys)]); !ok {
			b.Fatal("missing key")
		}
		i += 7919
	}
}

func BenchmarkFloor(b *testing.B) {
	tr, keys := benchTree(b)
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if _, _, ok := tr.Floor(keys[i%len(keys)]); !ok {
			b.Fatal("missing key")
		}
		i += 7919
	}
}

func BenchmarkPut(b *testing.B) {
	tr, keys := benchTree(b)
	v := []byte("value-of-other-length")
	b.ReportAllocs()
	i := 0
	for b.Loop() {
		if err := tr.Put(keys[i%len(keys)], v); err != nil {
			b.Fatal(err)
		}
		i += 7919
	}
}

func BenchmarkIterNext(b *testing.B) {
	tr, _ := benchTree(b)
	var it Iter
	tr.Iter(&it)
	it.SeekGE(nil)
	b.ReportAllocs()
	for b.Loop() {
		if !it.Next() {
			it.SeekGE(nil)
		}
	}
}

// BenchmarkIterNextRuns steps a scan over 6 and 24 runs of 240,000 random keys in all; the bar is
// a step over 24 runs under twice the step over 6 (LSM read path spike: 95 and 360 ns linear).
func BenchmarkIterNextRuns(b *testing.B) {
	for _, n := range []int{6, 24} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			tr := newTree(b, 1<<20)
			r := rand.New(rand.NewPCG(9, uint64(n)))
			f := newFakeLog()
			for range n {
				for range 240_000 / n {
					put(b, tr, nil, string(binary.BigEndian.AppendUint64(nil, r.Uint64())), "value-of-some-length")
				}
				f.checkpoint(b, tr, nil)
			}
			if len(tr.runs) != n {
				b.Fatalf("%d runs, want %d", len(tr.runs), n)
			}
			var it Iter
			tr.Iter(&it)
			it.SeekGE(nil)
			b.ReportAllocs()
			for b.Loop() {
				if !it.Next() {
					it.SeekGE(nil)
				}
			}
		})
	}
}

// BenchmarkCollection times a full collection with a tree of -lsm.entries live entries, half in
// runs; the bar is under 1 ms at 20 million (Go memtable spike).
func BenchmarkCollection(b *testing.B) {
	tr := newTree(b, 1<<20)
	r := rand.New(rand.NewPCG(4, 4))
	k := make([]byte, 16)
	for i := range *benchEntries {
		binary.BigEndian.PutUint64(k, r.Uint64())
		binary.BigEndian.PutUint64(k[8:], uint64(i))
		put(b, tr, nil, string(k), "v")
		if i == *benchEntries/2 {
			newFakeLog().checkpoint(b, tr, nil)
		}
	}
	runtime.GC()
	var worst time.Duration
	for b.Loop() {
		start := time.Now()
		runtime.GC()
		worst = max(worst, time.Since(start))
	}
	b.ReportMetric(float64(worst.Microseconds())/1000, "worst-ms")
	runtime.KeepAlive(tr)
}

// spread makes the i-th key of a spread tree i×spread, so a lookup needs no slice of keys on the heap.
const spread = 0x9E3779B97F4A7C15

// spreadTree is a tree of n entries on pages whose i-th key is i×spread, big-endian.
func spreadTree(t testing.TB, n int, pages Pages) *Tree {
	t.Helper()
	tr, err := New(Config{MaxPiece: 1 << 20, Check: true, Pages: pages})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tr.Close)
	k := make([]byte, 8)
	for i := range uint64(n) {
		binary.BigEndian.PutUint64(k, i*spread)
		put(t, tr, nil, string(k), "value-of-some-length")
	}
	return tr
}

func (tr *Tree) has(i uint64) bool {
	var k [8]byte
	binary.BigEndian.PutUint64(k[:], i*spread)
	_, ok := tr.Get(k[:])
	return ok
}

// heapEntry is an entry of the pointerful control: what a memtable of Go objects keeps per key.
type heapEntry struct{ k, v []byte }

type pointerful map[uint64]*heapEntry

func newPointerful(n int) pointerful {
	m := make(pointerful, n)
	for i := range uint64(n) {
		m[i] = &heapEntry{binary.BigEndian.AppendUint64(nil, i), []byte("value-of-some-length")}
	}
	return m
}

func (m pointerful) has(i uint64) bool { return m[i] != nil }

// collectionCost forces ten collections and returns the CPU each took on average, by the runtime's
// estimate, and the heap goal after them.
func collectionCost() (cpu time.Duration, goal uint64) {
	m := []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}, {Name: "/gc/cycles/total:gc-cycles"},
		{Name: "/gc/heap/goal:bytes"}}
	runtime.GC()
	metrics.Read(m)
	gc0, cycles0 := m[0].Value.Float64(), m[1].Value.Uint64()
	for range 10 {
		runtime.GC()
	}
	metrics.Read(m)
	perCycle := (m[0].Value.Float64() - gc0) / float64(m[1].Value.Uint64()-cycles0)
	return time.Duration(perCycle * float64(time.Second)), m[2].Value.Uint64()
}

// A tree on slabs adds nothing to a collection's work or to the heap goal, which the same entries
// as Go objects multiply: the bar collectUnderGarbage reads under load, held here without load.
func TestATreeOnSlabsCostsCollectionNothing(t *testing.T) {
	const n = 500_000
	spreadTree(t, 1, nil)
	// A shared runner's stall inflates a measure and never shrinks one, so each round measures with
	// and without the tree back to back and the test keeps the least of each.
	oneCPU, cpu := time.Duration(1<<63-1), time.Duration(1<<63-1)
	oneGoal, goal := uint64(1<<64-1), uint64(0)
	for range 5 {
		c, g := collectionCost()
		oneCPU, oneGoal = min(oneCPU, c), min(oneGoal, g)
		tr := spreadTree(t, n, nil)
		c, g = collectionCost()
		tr.Close()
		cpu, goal = min(cpu, c), max(goal, g)
	}
	m := newPointerful(n)
	controlCPU, _ := collectionCost()
	runtime.KeepAlive(m)
	floor := 2*oneCPU + time.Millisecond
	// A loaded runner inflates even the least of five rounds, so the tree may also cost a tenth of the
	// pointerful control, which is still tens of times under what its entries as Go objects cost.
	bound := max(floor, controlCPU/10)
	t.Logf("CPU per collection: one entry %v, %d on slabs %v, pointerful %v; heap goal %d and %d MiB",
		oneCPU, n, cpu, controlCPU, oneGoal>>20, goal>>20)
	if cpu > bound || goal > oneGoal+8<<20 {
		t.Fatalf("a tree of %d entries on slabs costs %v a collection and a %d MiB heap goal; one entry, %v and %d MiB",
			n, cpu, goal>>20, oneCPU, oneGoal>>20)
	}
	if controlCPU <= 10*floor {
		t.Fatalf("the pointerful control costs %v a collection, within ten times the %v floor: the measure cannot tell", controlCPU, floor)
	}
}

// BenchmarkCollectionUnderGarbage looks up keys beside a goroutine making 256 MB/s of short-lived
// request garbage, with GOMEMLIMIT 512 MiB above the live heap, as the daemon sets it: in a tree on
// slabs of one entry and of -lsm.entries, in a tree of -lsm.entries with its pages on the Go heap,
// and, as the control that shows what a failure looks like, in a pointerful map of -lsm.entries.
// From runtime/metrics over each run, gc-cpu-% is collection's share of the process's CPU, as the
// Go memtable spike counted it, gc-cycles the collections, gc-cpu-ms/cycle the CPU each took, and
// heap-goal-MiB the heap goal at the end, which pages on the Go heap raise and slabs do not. The bar
// is gc-cpu-ms/cycle and heap-goal-MiB on slabs no more than the one-entry tree's, within noise.
func BenchmarkCollectionUnderGarbage(b *testing.B) {
	n := *benchEntries
	b.Run("entries=1", func(b *testing.B) { collectUnderGarbage(b, 1, spreadTree(b, 1, nil).has) })
	b.Run(fmt.Sprintf("entries=%d", n), func(b *testing.B) { collectUnderGarbage(b, n, spreadTree(b, n, nil).has) })
	b.Run(fmt.Sprintf("entries=%d/pages=heap", n), func(b *testing.B) {
		collectUnderGarbage(b, n, spreadTree(b, n, goHeap{}).has)
	})
	b.Run(fmt.Sprintf("entries=%d/control=pointerful", n), func(b *testing.B) {
		collectUnderGarbage(b, n, newPointerful(n).has)
	})
}

func collectUnderGarbage(b *testing.B, entries int, has func(uint64) bool) {
	runtime.GC()
	m := []metrics.Sample{{Name: "/cpu/classes/gc/total:cpu-seconds"}, {Name: "/cpu/classes/total:cpu-seconds"},
		{Name: "/gc/cycles/total:gc-cycles"}, {Name: "/memory/classes/heap/objects:bytes"}, {Name: "/gc/heap/goal:bytes"}}
	metrics.Read(m)
	defer debug.SetMemoryLimit(debug.SetMemoryLimit(int64(m[3].Value.Uint64()) + 512<<20))
	gc0, total0, cycles0 := m[0].Value.Float64(), m[1].Value.Float64(), m[2].Value.Uint64()
	var stop atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		g := rand.New(rand.NewPCG(6, 6))
		ring := make([][]byte, 4096)
		tick := time.NewTicker(time.Millisecond)
		defer tick.Stop()
		for i := 0; !stop.Load(); {
			<-tick.C
			for n := 0; n < 256<<10; i++ {
				ring[i%len(ring)] = make([]byte, 256+g.IntN(3841))
				n += len(ring[i%len(ring)])
			}
		}
	})
	var i uint64
	for b.Loop() {
		if !has(i % uint64(entries)) {
			b.Fatal("missing key")
		}
		i += 7919
	}
	stop.Store(true)
	wg.Wait()
	metrics.Read(m)
	gc, cycles := m[0].Value.Float64()-gc0, float64(m[2].Value.Uint64()-cycles0)
	b.ReportMetric(100*gc/(m[1].Value.Float64()-total0), "gc-cpu-%")
	b.ReportMetric(cycles, "gc-cycles")
	b.ReportMetric(1000*gc/cycles, "gc-cpu-ms/cycle")
	b.ReportMetric(float64(m[4].Value.Uint64())/(1<<20), "heap-goal-MiB")
}

// BenchmarkGrowingRangeRemoval puts a key above a fixed start, removes every key from the start up
// to it and puts the start again, as the chunk index trims a session's resend entries on each
// write: a removal steps over the fragment the ones before it left, so its cost does not grow with
// them.
func BenchmarkGrowingRangeRemoval(b *testing.B) {
	for _, before := range []int{0, 100_000} {
		b.Run(fmt.Sprintf("before=%d", before), func(b *testing.B) {
			tr, err := New(Config{MaxPiece: 1 << 20})
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(tr.Close)
			lo := []byte("w")
			k := []byte("w")
			i := uint64(0)
			op := func() {
				i++
				k = binary.BigEndian.AppendUint64(k[:1], i)
				if tr.Put(k, lo) != nil || tr.DeleteRange(lo, k) != nil || tr.Put(lo, lo) != nil {
					b.Fatal("write failed")
				}
			}
			for range before {
				op()
			}
			b.ReportAllocs()
			for b.Loop() {
				op()
			}
		})
	}
}

// BenchmarkSchedulerNextWhenNoneIsDue is the check a disk's loop makes after every event for a
// merge step to hand out, over trees holding runs but none due: it must not allocate.
func BenchmarkSchedulerNextWhenNoneIsDue(b *testing.B) {
	s, err := NewScheduler(SchedulerConfig{})
	if err != nil {
		b.Fatal(err)
	}
	f := newFakeLog()
	for i := range 3 {
		tr := newTree(b, 1<<20)
		for run := range compactTrigger - 1 {
			put(b, tr, nil, fmt.Sprintf("t%d-r%d", i, run), "v")
			f.checkpoint(b, tr, nil)
		}
		s.Add(tr)
	}
	b.ReportAllocs()
	for b.Loop() {
		if s.Next() != nil {
			b.Fatal("a merge was due")
		}
	}
	if n := testing.AllocsPerRun(100, func() { s.Next() }); n != 0 {
		b.Errorf("Next allocates %v times when no merge is due", n)
	}
}
