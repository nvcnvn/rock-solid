package meta

import (
	"slices"
	"strings"
	"testing"
)

// exportFS builds a file system whose metadata holds: a directory with files, a hard link, a
// truncated file with its purge entry, and an unlinked file still open, an orphan.
func exportFS(t *testing.T) *fsT {
	h := newFS(t)
	dir := ino(1, 1)
	h.mkdir(RootInode, "d", dir)
	for i, size := range []uint64{0, 5000, 3 << 20} {
		f := ino(1, uint64(2+i))
		h.create(dir, string(rune('a'+i)), f, plain)
		a := *h.read(f)
		n := a
		n.Size, n.AllocEnd = size, Chunks(size)
		h.ok(h.f.SetAttr(f, &a, &n, nil))
	}
	h.ok(h.f.Link(RootInode, h.up(RootInode), b("hard"), ino(1, 3), h.read(ino(1, 3)), 30*second))
	big := ino(1, 4)
	a := *h.read(big)
	n := a
	n.Size = 1000
	h.ok(h.f.Truncate(big, &a, &n, nil))
	h.ok(h.f.Unlink(dir, b("a"), ino(1, 2), h.read(ino(1, 2)), 30*second))
	return h
}

// exportCheck feeds every pair of h's state to a check and returns its findings.
func exportCheck(h *fsT) []string {
	var c ExportCheck
	var r ScanResult
	for start := []byte{}; ; {
		if err := h.s.Scan(start, nil, 1000, &r); err != nil {
			h.t.Fatal(err)
		}
		for _, kv := range r.KVs {
			c.Feed(kv.Key, kv.Value)
		}
		if !r.More {
			return c.Findings()
		}
		start = append(slices.Clone(r.KVs[len(r.KVs)-1].Key), 0)
	}
}

func TestExportCheckPassesAFileSystem(t *testing.T) {
	h := exportFS(t)
	if p := h.purge(ino(1, 4)); p == nil {
		t.Fatal("the truncate left no purge entry")
	}
	if !h.has(h.slotKey(1, SlotOrphan, ino(1, 2))) {
		t.Fatal("the unlink left no orphan")
	}
	if f := exportCheck(h); len(f) != 0 {
		t.Fatalf("findings on metadata that holds: %q", f)
	}
}

func TestExportCheckFindsPlantedBadMetadata(t *testing.T) {
	for _, plant := range []struct {
		name, want string
		bad        func(h *fsT)
	}{
		{"an entry to a missing inode", "fs/5/1:9 is named by 1 entries and does not exist", func(h *fsT) {
			must(h.s.tree.Put(h.key(ino(1, 1), InodeEntry, "ghost"), AppendEntry(nil, ino(1, 9), ModeFile)))
		}},
		{"a wrong link count", "fs/5/1:3 has link count 1, its entries make it 2", func(h *fsT) {
			a := h.attr(ino(1, 3))
			a.Nlink = 1
			must(h.s.tree.Put(h.key(ino(1, 3), InodeAttr, ""), AppendAttr(nil, &a)))
		}},
		{"a directory's link count", "fs/5/0:1 has link count 2, its entries make it 3", func(h *fsT) {
			a := h.attr(RootInode)
			a.Nlink = 2
			must(h.s.tree.Put(h.key(RootInode, InodeAttr, ""), AppendAttr(nil, &a)))
		}},
		{"a byte counter off", "fs/5 slot 1 counts 7 bytes, its files hold 6000", func(h *fsT) {
			must(h.s.tree.Put(h.slotKey(1, SlotUsed, 0), be(7)))
		}},
		{"a shard's sum off", "fs/5 sums 7 bytes, its slots count 6000", func(h *fsT) {
			must(h.s.tree.Put(h.slotKey(0, SlotSum, 0), be(7)))
		}},
		{"an orphan of a live file", "fs/5/1:3 is an orphan and 2 entries name it", func(h *fsT) {
			must(h.s.tree.Put(h.slotKey(1, SlotOrphan, ino(1, 3)), nil))
		}},
		{"a purge entry over live bytes", "fs/5/1:3's purge entry frees from byte 0, below its size 5000", func(h *fsT) {
			must(h.s.tree.Put(h.slotKey(1, SlotPurge, ino(1, 3)), AppendPurge(nil, Purge{Start: 0, End: 1})))
		}},
	} {
		h := exportFS(t)
		plant.bad(h)
		if f := exportCheck(h); !slices.Contains(f, plant.want) {
			t.Errorf("%s: findings %q, want %q", plant.name, f, plant.want)
		}
	}
}

func TestExportCheckCapsItsFindings(t *testing.T) {
	h := exportFS(t)
	for i := range MaxFindings + 5 {
		must(h.s.tree.Put(h.key(ino(1, 1), InodeEntry, "ghost"+string(rune('A'+i))), AppendEntry(nil, ino(2, uint64(i+1)), ModeFile)))
	}
	f := exportCheck(h)
	if len(f) != MaxFindings+1 || !strings.HasPrefix(f[MaxFindings], "and 5 more") {
		t.Fatalf("%d findings, last %q", len(f), f[len(f)-1])
	}
}
