package fsclient

import (
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// What a mount can miss of a disk's address: heartbeats' answers lost for 30 s, a new leader's answer that leaves the disk
// out, and a disk back at another loop. A held write goes within ClientRetryAfter of the first answer that names the disk,
// and one sent to the old loop goes to the new one within ClientResendAfter with no new table.
func TestReviewAWriteFindsADiskWhoseAddressCameLateLeftOrMoved(t *testing.T) {
	all := []meta.DiskAddr{{Disk: 1, At: devAt(0)}, {Disk: 2, At: devAt(1)}, {Disk: 3, At: devAt(2)}}
	moved := []meta.DiskAddr{all[0], all[1], {Disk: 3, At: core.NodeID{Node: 77, Loop: 2}}}
	for _, c := range []struct {
		name          string
		first, then   []meta.DiskAddr
		between       []meta.DiskAddr
		quiet, within core.Tick
		want          core.NodeID
	}{
		{"answers lost for 30 s", all[:2], all, nil, 30_000_000, chunkstore.ClientRetryAfter, all[2].At},
		{"a new leader's answer without the disk first", all[:2], all, all[:1], 0, chunkstore.ClientRetryAfter, all[2].At},
		{"known, then left out by a new leader", all, all[:1], nil, 0, chunkstore.ClientResendAfter, all[2].At},
		{"moved", all, moved, nil, 0, chunkstore.ClientResendAfter, moved[2].At},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 1<<16)}
			g := NewMount(Config{Volume: vol, Pool: 1, Mount: 1, SlotLimit: 1 << 20}, 1)
			out := &MountOutput{}
			tbl := runTable()
			g.SetSession(ctx, 7, meta.SessionLease, out)
			g.SetMembership(ctx, nil, c.first, out)
			g.SetTable(ctx, &tbl, nil, out)
			f := chunkstore.File{Pool: 1, Volume: vol, Inode: 2}
			for core.PGIndexOf((core.ChunkID{Volume: vol, Inode: f.Inode}).Hash(), 4) != 2 {
				f.Inode++
			}
			g.chunked(ctx, func(o *chunkstore.ClientOutput) {
				if err := g.cl.Write(ctx, 1, f, 0, []byte("a"), false, o); err != nil {
					t.Fatal(err)
				}
			})
			writes := func(d core.Tick) (to []core.NodeID) {
				for end := ctx.Now + d; ; ctx.Now += chunkstore.ClientRetryAfter {
					g.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: chunkstore.ClientTimer}, out)
					for _, a := range out.Actions {
						if k, err := chunkstore.Peek(a.Msg.Inline()); a.Kind == core.ActNetSend && err == nil && k == chunkstore.KindWrite {
							to = append(to, a.Peer)
						}
					}
					out.Reset()
					if ctx.Now >= end {
						return to
					}
				}
			}
			before := writes(c.quiet)
			if known := len(c.first) == 3; known != (len(before) > 0) {
				t.Fatalf("before the change the write went to %v", before)
			}
			if c.between != nil {
				g.SetMembership(ctx, nil, c.between, out)
				if to := writes(1_000_000); len(to) != 0 {
					t.Fatalf("with no address the write went to %v", to)
				}
			}
			g.SetMembership(ctx, nil, c.then, out)
			if to := writes(c.within); !slices.Equal(to, []core.NodeID{c.want}) {
				t.Fatalf("the write went to %v, want one to %v within %d µs", to, c.want, c.within)
			}
		})
	}
}
