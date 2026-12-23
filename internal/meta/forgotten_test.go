package meta

import (
	"errors"
	"slices"
	"testing"
)

// A request reaches the shard a second time after its mount heard its answer, went on, and named a
// higher oldest request, so its record is gone: whatever the names it touched mean by then, it is
// refused and changes nothing. Each case is the request, then what users did since, every one of
// them a valid operation on the state it found.
func TestALateCopyOfAForgottenRequestChangesNothing(t *testing.T) {
	const a, c, d = 2, 3, 4 // sequences in the root's slot
	file, over, dir := ino(0, a), ino(0, c), ino(0, d)
	move := func(h *fsT, src, dst string, child uint64) error {
		return h.f.Rename(&Rename{SrcDir: RootInode, DstDir: RootInode, Src: b(src), Dst: b(dst), Child: child, ChildMode: h.attr(child).Mode & ModeType}, 30*second)
	}
	unlink := func(h *fsT, name string, child uint64) error {
		return h.f.Unlink(RootInode, b(name), child, h.read(child), 30*second)
	}
	for _, tc := range []struct {
		name   string
		before []func(h *fsT) error
		late   func(h *fsT) error
		since  []func(h *fsT) error
	}{
		{"create, then written and renamed", nil,
			func(h *fsT) error { return h.f.Create(RootInode, 0, b("tmp"), file, &plain, nil, 20*second) },
			[]func(h *fsT) error{
				func(h *fsT) error {
					old := h.attr(file)
					n := old
					n.Size, n.AllocEnd, n.Mtime, n.Ctime = 4096, 1, 21*second, 21*second
					return h.f.Extend(file, &old, &n)
				},
				func(h *fsT) error { return move(h, "tmp", "final", file) },
			}},
		{"create, then unlinked", nil,
			func(h *fsT) error { return h.f.Create(RootInode, 0, b("tmp"), file, &plain, nil, 20*second) },
			[]func(h *fsT) error{func(h *fsT) error { return unlink(h, "tmp", file) }}},
		{"mkdir, then renamed", nil,
			func(h *fsT) error { return h.f.Mkdir(RootInode, 0, b("d"), dir, &rootDir, false, 20*second) },
			[]func(h *fsT) error{
				func(h *fsT) error { return h.f.Create(dir, RootInode, b("in"), file, &plain, nil, 21*second) },
				func(h *fsT) error { return move(h, "d", "e", dir) },
			}},
		{"rename, then back", []func(h *fsT) error{func(h *fsT) error { return h.f.Create(RootInode, 0, b("a"), file, &plain, nil, 20*second) }},
			func(h *fsT) error { return move(h, "a", "b", file) },
			[]func(h *fsT) error{func(h *fsT) error { return move(h, "b", "a", file) }}},
		{"unlink of one name, then linked there again", []func(h *fsT) error{
			func(h *fsT) error { return h.f.Create(RootInode, 0, b("a"), file, &plain, nil, 20*second) },
			func(h *fsT) error { return h.f.Link(RootInode, 0, b("b"), file, h.read(file), 20*second) }},
			func(h *fsT) error { return unlink(h, "b", file) },
			[]func(h *fsT) error{
				func(h *fsT) error { return h.f.Link(RootInode, 0, b("b"), file, h.read(file), 20*second) },
			}},
		{"link, then unlinked", []func(h *fsT) error{func(h *fsT) error { return h.f.Create(RootInode, 0, b("a"), file, &plain, nil, 20*second) }},
			func(h *fsT) error { return h.f.Link(RootInode, 0, b("b"), file, h.read(file), 21*second) },
			[]func(h *fsT) error{func(h *fsT) error { return unlink(h, "b", file) }}},
		{"chmod of a directory, then another", []func(h *fsT) error{func(h *fsT) error { return h.f.Create(RootInode, 0, b("x"), over, &plain, nil, 20*second) }},
			func(h *fsT) error {
				return h.f.SetDirAttr(RootInode, 0, 21*second, Field{AttrMode, ModeDir | 0o700})
			},
			[]func(h *fsT) error{func(h *fsT) error {
				return h.f.SetDirAttr(RootInode, 0, 22*second, Field{AttrMode, ModeDir | 0o755})
			}}},
		{"lock, then unlocked", []func(h *fsT) error{func(h *fsT) error { return h.f.Create(RootInode, 0, b("x"), over, &plain, nil, 20*second) }},
			func(h *fsT) error { return h.f.Lock(over, LockExclusive, 7, nil, b("w"), 0, 0) },
			[]func(h *fsT) error{func(h *fsT) error { return h.f.Unlock(over, LockExclusive, 7, b("w"), nil, 0) }}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFS(t)
			id := uint64(100)
			send := func(build func(h *fsT) error) {
				id += 2
				h.f.Req = &Request{Session: 7, Mount: 1, ID: id, Oldest: id}
				h.ok(build(h))
			}
			for _, f := range tc.before {
				send(f)
			}
			send(tc.late)
			late := h.built()
			if r := run(t, h.s, late); !r.Replayed {
				t.Fatalf("a copy that comes before the next request is not answered by its record: %+v", r)
			}
			for _, f := range tc.since {
				send(f)
			}
			before := h.all()
			_, err := apply(t, h.s, late)
			if !slices.EqualFunc(before, h.all(), same) {
				t.Errorf("the late copy changed the filesystem")
			}
			if !errors.Is(err, ErrForgotten) {
				t.Errorf("the late copy was answered %v", err)
			}
		})
	}
}

// all is every key of the state.
func (h *fsT) all() []KV {
	h.t.Helper()
	var r ScanResult
	if err := h.s.Scan(nil, nil, 1<<20, &r); err != nil {
		h.t.Fatal(err)
	}
	return slices.Clone(r.KVs)
}

// A shard written before marks were kept holds records and no mark: it serves the next request, and
// from the first one on that names a higher oldest it refuses the copies below.
func TestAShardWithNoMarkKeepsOneFromTheNextRequestOn(t *testing.T) {
	s := newTestState(t)
	s.plant.noMark = true
	put := func(id, oldest uint64) Txn {
		return Txn{Ops: []Op{Update(b("n"), 0, Add, 1)}, Replay: replayKey(1, id), Oldest: oldest}
	}
	run(t, s, put(10, 10))
	run(t, s, put(12, 12))
	s.plant.noMark = false
	if r := run(t, s, put(12, 12)); !r.Replayed {
		t.Fatal("the record of before was not used")
	}
	run(t, s, put(14, 14))
	for _, id := range []uint64{10, 12} {
		if _, err := apply(t, s, put(id, id)); !errors.Is(err, ErrForgotten) {
			t.Fatalf("request %d after 14 named itself the oldest: %v", id, err)
		}
	}
	if n := field(s, "n", 0); n != 3 {
		t.Fatalf("three requests counted %d", n)
	}
	// A lower oldest, of a Txn sent before the last one, moves the mark back for nobody.
	run(t, s, put(16, 9))
	if _, err := apply(t, s, put(12, 12)); !errors.Is(err, ErrForgotten) {
		t.Fatalf("request 12 after a Txn that names 9 the oldest: %v", err)
	}
}
