package disklog_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

type namingOp struct {
	idx   uint32
	v     uint64
	whole bool
}

// namingRun is one log under random work and power cuts, and what it acknowledged.
type namingRun struct {
	*harness
	r       *core.Rand
	cur     map[uint32]namingOp // the newest acknowledged write of each chunk
	fly     map[disklog.Ticket]namingOp
	named   uint64 // newest checkpoint some start could load
	v       uint64
	said    string
	headers bool // the next power cut lands segment headers alone
	filled  int
	st      *namingSeen
}

type namingSeen struct{ starts, unnamed, midEmpty, freed, whole, cleaned, cuts int }

func (u *namingRun) sayf(f string, a ...any) { u.said += "\n" + fmt.Sprintf(f, a...) }

// check fails the test unless some segment header names the newest checkpoint a start could load, whichever unflushed writes land.
func (u *namingRun) check(when string) {
	if u.log != nil {
		u.named = max(u.named, u.log.NamedLSN())
	}
	if u.named == 0 {
		return
	}
	for s := uint32(1); s < u.geo.SegmentCount; s++ {
		ok := true
		for _, b := range u.disk.Versions(u.geo.LBA(s, 0)) {
			if b == nil {
				ok = false
				break
			}
			hd, err := disklog.DecodeSegmentHeader(b)
			ok = ok && err == nil && hd.Manifest.LSN >= u.named
		}
		if ok {
			return
		}
	}
	for s := uint32(1); s < u.geo.SegmentCount; s++ {
		for i, b := range u.disk.Versions(u.geo.LBA(s, 0)) {
			if b != nil {
				hd, err := disklog.DecodeSegmentHeader(b)
				u.sayf("segment %d version %d: seq %d names %d %v", s, i, hd.Seq, hd.Manifest.LSN, err)
			}
		}
	}
	if u.log != nil {
		u.sayf("unnamed %v, free %d, pending %+v", disklog.Unnamed(u.log), u.log.FreeSegments(), u.pending)
	}
	u.t.Fatalf("%s: no header names the checkpoint at LSN %d whichever writes land%s", when, u.named, u.said)
}

func (u *namingRun) steps(n int, when string) {
	for ; n != 0 && (len(u.pending) > 0 || u.reread()); n-- {
		var ready []int
		for j := range u.pending {
			if u.eligible(j) {
				ready = append(ready, j)
			}
		}
		u.step(ready[u.r.Below(uint64(len(ready)))])
		u.check(when)
	}
}

func (u *namingRun) take(ev disklog.Event) {
	switch ev.Kind {
	case disklog.Durable:
		for _, t := range ev.Tickets {
			if op, ok := u.fly[t]; ok {
				delete(u.fly, t)
				if op.v > u.cur[op.idx].v {
					u.cur[op.idx] = op
				}
			}
		}
	case disklog.Failed:
		for _, t := range ev.Tickets {
			delete(u.fly, t)
		}
	}
}

func (u *namingRun) send(small bool) {
	u.v++
	op := namingOp{idx: uint32(u.r.Below(7)), v: u.v}
	if u.filled > 0 && u.r.Chance(1, 2) {
		op.idx = 100 + uint32(u.r.Below(uint64(u.filled)))
	}
	for _, f := range u.fly {
		if f.idx == op.idx {
			return
		}
	}
	if !small && u.log.SlotAvailable(u.pool, core.NoBuf) {
		op.whole = true
		u.st.whole++
		u.fly[u.submit(disklog.Hot, u.harness.whole(op.idx, op.v, chunkData(op.idx, op.v)))] = op
	} else {
		n := []uint16{1, 5, 60, 200}[u.r.Below(4)]
		s := []disklog.Stream{disklog.Hot, disklog.Cold}[u.r.Below(2)]
		u.fly[u.submit(s, u.chunkWrite(op.idx, 0, n, op.v))] = op
	}
	u.sayf("sent %+v, free %d", op, u.log.FreeSegments())
}

// free frees every slot that holds no whole chunk written or in flight newest.
func (u *namingRun) free() {
	for _, lba := range u.log.SlotsInUse(nil) {
		got := u.read(lba, 1)
		keep := false
		for idx, op := range u.cur {
			keep = keep || op.whole && bytes.Equal(got, blockData(chunkOf(idx), op.v, 0))
		}
		for _, op := range u.fly {
			keep = keep || op.whole && bytes.Equal(got, blockData(chunkOf(op.idx), op.v, 0))
		}
		if !keep {
			if err := u.log.FreeSlot(lba, &u.out); err != nil {
				u.t.Fatal(err)
			}
			u.st.freed++
			u.absorb()
			u.sayf("slot %d freed", lba)
		}
	}
}

// fill writes whole chunks until left segments are free outside the reserve.
func (u *namingRun) fill(left int) {
	u.filled = 0
	for u.log.SlotAvailable(u.pool, core.NoBuf) && u.log.FreeOutsideReserve() > left && u.filled < 40 {
		u.v++
		op := namingOp{idx: 100 + uint32(u.filled), v: u.v, whole: true}
		u.fly[u.submit(disklog.Hot, u.harness.whole(op.idx, op.v, chunkData(op.idx, op.v)))] = op
		u.steps(-1, "fill")
		u.filled++
	}
	u.sayf("filled %d, free %d", u.filled, u.log.FreeSegments())
}

func (u *namingRun) clean() {
	for s := uint32(1); s < u.geo.SegmentCount; s++ {
		if us, _ := u.log.Usage(s); us.State == disklog.SegmentUsed && u.log.Cleanable(s) && !u.log.HoldsPiece(s) && !u.log.HoldsManifestPiece(s) {
			if us.Live > 0 {
				if err := u.log.AddLive(s, -int(us.Live)); err != nil {
					u.t.Fatal(err)
				}
			}
			if err := u.log.Free(&u.ctx, s, &u.out); err == nil {
				u.st.cleaned++
				u.sayf("segment %d cleaned", s)
			}
			u.absorb()
			u.check("cleaned")
		}
	}
}

func (u *namingRun) checkpoint(full bool) {
	if err := u.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: u.log.DurableLSN()}}); err != nil {
		return
	}
	if u.r.Chance(1, 2) {
		u.send(u.r.Chance(1, 2))
		u.steps(int(u.r.Below(5)), "in a checkpoint")
	}
	if err := u.log.EndCheckpoint(&u.ctx, &u.out); err != nil {
		return
	}
	u.absorb()
	if full {
		u.steps(-1, "ending a checkpoint")
	}
	if u.r.Chance(2, 3) {
		u.log.NameNewest()
	}
	u.sayf("checkpoint, manifest at %d, named %d", u.log.Manifest().LSN, u.log.NamedLSN())
}

func (u *namingRun) land() {
	lands := u.r.Below(5)
	one := u.headers || u.r.Chance(1, 2)
	u.headers = false
	u.disk.CrashSectors(func(_ int, lba core.LBA, _ int) bool {
		if one {
			return uint32(uint64(lba)%uint64(u.geo.SegmentBlocks)) == 0
		}
		return u.r.Chance(lands, 4)
	})
	u.st.cuts++
	u.sayf("cut, headers alone %v, else %d/4", one, lands)
	u.check("cut")
}

func (u *namingRun) start() {
	acked := u.log.DurableLSN()
	named := u.named
	for cuts := 0; ; cuts++ {
		left := int(u.r.Below(12))
		u.unbegun = u.r.Chance(1, 3)
		cutting := cuts < 4 && u.r.Chance(2, 3)
		res, cut := u.recoverOnce(disklog.ModeOpen, func(a core.Action) bool {
			u.check("a start")
			if u.log != nil && disklog.Unnamed(u.log) {
				u.st.midEmpty++
			}
			if a.Kind == core.ActDiskRead || !cutting {
				return false
			}
			left--
			return left < 4
		})
		if cut {
			u.land()
			continue
		}
		u.st.starts++
		if res.err != nil || res.durable < acked || res.manifest.LSN < named || res.lost != 0 || len(res.outranked) > 0 {
			u.t.Fatalf("acknowledged to %d, named %d: %v %+v%s", acked, named, res, res.manifest, u.said)
		}
		for _, op := range u.fly {
			if op.v > u.cur[op.idx].v && slices.ContainsFunc(res.replayed, func(ev disklog.Event) bool {
				return slices.ContainsFunc(ev.Entries, func(e disklog.Entry) bool {
					return e.Chunk == chunkOf(op.idx) && ev.LSN > 0 && u.holdsOp(ev, op)
				})
			}) {
				u.cur[op.idx] = op
			}
		}
		clear(u.fly)
		if disklog.Unnamed(u.log) {
			u.st.unnamed++
		}
		if u.unbegun {
			if u.r.Below(3) > 0 {
				u.free()
			}
			if u.r.Chance(1, 2) {
				for range u.r.Range(1, 3) {
					u.send(u.r.Chance(1, 4))
				}
				u.steps(int(u.r.Below(4)), "sent before Begin")
			}
			u.log.Begin(&u.ctx, &u.out)
			u.absorb()
			u.steps(int(u.r.Below(4)), "begun")
			if u.r.Chance(1, 2) {
				u.steps(-1, "begun")
			}
		}
		u.sayf("start: durable %d, manifest %d, free %d, unnamed %v", res.durable, res.manifest.LSN, u.log.FreeSegments(), disklog.Unnamed(u.log))
		u.check("started")
		for idx, op := range u.cur {
			if op.whole && !slices.ContainsFunc(u.log.SlotsInUse(nil), func(lba core.LBA) bool { return bytes.Equal(u.read(lba, core.BlocksPerChunk), chunkData(idx, op.v)) }) {
				u.t.Fatalf("chunk %+v in no slot%s", op, u.said)
			}
		}
		return
	}
}

func (u *namingRun) holdsOp(ev disklog.Event, op namingOp) bool {
	for i := range ev.Entries {
		if e := &ev.Entries[i]; e.Chunk == chunkOf(op.idx) && e.Version == op.v {
			return true
		}
	}
	return false
}

// idle runs the disk until nothing is in flight. A log that has not named its checkpoint again then has no segment to name it with.
func (u *namingRun) idle() {
	disklog.StartRounds(u.log, &u.ctx, &u.out)
	u.absorb()
	for u.steps(-1, "idle"); u.lookOne(); u.steps(-1, "idle") {
	}
	if disklog.Unnamed(u.log) && u.log.FreeSegments() > 0 {
		u.t.Fatalf("idle, with %d segments free and none that names the checkpoint%s", u.log.FreeSegments(), u.said)
	}
}

func namingWalk(t *testing.T, seed uint64, st *namingSeen) {
	r := core.NewRand(sim.Salted(seed))
	cfg := mergeConfig(1)
	cfg.CommitDepth = int(r.Range(1, 4))
	cfg.NoTrim = r.Chance(1, 2)
	cfg.NoReserve, cfg.Reserve = true, 0
	if r.Chance(1, 2) {
		cfg.NoReserve, cfg.Reserve = false, 3
	}
	seg := []uint32{core.BlocksPerChunk, 2 * core.BlocksPerChunk, 256}[r.Below(3)]
	u := &namingRun{harness: slotHarness(t, seg, uint32(r.Range(6, 12)), cfg), r: r, cur: map[uint32]namingOp{}, fly: map[disklog.Ticket]namingOp{}, st: st}
	u.byLog = true
	u.onEvent = u.take
	u.sayf("seed %d depth %d notrim %v reserve %d seg %d", seed, cfg.CommitDepth, cfg.NoTrim, cfg.Reserve, seg)
	for range 6 {
		for range r.Range(2, 8) {
			switch r.Below(8) {
			case 0, 1:
				u.checkpoint(r.Chance(3, 4))
			case 2:
				u.free()
			case 3:
				u.clean()
			case 4:
				u.steps(-1, "all")
			default:
				u.send(r.Chance(1, 2))
			}
			u.check("submitted")
			u.steps(int(r.Below(6)), "steps")
		}
		if r.Chance(1, 3) {
			u.steps(-1, "all")
			u.idle()
			if u.calls.Len() > 0 && u.log.Queued() == 0 { // An item that waits for room waits on.
				t.Fatalf("%v%s", u.allAnswered(nil), u.said)
			}
		}
		if r.Chance(2, 3) {
			u.steps(-1, "all")
			u.clean()
			if r.Chance(1, 2) {
				u.free()
				u.steps(-1, "all")
				u.fill(int(r.Range(1, 2)))
			}
			if u.log.BeginCheckpoint([]disklog.CheckpointIndex{{Owner: indexOwner, ReplayLSN: u.log.DurableLSN()}}) == nil {
				for range r.Below(4) { // slots given and freed past the base: the segment opened next may have been one
					u.send(r.Chance(1, 2))
					u.steps(-1, "past the base")
					u.free()
					u.steps(-1, "past the base")
				}
				if u.log.EndCheckpoint(&u.ctx, &u.out) == nil {
					u.absorb()
					u.steps(-1, "checkpoint")
					u.log.NameNewest()
					for range r.Range(1, 4) {
						u.send(true)
					}
					u.steps(int(r.Below(5)), "naming")
					u.sayf("naming in flight")
				}
			}
			u.headers = r.Chance(4, 5)
		} else {
			u.steps(int(r.Below(4)), "steps")
		}
		u.land()
		u.start()
		if r.Chance(1, 2) {
			u.free()
			u.idle()
		}
	}
}

// A start loads the checkpoint that some segment's header names. Over random writes, checkpoints, freed slots, cleaned segments and power cuts, often one that
// lands a new segment's header alone, also in the middle of a start, some header names the newest such checkpoint at every step, whichever writes land. Each
// start opens at that one or a newer, with every acknowledged write.
func TestAHeaderNamesTheNewestCheckpointAtEveryStep(t *testing.T) {
	t.Parallel()
	var seen namingSeen
	seeds.Run(t, 1, 60, func(seed uint64) { namingWalk(t, seed, &seen) })
	if seeds.Default() && (seen.unnamed == 0 || seen.midEmpty == 0 || seen.freed == 0 || seen.whole == 0 || seen.cleaned == 0) {
		t.Fatalf("the seeds missed a case: %+v", seen)
	}
	t.Logf("%+v", seen)
}
