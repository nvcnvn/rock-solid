package meta

import (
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
	for restart := range 2 {
		r.restart(f)
		var corrupt *disklog.CorruptError
		if err := r.hs[f].Err(); !errors.As(err, &corrupt) || corrupt.LSN != lsns[last] {
			t.Fatalf("restart %d: f's vote round (LSN %d) is lost and the host stopped on %v", restart, lsns[last], err)
		}
	}
}
