package chunkstore

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

const midBlocks = 200

// midRun is one disk's random history of two chunks, with what each version of each holds.
type midRun struct {
	*relogRun
	r       *rand.Rand
	chunks  []core.ChunkID
	content map[core.ChunkID]map[uint64][midBlocks]byte
	base    map[core.ChunkID]uint64
	was     map[core.ChunkID]uint64
	in      uint32
	req     uint64
	fresh   bool // no restart since the newest decision, so the chunks take writes
	fill    byte
	stalled bool // checkpoints are kept from starting
	log     string
	st      *midStats
}

type midStats struct{ reports, lost, whole, doubted, unread, refills, again int }

func (m *midRun) note(f string, a ...any) { m.log += " " + fmt.Sprintf(f, a...) }

func (m *midRun) items(c core.ChunkID) []item {
	ci, ok := m.s.chunkOf[PoolChunk{testPool, c}]
	if !ok {
		return nil
	}
	var its []item
	for _, oi := range m.s.chunks[ci].pending {
		for _, it := range m.s.ops[oi].items {
			if it.state == itemDurable {
				its = append(its, it)
			}
		}
	}
	return its
}

// put orders a gated write or punch of c, on top of the newest version, and reports whether the log had room.
func (m *midRun) put(c core.ChunkID) bool {
	r := m.r
	first, n := r.IntN(midBlocks-8), 1+r.IntN(8)
	switch r.IntN(4) {
	case 0:
		first, n = 0, 1+r.IntN(midBlocks-1)
	case 1, 2:
		first = r.IntN(30)
		n = int(m.s.maxWrite) + r.IntN(midBlocks-first-int(m.s.maxWrite))
	}
	if m.fill++; m.fill == 0 {
		m.fill = 1
	}
	im, f := m.content[c][m.base[c]], m.fill
	m.was[c] = m.s.Newest(testPool, c)
	m.changed = true
	m.req++
	if r.IntN(5) == 0 && m.was[c] != 0 {
		f = 0
		m.s.Punch(&m.ctx, Request{Pool: testPool, ID: m.id(), Chunk: c, Off: uint32(first) * core.BlockSize, Len: uint32(n) * core.BlockSize, Buf: core.NoBuf, Interval: m.in, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: m.req, Oldest: m.req}, &m.out)
		m.take()
	} else {
		m.writeReq(c, uint32(first)*core.BlockSize, fill(n*core.BlockSize, f), Request{Interval: m.in, Gated: true, PGs: 1, Session: 1, Incarnation: 1, Request: m.req, Oldest: m.req})
	}
	for b := first; b < first+n; b++ {
		im[b] = f
	}
	was := m.s.Newest(testPool, c)
	for was == m.was[c] && m.step() {
		was = m.s.Newest(testPool, c)
	}
	v := was
	if v == m.was[c] {
		return false
	}
	m.base[c], m.content[c][v] = v, im
	m.note("put%d@%x[%d,%d)=%d", c.Index, v, first, first+n, f)
	return true
}

func (m *midRun) commitSome(c core.ChunkID, n int) {
	for range n {
		ci, ok := m.s.chunkOf[PoolChunk{testPool, c}]
		if !ok || len(m.s.chunks[ci].pending) == 0 {
			return
		}
		o := &m.s.ops[m.s.chunks[ci].pending[0]]
		if !o.req.Gated || o.req.ID == 0 {
			return
		}
		m.note("commit%d@%x", c.Index, o.version)
		m.s.Commit(&m.ctx, testPool, c, o.req.ID, &m.out)
		m.take()
		m.settle()
	}
}

// age writes another chunk until the k-th held item is logged again, or gives up.
func (m *midRun) age(c core.ChunkID, k int) {
	its := m.items(c)
	if k >= len(its) {
		return
	}
	for i := range 700 {
		now := m.items(c)
		if k >= len(now) || now[k].lsn != its[k].lsn {
			break
		}
		id := m.write(chunk(1), uint32(i%16)*4*core.BlockSize, fill(4*core.BlockSize, byte(i)), 0)
		if m.r.IntN(2) == 0 {
			continue
		}
		m.settle()
		if _, ok := m.replies[id]; !ok {
			m.note("stuck")
			break
		}
	}
	m.st.again++
	m.note("again%d to %d/%d", c.Index, k, len(its))
}

func (m *midRun) lose() {
	c := m.chunks[m.r.IntN(len(m.chunks))]
	its := m.items(c)
	if m.r.IntN(5) == 0 {
		if e, ok := m.s.Index().Lookup(testPool, chunk(1), uint16(m.r.IntN(64))); ok && e.Header != 0 {
			m.disk.FlipBit(e.Header, 60, 1)
			m.note("LOSE other")
		}
		return
	}
	if len(its) == 0 || m.r.IntN(4) == 0 {
		// The record of a mapped block, as a checkpoint may name one past the replay point.
		if e, ok := m.s.Index().Lookup(testPool, c, uint16(m.r.IntN(midBlocks))); ok && e.Header != 0 {
			m.disk.FlipBit(e.Header, 60, 1)
			m.note("LOSE%d mapped [%d,%d)@%x", c.Index, e.First, e.First+e.Count, e.Version)
		}
		return
	}
	it := its[m.r.IntN(len(its))]
	m.disk.FlipBit(it.lba, 60, 1)
	m.note("LOSE%d lsn%d %v first%d @%x", c.Index, it.lsn, it.entry.Kind, it.entry.First, it.entry.Version)
}

// stall keeps the store from starting a checkpoint, or no longer.
func (m *midRun) stall(on bool) {
	if m.stalled != on {
		m.s.checkpointing, m.stalled = on, on
	}
}

func (m *midRun) crash() bool {
	m.stall(false)
	if m.r.IntN(3) == 0 {
		for range m.r.IntN(12) {
			m.step()
		}
		m.queue = m.queue[:0]
		m.note("crash midway")
	} else {
		m.settle()
	}
	restart(m.harness)
	m.fresh = false
	m.note("RESTART(lost %d)", m.s.LostLSN())
	return m.s.Err() == nil
}

// pass writes a manifest and other chunks until it is the one a restart replays from, or gives up, as past a held record that reads no more.
func (m *midRun) pass() {
	m.s.beginCheckpoint(&m.ctx, true, &m.out)
	m.take()
	m.settle()
	for i := 0; i < 1000 && m.s.Log().ReplayFloor() < m.s.replayLSN; i++ {
		m.other()
		m.settle()
	}
	m.note("checkpoint")
}

// decide has the next decision keep of each chunk what the disk reports whole, or list it for its newest version and refill it,
// as peering does for a chunk in doubt, and checks the blocks of what was reported whole.
func (m *midRun) decide() string {
	m.settle()
	got, _, err := m.s.PeerState(testPool, 0, 1, nil)
	if err != nil { // a write waits for room in a full log
		if !m.crash() {
			return "end"
		}
		got, _ = m.peerState(0, 1)
	}
	m.in++
	var ls []ChunkVersion
	keep := map[core.ChunkID]uint64{}
	for _, c := range m.chunks {
		k := slices.IndexFunc(got, func(p ChunkPeer) bool { return p.Chunk == c })
		if k < 0 {
			if m.base[c] != 0 {
				ls = append(ls, ChunkVersion{Chunk: c, Version: m.base[c]})
			}
			continue
		}
		p := got[k]
		m.st.reports++
		if m.s.LostLSN() != 0 {
			m.st.lost++
			if p.Whole != 0 {
				m.st.whole++
			} else {
				m.st.doubted++
			}
		}
		if p.Whole == 0 || p.Listed || m.r.IntN(5) == 0 {
			ls = append(ls, ChunkVersion{Chunk: c, Version: m.base[c]})
			continue
		}
		keep[c] = p.Whole
	}
	id := m.persist(0, 1, m.in, ls)
	m.settle()
	if r, ok := m.replies[id]; !ok || r.Err != nil {
		return "end"
	}
	m.note("DECIDE%d%v keep%x", m.in, len(ls), keep)
	for _, c := range append(slices.Clone(m.chunks), m.hold) {
		if _, ok := m.s.chunkOf[PoolChunk{testPool, c}]; ok {
			m.settleChunk(c, m.s.Settled(testPool, c))
		}
	}
	m.settle()
	for _, c := range m.chunks {
		if v, ok := keep[c]; ok {
			if bad := m.compare(c, v); bad != "" {
				return bad
			}
			m.base[c] = v
		}
	}
	for _, l := range ls {
		data, holes := map[uint16]byte{}, []uint16{}
		for b, v := range m.content[l.Chunk][l.Version] {
			if v != 0 {
				data[uint16(b)] = v
			} else {
				holes = append(holes, uint16(b))
			}
		}
		if len(data) == 0 {
			continue
		}
		id := m.recoverWrite(Request{Pool: testPool, Chunk: l.Chunk, HasVer: true, Ver: l.Version, Interval: m.in, Buf: recoveryBuf(m.harness, data, holes...)})
		m.settle()
		if r, ok := m.replies[id]; !ok || r.Err != nil {
			m.note("refill%d: %v", l.Chunk.Index, r.Err)
			return "end"
		}
		m.st.refills++
		m.note("refill%d", l.Chunk.Index)
		if bad := m.compare(l.Chunk, l.Version); bad != "" {
			return bad
		}
	}
	m.fresh = true
	return ""
}

// compare reads chunk c, which the disk holds at version v: a wrong byte with no error is the finding.
func (m *midRun) compare(c core.ChunkID, v uint64) string {
	want, known := m.content[c][v]
	if !known {
		return fmt.Sprintf("chunk %d whole at %x, never written", c.Index, v)
	}
	for b := range want {
		var has byte
		if e, ok := m.s.Index().Lookup(testPool, c, uint16(b)); ok && e.LBA != 0 {
			has = m.disk.Read(e.LBA+core.LBA(uint16(b)-e.First), 1)[0]
		}
		if has == want[b] {
			continue
		}
		id := m.read(c, uint32(b)*core.BlockSize, core.BlockSize)
		m.settle()
		if r, ok := m.replies[id]; !ok || r.Err != nil {
			m.st.unread++
			continue
		}
		if got := m.bytesOf(id, uint32(b)*core.BlockSize, core.BlockSize)[0]; got != want[b] {
			return fmt.Sprintf("chunk %d held whole at %x, block %d reads %d, want %d", c.Index, v, b, got, want[b])
		}
	}
	return ""
}

func midHistory(t *testing.T, seed uint64, st *midStats) (bad string) {
	x := newRelogRun(t)
	for _, i := range []string{invAcked, invVersions, invUsage, invPools, invRebuild} {
		x.inv.Off(i)
	}
	m := &midRun{relogRun: x, r: rand.New(rand.NewPCG(seed, 5510)), chunks: []core.ChunkID{x.z, chunk(5)}, content: map[core.ChunkID]map[uint64][midBlocks]byte{}, base: map[core.ChunkID]uint64{}, was: map[core.ChunkID]uint64{}, in: 2, fresh: true, st: st}
	for _, c := range m.chunks {
		m.content[c] = map[uint64][midBlocks]byte{}
	}
	if m.r.IntN(3) > 0 {
		x.replayFrom()
	}
	focus := m.r.IntN(2) == 0
	for range 5 + m.r.IntN(14) {
		c := m.chunks[m.r.IntN(2)]
		k := m.r.IntN(16)
		if focus && k >= 12 && k < 15 {
			k = 9 // no loss before the last start
		}
		switch {
		case k < 5 && m.fresh:
			if !m.put(c) {
				return "" // the log is full
			}
			if m.r.IntN(2) == 0 {
				m.settle()
			}
		case k == 5:
			m.settle()
			m.commitSome(c, 1+m.r.IntN(2))
		case k < 10:
			if n := len(m.items(c)); n > 0 {
				m.age(c, m.r.IntN(n))
			}
		case k == 10:
			m.settle()
			if m.stalled {
				m.stall(false)
			} else if !m.s.checkpointing {
				m.stall(true)
				m.note("no checkpoint")
			}
		case k == 11 && !m.stalled:
			m.settle()
			if m.s.checkpointing {
				continue
			}
			m.pass()
		case k == 12:
			m.lose()
		case k == 13:
			m.lose()
			if !m.crash() {
				return ""
			}
		case k == 14:
			if !m.crash() {
				return ""
			}
		case k == 15:
			m.stall(false)
			if bad := m.decide(); bad != "" {
				if bad == "end" {
					return ""
				}
				return bad + ":" + m.log
			}
		}
	}
	if its := m.items(m.chunks[m.r.IntN(2)]); focus && len(its) > 0 {
		// The part logged again last is lost, with a decision between or none.
		it := slices.MaxFunc(its, func(a, b item) int { return cmp.Compare(a.lsn, b.lsn) })
		m.stall(false)
		m.settle()
		if !m.s.checkpointing && m.r.IntN(4) > 0 {
			m.pass()
		}
		if m.r.IntN(3) == 0 {
			if bad := m.decide(); bad != "" {
				return ""
			}
		}
		m.disk.FlipBit(it.lba, 60, 1)
		m.note("LOSE lsn%d %v first%d @%x", it.lsn, it.entry.Kind, it.entry.First, it.entry.Version)
	} else {
		m.lose()
	}
	if !m.crash() {
		return ""
	}
	if bad := m.decide(); bad != "" && bad != "end" {
		return bad + ":" + m.log
	}
	return ""
}

// Long random histories of two chunks on one disk: overlapping writes and punches of several records, some committed, logged again up to
// any entry, with checkpoints or none, records lost, crashes in the middle of an entry logged again, decisions and refills
// between. What the disk reports whole past a lost record is what was written.
func TestReviewMidpartLongHistories(t *testing.T) {
	t.Parallel()
	st := &midStats{}
	seeds.Run(t, 0, 60, func(seed uint64) {
		if bad := midHistory(t, seed, st); bad != "" {
			t.Errorf("seed %d: %s", seed, bad)
		}
	})
	t.Logf("%+v", *st)
}
