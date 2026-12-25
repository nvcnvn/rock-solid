package node

import (
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// onDisk reports whether a chunk of volume 1's file i lies on a disk of node, in the control plane's table.
func (r *purgeRun) onDisk(i int, node uint32) bool {
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs := c.Table().Pools[0].PGs
	for x := range uint32(fileChunks) {
		id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i)), Index: x}
		for _, m := range pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members {
			if c.Disks()[m.Disk-1].Node == node {
				return true
			}
		}
	}
	return false
}

// deadNodeRun has one copy of each chunk and takes a storage node down, deletes a file with a chunk there and then
// each file with none, and returns how many of those have their entry or a chunk left as the node is about to return.
// It fails if the first file's entry went meanwhile, or any is left once the node is back.
func deadNodeRun(t *testing.T, p purgePlants) (left int, err error) {
	r := newPurgeRunOf(t, 0, p, runDisk{replicas: 1})
	r.files = 40
	if err := r.prepare(); err != nil {
		return 0, err
	}
	dead := r.notLeader()
	var stuck, healthy []int
	for i := 0; i < r.files; i += 2 {
		if r.onDisk(i, dead) {
			stuck = append(stuck, i)
		} else {
			healthy = append(healthy, i)
		}
	}
	if len(stuck) == 0 || len(healthy) == 0 {
		return 0, fmt.Errorf("files %v have a chunk on node %d, %v none", stuck, dead, healthy)
	}
	const down = 60 * Interval
	r.s.CrashFor(dead, down)
	back := r.s.Time() + down
	for _, i := range append(stuck[:1:1], healthy...) {
		if err := r.change(i); err != nil {
			return 0, err
		}
	}
	count := func() (n int) {
		for _, i := range healthy {
			if r.purging(i) || r.held(i) != 0 {
				n++
			}
		}
		return n
	}
	r.until(back-Interval-r.s.Time(), func() bool { _, a := r.leader(); return a != nil && count() == 0 })
	if left = count(); !r.purging(stuck[0]) {
		return left, fmt.Errorf("file %d's entry is gone with a chunk of it on a dead node", stuck[0])
	}
	if !r.until(2*down, func() bool { return r.purged() && r.held(stuck[0]) == 0 }) {
		return left, fmt.Errorf("at %d file %d is not purged though node %d is back", r.s.Time(), stuck[0], dead)
	}
	return left, r.inv.Check()
}

// The purge of a deleted file with a chunk on a dead node can't finish until the node returns. The files deleted
// after it whose chunks lie on the nodes that are up are purged meanwhile, and that file once the node is back.
func TestAFileOnADeadNodeHoldsUpNoOtherFilesPurge(t *testing.T) {
	t.Parallel()
	if left, err := deadNodeRun(t, purgePlants{}); err != nil || left != 0 {
		t.Fatalf("%d files with no chunk on the dead node are left, %v", left, err)
	}
}

// late keeps back every answer a store sends another node's purger for by, from now on.
type late struct {
	r    *purgeRun
	by   core.Tick
	held []lateReply
}

type lateReply struct {
	node uint32
	from core.NodeID
	due  core.Tick
	a    core.Action
}

func (r *purgeRun) answersLate(by core.Tick) *late {
	l := &late{r: r, by: by}
	r.hold = func(dm *devMachine, a *core.Action) bool {
		k, err := chunkstore.Peek(a.Msg.Inline())
		if err != nil || k != chunkstore.KindReply || a.Peer.Node < firstStore || a.Peer.Node >= firstStore+uint32(len(r.ns)) {
			return false
		}
		l.held = append(l.held, lateReply{dm.sr.id, core.NodeID{Node: dm.sr.id, Loop: dm.dl.Cfg.Loop}, r.s.Time() + by, *a})
		return true
	}
	return l
}

// deliver sends the answers now due.
func (l *late) deliver() {
	for len(l.held) > 0 && l.held[0].due <= l.r.s.Time() {
		h := l.held[0]
		l.held = l.held[1:]
		l.r.s.Node(h.node).Call(h.from, func(_ *core.Context, acts []core.Action) []core.Action { return append(acts, h.a) })
	}
}

// slowRun deletes and truncates files whose every punch of another node's store is answered only after by, longer
// than a purger waits at first, though reads are answered at once, and fails unless every entry ends within.
func slowRun(t *testing.T, files int, by, within core.Tick, p purgePlants) error {
	r := newPurgeRunOf(t, 0, p, runDisk{replicas: 1})
	r.files = files
	if err := r.prepare(); err != nil {
		return err
	}
	l := r.answersLate(by)
	for i := range r.files {
		if err := r.change(i); err != nil {
			return err
		}
	}
	from := r.s.Time()
	if !r.until(within, func() bool { l.deliver(); return r.purged() }) {
		return fmt.Errorf("at %d purge entries are left though every punch is answered", r.s.Time())
	}
	t.Logf("%d files answered after %d s: purged in %d s", files, by/1_000_000, (r.s.Time()-from)/1_000_000)
	return r.inv.Check()
}

// A placement group that is only slow is waited for: the entries of 100 files on it all end. Planted, a purger that
// waits no longer on a later try never ends them, and one whose client goes on sending a punch it left sends it after
// a newer one of its chunk, where it could zero a later write.
func TestFilesOnASlowPlacementGroupArePurged(t *testing.T) {
	t.Parallel()
	if err := slowRun(t, 100, 3*PurgePatience, 1000*PurgePatience, purgePlants{}); err != nil {
		t.Fatal(err)
	}
}

func TestAPurgerThatNeverWaitsLongerLeavesASlowGroupsFiles(t *testing.T) {
	t.Parallel()
	if err := slowRun(t, 100, 3*PurgePatience, 1000*PurgePatience, purgePlants{samePatience: true}); err == nil {
		t.Fatal("planted, the purge entries are all gone")
	}
}

func TestAPunchLeftAndSentAgainFailsTheRun(t *testing.T) {
	t.Parallel()
	if err := slowRun(t, 4, 20*PurgePatience, 3000*PurgePatience, purgePlants{}); err != nil {
		t.Fatal(err)
	}
	if hit, err := breaks(slowRun(t, 4, 20*PurgePatience, 3000*PurgePatience, purgePlants{keepLeft: true}), invLeft); !hit {
		t.Fatalf("planted, the run ends with %v", err)
	}
}

// leaderFacts is the purger facts of the filesystem group's leader.
func (r *purgeRun) leaderFacts() *ops.PurgeFacts {
	dm, _ := r.leader()
	if dm == nil {
		return nil
	}
	ctx := r.s.Node(dm.sr.id).Context()
	var f ops.Facts
	dm.dl.D.Facts(&ctx, &f)
	i := slices.IndexFunc(f.Replicas, func(p ops.Replica) bool { return p.Group == r.group && p.Purge != nil })
	if i < 0 {
		return nil
	}
	return f.Replicas[i].Purge
}

// A chunk no disk holds the newest copy of answers its punch unfound, and one on a full disk no space. Its deleted
// file waits, named with the chunk in the leader's facts, the files after it are purged, and it is too once the chunk
// is found again, or the disk has room.
func TestAnUnfoundChunkHoldsUpOnlyItsOwnFilesPurge(t *testing.T) {
	t.Parallel()
	refusedPunch(t, chunkstore.StatusUnfound)
}

func TestAChunkOnAFullDiskHoldsUpOnlyItsOwnFilesPurge(t *testing.T) {
	t.Parallel()
	refusedPunch(t, chunkstore.StatusNoSpace)
}

func refusedPunch(t *testing.T, status chunkstore.Status) {
	seeds.Find(t, 0, 20, "a chunk of the file off the leader's node, whose answers the run can't change", func(seed uint64) bool { return refusedPunchAt(t, seed, status) })
}

func refusedPunchAt(t *testing.T, seed uint64, status chunkstore.Status) bool {
	r := newPurgeRunOf(t, seed, purgePlants{}, runDisk{replicas: 1})
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	lead := r.leads()
	const file = 0
	chunk := uint32(fileChunks)
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs := c.Table().Pools[0].PGs
	for x := range uint32(fileChunks) {
		id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(file)), Index: x}
		if c.Disks()[pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members[0].Disk-1].Node != lead.sr.id {
			chunk = x
		}
	}
	if chunk == fileChunks {
		return false
	}
	refuses, ids := true, map[core.RequestID]bool{}
	punch := r.sent
	r.sent = func(dm *devMachine, a *core.Action) {
		punch(dm, a)
		var u chunkstore.Update
		if k, err := chunkstore.Peek(a.Msg.Inline()); err == nil && k == chunkstore.KindPunch && chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) == nil &&
			u.Chunk == (core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(file)), Index: chunk}) {
			ids[u.ID] = true
		}
	}
	r.hold = func(_ *devMachine, a *core.Action) bool {
		var rp chunkstore.Response
		if k, err := chunkstore.Peek(a.Msg.Inline()); refuses && err == nil && k == chunkstore.KindReply && chunkstore.DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && ids[rp.ID] {
			a.Msg.Len = uint16(copy(a.Msg.Body[:], chunkstore.AppendResponse(nil, &chunkstore.Response{Kind: chunkstore.KindReply, ID: rp.ID, Status: status})))
		}
		return false
	}
	for i := range purgeFiles {
		if err := r.change(i); err != nil {
			t.Fatal(err)
		}
	}
	others := func() bool {
		for i := range purgeFiles {
			if i != file && r.purging(i) {
				return false
			}
		}
		return len(ids) > 0
	}
	if !r.until(purgeWithin, others) {
		t.Fatalf("at %d the other files are not purged", r.s.Time())
	}
	r.until(3*PurgePatience, func() bool { return false })
	if !r.purging(file) {
		t.Fatal("the entry of the file whose punch is refused is gone")
	}
	if p := r.leaderFacts(); p == nil || p.Left == nil || p.Left.Unfound != (status == chunkstore.StatusUnfound) || p.Left.Refused == p.Left.Unfound || p.Left.Inode != fileIno(file) || p.Left.Chunk != chunk || p.Left.Files != 1 || p.Left.PG == nil {
		t.Errorf("the leader's facts name the file left as %+v", p)
	}
	refuses = false
	if err := r.finish(purgeFiles); err != nil {
		t.Fatal(err)
	}
	if p := r.leaderFacts(); p == nil || p.Left != nil {
		t.Errorf("with every file purged the leader's facts are %+v", p)
	}
	return true
}

// A purger that waits for every punch (neg-skip-none) purges no file after one with a chunk on a dead node.
func TestAPurgerThatLeavesNoFileHoldsUpTheRest(t *testing.T) {
	t.Parallel()
	if left, err := deadNodeRun(t, purgePlants{waitsAlways: true}); err != nil || left == 0 {
		t.Fatalf("planted, %d files are left, %v", left, err)
	}
}

// The facts of the node whose purger found a purge entry it can't read name its file and count the entry as pending,
// though the purger has nothing it can run, so that status and explain group say so.
func TestTheLeadersFactsNameAnEntryItsPurgerCannotRead(t *testing.T) {
	t.Parallel()
	r := newPurgeRun(t, 0, purgePlants{})
	r.files = 1
	if err := r.prepare(); err != nil {
		t.Fatal(err)
	}
	key := fsKey(1, meta.Key{Tag: meta.SlotPurge, ID: fileIno(0)})
	if err := r.commit("the entry that can't be read", 1, func(a *meta.RoundShard) bool { _, ok := get(a, key); return ok }, func(fs *meta.FS, _ *meta.RoundShard) error {
		fs.Txn.Ops = append(fs.Txn.Ops, meta.Put(key, []byte{1, 2, 3}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var p *ops.PurgeFacts
	r.until(settleWithin, func() bool {
		dm, a := r.leader()
		if a == nil {
			return false
		}
		ctx := r.s.Node(dm.sr.id).Context()
		var f ops.Facts
		dm.dl.D.Facts(&ctx, &f)
		i := slices.IndexFunc(f.Replicas, func(rep ops.Replica) bool { return rep.Group == fsGroup })
		if i >= 0 {
			p = f.Replicas[i].Purge
		}
		return p != nil && p.Unread != nil && p.Unread.ForUs > 0
	})
	if p == nil || p.Unread == nil {
		t.Fatalf("the leader reports its purger as %+v", p)
	}
	if u := *p.Unread; p.Pending != 1 || p.Left != nil || u.Volume != 1 || u.Inode != fileIno(0) || u.Files != 1 {
		t.Errorf("the leader reports %d entries pending, %+v left and %+v unread, want file %d's", p.Pending, p.Left, u, fileIno(0))
	}
}
