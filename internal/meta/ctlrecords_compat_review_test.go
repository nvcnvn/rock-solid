package meta

import (
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// TestCtlVoterRecordsRoundTripAnOlderRelease: this release writes five versions at index 1; an
// older release then appends its next version at LastIndex+1 with term 1, as its writeRecords did;
// this release loads that version, and its next write replaces both entries, across restarts.
func TestCtlVoterRecordsRoundTripAnOlderRelease(t *testing.T) {
	r := compactingRun(t, 0)
	h := r.hs[0]
	for n := range uint64(5) {
		r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
			p := h.recs.peer(100)
			p.log, p.heard, p.ver = 10+n, true, 0
			h.fail(h.writeRecords(ctx), out)
		})
		r.run(StepInterval)
	}
	r.restart(0)
	h = r.hs[0]
	if p := h.recs.peers; len(p) != 1 || p[0].log != 14 || h.recs.durable != 5 {
		t.Fatalf("loaded %+v at %d", p, h.recs.durable)
	}
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		rs := &h.recs
		last, _ := rs.st.LastIndex()
		data := append(le.AppendUint64(le.AppendUint32(nil, 100), 30), recordHeard)
		data = append(le.AppendUint64(le.AppendUint32(data, 101), 31), recordHeard)
		rs.ent[0] = raftpb.Entry{Index: last + 1, Term: 1, Data: data}
		rs.st.Append(rs.ent[:])
		rs.round = raftshard.Round{Entries: rs.ent[:], HardState: raftpb.HardState{Term: 1}}
		h.fail(h.disk.Write(ctx, recordsOwner, last+1, &rs.round, &h.lout), out)
	})
	r.run(StepInterval)
	r.restart(0)
	h = r.hs[0]
	if p := h.recs.peers; len(p) != 2 || p[0].log != 30 || p[1].log != 31 || h.recs.durable < 5 {
		t.Fatalf("the older release's version loads as %+v at %d", p, h.recs.durable)
	}
	r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
		h.recs.peer(101).log, h.recs.peer(101).ver = 40, 0
		h.fail(h.writeRecords(ctx), out)
	})
	r.run(StepInterval)
	r.restart(0)
	st := r.hs[0].recs.st
	if last, _ := st.LastIndex(); last != 1 {
		t.Fatalf("the records owner holds %d entries after this release wrote again", last)
	}
	if p := r.hs[0].recs.peers; len(p) != 2 || p[1].log != 40 {
		t.Fatalf("loaded %+v", p)
	}
}

// TestCtlVoterRecordsSurviveACrashMidWrite: a records write is cut after each of its disk
// actions, with or without unflushed writes landing; a restart loads the old set or the new one.
func TestCtlVoterRecordsSurviveACrashMidWrite(t *testing.T) {
	for _, keep := range []bool{false, true} {
		for k := 0; ; k++ {
			r := compactingRun(t, 0)
			h := r.hs[0]
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
				p := h.recs.peer(100)
				p.log, p.heard, p.ver = 9, true, 0
				h.fail(h.writeRecords(ctx), out)
			})
			r.run(StepInterval)
			r.do(0, func(ctx *core.Context, out *CtlHostOutput) {
				p := h.recs.peer(101)
				p.log, p.heard, p.ver = 9, true, 0
				h.fail(h.writeRecords(ctx), out)
				h.after(ctx, out)
			})
			n := 0
			for ; n < k && len(r.work) > 0; n++ {
				w := r.work[0]
				r.work = r.work[1:]
				if w.a.Kind == core.ActNetSend {
					continue
				}
				ev := r.disks[w.at].Execute(r.pool, &w.a)
				r.do(w.at, func(ctx *core.Context, out *CtlHostOutput) { r.onEvent(w.at, ctx, &ev, out) })
			}
			finished := len(r.work) == 0
			r.keep = keep
			r.restart(0)
			r.run(StepInterval)
			if p := r.hs[0].recs.peers; len(p) != 1 && len(p) != 2 || p[0].node != 100 {
				t.Fatalf("keep %v, crash after %d actions: loaded %+v", keep, k, p)
			}
			if finished && k < 2 {
				t.Fatalf("keep %v: the records write left %d disk actions", keep, k)
			}
			if finished {
				t.Logf("keep %v: crashed after each of %d actions", keep, k)
			}
			if finished {
				break
			}
		}
	}
}
