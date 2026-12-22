package meta

import "testing"

// An inode's birth time is its first ctime, whatever changes it, renames and links it later, and
// goes with it; an inode of a build from before the key reads as before and has none.
func TestABirthTimeIsKeptUntilTheInodeGoes(t *testing.T) {
	h := newFS(t)
	born := func(inode uint64) (int64, bool) {
		t.Helper()
		v, ok := h.s.tree.Get(h.key(inode, InodeBirth, ""))
		if !ok {
			return 0, false
		}
		at, err := DecodeBirth(v)
		if err != nil {
			t.Fatal(err)
		}
		return at, true
	}
	want := func(when string, inode uint64, at int64) {
		t.Helper()
		if got, ok := born(inode); !ok || got != at {
			t.Fatalf("%s: birth time %d, %v, want %d", when, got, ok, at)
		}
	}
	f, d, a := ino(0, 2), ino(0, 3), plain
	a.Atime, a.Mtime, a.Ctime = 10*second, 10*second, 10*second
	h.create(RootInode, "f", f, a)
	da := rootDir
	da.Ctime = -5
	h.ok(h.f.Mkdir(RootInode, 0, b("d"), d, &da, false, 11*second))
	want("a new file", f, 10*second)
	want("a new directory", d, -5)
	want("the root", RootInode, rootDir.Ctime)

	old := h.read(f)
	changed := *old
	changed.Mode, changed.Size, changed.AllocEnd, changed.Mtime, changed.Ctime = ModeFile|0o600, 9, 1, 0, 20*second
	h.ok(h.f.SetAttr(f, old, &changed, nil))
	h.ok(h.f.Link(RootInode, 0, b("g"), f, h.read(f), 30*second))
	want("a changed and linked file", f, 10*second)
	h.ok(h.f.Unlink(RootInode, b("g"), f, h.read(f), 31*second))
	h.ok(h.f.Unlink(RootInode, b("f"), f, h.read(f), 32*second))
	want("an unlinked file still open", f, 10*second)
	h.free(f)
	h.ok(h.f.Rmdir(RootInode, b("d"), d, 33*second))
	for _, inode := range []uint64{f, d} {
		if at, ok := born(inode); ok {
			t.Fatalf("inode %x is gone and keeps its birth time %d", inode, at)
		}
	}
}

// A birth time of the wrong length is refused.
func TestABirthTimeOfTheWrongLengthDoesNotDecode(t *testing.T) {
	for _, v := range [][]byte{nil, make([]byte, 7), make([]byte, 9)} {
		if _, err := DecodeBirth(v); err != ErrBadValue {
			t.Errorf("%d bytes: %v", len(v), err)
		}
	}
}
