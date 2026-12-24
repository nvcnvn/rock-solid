package chunkstore

import (
	"bytes"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// rottedMove is a rep2 PG whose move to a third disk is reported recovered, no table having taken the report yet, with
// an acknowledged write of want at version v on all three members.
type rottedMove struct {
	*primaryRun
	ch   core.ChunkID
	v    uint64
	want byte
	// stays is the nodes of the members that stay, the new one first, and left the disk that leaves.
	stays []int
	left  uint32
}

func newRottedMove(t *testing.T) *rottedMove {
	s := seededSoleRun(t, 1, 2, 3)
	c, ch := s.c, chunkIn(pg0, 1, 0)
	r := &primaryRun{c: c, a: s.a, chunks: [2]core.ChunkID{ch, chunkIn(pg0, 1, 1)}, ops: map[core.RequestID]faultOp{}, version: map[core.RequestID][]uint64{},
		kept: map[uint32][]keptChunk{}, sent: map[[2]uint64]Update{}, acked: map[blockVersion][]byte{}, errs: map[string]error{}}
	c.onPass = r.pass
	m := &rottedMove{primaryRun: r, ch: ch, left: r.members()[1].Disk}
	write := func(fill byte) {
		data := bytes.Repeat([]byte{fill}, core.BlockSize)
		id := c.write(pg0, ch, 0, data)
		r.ops[id] = faultOp{c: ch, n: core.BlockSize, data: data}
		c.until(id)
		if rp := c.reply(id); rp.Status != StatusOK {
			t.Fatalf("write of %#x answered %+v", fill, rp)
		}
		m.v, m.want = c.reply(id).Version, fill
		c.settle()
	}
	write(0x11)
	s.a.moves, s.a.drain[m.left] = true, true
	r.publish()
	ms := r.members()
	if len(ms) != 3 {
		t.Fatalf("no move: members %v", ms)
	}
	m.stays = []int{c.node(ms[2].Disk), c.node(ms[0].Disk)}
	c.untilActive()
	c.settle()
	if _, e := c.table.entry(pg0); !slices.ContainsFunc(c.recovered, func(f PGReport) bool { return f.PG == pg0 && f.Interval == e.Interval }) {
		t.Fatalf("interval %d not reported recovered: %+v", e.Interval, c.recovered)
	}
	write(0x22)
	return m
}

// restart crashes nodes, flips a bit of the record of each one's newest version of the chunk if rot, in its header if header,
// and starts them, each serving, and so having asked for a new interval, before the next table.
func (m *rottedMove) restart(t *testing.T, nodes []int, rot, header bool) {
	for _, n := range nodes {
		e, _ := m.c.reps[n].Store().Index().Lookup(testPool, m.ch, 0)
		lba := e.LBA
		if header {
			lba = e.Header
		}
		m.c.s.Crash(uint32(n), func(int, int, core.LBA) bool { return false })
		if rot {
			disklogtest.RotHeader(m.c.s.Node(uint32(n)).Disk(0), lba, 60, 1)
		}
		m.c.s.Restart(uint32(n))
	}
	for _, n := range nodes {
		for i := 0; !m.c.s.Node(uint32(n)).Up() || !m.c.reps[n].Store().Serving(); i++ {
			if i > 1_000_000 || !m.c.step() {
				t.Fatalf("node %d never replayed", n)
			}
		}
	}
}

// moved reports whether the table removed the leaving member.
func (m *rottedMove) moved() bool {
	return !slices.ContainsFunc(m.members(), func(x Member) bool { return x.Disk == m.left })
}

// ends publishes a table a second until the move ends, for a minute, and checks that no removal lowered the copies and
// what the move leaves (whole).
func (m *rottedMove) ends(t *testing.T) {
	t.Helper()
	for i := 0; !m.moved(); i++ {
		if i == 60 {
			t.Fatalf("the move never ended: members %v", m.members())
		}
		m.publish()
		m.c.runFor(1_000_000)
	}
	if err := m.errs[invRemoval]; err != nil {
		t.Error(err)
	}
	m.whole(t)
}

// whole checks, some seconds after the move, that the members that stay hold the write whole and that it reads back.
func (m *rottedMove) whole(t *testing.T) {
	t.Helper()
	for range 5 {
		m.publish()
		m.c.runFor(1_000_000)
	}
	for _, n := range m.stays {
		if x := m.c.listed(n, m.ch); x.Whole < m.v || x.ListedIn != 0 {
			t.Errorf("node %d holds %+v after the move, not acknowledged %#x whole", n, x, m.v)
		}
	}
	if got := m.c.readNow(pg0, m.ch, 0, core.BlockSize); !bytes.Equal(got, bytes.Repeat([]byte{m.want}, core.BlockSize)) {
		t.Errorf("the write reads back %#x, not %#x", got[0], m.want)
	}
}

// Regression (#343, seeds 12100239, 300242 and 301288 of TestRotAmongFaultsIsRepairedOrTrulyLost): a rep2 PG moves a
// member to a third disk and its primary reports the interval recovered. Before a table takes the report, the last record
// of a member that stays, or of both, goes bad while its node restarts, so the member no longer holds an acknowledged
// write, and asks for a new interval. The leaving member goes only once every member that stays holds the write again.
func TestAMoveEndsOnlyOnceRotFoundByARestartIsRepaired(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		header bool
		bad    int
	}{
		{"the new member's last block", false, 1},
		{"the new member's last header", true, 1},
		{"every staying member's last block", false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newRottedMove(t)
			m.restart(t, m.stays[:tc.bad], true, tc.header)
			for _, n := range m.stays[:tc.bad] {
				if m.c.holdsAcked(n, PoolChunk{testPool, m.ch}, m.v) {
					t.Fatalf("node %d still holds %#x: %+v", n, m.v, m.c.listed(n, m.ch))
				}
			}
			m.ends(t)
		})
	}
}

// A removal committed before the leader hears the restarted member's ask leaves the copies that rot right after any removal
// would, and loses no acknowledged write: the member is refilled from the other one or, both bad, from the disk that left.
func TestARemovalBeforeTheAskIsHeardLosesNoWrite(t *testing.T) {
	t.Parallel()
	for bad := 1; bad <= 2; bad++ {
		m := newRottedMove(t)
		m.restart(t, m.stays[:bad], true, false)
		m.a.unheard(m.c)
		m.publish()
		if !m.moved() {
			t.Fatalf("%d bad: no removal: members %v", bad, m.members())
		}
		m.whole(t)
	}
}

// A leader that takes a recovered report of an interval a restarted member asked to end removes the leaving member
// while that member lacks the acknowledged write.
func TestRemovingPastAnAskLowersTheCopiesOfAWrite(t *testing.T) {
	t.Parallel()
	m := newRottedMove(t)
	m.a.plant.removePastAsk = true
	m.restart(t, m.stays[:1], true, false)
	m.publish()
	if !m.moved() || m.errs[invRemoval] == nil {
		t.Fatalf("the plant broke nothing: members %v, %v", m.members(), m.errs[invRemoval])
	}
}

// A member that restarts again before each table takes its interval's report holds the move off, and no longer: the
// move ends once the restarts do.
func TestAMoveEndsOnceItsMembersStopRestarting(t *testing.T) {
	t.Parallel()
	m := newRottedMove(t)
	for i := range 5 {
		m.restart(t, m.stays[:1], false, false)
		m.publish()
		if m.moved() {
			t.Fatalf("restart %d: removed on a report from before it", i)
		}
		m.c.untilActive()
		m.c.settle()
	}
	m.ends(t)
}
