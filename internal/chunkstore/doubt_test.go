package chunkstore

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

type doubtCase struct {
	first      bool // the rotted write is the chunk's first: no earlier version on the member
	header     bool // rot the record's header block instead of its chunk block
	crashTwice bool // crash the member again once its store serves, before the decision
}

// doubtRun is lastRecordGoesBad with variants. Returns an error if the acknowledged v is rolled back.
func doubtRun(t *testing.T, dc doubtCase) error {
	geo, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		t.Fatal(err)
	}
	r := seededSoleRunOn(t, 1, 2, 3, sim.DefaultSettings(), geo, nil)
	c := r.c
	a := chunkIn(pg0, 1, 0)
	if !dc.first {
		c.until(c.write(pg0, a, 0, bytes.Repeat([]byte{0xaa}, core.BlockSize)))
		c.settle()
	}
	ms := r.members()
	p, s := ms[0].Disk, ms[1].Disk
	ns := c.node(s)
	id := c.write(pg0, a, 0, bytes.Repeat([]byte{0xcc}, core.BlockSize))
	if rp, ok := r.answered(id, 10_000_000); !ok || rp.Status != StatusOK {
		t.Fatalf("v answered %+v %v", rp, ok)
	}
	v := c.newest(c.node(p), a)
	if dc.header {
		e, _ := c.reps[ns].Store().Index().Lookup(testPool, a, 0)
		c.s.Node(uint32(ns)).Disk(0).StickyBad(e.Header, e.Header, sim.DamageRead)
	} else {
		c.rotAt(ns, a, 0, sim.DamageRead)
	}
	c.s.Crash(uint32(ns), func(int, int, core.LBA) bool { return false })
	c.s.Restart(uint32(ns))
	if dc.crashTwice {
		for i := 0; c.reps[ns].Store().phase != serving; i++ {
			if i > 1_000_000 {
				t.Fatal("the store never served")
			}
			c.step()
		}
		if len(c.reps[ns].Store().doubt) == 0 {
			t.Fatal("no doubt left to forget at the second crash")
		}
		c.s.Crash(uint32(ns), func(int, int, core.LBA) bool { return false })
		c.s.Restart(uint32(ns))
	}
	r.tick(30_000_000)
	if got := c.newest(c.node(p), a); got < v {
		return fmt.Errorf("the primary rolled acknowledged v (%d) back to %d", v, got)
	}
	if rp, data := r.read(a); rp.Status == StatusOK && data[0] != 0xcc {
		return fmt.Errorf("acknowledged v reads as % x... (status %d)", data[:4], rp.Status)
	}
	return nil
}

// A rotted first write of a chunk: the member's index names no chunk, so its report must add one.
func TestAVersionInDoubtOnAChunksFirstWriteIsKept(t *testing.T) {
	if err := doubtRun(t, doubtCase{first: true}); err != nil {
		t.Fatal(err)
	}
}

// A second crash before the PG's decision must not forget the doubt (unticked item).
func TestAVersionInDoubtSurvivesASecondCrash(t *testing.T) {
	if err := doubtRun(t, doubtCase{crashTwice: true}); err != nil {
		t.Fatal(err)
	}
}

// Regression (seed 1375 of the rot run): a restart puts an acknowledged write in doubt and erases its
// record's header; a second restart before the PG decides sees a blank there and drops the record's
// unreadable block behind it, forgetting the version.
func TestAVersionInDoubtSurvivesASecondRestartAmongFaults(t *testing.T) {
	t.Parallel()
	if err := runRot(t, 1375, false); err != nil {
		t.Fatal(err)
	}
}
