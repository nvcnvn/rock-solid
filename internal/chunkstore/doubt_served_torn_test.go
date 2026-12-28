package chunkstore

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// recordOf is the block of the newest record on disk d with an entry of kind k of the chunk at version v, and the kinds it holds.
func (c unfoundRig) recordOf(d uint32, k disklog.EntryKind, v uint64) (at core.LBA, kinds []disklog.EntryKind) {
	c.t.Helper()
	disk, seg := c.s.Node(d-1).Disk(0), uint64(c.reps[d-1].Store().log.Superblock().SegmentBlocks)
	var lsn uint64
	for lba := core.LBA(0); uint64(lba) < disk.Blocks(); lba++ {
		b := disk.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		place := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		left := seg - uint64(lba)%seg
		h, err := disklog.DecodeHeader(disk.Read(lba, min(16, left)), place, uint32(left), nil)
		if err == nil && h.Record.LSN > lsn && slices.ContainsFunc(h.Entries, func(e disklog.Entry) bool { return e.Kind == k && e.Chunk == c.ch && e.Version == v }) {
			at, lsn, kinds = lba, h.Record.LSN, kinds[:0]
			for i := range h.Entries {
				kinds = append(kinds, h.Entries[i].Kind)
			}
		}
	}
	if at == 0 {
		c.t.Fatalf("disk %d logged no such record", d)
	}
	return at, kinds
}

// loseSector restarts disk 1 with the first sector of the header at block at gone, which its replay rebuilds.
func (c unfoundRig) loseSector(at core.LBA) {
	c.t.Helper()
	b := c.s.Node(0).Disk(0).Read(at, 1)
	clear(b[:sim.SectorSize])
	c.s.Node(0).Disk(0).Put(at, b)
	c.restart(1)
}

// refused has a client read the chunk and send W, request req, again: neither is answered OK in this interval.
func (c unfoundRig) refused(req core.RequestID, data []byte) {
	c.t.Helper()
	c.reads("in the interval that said W was never served", StatusRefused, 0)
	delete(c.cl.replies, req)
	c.update(c.pgFields(pg0), c.ch, 0, data, core.ChunkSize, func(u *Update) { u.ID = req })
	c.runFor(3 * RetryAfter)
	if rp, ok := c.cl.replies[req]; ok && rp.Status == StatusOK {
		c.t.Fatalf("W, sent again in the interval that said it was never served, is answered %+v", rp)
	}
}

// W reaches disks 1 and 3, not 2, and no client hears OK. Power goes before all of W's record is on disk 1. Alone in interval 3, disk 1 says
// that W was never served, then takes a copy from disk 3, which the PG left. It serves W, and answers it OK, only in the next interval, which it
// asks for. The record that ends the copy, a round of its own, loses a sector of its header, and disk 1 restarts, which drops the record
// without a word. In interval 3 that brings back a word still true: with disk 2 back and disk 3 gone, W goes. In interval 4 a later
// record vouches for it, and W stays. Served in interval 3 once every up member had it (servesRecopied), W is dropped after a client read it.
func TestAVersionServedFromACopyWhoseEndRottedIsNotDropped(t *testing.T) {
	t.Parallel()
	shapes := map[string]struct {
		depth int
		punch bool
	}{"a write, commit_depth 2": {2, false}, "a punch of the whole chunk, commit_depth 1": {1, true}}
	for name, tc := range shapes {
		for _, when := range []string{"in interval 3", "in interval 4", "planted"} {
			t.Run(name+", "+when, func(t *testing.T) {
				t.Parallel()
				tbl := rtable(1, 2)
				tbl.Pools[0].Replicas = 2
				tbl.Pools[0].PGs[0].Members = []Member{upAs(1), upAs(2), {Disk: 3, Leaving: true}}
				c := unfoundRig{rcluster: newRClusterWith(t, tbl, sim.New(1, sim.DefaultSettings()), func(cfg *Config) { cfg.Log.CommitDepth = tc.depth }), ch: chunkIn(pg0, 1, 0)}
				c.plant(func(p *replicaPlants) { p.servesRecopied = when == "planted" })
				c.acked(c.ch, 7)
				c.publish(c.next(func(t *Table) { t.Pools[0].MinLive = 1 }), true)
				c.interval(2, 0, upAs(1), upAs(2), Member{Disk: 3, Leaving: true})
				c.drop = func(n int, a *core.Action) bool {
					k := Kind(a.Msg.Body[1])
					return n == 0 && a.Kind == core.ActNetSend && a.Msg.Len >= headSize && (k == KindReplicaWrite || k == KindReplicaPunch) && a.Peer.Node == 1
				}
				w, kind, fill, data := MakeVersion(2, 1), disklog.EntryWrite, byte(8), bytes.Repeat([]byte{8}, core.BlockSize)
				var req core.RequestID
				if tc.punch {
					kind, fill, data = disklog.EntryPunch, 0, nil
					req = c.update(c.pgFields(pg0), c.ch, 0, nil, core.ChunkSize, nil)
				} else {
					req = c.write(pg0, c.ch, 0, data)
				}
				for i := 0; c.reps[0].Store().newestWhole(testPool, c.ch) != w || c.reps[2].Store().newestWhole(testPool, c.ch) != w; i++ {
					if i > 1_000_000 || !c.step() {
						t.Fatal("disks 1 and 3 never logged W")
					}
				}
				if _, ok := c.cl.replies[req]; ok {
					t.Fatal("W was answered")
				}
				at, _ := c.recordOf(1, kind, w)
				c.loseSector(at)
				c.drop = nil
				c.s.Partition(0, 1, false)
				heldReplyTable(c.rcluster, 3, false, upAs(1), downAs(2))
				marked := false
				for i := 0; c.listed(0, c.ch).Whole != w || c.listed(0, c.ch).ListedIn != 0; i++ {
					marked = marked || c.unserved(1)
					if i > 3_000_000 || !c.step() {
						t.Fatalf("the copy never lands on disk 1: %+v", c.listed(0, c.ch))
					}
				}
				if !marked {
					t.Fatal("disk 1 never said that W was not served: the test shows nothing")
				}
				want := byte(7)
				switch when {
				case "planted":
					c.reads("planted: with a copy from disk 3", StatusOK, fill)
				case "in interval 3":
					c.refused(req, data)
				default:
					c.refused(req, data)
					if l := &c.reps[0].leads[c.reps[0].lead(pg0)]; !l.asked {
						t.Fatal("disk 1 never asks for the interval that serves W")
					}
					heldReplyTable(c.rcluster, 4, false, upAs(1), downAs(2))
					c.untilActive()
					want = fill
					c.reads("in interval 4", StatusOK, fill)
				}
				at, kinds := c.recordOf(1, disklog.EntryRecovered, w)
				c.s.Partition(0, 2, false)
				c.s.Partition(1, 2, false)
				c.loseSector(at)
				if again := c.unserved(1); again != (want == 7) {
					t.Fatalf("the end of disk 1's copy, a record of kinds %v, lost, disk 1 says that W was never served: %v", kinds, again)
				}
				c.s.Heal(0, 1)
				heldReplyTable(c.rcluster, 5, true, upAs(1), upAs(2))
				c.runFor(3 * RetryAfter)
				c.reads("with disk 2 back and disk 3 gone", StatusOK, want)
			})
		}
	}
}
