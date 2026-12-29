package meta

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// ctlRoundHeaders is the LBA and LSN of each durable record header on disk d holding a round of
// the group's replica, in LSN order, and the highest LSN of any record.
func ctlRoundHeaders(d *sim.Disk, geo disklog.Geometry) (lbas []core.LBA, lsns []uint64, top uint64) {
	for lba := core.LBA(0); uint64(lba) < geo.DiskBlocks(); lba++ {
		b := d.Durable(lba)
		if b == nil || string(b[:4]) != "RSRC" {
			continue
		}
		at := disklog.Place{Offset: binary.LittleEndian.Uint32(b[12:]), LogID: binary.LittleEndian.Uint64(b[16:]), Seq: binary.LittleEndian.Uint64(b[24:])}
		img := d.Read(lba, 16)
		left := uint32(geo.SegmentBlocks) - uint32(uint64(lba)%uint64(geo.SegmentBlocks))
		h, err := disklog.DecodeHeader(img, at, left, nil)
		if err != nil {
			continue
		}
		top = max(top, h.Record.LSN)
		for _, e := range h.Entries {
			if e.IsRaft() && e.Owner == ctlOwner {
				i := 0
				for i < len(lsns) && lsns[i] < h.Record.LSN {
					i++
				}
				lbas = append(lbas[:i], append([]core.LBA{lba}, lbas[i:]...)...)
				lsns = append(lsns[:i], append([]uint64{h.Record.LSN}, lsns[i:]...)...)
				break
			}
		}
	}
	return lbas, lsns, top
}

// A control-plane voter grants its vote in term T (a round holding only its hard state), then
// records a peer it hears for the first time (a records round, logged after it). The vote round's
// header rots: replay finds the records round past it, so disklog reports the round lost, though
// the rounds left leave no gap. The host stops as on a corrupt log, at every restart, rather than
// come back able to vote again in T.
func TestACtlVoterPastALostRecordStopsAtEveryRestart(t *testing.T) {
	r := newHostGroup(t, 3)
	f, c, o := 0, 1, 2
	r.paused[f], r.paused[o] = true, true
	var voted, heardO bool
	var term uint64
	r.pass = func(w *hostWork) bool {
		m, ok := r.raftOf(w)
		switch {
		case w.from == f && w.at == c && ok && m.Type == raftpb.MsgVoteResp && !m.Reject:
			voted, term = true, m.Term
			return true
		case w.from == o && w.at == f && voted && !heardO:
			heardO = true
			return true
		case voted:
			return false
		}
		return w.from != o && w.at != o
	}
	for range 2000 {
		if voted {
			break
		}
		r.run(raftshard.TickInterval)
	}
	if !voted {
		t.Fatal("f never voted for c")
	}
	r.paused[o] = false
	for range 2000 {
		if heardO {
			break
		}
		r.run(raftshard.TickInterval)
	}
	r.drain()
	if !heardO {
		t.Fatal("o's frame never reached f")
	}
	if cr := r.hs[c].Shard().Raft(); cr.Leader() != uint64(c)+1 || cr.Term() != term {
		t.Fatalf("c does not lead term %d: leader %d, term %d", term, cr.Leader(), cr.Term())
	}
	if st := r.hs[f].Shard().Raft().Status(); st.Vote != uint64(c)+1 || st.Term != term {
		t.Fatalf("f's hard state %+v, voted for %d in term %d", st.HardState, c+1, term)
	}
	lbas, lsns, top := ctlRoundHeaders(r.disks[f], r.geo)
	last := len(lbas) - 1
	t.Logf("f's round LSNs %v, newest record %d, vote in term %d", lsns, top, term)
	if top <= lsns[last] {
		t.Fatalf("no record after f's newest round (LSN %d)", lsns[last])
	}
	disklogtest.RotHeader(r.disks[f], lbas[last], 60, 1)
	r.failing = true
	r.pass = func(w *hostWork) bool { return false }
	before := r.disks[f].Read(0, r.disks[f].Blocks())
	for restart := range 2 {
		r.restart(f)
		var corrupt *disklog.CorruptError
		if err := r.hs[f].Err(); !errors.As(err, &corrupt) || corrupt.LSN != lsns[last] {
			t.Fatalf("restart %d: f's vote round (LSN %d) is lost and the host stopped on %v", restart, lsns[last], err)
		}
		if !bytes.Equal(r.disks[f].Read(0, r.disks[f].Blocks()), before) {
			t.Fatalf("restart %d: a voter that refused its log wrote to its disk", restart)
		}
	}
}

// A voter whose log holds a record header no read gets past reads it again after a while: it opens whole if the block then
// reads well, and stops if it never does.
func TestAVoterReadsAnUnreadableHeaderAgain(t *testing.T) {
	for _, heals := range []bool{true, false} {
		r := newHostRun(t)
		r.lead()
		r.run(20 * raftshard.TickInterval)
		lbas, lsns, top := ctlRoundHeaders(r.disks[0], r.geo)
		at, bad := lbas[len(lbas)/2], true
		if lsns[len(lsns)/2] >= top {
			t.Fatalf("no record after LSN %d", top)
		}
		r.disks[0].Inject(sim.Fault{Effect: sim.FailIO, When: func(op sim.DiskOp, _ *core.Rand) bool {
			return bad && op.Kind == core.ActDiskRead && op.LBA <= at && at < op.LBA+core.LBA(op.Blocks)
		}})
		r.failing = true
		r.restart(0)
		if r.h.Shard() != nil || r.h.Err() != nil {
			t.Fatalf("heals %v: the host did not wait to read the block again: %v", heals, r.h.Err())
		}
		bad = !heals
		for range 4 {
			r.now += 700 * 1000
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
				r.onEvent(0, ctx, &core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer}, out)
			})
			r.drain()
		}
		if err := r.h.Err(); heals && (err != nil || r.h.Shard() == nil) || !heals && err == nil {
			t.Errorf("heals %v: the host serves %v, stopped on %v", heals, r.h.Shard() != nil, err)
		}
	}
}

// Every record of a segment lies behind the replay point of a voter's checkpoints. The segment's header and one record's rot. None is lost, and the voter, which reads none of them, opens with its whole state at every restart.
func TestAVoterOpensPastABadSegmentBehindItsCheckpoint(t *testing.T) {
	r := compactingRun(t, 0)
	token, tried := uint64(0), 0
	add := func() {
		token++
		if a := r.ask(0, token, addOne()); a == nil || a.Err != nil {
			t.Fatalf("Txn %d is not answered: %v", token, a)
		}
	}
	for range 60 {
		for add(); r.h.cp.running; add() {
		}
		lbas, lsns, _ := ctlRoundHeaders(r.disks[0], r.geo)
		newest, some := map[core.LBA]uint64{}, map[core.LBA]core.LBA{}
		for i, l := range lbas {
			seg := l / core.LBA(r.geo.SegmentBlocks)
			newest[seg], some[seg] = max(newest[seg], lsns[i]), l
		}
		for seg := range core.LBA(r.geo.SegmentCount) {
			if newest[seg] == 0 || newest[seg] > r.h.Log().ReplayFloor() {
				continue
			}
			tried++
			for _, l := range []core.LBA{seg * core.LBA(r.geo.SegmentBlocks), some[seg]} {
				for _, off := range []int{70, 1500, 3000, core.BlockSize - 440} {
					r.disks[0].FlipBit(l, off, 0x5a)
				}
			}
			want := r.count()
			r.restart(0)
			if r.h.Err() != nil {
				t.Fatalf("segment %d, newest LSN %d, floor %d: %v", seg, newest[seg], r.h.Log().ReplayFloor(), r.h.Err())
			}
			r.lead()
			if got := r.count(); got != want {
				t.Fatalf("segment %d: counter %d, want %d", seg, got, want)
			}
			break
		}
	}
	if tried == 0 {
		t.Fatal("no segment lay behind the replay point")
	}
	t.Logf("%d segments tried", tried)
}

// A voter's log holds, behind its newest record, a whole one that knows less to be durable than that one, as a round does that an earlier start did not
// see. The voter may have acknowledged it, so it stops at every restart, as past a lost record, and names it. One with no round in it is a start's own.
func TestAVoterThatFindsARoundAStartDidNotSeeStopsAtEveryRestart(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	r.run(20 * raftshard.TickInterval)
	lbas, lsns, _ := ctlRoundHeaders(r.disks[0], r.geo)
	last := len(lbas) - 1
	header := func(at core.LBA) (disklog.RecordHeader, []byte) {
		img := r.disks[0].Read(at, 16)
		off := binary.LittleEndian.Uint32(img[12:])
		h, err := disklog.DecodeHeader(img, disklog.Place{Offset: off, LogID: binary.LittleEndian.Uint64(img[16:]), Seq: binary.LittleEndian.Uint64(img[24:])}, uint32(r.geo.SegmentBlocks)-off, nil)
		if err != nil {
			t.Fatal(err)
		}
		return h, img[:h.Layout.Blocks()*core.BlockSize]
	}
	newest, _ := header(lbas[last])
	_, old := header(lbas[last-1])
	at := lbas[last] + core.LBA(newest.Layout.Blocks())
	if at/core.LBA(r.geo.SegmentBlocks) != lbas[last-1]/core.LBA(r.geo.SegmentBlocks) {
		t.Fatalf("the two newest rounds lie at %d and %d, in two segments", lbas[last-1], lbas[last])
	}
	binary.LittleEndian.PutUint32(old[12:], newest.Record.Place.Offset+uint32(newest.Layout.Blocks()))
	disklogtest.Seal(old[:int(binary.LittleEndian.Uint16(old[6:]))*core.BlockSize])
	r.disks[0].Put(at, old)
	r.failing = true
	for restart := range 2 {
		r.restart(0)
		var corrupt *disklog.CorruptError
		if err := r.h.Err(); !errors.As(err, &corrupt) || corrupt.LSN != lsns[last-1] {
			t.Fatalf("restart %d: the host stopped on %v, want the round of LSN %d lost", restart, err, lsns[last-1])
		}
	}
}
