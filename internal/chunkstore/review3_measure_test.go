package chunkstore

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
)

type rv3Variant struct {
	name            string
	div             uint64
	noShort, noWait bool
}

var rv3Variants = []rv3Variant{{"main", 1, true, true}, {"segment", 1, false, true}, {"tip", 4, false, false}}

func rv3Seeds(def int) int {
	if n, err := strconv.Atoi(os.Getenv("RV3_SEEDS")); err == nil {
		return n
	}
	return def
}

// Question 3: writes that fail with many at once on a disk far past its room, over fresh seeds, paired by seed. Every
// failure is NoSpace, no failed write shows, and no acknowledged write is lost, before a crash and after it.
func TestReview3ManyWritesAtOnceOnADiskFarPastItsRoom(t *testing.T) {
	defer func() { rv3 = rv3Reset }()
	for _, free := range []int{14, 17, 20} {
		for _, together := range []int{32, 64} {
			fails := [3][]int{}
			for seed := range uint64(rv3Seeds(6)) {
				for vi, v := range rv3Variants {
					rv3.div, rv3.noShort, rv3.noWait = v.div, v.noShort, v.noWait
					fails[vi] = append(fails[vi], rv3Many(t, 592000+seed, free, together))
				}
			}
			sum, worse, better := [3]int{}, 0, 0
			for i := range fails[0] {
				for vi := range fails {
					sum[vi] += fails[vi][i]
				}
				if fails[2][i] > fails[0][i] {
					worse++
				} else if fails[2][i] < fails[0][i] {
					better++
				}
			}
			t.Logf("free %d together %d: of %d writes main fails %d, a segment %d, tip %d; tip worse than main on %d seeds, better on %d", free, together, 2048*len(fails[0]), sum[0], sum[1], sum[2], worse, better)
		}
	}
}

var rv3Reset = rv3

// rv3After is how many of 50 writes one at a time, with none in flight, fail after rv3Busy's own did.
var rv3After int

func rv3Many(t *testing.T, seed uint64, free, together int) (failed int) {
	x := newHeldRun(t)
	x.r = core.NewRand(seed)
	x.h.light = true
	x.fillTo(free)
	for range x.r.Below(24) {
		x.h.sync(x.h.write(chunk(1), 0, fill(core.BlockSize, 1), 0))
	}
	type sent struct {
		id   uint64
		at   [2]uint32
		data []byte
	}
	newest := map[[2]uint32]uint64{}
	for n := 0; n < 2048; n += together {
		var batch []sent
		for range together {
			data := make([]byte, 4*core.BlockSize)
			x.r.Fill(data)
			at := [2]uint32{1 + uint32(x.r.Below(2)), uint32(x.r.Below(16)) * 4 * core.BlockSize}
			batch = append(batch, sent{x.h.write(chunk(at[0]), at[1], data, 0), at, data})
		}
		x.h.settle()
		for _, b := range batch {
			r := x.h.reply(b.id)
			switch {
			case r.Err == nil && r.Version > newest[b.at]:
				newest[b.at], x.last[b.at] = r.Version, b.data
			case r.Err != nil:
				failed++
				if !errors.Is(r.Err, disklog.ErrNoSpace) {
					t.Fatalf("seed %d: a write failed with %v", seed, r.Err)
				}
			}
		}
	}
	check := func(when string) {
		for k, want := range x.last {
			if got := x.h.readNow(chunk(k[0]), k[1], uint32(len(want))); !bytes.Equal(got, want) {
				t.Fatalf("seed %d free %d together %d, %s: chunk %d at %d reads %x, want %x of version %x", seed, free, together, when, k[0], k[1], got[:8], want[:8], newest[k])
			}
		}
		for n := uint32(100); ; n++ {
			if _, ok := x.h.s.ix.Chunk(testPool, chunk(n)); !ok {
				break
			}
			if got := x.h.readNow(chunk(n), 0, core.BlockSize); !bytes.Equal(got, fill(core.BlockSize, byte(n))) {
				t.Fatalf("seed %d: filler chunk %d reads wrong %s", seed, n, when)
			}
		}
	}
	check("before the crash")
	x.h.inv.Off(invReplay)
	x.h.disk.Crash(func(int, core.LBA) bool { return x.r.Below(2) == 0 })
	if !x.h.reopen(disklog.ModeOpen) {
		t.Fatalf("seed %d: not serving after the crash: %v", seed, x.h.s.Err())
	}
	check("after the crash")
	return failed
}

// Question 2: what relogs cost a disk that is only busy. Every client write is gated and commits once lag others were
// sent after it, as a primary's waits for its members; a held one never commits. The bytes logged again and every
// block the log wrote, over the bytes the writes logged.
func TestReview3WhatRelogsCostABusyDisk(t *testing.T) {
	defer func() { rv3 = rv3Reset }()
	for _, geo := range []disklog.Geometry{{SegmentBlocks: 64, SegmentCount: 256}, {SegmentBlocks: 256, SegmentCount: 96}} {
		for _, blocks := range []int{1, 4, 16} {
			for _, lag := range []int{1, 16, 128} {
				for _, held := range []bool{false, true} {
					for _, live := range []int{30, 36, 37, 38, 39} {
						if one := os.Getenv("RV3_ONE"); one != "" && (blocks != 4 || lag != 8 || geo.SegmentBlocks != 64) {
							continue
						}
						type res struct{ relog, all, failed, writes float64 }
						var got [3]res
						for vi, v := range rv3Variants {
							rv3.div, rv3.noShort, rv3.noWait = v.div, v.noShort, v.noWait
							r, a, f, n := rv3Busy(t, geo, blocks, lag, held, int(geo.DiskBlocks())*live/100/128, 592000)
							got[vi] = res{r, a, float64(f), float64(n)}
						}
						t.Logf("seg %d blocks %2d lag %3d held %-5v live %d%%: relogged/written main %.3f segment %.3f tip %.3f; log/written main %.2f segment %.2f tip %.2f; failed %v %v %v of %v",
							geo.SegmentBlocks, blocks, lag, held, live, got[0].relog, got[1].relog, got[2].relog, got[0].all, got[1].all, got[2].all, got[0].failed, got[1].failed, got[2].failed, got[0].writes)
						if got[2].relog > 1 {
							t.Errorf("relogs wrote %.2f times what the other writes did", got[2].relog)
						}
					}
				}
			}
		}
	}
}

func rv3Busy(t *testing.T, geo disklog.Geometry, blocks, lag int, held bool, chunks int, seed uint64) (relog, all float64, failed, writes int) {
	cfg := testConfig()
	cfg.Log.MaxReplayBytes = uint64(geo.SegmentCount/12) * uint64(geo.SegmentBlocks) * core.BlockSize
	cfg.Log.CompactionStepBytes = core.BlockSize
	cfg.Log.NoReserve, cfg.Log.Reserve = false, cfg.formulaReserve(geo.SegmentBlocks)
	cfg.CleanFree = 4
	h := newHarnessOn(t, cfg, geo)
	h.light, h.merging = true, true
	h.inv.Off(invReads)
	h.sync(h.persist(0, 1, 2, nil))
	r := core.NewRand(seed)
	per := 128 / blocks
	h.inv.Off(invReplay)
	type pend struct {
		id uint64
		c  core.ChunkID
	}
	var open []pend
	commit := func(keep int) {
		for len(open) > keep {
			p := open[0]
			open = open[1:]
			d, ok := h.durableAt[p.id]
			if !ok || d.Err != nil {
				if failed++; failed == 1 && os.Getenv("RV3_ONE") != "" {
					t.Logf("first failure %+v %v, reply %+v; free %d reserve %d usage %d", d, ok, h.replies[p.id], h.s.log.FreeSegments(), h.s.log.Reserve(), h.s.Fill())
				}
				continue
			}
			h.commit(p.c, d.Version)
			delete(h.durableAt, p.id)
			delete(h.ordered, p.id)
		}
	}
	put := func(c, at int) {
		ch := chunk(uint32(10 + c))
		open = append(open, pend{h.gated(ch, uint32(at*blocks)*core.BlockSize, fill(blocks*core.BlockSize, 1), 2), ch})
		h.settle()
		commit(lag)
	}
	for c := range chunks {
		for at := range per {
			put(c, at)
		}
	}
	if held {
		h.gated(chunk(5), 0, fill(2*core.BlockSize, 1), 2)
		h.settle()
	}
	n := min(4000, int(geo.DiskBlocks())/blocks)
	from, again, dur := h.s.writtenBytes(), h.s.cl.relog.bytes, h.s.log.DurableBytes()
	failed = 0
	for range n {
		put(int(r.Below(uint64(chunks))), int(r.Below(uint64(per))))
	}
	w := float64(h.s.writtenBytes() - from)
	if was := failed; was > 0 {
		commit(0)
		failed = 0
		for range 50 {
			put(int(r.Below(uint64(chunks))), int(r.Below(uint64(per))))
			commit(0)
		}
		rv3After, failed = failed, was
	} else {
		rv3After = 0
	}
	return float64(h.s.cl.relog.bytes-again) / w, float64(h.s.log.DurableBytes()-dur) / w, failed, n
}

// The busy disk at the edge, chunk by chunk of live data, over fresh seeds and with each change alone.
func TestReview3TheEdgeOfABusyDisk(t *testing.T) {
	defer func() { rv3 = rv3Reset }()
	vs := append(rv3Variants[:len(rv3Variants):len(rv3Variants)], rv3Variant{"quarter only", 4, false, true}, rv3Variant{"wait only", 1, false, false})
	geo := disklog.Geometry{SegmentBlocks: 64, SegmentCount: 256}
	if os.Getenv("RV3_BIG") != "" {
		geo = disklog.Geometry{SegmentBlocks: 256, SegmentCount: 96}
	}
	at := int(geo.DiskBlocks()) * 38 / 100 / 128
	env := func(k string, def int) int {
		if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
			return n
		}
		return def
	}
	for _, blocks := range []int{env("RV3_BLOCKS", 1)} {
		for _, lag := range []int{env("RV3_LAG", 16)} {
			for chunks := at - 2; chunks <= at+1; chunks++ {
				line := ""
				for _, v := range vs {
					rv3.div, rv3.noShort, rv3.noWait = v.div, v.noShort, v.noWait
					line += "; " + v.name
					for seed := range uint64(rv3Seeds(2)) {
						r, _, f, _ := rv3Busy(t, geo, blocks, lag, false, chunks, 592000+seed)
						line += " " + strconv.Itoa(f)
						if rv3After > 0 {
							line += "/" + strconv.Itoa(rv3After)
						}
						if r > 0.5 {
							line += "(relogs " + strconv.FormatFloat(r, 'f', 1, 64) + "x)"
						}
					}
				}
				t.Logf("seg %d blocks %d lag %d chunks %d (%.1f%%): failed of 4000/of 50 alone after%s", geo.SegmentBlocks, blocks, lag, chunks, float64(chunks*12800)/float64(geo.DiskBlocks()), line)
			}
		}
	}
}
