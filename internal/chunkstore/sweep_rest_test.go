package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// refusesOne is a Puncher that has its Sweeper leave one chunk while its disk is full, and takes every other.
type refusesOne struct {
	full        core.ChunkID
	taken, left int
}

func (p *refusesOne) Punch(_ *core.Context, _ uint64, f File, off, _ uint64, _ *ClientOutput) error {
	if p.full == (core.ChunkID{Volume: f.Volume, Inode: f.Inode, Index: uint32(off / core.ChunkSize)}) {
		p.left++
		return ErrPunchLeft
	}
	p.taken++
	return nil
}

// A pass over a large volume takes an hour of punches and leaves one chunk, whose placement group has a full disk. The
// index is read in moments, so the next pass, which finds the chunk once the disk has room, need not wait for hours.
func TestAChunkLeftByALongPassIsTriedAgainSoon(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	a, b := core.ChunkID{Volume: 1, Inode: 7}, core.ChunkID{Volume: 1, Inode: 8}
	c.writeWhole(pg0, a, 0, 1, 0x11)
	c.writeWhole(pg0, b, 0, 1, 0x11)
	sw, p := NewSweeper(testPool, 1, 0), &refusesOne{full: a}
	on, ended := core.Tick(0), core.Tick(0)
	next := func() {
		c.call(0, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			ctx.Now += on
			var out ClientOutput
			if _, err := sw.Next(ctx, rep, p, &out); err != nil {
				t.Fatal(err)
			}
		})
	}
	next()
	if p.taken != 1 || p.left != 1 {
		t.Fatalf("the pass sent %d punches and left %d chunks", p.taken, p.left)
	}
	const pass = 60 * 60 * sec
	on = pass
	sw.Answered()
	next()
	ended = on
	for p.left == 1 && on-ended < 8*pass {
		on += 60 * sec
		next()
	}
	if waited := on - ended; waited > pass/6 {
		t.Errorf("the next pass started %d minutes after one that took 60", waited/(60*sec))
	}
}
