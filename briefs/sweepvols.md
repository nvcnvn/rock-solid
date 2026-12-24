# #430 and #503: one stuck chunk or placement group stops what has nothing to do with it
Read briefs/common.md on origin/cloud/briefs first (`git show origin/cloud/briefs:briefs/common.md`): it holds the rules for every session. Your NAME is sweepvols. Your base is origin/cloud/base-stack2-b, reviewed work ahead of main. Two separate pieces, in this order; push the first as a milestone before you begin the second.
1. #430. All sweeps of deleted volumes on a disk share one chunkstore.Client (internal/node/sweep.go), and a punch answered "unfound" is sent again for ever under its ID, so after RequestWindow (4,096) later punches every volume's sweep stands still. A failing scripted test is at the end of this file: put it in internal/node, see it fail, judge whether it checks the outcome. Then the fix the issue names: the sweeper drops a punch that is answered unfound or not in time, goes on, and comes back to it later. origin/cloud/purgeblock2-d does the same for the clean-up of deleted files (#418): use its helper and its words, do not write a second one; read how it backs off and what status says of a file that waits. Must hold: a volume is never called gone while one of its chunks is left; a dropped punch that lands late harms nothing (a volume's ID is not used again: check it); a restart in between.
2. #503. Triage first: replay the issue's draws (heldDraw(6) of internal/node/swarm_held_test.go at seed 7) on the base, and follow ONE hanging call on a file whose PG is active to what it waits for: which queue, which lock, which request. Then say which it is: the mount holds one file's calls behind another's (a user sees a healthy file hang beside a sick one: a product fault), or each call waits for something on a stopped PG (a size or attribute, the metadata group, a lease) that the run should excuse. Product fault: scripted test, and the fix if it is small; else the proposal, in the report. The run's fault: a narrow excuse with a plant that shows it still catches a real hang.
Meeting points: cloud/purgeblock2-d, cloud/untoldloss4-h (fsclient's losses), cloud/roomlean (waits for buffers).

The test for #430:
```go
package chunkstore

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// A disk sweeps two deleted volumes through one client. The primary answers the punch of the first volume's chunk
// unfound, as the disk with its newest copy is down. The second volume, of more chunks than RequestWindow, is swept.
func TestAnUnfoundChunkHoldsUpNoOtherVolumesSweep(t *testing.T) {
	t.Parallel()
	c := newRCluster(t, rtable(1, 2))
	stuck := core.ChunkID{Volume: 1, Inode: 7}
	c.writeWhole(pg0, stuck, 0, 1, 0x11)
	const chunks = RequestWindow + 100
	for i := range uint32(chunks) {
		c.write(pg0, core.ChunkID{Volume: 2, Inode: 7, Index: i}, 0, make([]byte, core.BlockSize))
		if i%64 == 0 {
			c.settle()
		}
	}
	c.settle()
	if n := len(volumeChunks(c.reps[0].Store().Index(), 2, 0, 1)); n != chunks {
		t.Fatalf("the disk holds %d chunks of volume 2", n)
	}
	cl := NewClient(ClientConfig{Session: SweeperSession(1), Incarnation: 1, IDBase: 1 << 40})
	sws := []*Sweeper{NewSweeper(testPool, 1, 0), NewSweeper(testPool, 2, 1<<20)}
	var asked []Update
	turn := func(f func(ctx *core.Context, rep *Replica, out *ClientOutput)) {
		c.call(0, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
			var out ClientOutput
			f(ctx, rep, &out)
			for _, a := range out.Actions {
				var u Update
				if k, err := Peek(a.Msg.Inline()); err == nil && k == KindPunch && DecodeUpdate(a.Msg.Inline(), 0, &u) == nil {
					asked = append(asked, u)
				}
			}
			for _, d := range out.Done {
				sws[d.Token>>20].Answered()
			}
		})
	}
	turn(func(ctx *core.Context, _ *Replica, out *ClientOutput) {
		for d := range uint32(3) {
			cl.SetAddr(d+1, core.NodeID{Node: d})
		}
		cl.SetTable(ctx, c.table, out)
	})
	swept, punched := false, 0
	for idle := 0; !swept && idle < 100; idle++ {
		for i, sw := range sws {
			turn(func(ctx *core.Context, rep *Replica, out *ClientOutput) {
				ok, err := sw.Next(ctx, rep, cl, out)
				if err != nil {
					t.Fatal(err)
				}
				swept = swept || i == 1 && ok
			})
		}
		us := asked
		asked = nil
		for _, u := range us {
			if u.Chunk != stuck {
				c.update(c.pgFields(pg0), u.Chunk, 0, nil, core.ChunkSize, func(p *Update) { p.Kind = KindPunch })
				punched++
				idle = 0
			}
		}
		c.settle()
		for _, u := range us {
			st := StatusOK
			if u.Chunk == stuck {
				st = StatusUnfound
			}
			turn(func(ctx *core.Context, _ *Replica, out *ClientOutput) {
				ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 0}}
				ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &Response{Kind: KindReply, ID: u.ID, Status: st})))
				cl.OnEvent(ctx, &ev, out)
			})
		}
		c.runFor(core.Tick(50_000))
		turn(func(ctx *core.Context, _ *Replica, out *ClientOutput) {
			cl.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ClientTimer}, out)
		})
	}
	if left := len(volumeChunks(c.reps[0].Store().Index(), 2, 0, 1)); !swept || left != 0 {
		t.Fatalf("with one unfound chunk in volume 1, volume 2's sweep stopped after %d punches with %d chunks left", punched, left)
	}
}
```
