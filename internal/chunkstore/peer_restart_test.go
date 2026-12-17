package chunkstore

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// rep3, min_live 2: X and Y are acknowledged on every member, then Y's record on the primary rots. Z reaches the two other
// members alone, as the primary's own write of it fails and the primary crashes: it holds X whole and Y in doubt. The
// members answer its peering with Z whole; then those in crash restart, their replay gating Z again, before the decision,
// which keeps Z on answers from before the restarts. Whichever members restarted and whichever one disk is lost after, X
// and Y read back, every member serves one answer for Z, and it never changes.
func TestADecisionOnAnswersFromBeforeARestartKeepsAcknowledgedWrites(t *testing.T) {
	t.Parallel()
	for _, crash := range [][]int{{1}, {2}, {1, 2}} {
		for seed := uint64(1); seed <= 2; seed++ {
			for lose := -1; lose < 3; lose++ {
				t.Run(fmt.Sprintf("%v-%d-%d", crash, seed, lose), func(t *testing.T) { decidedThenRestarted(t, seed, crash, lose) })
			}
		}
	}
}

func decidedThenRestarted(t *testing.T, seed uint64, crash []int, lose int) {
	r := seededSoleRun(t, seed, 3, 3)
	c := r.c
	watchEpochs(c, &r.a.rec)
	ch := chunkIn(pg0, 1, 0)
	block := func(b byte) []byte { return bytes.Repeat([]byte{b}, core.BlockSize) }
	c.until(c.write(pg0, ch, 0, block(0x11)))
	c.settle()
	c.until(c.write(pg0, ch, core.BlockSize, block(0x22)))
	c.settle()
	ms := r.members()
	n := []int{c.node(ms[0].Disk), c.node(ms[1].Disk), c.node(ms[2].Disk)}
	y := c.newest(n[0], ch)
	c.rotAt(n[0], ch, 1, sim.DamageRead)
	c.s.Node(uint32(n[0])).Disk(0).Inject(sim.Fault{Effect: sim.FailIO, When: sim.Once(sim.OnKind(core.ActDiskWrite))})
	zid := c.write(pg0, ch, 2*core.BlockSize, block(0x33))
	for c.listed(n[1], ch).Whole == y || c.listed(n[2], ch).Whole == y {
		if !c.step() {
			t.Fatal("the members never held Z")
		}
	}
	z := c.listed(n[1], ch).Whole
	c.s.Crash(uint32(n[0]), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(n[0]))
	answered := func(i int) bool {
		l := c.reps[n[0]].lead(pg0)
		return l >= 0 && c.reps[n[0]].leads[l].peer != nil &&
			slices.ContainsFunc(c.reps[n[0]].leads[l].peer.replies, func(p peerReply) bool { return p.disk == ms[i].Disk })
	}
	end := c.s.Time() + 30_000_000
	for pub := c.s.Time(); !answered(1) || !answered(2); {
		if c.s.Time() >= pub {
			r.publish()
			pub = c.s.Time() + 1_000_000
		}
		if !c.step() || c.s.Time() > end {
			t.Fatal("the members never both answered peering")
		}
	}
	l := c.reps[n[0]].lead(pg0)
	if c.reps[n[0]].leads[l].peer.decided {
		t.Fatal("the primary decided before a member could restart")
	}
	iv := c.reps[n[0]].leads[l].interval
	for _, i := range crash {
		c.s.Crash(uint32(n[i]), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(n[i]))
	}
	var kept uint64
	for kept == 0 && c.s.Time() < end {
		if !c.step() {
			c.runFor(1000)
		}
		if i := c.reps[n[0]].lead(pg0); i >= 0 && c.reps[n[0]].leads[i].interval == iv && c.reps[n[0]].leads[i].peer != nil && c.reps[n[0]].leads[i].peer.decided {
			for _, k := range c.reps[n[0]].leads[i].peer.kept {
				if k.chunk == ch {
					kept = k.kept
				}
			}
		}
	}
	if kept != z {
		t.Fatalf("interval %d kept %#x, want Z %#x (Y %#x)", iv, kept, z, y)
	}
	zr, zok := c.cl.replies[zid]
	r.tick(30_000_000)
	read := func(when string) byte {
		rp, data := r.readLen(ch, 3*core.BlockSize)
		if rp.Status != StatusOK || len(data) != 3*core.BlockSize || data[0] != 0x11 || data[core.BlockSize] != 0x22 {
			t.Fatalf("%s: read %+v, %d bytes: an acknowledged write is lost", when, rp, len(data))
		}
		return data[2*core.BlockSize]
	}
	was := read("after the decision")
	if lose >= 0 {
		r.lose(ms[lose].Disk)
		r.tick(30_000_000)
		if now := read("after a disk loss"); now != was {
			t.Fatalf("Z read %#x, then %#x", was, now)
		}
		r.back(ms[lose].Disk)
		r.tick(30_000_000)
		if now := read("after its return"); now != was {
			t.Fatalf("Z read %#x, then %#x", was, now)
		}
	}
	if c.found != nil {
		t.Fatal(c.found)
	}
	t.Logf("kept Z %#x, block reads %#x, Z answered %v %+v", z, was, zok, zr)
}
