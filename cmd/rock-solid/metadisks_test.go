package main

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func fsKey(t *testing.T, k meta.Key) []byte {
	t.Helper()
	b, err := meta.AppendKey(nil, &k)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// Of the files of an export, those a stopped disk holds a freed chunk of are listed by path, with how
// many and where the first is: not one whose chunk another of the disks holds newer, nor a chunk in a
// hole of the export or past the file's end. A freed chunk no file names is not counted as held.
func TestTheFilesThatLostChunksAreListedByPath(t *testing.T) {
	t.Parallel()
	const vol = 5
	const dir, gone, kept, sparse, open, lost = 100, 101, 102, 103, 104, 105
	file := func(chunks uint64) meta.Attr {
		return meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: chunks * core.ChunkSize, AllocEnd: chunks}
	}
	holed := file(4)
	holed.HoleLo, holed.HoleHi = 1, 3
	pairs := []meta.KV{
		{Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord}), Value: meta.AppendVolume(nil, &meta.Volume{Pool: 1})},
		{Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Tag: meta.VolumeName, Name: []byte("pvc-1")}), Value: be64(vol)},
	}
	inode := func(n uint64, a meta.Attr) {
		pairs = append(pairs, meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: n, Tag: meta.InodeAttr}), Value: meta.AppendAttr(nil, &a)})
	}
	entry := func(in uint64, name string, n, mode uint64) {
		pairs = append(pairs, meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: in, Tag: meta.InodeEntry, Name: []byte(name)}), Value: meta.AppendEntry(nil, n, mode)})
	}
	inode(meta.RootInode, meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 3})
	inode(dir, meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})
	entry(meta.RootInode, "d", dir, meta.ModeDir)
	for n, a := range map[uint64]meta.Attr{gone: file(3), kept: file(1), sparse: holed, open: file(1)} {
		inode(n, a)
	}
	entry(dir, "gone", gone, meta.ModeFile)
	entry(dir, "kept", kept, meta.ModeFile)
	entry(meta.RootInode, "sparse", sparse, meta.ModeFile)

	chunk := func(n uint64, i uint32) core.ChunkID {
		return core.ChunkID{Volume: vol, Inode: core.InodeID(n), Index: i}
	}
	logs := map[string]uint64{}
	disk := func(seed uint64, f func(write, free func(c core.ChunkID))) string {
		d := storetest.NewSimDisk(seed)
		r := storetest.NewRig(t, d, storetest.Config())
		f(func(c core.ChunkID) { r.OK(r.Write(c, 0, storetest.Fill(core.BlockSize, 1), 0)) },
			func(c core.ChunkID) {
				r.OK(r.Write(c, 0, storetest.Fill(core.BlockSize, 1), 0))
				r.OK(r.Punch(c, 0, core.ChunkSize, 0))
			})
		p := image(t, d)
		logs[p] = r.S.Log().Superblock().LogID
		return p
	}
	a := disk(1, func(write, free func(core.ChunkID)) {
		write(chunk(gone, 0))
		free(chunk(gone, 1))
		free(chunk(gone, 2))
		free(chunk(gone, 7))
		free(chunk(sparse, 1))
		free(chunk(open, 0))
		free(chunk(lost, 0))
		write(chunk(lost, 1))
		free(chunk(kept, 0))
	})
	b := disk(2, func(write, _ func(core.ChunkID)) {
		for range 3 {
			write(chunk(kept, 0))
		}
	})
	var said strings.Builder
	if err := listDisks(exportPairs(t, pairs), []string{a, b}, &said); err != nil {
		t.Fatal(err)
	}
	want := "disk " + a + `: 2 chunks, 1 of them named by no inode of the export
  unnamed chunk: log ` + fmt.Sprintf("%#x", logs[a]) + ` pool 1 volume 5 inode 0x69 chunk 1
disk ` + b + `: 1 chunks, 0 of them named by no inode of the export
2 files of the export may have lost data, reading zeros there once restored:
  may have lost data: volume 5 (pvc-1) /d/gone: 2 of its 3 chunks of 4 MiB, the first at byte 4194304
  may have lost data: volume 5 (pvc-1) inode 0x68, which no directory of the export names: 1 of its 1 chunks of 4 MiB, the first at byte 0
` + listLimits + "\n"
	if said.String() != want {
		t.Fatalf("the list said:\n%swant:\n%s", said.String(), want)
	}
}
