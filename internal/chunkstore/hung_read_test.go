package chunkstore

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A READ whose primary's disk never completes the read of it is answered by another copy once the disk is marked down, though no write
// waits and the disk's loop goes on answering.
func TestAReadOnADiskThatNeverAnswersMovesToAnotherCopy(t *testing.T) {
	t.Parallel()
	for _, copies := range []int{3, 2} {
		t.Run(fmt.Sprint(copies, " copies"), func(t *testing.T) { readPastAHungDisk(t, copies) })
	}
}

func readPastAHungDisk(t *testing.T, copies int) {
	d := newDCluster(t, 3, sim.DefaultSettings())
	if copies == 2 {
		d.a.pool.Replicas, d.a.pool.MinLive = 2, 1
		d.changes--
	}
	d.run(3 * sec)
	if n := len(d.table.Pools[0].PGs[0].Members); n != copies {
		t.Fatalf("the PG has %d members", n)
	}
	m := newMountClient(d.rcluster, 1, clientPlants{})
	ch := chunkIn(pg0, 4, 0)
	m.write(ch)
	m.finish(ch)
	d.run(sec)
	disk := d.primary(pg0)
	id := d.table.Pools[0].PGs[0].Members[0].Disk
	d.faulty[id] = true
	d.s.Node(uint32(disk)).Disk(0).Hang(true)
	from := d.s.Time()
	const token = 1 << 33
	m.call(func(ctx *core.Context) {
		f := File{Pool: testPool, Volume: ch.Volume, Inode: ch.Inode}
		if err := m.cl.Read(ctx, token, f, uint64(ch.Index)*core.ChunkSize, core.BlockSize, &m.out); err != nil {
			t.Fatal(err)
		}
	})
	d.run(sec / 2)
	if _, ok := m.ends[token]; ok {
		t.Fatal("the case shows nothing: the read needed no disk")
	}
	for epoch := d.table.Epoch; d.s.Time()-from < 20*sec; d.run(sec / 10) {
		if st, ok := m.ends[token]; ok {
			if st != StatusOK {
				t.Fatalf("the read ended %v", st)
			}
			t.Logf("answered %d ms after the disk hung", (d.s.Time()-from)/1000)
			return
		}
		if d.table.Epoch > epoch {
			epoch = d.table.Epoch
			m.table(d.table)
		}
	}
	t.Fatalf("no answer in 20 s; disk %d marked down at %d, the hang at %d", id, d.downAt[id], from)
}
