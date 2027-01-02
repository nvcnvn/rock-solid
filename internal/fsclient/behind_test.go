package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const edge = core.ChunkSize

// behindMount is a synced file of three chunks and 200 bytes in a mount that keeps its buffers, open twice, with the disks
// holding what they are sent.
type behindMount struct {
	*mount
	g    *meta.GrantClient
	ino  uint64
	fhs  [2]uint64
	want []byte
}

func newBehind(t testing.TB, share int) *behindMount {
	b := &behindMount{g: granted(0, 1<<14)}
	b.mount = newMount(t, Config{Grants: b.g, WriteBack: share, Kept: newArea(t, 32<<20, 16)})
	b.ino, b.fhs[0] = b.create(meta.RootInode, "f")
	b.fhs[1] = b.openAs(b.ino, rdwr).Fh
	b.want = bytes.Repeat([]byte{'.'}, 3*edge+200)
	b.ok(b.write(b.ino, b.fhs[0], 0, b.want))
	b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))
	b.slowDisks = true
	return b
}

// put writes n bytes of c at off.
func (b *behindMount) put(off, n int, c byte) uint64 {
	data := bytes.Repeat([]byte{c}, n)
	copy(b.want[off:], data)
	return b.write(b.ino, b.fhs[0], uint64(off), data)
}

// land has the disks take the writes sent so far.
func (b *behindMount) land() {
	cs := b.chunks
	b.chunks = nil
	for _, c := range cs {
		b.answerChunk(c)
	}
	b.serve()
}

// one has them answer the i-th write sent, refusing it or not.
func (b *behindMount) one(i int, refused bool) {
	c := b.chunks[i]
	b.chunks = slices.Delete(slices.Clone(b.chunks), i, i+1)
	b.noRoom = func(ChunkCall) bool { return refused }
	b.answerChunk(c)
	b.noRoom = nil
	b.serve()
}

// three has two chunks in flight and a third begun.
func (b *behindMount) three(t testing.TB) {
	t.Helper()
	b.ok(b.put(edge-100, 100, 'a'))
	b.ok(b.put(2*edge-100, 100, 'b'))
	b.ok(b.put(2*edge, 100, 'c'))
	b.flights(t, "two chunks filled", edge-100, 2*edge-100)
}

// lands has them take everything from here on.
func (b *behindMount) lands() {
	b.slowDisks = false
	b.land()
	b.finishHeld(false)
}

func (b *behindMount) flights(t testing.TB, when string, offs ...uint64) {
	t.Helper()
	got := []uint64{}
	for _, c := range b.chunks {
		got = append(got, c.Off)
	}
	if fmt.Sprint(got) != fmt.Sprint(append([]uint64{}, offs...)) {
		t.Fatalf("%s: chunk calls at %d in flight, want %d", when, got, offs)
	}
}

// nothing wants no buffered byte, block or entry left.
func (b *behindMount) nothing(t testing.TB) {
	t.Helper()
	if _, blocks, _ := b.g.Granted(0); blocks != 0 || b.m.wbBytes != 0 || len(b.m.cfg.Kept.(*area).entries) != 0 {
		t.Errorf("%d blocks, %d bytes and entries %+v stay buffered", blocks, b.m.wbBytes, b.m.cfg.Kept.(*area).entries)
	}
}

// The write that fills a chunk is answered while the chunk is on its way, two at once, and the next chunk fills meanwhile. The write
// that fills that one waits until one of the two landed, whichever does first, and its chunk then goes beside the other.
func TestFullChunksAreFlushedWhileTheNextOneFills(t *testing.T) {
	for first := range 2 {
		b := newBehind(t, 16<<20)
		b.three(t)
		full := b.put(2*edge+100, edge-100, 'd')
		b.flights(t, "the third filled", edge-100, 2*edge-100)
		if b.answered(full) {
			t.Fatal("a third full chunk was answered with two in flight")
		}
		u := b.sync(fuseproto.OpFsync, b.ino, b.fhs[1])
		b.one(first, false)
		b.ok(full)
		b.flights(t, "one landed", []uint64{2*edge - 100, edge - 100}[first], 2*edge)
		for range 2 {
			if b.answered(u) || len(b.sent) != 0 {
				t.Fatal("an fsync did not wait for the chunks in flight")
			}
			b.one(0, false)
		}
		b.lands()
		b.ok(u)
		if !bytes.Equal(b.data[b.ino], b.want) {
			t.Errorf("the chunks differ from the file at %d", differ(b.data[b.ino], b.want))
		}
		b.nothing(t)
	}
}

// A write that the grant no longer takes, or the share, waits for the chunks in flight, which the entry names until they landed: a daemon that dies
// meanwhile loses none of their bytes.
func TestAWriteNotBufferedLeavesTheEntryOfTheChunksInFlight(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.ok(b.put(edge-100, 100, 'a'))
	b.ok(b.put(2*edge-100, 100, 'b'))
	beat := meta.SessionBeat{Request: 2}
	b.g.Beat(&beat)
	b.g.Answer(&meta.SessionAnswer{Request: 2, Status: meta.SessionRenewed, Grants: []meta.PoolGrant{{Pool: 0}}})
	u := b.put(2*edge, 100, 'c')
	for i := 2; i > 0; i-- {
		held := 0
		for _, e := range b.m.cfg.Kept.(*area).entries {
			held += len(e.spans())
		}
		if b.answered(u) || len(b.chunks) != i || held != i {
			t.Fatalf("%d chunks in flight and %d in the entry, want %d; the write answered: %v", len(b.chunks), held, i, b.answered(u))
		}
		b.one(0, false)
	}
	b.lands()
	b.ok(u)
	if !bytes.Equal(b.data[b.ino], b.want) {
		t.Errorf("the chunks differ from the file at %d", differ(b.data[b.ino], b.want))
	}
	b.nothing(t)
}

// The owner frees a deleted file's chunks once its last handle is closed, so the close is told only after the chunks in flight landed.
func TestADeletedFilesLastCloseWaitsForTheChunksInFlight(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.three(t)
	b.ok(b.unlink("f"))
	b.regs = nil
	for _, fh := range b.fhs {
		b.release(b.ino, fh)
	}
	gone := func() bool {
		return slices.ContainsFunc(b.regs, func(r Read) bool { return r.Reg == meta.RegRelease })
	}
	for len(b.chunks) > 0 {
		if gone() {
			t.Fatalf("the owner was told of the last close with %d chunks in flight", len(b.chunks))
		}
		b.one(0, false)
	}
	b.lands()
	if !gone() {
		t.Error("the owner was told of no close")
	}
	b.nothing(t)
}

// What promises or needs the file's bytes on the chunks waits for those in flight and the one buffered behind them, and then finds them there.
func TestWhatNeedsAFilesBytesWaitsForTheChunksInFlight(t *testing.T) {
	set := func(s fuseproto.Setattr) func(b *behindMount) uint64 {
		return func(b *behindMount) uint64 {
			s.Fh = b.fhs[0]
			return b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: b.ino, Setattr: s})
		}
	}
	direct := func(b *behindMount) uint64 {
		data := bytes.Repeat([]byte{'D'}, 50)
		copy(b.want[edge-50:], data)
		return b.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: b.ino, Fh: b.fhs[0], Offset: edge - 50, Size: 50, Data: data, Flags: openDirect | rdwr})
	}
	for name, call := range map[string]func(b *behindMount) uint64{
		"fsync":     func(b *behindMount) uint64 { return b.sync(fuseproto.OpFsync, b.ino, b.fhs[1]) },
		"fdatasync": func(b *behindMount) uint64 { return b.datasync(b.ino, b.fhs[1]) },
		"close":     func(b *behindMount) uint64 { return b.sync(fuseproto.OpFlush, b.ino, b.fhs[0]) },
		"read": func(b *behindMount) uint64 {
			return b.send(fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: b.ino, Fh: b.fhs[1], Offset: edge - 100, Size: 200})
		},
		"truncate down": set(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Size: edge - 50}),
		"truncate up":   set(fuseproto.Setattr{Valid: fuseproto.AttrSize | fuseproto.AttrFh, Size: 3*edge + 300}),
		"punch": func(b *behindMount) uint64 {
			clear(b.want[edge-10 : edge+10])
			return b.fallocate(b.ino, b.fhs[0], edge-10, 20, 3)
		},
		"overwrite": func(b *behindMount) uint64 { return b.put(edge-60, 20, 'o') },
		"O_DIRECT":  direct,
		"O_SYNC": func(b *behindMount) uint64 {
			copy(b.want[edge-50:], bytes.Repeat([]byte{'S'}, 50))
			return b.dsyncWrite(b.ino, b.fhs[0], edge-50, bytes.Repeat([]byte{'S'}, 50))
		},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBehind(t, 16<<20)
			b.three(t)
			u := call(b)
			for i := range 2 {
				if b.answered(u) || len(b.sent) != 0 {
					t.Fatalf("answered, or %d Txns sent, with a chunk in flight", len(b.sent))
				}
				b.flights(t, "the call came", []uint64{edge - 100, 2*edge - 100}[:2-i]...)
				b.one(1-i, false)
			}
			b.lands()
			b.ok(u)
			b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))
			size := int(b.attr(b.ino).Size)
			if name == "truncate down" && size != edge-50 || name == "truncate up" && size != 3*edge+300 {
				t.Errorf("the size is %d", size)
			}
			if n := min(size, len(b.want)); !bytes.Equal(b.data[b.ino][:n], b.want[:n]) {
				t.Errorf("the chunks differ from the file at %d", differ(b.data[b.ino][:n], b.want[:n]))
			}
			b.nothing(t)
		})
	}
}

// An owner's drain is answered, and another node given the file's lock, only once all three chunks are on the disks.
func TestADrainAndAnUnlockWaitForTheChunksInFlight(t *testing.T) {
	for _, name := range []string{"drain", "unlock"} {
		b := newBehind(t, 16<<20)
		if name == "unlock" {
			b.slowDisks = false
			b.ok(b.send(lk(fuseproto.OpSetlkw, b.ino, b.fhs[0], 1, 0, wholeFile, fuseproto.LockWrite, false)))
			b.slowDisks = true
		}
		b.three(t)
		b.reads, b.sent = nil, nil
		if name == "drain" {
			b.m.Drain(&b.ctx, &meta.DrainAsk{Term: 1, ID: 1, Volume: vol, Inode: b.ino, Ctime: b.attr(b.ino).Ctime}, &b.out)
			b.serve()
		} else {
			b.send(lk(fuseproto.OpSetlk, b.ino, b.fhs[0], 1, 0, wholeFile, fuseproto.LockUnlock, false))
		}
		for range 3 {
			if len(b.sent) != 0 || len(b.reads) != 0 || len(b.chunks) == 0 {
				t.Errorf("%s: %d Txns and %d reads go with %d chunks in flight", name, len(b.sent), len(b.reads), len(b.chunks))
			}
			b.one(len(b.chunks)-1, false)
		}
		b.lands()
		if !bytes.Equal(b.data[b.ino], b.want) {
			t.Errorf("%s: the chunks differ from the file at %d", name, differ(b.data[b.ino], b.want))
		}
	}
}

// Of two chunks on their way that nobody waits for, the disks take or refuse each, in either order, with a third begun behind them or
// none, inside the file's size or past it. Whatever was refused, each open handle hears of a loss once, at its next fsync, and of a
// file closed meanwhile the loss is counted; what was taken is stored, and the size covers it: that, and no more, where no handle was left.
func TestARefusedChunkNobodyWaitsForLosesItsBytesAlone(t *testing.T) {
	for c := range 128 {
		if c&64 != 0 && c&(8|32) != 8|32 {
			continue // the third is refused only as the last close flushes it
		}
		refused, first, third, past, closed := [2]bool{c&1 != 0, c&2 != 0}, c>>2&1, c&8 != 0, c&16 != 0, c&32 != 0
		name := fmt.Sprintf("refused %v, number %d answered first, a third begun %t and refused %t, past the size %t, closed %t", refused, first, third, c&64 != 0, past, closed)
		b := newBehind(t, 16<<20)
		at, size := 0, len(b.want)
		if past {
			// A file that grows is given chunks ahead of its size: writes of them need no Txn.
			b.slowDisks = false
			b.ino, b.fhs[0] = b.create(meta.RootInode, "g")
			b.fhs[1] = b.openAs(b.ino, rdwr).Fh
			for b.ok(b.write(b.ino, b.fhs[0], 0, []byte{'.'})); b.attr(b.ino).AllocEnd < uint64(at/edge+3); at += edge {
				b.ok(b.write(b.ino, b.fhs[0], uint64(at+1), bytes.Repeat([]byte{'.'}, edge)))
			}
			b.ok(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]))
			size, b.want, b.slowDisks = at+1, make([]byte, at+3*edge), true
		}
		type piece struct {
			off, end int
			lost     bool
		}
		ps := []piece{{at + 1, at + edge, refused[0]}, {at + edge, at + 2*edge, refused[1]}, {at + 2*edge, at + 2*edge + 100, c&64 != 0}}
		if !third {
			ps = ps[:2]
		}
		for i, p := range ps {
			b.ok(b.put(p.off, p.end-p.off, byte('a'+i)))
		}
		b.flights(t, name, uint64(ps[0].off), uint64(ps[1].off))
		if closed {
			b.release(b.ino, b.fhs[1])
			b.release(b.ino, b.fhs[0])
		}
		b.one(first, refused[first])
		b.one(0, refused[1-first])
		if c&64 != 0 {
			b.one(0, true)
		}
		b.lands()
		lost := refused[0] || refused[1] || c&64 != 0
		if !closed {
			for range 2 {
				for _, fh := range b.fhs {
					if u := b.sync(fuseproto.OpFsync, b.ino, fh); lost {
						b.errno(u, ENOSPC)
					} else {
						b.ok(u)
					}
				}
				lost = false
			}
		} else if n := len(b.m.losses); n != 0 != lost || n > 1 {
			t.Errorf("%s: the losses are %+v", name, b.m.losses)
		}
		for i, p := range ps {
			if got := b.data[b.ino]; !p.lost && !bytes.Equal(got[p.off:p.end], b.want[p.off:p.end]) {
				t.Errorf("%s: chunk %d is not stored", name, i)
			}
			// An open file's claim stays, for a size that shows zeros where the loss was.
			if past && (!p.lost || !closed) {
				size = max(size, p.end)
			}
		}
		if got := b.attr(b.ino).Size; got != uint64(size) {
			t.Errorf("%s: the size is %d, want %d", name, got, size)
		}
		b.nothing(t)
	}
}

// A fence drops the chunks on their way and the one behind them and tells of it, and nothing opens the file under the next session, to
// write it, before the end of those in flight.
func TestAFenceDropsTheChunksInFlightAndTheOneBehindThem(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.three(t)
	b.m.SetSession(99, &b.out)
	b.serve()
	if n := len(b.m.cfg.Kept.(*area).entries); n != 0 {
		t.Errorf("%d entries outlive the session", n)
	}
	b.errno(b.put(2*edge+100, 10, 'd'), EIO)
	b.errno(b.sync(fuseproto.OpFsync, b.ino, b.fhs[0]), EIO)
	u := b.send(fuseproto.Request{Opcode: fuseproto.OpOpen, NodeID: b.ino, Flags: rdwr})
	b.one(1, false)
	if b.answered(u) {
		t.Error("the file opens under the new session beside the old one's flush")
	}
	b.chunkFails(chunkstore.StatusMissing)
	b.lands()
	b.ok(u)
	fh := b.openAs(b.ino, rdwr).Fh
	b.ok(b.write(b.ino, fh, 2*edge, []byte("new")))
	b.sync(fuseproto.OpFsync, b.ino, fh)
	if got := b.data[b.ino][2*edge:][:4]; string(got) != "new." {
		t.Errorf("the chunk holds %q", got)
	}
	b.nothing(t)
}

// One chunk in flight is held beside the next only while every file with a buffer could fill a whole one: past that a write that
// fills its chunk waits for it, so many writers at once buffer as they would alone.
func TestManyWritersGetAChunkEachBeforeAnyGetsTwo(t *testing.T) {
	b := newBehind(t, 3*edge)
	b.slowDisks = false
	other, ofh := b.create(meta.RootInode, "g")
	b.ok(b.write(other, ofh, 0, []byte("x")))
	third, tfh := b.create(meta.RootInode, "h")
	b.slowDisks = true
	b.ok(b.put(edge-100, 100, 'a'))
	b.land()
	b.slowDisks = false
	b.ok(b.write(third, tfh, 0, []byte("x")))
	b.slowDisks = true
	u := b.put(edge-100, 100, 'b')
	if b.answered(u) {
		t.Error("a full chunk was answered in flight with no room left for the other writers' chunks")
	}
	b.land()
	b.ok(u)
}

// A file's chunk in flight takes of the room as the one that fills beside it does.
func TestAChunkInFlightTakesRoomFromOtherWriters(t *testing.T) {
	b := newBehind(t, 3*edge)
	b.slowDisks = false
	other, ofh := b.create(meta.RootInode, "g")
	b.ok(b.write(other, ofh, 0, b.want[:edge]))
	b.ok(b.sync(fuseproto.OpFsync, other, ofh))
	b.slowDisks = true
	b.ok(b.put(edge-100, 100, 'a'))
	b.ok(b.put(edge, 100, 'b'))
	b.flights(t, "the first filled", edge-100)
	u := b.write(other, ofh, edge-100, bytes.Repeat([]byte{'c'}, 100))
	if b.answered(u) {
		t.Error("a full chunk was answered in flight with no room left for the next one of each file")
	}
	b.land()
	b.ok(u)
}

// While a request waits for the chunks in flight, no later write is buffered ahead of it.
func TestNoWriteIsBufferedAheadOfARequestThatWaitsForTheChunksInFlight(t *testing.T) {
	b := newBehind(t, 16<<20)
	b.ok(b.put(edge-100, 100, 'a'))
	s := b.sync(fuseproto.OpFsync, b.ino, b.fhs[1])
	u := b.put(edge, 100, 'b')
	if b.answered(u) || b.answered(s) {
		t.Error("an fsync or a write after it was answered with a chunk in flight")
	}
	b.lands()
	b.ok(s)
	b.ok(u)
}

// twoChunks is a file whose daemon, with the bugs p and killed at the points at, has two chunks in flight as writes of the next
// come, or, under behindJoins, of the first; it returns whether
// the script ended before the last of them, how many successors found two chunks and how many three, and how the file then differs from what its writer was told.
func threeChunks(t *testing.T, p plants, at ...int) (past bool, both, all int, differs string) {
	h := newMount(t, Config{Grants: granted(0, 1<<12), WriteBack: 16 << 20, Kept: newArea(t, 32<<20, 16)})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	f := &file{ino: ino, fhs: [2]uint64{fh, h.openAs(ino, rdwr).Fh}, want: bytes.Repeat([]byte{'.'}, 2*edge+200)}
	h.ok(h.write(ino, fh, 0, f.want))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	f.c, f.mtime = crashAt(h, at...), h.attr(ino).Mtime
	f.c.a.lax = p != plants{}
	h.slowDisks = true
	f.write(edge-100, 100)
	f.write(2*edge-100, 100)
	f.write(2*edge, 100)
	if p.behindJoins {
		f.write(edge-50, 20)
	}
	f.write(2*edge+100, 50)
	f.c.land()
	h.slowDisks = false
	for _, e := range f.c.took {
		if e.Spans[1].Buf != core.NoBuf {
			both++
		}
		if e.Spans[2].Buf != core.NoBuf {
			all++
		}
	}
	past = len(at) == 0 || len(f.c.at) != 0
	f.c.at = nil
	return past, both, all, f.holds(f.want)
}

// A daemon that dies at any step of three chunks' writes and flushes loses nothing: its successor sends all it finds.
func TestASuccessorGoesOnWithTheChunksInFlightAndTheOneBehindThem(t *testing.T) {
	both, all, points := 0, 0, 0
	for ; ; points++ {
		past, n, m, differs := threeChunks(t, plants{}, points)
		if differs != "" {
			t.Fatalf("crash %d: %s", points, differs)
		}
		if both, all = both+n, all+m; past {
			break
		}
	}
	if points < 10 || both < 5 || all < 3 {
		t.Errorf("of %d crashes %d left two chunks and %d three", points, both, all)
	}
}

// A write that joins the bytes a flush in flight carries (behindJoins), or a flush's answer that lets go of the chunk buffered behind
// it (behindCleared), loses acknowledged writes, and nobody is told.
func TestPlantedWriteBehindBugsLoseWrites(t *testing.T) {
	for name, p := range map[string]plants{"behindJoins": {behindJoins: true}, "behindCleared": {behindCleared: true}} {
		if _, _, _, differs := threeChunks(t, p); differs == "" {
			t.Errorf("planted %s lost nothing", name)
		}
	}
}

func behindRun(t testing.TB, seed uint64, p plants) *fsRun {
	r := keptTrunc(t, seed, p)
	r.edges = true
	return r
}

// The truncate run whose processes write up to chunks' ends and on from them keeps its invariants, with a chunk of a file in flight as
// the next is written, truncated, synced, closed, drained and refused, and with daemons dying then, whose successors find both.
func TestTheTruncateRunKeepsItsInvariantsWritingBehind(t *testing.T) {
	var seen keptSeen
	run := func(seed uint64) {
		r := behindRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		seen.add(r)
	}
	seeds.Run(t, 1, 4, run)
	met := seeds.Meet(t, 5, 8, func() bool { return seen.both >= 5 && seen.three > 0 && seen.stores >= 20 }, run)
	t.Logf("%+v", seen)
	if !met {
		t.Fatalf("the seeds reached too little: %+v", seen)
	}
}

// The run finds a flush's answer that lets go of the chunk buffered behind it. It can't find a write that joins the chunk in flight,
// as it checks no overwritten word: TestPlantedWriteBehindBugsLoseWrites does.
func TestAPlantedWriteBehindBugFailsTheTruncateRun(t *testing.T) {
	if !seeds.Catch(t, nil, 1, seeds.For(10, 36), func(seed uint64) (bool, error) {
		err := behindRun(t, seed, plants{behindCleared: true}).run()
		return err != nil, err
	}) {
		t.Error("the scan broke nothing")
	}
}
