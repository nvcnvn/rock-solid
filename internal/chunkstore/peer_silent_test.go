package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A disk that is up and does not answer peering, for one PG or for all of its own, from the start or after its first pages, keeps
// no PG stopped that peers without that answer, though one primary leads them all; its own come back once it answers.
func TestAnUpDiskThatDoesNotAnswerStopsNoOtherPG(t *testing.T) {
	t.Parallel()
	const pgs, silent = 8, 3
	for _, tc := range []struct {
		name  string
		waits func(pg uint32) bool
		from  uint32
	}{
		{"for one PG", func(pg uint32) bool { return pg == 0 }, 0},
		{"for one PG, after its first page", func(pg uint32) bool { return pg == 0 }, 1},
		{"for all its PGs", func(pg uint32) bool { return pg%2 == 0 }, 0},
		{"for all its PGs, after their first pages", func(pg uint32) bool { return pg%2 == 0 }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tbl := rtable(pgs, 2)
			for i := range tbl.Pools[0].PGs {
				tbl.Pools[0].PGs[i].Members = []Member{{Disk: 1}, {Disk: 2}, {Disk: silent + uint32(i%2)}}
			}
			c := newRCluster(t, tbl)
			for i := range uint32(pgs * 10) {
				ch := core.ChunkID{Volume: 1, Inode: core.InodeID(i) + 1}
				c.until(c.write(core.PGID{Pool: testPool, Index: core.PGIndexOf(ch.Hash(), pgs)}, ch, 0, []byte{1}))
			}
			c.settle()
			dropped := map[uint32]bool{}
			c.drop = func(d int, a *core.Action) bool {
				var p Peering
				if a.Kind != core.ActNetSend || a.Msg.Len < headSize || Kind(a.Msg.Body[1]) != KindPeerReply {
					return false
				}
				var data []byte
				if a.Msg.Buf != core.NoBuf {
					data = c.s.Node(uint32(d)).Pool().Bytes(a.Msg.Buf)
				}
				if err := DecodePeering(append(a.Msg.Inline(), data...), 0, &p); err != nil {
					t.Fatal(err)
				}
				if p.Disk != silent || !tc.waits(p.PG.PG.Index) || p.Page < tc.from {
					return false
				}
				dropped[p.PG.PG.Index] = true
				return true
			}
			c.publish(c.next(func(t *Table) {
				for i := range uint32(pgs) {
					setInterval(t, core.PGID{Pool: testPool, Index: i}, 2)
				}
			}), false)
			active := func(when string, waiting bool) {
				t.Helper()
				for i := range uint32(pgs) {
					if got, want := c.pgActive(&c.table.Pools[0], int(i)), !waiting || !tc.waits(i); got != want {
						t.Errorf("%s: PG %d active %v, want %v", when, i, got, want)
					}
				}
			}
			c.runFor(8_000_000)
			active("8 s after, with disk 3 silent", true)
			c.runFor(52_000_000)
			active("a minute after, with disk 3 silent", true)
			for i := range uint32(pgs) {
				if tc.waits(i) != dropped[i] {
					t.Errorf("PG %d had an answer dropped: %v", i, dropped[i])
				}
			}
			c.drop = nil
			c.runFor(8_000_000)
			active("once disk 3 answers", false)
		})
	}
}
