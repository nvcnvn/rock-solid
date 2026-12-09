package chunkstore

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// lateRepair writes block 2 twice and then hands the primary's store a repair's copy of the first
// version, as a fetch answered after the second write would: the block must keep the second's bytes.
func lateRepair(t *testing.T, set func(*plants)) (*rcluster, error) {
	c := newRCluster(t, rtable(1, 2))
	set(&c.storePlants)
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
	c.conformBegin()
	ch := chunkIn(pg0, 1, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	p := c.primary(pg0)
	c.rotAt(p, ch, 2, 0)
	if got := c.readNow(pg0, ch, 2*core.BlockSize, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{0xaa}, core.BlockSize)) {
		return c, fmt.Errorf("the read of the rotten block answered % x", got[:8])
	}
	c.settle()
	old, oldVer := c.storedAt(p, ch, 2), c.newest(p, ch)
	c.writeWhole(pg0, ch, 2, 1, 0xbb)
	c.call(p, func(ctx *core.Context, r *Replica, out *ReplicaOutput) {
		buf, _ := ctx.Pool.AllocZeroed(core.BlockSize)
		copy(ctx.Pool.Bytes(buf), bytes.Repeat([]byte{0xaa}, core.BlockSize))
		r.st.SupplyBase(ctx, BaseFetch{Pool: testPool, Chunk: ch, Block: 2, Version: oldVer, LBA: old}, buf, nil, &r.sout)
		r.drain(ctx, out)
	})
	c.settle()
	if got := c.diskBlock(p, ch, 2); !bytes.Equal(got, bytes.Repeat([]byte{0xbb}, core.BlockSize)) {
		return c, fmt.Errorf("the block holds % x... after a late repair", got[:8])
	}
	return c, nil
}

// otherVersionRepair has a member map a write the primary has yet to commit, its copy rot and
// the scrub fetch it from members holding the version before: it must not take their bytes, though
// its own stay bad until the write commits on every member and a later pass repairs them.
func otherVersionRepair(t *testing.T, set func(*plants)) error {
	c := newRClusterWith(t, rtable(4, 2), sim.New(1, sim.DefaultSettings()), scrubbing(10_000_000))
	set(&c.storePlants)
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 0, 1, 0xaa)
	p := c.primary(pg0)
	m, o := (p+1)%3, (p+2)%3
	c.s.Partition(uint32(p), uint32(o), false)
	w := c.write(pg0, ch, 0, bytes.Repeat([]byte{0xbb}, core.BlockSize))
	c.runFor(100_000)
	c.rotAt(m, ch, 0, 0)
	c.runFor(12_000_000)
	c.s.Heal(uint32(p), uint32(o))
	c.until(w)
	c.settle()
	if got := c.diskBlock(m, ch, 0); got[0] != 0xbb {
		return fmt.Errorf("the member's block holds another version's bytes, % x...", got[:8])
	}
	return nil
}

// rottenBase merges a partial write on a block whose copy at the primary rotted: every member
// must hold the write's bytes on the block's own.
func rottenBase(t *testing.T, set func(*plants)) error {
	c := newRCluster(t, rtable(4, 2))
	set(&c.storePlants)
	for _, r := range c.reps {
		r.Store().plant = c.storePlants
	}
	ch := chunkIn(pg0, 4, 0)
	c.writeWhole(pg0, ch, 2, 1, 0xaa)
	c.rotAt(c.primary(pg0), ch, 2, 0)
	w := c.write(pg0, ch, 2*core.BlockSize, []byte{1})
	c.settle()
	if rp := c.reply(w); rp.Status != StatusOK {
		return fmt.Errorf("the write answered %+v", rp)
	}
	for d := range 3 {
		if got := c.diskBlock(d, ch, 2); got[0] != 1 || got[100] != 0xaa {
			return fmt.Errorf("disk %d merged on % x", d+1, []byte{got[0], got[100]})
		}
	}
	return nil
}

// Each of read repair's plants breaks the check of the rule models/epoch plants it for, which
// holds without it.
func TestRepairPlantsBreakTheirChecks(t *testing.T) {
	t.Parallel()
	for _, p := range []struct {
		name string
		set  func(*plants)
		run  func(*testing.T, func(*plants)) error
	}{
		{"repairLate", func(p *plants) { p.repairLate = true }, func(t *testing.T, set func(*plants)) error { _, err := lateRepair(t, set); return err }},
		{"repairAnyVersion", func(p *plants) { p.repairAnyVersion = true }, otherVersionRepair},
		{"mergeOnRot", func(p *plants) { p.mergeOnRot = true }, rottenBase},
	} {
		if err := p.run(t, func(*plants) {}); err != nil {
			t.Fatalf("%s's run fails unplanted: %v", p.name, err)
		}
		if err := p.run(t, p.set); err == nil {
			t.Errorf("%s: the run passes planted", p.name)
		}
	}
}

// A bad block repaired at the primary's read, then a repair's copy of it landing after a newer
// write: the spec takes both repaired lines, the first a stutter, the second mapping nothing.
// Under CONFORM_PLANTS naming repairLate the run's trace, mapped over the newer version, is kept
// too, for the spec to reject at its second repaired line.
func TestConformScriptedRepair(t *testing.T) {
	t.Parallel()
	c, err := lateRepair(t, func(*plants) {})
	if err != nil {
		t.Fatal(err)
	}
	conformWrite(t, "scripted-repair", c)
	if !strings.Contains(" "+os.Getenv("CONFORM_PLANTS")+" ", " repairLate ") {
		return
	}
	c, err = lateRepair(t, func(p *plants) { p.repairLate = true })
	if err == nil {
		t.Fatal("the late repair kept the newer bytes under repairLate")
	}
	conformWrite(t, "scripted-repair-late", c)
}
