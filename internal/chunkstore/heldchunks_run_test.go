package chunkstore

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// errKillRead ends a run whose sweepKill read every chunk back.
var errKillRead = errors.New("every chunk was read after the kill")

// sweepKill kills every disk node while a deleted volume is swept, at once or up to 1.5 s apart, takes
// each store's HeldChunks as it recovers, before any peering, as `meta restore -disks` reads a stopped
// disk, and reads every chunk once the PGs serve again.
type sweepKill struct {
	rng    *core.Rand
	at     []core.Tick
	killed []bool
	back   core.Tick
	// held is what each disk's store knew, taken once it recovered; the sweep and the writers end there.
	held    [][]HeldChunk
	taken   []bool
	stopped bool
	reads   map[core.ChunkID]core.RequestID
	retry   core.Tick
	until   core.Tick
	// zeros and data count the written chunks that read zeros and that read data, and missed names
	// those of zeros that the disks' lists together neither call freed nor cannot tell of.
	zeros, data int
	missed      []string
}

func (l *sweepKill) tend(r *readRun, n *clientNode) {
	c, now := r.d.rcluster, r.d.s.Time()
	if l.at == nil {
		if r.sweep.started {
			l.draw(r, now)
		}
		return
	}
	all := true
	for k := range c.reps {
		if !l.killed[k] && now >= l.at[k] && c.s.Node(uint32(k)).Up() {
			c.s.CrashFor(uint32(k), max(l.back, now+1)-now)
			l.killed[k] = true
		}
		all = all && l.killed[k]
	}
	if !all {
		return
	}
	if !l.stopped {
		l.stopped = true
		for _, w := range n.ws {
			w.stop = min(w.stop, now)
		}
	}
	for k, rep := range c.reps {
		if !l.taken[k] && c.s.Node(uint32(k)).Up() && rep.Store().Serving() {
			l.held[k], l.taken[k] = rep.Store().HeldChunks(nil, testPool), true
			l.until = now + 90_000_000
		}
		all = all && l.taken[k]
	}
	if all && r.faulted < 0 && len(r.back) == 0 && now >= l.retry && c.found == nil {
		l.retry = now + 1_000_000
		if l.read(c) || now >= l.until {
			l.compare(r)
			c.found = errKillRead
		}
	}
}

func (l *sweepKill) draw(r *readRun, now core.Tick) {
	n := len(r.d.reps)
	first := now + core.Tick(l.rng.Below([]uint64{30_000, 200_000, 3_000_000}[l.rng.Below(3)]))
	apart := l.rng.Chance(1, 2)
	for range n {
		at := first
		if apart {
			at += core.Tick(l.rng.Below(1_500_000))
		}
		l.at = append(l.at, at)
	}
	l.killed, l.taken, l.held, l.reads = make([]bool, n), make([]bool, n), make([][]HeldChunk, n), map[core.ChunkID]core.RequestID{}
	l.back = first + 9_000_000
	r.next, r.sweep.crashed = 1<<60, true
}

// read reads each chunk of the run through its PG's primary, and reports that each read was answered OK.
func (l *sweepKill) read(c *rcluster) bool {
	all := true
	for pg := range uint32(4) {
		id := core.PGID{Pool: testPool, Index: pg}
		for i := range uint32(2) {
			ch := chunkIn(id, 4, i)
			if rp, ok := c.cl.replies[l.reads[ch]]; ok && rp.Status == StatusOK {
				continue
			}
			all = false
			if p := c.primary(id); p >= 0 {
				l.reads[ch] = c.read(id, ch, 0, 5*core.BlockSize, p)
			}
		}
	}
	return all
}

func (l *sweepKill) compare(r *readRun) {
	c := r.d.rcluster
	written := map[core.ChunkID]bool{}
	for cv := range r.acked {
		written[cv.chunk] = true
	}
	for ch, q := range l.reads {
		if rp, ok := c.cl.replies[q]; !ok || rp.Status != StatusOK || !written[ch] {
			continue
		}
		zero := true
		for _, b := range c.cl.data[q] {
			zero = zero && b == 0
		}
		if !zero {
			l.data++
			continue
		}
		l.zeros++
		var newest HeldChunk
		known, said := uint64(0), ""
		for k := range l.held {
			for _, h := range l.held[k] {
				if h.Chunk == ch {
					said += fmt.Sprintf("; disk %d holds %#x of %#x, freed %v", k+1, h.Version, h.Newest, h.Freed)
					known = max(known, h.Newest)
					if h.Version >= newest.Version {
						newest = h
					}
				}
			}
		}
		if !newest.Freed && known <= newest.Version {
			l.missed = append(l.missed, fmt.Sprintf("%v%s", ch, said))
		}
	}
}

func runSweepKill(t *testing.T, seed uint64, p plants) (*sweepKill, error) {
	l := &sweepKill{rng: core.NewRand(seed ^ 0x1005)}
	err := runReadRun(t, seed, true, true, &readPlant{inv: invVolumeSwept, set: func(r *readRun) {
		r.sweep = &volSweep{punched: map[core.RequestID]core.ChunkID{}, kill: l}
		r.d.storePlants = p
	}})
	if errors.Is(err, errKillRead) {
		err = nil
	}
	if len(l.missed) > 0 {
		err = fmt.Errorf("written chunks read zeros, and no disk's list names them: %q", l.missed)
	}
	return l, err
}

// Every storage node dies while a volume is being deleted. Of each chunk that reads zeros after that,
// some stopped disk said that it was freed, or that a newer version may have.
func TestEveryFreedChunkIsInAStoppedDisksList(t *testing.T) {
	t.Parallel()
	zeros, data := 0, 0
	shown := func() bool { return zeros > 0 && data > 0 }
	seeds.RunOn(t, killFirst, 20, 40, func(seed uint64) {
		l, err := runSweepKill(t, seed, plants{})
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		zeros, data = zeros+l.zeros, data+l.data
	}, shown)
	if seeds.Default() && !shown() {
		t.Fatalf("%d chunks read zeros and %d data: the runs prove nothing", zeros, data)
	}
}

// killFirst is a seed whose kill leaves a freed chunk known only from what replay holds back.
const killFirst = 6

// A list without the writes and punches that replay holds back for a decision misses freed chunks.
func TestAListOfMappedChunksAloneMissesFreedOnes(t *testing.T) {
	t.Parallel()
	budget := seeds.Budget{Seeds: plantBudget}
	if !seeds.Catch(t, &budget, killFirst, 40, func(seed uint64) (bool, error) {
		l, err := runSweepKill(t, seed, plants{heldMappedOnly: true})
		return len(l.missed) > 0, err
	}) {
		t.Fatal("no run caught it")
	}
}
