package meta

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// fsEntry is an entry a walk of the volume found.
type fsEntry struct {
	dir   uint64
	name  string
	inode uint64
	mode  uint64
}

// fsWork builds a random client operation on volume 5 from what it reads at each send, as a
// daemon rebuilds a resent request.
type fsWork struct {
	h    *fsT
	ino  uint64
	slot uint32
	now  int64
	// child, when set, gives a new inode's ID in place of w's own numbering: a new file's in
	// dir's slot, a directory's too unless it takes a fresh slot, and false while none is reserved.
	child func(dir uint64, mkdir bool) (uint64, bool)
	// moving is the entry the last link or cross-directory rename built puts its inode at.
	moving fsEntry
}

func (w *fsWork) scan(inode uint64, tags ...byte) []KV {
	var lo, hi FS
	lo.Volume, hi.Volume = 5, 5
	end := append([]byte{}, tags...)
	end[len(end)-1]++
	var r ScanResult
	if err := w.h.s.Scan(lo.bound(inode, tags...), hi.bound(inode, end...), 1<<20, &r); err != nil {
		w.h.t.Fatal(err)
	}
	return r.KVs
}

// walk is every directory and every entry reachable from the root; it fails the test on a
// directory reached twice, which a loop would otherwise make endless.
func (w *fsWork) walk() (dirs []uint64, entries []fsEntry) {
	dirs = []uint64{RootInode}
	seen := map[uint64]bool{RootInode: true}
	for i := 0; i < len(dirs); i++ {
		for _, kv := range w.scan(dirs[i], InodeEntry) {
			var k Key
			inode, mode, err := DecodeEntry(kv.Value)
			if err != nil || DecodeKey(kv.Key, &k) != nil {
				w.h.t.Fatalf("entry %x: %v", kv.Key, err)
			}
			entries = append(entries, fsEntry{dirs[i], string(k.Name), inode, mode})
			if mode == ModeDir {
				if seen[inode] {
					w.h.t.Fatalf("directory %x is reached twice", inode)
				}
				seen[inode] = true
				dirs = append(dirs, inode)
			}
		}
	}
	return dirs, entries
}

func (w *fsWork) attr(inode uint64) *Attr {
	v, ok := w.h.s.tree.Get(w.h.key(inode, InodeAttr, ""))
	if !ok {
		return nil
	}
	var a Attr
	if err := DecodeAttr(v, &a); err != nil {
		w.h.t.Fatalf("attributes of %x: %v", inode, err)
	}
	return &a
}

// fsOp is a client request's arguments, which a resend repeats: the directory and name, the
// entry, whose inode an unlink, rmdir or rename looks up again by its name and other operations
// keep, and a seed for the rest.
type fsOp struct {
	kind  int
	dir   uint64
	name  []byte
	e     fsEntry
	child uint64
	seed  uint64
}

// request picks a mutating operation and its arguments, and returns the builder of each of its
// sends, which reads the volume again as a daemon does for a resent request. Where the read
// answers with an errno, a request never built reports false and sends nothing, and one built
// before sends its first Txn again, whose replay key holds the result if it committed.
func (w *fsWork) request(rng *rand.Rand, req Request) func() (Txn, bool) {
	dirs, entries := w.walk()
	o := fsOp{kind: rng.IntN(12), dir: dirs[rng.IntN(len(dirs))], name: b([]string{"a", "b", "c"}[rng.IntN(3)]), seed: rng.Uint64()}
	if len(entries) > 0 {
		o.e = entries[rng.IntN(len(entries))]
	} else if o.kind != 1 && o.kind != 7 {
		o.kind = 0
	}
	switch {
	case w.child == nil:
		o.child = ino(0, 2+w.ino)
		w.ino++
		if o.kind == 1 && rng.IntN(4) == 0 {
			w.slot++
			o.child = ino(w.slot, 1)
		}
	case o.kind <= 1:
		var ok bool
		if o.child, ok = w.child(o.dir, o.kind == 1); !ok {
			return func() (Txn, bool) { return Txn{}, false }
		}
	}
	return w.sender(o, req)
}

// sender returns the builder of each send of o under req, as request does.
func (w *fsWork) sender(o fsOp, req Request) func() (Txn, bool) {
	var first *Txn
	return func() (Txn, bool) {
		w.now += second
		w.h.f.Req = &req
		switch {
		case w.build(&o) == nil:
			if first == nil {
				t := w.h.built()
				first = &t
			}
			return w.h.f.Txn, true
		case first != nil:
			return *first, true
		}
		return Txn{}, false
	}
}

// stamped is a with its mtime and ctime at now.
func stamped(a Attr, now int64) *Attr {
	a.Mtime, a.Ctime = now, now
	return &a
}

var errNoOp = errors.New("the daemon answers with an errno")

func (w *fsWork) build(o *fsOp) error {
	f, now, rng := &w.h.f, w.now, rand.New(rand.NewPCG(o.seed, 2))
	e, a := o.e, (*Attr)(nil)
	w.moving = fsEntry{}
	if e.inode != 0 {
		byName := o.kind == 3 || o.kind == 4 || o.kind == 5
		if v, ok := w.h.s.tree.Get(w.h.key(e.dir, InodeEntry, e.name)); ok && byName {
			e.inode, e.mode, _ = DecodeEntry(v)
		} else if byName {
			return errNoOp
		}
		a = w.attr(e.inode)
	}
	if w.attr(o.dir) == nil || a == nil && o.kind >= 2 && o.kind != 7 {
		return errNoOp
	}
	if e.mode == ModeDir && (o.kind == 2 || o.kind == 3 || o.kind == 6) || e.mode != ModeDir && o.kind == 4 {
		return errNoOp
	}
	if o.kind == 2 || o.kind == 5 && e.dir != o.dir {
		w.moving = fsEntry{dir: o.dir, name: string(o.name), inode: e.inode}
	}
	switch o.kind {
	case 0:
		if rng.IntN(3) == 0 {
			return f.Create(o.dir, w.h.up(o.dir), o.name, o.child, stamped(symlinkA, now), bytes.Repeat([]byte("t"), 1+rng.IntN(2500)), now)
		}
		return f.Create(o.dir, w.h.up(o.dir), o.name, o.child, stamped(plain, now), nil, now)
	case 1:
		return f.Mkdir(o.dir, w.h.up(o.dir), o.name, o.child, stamped(rootDir, now), o.child&seqMask == 1, now)
	case 2:
		return f.Link(o.dir, w.h.up(o.dir), o.name, e.inode, a, now)
	case 3:
		return f.Unlink(e.dir, b(e.name), e.inode, a, now)
	case 4:
		return f.Rmdir(e.dir, b(e.name), e.inode, now)
	case 5:
		r := Rename{SrcDir: e.dir, DstDir: o.dir, Src: b(e.name), Dst: o.name, Child: e.inode, ChildMode: e.mode}
		if v, ok := w.h.s.tree.Get(w.h.key(o.dir, InodeEntry, string(o.name))); ok {
			over, mode, _ := DecodeEntry(v)
			oa := w.attr(over)
			if over == e.inode || (mode == ModeDir) != (e.mode == ModeDir) || oa == nil {
				return errNoOp
			}
			r.Over, r.OverAttr = over, oa
		}
		for d := o.dir; d != RootInode; {
			v, ok := w.h.s.tree.Get(w.h.key(d, InodeParent, ""))
			p, err := DecodeParent(v)
			if !ok || err != nil {
				return errNoOp
			}
			r.Ancestors = append(r.Ancestors, Ancestor{d, p})
			d = p
		}
		return f.Rename(&r, now)
	case 6:
		n := *a
		n.Size = rng.Uint64N(3 * core.ChunkSize)
		n.AllocEnd = max(n.AllocEnd, Chunks(n.Size))
		n.Mtime = Mtime(a.Mtime, now, 0)
		return f.SetAttr(e.inode, a, &n, w.h.purge(e.inode))
	case 7:
		return f.SetDirAttr(o.dir, w.h.up(o.dir), now, Field{AttrMode, ModeDir | uint64(rng.IntN(0o1000))})
	case 8:
		var held []Holder
		for _, kv := range w.scan(e.inode, InodeLock) {
			var k Key
			if err := DecodeKey(kv.Key, &k); err != nil {
				w.h.t.Fatal(err)
			}
			held = append(held, Holder{k.Mode, k.Session, true, nil})
		}
		return f.Lock(e.inode, LockShared+byte(rng.IntN(2)), 7+rng.Uint64N(2), held, nil, 0, 0)
	case 9:
		return f.Unlock(e.inode, LockShared+byte(rng.IntN(2)), 7+rng.Uint64N(2), nil, nil, 0)
	}
	head, ok := w.h.s.tree.Get(w.h.key(e.inode, InodeXattr, "user.x"))
	if !ok && o.kind == 11 {
		return errNoOp
	}
	head = bytes.Clone(head)
	if o.kind == 11 {
		return f.RemoveXattr(e.inode, a, w.h.up(e.inode), b("user.x"), head, 0)
	}
	return f.SetXattr(e.inode, a, w.h.up(e.inode), b("user.x"), bytes.Repeat([]byte("v"), rng.IntN(2500)), head, rng.IntN(3) == 0, 0)
}

func fsResendRun(t *testing.T, seed uint64) error {
	h := newFS(t)
	h.f.CaseIndex = seed%2 == 0
	w := &fsWork{h: h}
	rng := rand.New(rand.NewPCG(seed, 1))
	return resendRun(t, h.s, seed, rng, 300, func(mount uint32, id, oldest uint64) func() (Txn, bool) {
		return w.request(rng, Request{Session: 7, Mount: mount, ID: id, Oldest: oldest})
	})
}

// TestResentFSOpsAreSent checks that the resend test sends unlink, rmdir and rename's first Txn
// again after it committed, when a new read no longer finds the name.
func TestResentFSOpsAreSent(t *testing.T) {
	resent := 0
	for seed := uint64(1); seed <= 20; seed++ {
		h := newFS(t)
		w := &fsWork{h: h}
		rng := rand.New(rand.NewPCG(seed, 1))
		err := resendRun(t, h.s, seed, rng, 300, func(mount uint32, id, oldest uint64) func() (Txn, bool) {
			send := w.request(rng, Request{Session: 7, Mount: mount, ID: id, Oldest: oldest})
			var replay, first []byte
			return func() (Txn, bool) {
				committed := replay != nil && h.has(replay)
				tx, ok := send()
				if ok && replay == nil {
					replay, first = bytes.Clone(tx.Replay), appendTxn(nil, &tx)
				}
				var k Key
				drop := ok && len(tx.Ops) > 1 && DecodeKey(tx.Ops[0].Key, &k) == nil && k.Tag == InodeEntry && !tx.Ops[0].Absent && tx.Ops[1].Kind == OpDelete
				if committed && drop && bytes.Equal(appendTxn(nil, &tx), first) {
					resent++
				}
				return tx, ok
			}
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if resent == 0 {
		t.Fatal("no unlink, rmdir or rename was resent after it committed")
	}
}

func TestResentFSOpsReturnTheirFirstFinalResult(t *testing.T) {
	seeds.Run(t, 1, 20, func(seed uint64) {
		if err := fsResendRun(t, seed); err != nil {
			t.Fatal(err)
		}
	})
}
