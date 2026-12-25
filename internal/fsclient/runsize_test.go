package fsclient

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const (
	invSizeKept  = "the size a mount reports never shrinks, across its daemon's restarts too"
	invSizeTaken = "a mount's read of its volume's record, unless a fault on its node may have failed it, leaves the mount at least the size the record held as the read started"
	invQuota     = "a node never overshoots by its own writes: a mount grows its files since its last sum read started only within the room the shard's sum it read and its own writes past their files' committed sizes as it started left in its size"
)

// startSize is the sized run's volume's size at its creation, under what one of its files
// reaches, and resizeGap the most time between two resizes, each growing it by sizeStep while the
// faults run.
const (
	startSize = 4 << 10
	sizeStep  = 8 << 10
	resizeGap = runFor / 6
)

// sizeRun is the state of a run whose volume has a size, which the run grows as a control plane's
// ControllerExpandVolume does: a Txn writing the record's new size, checked on the record it read.
type sizeRun struct {
	sizing bool
	// volSize is the size the volume's record is created with and each daemon's config gives, as a
	// node's publish context does, 0 for none; the record's size overrides the config's.
	volSize uint64
	// resizeAt is when the next resize starts, resizer the daemon whose loop sends it while its
	// answer is out, under resizeTok.
	resizeAt  core.Tick
	resizer   *daemon
	resizeTok uint64
	resizeTxn meta.Txn
	// shown is, per client node, the largest size its mounts reported.
	shown [maxClients]uint64
	// m is, per client node, the machine serving its mount at the last step; summing whether its
	// sum was in flight, which started at sumAt in its clock, the run's time each started in
	// sumsFrom, with accAt of its own writes in its usage and ownAt in fact; growth its growth
	// since by the last step; read whether its last sum read the shard's sum, shardRead, which
	// started with baseOwn of its own writes, cum its growth since; recording whether its read of
	// the volume's record was in flight, which started at recFrom with the record at recAt; rooms
	// the room past its last sum and growth since, at each change.
	m                [maxClients]*Machine
	summing, read    [maxClients]bool
	sumAt            [maxClients]core.Tick
	sumsFrom         [maxClients][]core.Tick
	accAt, shardRead [maxClients]uint64
	ownAt, growth    [maxClients]uint64
	baseOwn, cum     [maxClients]uint64
	recording        [maxClients]bool
	recFrom          [maxClients]core.Tick
	recAt            [maxClients]uint64
	rooms            [maxClients][]roomAt
	// recSize is the record's largest size the run saw; resizes counts those sizes, taken the
	// sizes a mount took above startSize, and sums the sums the mounts ended.
	recSize                     uint64
	resizes, taken, sums        int
	sizeErr, takenErr, quotaErr error
}

// roomAt is the room a mount's figures left past its last sum and growth since, from at.
type roomAt struct {
	at   core.Tick
	room uint64
}

// newSizedRun is the mount run over a volume of startSize, which its daemons read from the
// volume's record as a node's mount does, and the run grows.
func newSizedRun(t testing.TB, seed uint64, p plants) *fsRun {
	r := newFSRunOn(t, seed, p, 0, drawKernel, startSize, bigDisks)
	r.resizeAt = core.Tick(r.rng.Below(uint64(resizeGap)))
	r.inv.Register(invSizeKept, func() error { return r.sizeErr })
	r.inv.Register(invSizeTaken, func() error { return r.takenErr })
	r.inv.Register(invQuota, func() error { return r.quotaErr })
	return r
}

// pool is the pool a daemon's config names: none in a sized run, whose daemons read it, and the
// size, from the volume's record.
func (r *fsRun) pool() core.PoolID {
	if r.sizing {
		return 0
	}
	return 1
}

// record is the volume's record in the current state, encoded and decoded, if any.
func (r *fsRun) record(s *meta.Shard) ([]byte, meta.Volume, bool) {
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		panic(err)
	}
	if err := s.Scan(k, append(k, 0), 1, &r.scan); err != nil || len(r.scan.KVs) != 1 || !bytes.Equal(r.scan.KVs[0].Key, k) {
		return nil, meta.Volume{}, false
	}
	v, err := meta.DecodeVolume(r.scan.KVs[0].Value)
	return bytes.Clone(r.scan.KVs[0].Value), v, err == nil
}

// sized runs a sized run's step: a resize due while the faults run, and the checks of each mount's
// size and, at each sum it ends, of the volume's usage.
func (r *fsRun) sized() {
	if !r.sizing {
		return
	}
	now := r.s.Time()
	if d := r.resizer; d != nil && (r.ds[d.k] != d || !d.n.Up()) {
		r.resizer = nil
	}
	if now < runFor && r.resizer == nil && now >= r.resizeAt {
		r.resize()
	}
	s := r.current()
	if s != nil {
		if _, v, ok := r.record(s); ok && v.Size > r.recSize {
			r.recSize = v.Size
			r.resizes++
		}
	}
	for _, d := range r.ds {
		if d.g.m != nil && d.g.cfg.Pool != 0 {
			r.sizeChecks(d.k, d.g.m, now)
		}
	}
}

// sizeChecks checks daemon k's mount m at a step: its size against what it reported and what its
// record read brought, and its growth against the room its last sum read left.
func (r *fsRun) sizeChecks(k int, m *Machine, now core.Tick) {
	if r.m[k] != m {
		r.m[k], r.summing[k], r.read[k], r.recording[k], r.growth[k] = m, false, false, false, 0
	}
	switch size := m.cfg.Size; {
	case size < r.shown[k] && r.sizeErr == nil:
		r.sizeErr = fmt.Errorf("at %d daemon %d's mount reports the size %d, after %d", now, k, size, r.shown[k])
	case size > r.shown[k]:
		if size > startSize {
			r.taken++
		}
		r.shown[k] = size
	}
	switch {
	case m.use.recording && !r.recording[k]:
		r.recFrom[k], r.recAt[k] = now, r.recSize
	case !m.use.recording && r.recording[k] && m.cfg.Size < r.recAt[k] && !r.faulted(k, r.recFrom[k], now) && r.takenErr == nil:
		r.takenErr = fmt.Errorf("at %d daemon %d's mount ends a read of the volume's record, started at %d when it held the size %d, at the size %d", now, k, r.recFrom[k], r.recAt[k], m.cfg.Size)
	}
	r.recording[k] = m.use.recording
	var room uint64
	if m.use.summed {
		room = m.cfg.Size - min(m.cfg.Size, m.use.used+m.use.grown)
	}
	if rs := r.rooms[k]; len(rs) == 0 || rs[len(rs)-1].room != room {
		r.rooms[k] = append(rs, roomAt{now, room})
	}
	started := m.use.summing && (!r.summing[k] || m.use.at != r.sumAt[k])
	ended := r.summing[k] && (!m.use.summing || m.use.at != r.sumAt[k])
	grew := m.use.grown - min(m.use.grown, r.growth[k])
	if started {
		grew = m.use.grown
	}
	r.growth[k] = m.use.grown
	r.cum[k] += grew
	// Growth at the step a sum ends may have been admitted before the end, within the room the
	// sum before it left, as when the record read's answer, run first, lets held writes go.
	before := r.read[k] && r.shardRead[k]+r.baseOwn[k]+r.cum[k] > m.cfg.Size
	if ended {
		r.sums++
		// A sum that failed leaves the usage as it was, the last read's, and one done sets it to
		// what it added the shard's sum to; they meet only when that sum is 0. A sum that started
		// again at the step this one ended hides what it read.
		switch {
		case started:
			r.read[k] = false
		case m.use.used == m.use.acc:
			r.read[k], r.shardRead[k], r.baseOwn[k], r.cum[k] = true, m.use.acc-r.accAt[k], r.ownAt[k], m.use.grown
		}
	}
	if started {
		// The mount's own writes this step admitted after the sum started count in its growth.
		r.sumAt[k], r.accAt[k], r.ownAt[k] = m.use.at, m.use.acc, m.uncommitted()-min(m.uncommitted(), m.use.grown)
		r.sumsFrom[k] = append(r.sumsFrom[k], now)
	}
	r.summing[k] = m.use.summing
	if grew > 0 && r.read[k] && r.shardRead[k]+r.baseOwn[k]+r.cum[k] > m.cfg.Size && (!ended || before) && r.quotaErr == nil {
		r.quotaErr = fmt.Errorf("at %d daemon %d's mount grew its files by %d since its last sum read started, past the room left by the shard's sum it read, %d, and its own writes past their files' committed sizes as it started, %d, in its size %d", now, k, r.cum[k], r.shardRead[k], r.baseOwn[k], m.cfg.Size)
	}
}

// sumFrom is when daemon k's last sum started by at, 0 for none.
func (r *fsRun) sumFrom(k int, at core.Tick) core.Tick {
	i, _ := slices.BinarySearch(r.sumsFrom[k], at+1)
	if i == 0 {
		return 0
	}
	return r.sumsFrom[k][i-1]
}

// roomLeft is the least room daemon k's mount's figures left from from to to.
func (r *fsRun) roomLeft(k int, from, to core.Tick) uint64 {
	rs := r.rooms[k]
	i, _ := slices.BinarySearchFunc(rs, from, func(e roomAt, t core.Tick) int { return cmp.Compare(e.at, t) })
	room := uint64(math.MaxUint64)
	for i = max(i, 1) - 1; i < len(rs) && rs[i].at <= to; i++ {
		room = min(room, rs[i].room)
	}
	if room == math.MaxUint64 {
		return 0
	}
	return room
}

// outgrows reports whether op, a write of ino by daemon k, adds more to the file than the least room k's
// figures left while it ran: from the size stored, which a write past lost bytes grows by the hole they leave too.
func (r *fsRun) outgrows(k int, ino uint64, op sim.Op) bool {
	var stored uint64
	if s := r.current(); s != nil {
		if a, _, _, ok := r.look(s, ino); ok {
			stored = a.Size
		}
	}
	end := op.Input[1] + op.Input[2]
	return r.roomLeft(k, op.Invoke, op.Complete) < max(op.Input[2], end-min(end, stored))
}

// resize has a live daemon's loop send a Txn growing the volume's record by sizeStep, checked on
// the record the current state holds, and draws the next resize's time.
func (r *fsRun) resize() {
	r.resizeAt = r.s.Time() + core.Tick(r.rng.Below(uint64(resizeGap)))
	d := r.ds[r.rng.Below(uint64(len(r.ds)))]
	s := r.current()
	if s == nil || !d.n.Up() {
		return
	}
	old, v, ok := r.record(s)
	if !ok {
		return
	}
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Volume: vol, Tag: meta.VolumeRecord})
	if err != nil {
		panic(err)
	}
	v.Size += sizeStep
	r.resizeTxn = meta.Txn{Ops: []meta.Op{meta.Check(k, old, false), meta.Put(k, meta.AppendVolume(nil, &v))}}
	r.resizer = d
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action {
		return d.pass(ctx, acts, func() {
			d.rout.Reset()
			tok, err := d.rc.Txn(d.ctx, &r.resizeTxn, &d.rout)
			if err != nil {
				panic(err)
			}
			r.resizeTok = tok
			d.routedRoot()
		})
	})
}

// resizeAnswered reports whether a is the answer to the resize d's loop sent, which ends it; one
// that promises nothing has the resize start again, from the record as it is then.
func (r *fsRun) resizeAnswered(d *daemon, a meta.Answer) bool {
	if r.resizer != d || a.Token != r.resizeTok {
		return false
	}
	r.resizer = nil
	if errResend(a.Err) {
		r.resizeAt = r.s.Time()
	}
	return true
}

// nospc counts the run's writes that failed ENOSPC.
func (r *fsRun) nospc() int {
	n := 0
	for _, op := range r.hist.Ops() {
		if op.Input[0]&0xff == sim.FileWrite && len(op.Output) > 0 && op.Output[0] == uint64(ENOSPC) {
			n++
		}
	}
	return n
}

// The mount run over a volume with a size, created under what its files reach and grown while
// the faults run: each mount reads the size from the volume's record at its start and again with
// each sum of the volume's usage, and refuses a write ENOSPC past the room its last sum left. No
// mount's size shrinks, each takes the record's size at its next read of it, and none overshoots
// by its own writes, the volume passing its size only by the other nodes' writes of a cache period.
func TestTheMountsSizedRunKeepsItsInvariants(t *testing.T) {
	var resizes, grown, sums, nospc int
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newSizedRun(t, seed, plants{})
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		resizes, grown, sums, nospc = resizes+r.resizes, grown+r.taken, sums+r.sums, nospc+r.nospc()
	})
	if seeds.Default() && (resizes < 20 || grown < 20 || sums < 100 || nospc < 10) {
		t.Fatalf("%d record sizes, %d sizes taken by a mount past the first, %d sums, %d writes refused ENOSPC", resizes, grown, sums, nospc)
	}
	t.Logf("%d record sizes, %d sizes taken by a mount past the first, %d sums, %d writes refused ENOSPC", resizes, grown, sums, nospc)
}

// Planted, each of the size's rules fails the sized run: a mount's start that takes its pool from
// the volume's record but not its size, so a daemon restarted after a resize reports none until
// its first sum; a running mount that keeps its size when a sum's record read brings a larger one;
// a write let past the room the mount's last sum left, or past the room less its growth since; and
// writes checked against the size the session started with, refused ENOSPC with room left.
func TestPlantedSizeBugsFailTheSizedRun(t *testing.T) {
	budget := seeds.Budget{Seeds: plantBudget}
	for _, c := range []struct {
		p    plants
		seed uint64
		n    int
		inv  string
	}{
		{plants{startUnsized: true}, 0, seeds.For(57, 60), invSizeKept},
		{plants{noRegrow: true}, 2, seeds.For(54, 60), invSizeTaken},
		{plants{overQuota: true}, 0, seeds.For(55, 60), invQuota},
		{plants{ownOvershoot: true}, 0, seeds.For(55, 60), invQuota},
		{plants{oldSizeCheck: true}, 13, seeds.For(17, 60), invErrno},
	} {
		if !seeds.Catch(t, &budget, c.seed, c.n, func(seed uint64) (bool, error) {
			r := newSizedRun(t, seed, c.p)
			r.inv.Only(c.inv)
			return breaks(r.run(), c.inv)
		}) {
			t.Errorf("planted %+v: the scan from seed %d broke no %q", c.p, c.seed, c.inv)
		}
	}
}

// The sized run excuses ENOSPC from a write by what it adds to the volume, which counts a file by its size: a write past bytes a
// failed fsync lost adds the hole they leave too. One that adds no more than the room is refused for no reason.
func TestAWriteIsRefusedForTheHoleItLeavesToo(t *testing.T) {
	r := newSizedRun(t, 1, plants{})
	if err := r.run(); err != nil {
		t.Fatal(err)
	}
	ino := r.files[0].ino
	a, _, _, ok := r.look(r.current(), ino)
	if !ok || a.Size == 0 {
		t.Fatalf("the run left file %#x with size %d", ino, a.Size)
	}
	for _, c := range []struct {
		off, n, room uint64
		wants        bool
	}{
		{a.Size + 416, 384, 496, true},
		{a.Size + 416, 384, 800, false},
		{a.Size, 384, 383, true},
		{a.Size, 384, 384, false},
	} {
		r.rooms[0] = []roomAt{{0, c.room}}
		if got := r.outgrows(0, ino, sim.Op{Invoke: 1, Complete: 2, Input: [sim.OpWords]uint64{sim.FileWrite, c.off, c.n}}); got != c.wants {
			t.Errorf("%d bytes at %d of a file of %d with room for %d: excused %v", c.n, c.off, a.Size, c.room, got)
		}
	}
}
