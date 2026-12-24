package chunkstore

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

type reviewImage [64]byte

// reviewWhole plays a random history of one PG on one disk, writes, punches, decisions, lists and refills, some synced one by
// one and some sharing rounds, loses the headers of one to three of its records, and holds the disk to every version it then
// reports whole: its blocks must be that version's. rechosen lets a decision list a chunk at the version the disk holds, for
// another copy of it, as the one after a give-up does; a chunk nothing after the lost record names is then left out, as the disk
// has nothing to doubt it by, and so is a disk that lost the newest decision too, which answers with an older one and is listed. It returns how many chunks named after the lost record were reported whole.
func reviewWhole(t *testing.T, seed uint64, rechosen bool) (proven int, bad string) {
	r := rand.New(rand.NewPCG(seed, 419))
	h := newRecoveryHarness(t)
	h.inv.Off(invReplay)
	h.inv.Off(invReads)
	h.inv.Off(invAcked)
	h.inv.Off(invMove)
	chunks := []core.ChunkID{{Volume: 1, Inode: 7, Index: 1}, {Volume: 1, Inode: 7, Index: 2}, {Volume: 1, Inode: 7, Index: 3}}
	content := map[core.ChunkID]map[uint64]reviewImage{}
	last, listed := map[core.ChunkID]uint64{}, map[core.ChunkID]uint64{}
	for _, c := range chunks {
		content[c] = map[uint64]reviewImage{}
	}
	in, fillByte, log := uint32(3), byte(0), ""
	h.sync(h.persist(0, 1, in, nil))
	next := func() byte {
		if fillByte++; fillByte == 0 {
			fillByte = 1
		}
		return fillByte
	}
	image := func() (reviewImage, map[uint16]byte, []uint16) {
		var im reviewImage
		data := map[uint16]byte{}
		var holes []uint16
		for b := range im {
			if r.IntN(3) > 0 {
				im[b] = next()
				data[uint16(b)] = im[b]
			} else {
				holes = append(holes, uint16(b))
			}
		}
		if len(data) == 0 {
			im[0], holes = next(), holes[1:]
			data[0] = im[0]
		}
		return im, data, holes
	}
	refill, holes := map[core.ChunkID]map[uint16]byte{}, map[core.ChunkID][]uint16{}
	for range 6 + r.IntN(24) {
		c := chunks[r.IntN(len(chunks))]
		switch k := r.IntN(12); {
		case k == 0:
			in++
			var ls []ChunkVersion
			for _, c := range chunks {
				if listed[c] != 0 {
					ls = append(ls, ChunkVersion{Chunk: c, Version: listed[c]})
				} else if r.IntN(4) == 0 && last[c] != 0 {
					v := MakeVersion(in-1, 9000)
					if rechosen && r.IntN(2) == 0 {
						v = last[c]
					}
					im, data, hs := image()
					content[c][v], refill[c], holes[c], listed[c], last[c] = im, data, hs, v, v
					ls = append(ls, ChunkVersion{Chunk: c, Version: v})
				}
			}
			h.settle()
			h.sync(h.persist(0, 1, in, ls))
			log += fmt.Sprintf(" decide%d%v", in, len(ls))
			for _, c := range chunks {
				if _, ok := h.s.chunkOf[PoolChunk{testPool, c}]; ok {
					h.settleChunk(c, h.s.Settled(testPool, c))
				}
			}
			h.settle()
		case k <= 2 && listed[c] != 0:
			id := h.recoverWrite(Request{Pool: testPool, Chunk: c, HasVer: true, Ver: listed[c], Interval: in, Buf: recoveryBuf(h, refill[c], holes[c]...)})
			h.settle()
			h.ok(id)
			delete(listed, c)
			log += fmt.Sprintf(" refill%d", c.Index)
		case listed[c] != 0:
		default:
			v := MakeVersion(in, 1)
			if intervalOf(last[c]) == in {
				v = last[c] + 1
			}
			im := content[c][last[c]]
			first := uint16(r.IntN(48))
			n := uint16(1 + r.IntN(4))
			if r.IntN(4) == 0 {
				first, n = 0, uint16(1+r.IntN(48))
			}
			var id uint64
			if k == 3 && last[c] != 0 {
				id = h.id()
				h.changed = true
				h.s.Punch(&h.ctx, Request{Pool: testPool, ID: id, Chunk: c, Off: uint32(first) * core.BlockSize, Len: uint32(n) * core.BlockSize, Buf: core.NoBuf,
					Version: v, PGs: 1, Session: 1, Incarnation: 1, Request: id, Oldest: id}, &h.out)
				h.take()
				for b := first; b < first+n; b++ {
					im[b] = 0
				}
				log += fmt.Sprintf(" punch%d@%x", c.Index, v)
			} else {
				f := next()
				id = h.numbered(c, first, n, v, f)
				for b := first; b < first+n; b++ {
					im[b] = f
				}
				log += fmt.Sprintf(" write%d@%x+%d", c.Index, v, n)
			}
			content[c][v], last[c] = im, v
			if r.IntN(3) > 0 {
				h.sync(id)
			}
		}
	}
	h.settle()
	h.sync(h.numbered(core.ChunkID{Volume: 1, Inode: 7, Index: 9}, 0, 1, MakeVersion(in, 1), 9))
	var heads []core.LBA
	x, _ := h.s.Index().Lookup(testPool, core.ChunkID{Volume: 1, Inode: 7, Index: 9}, 0)
	magic := string(h.disk.Read(x.Header, 1)[:4])
	segs := map[uint32]bool{}
	for _, rec := range h.records {
		if len(rec.entries) == 0 || rec.entries[0].Kind == disklog.EntryBlob || segs[rec.segment] {
			continue
		}
		segs[rec.segment] = true
		for b := range h.s.sb.SegmentBlocks {
			if l := h.s.sb.LBA(rec.segment, uint32(b)); l != x.Header && string(h.disk.Read(l, 1)[:4]) == magic {
				heads = append(heads, l)
			}
		}
	}
	for range 1 + r.IntN(3) {
		k := r.IntN(len(heads))
		h.disk.FlipBit(heads[k], 60, 1)
		log += fmt.Sprintf(" LOSE%d/%d", k, len(heads))
	}
	for range 1 + r.IntN(2) {
		restart(h)
	}
	if h.s.Err() != nil || h.s.LostLSN() == 0 {
		return 0, ""
	}
	after := map[core.ChunkID]bool{}
	h.s.rec = nil
	got, decided := h.peerState(0, 1)
	for _, e := range h.s.lost.after {
		after[e.Chunk] = true
	}
	for _, p := range got {
		im, known := content[p.Chunk][p.Whole]
		if !known || p.Listed || p.Whole == 0 {
			continue
		}
		named := false
		for _, rec := range h.records {
			if rec.lsn > h.s.LostLSN() && !slices.ContainsFunc(h.s.GivenUp(), func(l disklog.LostAt) bool { return l.LSN == rec.lsn }) {
				for _, e := range rec.entries {
					named = named || e.Chunk == p.Chunk && e.Pool == testPool
				}
			}
		}
		if named && !after[p.Chunk] {
			proven++
		}
		if _, ok := h.s.chunkOf[PoolChunk{testPool, p.Chunk}]; ok {
			h.settleChunk(p.Chunk, p.Whole)
			h.settle()
		}
		for b, want := range im {
			var has byte
			if e, ok := h.s.Index().Lookup(testPool, p.Chunk, uint16(b)); ok && e.LBA != 0 {
				has = h.disk.Read(e.LBA+core.LBA(uint16(b)-e.First), 1)[0]
			}
			if has != want && (!rechosen || named && decided == in) {
				if os.Getenv("REVIEW_DUMP") != "" {
					for _, rec := range h.records {
						t.Logf("lsn %d seg %d %+v", rec.lsn, rec.segment, rec.entries)
					}
					t.Logf("lost %d %+v; decided %d of %d; reported %+v", h.s.LostLSN(), h.s.lost, decided, in, got)
				}
				return proven, fmt.Sprintf("seed %d: chunk %d reported whole at %#x (named after the loss: %v), block %d holds %d, want %d:%s", seed, p.Chunk.Index, p.Whole, named, b, has, want, log)
			}
		}
	}
	return proven, ""
}

func TestReviewAVersionReportedWholePastLostRecordsIsWhole(t *testing.T) {
	first, n := uint64(1), uint64(300)
	if s := os.Getenv("REVIEW_FIRST"); s != "" {
		first, _ = strconv.ParseUint(s, 10, 64)
	}
	if s := os.Getenv("REVIEW_SEEDS"); s != "" {
		n, _ = strconv.ParseUint(s, 10, 64)
	}
	for _, rechosen := range []bool{false, true} {
		proven, wrong := 0, 0
		for seed := first; seed < first+n; seed++ {
			p, bad := reviewWhole(t, seed, rechosen)
			if proven += p; bad != "" {
				if wrong++; wrong <= 4 {
					t.Errorf("rechosen %v: %s", rechosen, bad)
				}
			}
		}
		t.Logf("rechosen %v: %d seeds from %d, %d chunks proven whole, %d wrong", rechosen, n, first, proven, wrong)
	}
}
