package node

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// replace moves a new, empty file over file i, as a program that saves a file does.
func (r *purgeRun) replace(i int) error {
	fresh := fileIno(r.files + i)
	name := []byte(fmt.Sprintf("new%d", i))
	if err := r.commit("a new file", 1, func(a *meta.RoundShard) bool { _, ok := attrOf(a, 1, fresh); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
		return fs.Create(meta.RootInode, meta.RootInode, name, fresh, &meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1}, nil, 1)
	}); err != nil {
		return err
	}
	return r.commit("a rename", 1, func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, fileIno(i)); return !ok || at.Nlink == 0 }, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		return fs.Rename(&meta.Rename{SrcDir: meta.RootInode, DstDir: meta.RootInode, Src: name, Dst: fileName(i), Child: fresh, ChildMode: meta.ModeFile | 0o644, Over: fileIno(i), OverAttr: &at}, 2)
	})
}

// settleGap leaves file i as a failed direct write whose truncate the daemon kept from the other nodes does, bytes stored
// past a size nobody lowered, and then has them settled, as the next write past the gap does.
func (r *purgeRun) settleGap(i int) error {
	size := func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, fileIno(i)); return ok && at.Size == cutOf(i) }
	if err := r.commit("a size", 1, size, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		b := at
		b.Size = cutOf(i)
		if err := fs.SetAttr(fileIno(i), &at, &b, nil); err != nil {
			return err
		}
		b.AllocEnd = at.AllocEnd
		fs.Txn.Ops = []meta.Op{meta.Put(fsKey(1, meta.Key{Inode: fileIno(i), Tag: meta.InodeAttr}), meta.AppendAttr(nil, &b))}
		return nil
	}); err != nil {
		return err
	}
	asked, before := false, int64(0)
	return r.commit("a settle", 1, func(a *meta.RoundShard) bool {
		at, _ := attrOf(a, 1, fileIno(i))
		return asked && at.Ctime != before
	}, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		asked, before = true, at.Ctime
		return fs.Settle(fileIno(i), &at, 3)
	})
}

// Every way a file comes on the list, a file moved over it, a truncate, and the bytes of a failed direct write settled:
// one with a chunk on a dead node waits, the same change of a file with none there goes on, and a file moved over the
// settled one while that waits takes nothing off the list. All are freed once the node is back.
func TestEveryWayAFileIsCutWaitsForItsOwnChunksAlone(t *testing.T) {
	t.Parallel()
	r := newPurgeRunOf(t, 0, purgePlants{}, runDisk{replicas: 1})
	r.files = 40
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	dead := r.notLeader()
	on, off := r.awayFrom(dead)
	pick := func(files []int, waits bool) (even int, odd []int) {
		even = -1
		for _, i := range files {
			if r.waits(i, dead) != waits {
				continue
			}
			if r.unlinks(i) {
				even = i
			} else if meta.Chunks(cutOf(i)) <= 1 {
				odd = append(odd, i)
			}
		}
		if even < 0 || len(odd) < 2 {
			t.Fatalf("too few files among %v", files)
		}
		return even, odd[:2]
	}
	cut := func(even int, odd []int) {
		for _, err := range []error{r.replace(even), r.change(odd[0]), r.settleGap(odd[1])} {
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	stuckEven, stuckOdd := pick(on, true)
	even, odd := pick(off, false)
	stuck, others := append(stuckOdd, stuckEven), append(odd, even)
	const down = 60 * Interval
	r.s.CrashFor(dead, down)
	back := r.s.Time() + down
	cut(stuckEven, stuckOdd)
	cut(even, odd)
	freed := func(files []int) bool {
		for _, i := range files {
			if r.purging(i) || r.held(i) != 0 {
				return false
			}
		}
		return true
	}
	if !r.until(back-10*Interval-r.s.Time(), func() bool { _, a := r.leader(); return a != nil && freed(others) }) {
		t.Fatalf("%d of the files %v, with no chunk on node %d, are left", r.stillPurging(others), others, dead)
	}
	for _, i := range stuck {
		if !r.purging(i) {
			t.Errorf("file %d, with a chunk to free on node %d, is off the list", i, dead)
		}
	}
	if err := r.replace(stuckOdd[1]); err != nil {
		t.Fatal(err)
	}
	r.until(3*PurgePatience, func() bool { return false })
	if r.s.Time() >= back || !r.purging(stuckOdd[1]) {
		t.Errorf("at %d the file moved over is off the list with a chunk on a dead node", r.s.Time())
	}
	whole := func(i int) (n int) {
		for c := range uint32(fileChunks) {
			id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: c}
			r.stores(func(d *Device) {
				if member(d.Replica(), 1, id) && len(d.Store().Index().Extents(nil, 1, id, 0)) != 0 {
					n++
				}
			})
		}
		return n
	}
	if !r.until(2*down, func() bool { return r.settled() && r.purged() && freed(stuck) && whole(stuckOdd[1]) == 0 }) {
		t.Fatalf("at %d, with node %d back, %d of the files %v are left, and %d chunks of the one moved over", r.s.Time(), dead, r.stillPurging(stuck), stuck, whole(stuckOdd[1]))
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
}

// waits reports whether a chunk of file i past its change lies on node.
func (r *purgeRun) waits(i int, node uint32) bool {
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs, from := c.Table().Pools[0].PGs, uint64(0)
	if !r.unlinks(i) {
		from = cutOf(i) / core.ChunkSize
	}
	for x := from; x < fileChunks; x++ {
		id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: uint32(x)}
		if c.Disks()[pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members[0].Disk-1].Node == node {
			return true
		}
	}
	return false
}
