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
	cl := NewClient(ClientConfig{Session: SweeperSession(1), Incarnation: 1, IDBase: 1 << 40, Unfound: true})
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
				if sw := sws[d.Token>>20]; d.Status == StatusUnfound {
					sw.Left()
				} else {
					sw.Answered()
				}
			}
		})
	}
	turn(func(ctx *core.Context, _ *Replica, out *ClientOutput) {
		for d := range uint32(3) {
			cl.SetAddr(d+1, core.NodeID{Node: d})
		}
		cl.SetTable(ctx, c.table, out)
	})
	swept, stuckSwept, punched := false, false, 0
	for idle := 0; !swept && idle < 100; idle++ {
		for i, sw := range sws {
			turn(func(ctx *core.Context, rep *Replica, out *ClientOutput) {
				ok, err := sw.Next(ctx, rep, cl, out)
				if err != nil {
					t.Fatal(err)
				}
				swept, stuckSwept = swept || i == 1 && ok, stuckSwept || i == 0 && ok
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
	if stuckSwept {
		t.Fatal("volume 1 is swept with its unfound chunk left")
	}
}

// leaves is a Puncher that has its Sweeper leave every chunk.
type leaves struct{ asked int }

func (l *leaves) Punch(*core.Context, uint64, File, uint64, uint64, *ClientOutput) error {
	l.asked++
	return ErrPunchLeft
}

// A disk is not swept while its passes leave a chunk, however many end, and each starts SweepRetry after the last
// or once Again is called. With the chunk gone the next pass reports it swept.
func TestAChunkLeftKeepsItsDiskUnsweptUntilItIsGone(t *testing.T) {
	t.Parallel()
	for _, planted := range []bool{false, true} {
		c := newRCluster(t, rtable(1, 2))
		id := core.ChunkID{Volume: 1, Inode: 7}
		c.writeWhole(pg0, id, 0, 1, 0x11)
		sw, l := NewSweeper(testPool, 1, 0), &leaves{}
		sw.plant.leftIsGone = planted
		next := func() (swept bool) {
			c.call(0, func(ctx *core.Context, rep *Replica, _ *ReplicaOutput) {
				var out ClientOutput
				var err error
				if swept, err = sw.Next(ctx, rep, l, &out); err != nil {
					t.Fatal(err)
				}
			})
			return swept
		}
		if swept := next(); swept != planted {
			t.Fatalf("planted %v: swept %v with a chunk left", planted, swept)
		}
		if planted {
			continue
		}
		if next(); l.asked != 1 || sw.Waiting() != 1 {
			t.Fatalf("%d punches asked before the rest ended, %d chunks waiting", l.asked, sw.Waiting())
		}
		if sw.Again(); next() || l.asked != 2 {
			t.Fatalf("swept, or %d punches asked after Again", l.asked)
		}
		c.runFor(SweepRetry)
		if next() || l.asked != 3 {
			t.Fatalf("swept, or %d punches asked after the rest", l.asked)
		}
		c.update(c.pgFields(pg0), id, 0, nil, core.ChunkSize, func(p *Update) { p.Kind = KindPunch })
		c.settle()
		c.runFor(SweepRetry)
		if !next() {
			t.Fatal("not swept with no chunk of the volume left")
		}
	}
}
