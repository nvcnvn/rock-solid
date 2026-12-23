package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The lists of two hosts, with everything -disks prints around the chunks, give each file's chunks
// once, as one range but for the widest gap; an edited line that is no chunk any more is refused.
func TestTheListsOfUnnamedChunksAreReadBack(t *testing.T) {
	list := func(text string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "list")
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	a := list(`export x.rsx: 12 keys, verified
disk /dev/a: 4 chunks, 3 of them named by no inode of the export
  unnamed chunk: log 0xa1 pool 1 volume 5 inode 0x69 chunk 1
  unnamed chunk: log 0xa1 pool 1 volume 5 inode 0x69 chunk 9
  unnamed chunk: log 0xa1 pool 2 volume 6 inode 0x400000001 chunk 0
1 files of the export lost data on these disks, and read zeros there once restored:
  lost data: volume 5 (pvc-1) /unnamed chunk: 1 of its 1 chunks of 4 MiB, the first at byte 0
`)
	b := list("  unnamed chunk: log 0xa2 pool 1 volume 5 inode 0x69 chunk 3\n  unnamed chunk: log 0xa2 pool 1 volume 5 inode 0x69 chunk 1\n")
	vols, logs, err := readLists([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	want5 := map[uint64]meta.Purge{0x69: {Start: core.ChunkSize, End: 10, HoleLo: 4, HoleHi: 9}}
	want6 := map[uint64]meta.Purge{0x400000001: {End: 1}}
	if len(vols) != 2 || vols[5].pool != 1 || vols[6].pool != 2 || !maps.Equal(vols[5].files, want5) || !maps.Equal(vols[6].files, want6) {
		t.Fatalf("read %+v and %+v", vols[5], vols[6])
	}
	if len(logs) != 2 || logs[0xa1] != a || logs[0xa2] != b {
		t.Fatalf("read the logs %#x", logs)
	}
	for _, c := range []struct{ text, want string }{
		{"disk /dev/a: 4 chunks, 0 of them named by no inode of the export\n", "nothing to free"},
		{"unnamed chunk: log 0xa1 pool 1 volume 5 inode 0x69 chunk\n", "list:1 is no chunk"},
		{"unnamed chunk: log 0xa1 pool 1 volume 5 inode 0x69 chunk 1 2\n", "list:1 is no chunk"},
		{"unnamed chunk: pool 1 volume 5 inode 0x69 chunk 1\n", "list:1 is no chunk"},
		{"unnamed chunk: log 0xa1 pool 1 volume 5 inode 0x69 chunk 1\nunnamed chunk: log 0xa1 pool 2 volume 5 inode 0x69 chunk 1\n", "list:2: volume 5 is in pool 1"},
	} {
		if _, _, err := readLists([]string{list(c.text)}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q read as %v, want an error with %q", c.text, err, c.want)
		}
	}
}

// A list names the log of each chunk's disk, and is refused whole when no node reports one of them: as
// another cluster's, whose numbers name other files here, or while a node is down.
func TestAListOfADiskTheClusterDoesNotReportIsRefused(t *testing.T) {
	held := []chunkstore.HeldChunk{{Pool: 1, Chunk: core.ChunkID{Volume: 5, Inode: 9, Index: 1}, Data: true}}
	list := func(log uint64) string {
		t.Helper()
		var said strings.Builder
		listUnnamed("/dev/a", log, nil, held, &said)
		p := filepath.Join(t.TempDir(), "list")
		if err := os.WriteFile(p, []byte(said.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	disks := []meta.DiskAddr{{Disk: 1, Log: 0xa1}, {Disk: 2, Log: 0xa2}, {Disk: 3, Log: 0xa3}}
	check := func(paths ...string) error {
		t.Helper()
		_, logs, err := readLists(paths)
		if err != nil {
			t.Fatal(err)
		}
		return checkLogs(logs, disks)
	}
	if err := check(list(0xa1), list(0xa2)); err != nil {
		t.Fatalf("the cluster's own lists are refused: %v", err)
	}
	other := list(0xb1)
	if err := check(list(0xa1), other); err == nil || !strings.Contains(err.Error(), "log 0xb1 in "+other) || strings.Contains(err.Error(), "0xa1") {
		t.Fatalf("a list with a disk of another cluster: %v", err)
	}
}

// Over batches with files alive, files whose purge is pending and an answer lost after its Txn applied,
// freeFiles adds an entry to each lost file, and to no other.
func TestFreeFilesLeavesOutWhatFailsItsCheck(t *testing.T) {
	s, err := meta.NewState(lsm.Config{MaxPiece: 64 << 10}, 0)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(ops ...meta.Op) meta.Result {
		t.Helper()
		txn := meta.Txn{Ops: ops}
		if _, err := txn.Check(); err != nil {
			t.Fatal(err)
		}
		var r meta.Result
		if err := s.Apply(&txn, &r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	entry := func(ino uint64) []byte {
		return fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: 5, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	}
	record := meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Volume: 5, Tag: meta.VolumeRecord}), Value: meta.AppendVolume(nil, &meta.Volume{Pool: 1, Size: 1 << 30})}
	apply(meta.Put(record.Key, record.Value))
	l, files, want := lostFiles{volume: 5, record: record}, map[uint64]meta.Purge{}, map[uint64]meta.Purge{}
	for i := uint64(2); i < 700; i++ {
		l.inodes, files[i], want[i] = append(l.inodes, i), meta.Purge{End: i}, meta.Purge{End: i}
		if i%7 == 0 {
			want[i] = meta.Purge{}
			apply(meta.Put(fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: 5, Inode: i, Tag: meta.InodeAttr}), meta.AppendAttr(nil, &meta.Attr{Mode: meta.ModeFile})))
		} else if i%11 == 0 {
			want[i] = meta.Purge{End: 9000}
			apply(meta.Put(entry(i), meta.AppendPurge(nil, want[i])))
		}
	}
	lost := false
	send := func(ops []meta.Op) (meta.Result, error) {
		r := apply(ops...)
		if r.FailedCheck < 0 && !lost {
			lost, r = true, apply(ops...)
		}
		return r, nil
	}
	if err := freeFiles(l, files, send); err != nil {
		t.Fatal(err)
	}
	if !lost {
		t.Fatal("no answer was lost")
	}
	for i, w := range want {
		var r meta.ScanResult
		if err := s.Scan(entry(i), append(entry(i), 0), 1, &r); err != nil {
			t.Fatal(err)
		}
		var got meta.Purge
		if len(r.KVs) > 0 {
			if got, err = meta.DecodePurge(r.KVs[0].Value); err != nil {
				t.Fatal(err)
			}
		}
		if got != w {
			t.Errorf("file %d has entry %+v, want %+v", i, got, w)
		}
	}
}
