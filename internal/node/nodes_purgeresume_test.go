package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// resize commits file i's size as chunks whole chunks.
func (r *purgeRun) resize(i int, chunks uint64) error {
	size := chunks * core.ChunkSize
	return r.commit(fmt.Sprintf("file %d's resize", i), 1, func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, fileIno(i)); return ok && at.Size == size }, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		b := at
		b.Size, b.AllocEnd = size, max(at.AllocEnd, chunks)
		return fs.Truncate(fileIno(i), &at, &b, pendingOf(a, 1, fileIno(i)))
	})
}

// reregister ends, as a mount with no file open does, session's part in the grace period of the filesystem group's leader.
func (r *purgeRun) reregister(session uint64) {
	dm, a := r.leader()
	if a == nil {
		return
	}
	r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
		s := core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: dm.sr.id, Loop: dm.dl.Cfg.Loop}}
		key := fsKey(1, meta.Key{Inode: meta.RootInode, Tag: meta.InodeAttr})
		rd := meta.Read{Start: key, End: append(slices.Clone(key), 0), Limit: 1, Session: session, Mount: 1, Inc: 1, Reg: meta.RegReclaimed, Term: a.Shard().Raft().Term()}
		if err := meta.EncodeRead(ctx.Pool, r.group, 1, &rd, &s.Msg); err != nil {
			r.t.Fatal(err)
		}
		return append(acts, s)
	})
}

// A VM is migrated live, its clocks frozen past its lease, while its purger has the punch of a truncated file's last chunk
// out. The next leader finishes the purge, the file grows and that chunk is written again, and an operator puts the
// chunk's primary in maintenance, so another disk leads it, which no purger sent a punch. As the VM runs on, its device's
// loop finds both the resume and, as mail, the placement table that names the new primary: the bytes written stay. Planted, the
// loop takes the table first, and the old punch frees them.
func TestAPurgerWhoseNodeStoodStillFreesNothingWrittenSince(t *testing.T) {
	for _, mailFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("mailFirst=%v", mailFirst), func(t *testing.T) {
			const last, stands = fileChunks - 1, 9 * Interval
			var r *purgeRun
			var still *devMachine
			// Node 4's session is the mount's, which outlives the stop.
			for seed := uint64(0); seed < 20 && (still == nil || still.sr.id == firstStore); seed++ {
				r = newPurgeRun(t, seed, purgePlants{})
				r.mailFirst = mailFirst
				if err := r.prepare(); err != nil {
					t.Fatal(err)
				}
				still = r.leads()
			}
			table := func() *chunkstore.Table {
				l := r.nodesRun.leader()
				if l < 0 {
					t.Fatalf("at %d the control plane has no leader", r.s.Time())
				}
				return r.vs[l].h.Control().Table()
			}
			nodes := func(id core.ChunkID) (on []uint32) {
				tb := table()
				pg, _ := tb.PGOf(1, id)
				for _, m := range tb.Pools[0].PGs[pg.Index].Members {
					for _, d := range r.vs[r.nodesRun.leader()].h.Control().Disks() {
						if d.ID == m.Disk {
							on = append(on, d.Node)
						}
					}
				}
				return on
			}
			file, chunk := -1, core.ChunkID{}
			for i := range purgeFiles {
				id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: last}
				if !slices.Contains(nodes(id), still.sr.id) {
					file, chunk = i, id
				}
			}
			if file < 0 {
				t.Fatal("every file's last chunk has a copy on the node that stands still")
			}
			out := false
			r.hold = func(dm *devMachine, a *core.Action) bool {
				k, err := chunkstore.Peek(a.Msg.Inline())
				held := dm.sr == still.sr && err == nil && k == chunkstore.KindPunch
				out = out || held
				return held
			}
			asked := core.Tick(0)
			open := func() {
				if now := r.s.Time(); now >= asked+Interval/5 {
					asked = now
					for _, id := range r.ns[0].nl.N.Sessions().Live {
						r.reregister(id)
					}
				}
			}
			if err := r.resize(file, last); err != nil {
				t.Fatal(err)
			}
			if !r.until(settleWithin, func() bool { open(); return out }) {
				t.Fatal("no punch was sent")
			}
			r.s.Pause(still.sr.id, clock.Restore, stands, false)
			from := r.s.Time()
			if !r.until(stands, func() bool {
				open()
				dm, a := r.leader()
				return a != nil && dm != still && pendingOf(a, 1, fileIno(file)) == nil
			}) {
				t.Fatal("no other leader finished the purge")
			}
			if err := r.resize(file, fileChunks); err != nil {
				t.Fatal(err)
			}
			block := slices.Repeat([]byte{2}, core.BlockSize)
			r.written = 0
			r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
				r.cout.Reset()
				r.put(ctx, uint64(file*fileChunks+last), block)
				return r.took(acts)
			})
			if !r.until(stands, func() bool { r.handTable(); return r.written == 1 }) {
				t.Fatal("the write was not answered")
			}
			first := nodes(chunk)[0]
			epoch := table().Epoch
			l := r.nodesRun.leader()
			r.s.Node(uint32(l)+firstVoter).Call(core.NodeID{Node: uint32(l) + firstVoter}, func(ctx *core.Context, acts []core.Action) []core.Action {
				if err := r.vs[l].h.Control().Maintenance(ctx.Now, first, 600*Interval, false, true); err != nil {
					t.Fatal(err)
				}
				return acts
			})
			if !r.until(stands, func() bool { return r.nodesRun.leader() >= 0 && table().Epoch > epoch }) {
				t.Fatal("the maintenance was not committed")
			}
			if r.s.Time()-from >= stands {
				t.Fatal("the node runs again too soon")
			}
			r.hold = nil
			r.until(stands+5*Interval, func() bool { return false })
			if kept := slices.Contains(r.kept(), chunk); kept == mailFirst {
				t.Errorf("%v, written after the purge and acknowledged, is kept: %v", chunk, kept)
			}
			if err := r.inv.Check(); (err != nil) != mailFirst {
				t.Errorf("the run's invariants: %v", err)
			}
		})
	}
}
