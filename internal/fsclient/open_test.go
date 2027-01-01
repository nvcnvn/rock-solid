package fsclient

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func TestAnOpenAfterAChangeDropsTheCache(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.read(ino, fh, 0, 8)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("an open of an unchanged file dropped the cache")
	}
	b := h.attr(ino)
	b.Ctime++
	h.setAttr(ino, b)
	o := h.open(ino)
	if o.Flags&fuseproto.OpenKeepCache != 0 {
		t.Fatal("an open after another node's change kept the cache")
	}
	h.read(ino, o.Fh, 0, 8)
	if o := h.open(ino); o.Flags&fuseproto.OpenKeepCache == 0 {
		t.Fatal("a second open with no change between dropped the cache")
	}
}

// wantRegs fails unless the machine's open and release Reads since the last call are regs, each
// of the mount's session and mount.
func (h *mount) wantRegs(regs ...byte) {
	h.t.Helper()
	var got []byte
	for _, rd := range h.regs {
		if rd.Session != 7 || rd.Mount != 1 {
			h.t.Fatalf("a registration named session %d mount %d", rd.Session, rd.Mount)
		}
		got = append(got, rd.Reg)
	}
	if !bytes.Equal(got, regs) {
		h.t.Fatalf("registrations %v, want %v", got, regs)
	}
	h.regs = nil
}

// Every open and create registers the mount's open at the file's owner, and the file's last
// release deregisters it before its reply; an open that arrives meanwhile waits for that answer,
// so the owner never takes it first.
func TestOpensAndTheLastReleaseRegisterAtTheOwner(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	fh2, err := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})))
	if err != nil {
		t.Fatal(err)
	}
	h.wantRegs(meta.RegOpen)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.wantRegs()
	h.held = true
	rel := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh2.Fh})
	h.wantRegs(meta.RegRelease)
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	if len(h.reads) != 1 || len(h.replies) != 3 {
		t.Fatalf("%d reads sent and %d replies with the last release unanswered", len(h.reads), len(h.replies))
	}
	h.held = false
	rd := h.reads[0]
	h.reads = nil
	h.answerRead(rd)
	h.serve()
	h.ok(rel)
	h.ok(open)
	h.wantRegs(meta.RegOpen)
}

// An open holds its file until its registration is answered, so a last release the kernel sends
// meanwhile waits and, no longer the last, deregisters nothing: the owner keeps the mount's open.
func TestAReleaseBehindAnOpenWaitsForItsRegistration(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.wantRegs(meta.RegOpen)
	h.held = true
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino})
	rel := h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh})
	h.held = false
	reads := h.reads
	h.reads = nil
	for _, rd := range reads {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(open)
	h.ok(rel)
	h.wantRegs(meta.RegOpen)
	if n := h.m.nodes[ino]; n == nil || n.opens != 1 {
		t.Fatal("the mount does not hold the open it registered")
	}
}

// A new owner's re-registration names each file the mount has open under its session, and an open
// or CREATE whose registration is in flight registers again once answered, since the owner that
// answered it may have failed: its handle comes only from the second answer. A fence leaves no
// file to name.
func TestAReclaimNamesTheOpenFilesAndARegistrationInFlightGoesAgain(t *testing.T) {
	h := newMount(t, Config{})
	f, _ := h.create(meta.RootInode, "f")
	g, gh := h.create(meta.RootInode, "g")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: g, Fh: gh}))
	h.wantRegs(meta.RegOpen, meta.RegOpen, meta.RegRelease)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f}) {
		t.Fatalf("a reclaim names %v, want %v", got, []uint64{f})
	}
	h.held = true
	open := h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: g})
	create := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("n"), Mode: uint32(meta.ModeFile | 0o644)})
	var regs []Read
	for len(regs) < 2 {
		reads, sent := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range reads {
			if rd.Reg != meta.RegNone {
				regs = append(regs, rd)
			} else {
				h.answerRead(rd)
			}
		}
		for _, s := range sent {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.wantRegs(meta.RegOpen, meta.RegOpen)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f}) {
		t.Fatalf("with two registrations in flight a reclaim names %v, want %v", got, []uint64{f})
	}
	h.held = false
	for _, rd := range regs {
		h.answerRead(rd)
	}
	h.serve()
	h.ok(open)
	n := h.entry(create).NodeID
	h.wantRegs(meta.RegOpen, meta.RegOpen)
	if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{f, g, n}) {
		t.Fatalf("a reclaim names %v, want %v", got, []uint64{f, g, n})
	}
	h.m.SetSession(8, &Output{})
	if got := h.m.Reclaim(nil); len(got) != 0 {
		t.Fatalf("after a fence a reclaim names %v", got)
	}
}

// A new owner hears of the open of a CREATE that cuts a file already there, though it asked while the cut
// was on its way, after the owner before it had answered the registration: a file no owner counts as open
// is freed at its unlink, under its handle. The CREATE registers again before it gives the handle, and only
// then, once for each ask.
func TestACreateCuttingAFileRegistersAgainWhenItsOwnerFailedMeanwhile(t *testing.T) {
	for _, asks := range []int{0, 1, 2} {
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "f")
		h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
		h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		h.held = true
		create := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oTrunc | 1})
		h.settleToTxn()
		h.answerTxn(h.takeSent()[0]) // Its create finds the name.
		h.serve()
		h.settleToTxn()
		h.m.OpenerDone(&h.ctx, h.openers[0].Token, &Creds{Override: true}, &h.out)
		h.serve()
		h.settleToTxn()
		cut := h.takeSent()[0]
		h.regs = nil

		ask := func() {
			if got := h.m.Reclaim(nil); len(got) != 0 {
				t.Fatalf("a reclaim names %v before the handle is given", got)
			}
			h.regs = nil
		}
		if asks > 0 {
			ask()
		}
		h.answerTxn(cut)
		h.serve()
		if asks > 1 {
			if len(h.regs) != 1 {
				t.Fatalf("%d registrations once the cut was answered, want 1", len(h.regs))
			}
			ask()
		}
		h.held = false
		h.settle()
		if e := h.entry(create); e.NodeID != ino || e.Attr.Size != 0 {
			t.Errorf("%d asks: the CREATE answered %+v", asks, e)
		}
		if want := min(asks, 1); len(h.regs) != want {
			t.Errorf("%d asks: %d registrations since the last, want %d", asks, len(h.regs), want)
		}
		if got := h.m.Reclaim(nil); !slices.Equal(got, []uint64{ino}) {
			t.Errorf("%d asks: a later reclaim names %v", asks, got)
		}
	}
}

// A CREATE whose file another node unlinks between its Txn and its registering Read answers
// ESTALE, on which the kernel looks the name up and creates it again: the owner takes no open of
// an orphan, as purge.tla's Open needs a link, so the mount has no handle to give.
func TestACreateWhoseFileIsUnlinkedBeforeItRegistersFails(t *testing.T) {
	createChangedBeforeItRegisters(t, ESTALE, func(h *mount, ino uint64) {
		a := h.attr(ino)
		var f meta.FS
		f.Volume = vol
		if err := f.Unlink(meta.RootInode, []byte("f"), ino, &a, h.now); err != nil {
			t.Fatal(err)
		}
		h.apply(&f.Txn)
	})
}

// A CREATE whose registering Read finds attributes that do not decode fails EIO, not ESTALE.
func TestACreateWhoseAttributesDoNotDecodeAtItsRegistrationFailsEIO(t *testing.T) {
	createChangedBeforeItRegisters(t, EIO, func(h *mount, ino uint64) {
		h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(h.m.key(nil, ino, meta.InodeAttr, nil), []byte("corrupt"))}})
	})
}

func createChangedBeforeItRegisters(t *testing.T, want fuseproto.Errno, change func(h *mount, ino uint64)) {
	h := newMount(t, Config{})
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644)})
	for len(h.reads)+len(h.sent) > 0 {
		reads, sent := h.reads, h.sent
		h.reads, h.sent = nil, nil
		for _, rd := range reads {
			if rd.Reg == meta.RegOpen {
				var k meta.Key
				if err := meta.DecodeKey(rd.Start, &k); err != nil {
					t.Fatal(err)
				}
				change(h, k.Inode)
			}
			h.answerRead(rd)
		}
		for _, s := range sent {
			h.answerTxn(s)
		}
		h.serve()
	}
	h.held = false
	h.serve()
	h.errno(u, want)
}

// An unlink, of an open file or not, and a rename over a file each leave the inode an orphan for
// its owner to free, and an open of an orphan the mount does not have open is ESTALE.
func TestAnUnlinkLeavesAnOrphanForTheOwner(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	other, fh := h.create(meta.RootInode, "g")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: other, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("g")}))
	h.create(meta.RootInode, "h")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("h"), NewDir: meta.RootInode, NewName: []byte("f")}))
	for _, i := range []uint64{ino, other} {
		var k meta.Key
		if kvs := h.scanNow(Read{Start: h.m.key(nil, i, meta.SlotOrphan, nil), End: h.m.key(nil, i, meta.SlotOrphan+1, nil), Limit: 1}); len(kvs) != 1 ||
			meta.DecodeKey(kvs[0].Key, &k) != nil || k.ID != i {
			t.Fatalf("inode %#x is not an orphan: %v", i, kvs)
		}
	}
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: other}), ESTALE)
}

// An open whose file another node unlinks between the kernel's LOOKUP and OPEN opens the file
// created under the name since, as open(2), O_CREAT or not, must, or fails ENOENT once the name
// is gone (issue #159): the OPEN answers ESTALE and the kernel walks the path again.
func TestAnOpenOfAFileUnlinkedSinceItsLookupOpensTheNameAgain(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	for _, name := range []string{"f", "g"} {
		ino, fh := other.create(meta.RootInode, name)
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	}
	var now core.Tick
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.NewMount(func() core.Tick { return now }, hist)
	h.kernel(k, -1)
	var made uint64
	opened := func(name string, recreate bool) sim.Op {
		p := k.Process(0)
		p.Open(name, 2)
		h.kernel(k, 1)
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)}))
		if recreate {
			made, _ = other.create(meta.RootInode, name)
		}
		h.kernel(k, -1)
		if p.Busy() {
			t.Fatalf("the open of %s did not end", name)
		}
		ops := hist.Ops()
		return ops[len(ops)-1]
	}
	if op := opened("f", true); op.Output[0] != 0 || op.Output[1] != made {
		t.Fatalf("an open across another node's replacing of f answered errno %d inode %#x, want inode %#x", op.Output[0], op.Output[1], made)
	}
	if op := opened("g", false); op.Output[0] != uint64(ENOENT) {
		t.Fatalf("an open across another node's unlink of g answered errno %d, want ENOENT", op.Output[0])
	}
}

// A CREATE without O_EXCL whose name another node created first opens that file, as open(2)
// would, and with O_TRUNC truncates it as a size setattr does, the kernel sending none; with
// O_EXCL it fails EEXIST.
func TestACreateWithoutExclOpensTheFileAnotherNodeCreatedFirst(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	ino, _ := other.create(meta.RootInode, "f")
	if got, fh := h.create(meta.RootInode, "f"); got != ino || fh == 0 {
		t.Fatalf("create opened inode %#x handle %d, want inode %#x", got, fh, ino)
	}
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oExcl}), EEXIST)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oTrunc}))
	ow := other.open(ino).Fh
	other.ok(other.write(ino, ow, 0, []byte("12345678")))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: ow}))
	r := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), Flags: oTrunc}))
	if e, _ := fuseproto.DecodeEntry(r[:128]); e.NodeID != ino || e.Attr.Size != 0 {
		t.Fatalf("a CREATE with O_TRUNC answered %+v", e)
	}
	if a := h.attr(ino); a.Size != 0 || a.AllocEnd != 0 {
		t.Fatalf("a CREATE with O_TRUNC left %+v", a)
	}
	other.mkdir(meta.RootInode, "d")
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("d"), Mode: uint32(meta.ModeFile | 0o644)}), EISDIR)
}

// A CREATE that opens another node's file checks the opener's access as open(2) would, since the
// kernel skips its own check of a file the reply says was created: another uid's O_RDWR, or
// O_RDONLY with O_TRUNC, of a 0600 file answers EACCES, while its owner, a uid of its group on
// a 0660 file and a process with CAP_DAC_OVERRIDE open it; O_TRUNC asks for write access, which a
// 0640 file's group lacks. Root without the capability is checked like any uid, a supplementary
// group counts as the gid does, and an opener whose credentials cannot be read is refused.
func TestACreateOpeningAnotherNodesFileChecksTheOpenersAccess(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	const root, member, gone = 10, 11, 12
	h.creds = map[uint32]*Creds{root: {Override: true}, member: {Groups: []uint32{5, 1000}}, gone: nil}
	open := func(name string, uid, gid, pid, flags uint32) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte(name), Mode: uint32(meta.ModeFile | 0o644), UID: uid, GID: gid, PID: pid, Flags: flags})
	}
	const oRDWR = 2
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("p"), Mode: uint32(meta.ModeFile | 0o600), UID: 1000, GID: 1000}))
	h.errno(open("p", 1001, 1001, 1, oRDWR), EACCES)
	h.errno(open("p", 1001, 1000, 1, oTrunc), EACCES)
	h.ok(open("p", 1000, 1000, 1, oRDWR))
	h.ok(open("p", 0, 0, root, oRDWR))
	h.errno(open("p", 0, 0, 1, oRDWR), EACCES)
	h.errno(open("p", 1000, 1000, gone, oRDWR), EACCES)
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("g"), Mode: uint32(meta.ModeFile | 0o660), UID: 1000, GID: 1000}))
	h.ok(open("g", 1001, 1000, 1, oRDWR))
	h.errno(open("g", 1001, 1001, 1, 0), EACCES)
	h.ok(open("g", 1001, 1001, member, oRDWR))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("r"), Mode: uint32(meta.ModeFile | 0o640), UID: 1000, GID: 1000}))
	h.errno(open("r", 1001, 1000, 1, oTrunc), EACCES)
	h.ok(open("r", 1001, 1000, 1, 0))
}

// A read after a write() on the same node returns its bytes though a page the write filled left
// the cache before its WRITE went out (issue #151): the writer fills page 1 and waits for page 2,
// which a reader's READ holds; another node's commit makes a third process's open drop the pages,
// and its read of page 1 is answered from the chunks with the old bytes, as the daemon has no
// WRITE yet; once the WRITE is answered, the third process reads page 1 again.
func TestAReadAfterAWriteWhosePageLeftTheCacheReturnsIt(t *testing.T) {
	readAfterAWriteWhosePageLeftTheCache(t, false, false)
}

// The same with the writer's next write() answered while the reader's GETATTR is in flight: the
// kernel drops that GETATTR's answer (fuse_change_attributes_i, attr_version) and the read
// returns the page it holds, so the attribute fetch after the write does not always drop it.
func TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItBesideALaterWrite(t *testing.T) {
	t.Skip("issue #185, a Tier 1 limit until a kernel fix: tech-debts.md, a read beside an unsynchronized write held off")
	readAfterAWriteWhosePageLeftTheCache(t, false, true)
}

// The same with every request's PID 0, as the kernel sends them when the reading and writing
// threads live outside the mounter's PID namespace: the chart's mounter pod has a PID namespace
// of its own, so every application pod's request reaches the daemon with PID 0.
func TestAReadAfterAWriteWhosePageLeftTheCacheReturnsItWithNoThreadIDs(t *testing.T) {
	readAfterAWriteWhosePageLeftTheCache(t, true, false)
}

func readAfterAWriteWhosePageLeftTheCache(t *testing.T, noPID, laterWrite bool) {
	h, k, w, _, o, want := writeWhosePageLeftTheCache(t, noPID)
	o.Read(sim.PageSize, 8)
	if laterWrite {
		var getattr [][]byte
		for fr, ok := k.Read(); ok; fr, ok = k.Read() {
			if fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) == fuseproto.OpGetattr {
				getattr = append(getattr, fr)
				continue
			}
			h.frame(k, fr)
		}
		w.Write(0, words(4, 0, 8))
		h.kernel(k, -1)
		if w.Busy() || len(getattr) == 0 {
			t.Fatalf("the later write is busy %v, %d GETATTRs held", w.Busy(), len(getattr))
		}
		for _, fr := range getattr {
			h.frame(k, fr)
		}
	}
	h.kernel(k, -1)
	if !bytes.Equal(o.Data, want[:8]) {
		t.Fatalf("a read after the node's write returned %x over it, want its %x", o.Data, want[:8])
	}
}

// A read after a write() on the same node returns its bytes when its GETATTR rides a later one:
// - the write's page 1 leaves the cache and a read puts the old bytes back, as above;
// - the reader reads page 1 again, and the daemon fetches the attributes for its GETATTR;
// - the writer's next write() is answered, so the kernel will drop that GETATTR's answer;
// - the writer reads, and its GETATTR fetches the attributes too;
// - the reader's fetch is answered, stale for the WRITE, and its GETATTR rides the writer's;
// - the writer's fetch is answered, and both GETATTRs answer.
// The writer's answer, which the kernel takes, has to reach it first and drop page 1, or the
// reader's, dropped, lets the read return the old page 1 from the cache.
func TestAReadWhoseGetattrRidesALaterOneReturnsTheNodesWrite(t *testing.T) {
	h, k, w, _, o, want := writeWhosePageLeftTheCache(t, false)
	fetching := func() []Read {
		fr, ok := k.Read()
		if !ok || fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) != fuseproto.OpGetattr {
			t.Fatal("the read sent no GETATTR")
		}
		h.held = true
		h.frame(k, fr)
		h.held = false
		return h.take()
	}
	o.Read(sim.PageSize, 8)
	reader := fetching()
	w.Write(0, words(4, 0, 8))
	h.kernel(k, -1)
	if w.Busy() {
		t.Fatal("the later write is busy")
	}
	w.Read(2*sim.PageSize, 8)
	writer := fetching()
	for _, rd := range append(reader, writer...) {
		h.answerRead(rd)
		h.serve()
	}
	h.deliver(k)
	h.kernel(k, -1)
	if !bytes.Equal(o.Data, want[:8]) {
		t.Fatalf("a read after the node's write returned %x over it, want its %x", o.Data, want[:8])
	}
}

// A read after a write() on the same node returns its bytes when its GETATTR and a later one ride
// the fetch of a LOOKUP sent before the later one:
// - the write's page 1 leaves the cache and a read puts the old bytes back, as above;
// - the reader reads page 1 again, and the daemon fetches the attributes for its GETATTR;
// - a fourth process opens f, and its LOOKUP's entry read is out;
// - the writer's next write() is answered: the kernel will drop the answers to both;
// - the writer reads, and its GETATTR fetches; page 2's reader reads again, and its GETATTR fetches;
// - the LOOKUP's entry is answered, and it fetches the attributes last;
// - the reader's and the writer's fetches are answered, stale, and both ride the LOOKUP's;
// - the LOOKUP's fetch is answered: the LOOKUP answers, then its riders.
// The writer's answer, the first the kernel takes, has to reach it before the reader's.
func TestAReadWhoseGetattrRidesALookupSentBeforeALaterGetattrReturnsTheNodesWrite(t *testing.T) {
	h, k, w, r, o, want := writeWhosePageLeftTheCache(t, false)
	held := func(op fuseproto.Opcode) []Read {
		fr, ok := k.Read()
		if !ok || fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) != op {
			t.Fatalf("no %v sent", op)
		}
		h.held = true
		h.frame(k, fr)
		h.held = false
		return h.take()
	}
	o.Read(sim.PageSize, 8)
	reader := held(fuseproto.OpGetattr)
	k.Process(4).Open("f", 0)
	entry := held(fuseproto.OpLookup)
	w.Write(0, words(4, 0, 8))
	h.kernel(k, -1)
	if w.Busy() {
		t.Fatal("the later write is busy")
	}
	w.Read(2*sim.PageSize, 8)
	writer := held(fuseproto.OpGetattr)
	r.Read(2*sim.PageSize, 8)
	stat := held(fuseproto.OpGetattr)
	h.held = true
	for _, rd := range entry {
		h.answerRead(rd)
	}
	h.serve()
	h.held = false
	lookup := h.take()
	for _, rd := range append(append(reader, writer...), lookup...) {
		h.answerRead(rd)
		h.serve()
	}
	h.deliver(k)
	for _, rd := range stat {
		h.answerRead(rd)
		h.serve()
	}
	h.deliver(k)
	h.kernel(k, -1)
	if !bytes.Equal(o.Data, want[:8]) {
		t.Fatalf("a read after the node's write returned %x over it, want its %x", o.Data, want[:8])
	}
}

// writeWhosePageLeftTheCache has w write page 1 of a 3-page file while r's READ of page 2 holds it
// back, o's open after another node's change drop page 1 and o's read put the old bytes back, and
// then the write end; want is what w wrote.
func writeWhosePageLeftTheCache(t *testing.T, noPID bool) (h *mount, k *sim.Mount, w, r, o *sim.Process, want []byte) {
	h, k, ino := pagedFile(t, 3)
	h.noPID, k.NoGap = noPID, true
	w, r, o = k.Process(1), k.Process(2), k.Process(3)
	w.Open("f", 2)
	r.Open("f", 0)
	h.kernel(k, -1)
	r.Read(2*sim.PageSize, 8)
	var held [][]byte
	for fr, ok := k.Read(); ok; fr, ok = k.Read() {
		if fuseproto.Opcode(binary.LittleEndian.Uint32(fr[4:])) == fuseproto.OpRead {
			held = append(held, fr)
			continue
		}
		h.frame(k, fr)
	}
	want = words(3, sim.PageSize, sim.PageSize+8)
	w.Write(sim.PageSize, want)
	a := h.attr(ino)
	a.Mtime += 1e9
	h.setAttr(ino, a)
	o.Open("f", 0)
	h.kernel(k, -1)
	o.Read(sim.PageSize, 8)
	h.kernel(k, -1)
	for _, fr := range held {
		h.frame(k, fr)
	}
	h.kernel(k, -1)
	if w.Busy() || w.Errno != 0 {
		t.Fatalf("the write is busy %v, errno %d", w.Busy(), w.Errno)
	}
	return h, k, w, r, o, want
}

// An open of a name another node replaces by rename twice, once in each walk's LOOKUP-to-OPEN
// round trip, never finds the name absent, yet the kernel retries an ESTALE once only.
func TestAnOpenAcrossTwoRenamesOverItsNameOpensTheFile(t *testing.T) {
	t.Skip("owed by later.md's **An OPEN may take an orphan not yet purged**")
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	ino, fh := other.create(meta.RootInode, "f")
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	var now core.Tick
	hist := sim.NewHistory(sim.New(1, sim.DefaultSettings()), 16)
	k := sim.NewMount(func() core.Tick { return now }, hist)
	h.kernel(k, -1)
	replace := func() {
		ino, fh := other.create(meta.RootInode, "tmp")
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
		other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: meta.RootInode, Name: []byte("tmp"), NewDir: meta.RootInode, NewName: []byte("f")}))
	}
	p := k.Process(1)
	p.Open("f", 0)
	h.kernel(k, 1)
	replace()
	h.kernel(k, 2)
	replace()
	h.kernel(k, -1)
	ops := hist.Ops()
	if op := ops[len(ops)-1]; op.Output[0] != 0 {
		t.Fatalf("an open of f, a name that always existed, answered errno %d", op.Output[0])
	}
}

// An OPEN that reads attributes it cannot decode fails EIO, as a LOOKUP of an entry it cannot
// decode does: the kernel would walk the path again on ESTALE and find the same value.
func TestAnOpenOfAFileWhoseAttributesDoNotDecodeFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(h.m.key(nil, ino, meta.InodeAttr, nil), []byte("corrupt"))}})
	h.errno(h.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: ino}), EIO)
}
