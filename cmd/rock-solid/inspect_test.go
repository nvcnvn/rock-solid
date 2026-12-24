package main

import (
	"bytes"
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

func init() { heldWait = 0 }

// image writes what d's blocks read as now to a file under the test's directory.
func image(t *testing.T, d *storetest.SimDisk) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "image")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if err := f.Truncate(int64(d.Blocks()) * core.BlockSize); err != nil {
		t.Fatal(err)
	}
	zero := make([]byte, core.BlockSize)
	for lba := range core.LBA(d.Blocks()) {
		if b := d.D.Read(lba, 1); !bytes.Equal(b, zero) {
			if _, err := f.WriteAt(b, int64(lba)*core.BlockSize); err != nil {
				t.Fatal(err)
			}
		}
	}
	return path
}

func digest(t *testing.T, path string) [sha256.Size]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// An inspect leaves the device's bytes as they were, on a cleanly stopped disk and on one whose
// crash tore its tail, which the recovery it runs erases in memory alone and reads as unclean.
func TestInspectNeverWrites(t *testing.T) {
	t.Parallel()
	check := func(d *storetest.SimDisk, clean bool) bool {
		t.Helper()
		path := image(t, d)
		before := digest(t, path)
		in, err := inspect(path, 1)
		if digest(t, path) != before {
			t.Fatalf("inspect changed the device's bytes (clean %v)", clean)
		}
		if err != nil {
			t.Fatal(err)
		}
		if len(in.Disk.OpenInFree)+len(in.Disk.FreeUnderHeader) != 0 {
			t.Fatalf("a sound disk's log has lanes %v open in free segments and free segments %v under current headers", in.Disk.OpenInFree, in.Disk.FreeUnderHeader)
		}
		return (in.Torn == 0) == clean
	}
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(storetest.Chunk(1), 0, storetest.Fill(3*core.BlockSize, 1), 0))
	if !check(d, true) {
		t.Fatal("a disk with nothing in flight read as unclean")
	}
	for seed := uint64(1); !t.Failed(); seed++ {
		if seed > 200 {
			t.Fatal("no crash tore a tail for recovery to erase")
		}
		d := storetest.NewSimDisk(seed)
		r := storetest.NewRig(t, d, storetest.Config())
		rnd := core.NewRand(seed)
		for i := range 4 {
			r.Write(storetest.Chunk(uint32(i+1)), 0, storetest.Fill(int(rnd.Range(1, 3))*core.BlockSize, byte(i+1)), 0)
		}
		for k := rnd.Below(6); k > 0 && r.Step(); k-- {
		}
		d.Crash(rnd)
		if check(d, false) {
			return
		}
	}
}

// badBlock is an image whose block at every read fails.
type badBlock struct {
	*bytes.Reader
	at int64
}

func (b badBlock) ReadAt(p []byte, off int64) (int, error) {
	if off <= b.at && b.at < off+int64(len(p)) {
		return 0, unix.EIO
	}
	return b.Reader.ReadAt(p, off)
}

// An inspect opens a disk with an unreadable record header, as a node does: past the lost record.
func TestInspectOpensPastAnUnreadableHeader(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDiskOf(1, 128<<20)
	r := storetest.NewRig(t, d, storetest.Config())
	for i := range uint32(6) {
		r.OK(r.Write(storetest.Chunk(i+1), 0, storetest.Fill(core.BlockSize, byte(i+1)), 0))
	}
	e, ok := r.S.Index().Lookup(storetest.PoolID, storetest.Chunk(3), 0)
	if !ok || e.Header == 0 {
		t.Fatal("no record of chunk 3")
	}
	b, err := os.ReadFile(image(t, d))
	if err != nil {
		t.Fatal(err)
	}
	m := &memWrites{f: badBlock{bytes.NewReader(b), int64(e.Header) * core.BlockSize}, blocks: d.Blocks(), pool: sim.NewPool(64<<20, 0), written: map[core.LBA][]byte{}}
	st, err := m.recover(storetest.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if st.LostLSN() == 0 {
		t.Error("the unreadable record is not lost")
	}
	if got := gaveUp(st); len(got) != 1 || got[0] != (ops.InspectLost{LSN: st.LostLSN(), Block: uint64(e.Header)}) {
		t.Errorf("inspect names %+v as given up; want record %d at block %d", got, st.LostLSN(), e.Header)
	}
}

// An inspect reads a disk too small for its log at the scaled default config, which a node refuses
// to open, so an operator can read the disk a node turned away.
func TestInspectReadsADiskTooSmallForItsLog(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDiskOf(1, 128<<20)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 1), 0))
	if _, err := inspect(image(t, d), 1); err != nil {
		t.Fatal(err)
	}
}

// An inspect shows the log as its cleaner would judge it: its room, each lane's open segment, and
// every segment that is not free with the reason the next pass would or would not take it.
func TestInspectShowsTheCleanersView(t *testing.T) {
	t.Parallel()
	d := storetest.NewSimDisk(1)
	r := storetest.NewRig(t, d, storetest.Config())
	r.OK(r.Write(storetest.Chunk(1), 0, storetest.Fill(3*core.BlockSize, 1), 0))
	in, err := inspect(image(t, d), 1)
	if err != nil {
		t.Fatal(err)
	}
	if id := r.S.Log().Superblock().LogID; in.Disk.Log != disklog.LogDigest(id) || in.Disk.Log == id {
		t.Errorf("inspect shows log %d, the log ID is %d", in.Disk.Log, id)
	}
	c := in.Cleaner
	if s := c.Space; s.ReserveSegments == 0 || s.FreeSegments <= s.ReserveSegments || s.DurableLSN == 0 || s.Stalled {
		t.Fatalf("log space %+v", s)
	}
	why := map[uint32]string{}
	for _, s := range c.Segments {
		why[s.Segment] = s.Why
	}
	open := 0
	for _, l := range c.Lanes {
		if l.Segment != 0 {
			open++
			if why[l.Segment] != "open" {
				t.Fatalf("lane %s's open segment %d reads %q", l.Lane, l.Segment, why[l.Segment])
			}
		}
	}
	n := uint32(0)
	for _, w := range c.Why {
		n += w.Segments
	}
	if open == 0 || int(n) != len(c.Segments) {
		t.Fatalf("%d lanes open; reasons count %d segments of %d listed", open, n, len(c.Segments))
	}
}

// An inspect waits out a lock held for a moment, as a daemon just killed holds its disk until the
// kernel closes its descriptors.
func TestOpenExclusiveWaitsOutABriefHold(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dev")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	held, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	release := time.AfterFunc(300*time.Millisecond, func() { _ = held.Close() })
	defer release.Stop()
	f, err := openExclusiveWithin(path, 2*time.Second)
	if err != nil {
		t.Fatalf("opening a disk held for 300 ms: %v", err)
	}
	_ = f.Close()
}

// The operator's guide says `rock-solid inspect` names the record a disk gave up and its block. inspect runs with the node
// stopped, so after the start that gave the record up.
func TestInspectNamesARecordTheNodeGaveUp(t *testing.T) {
	d := storetest.NewSimDiskOf(1, 128<<20)
	r := storetest.NewRig(t, d, storetest.Config())
	for i := range uint32(6) {
		r.OK(r.Write(storetest.Chunk(i+1), 0, storetest.Fill(core.BlockSize, byte(i+1)), 0))
	}
	e, ok := r.S.Index().Lookup(storetest.PoolID, storetest.Chunk(3), 0)
	if !ok || e.Header == 0 {
		t.Fatal("no record of chunk 3")
	}
	disklogtest.RotHeader(d.D, e.Header, 24, 0x10)
	r.Reopen()
	if at := r.S.Overwritten(); len(at) != 1 || at[0].LBA != e.Header {
		t.Fatalf("the start gave up %+v; want block %d", at, e.Header)
	}
	in, err := inspect(image(t, d), uint32(storetest.PoolID))
	if err != nil {
		t.Fatal(err)
	}
	if in.LostLSN == 0 || in.LostLSN != r.S.LostLSN() {
		t.Errorf("inspect says record %d is lost; the start lost %d", in.LostLSN, r.S.LostLSN())
	}
	if len(in.GaveUp) != 1 || in.GaveUp[0].Block != uint64(e.Header) {
		t.Errorf("after the start that gave record %d up at block %d, inspect names %+v", r.S.LostLSN(), e.Header, in.GaveUp)
	}
}
