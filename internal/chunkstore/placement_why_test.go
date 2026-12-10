package chunkstore

import (
	"slices"
	"strings"
	"testing"
)

// Stalls names each disk outside its margin and why each other disk takes no move with it: in
// #9 the placement property stalled outside the margins, and its message gave only each disk's
// load and target, so finding the refused moves took a debugger. One scratch answers each call,
// the same answer while it reads the same, and a later answer leaves an earlier one as it was.
func TestStallsSayWhyEachMoveIsRefused(t *testing.T) {
	in := &PoolInputs{ID: 1, Pool: rep(3, 8)}
	for i, node := range []uint32{0, 1, 2, 2} {
		in.Disks = append(in.Disks, Disk{ID: uint32(i), Node: node, Blocks: tb(1)})
	}
	pt := &PoolTable{ID: 1, Replicas: 3, MinLive: 1}
	for range 8 {
		pt.PGs = append(pt.PGs, PGEntry{Members: []Member{{Disk: 0}, {Disk: 1}, {Disk: 2}}, Interval: 1, Activated: 1, Recovered: true})
	}
	want := []string{
		"disk 2 holds 8 members, target 4.0 ± 1.0; to disks 0, 1: already on the destination for 8 PGs; to disk 3: movable for 8 PGs",
		"disk 3 holds 0 members, target 4.0 ± 1.0; from disks 0, 1: failure domain full for 8 PGs; from disk 2: movable for 8 PGs",
	}
	s := new(StallScratch)
	first := s.Stalls(pt, in, 0)
	if !slices.Equal(first, want) || &s.Stalls(pt, in, 0)[0] != &first[0] {
		t.Fatalf("stalls\n%q\nwant\n%q, the same answer again", first, want)
	}
	firstWant := want
	for i := range pt.PGs {
		pt.PGs[i].Pinned = i < 6
	}
	in.Disks[3].Mark = MarkDown
	want = []string{
		"disk 2 holds 8 members, target 4.0 ± 1.0; to disks 0, 1: pinned for 6 PGs, already on the destination for 2 PGs; to disk 3: destination down",
		"disk 3 holds 0 members, target 4.0 ± 1.0; from disks 0, 1, 2: destination down",
	}
	if got := s.Stalls(pt, in, 0); !slices.Equal(got, want) {
		t.Fatalf("with disk 3 down, stalls\n%q\nwant\n%q", got, want)
	}
	in.Disks[3].Mark = MarkUp
	if got := s.Stalls(pt, in, 0); len(got) != 2 || got[1] != "disk 3 holds 0 members, target 4.0 ± 1.0; from disks 0, 1: pinned for 6 PGs, failure domain full for 2 PGs; from disk 2: pinned for 6 PGs, movable for 2 PGs" {
		t.Fatalf("with six PGs pinned, stalls\n%q", got)
	}
	in.Pool.DiskClass = "hdd"
	for i := range in.Disks {
		in.Disks[i].Class = "hdd"
	}
	in.Disks[2].Class, in.Disks[2].Drain = "ssd", true
	if got := s.Stalls(pt, in, 0); len(got) == 0 || !strings.HasPrefix(got[0], `disk 2 holds 8 members, target 0.0 ± 1.0, draining as its class "ssd" is not the pool's "hdd";`) {
		t.Fatalf("with disk 2 of class ssd in a pool of class hdd, stalls\n%q", got)
	}
	if !slices.Equal(first, firstWant) {
		t.Fatalf("a later call changed the first answer to\n%q", first)
	}
}
