package main

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// A file unlinked after the export, whose chunks its PG's primary freed and committed on this disk
// since the disk's last checkpoint, is listed: the disk has a PG decision, as every disk of a cluster does.
func TestAFileFreedSinceTheLastCheckpointIsListed(t *testing.T) {
	t.Parallel()
	const vol, gone, chunks = 5, 101, 100
	a := meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: chunks * core.ChunkSize, AllocEnd: chunks}
	pairs := []meta.KV{
		{Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord}), Value: meta.AppendVolume(nil, &meta.Volume{Pool: 1})},
		{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: meta.RootInode, Tag: meta.InodeAttr}), Value: meta.AppendAttr(nil, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})},
		{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: gone, Tag: meta.InodeAttr}), Value: meta.AppendAttr(nil, &a)},
		{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: meta.RootInode, Tag: meta.InodeEntry, Name: []byte("gone")}), Value: meta.AppendEntry(nil, gone, meta.ModeFile)},
	}
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	for i := range uint32(chunks) {
		r.OK(r.Write(core.ChunkID{Volume: vol, Inode: gone, Index: i}, 0, storetest.Fill(core.BlockSize, 1), 0))
	}
	r.Decide(1)
	for i := range uint32(chunks) {
		r.OK(r.PunchIn(core.ChunkID{Volume: vol, Inode: gone, Index: i}, 1))
	}
	if n := len(r.S.HeldChunks(nil, storetest.PoolID)); n != chunks {
		t.Fatalf("the running store has %d records", n)
	}
	for _, h := range r.S.HeldChunks(nil, storetest.PoolID) {
		if !h.Freed {
			t.Fatalf("the running store does not have %v freed", h.Chunk)
		}
	}
	var said strings.Builder
	if err := listDisks(exportPairs(t, pairs), []string{image(t, d)}, &said); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said.String(), "/gone: 100 of its 100 chunks") {
		t.Fatalf("100 chunks of /gone were freed and committed; the list said:\n%s", said.String())
	}
}

const lostVol = 5

// lostExport is an export of volume 5 whose root holds each of files, by inode number.
func lostExport(t *testing.T, names map[uint64]string, attrs map[uint64]meta.Attr, more ...meta.KV) string {
	t.Helper()
	pairs := []meta.KV{
		{Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Volume: lostVol, Tag: meta.VolumeRecord}), Value: meta.AppendVolume(nil, &meta.Volume{Pool: 1})},
		{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: lostVol, Inode: meta.RootInode, Tag: meta.InodeAttr}), Value: meta.AppendAttr(nil, &meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2})},
	}
	for n, a := range attrs {
		pairs = append(pairs, meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: lostVol, Inode: n, Tag: meta.InodeAttr}), Value: meta.AppendAttr(nil, &a)})
		pairs = append(pairs, meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceFS, Volume: lostVol, Inode: meta.RootInode, Tag: meta.InodeEntry, Name: []byte(names[n])}), Value: meta.AppendEntry(nil, n, meta.ModeFile)})
	}
	return exportPairs(t, append(more, pairs...))
}

func lostAttr(size uint64) meta.Attr {
	return meta.Attr{Mode: meta.ModeFile | 0o644, Nlink: 1, Size: size, AllocEnd: meta.Chunks(size)}
}

func lostChunk(n uint64, i uint32) core.ChunkID {
	return core.ChunkID{Volume: lostVol, Inode: core.InodeID(n), Index: i}
}

func lostList(t *testing.T, export string, disks ...string) (string, error) {
	t.Helper()
	var said strings.Builder
	err := listDisks(export, disks, &said)
	return said.String(), err
}

// A file name with a newline or an escape sequence, as any application may make, writes neither a line
// of its own nor the sequence into the operator's list.
func TestAFileNameForgesNoLineOfTheList(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	for _, n := range []uint64{101, 102} {
		r.OK(r.Write(lostChunk(n, 0), 0, storetest.Fill(core.BlockSize, 1), 0))
		r.OK(r.Punch(lostChunk(n, 0), 0, core.ChunkSize, 0))
	}
	export := lostExport(t, map[uint64]string{101: "a\nthe disks read know of no freed chunk of a file of the export", 102: "b\x1b[2J\xff"},
		map[uint64]meta.Attr{101: lostAttr(core.ChunkSize), 102: lostAttr(core.ChunkSize)})
	said, err := lostList(t, export, image(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(said, "\n"); n != 5 || strings.Contains(said, "\x1b") || !utf8.ValidString(said) {
		t.Fatalf("%d lines, want 5; the list said:\n%q", n, said)
	}
}

// One of two disks does not open: the lost files of the other are still listed.
func TestADiskThatDoesNotOpenHidesNoOtherDisksFiles(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(lostChunk(101, 0), 0, storetest.Fill(core.BlockSize, 1), 0))
	r.OK(r.Punch(lostChunk(101, 0), 0, core.ChunkSize, 0))
	good, bad := image(t, d), image(t, storetest.NewSimDisk(2))
	export := lostExport(t, map[uint64]string{101: "gone"}, map[uint64]meta.Attr{101: lostAttr(core.ChunkSize)})
	said, err := lostList(t, export, good, bad)
	t.Logf("error %v; said:\n%s", err, said)
	if err == nil {
		t.Fatal("a disk that is not a store's was read without an error")
	}
	if !strings.Contains(said, "/gone") || !strings.Contains(said, "disk "+bad+" was not read") {
		t.Fatalf("the good disk's lost file, or the bad disk, is not listed:\n%s", said)
	}
}

// Freed chunks stay listed after checkpoints, merges of the index and a restart.
func TestAFreedChunkIsListedAfterCheckpointsAndMerges(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	cfg := storetest.Config()
	cfg.Log.MaxReplayBytes = 256 << 10
	r := storetest.NewRig(t, d, cfg)
	const chunks = 40
	for i := range uint32(chunks) {
		r.OK(r.Write(lostChunk(101, i), 0, storetest.Fill(core.BlockSize, 1), 0))
	}
	for i := range uint32(chunks) {
		r.OK(r.Punch(lostChunk(101, i), 0, core.ChunkSize, 0))
	}
	for i := range uint32(1500) {
		r.OK(r.Write(lostChunk(200, i%300), core.BlockSize*(i%7), storetest.Fill(2*core.BlockSize, byte(i)), 0))
	}
	r.Restart()
	said, err := lostList(t, lostExport(t, map[uint64]string{101: "gone"}, map[uint64]meta.Attr{101: lostAttr(chunks * core.ChunkSize)}), image(t, d))
	if err != nil || !strings.Contains(said, "/gone: 40 of its 40 chunks") {
		t.Fatalf("%v; the list said:\n%.600s", err, said[max(0, len(said)-600):])
	}
}

// A disk that was away lists the newer versions it missed: it cannot tell whether its old copy was
// freed, and says so of the file, unless another disk of the same list holds that version.
func TestAFileADiskMissedAChangeOfIsSaidToBeUnknown(t *testing.T) {
	t.Parallel()
	c := lostChunk(101, 0)
	old, newer := storetest.NewSimDisk(1), storetest.NewSimDisk(2)
	r := storetest.NewRig(t, old, storetest.Config())
	r.OK(r.Write(c, 0, storetest.Fill(core.BlockSize, 1), 0))
	r.Decide(1, chunkstore.ChunkVersion{Chunk: c, Version: 3})
	away := image(t, old)
	r = storetest.NewRig(t, newer, storetest.Config())
	for range 3 {
		r.OK(r.Write(c, 0, storetest.Fill(core.BlockSize, 1), 0))
	}
	export := lostExport(t, map[uint64]string{101: "f"}, map[uint64]meta.Attr{101: lostAttr(core.ChunkSize)})
	for _, tc := range []struct {
		disks []string
		want  bool
	}{{[]string{away}, true}, {[]string{away, image(t, newer)}, false}} {
		said, err := lostList(t, export, tc.disks...)
		if err != nil || strings.Contains(said, "cannot tell: volume 5 /f: 1 of its 1 chunks") != tc.want ||
			strings.Contains(said, "freed chunk of a file of the export, but cannot tell of 1 file, above") != tc.want {
			t.Errorf("%d disks, want the file unknown: %v; %v; the list said:\n%s", len(tc.disks), tc.want, err, said)
		}
	}
}

// The list names each disk the control plane knew at the export that it did not read, but one lost for good.
func TestTheListNamesTheDisksItDidNotRead(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(lostChunk(101, 0), 0, storetest.Fill(core.BlockSize, 1), 0))
	path := image(t, d)
	in, err := inspect(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(id, node, flags byte, log uint64) meta.KV {
		return meta.KV{Key: fsKey(t, meta.Key{Space: meta.SpaceCtl, Tag: meta.CtlMembership, Name: []byte{0, 0, 0, id}}), Value: append(append(be64(log), be64(9)...), node, flags, 0, 0)}
	}
	const up, gone = 1, 2
	said, err := lostList(t, lostExport(t, map[uint64]string{101: "f"}, map[uint64]meta.Attr{101: lostAttr(core.ChunkSize)},
		entry(1, 2, up, in.Disk.Log), entry(2, 3, up, in.Disk.Log+1), entry(3, 4, gone, in.Disk.Log+2), entry(4, 5, 0, in.Disk.Log+3)), path)
	if err != nil || !strings.Contains(said, "not read here, so list them too: disk 2 of node 3, disk 4 of node 5, and any disk added") {
		t.Fatalf("%v; the list said:\n%s", err, said)
	}
}

// A volume's or a disk's record that this build cannot read, as a newer release may write, stops the
// list: without it the volume's pool, or the disk, would be left out and the list read as all clear.
func TestARecordThatDoesNotDecodeIsNoAllClear(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(lostChunk(101, 0), 0, storetest.Fill(core.BlockSize, 1), 0))
	path := image(t, d)
	for what, kv := range map[string]meta.KV{
		"volume 6": {Key: fsKey(t, meta.Key{Space: meta.SpaceVolume, Volume: 6, Tag: meta.VolumeRecord}), Value: append(meta.AppendVolume(nil, &meta.Volume{Pool: 2}), 0)},
		"disk 7":   {Key: fsKey(t, meta.Key{Space: meta.SpaceCtl, Tag: meta.CtlMembership, Name: []byte{0, 0, 0, 7}}), Value: []byte{1}},
	} {
		said, err := lostList(t, lostExport(t, map[uint64]string{101: "f"}, map[uint64]meta.Attr{101: lostAttr(core.ChunkSize)}, kv), path)
		if err == nil || !strings.Contains(err.Error(), "record of "+what+" does not decode") || said != "" {
			t.Errorf("%s: error %v; the list said:\n%s", what, err, said)
		}
	}
}

// A disk whose metadata replica is damaged, a reason to restore, still lists the files it freed.
func TestADiskWithADamagedReplicaListsItsFiles(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	const owner = 9
	tree, err := lsm.New(lsm.Config{MaxPiece: 32 << 10})
	if err != nil {
		t.Fatal(err)
	}
	defer tree.Close()
	if err := tree.Put([]byte("k"), []byte("a run without the replica's mark")); err != nil {
		t.Fatal(err)
	}
	if _, err := tree.BeginFlush(); err != nil {
		t.Fatal(err)
	}
	var checkpoint uint64
	flushed := false
	piece := func() {
		b := make([]byte, 32<<10)
		n, root, err := tree.NextPiece(b)
		if err != nil {
			t.Fatal(err)
		}
		flushed = n == 0
		r.S.RemotePiece(owner, checkpoint, b[:n], root)
	}
	r.Mail = func(m *raftshard.Mail) {
		switch m.Kind {
		case raftshard.MailFlush:
			checkpoint = m.Base
			piece()
		case raftshard.MailPiece:
			if err := tree.PieceDurable(m.Ref); err != nil {
				t.Fatal(err)
			}
			piece()
		}
	}
	r.S.AddRemote(owner, 0, 0, disklog.Replica{Group: 5, ID: 2})
	r.S.RemoteFull()
	r.OK(r.Write(lostChunk(101, 0), 0, storetest.Fill(core.BlockSize, 1), 0))
	r.OK(r.Punch(lostChunk(101, 0), 0, core.ChunkSize, 0))
	r.Settle()
	// A restart loads the checkpoint once the header of a segment opened after it names it.
	for i := range uint32(20) {
		if log := r.S.Log(); flushed && log.NamedLSN() != 0 && log.NamedLSN() >= log.Manifest().LSN {
			break
		}
		r.OK(r.Write(lostChunk(200, i), 0, storetest.Fill(core.BlockSize, 1), 0))
		r.Settle()
	}
	path := image(t, d)
	if _, err := inspect(path, 1); err == nil || !strings.Contains(err.Error(), "does not restore") {
		t.Fatalf("the replica is not damaged: %v", err)
	}
	said, err := lostList(t, lostExport(t, map[uint64]string{101: "gone"}, map[uint64]meta.Attr{101: lostAttr(core.ChunkSize)}), path)
	if err != nil || !strings.Contains(said, "/gone: 1 of its 1 chunks") || !strings.Contains(said, "its chunks are listed, though MetaStore replica 2 of group 5 does not restore") {
		t.Fatalf("%v; the list said:\n%s", err, said)
	}
}
