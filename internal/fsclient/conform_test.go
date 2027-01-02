package fsclient

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// fileTrace keeps the OutFile records of a run's mounts, in the order they were made.
type fileTrace struct {
	now    func() core.Tick
	recs   []trace.Record
	fenced map[uint64]bool
	// purges has the shard's replicas, their servers and the control plane record their steps too.
	purges bool
}

// trace has the run's daemons, those already booted too, record their steps.
func (r *fsRun) trace() {
	r.conform = &fileTrace{fenced: map[uint64]bool{}}
	for _, d := range r.ds {
		if d != nil {
			d.g.cfg.Trace = r.conform.at(r.s, d)
			if d.g.m != nil {
				d.g.m.cfg.Trace = d.g.cfg.Trace
			}
		}
	}
}

// tracePurges is trace, with the steps of the files' owners and purgers and of the sessions.
func (r *fsRun) tracePurges() {
	r.trace()
	r.conform.now, r.conform.purges = r.s.Time, true
	r.traced()
	for _, d := range r.ds {
		if d != nil {
			r.conform.begins(d.session)
		}
	}
}

func (f *fileTrace) begins(session uint64) {
	if f != nil && f.purges {
		f.on(0)(trace.Record{Sim: true, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{0, uint64(trace.PurgeBegins), session}})
	}
}

// at is what records the steps of d's mount, nil when the run keeps none. A daemon whose crash cut
// its last flush does nothing of what its machine goes on to before the crash comes.
func (f *fileTrace) at(s *sim.Scheduler, d *daemon) func(trace.Record) {
	if f == nil {
		return nil
	}
	f.now = s.Time
	keep := f.on(d.n.ID())
	return func(r trace.Record) {
		if !d.cutDone {
			keep(r)
		}
	}
}

func (f *fileTrace) on(node uint32) func(trace.Record) {
	return func(r trace.Record) {
		r.Node = node
		if f.now != nil {
			r.Tick = f.now()
		}
		f.recs = append(f.recs, r)
	}
}

// table records the fence of each session t shows gone, as the files' owner takes t: from then on
// it refuses the session's Txns, which no mount records.
func (f *fileTrace) table(t *chunkstore.SessionTable) {
	if f == nil {
		return
	}
	for s := uint64(1); s < t.Next; s++ {
		if !f.fenced[s] && !slices.Contains(t.Live, s) {
			f.fenced[s] = true
			f.on(0)(trace.Record{Sim: true, Name: trace.OutFile, Fields: [trace.MaxFields]uint64{0, s, uint64(trace.FileFenced)}})
			if f.purges {
				f.on(0)(trace.Record{Sim: true, Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{0, uint64(trace.PurgeFences), s, t.Version}})
			}
		}
	}
}

// conformRecords is how long a file's trace gets before it is cut, as TLC's time grows with the square
// of it: what a run's first records show is a behavior, or not, whatever follows.
const conformRecords = 400

// write keeps the trace for scripts/conform.sh, one file for each file of the run, as the recall
// model is of one: the CONFORM_FILES (default 4) that the most sessions wrote, busiest first.
func (f *fileTrace) write(t *testing.T, name string) {
	t.Helper()
	dir := os.Getenv("CONFORM_DIR")
	if dir == "" {
		return
	}
	if f.purges {
		// The purge model's traces are of several files, which tools/purgedata picks.
		var b []byte
		for _, r := range f.recs {
			b = append(r.Append(b), '\n')
		}
		if err := os.WriteFile(filepath.Join(dir, name+".trace"), b, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	files := 4
	if v := os.Getenv("CONFORM_FILES"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatal(err)
		}
		files = n
	}
	type file struct {
		ino           uint64
		steps         int
		seen, writers map[uint64]bool
	}
	var fs []*file
	for _, r := range f.recs {
		ino, session, step := r.Fields[0], r.Fields[1], trace.FileStep(r.Fields[2])
		if ino == 0 {
			continue
		}
		i := slices.IndexFunc(fs, func(x *file) bool { return x.ino == ino })
		if i < 0 {
			i, fs = len(fs), append(fs, &file{ino: ino, seen: map[uint64]bool{}, writers: map[uint64]bool{}})
		}
		fs[i].steps++
		fs[i].seen[session] = true
		if step == trace.FileWrote || step == trace.FileBuffered {
			fs[i].writers[session] = true
		}
	}
	slices.SortStableFunc(fs, func(a, b *file) int {
		return cmp.Or(cmp.Compare(len(b.writers), len(a.writers)), cmp.Compare(b.steps, a.steps))
	})
	for i, x := range fs[:min(files, len(fs))] {
		var b []byte
		n := 0
		for _, r := range f.recs {
			if n < conformRecords && (r.Fields[0] == x.ino || r.Fields[0] == 0 && x.seen[r.Fields[1]]) {
				b = append(r.Append(b), '\n')
				n++
			}
		}
		to := name
		if i > 0 {
			to = fmt.Sprintf("%s-%d", name, i+1)
		}
		if err := os.WriteFile(filepath.Join(dir, to+".trace"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// settleToTxn answers the reads h holds until it sends a Txn.
func (h *mount) settleToTxn() {
	for len(h.sent) == 0 && len(h.reads) > 0 {
		rd := h.reads[0]
		h.reads = h.reads[1:]
		h.answerRead(rd)
		h.serve()
	}
}

// recallScript is two nodes on one file. A slow write of node 1's is acknowledged while another
// process's commit is in flight, then closed; node 2 appends and node 1, which has not looked
// since, truncates to the size it last saw; node 1 writes and sets the file's times, then closes;
// and process 1 of node 1 closes the file it locked while process 2 locks it, appends and
// unlocks, before node 2 takes the lock. Last, node 2 truncates and node 1 is asked to drain while
// a write of it waits for its raise of the allocation, and again before node 1 truncates to the size
// of the writes it has not committed; a third node fsyncs a write it buffered, and sets the times
// over another; two processes of node 1 lock ranges apart; the third node closes a write no flush
// followed; and an fsync is in hand as the commit that carries its writes fails for good. At the end
// a daemon stops with a lock's Txn landed and unanswered, and a process under no lock writes once its
// successor sent the commit of the release that frees the key; then a stat's fetch is answered while the
// lease has run out.
func recallScript(t *testing.T, p plants) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	flush := func(h *mount, fh uint64) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	}

	purge := func() {
		for _, m := range []*mount{h, other} {
			m.m.Drain(&m.ctx, m.ask(ino), &m.out)
			m.serve()
		}
		key, _ := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
		h.punch(ino, key)
	}
	truncate := func(h *mount, size uint64) {
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: size}}))
	}

	h.ok(h.write(ino, fh, 0, words(1, 0, 8192)))
	flush(h, fh)

	h.held = true
	w2 := h.write(ino, fh2, 4096, words(3, 4096, 4096))
	slow := h.chunks
	h.chunks = nil
	w1 := h.write(ino, fh, 0, words(2, 0, 4096))
	h.chunksLand()
	h.ok(w1)
	c1 := h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh})
	commit := h.takeSent()
	if len(commit) == 0 {
		return f // A plant answered the flush with nothing committed.
	}
	h.answerChunk(slow[0])
	h.serve()
	h.ok(w2)
	h.answerTxn(commit[0])
	h.serve()
	h.held = false
	h.settle()
	h.ok(c1)
	flush(h, fh2)

	other.ok(other.write(ino, ofh, 8192, words(4, 8192, 4096)))
	flush(other, ofh)
	truncate(h, 8192)
	purge()

	h.ok(h.write(ino, fh, 0, words(5, 0, 512)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: 1}}))
	flush(h, fh)

	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 8192, words(6, 8192, 64)))
	h.held = true
	h.send(closing(ino, fh, 1, false))
	commit = h.takeSent()
	if p.freesFirst {
		h.sent, h.held = commit, false
		h.settle()
		return f
	}
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh2, 2, 0, wholeFile, fuseproto.LockWrite, false)))
	w := h.write(ino, fh2, 8256, words(7, 8256, 64))
	h.chunksLand()
	h.ok(w)
	unlock := h.send(lk(fuseproto.OpSetlk, ino, fh2, 2, 0, wholeFile, fuseproto.LockUnlock, false))
	h.answerTxn(commit[0])
	h.serve()
	slices.Reverse(h.sent)
	h.held = false
	h.settle()
	h.ok(unlock)
	other.ok(other.send(lk(fuseproto.OpSetlkw, ino, ofh, 3, 0, wholeFile, fuseproto.LockWrite, false)))
	other.ok(other.send(lk(fuseproto.OpSetlk, ino, ofh, 3, 0, wholeFile, fuseproto.LockUnlock, false)))

	h.held = true
	w = h.write(ino, fh2, core.ChunkSize, words(8, 0, 64))
	if len(h.sent) == 0 {
		return f // A plant left the file another size, whose write waits for no raise.
	}
	raise := h.takeSent()[0]
	landed := h.apply(raise.Txn)
	truncate(other, 4096)
	h.m.Drain(&h.ctx, h.ask(ino), &h.out)
	h.serve()
	h.m.TxnDone(&h.ctx, raise.Token, &landed, nil, &h.out)
	h.serve()
	h.held = false
	h.chunksLand()
	h.settle()
	h.ok(w)
	purge()
	flush(h, fh2)

	h.ok(h.write(ino, fh2, core.ChunkSize+64, words(11, 0, 64)))
	truncate(other, 4096)
	h.held = true
	set := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: core.ChunkSize + 128}})
	h.settle()
	purge()
	for h.held = false; h.pollOnce(); {
	}
	h.settle()
	h.held = false
	h.ok(set)
	flush(h, fh2)

	buffering := otherNode(h)
	buffering.m = New(Config{Volume: vol, Session: 9, Mount: 2, SlotLimit: 1 << 20, Grants: granted(0, 16), WriteBack: 1 << 20, Trace: f.on(3)})
	buffering.m.plant, buffering.m.left = p, meta.SessionLease
	buffering.m.node(meta.RootInode).attr = rootAttr
	buffering.entry(buffering.lookup(meta.RootInode, "f"))
	bfh := buffering.open(ino).Fh
	buffering.ok(buffering.write(ino, bfh, 512, words(9, 512, 512)))
	flush(buffering, bfh)
	buffering.ok(buffering.write(ino, bfh, 512, words(12, 512, 512)))
	buffering.ok(buffering.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMtime, Mtime: 2}}))
	flush(buffering, bfh)

	setlk := func(fh, owner, from, to uint64, typ uint32) {
		h.ok(h.send(lk(fuseproto.OpSetlk, ino, fh, owner, from, to, typ, false)))
	}
	setlk(fh, 1, 0, 9, fuseproto.LockWrite)
	setlk(fh2, 2, 20, 29, fuseproto.LockWrite)
	h.ok(h.write(ino, fh2, 0, words(10, 0, 64)))
	setlk(fh2, 2, 20, 29, fuseproto.LockUnlock)
	setlk(fh, 1, 0, 9, fuseproto.LockUnlock)

	buffering.ok(buffering.write(ino, bfh, 512, words(11, 512, 512)))
	buffering.ok(buffering.sync(fuseproto.OpRelease, ino, bfh))
	h.ok(h.write(ino, fh, 0, words(11, 0, 64)))
	h.ok(h.datasync(ino, fh))
	h.ok(h.dsyncWrite(ino, fh, 0, words(12, 0, 64)))

	setlk(fh, 1, 0, wholeFile, fuseproto.LockWrite)
	h.ok(h.write(ino, fh, 0, words(13, 0, 64)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	fsync := h.send(fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
	h.held = false
	if len(h.sent) == 0 {
		return f // A plant released the lock with nothing committed.
	}
	h.m.TxnDone(&h.ctx, h.takeSent()[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
	h.serve()
	h.settle()
	h.errno(fsync, EIO)

	last := h.open(ino).Fh
	h.ok(h.write(ino, last, 0, words(14, 0, 64)))
	h.held = true
	h.send(lk(fuseproto.OpSetlk, ino, last, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.settleToTxn()
	h.apply(h.takeSent()[0].Txn)
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	h.settleToTxn()
	if len(h.sent) == 0 {
		return f // A plant's successor frees its predecessor's key with nothing committed.
	}
	if p.settleFreesFirst {
		h.held = false
		h.settle()
		return f
	}
	w = h.write(ino, last, 0, words(15, 0, 64))
	h.chunksLand()
	h.ok(w)
	h.held = false
	h.settle()

	h.held = true
	stat := h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
	h.m.left, h.m.plant.lapsedAttrs = 0, p.lapsedAttrs
	h.settle()
	h.m.left = meta.SessionLease
	h.m.Leased(&h.ctx, &h.out)
	h.serve()
	h.held = false
	h.settle()
	h.ok(stat)
	return f
}

// lateWriter is a release that reads the file's keys first, as its mount adopted the file's locks: the commit in flight as
// the process lets go leaves the mount nothing to commit, and another process, under no lock, writes before the key is freed.
func lateWriter(t *testing.T) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	fh2 := h.open(ino).Fh
	h.held = true
	h.successor(h.m.Handles(nil), []Lock{{Ino: ino}})
	lock := h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false))
	h.held = false
	h.settle()
	h.ok(lock)
	h.ok(h.write(ino, fh, 0, pattern(64)))
	h.held = true
	fsync := h.sync(fuseproto.OpFsync, ino, fh)
	h.settleToTxn()
	commit := h.takeSent()
	unlock := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.answerTxn(commit[0])
	h.serve()
	w := h.write(ino, fh2, 0, pattern(64))
	h.chunksLand()
	h.ok(w)
	h.held = false
	h.settle()
	h.ok(fsync)
	h.ok(unlock)
	return f
}

// settleScript is a client whose write finds, in its gap, the bytes of one whose daemon died after a drain and
// never committed them: it settles the file, and commits a size over them. Then it settles over the bytes of a
// live one, whose daemon dies as the purge has spared them, and commits a size over those.
func settleScript(t *testing.T, p plants) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	h.m.plant, h.peers = p, []*mount{h, other}
	other.peers = h.peers
	die := func() { other.successor(other.m.Handles(nil), nil) }

	other.ok(other.write(ino, ofh, 8192, pattern(4096)))
	ask := other.ask(ino)
	ask.Cuts = false
	other.m.Drain(&other.ctx, ask, &other.out)
	other.serve()
	die()
	h.ok(h.write(ino, fh, 12288, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))

	other.errno(other.sync(fuseproto.OpFsync, ino, ofh), EIO)
	other.ok(other.write(ino, ofh, 20480, pattern(4096)))
	h.held = true
	w := h.write(ino, fh, 28672, pattern(4096))
	for (len(h.chunks) == 0 || h.chunks[0].Read) && h.step() {
	}
	die()
	h.held = false
	h.chunksLand()
	h.settle()
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	return f
}

// cutTwice is a mount that writes to 300, uncommitted, and sets the file's size to own, another that then truncates it
// lower, and the first truncating it again before it is asked to drain: it compares the size the other set.
func cutTwice(t *testing.T, p plants, own uint64) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	other.open(ino)
	h.ok(h.write(ino, fh, 100, pattern(200)))
	h.resize(ino, own)
	other.resize(ino, 80)
	h.resize(ino, 40)
	return f
}

// cutTwiceSizes are sizes for cutTwice below the mount's own writes, at their end and past them.
var cutTwiceSizes = []uint64{250, 300, 500}

// unansweredSync is a daemon that dies with a synced WRITE's bytes landed past the size, no commit of them, and beside it a
// write inside the size that it answered. Its successor tells no loss, as no program was told that the WRITE worked, and
// answers the WRITE, sent again, with an error. A close then commits the mtime that the write inside owes. With cut, that
// write reached further, and the node truncated the file: the drain for the purge ended its claim on the size there.
func unansweredSync(t *testing.T, cut bool) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.datasync(ino, fh))
	if !cut {
		h.ok(h.write(ino, fh, 0, pattern(100)))
	} else {
		h.ok(h.write(ino, fh, 0, pattern(300)))
		h.resize(ino, 100)
		h.purgeRuns(ino)
	}
	h.held = true
	r := dsyncReq(ino, fh, 100, pattern(100), 0)
	r.Unique = h.send(r)
	for i := 0; i < 5 && len(h.sent) == 0; i++ {
		h.settleToTxn()
		h.landChunks()
	}
	if len(h.sent) != 1 {
		t.Fatalf("%d commits of the synced WRITE in hand", len(h.sent))
	}
	h.sent, h.reads = nil, nil
	hs := h.m.Handles(nil)
	h.held = false
	h.successor(hs, nil)
	h.held = true
	u := h.resend(r)
	for len(h.chunks) == 0 && len(h.reads)+len(h.sent) > 0 {
		h.settleToTxn()
		for _, s := range h.takeSent() {
			h.answerTxn(s)
		}
		h.serve()
	}
	if len(h.chunks) != 1 {
		t.Fatalf("%d chunk writes in hand", len(h.chunks))
	}
	c := h.chunks[0]
	h.chunks, h.held = nil, false
	h.m.ChunkDone(&h.ctx, &chunkstore.Completion{Token: c.Token, Status: chunkstore.StatusNoSpace, Buf: core.NoBuf}, &h.out)
	h.serve()
	h.errno(u, ENOSPC)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	if a := h.attr(ino); a.Size != 100 {
		t.Fatalf("the file has %d bytes", a.Size)
	}
	return f
}

// syncBeside is a daemon that dies with a synced WRITE landed beside a call of its node that stored the end of an answered write past it,
// an fsync or with own the node's truncate, after another node cut the file lower and before the drain. Its successor tells no loss, as
// the answered write was stored before the cut, and an fsync that comes before the WRITE is sent again leaves the size be.
func syncBeside(t *testing.T, own bool) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	o := otherNode(h)
	o.m.cfg.Trace = f.on(2)
	o.entry(o.lookup(meta.RootInode, "f"))
	o.open(ino)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.held = true
	store := fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh}
	if own {
		store = fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 9000}}
	}
	u := h.send(store)
	h.settleToTxn()
	txn := h.takeSent()[0]
	h.dsyncWrite(ino, fh, 2000, pattern(1000))
	h.chunksLand()
	h.answerTxn(txn)
	h.serve()
	h.ok(u)
	o.resize(ino, 1000)
	h.sent, h.reads, h.held = nil, nil, false
	h.crash()
	if h.ok(h.datasync(ino, fh)); h.attr(ino).Size != 1000 {
		t.Fatalf("the file has %d bytes", h.attr(ino).Size)
	}
	return f
}

// forgetsAnswered is unansweredSync whose write beside it lies past the size too: a program was told that it worked, and the
// successor tells no loss of it and commits none.
func forgetsAnswered() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {7, stepSent, 64, 0}, {7, stepWrote, 64, 1},
		{7, stepSent, 128, 64 << 1}, {7, stepWrote, 128, 64<<1 | 1}, {7, uint64(trace.FileSync), 40, 3},
		{7, uint64(trace.FileAdopted), 0, 1}, {7, stepCommit, 0, 0},
	})
}

// forgetsBeside is forgetsAnswered whose answered write came while a commit of an earlier one was on its way, which did not store it.
func forgetsBeside() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepCommit, 64, 0},
		{7, stepSent, 128, 64 << 1}, {7, stepWrote, 128, 64<<1 | 1}, {7, stepCommitted, 64, 1},
		{7, stepSent, 192, 128 << 1}, {7, stepWrote, 192, 128<<1 | 1}, {7, uint64(trace.FileSync), 40, 3},
		{7, uint64(trace.FileAdopted), 0, 1}, {7, stepCommit, 64, 64},
	})
}

// forgetsOwed is forgetsAnswered whose node truncated the file to the end of the answered write first: its size is
// stored, but its mtime is not, and the successor says that it has nothing left to commit.
func forgetsOwed() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {7, stepSent, 64, 0}, {7, stepWrote, 64, 1},
		{7, uint64(trace.FileResize), 64, 64}, {7, uint64(trace.FileTruncated), 64, 1},
		{7, stepSent, 128, 64 << 1}, {7, stepWrote, 128, 64<<1 | 1}, {7, uint64(trace.FileSync), 40, 3},
		{7, uint64(trace.FileAdopted), 0, 0},
	})
}

// written is the trace of the steps of one file, each a session, a step and its two values.
func written(steps [][4]uint64) *fileTrace {
	f := &fileTrace{}
	for _, s := range steps {
		f.on(uint32(s[0]))(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{9, s[0], s[1], s[2], s[3]}})
	}
	return f
}

const (
	stepOpening, stepOpened   = uint64(trace.FileOpening), uint64(trace.FileOpened)
	stepSent, stepWrote       = uint64(trace.FileSent), uint64(trace.FileWrote)
	stepCommit, stepCommitted = uint64(trace.FileCommit), uint64(trace.FileCommitted)
	stepLocked, stepShared    = uint64(trace.FileLocked), uint64(trace.FileLockShared)
	stepUnlockShared          = uint64(trace.FileUnlockShared)
	stepRelease, stepFree     = uint64(trace.FileUnlock), uint64(trace.FileFree)
	stepUnlocked, stepRefused = uint64(trace.FileUnlocked), uint64(trace.FileRefused)
	stepTruncate, stepResize  = uint64(trace.FileTruncate), uint64(trace.FileResize)
	stepTruncated, stepTimes  = uint64(trace.FileTruncated), uint64(trace.FileTimes)
	stepUnanswered, stepTimed = uint64(trace.FileUnanswered), uint64(trace.FileTimed)
	stepSync, stepSynced      = uint64(trace.FileSync), uint64(trace.FileSynced)
	exclusive                 = uint64(meta.LockExclusive)
)

// twoPeers is a release during which two processes take the lock: one writes and lets go before its
// second commit goes, the other after. A mount ends a release at the first that takes it, so none
// writes this trace; one that did frees the key only once a third commit carries the last write.
func twoPeers(third bool) *fileTrace {
	s := [][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {7, stepLocked, exclusive, 0},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepRelease, 0, 1}, {7, stepCommit, 64, 0},
		{7, stepShared, exclusive, 1}, {7, stepShared, exclusive, 1},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepUnlockShared, 1, 1},
		{7, stepCommitted, 64, 1}, {7, stepCommit, 64, 64},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepUnlockShared, 0, 1}, {7, stepCommitted, 64, 1},
	}
	if third {
		s = append(s, [4]uint64{7, stepCommit, 64, 64}, [4]uint64{7, stepCommitted, 64, 0})
	}
	return written(append(s, [4]uint64{7, stepFree, 0, 0}, [4]uint64{7, stepUnlocked, 0, 1}))
}

// latePeer is lateWriter with the late write under the lock: another process of the node takes it once the commit in flight
// left nothing to store, writes and lets go, and the key is freed with that write not stored.
func latePeer() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {7, stepLocked, exclusive, 0},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepCommit, 64, 0}, {7, stepRelease, 0, 1}, {7, stepCommitted, 64, 0},
		{7, stepShared, exclusive, 0}, {7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepUnlockShared, 0, 1},
		{7, stepFree, 0, 0}, {7, stepUnlocked, 0, 1},
	})
}

// refusedLanded is a commit another node's commit found landed, which its own mount then has refused.
func refusedLanded() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {8, stepOpening, 0, 0}, {8, stepOpened, 0, 0},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, stepCommit, 64, 0},
		{8, stepSent, 128, 64 << 1}, {8, stepWrote, 128, 64<<1 | 1}, {8, stepCommit, 128, 64}, {8, stepCommitted, 128, 0},
		{7, stepRefused, stepCommit, 1},
	})
}

// refusedCut is a truncate another node's commit found landed, which its own mount then has refused.
func refusedCut() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {8, stepOpening, 0, 0}, {8, stepOpened, 0, 0},
		{7, stepSent, 128, 0}, {7, stepWrote, 128, 1}, {7, stepCommit, 128, 0}, {7, stepCommitted, 128, 0},
		{7, stepTruncate, 64, 128},
		{8, stepSent, 64, 0}, {8, stepWrote, 64, 1}, {8, stepCommit, 64, 64}, {8, stepCommitted, 64, 0},
		{7, stepRefused, stepTruncate, 0},
	})
}

// recallPlants are the rules of the recall model whose loss scripts/conform.sh plants recall
// expects its check to reject the script for.
var recallPlants = []struct {
	name string
	p    plants
}{
	{"carriesOnce", plants{carriesOnce: true}},
	{"lapsedAttrs", plants{lapsedAttrs: true}},
	{"answerClearsLater", plants{answerClearsLater: true}},
	{"truncHeldSize", plants{truncHeldSize: true}},
	{"timesLeaveWrites", plants{timesLeaveWrites: true}},
	{"raiseLetsGo", plants{raiseLetsGo: true}},
	{"syncsNothing", plants{syncsNothing: true}},
	{"datasyncUnstamped", plants{datasyncUnstamped: true}},
	{"flushSkipped", plants{flushSkipped: true}},
	{"truncShownSkipped", plants{truncShownSkipped: true}},
	{"freesFirst", plants{freesFirst: true}},
	{"settleFreesFirst", plants{settleFreesFirst: true}},
	{"releaseDropsWrites", plants{releaseDropsWrites: true}},
}

func TestConformScriptedRecall(t *testing.T) {
	recallScript(t, plants{}).write(t, "recall-scripted")
	twoPeers(true).write(t, "recall-scripted-peers")
	for _, own := range cutTwiceSizes {
		cutTwice(t, plants{}, own).write(t, fmt.Sprintf("recall-scripted-cut-%d", own))
	}
	cutToCut(t).write(t, "recall-scripted-cut-to-cut")
	cutPastCommit(t, plants{}).write(t, "recall-scripted-cut-past-commit")
	lateGrowth().write(t, "recall-scripted-late-growth")
	lateTimes().write(t, "recall-scripted-late-times")
	syncBeside(t, false).write(t, "recall-scripted-sync-beside-commit")
	syncBeside(t, true).write(t, "recall-scripted-sync-beside-truncate")
	lateWriter(t).write(t, "recall-scripted-late-writer")
	settleScript(t, plants{}).write(t, "recall-scripted-settle")
	commits, _, _, _ := commitTwice(t)
	commits.write(t, "recall-scripted-commit-twice")
	settleTwice(t).write(t, "recall-scripted-settle-twice")
	unansweredSync(t, false).write(t, "recall-scripted-unanswered-sync")
	unansweredSync(t, true).write(t, "recall-scripted-cut-unanswered-sync")
}

// clearsLater reports whether a commit's answer left its node with nothing to commit though it had
// acknowledged a write since it sent the commit.
func clearsLater(f *fileTrace) bool {
	later := map[uint64]bool{}
	for _, r := range f.recs {
		switch session := r.Fields[1]; trace.FileStep(r.Fields[2]) {
		case trace.FileCommit:
			later[session] = false
		case trace.FileWrote, trace.FileBuffered:
			later[session] = true
		case trace.FileCommitted:
			if later[session] && r.Fields[4] == 0 {
				return true
			}
		}
	}
	return false
}

// Planted answerClearsLater, a commit's answer clears the mark of a write acknowledged since, whose
// own close then commits nothing.
func TestAnAnswerClearingLaterWritesFailsTheScript(t *testing.T) {
	if clearsLater(recallScript(t, plants{})) {
		t.Error("a commit's answer cleared the mark of a write acknowledged since it was sent")
	}
	if !clearsLater(recallScript(t, plants{answerClearsLater: true})) {
		t.Error("the plant cleared no mark of a later write")
	}
}

// Keeps, for scripts/conform.sh plants recall, the script's trace under each plant.
func TestRecallPlantsKeepTraces(t *testing.T) {
	for _, c := range recallPlants {
		recallScript(t, c.p).write(t, "recall-plant-"+c.name)
	}
	twoPeers(false).write(t, "recall-plant-carriesOncePeers")
	for _, own := range cutTwiceSizes {
		cutTwice(t, plants{truncKeepsClaim: true}, own).write(t, fmt.Sprintf("recall-plant-truncKeepsClaim-%d", own))
	}
	cutPastCommit(t, plants{commitKeepsClaim: true}).write(t, "recall-plant-commitKeepsClaim")
	latePeer().write(t, "recall-plant-freesUnderPeer")
	refusedLanded().write(t, "recall-plant-refusesLanded")
	refusedCut().write(t, "recall-plant-refusesCut")
	for name, f := range lateLandings() {
		f.write(t, "recall-plant-"+name)
	}
	settleTwice(t).refusing().write(t, "recall-plant-refusesSettled")
	unansweredSynced().write(t, "recall-plant-syncsUnanswered")
	settleScript(t, plants{unsettled: true}).write(t, "recall-plant-unsettled")
	settleScript(t, plants{extendOverPurge: true}).write(t, "recall-plant-extendOverPurge")
	forgetsAnswered().write(t, "recall-plant-forgetsAnswered")
	forgetsBeside().write(t, "recall-plant-forgetsBeside")
	forgetsOwed().write(t, "recall-plant-forgetsOwed")
}

// The mixed clients run, whose locks, appends, closes, fences and adoptions the check reads.
func TestConformRecallMixed(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newMixRun(t, seed, plants{})
		r.lapsing, r.adopting, r.writeBack = seed%2 == 1, seed%4 == 2, seed%3 == 0
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("recall-mixed-%d", seed))
	})
}

// The truncate run, whose truncates, drains and fsyncs the check reads.
func TestConformRecallTruncate(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack = seed%2 == 1
		r.trace()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("recall-truncate-%d", seed))
	})
}

// The truncate run, whose drains, extensions and settles the purge model's check reads, writing through.
func TestConformPurgeTruncate(t *testing.T) {
	seeds.Run(t, 1, 2, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.tracePurges()
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r.conform.write(t, fmt.Sprintf("purge-truncate-%d", seed))
	})
}

// truncScript is a run in which node B writes past file F's size and node A twice sets the size over some of those
// bytes, which settles them and leaves B its writes, then cuts F, which drops them, and settles once more over a later
// write of B's. The mark B answers a settle's drain with shows what the drains before it left. In each gap settled one
// of the writes ends, on a byte that is not zero, as the check has a byte for a write's end alone.
func truncScript(t *testing.T, p plants) *fileTrace {
	of := newTruncRun(t, 920000, p)
	of.tracePurges()
	r := stuckRunOf(of, false)
	// B's writes wait uncommitted for the settles, longer than the short syncAfter of the seeded runs leaves them.
	for _, d := range r.ds {
		d.g.m.cfg.syncAfter = 0
	}
	f, _ := r.opened()
	write := func(off int64, n int) {
		r.call(nodeB, 0, func(p *sim.Process) { p.Write(off, bytes.Repeat([]byte{1}, n)) })
	}
	truncate := func(to int64) {
		r.call(nodeA, 0, func(p *sim.Process) { p.Truncate(to) })
		r.until("the purge", func() bool { return !r.purging(f.ino) })
	}
	write(8192, 2048)
	write(12288, 1024)
	write(14336, 2048)
	truncate(12288)
	truncate(14336)
	truncate(4096)
	write(6144, 1024)
	truncate(8192)
	return r.conform
}

// scriptedTruncPlants are the rules of the purge model that the script's trace depends on: few of the truncate run's
// seeds reach a state where they matter.
var scriptedTruncPlants = []struct {
	name string
	p    plants
}{
	{"noCut", plants{noCut: true}},
	{"settleCuts", plants{settleCuts: true}},
}

// openedByTwo is a trace of a file, inode 9, that sessions 5 and 6 have open, and what adds a record of the purge's steps and
// of a session's to it.
func openedByTwo() (f *fileTrace, of func(ino uint64, step trace.PurgeStep, a, b, c uint64), file func(session uint64, step trace.FileStep, v, w uint64)) {
	f = &fileTrace{purges: true}
	of = func(ino uint64, step trace.PurgeStep, a, b, c uint64) {
		f.on(1)(trace.Record{Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}})
	}
	file = func(session uint64, step trace.FileStep, v, w uint64) {
		f.on(2)(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{9, session, uint64(step), v, w}})
	}
	of(0, trace.PurgeOwns, 2, 0, 0)
	of(0, trace.PurgeGraceEnds, 2, 0, 0)
	for s := uint64(5); s < 7; s++ {
		of(0, trace.PurgeBegins, s, 0, 0)
		file(s, trace.FileOpening, 0, 0)
		of(9, trace.PurgeOpen, s, 1, 1)
		file(s, trace.FileOpened, 0, 0)
	}
	return f, of, file
}

// fencedCommit is a session that commits one of its two writes past the size, reads the attributes again for the other, and
// sends that commit to the metadata log just before the control plane fences it, so that it applies after. With grown
// another session's commit applies between the two: the late one, which checks the size it read, would then apply nothing.
func fencedCommit(grown bool) *fileTrace {
	f, of, file := openedByTwo()
	txns := uint64(0)
	commit := func(session, size uint64) {
		txns++
		of(0, trace.PurgeTxn, txns, 2<<32, session)
		of(9, trace.PurgeSize, size, 1, 0)
	}
	write := func(session, off, end uint64) {
		file(session, trace.FileSent, end, off<<1)
		file(session, trace.FileWrote, end, off<<1|1)
	}
	write(5, 0, 100)
	write(5, 100, 300)
	commit(5, 100)
	if grown {
		write(6, 100, 200)
	}
	of(0, trace.PurgeFences, 5, 3, 0)
	of(0, trace.PurgeTable, 3, 3, 0)
	if grown {
		commit(6, 200)
	}
	commit(5, 300)
	return f
}

// foundUnheard is a session that has a file settled for the bytes of another live one's write, which are on the disk though
// their writer has yet to hear so. With heard it does right after, and with dies its session is fenced before it could; with
// neither, nothing in the trace says that they landed.
func foundUnheard(heard, dies bool) *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(6, trace.FileSent, 300, 100<<1)
	file(5, trace.FileSettles, 500, 300<<1|1)
	of(0, trace.PurgeTxn, 2, 2<<32, 0)
	of(9, trace.PurgeSize, 100, 1, 0)
	of(9, trace.PurgeEntry, 100, 1, 1)
	if heard {
		file(6, trace.FileWrote, 300, 100<<1|1)
	}
	if dies {
		of(0, trace.PurgeFences, 6, 3, 0)
		of(0, trace.PurgeTable, 3, 3, 0)
	}
	return f
}

// cutSettled is a session that truncates a file to below its own uncommitted write while a settle of the file waits for its
// answer: the truncate cut the write, so the answer to the settle's drain claims none of it.
func cutSettled() *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(6, trace.FileSent, 300, 100<<1)
	file(6, trace.FileWrote, 300, 100<<1|1)
	file(5, trace.FileSettles, 500, 300<<1|1)
	of(0, trace.PurgeTxn, 2, 2<<32, 0)
	of(9, trace.PurgeSize, 100, 1, 0)
	of(9, trace.PurgeEntry, 100, 1, 1)
	of(9, trace.PurgeDrain, 1, 2, 0)
	of(0, trace.PurgeTxn, 3, 2<<32, 6)
	of(9, trace.PurgeSize, 50, 1, 0)
	of(9, trace.PurgeEntry, 50, 1, 0)
	file(6, trace.FileDrain, 2|1<<32, 0)
	of(9, trace.PurgeCounted, 6, 1, 0)
	return f
}

// reopenedUnheard is a session whose release of a file gets no answer, as the owner never hears it, and that opens the file
// again: a drain begun before that open reaches the owner waits for both sessions.
func reopenedUnheard() *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(5, trace.FileReleased, 0, 0)
	file(5, trace.FileOpening, 0, 0)
	of(0, trace.PurgeTxn, 2, 2<<32, 6)
	of(9, trace.PurgeSize, 50, 1, 0)
	of(9, trace.PurgeEntry, 50, 1, 0)
	of(9, trace.PurgeDrain, 1, 2, 0)
	of(9, trace.PurgeOpen, 5, 1, 1)
	file(5, trace.FileOpened, 0, 0)
	return f
}

func TestConformScriptedPurge(t *testing.T) {
	truncScript(t, plants{}).write(t, "purge-scripted-truncates")
	fencedCommit(false).write(t, "purge-scripted-late-commit")
	foundUnheard(true, false).write(t, "purge-scripted-found-unheard")
	foundUnheard(false, true).write(t, "purge-scripted-found-unheard-fenced")
	cutSettled().write(t, "purge-scripted-cut-settled")
	reopenedUnheard().write(t, "purge-scripted-reopened-unheard")
	if os.Getenv("CONFORM_PLANTS") == "" {
		return
	}
	fencedCommit(true).write(t, "purge-plant-lateCommitUnchecked-scripted")
	foundUnheard(false, false).write(t, "purge-plant-foundUnsaid-scripted")
	for _, c := range scriptedTruncPlants {
		truncScript(t, c.p).write(t, "purge-plant-"+c.name+"-scripted")
	}
}

// truncatePlants are the rules of the purge model whose loss scripts/conform.sh plants purge expects
// its check to reject some seed's truncate run for; scriptedTruncPlants has two more. Four have tests of their own
// alone: a drain that cuts a write made since (lateAskCuts) leaves a commit out, and an extension over stale bytes (unsettled) a settle, which no
// line names; a lost reply (replyCuts) and a size held past the stored one (markHeld) meet a drain on too few seeds.
var truncatePlants = []struct {
	name string
	p    plants
}{
	{"extendOverPurge", plants{extendOverPurge: true}},
	{"noDrain", plants{noDrain: true}},
}

// Keeps, for scripts/conform.sh plants purge, the truncate run's traces under each plant.
func TestPurgeTruncatePlantsKeepTraces(t *testing.T) {
	if os.Getenv("CONFORM_DIR") == "" {
		t.Skip("only scripts/conform.sh reads its traces")
	}
	seeds.Run(t, 1, 1, func(seed uint64) {
		for _, c := range truncatePlants {
			r := newTruncRun(t, seed, c.p)
			r.tracePurges()
			_ = r.run() // A plant may break an invariant of the run: its trace ends there.
			r.conform.write(t, fmt.Sprintf("purge-plant-%s-%d", c.name, seed))
		}
	})
}
