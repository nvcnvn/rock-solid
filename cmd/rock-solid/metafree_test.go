package main

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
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
  unnamed chunk: pool 1 volume 5 inode 0x69 chunk 1
  unnamed chunk: pool 1 volume 5 inode 0x69 chunk 9
  unnamed chunk: pool 2 volume 6 inode 0x400000001 chunk 0
1 files of the export lost data on these disks, and read zeros there once restored:
  lost data: volume 5 (pvc-1) /unnamed chunk: 1 of its 1 chunks of 4 MiB, the first at byte 0
`)
	b := list("  unnamed chunk: pool 1 volume 5 inode 0x69 chunk 3\n  unnamed chunk: pool 1 volume 5 inode 0x69 chunk 1\n")
	vols, err := readLists([]string{a, b})
	if err != nil {
		t.Fatal(err)
	}
	want5 := map[uint64]meta.Purge{0x69: {Start: core.ChunkSize, End: 10, HoleLo: 4, HoleHi: 9}}
	want6 := map[uint64]meta.Purge{0x400000001: {End: 1}}
	if len(vols) != 2 || vols[5].pool != 1 || vols[6].pool != 2 || !maps.Equal(vols[5].files, want5) || !maps.Equal(vols[6].files, want6) {
		t.Fatalf("read %+v and %+v", vols[5], vols[6])
	}
	for _, c := range []struct{ text, want string }{
		{"disk /dev/a: 4 chunks, 0 of them named by no inode of the export\n", "nothing to free"},
		{"unnamed chunk: pool 1 volume 5 inode 0x69 chunk\n", "list:1 is no chunk"},
		{"unnamed chunk: pool 1 volume 5 inode 0x69 chunk 1 2\n", "list:1 is no chunk"},
		{"unnamed chunk: volume 5 inode 0x69 chunk 1\n", "list:1 is no chunk"},
		{"unnamed chunk: pool 1 volume 5 inode 0x69 chunk 1\nunnamed chunk: pool 2 volume 5 inode 0x69 chunk 1\n", "list:2: volume 5 is in pool 1"},
	} {
		if _, err := readLists([]string{list(c.text)}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q read as %v, want an error with %q", c.text, err, c.want)
		}
	}
}
