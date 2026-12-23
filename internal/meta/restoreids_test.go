package meta

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// restoreIDs is a data group that is exported and restored, and every ID its counters handed out.
type restoreIDs struct {
	*fsT
	seen map[string]bool
	smap ShardMap
	n    int
}

func newRestoreIDs(t *testing.T) *restoreIDs {
	r := &restoreIDs{fsT: newFS(t), seen: map[string]bool{}, smap: ShardMap{Groups: []Group{{ID: 257}, {ID: 258}}}}
	r.take("inode", r.f.Volume, RootInode)
	return r
}

func (r *restoreIDs) take(kind string, volume uint32, id uint64) {
	r.t.Helper()
	if k := fmt.Sprintf("%s %d/%#x", kind, volume, id); r.seen[k] {
		r.t.Fatalf("%s was handed out twice", k)
	} else {
		r.seen[k] = true
	}
}

// work is what a daemon just started does: files in the root past one reservation, directories past
// one reservation with a file in each, and a volume.
func (r *restoreIDs) work() {
	r.t.Helper()
	var a Allocator
	file := func(dir uint64) {
		slot := slotOf(dir)
		id, ok := a.Inode(slot)
		for ; !ok; id, ok = a.Inode(slot) {
			a.InodesReserved(slot, r.ok(r.f.ReserveInodes(slot)).Updated[0])
		}
		r.n++
		r.create(dir, fmt.Sprint("f", r.n), id, Attr{Mode: ModeFile | 0o644, Nlink: 1})
		r.take("inode", r.f.Volume, id)
	}
	for range InodeBatch + 5 {
		file(RootInode)
	}
	for range SlotBatch + 2 {
		d, ok := a.Directory()
		for ; !ok; d, ok = a.Directory() {
			r.reserveSlots(&a, 0, 1<<32-1)
		}
		r.n++
		r.ok(r.f.Mkdir(RootInode, 0, []byte(fmt.Sprint("d", r.n)), d, &rootDir, true, 0))
		a.Adopt(d)
		r.take("inode", r.f.Volume, d)
		for range InodeBatch + 2 {
			file(d)
		}
	}
	r.volume()
}

func (r *restoreIDs) volume() {
	r.t.Helper()
	f := FS{Volume: 1}
	for {
		if err := f.CreateVolume(&Volume{Pool: core.PoolID(1), Size: 1}, nil, 0, &rootDir); err != nil {
			r.t.Fatal(err)
		}
		var res Result
		if err := r.s.Apply(&f.Txn, &res); err != nil {
			r.t.Fatal(err)
		}
		if res.FailedCheck == -1 {
			break
		}
		if res.FailedCheck != 0 {
			r.t.Fatalf("volume %d: check %d failed, so its root exists", f.Volume, res.FailedCheck)
		}
		f.Volume = uint32(bigEndian.Uint64(res.Actual))
	}
	r.take("volume", 0, uint64(f.Volume))
}

func (r *restoreIDs) export() []KV {
	r.t.Helper()
	var kvs []KV
	res := ScanResult{More: true}
	for start := []byte{SpaceVolume}; res.More; start = append(slices.Clone(kvs[len(kvs)-1].Key), 0) {
		if err := r.s.Scan(start, []byte{0xff}, 1<<16, &res); err != nil {
			r.t.Fatal(err)
		}
		for _, kv := range res.KVs {
			kvs = append(kvs, KV{slices.Clone(kv.Key), slices.Clone(kv.Value)})
		}
	}
	return kvs
}

// restore replaces the group as `meta restore` does: under the next group ID, or the one the
// export asks for, its counters in that ID's generation.
func (r *restoreIDs) restore(export []KV) {
	r.t.Helper()
	var lowest uint64
	for _, kv := range export {
		gen, err := RestoreGeneration(kv.Key, kv.Value)
		if err != nil {
			r.t.Fatal(err)
		}
		lowest = max(lowest, gen)
	}
	above, err := r.smap.RestoreAbove(lowest)
	if err != nil {
		r.t.Fatal(err)
	}
	r.smap.Groups[1].ID = max(r.smap.Groups[1].ID, above) + 1
	gen := r.smap.Generation()
	r.s = newTestState(r.t)
	first := VolumeCounter(gen)
	must(r.s.tree.Put(first.Key, first.Value))
	for _, kv := range export {
		must(r.s.tree.Put(kv.Key, RestoreValue(kv.Key, kv.Value, gen)))
	}
}

// Files, directories in fresh slots and volumes made after an export and lost by a restore, with
// every order of restores that could bring a counter back: of an export of the first life, of the
// same one again, of one taken after a restore, and of the older one after that. No inode number or
// volume ID is handed out twice.
func TestNoIDIsHandedOutTwiceAcrossRestores(t *testing.T) {
	r := newRestoreIDs(t)
	empty := r.export()
	r.work()
	first := r.export()
	r.work()
	r.restore(empty)
	r.work()
	r.restore(first)
	r.work()
	second := r.export()
	r.work()
	for _, e := range [][]KV{first, second, first, second, empty, r.export()} {
		r.restore(e)
		r.work()
		r.work()
	}
	if r.smap.Generation() != 8 {
		t.Fatalf("8 restores ended in generation %d", r.smap.Generation())
	}
}

// A counter that ran on into the next generation's IDs, or is about to: the restore takes a
// generation past every ID handed out since the export.
func TestARestoreGoesPastACounterThatRanIntoTheNextGeneration(t *testing.T) {
	for _, c := range []struct {
		n, want uint64
	}{{2, 1}, {1<<(seqGenShift-1) - 1, 1}, {1 << (seqGenShift - 1), 2}, {1<<seqGenShift - 1, 2}, {1 << seqGenShift, 2}, {5<<seqGenShift + 7, 6}} {
		r := newRestoreIDs(t)
		key := r.slotKey(0, SlotNext, 0)
		must(r.s.tree.Put(key, be(c.n)))
		export := r.export()
		r.work()
		r.restore(export)
		if got := r.smap.Generation(); got != c.want {
			t.Errorf("a counter at %#x restored in generation %d, want %d", c.n, got, c.want)
		}
		r.work()
	}
	if _, err := RestoreGeneration(newFS(t).slotKey(0, SlotNext, 0), []byte{1}); err == nil {
		t.Error("a counter of one byte was taken")
	}
}

// The control plane itself refuses the restore past the last generation, before it replaces a group.
func TestTheControlPlaneRefusesARestorePastTheLastGeneration(t *testing.T) {
	r := newCtlRun(t)
	if err := r.ctl.SetShardMap(twoGroups()); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	r.ctl = r.load(r.l)
	ctl := r.ctl.ShardMap().Groups[0].ID
	if _, err := r.ctl.RestoreGroups(ctl + MaxGeneration); err != nil {
		t.Fatal(err)
	}
	r.step(&ControlInputs{Now: r.now})
	r.ctl = r.load(r.l)
	m := r.ctl.ShardMap()
	if m.Generation() != MaxGeneration {
		t.Fatalf("the last restore is generation %d", m.Generation())
	}
	if _, err := r.ctl.RestoreGroups(0); err == nil || errors.Is(err, ErrNodesReport) {
		t.Fatalf("a restore past the last generation was answered %v", err)
	}
	if above, err := m.RestoreAbove(1); err == nil {
		t.Fatalf("a restore past the last generation asks for a group above %d", above)
	}
}

// The ID layout is on disk, in every inode number and volume ID: a build that split them otherwise
// would hand out a restored cluster's IDs again.
func TestARestoredCountersValuesAreFrozen(t *testing.T) {
	f := newFS(t)
	if MaxGeneration != 63 {
		t.Errorf("the last generation is %d", MaxGeneration)
	}
	for _, c := range []struct {
		what      string
		key       []byte
		was, want uint64
	}{
		{"next inode", f.slotKey(3, SlotNext, 0), 0x41, 0x14_0000_0000},
		{"free slot", f.slotKey(0, SlotFree, 0), 0x41, 0x5_0000_0041},
		{"next volume", VolumeCounter(1).Key, 0x41, 0x1400_0000},
		{"attributes", f.key(RootInode, InodeAttr, ""), 0x41, 0x41},
	} {
		if got := RestoreValue(c.key, be(c.was), 5); !bytes.Equal(got, be(c.want)) {
			t.Errorf("%s %#x restores in generation 5 as %x, want %#x", c.what, c.was, got, c.want)
		}
	}
}

// A restored file's allocation holds every chunk below its size, whatever the export knew as a hole,
// and what it held past the size; a directory's attributes and an empty file's are as they were.
func TestARestoredFileHoldsEveryChunkBelowItsSize(t *testing.T) {
	key, err := AppendKey(nil, &Key{Space: SpaceFS, Volume: 1, Inode: 7, Tag: InodeAttr})
	if err != nil {
		t.Fatal(err)
	}
	const c = core.ChunkSize
	for _, tc := range []struct{ was, want Attr }{
		{Attr{Mode: ModeFile, Size: 5*c + 1, AllocEnd: 1}, Attr{Mode: ModeFile, Size: 5*c + 1, AllocEnd: 6}},
		{Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 9, HoleLo: 1, HoleHi: 8}, Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 9, HoleLo: 5, HoleHi: 8}},
		{Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 9, HoleLo: 1, HoleHi: 5}, Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 9}},
		{Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 3, HoleLo: 2, HoleHi: 3}, Attr{Mode: ModeFile, Size: 5 * c, AllocEnd: 5}},
		{Attr{Mode: ModeFile, Size: 100, AllocEnd: 4, HoleLo: 1, HoleHi: 3}, Attr{Mode: ModeFile, Size: 100, AllocEnd: 4, HoleLo: 1, HoleHi: 3}},
		{Attr{Mode: ModeFile}, Attr{Mode: ModeFile}},
		{Attr{Mode: ModeDir, Size: 4096}, Attr{Mode: ModeDir, Size: 4096}},
	} {
		var got Attr
		if err := DecodeAttr(RestoreValue(key, AppendAttr(nil, &tc.was), 3), &got); err != nil || got != tc.want {
			t.Errorf("%+v is loaded as %+v, %v, want %+v", tc.was, got, err, tc.want)
		}
	}
}
