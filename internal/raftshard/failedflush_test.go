package raftshard

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
)

// flushTree runs a due checkpoint in which owner's shard, whose tree is tree, flushes on the round
// driver, and with failAt not 0 fails it, as a log with no room does, once failAt pieces are
// durable, the shard told of each and its reply to the last not yet taken. It returns the pieces
// durable then, and those of them reported dead.
func (r *rig) flushTree(owner uint32, tree *lsm.Tree, failAt int) (wrote, dead []disklog.BlobRef) {
	r.t.Helper()
	durable := r.host.Log.DurableLSN()
	if err := r.host.Log.BeginCheckpoint(r.host.RemoteIndexes(nil, durable)); err != nil {
		r.t.Fatal(err)
	}
	r.host.BeginFlush(durable)
	if _, err := tree.BeginFlush(); err != nil {
		r.t.Fatal(err)
	}
	r.host.RemoteRuns(owner, r.host.cp, slices.Clone(tree.CarriedRuns()), slices.Clone(tree.Bounds()))
	for first := len(r.written); ; {
		buf := make([]byte, 512)
		n, root, err := tree.NextPiece(buf)
		if err != nil {
			r.t.Fatal(err)
		}
		if n == 0 {
			break
		}
		at := len(r.written)
		r.host.RemotePiece(owner, r.host.cp, buf[:n], root)
		if err := r.host.WritePieces(&r.ctx, &r.out); err != nil {
			r.t.Fatal(err)
		}
		r.absorb()
		r.run()
		if len(r.written) != at+1 {
			r.t.Fatalf("%d pieces durable, want 1", len(r.written)-at)
		}
		if err := tree.PieceDurable(r.written[at]); err != nil {
			r.t.Fatal(err)
		}
		if wrote = r.written[first:]; len(wrote) == failAt {
			r.host.FlushFailed()
			dead = r.host.RemoteDead(owner, tree.FlushFailed())
			if err := r.host.Log.PiecesDead(dead); err != nil {
				r.t.Fatal(err)
			}
			return wrote, dead
		}
	}
	r.host.RemotePiece(owner, r.host.cp, nil, false)
	if err := r.host.Log.EndCheckpoint(&r.ctx, &r.out); err != nil {
		r.t.Fatal(err)
	}
	r.absorb()
	r.run()
	r.host.Checkpointed(durable)
	r.host.Mail(nil)
	if dead, err := tree.CheckpointDone(); err != nil {
		r.t.Fatal(err)
	} else {
		r.host.RemoteDead(owner, dead)
	}
	return wrote, nil
}

// mergedRig is a host with owner 6's shard on the round driver, whose tree has a merge step and a
// memtable for the next checkpoint to write.
func mergedRig(t *testing.T) (*rig, *lsm.Tree) {
	r := newRig(t)
	r.host.AddRemote(6, 1, 6, disklog.Replica{Group: 3, ID: 6})
	tree, err := lsm.New(lsm.Config{MaxPiece: 512})
	if err != nil {
		t.Fatal(err)
	}
	put := func(k string) {
		if err := tree.Put([]byte(k), bytes.Repeat([]byte("v"), 200)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
		put(fmt.Sprint("a", i))
		r.flushTree(6, tree, 0)
	}
	c := tree.PickCompaction()
	if c == nil {
		t.Fatal("no merge due")
	}
	c.Run()
	if err := tree.Install(c); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		put(fmt.Sprint("b", i))
	}
	return r, tree
}

// A checkpoint fails for want of room at each piece of a shard on the round driver's flush, which
// writes its merge's result and then its memtable's run: before a run is whole, between the two, and
// after the last with the shard's word that it is done still on its way. The tree keeps every run it
// wrote whole and the next manifest names it, so none of its pieces may be dead: the log would free
// their segment and write over them. Every other piece is dead at once, and gives a full disk its
// room back.
func TestAFailedCheckpointKeepsTheRunsAShardsTreeKeeps(t *testing.T) {
	kept, freed := 0, 0
	for failAt := 1; ; failAt++ {
		r, tree := mergedRig(t)
		wrote, dead := r.flushTree(6, tree, failAt)
		if len(wrote) < failAt {
			break
		}
		if _, err := tree.BeginFlush(); err != nil {
			t.Fatal(err)
		}
		held := append(tree.Pieces(nil), tree.CarriedRuns()...)
		for _, ref := range wrote {
			live := !slices.Contains(dead, ref)
			if live != slices.Contains(held, ref) {
				t.Errorf("failed at piece %d: piece %+v live %v, while the tree holds %v", failAt, ref, live, held)
			}
			if live {
				kept++
			} else {
				freed++
			}
		}
	}
	if kept == 0 || freed == 0 {
		t.Fatalf("the failed checkpoints kept %d pieces and freed %d, want some of each", kept, freed)
	}
}

// A shard leaves the disk between a checkpoint that failed and the next. The pieces its tree kept for
// that one, which no manifest names, die with those a manifest does, or they would hold their room
// until a restart.
func TestARemovedShardsPiecesOfAFailedCheckpointDie(t *testing.T) {
	for failAt := 1; ; failAt++ {
		r, tree := mergedRig(t)
		wrote, dead := r.flushTree(6, tree, failAt)
		if len(wrote) < failAt {
			t.Fatal("no failed checkpoint left a piece the tree keeps")
		}
		kept := slices.DeleteFunc(slices.Clone(wrote), func(p disklog.BlobRef) bool { return slices.Contains(dead, p) })
		if len(kept) == 0 {
			continue
		}
		r.host.RemoveRemote(6, 0)
		gone := r.host.Gone(nil)
		for _, p := range kept {
			if !slices.Contains(gone, p) {
				t.Fatalf("the removed shard's dead pieces %v lack %v, which its tree kept", gone, p)
			}
		}
		return
	}
}
