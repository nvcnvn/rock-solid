package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// admin runs the operator's command line with args against the voter p, and returns its exit
// code and what it printed.
func admin(p *ctl, args ...string) (int, string) {
	var out bytes.Buffer
	args = append(args, "-ctl", fmt.Sprintf("1=127.0.0.1:%d", p.Port), "-group", fmt.Sprint(ctlGroup), "-timeout", "20s", "-yes")
	code := runAdmin(args, strings.NewReader(""), &out, &out)
	return code, out.String()
}

// diskOf is the ID of the disk the record holds for the device at path, 0 for none.
func diskOf(c *meta.Control, path string) uint32 {
	for _, d := range c.Disks() {
		if d.Device == deviceID(path) && !d.Gone {
			return d.ID
		}
	}
	return 0
}

// members are the disks every PG of pool 1 names, leaving ones marked.
func members(c *meta.Control) []chunkstore.Member {
	var ms []chunkstore.Member
	for _, pt := range c.Table().Pools {
		for _, e := range pt.PGs {
			ms = append(ms, e.Members...)
		}
	}
	return ms
}

// The operator's command line over TCP against a single-voter control plane with two storage
// node processes: the first data group gets a voter on each node, both reporting they hold
// metadata, and the control-plane group's entry keeps its own voter; a pool created from it places its PGs on the disks the nodes reported; a PG pinned from it is pinned in the table and unpinned again; a disk holding
// members, drained, is refused removal until balance has moved them off, then removed; a
// declaration for an up disk prints the leader's refusal; the device with no valid superblock is
// printed failed, with its path and reason from its node's facts; and once node 3 is killed and its disks' PGs refill, keeping them as leaving
// members, its disks declared lost end every one of those members.
func TestTheOperatorsCommandLineOverTCP(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	p := runCtl(t, dir)
	a, b, bad := filepath.Join(dir, "adm-dev-a"), filepath.Join(dir, "adm-dev-b"), filepath.Join(dir, "adm-dev-bad")
	c3, d3, e := filepath.Join(dir, "adm-dev-c"), filepath.Join(dir, "adm-dev-d"), filepath.Join(dir, "adm-dev-e")
	for _, path := range []string{a, b, c3, d3, e} {
		device(t, path, false)
	}
	device(t, bad, true)
	base := freeBase(t, 9)
	ctlFlag := fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", p.Port, ctlGroup)
	var out2, out3 output
	startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -admin 127.0.0.1:%d -peers 3=127.0.0.1:%d -device %s -device %s -device %s -device %s", ctlFlag, base, base+8, base+5, a, b, bad, e), &out2)
	node3 := startNode(t, fmt.Sprintf("-node 3 %s -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -device %s -device %s", ctlFlag, base+5, base, c3, d3), &out3)
	disksUp(t, []*ctl{p}, map[uint32]int{2: 3, 3: 2}, func() string { return "node 2 said:\n" + out2.String() + "\nnode 3 said:\n" + out3.String() })

	voters := func() [][]uint32 {
		return onLeader(t, p, func(_ *core.Context, c *meta.Control) [][]uint32 {
			var ns [][]uint32
			for _, g := range c.ShardMap().Groups {
				var on []uint32
				for _, v := range g.Voters {
					on = append(on, v.Node)
				}
				ns = append(ns, slices.Sorted(slices.Values(on)))
			}
			return ns
		})
	}
	if vs, ok := moving(func() (string, bool) {
		vs := voters()
		return fmt.Sprint(vs), len(vs) == 2 && slices.Equal(vs[0], []uint32{1}) && slices.Equal(vs[1], []uint32{2, 3})
	}); !ok {
		t.Fatalf("the groups' voters are on nodes %s, not the control plane's on its voter and the data group's on 2 and 3", vs)
	}

	if code, said := admin(p, "pool", "1", "-replicas", "2", "-min-live", "2", "-failure-domain", "disk", "-pg-count", "16"); code != 0 || !strings.Contains(said, "pool 1 set") {
		t.Fatalf("the pool command exited %d: %s", code, said)
	}
	var reported []uint32
	var placed [][]chunkstore.Member
	holds := func(id uint32) bool {
		return slices.ContainsFunc(placed, func(ms []chunkstore.Member) bool {
			return slices.ContainsFunc(ms, func(m chunkstore.Member) bool { return m.Disk == id })
		})
	}
	// A disk whose I/O stalled as the pool committed takes members in a later table, once it is up again.
	if on, ok := moving(func() (string, bool) {
		placed = onLeader(t, p, func(_ *core.Context, c *meta.Control) (ms [][]chunkstore.Member) {
			reported = append(upDisks(c, 2), upDisks(c, 3)...)
			if len(c.Table().Pools) == 1 {
				for _, e := range c.Table().Pools[0].PGs {
					ms = append(ms, slices.Clone(e.Members))
				}
			}
			return ms
		})
		empty := slices.ContainsFunc(reported, func(id uint32) bool { return !holds(id) })
		return fmt.Sprint(voterState(p), placed), len(reported) == 5 && !empty && len(placed) == 16 && !slices.ContainsFunc(placed, func(m []chunkstore.Member) bool {
			return len(m) != 2 || !slices.Contains(reported, m[0].Disk) || !slices.Contains(reported, m[1].Disk)
		})
	}); !ok {
		t.Fatalf("pool 1's PGs are placed on %s, the disks reported being %v", on, reported)
	}

	for _, pin := range []string{"pin", "unpin"} {
		// The leader refuses an edit that a balance move's commit overtook, and the operator repeats it.
		if said, ok := moving(func() (string, bool) {
			code, said := admin(p, "pg", pin, "1", "0")
			return said, code == 0 && strings.Contains(said, "PG 1.0 "+pin+"ned")
		}); !ok {
			t.Fatalf("pg %s: %s", pin, said)
		}
		if got := onLeader(t, p, func(_ *core.Context, c *meta.Control) bool { return c.Table().Pools[0].PGs[0].Pinned }); got != (pin == "pin") {
			t.Fatalf("PG 1.0 pinned %v after pg %s", got, pin)
		}
	}

	drained := onLeader(t, p, func(_ *core.Context, c *meta.Control) uint32 { return diskOf(c, e) })
	if !holds(drained) {
		t.Fatalf("disk %d holds no member to drain", drained)
	}
	// A leader that took over refuses a drain until its nodes reported the disks' sizes, and one
	// whose other disks stalled until they are up again, and the operator repeats it.
	if said, _ := moving(func() (string, bool) {
		code, said := admin(p, "disk", "drain", fmt.Sprint(drained))
		down := onLeader(t, p, func(_ *core.Context, c *meta.Control) bool {
			return slices.ContainsFunc(c.Disks(), func(d meta.DiskEntry) bool {
				m, _ := c.Detector().Mark(d.ID)
				return !d.Gone && m == chunkstore.MarkDown
			})
		})
		return said + "; " + voterState(p), code == 0 || !down && !strings.Contains(said, meta.ErrSizeUnknown.Error())
	}); !strings.Contains(said, fmt.Sprintf("disk %d draining", drained)) {
		t.Fatalf("disk drain %d: %s; disks %+v", drained, said, onLeader(t, p, func(_ *core.Context, c *meta.Control) []chunkstore.Disk {
			return c.AppendDisks(nil)
		}))
	}
	if code, said := admin(p, "disk", "remove", fmt.Sprint(drained)); code != 1 || !strings.Contains(said, "PGs still name it") {
		t.Fatalf("a removal of disk %d still holding members exited %d: %s", drained, code, said)
	}
	start := time.Now()
	if said, ok := moving(func() (string, bool) {
		code, said := admin(p, "disk", "remove", fmt.Sprint(drained))
		ms := onLeader(t, p, func(_ *core.Context, c *meta.Control) []chunkstore.Member { return members(c) })
		return fmt.Sprintf("%s; members %+v", said, ms), code == 0 && strings.Contains(said, fmt.Sprintf("disk %d removed", drained))
	}); !ok {
		t.Fatalf("disk %d never emptied: %s", drained, said)
	}
	t.Logf("disk %d drained and removed in %v", drained, time.Since(start))

	disksUp(t, []*ctl{p}, map[uint32]int{2: 2, 3: 2}, out2.String)
	upA := onLeader(t, p, func(_ *core.Context, c *meta.Control) uint32 { return diskOf(c, a) })
	if code, said := admin(p, "disk", "lost", fmt.Sprint(upA)); code != 1 || !strings.Contains(said, "refused") || !strings.Contains(said, chunkstore.ErrLostRefused.Error()) {
		t.Fatalf("a declaration for up disk %d exited %d: %s", upA, code, said)
	}
	nodes := fmt.Sprintf("127.0.0.1:%d", base+8)
	// A new leader lists a failed device once its node has reported it again.
	if said, ok := moving(func() (string, bool) {
		code, said := admin(p, "disk", "failed", "-nodes", nodes)
		return said, code == 0 && strings.Contains(said, "node-2: device "+bad+" failed: ") && !strings.Contains(said, "not read")
	}); !ok {
		t.Fatalf("the failed devices command: %s", said)
	}
	if code, said := admin(p, "disk", "failed", "-nodes", nodes, "-o", "json"); code != 0 || !strings.Contains(said, fmt.Sprintf(`"path": %q`, bad)) || !strings.Contains(said, `"state": "failed"`) {
		t.Fatalf("the failed devices command's JSON exited %d: %s", code, said)
	} else {
		t.Logf("disk failed -o json:\n%s", said)
	}

	dead := onLeader(t, p, func(_ *core.Context, c *meta.Control) []uint32 { return []uint32{diskOf(c, c3), diskOf(c, d3)} })
	onDead := func(m chunkstore.Member) bool { return slices.Contains(dead, m.Disk) }
	if err := node3.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	// A balance move may have made a member of these disks a leaving one before the kill, while they are still up; a refill does once they
	// are marked down, and the declaration is refused until every PG has them so.
	kept := false
	if !within(150*time.Second, func() bool {
		ms := onLeader(t, p, func(_ *core.Context, c *meta.Control) []chunkstore.Member { return members(c) })
		refilled := func(m chunkstore.Member) bool { return m.Leaving && m.Mark == chunkstore.MarkDown }
		kept = kept || slices.ContainsFunc(ms, func(m chunkstore.Member) bool { return onDead(m) && refilled(m) })
		return kept && !slices.ContainsFunc(ms, func(m chunkstore.Member) bool { return onDead(m) && !refilled(m) })
	}) {
		t.Fatalf("no PG refilled the dead disks %v and kept one as a leaving member, or some did not refill; members %+v", dead, onLeader(t, p, func(_ *core.Context, c *meta.Control) []chunkstore.Member { return members(c) }))
	}
	for _, id := range dead {
		if code, said := admin(p, "disk", "lost", fmt.Sprint(id)); code != 0 || !strings.Contains(said, fmt.Sprintf("disk %d declared lost", id)) {
			t.Fatalf("the declaration of disk %d exited %d: %s", id, code, said)
		}
	}
	left := func() []chunkstore.Member {
		return onLeader(t, p, func(_ *core.Context, c *meta.Control) []chunkstore.Member {
			return slices.DeleteFunc(members(c), func(m chunkstore.Member) bool { return !onDead(m) })
		})
	}
	if ms, ok := moving(func() (string, bool) { ms := left(); return fmt.Sprint(ms), len(ms) == 0 }); !ok {
		t.Fatalf("PGs still name the lost disks %v: %s", dead, ms)
	}
}
