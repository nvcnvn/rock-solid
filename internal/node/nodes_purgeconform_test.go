package node

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// purgeTap keeps the purge steps of a purge run's storage nodes for scripts/conform.sh: what their servers and replicas
// record, the run's writes, and each punch a store took. Its files have one chunk each, on no disk of the leader's
// node, as a node's punches of its own disks cross no network the run sees.
type purgeTap struct {
	*purgeRun
	recs []trace.Record
	// ids are the punches sent over the network, by request ID.
	ids map[core.RequestID]tapped
	// late has the network keep back the first punch, which kept then holds.
	late  bool
	first core.RequestID
	kept  []lateReply
	// session is the one the mount wrote under first.
	session uint64
}

type tapped struct {
	ino, term, token uint64
	landed           bool
}

func newPurgeTap(t *testing.T, p purgePlants) *purgeTap {
	return newPurgeTapOf(t, 0, p, runDisk{replicas: 1})
}

func newPurgeTapOf(t *testing.T, seed uint64, p purgePlants, d runDisk) *purgeTap {
	r := &purgeTap{purgeRun: newPurgeRunOf(t, seed, p, d), ids: map[core.RequestID]tapped{}}
	r.files = 0
	r.begin = func(dm *devMachine) {
		r.mark(dm)
		if d := dm.dl.D; d != nil {
			keep := r.on(uint32(dm.dl.Cfg.Device))
			d.sv.SetTrace(keep)
			if a := d.Meta(r.group); a != nil && a.Shard() != nil {
				a.Shard().SetTrace(keep)
			}
		}
	}
	r.sent, r.hold = r.punched, r.keepBack
	if err := r.volumes(); err != nil {
		t.Fatal(err)
	}
	if err := r.write(); err != nil {
		t.Fatal(err)
	}
	r.session = r.live()
	return r
}

func (r *purgeTap) on(node uint32) func(trace.Record) {
	return func(rec trace.Record) {
		rec.Node, rec.Tick = node, r.s.Time()
		r.recs = append(r.recs, rec)
	}
}

func (r *purgeTap) note(ino uint64, step trace.PurgeStep, a, b, c uint64) {
	r.on(0)(trace.Record{Sim: true, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}})
}

// punched notes which of the purger's punches a send is.
func (r *purgeTap) punched(dm *devMachine, a *core.Action) {
	r.checkPunch(dm, a)
	var u chunkstore.Update
	if k, err := chunkstore.Peek(a.Msg.Inline()); err != nil || k != chunkstore.KindPunch || chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) != nil || r.ids[u.ID].token != 0 {
		return
	}
	for _, pc := range dm.dl.D.ph.clients {
		for _, p := range pc.sent {
			if pc.term == u.Term && p.file.Inode == u.Chunk.Inode {
				r.ids[u.ID] = tapped{ino: uint64(u.Chunk.Inode), term: u.Term, token: p.token}
			}
		}
	}
	if r.late && r.first == 0 {
		r.first = u.ID
	}
}

// keepBack notes the first answer OK to each punch, and keeps every copy of the first punch while late.
func (r *purgeTap) keepBack(dm *devMachine, a *core.Action) bool {
	var u chunkstore.Update
	var rp chunkstore.Response
	switch k, err := chunkstore.Peek(a.Msg.Inline()); {
	case err != nil:
	case k == chunkstore.KindPunch && r.late && chunkstore.DecodeUpdate(a.Msg.Inline(), 0, &u) == nil && u.ID == r.first:
		r.kept = append(r.kept, lateReply{node: dm.sr.id, from: core.NodeID{Node: dm.sr.id, Loop: dm.dl.Cfg.Loop}, a: *a})
		return true
	case k == chunkstore.KindReply && a.Peer.Node != r.mount.Node && chunkstore.DecodeResponse(a.Msg.Inline(), 0, &rp) == nil && rp.Status == chunkstore.StatusOK:
		if p := r.ids[rp.ID]; p.token != 0 && !p.landed {
			p.landed = true
			r.ids[rp.ID] = p
			r.note(p.ino, trace.PurgeLanded, 0, p.term, p.token)
		}
	}
	return false
}

// place finds n files each of whose one chunk lies on a disk of node.
func (r *purgeTap) place(n int, node uint32) (files []int) {
	c := r.vs[r.nodesRun.leader()].h.Control()
	pgs := c.Table().Pools[0].PGs
	for i := 0; len(files) < n; i++ {
		id := core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i))}
		if c.Disks()[pgs[core.PGIndexOf(id.Hash(), uint32(len(pgs)))].Members[0].Disk-1].Node == node {
			files = append(files, i)
		}
	}
	return files
}

// put writes a block at the start of file i, first making it or raising its allocation, and commits its size.
func (r *purgeTap) put(i int) error {
	ino := fileIno(i)
	set := func(what string, done func(a meta.Attr) bool, change func(a *meta.Attr)) error {
		return r.commit(what, 1, func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, ino); return ok && done(at) }, func(fs *meta.FS, a *meta.RoundShard) error {
			at, ok := attrOf(a, 1, ino)
			b := at
			if change(&b); !ok {
				return fs.Create(meta.RootInode, meta.RootInode, fileName(i), ino, &b, nil, 1)
			}
			return fs.SetAttr(ino, &at, &b, nil)
		})
	}
	if err := set("a raise", func(a meta.Attr) bool { return a.AllocEnd == 1 }, func(a *meta.Attr) { a.Mode, a.Nlink, a.AllocEnd = meta.ModeFile|0o644, 1, 1 }); err != nil {
		return err
	}
	written := r.written
	r.s.Node(r.mount.Node).Call(r.mount, func(ctx *core.Context, acts []core.Action) []core.Action {
		r.cout.Reset()
		f := chunkstore.File{Pool: 1, Volume: 1, Inode: core.InodeID(ino)}
		if err := r.cl.Write(ctx, 1, f, 0, slices.Repeat([]byte{1}, core.BlockSize), false, &r.cout); err != nil {
			r.t.Fatal(err)
		}
		return append(acts, r.cout.Actions...)
	})
	if !r.until(setupWithin, func() bool { r.handTable(); return r.written > written }) {
		return fmt.Errorf("the write of file %d was not answered", i)
	}
	r.note(ino, trace.PurgeWrote, core.BlockSize, 0, 0)
	return set("a size", func(a meta.Attr) bool { return a.Size == core.BlockSize }, func(a *meta.Attr) { a.Size = core.BlockSize })
}

// remount gives the mount node 4's session of now: its first one is evicted, as no mount registers its opens with the
// leader, which holds the purges until then.
func (r *purgeTap) remount() error {
	was := r.session
	if !r.until(setupWithin, func() bool { s := r.live(); return s != 0 && s != was }) {
		return fmt.Errorf("node %d has no session after %d", r.ns[0].id, was)
	}
	r.written = 0
	return r.write()
}

func (r *purgeTap) live() uint64 {
	ctx := r.s.Node(r.ns[0].id).Context()
	s, _ := r.ns[0].nl.N.Session(&ctx)
	return s
}

// unlink and truncate have the purger free file i's chunk.
func (r *purgeTap) unlink(i int) error {
	return r.commit("an unlink", 1, func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, fileIno(i)); return !ok || at.Nlink == 0 }, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		return fs.Unlink(meta.RootInode, fileName(i), fileIno(i), &at, 2)
	})
}

func (r *purgeTap) truncate(i int) error {
	return r.commit("a truncate", 1, func(a *meta.RoundShard) bool { at, ok := attrOf(a, 1, fileIno(i)); return ok && at.Size == 0 }, func(fs *meta.FS, a *meta.RoundShard) error {
		at, _ := attrOf(a, 1, fileIno(i))
		b := at
		b.Size = 0
		return fs.Truncate(fileIno(i), &at, &b, nil)
	})
}

// holds reports whether a store holds file i's chunk.
func (r *purgeTap) holds(i int) (ok bool) {
	r.stores(func(d *Device) {
		ok = ok || len(d.Store().Index().Extents(nil, 1, core.ChunkID{Volume: 1, Inode: core.InodeID(fileIno(i))}, 0)) != 0
	})
	return ok
}

// others are the storage nodes that do not lead the filesystem group.
func (r *purgeTap) others() (ids []uint32) {
	lead := r.leads()
	for _, sr := range r.ns {
		if sr.id != lead.sr.id {
			ids = append(ids, sr.id)
		}
	}
	return ids
}

func (r *purgeTap) keep(t *testing.T, name string) {
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	var b []byte
	for i := range r.recs {
		b = append(r.recs[i].Append(b), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, name+".trace"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *purgeTap) stays() bool {
	return slices.ContainsFunc(r.recs, func(rec trace.Record) bool { return trace.PurgeStep(rec.Fields[1]) == trace.PurgeStays })
}

// A storage node is down as a file with its chunk there is deleted, and then two with theirs elsewhere: the purger
// leaves the first and frees the others, and that one once the node is back. scripts/conform.sh checks the steps.
func TestConformScriptedPurgeDeadNode(t *testing.T) {
	t.Parallel()
	r := newPurgeTap(t, purgePlants{})
	if !r.until(settleWithin, func() bool { return r.voters() == 3 }) {
		t.Fatal("the filesystem group never had three voters")
	}
	up := r.others()
	files := append(r.place(1, up[0]), r.place(2, up[1])...)
	for _, i := range files {
		if err := r.put(i); err != nil {
			t.Fatal(err)
		}
	}
	const down = 60 * Interval
	r.s.CrashFor(up[0], down)
	back := r.s.Time() + down
	for _, i := range files {
		if err := r.unlink(i); err != nil {
			t.Fatal(err)
		}
	}
	if !r.until(back-Interval-r.s.Time(), func() bool { return r.stays() && !r.purging(files[1]) && !r.purging(files[2]) }) || !r.purging(files[0]) {
		t.Fatalf("with node %d down, files %v are left %v, %v and %v", up[0], files, r.purging(files[0]), r.purging(files[1]), r.purging(files[2]))
	}
	if !r.until(2*down, func() bool { return r.purged() && !r.holds(files[0]) }) {
		t.Fatalf("file %d is not freed though node %d is back", files[0], up[0])
	}
	if err := r.inv.Check(); err != nil {
		t.Fatal(err)
	}
	r.keep(t, "purge-scripted-deadNode")
}

// The network keeps the punch of a truncated file until after the purger gave it up, freed the chunk by another one,
// and a program wrote the file again: the store takes it for old and the write stays. Planted (keepLeft), the punch
// deletes the write, and scripts/conform.sh finds no step for its landing.
func TestConformScriptedPurgeLatePunch(t *testing.T) {
	t.Parallel()
	for _, plant := range []bool{false, true} {
		r := newPurgeTap(t, purgePlants{keepLeft: plant})
		file := r.place(1, r.others()[0])[0]
		if err := r.put(file); err != nil {
			t.Fatal(err)
		}
		r.late = true
		if err := r.truncate(file); err != nil {
			t.Fatal(err)
		}
		if !r.until(60*PurgePatience, func() bool { return r.purged() }) || !r.stays() || len(r.kept) == 0 {
			t.Fatalf("planted %v: the file is purged %v, was left %v, with %d copies of its first punch kept", plant, r.purged(), r.stays(), len(r.kept))
		}
		if err := r.remount(); err != nil {
			t.Fatal(err)
		}
		if err := r.put(file); err != nil {
			t.Fatal(err)
		}
		r.late = false
		h := r.kept[0]
		r.s.Node(h.node).Call(h.from, func(_ *core.Context, acts []core.Action) []core.Action { return append(acts, h.a) })
		r.until(Interval, func() bool { return false })
		if r.holds(file) == plant {
			t.Errorf("planted %v: the store holds the write made after the purge: %v", plant, !plant)
		}
		switch {
		case !plant:
			r.keep(t, "purge-scripted-keepLeft")
		case os.Getenv("CONFORM_PLANTS") != "":
			r.keep(t, "purge-plant-keepLeft-scripted")
		}
	}
}
