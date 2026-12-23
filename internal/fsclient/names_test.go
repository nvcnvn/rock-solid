package fsclient

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// keys counts the keys of inode under tag, or of its pieces with the piece bit set.
func (h *mount) keys(inode uint64, tag byte) int {
	h.t.Helper()
	start := h.m.bound(nil, inode, tag)
	var r meta.ScanResult
	if err := h.s.Scan(start, h.m.bound(nil, inode, tag+1), 1<<10, &r); err != nil {
		h.t.Fatal(err)
	}
	return len(r.KVs)
}

func (h *mount) symlink(dir uint64, name, target string) uint64 {
	return h.send(fuseproto.Request{Opcode: fuseproto.OpSymlink, NodeID: dir, Name: []byte(name), NewName: []byte(target)})
}

func TestASymlinkTargetOf4095BytesIsWrittenAndReadBackInPieces(t *testing.T) {
	h := newMount(t, Config{})
	target := bytes.Repeat([]byte("0123456789abcdef/"), 241)[:SymlinkMax]
	e := h.entry(h.symlink(meta.RootInode, "l", string(target)))
	if e.Attr.Mode != uint32(meta.ModeSymlink|0o777) || e.Attr.Size != SymlinkMax {
		t.Fatalf("symlink's attributes %+v", e.Attr)
	}
	if n := h.keys(e.NodeID, meta.InodeTarget|meta.PieceBit); n != meta.Pieces(SymlinkMax) || n == 0 {
		t.Fatalf("the target is in %d pieces, want %d", n, meta.Pieces(SymlinkMax))
	}
	if got := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReadlink, NodeID: e.NodeID})); !bytes.Equal(got, target) {
		t.Fatalf("readlink read back %d bytes, not the target", len(got))
	}
	short := h.entry(h.symlink(meta.RootInode, "s", "f"))
	if got := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReadlink, NodeID: short.NodeID})); string(got) != "f" {
		t.Fatalf("readlink %q", got)
	}
	h.errno(h.symlink(meta.RootInode, "m", string(append(target, 'x'))), ENAMETOOLONG)
	h.errno(h.symlink(meta.RootInode, "l", "x"), EEXIST)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("l")}))
	h.errno(h.lookup(meta.RootInode, "l"), ENOENT)
}

func TestALinkAddsANameAndALinkAndADirectoryHasNone(t *testing.T) {
	h := newMount(t, Config{})
	ino, _ := h.create(meta.RootInode, "f")
	d := h.mkdir(meta.RootInode, "d")
	link := func(dir uint64, name string, ino uint64) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: dir, OldNodeID: ino, Name: []byte(name)})
	}
	if e := h.entry(link(d, "g", ino)); e.NodeID != ino || e.Attr.Nlink != 2 {
		t.Fatalf("link's entry %+v", e)
	}
	if a := h.attr(ino); a.Nlink != 2 || a.Ctime != h.now {
		t.Fatalf("linked file's attributes %+v", a)
	}
	h.errno(link(d, "g", ino), EEXIST)
	h.errno(link(meta.RootInode, "e", d), EPERM)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	if e := h.entry(h.lookup(d, "g")); e.NodeID != ino || e.Attr.Nlink != 1 {
		t.Fatalf("the other link after an unlink %+v", e)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: d, Name: []byte("g")}))
	h.errno(link(meta.RootInode, "f", ino), ENOENT)
}

func TestMknodMakesFIFOsSocketsDevicesAndFiles(t *testing.T) {
	h := newMount(t, Config{})
	mknod := func(name string, mode, rdev uint32) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpMknod, NodeID: meta.RootInode, Name: []byte(name), Mode: mode, Rdev: rdev})
	}
	for _, c := range []struct {
		name       string
		mode, rdev uint32
	}{{"fifo", 0o010644, 0}, {"sock", 0o140755, 0}, {"null", 0o020666, 1<<8 | 3}, {"sda", 0o060660, 8 << 8}, {"file", 0o100600, 0}} {
		e := h.entry(mknod(c.name, c.mode, c.rdev))
		if e.Attr.Mode != c.mode || e.Attr.Rdev != c.rdev || e.Attr.Size != 0 || e.Attr.Nlink != 1 {
			t.Fatalf("%s: %+v", c.name, e.Attr)
		}
		if l := h.entry(h.lookup(meta.RootInode, c.name)); l.Attr != e.Attr {
			t.Fatalf("%s looked up: %+v, made %+v", c.name, l.Attr, e.Attr)
		}
	}
	h.errno(mknod("dir", 0o040755, 0), EINVAL)
	h.errno(mknod("fifo", 0o010644, 0), EEXIST)
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("null")}))
}

func TestASetgidDirectoryGivesItsGroupAndADirectoryItsSetgid(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: d, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrGID, Mode: 0o2775, GID: 2000}}))
	in := func(dir uint64, op fuseproto.Opcode, name string, mode uint32) fuseproto.Attr {
		t.Helper()
		u := h.send(fuseproto.Request{Opcode: op, NodeID: dir, Name: []byte(name), Mode: mode, UID: 1000, GID: 1000})
		e, _ := fuseproto.DecodeEntry(h.ok(u)[:128])
		return e.Attr
	}
	if a := in(d, fuseproto.OpCreate, "f", uint32(meta.ModeFile|0o644)); a.GID != 2000 || a.Mode != uint32(meta.ModeFile|0o644) {
		t.Fatalf("a file made in a setgid directory: %+v", a)
	}
	if a := in(d, fuseproto.OpMkdir, "e", 0o755); a.GID != 2000 || a.Mode != uint32(meta.ModeDir|0o2755) {
		t.Fatalf("a directory made in a setgid directory: %+v", a)
	}
	if a := in(meta.RootInode, fuseproto.OpCreate, "g", uint32(meta.ModeFile|0o644)); a.GID != 1000 {
		t.Fatalf("a file made in a plain directory: %+v", a)
	}
}

// A successor that adopted the mount knows no directory's attributes until the kernel asks for
// them again, which it does only once the attributes it caches expire: what it makes in a setgid
// directory in that window still takes the directory's group.
func TestASetgidDirectoryGivesItsGroupAtASuccessor(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: d, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode | fuseproto.AttrGID, Mode: 0o2775, GID: 2000}}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.m.nextFh = 1 << 40
	h.m.adopt(nil, &h.out)
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: d, Name: []byte("f"), Mode: uint32(meta.ModeFile | 0o644), UID: 1000, GID: 1000})
	if e, _ := fuseproto.DecodeEntry(h.ok(u)[:128]); e.Attr.GID != 2000 {
		t.Fatalf("a file a successor made in a setgid directory has group %d, want 2000", e.Attr.GID)
	}
}

// An UNLINK right after the kernel's LOOKUP of the name takes the entry and the file's attributes
// from what the LOOKUP read, and only commits its Txn.
func TestAnUnlinkAfterItsLookupReadsNothing(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "f")
	h.entry(h.lookup(meta.RootInode, "f"))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")})
	if len(h.reads) != 0 || len(h.sent) != 1 {
		t.Fatalf("an unlink after its lookup sent %d reads and %d Txns", len(h.reads), len(h.sent))
	}
	h.held = false
	h.answerTxn(h.sent[0])
	h.serve()
	h.ok(u)
	h.errno(h.lookup(meta.RootInode, "f"), ENOENT)
}

// An UNLINK whose cached entry or attributes another node changed since fails its Txn's check and
// goes again from fresh reads: it unlinks the file the name names now, keeps the other name of a
// file another node linked, and answers ENOENT for a name another node removed.
func TestAnUnlinkFromAStaleCacheGoesAgainFromFreshReads(t *testing.T) {
	h := newMount(t, Config{})
	other := *h
	other.m, other.out, other.replies = New(Config{Volume: vol, Session: 8, Mount: 1, SlotLimit: 1 << 20}), Output{}, nil
	other.m.left = meta.SessionLease
	unlink := func(name string) uint64 {
		return h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte(name)})
	}

	h.create(meta.RootInode, "f")
	h.entry(h.lookup(meta.RootInode, "f"))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	theirs, _ := other.create(meta.RootInode, "f")
	h.ok(unlink("f"))
	h.errno(h.lookup(meta.RootInode, "f"), ENOENT)
	if a := h.attr(theirs); a.Nlink != 0 {
		t.Fatalf("the file the name named at the unlink has %d links", a.Nlink)
	}

	ino, _ := h.create(meta.RootInode, "g")
	h.entry(h.lookup(meta.RootInode, "g"))
	other.entry(other.send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte("l")}))
	h.ok(unlink("g"))
	if e := h.entry(h.lookup(meta.RootInode, "l")); e.NodeID != ino || e.Attr.Nlink != 1 {
		t.Fatalf("the other name's entry %+v", e)
	}

	h.entry(h.lookup(meta.RootInode, "l"))
	other.ok(other.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("l")}))
	h.errno(unlink("l"), ENOENT)
}

// An RMDIR of a non-empty directory right after its LOOKUP answers ENOTEMPTY from its one Txn: only
// a failed check of the cached entry sends it again from fresh reads.
func TestAnRmdirFromTheCacheOfANonEmptyDirectoryAnswersAtOnce(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	h.create(d, "f")
	h.entry(h.lookup(meta.RootInode, "d"))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")})
	sent := h.sent
	h.sent = nil
	for _, s := range sent {
		h.answerTxn(s)
	}
	h.serve()
	if len(sent) != 1 || len(h.reads) != 0 || len(h.sent) != 0 {
		t.Fatalf("an rmdir from the cache sent %d Txns, then %d reads and %d Txns", len(sent), len(h.reads), len(h.sent))
	}
	h.held = false
	h.errno(u, ENOTEMPTY)
}

// A listing starts with "." and "..", as every Linux local file system's, NFS's and CephFS's do:
// SQLite's fsdir table (vtabH-3.0) finds "." by reading its directory.
func TestReaddirplusListsDotAndDotDotFirst(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "a")
	fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
	b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Size: 4096}))
	var names []string
	for len(b) > 0 {
		nl := binary.LittleEndian.Uint32(b[128+16:])
		names = append(names, string(b[128+24:128+24+nl]))
		b = b[fuseproto.DirentPlusSize(int(nl)):]
	}
	if len(names) != 3 || names[0] != "." || names[1] != ".." || names[2] != "a" {
		t.Fatalf("listed %q, want [. .. a]", names)
	}
}

func TestReaddirplusListsEveryNameAcrossCalls(t *testing.T) {
	h := newMount(t, Config{})
	names := map[string]bool{}
	for _, n := range []string{"a", "bb", "ccc", "dddd", "eeeee"} {
		h.create(meta.RootInode, n)
		names[n] = true
	}
	names["."], names[".."] = true, true
	fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
	off := uint64(0)
	for range 10 {
		b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Offset: off, Size: 2 * 160}))
		if len(b) == 0 {
			break
		}
		for len(b) > 0 {
			nl := binary.LittleEndian.Uint32(b[128+16:])
			name := string(b[128+24 : 128+24+nl])
			if binary.LittleEndian.Uint64(b) != 0 || !names[name] {
				t.Fatalf("listed %q with node %#x", name, binary.LittleEndian.Uint64(b))
			}
			delete(names, name)
			off = binary.LittleEndian.Uint64(b[128+8:])
			b = b[fuseproto.DirentPlusSize(int(nl)):]
		}
	}
	if len(names) != 0 {
		t.Fatalf("never listed %v", names)
	}
}

// A seekdir to a telldir cookie past the first scan's entries reads on from there, as generic/676
// does in a directory of 4,000 names (#206).
func TestReaddirplusAfterASeekPastAScanReadsOnFromTheCookie(t *testing.T) {
	h := newMount(t, Config{})
	for i := range readdirLimit + 100 {
		h.create(meta.RootInode, fmt.Sprintf("f%04d", i))
	}
	fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
	read := func(off uint64) (names []string, offs []uint64) {
		b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Offset: off, Size: 4096}))
		for len(b) > 0 {
			nl := binary.LittleEndian.Uint32(b[128+16:])
			names, offs = append(names, string(b[128+24:128+24+nl])), append(offs, binary.LittleEndian.Uint64(b[128+8:]))
			b = b[fuseproto.DirentPlusSize(int(nl)):]
		}
		return names, offs
	}
	var all []string
	var cookies []uint64
	for off := uint64(0); ; {
		names, offs := read(off)
		if len(names) == 0 {
			break
		}
		all, cookies, off = append(all, names...), append(cookies, offs...), offs[len(offs)-1]
	}
	if len(all) != readdirLimit+102 {
		t.Fatalf("listed %d names, want %d", len(all), readdirLimit+102)
	}
	for _, i := range []int{readdirLimit + 50, 40, readdirLimit + 90} {
		if names, _ := read(cookies[i]); len(names) == 0 || names[0] != all[i+1] {
			t.Fatalf("after a seek to entry %d's cookie read %.3q, want %q first", i, names, all[i+1])
		}
	}
}

// A READDIRPLUS that lists nothing past a seek leaves the handle where its last listed name is, so a
// read on from there lists nothing again: seekdir to the last entry's telldir cookie, readdir NULL,
// readdir again (glibc calls getdents again at the same offset); and a read past the end after a
// seek past one scan. Both listed names a second time.
func TestReaddirplusAtTheEndAfterASeekListsNoNameAgain(t *testing.T) {
	for _, n := range []int{40, readdirLimit + 10} {
		h := newMount(t, Config{})
		for i := range n {
			h.create(meta.RootInode, fmt.Sprintf("f%05d", i))
		}
		fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
		read := func(off uint64) int {
			b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Offset: off, Size: 4096}))
			names := 0
			for ; len(b) > 0; names++ {
				b = b[fuseproto.DirentPlusSize(int(binary.LittleEndian.Uint32(b[128+16:]))):]
			}
			return names
		}
		end := uint64(n + 2)
		if got := read(end); got != 0 {
			t.Fatalf("%d names: a fresh handle's read at the end listed %d", n, got)
		}
		if got := read(end + 1); got != 0 {
			t.Errorf("%d names: a read past the end after one at the end listed %d", n, got)
		}
		read(0)
		for try := range 2 {
			if got := read(end); got != 0 {
				t.Errorf("%d names: read %d at the end after a read at 0 listed %d", n, try+1, got)
			}
		}
	}
}

// lseek(dir, LLONG_MAX) then getdents reads nothing, as on Linux file systems.
func TestReaddirplusAtLLONGMAXListsNothing(t *testing.T) {
	h := newMount(t, Config{})
	h.create(meta.RootInode, "a")
	fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: meta.RootInode})))
	if b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: meta.RootInode, Fh: fh.Fh, Offset: 1<<63 - 1, Size: 4096})); len(b) != 0 {
		t.Fatalf("listed %d bytes of names", len(b))
	}
}

// open_by_handle_at of a file or directory that left the kernel's cache looks "." up at its node
// ID, and ".." at a directory's to reach the root (fuse_get_dentry and fuse_get_parent,
// fs/fuse/inode.c). A daemon restarted since answers both from the store.
func TestAFileHandleFindsItsInodeAfterADaemonRestart(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	sub := h.mkdir(d, "sub")
	ino, fh := h.create(sub, "f")
	h.ok(h.write(ino, fh, 0, []byte("abc")))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	for _, c := range []struct {
		at   uint64
		name string
		want uint64
	}{{ino, ".", ino}, {sub, ".", sub}, {sub, "..", d}, {d, "..", meta.RootInode}, {meta.RootInode, ".", meta.RootInode}, {meta.RootInode, "..", meta.RootInode}} {
		if e := h.entry(h.lookup(c.at, c.name)); e.NodeID != c.want || e.Attr.Ino != c.want {
			t.Errorf("%q at %#x answered node %#x, inode %#x; want %#x", c.name, c.at, e.NodeID, e.Attr.Ino, c.want)
		}
	}
	o := h.open(ino)
	if got := h.read(ino, o.Fh, 0, 8); string(got) != "abc" {
		t.Errorf("the file opened by its handle reads %q", got)
	}
}

// A handle outlives its file: ENOENT, which the kernel gives the caller as ESTALE, whether the
// file awaits its purge, held open by another node, or is gone, and for an ID no file can have,
// as a client of an NFS re-export may forge. A failed lookup leaves no node behind.
func TestAFileHandleOfADeletedFileFindsNothing(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	if e := h.entry(h.lookup(ino, ".")); e.NodeID != ino || e.Attr.Nlink != 0 {
		t.Errorf("an unlinked file this mount holds open answered %+v", e)
	}
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRmdir, NodeID: meta.RootInode, Name: []byte("d")}))
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	h.setAttr(ino, meta.Attr{Mode: 0o100644})
	next, _ := h.create(meta.RootInode, "f")
	for _, at := range []uint64{ino, d, next + 1<<20} {
		h.errno(h.lookup(at, "."), ENOENT)
		if h.m.nodes[at] != nil {
			t.Errorf("a failed lookup of %#x left its node", at)
		}
	}
	h.errno(h.lookup(d, ".."), ENOENT)
	h.held = true
	for _, at := range []uint64{0, 5 << meta.SeqBits} {
		for _, name := range []string{".", ".."} {
			if u := h.lookup(at, name); len(h.take()) != 0 {
				t.Errorf("%q at %#x, no file's ID, sent a Read, which the router refuses", name, at)
			} else {
				h.errno(u, ENOENT)
			}
		}
	}
}

// A handle of a file whose attributes do not decode is EIO, not a file that is gone.
func TestAFileHandleOfAFileWhoseAttributesDoNotDecodeFailsEIO(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Put(h.m.key(nil, ino, meta.InodeAttr, nil), []byte("corrupt"))}})
	h.errno(h.lookup(ino, "."), EIO)
}

// A listing's ".." names the parent at a daemon that has not looked the directory up through it,
// as one restarted since, or one whose kernel reached the directory by its file handle.
func TestDotDotNamesTheParentAfterARestart(t *testing.T) {
	h := newMount(t, Config{})
	d := h.mkdir(meta.RootInode, "d")
	sub := h.mkdir(d, "sub")
	h.create(sub, "f")
	h.m = New(h.m.cfg)
	h.m.left = meta.SessionLease
	for dir, want := range map[uint64]uint64{sub: d, d: meta.RootInode, meta.RootInode: meta.RootInode} {
		fh, _ := fuseproto.DecodeOpen(h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpOpendir, NodeID: dir})))
		b := h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpReaddirplus, NodeID: dir, Fh: fh.Fh, Size: 4096}))
		b = b[fuseproto.DirentPlusSize(1):]
		if got := binary.LittleEndian.Uint64(b[128:]); got != want {
			t.Errorf("%#x lists .. as %#x, want %#x", dir, got, want)
		}
	}
}

// Two lookups of a deleted file's handle in flight at once are both answered, one of them from the
// other's fetch.
func TestTwoLookupsOfADeletedFilesHandleAreBothAnswered(t *testing.T) {
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: meta.RootInode, Name: []byte("f")}))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh}))
	h.held = true
	a, b := h.lookup(ino, "."), h.lookup(ino, ".")
	h.held = false
	for _, rd := range h.take() {
		h.answerRead(rd)
	}
	h.serve()
	h.errno(a, ENOENT)
	h.errno(b, ENOENT)
	if h.m.Pending() != 0 {
		t.Errorf("%d requests left", h.m.Pending())
	}
}
