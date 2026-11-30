package disklog_test

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	ownerIndexA  = 1
	ownerIndexB  = 2
	ownerReplica = 3
)

type fact struct {
	lsn   uint64
	entry disklog.Entry
}

// facts is each owner's entries in LSN order.
type facts map[uint32][]fact

// Apply gives each owner its entries of a Durable or Replayed record.
func (f facts) Apply(ev disklog.Event) { appendFacts(f, ev, nil) }

// Clone copies every owner's entries.
func (f facts) Clone() facts {
	c := facts{}
	for o, fs := range f {
		c[o] = slices.Clone(fs)
	}
	return c
}

// owners stands in for two chunk indexes and a shard replica sharing one log: index A owns
// the writes of pool 1, index B those of pool 2, and the replica its Raft entries. A run
// holds the number of facts its owner had applied.
type owners struct {
	h      *harness
	seed   uint64
	live   facts
	refs   map[disklog.Ticket]disklog.BlobRef
	oracle *sim.Oracle[disklog.Event, facts]
}

func newOwners(h *harness) *owners {
	o := &owners{h: h, live: facts{}, refs: map[disklog.Ticket]disklog.BlobRef{}}
	o.oracle = sim.NewOracle[disklog.Event](h.log.DurableLSN(), facts{})
	h.feedOracle(o.oracle)
	h.onEvent = func(ev disklog.Event) {
		if ev.Kind != disklog.Durable {
			return
		}
		appendFacts(o.live, ev, nil)
		for i, t := range ev.Tickets {
			o.refs[t] = disklog.BlobRef{Segment: ev.Segment, Block: ev.Block, LSN: ev.LSN, Entry: uint16(i)}
		}
	}
	return o
}

func ownerOf(e disklog.Entry) (uint32, bool) {
	switch {
	case e.Kind == disklog.EntryWrite:
		return uint32(e.Pool), true
	case e.Kind == disklog.EntryBlob && e.BlobKind == disklog.BlobRaftEntries:
		return e.Owner, true
	}
	return 0, false
}

// appendFacts gives each owner the entries of a record past its replay LSN.
func appendFacts(f facts, ev disklog.Event, replayLSN map[uint32]uint64) {
	for _, e := range ev.Entries {
		if o, ok := ownerOf(e); ok && ev.LSN > replayLSN[o] {
			f[o] = append(f[o], fact{ev.LSN, e})
		}
	}
}

func (o *owners) item(owner uint32) disklog.Item {
	o.seed++
	if owner == ownerReplica {
		return o.h.blob(disklog.BlobRaftEntries, owner, 200, o.seed)
	}
	it := o.h.chunkWrite(uint32(o.seed), 0, 1, o.seed)
	it.Entry.Pool = core.PoolID(owner)
	return it
}

func (o *owners) put(owners ...uint32) {
	for _, owner := range owners {
		o.h.submit(disklog.Hot, o.item(owner))
	}
	o.h.run()
}

// checkpoint writes a manifest of indexes with a new run from each owner that flushed, and
// returns where each new run sits.
func (o *owners) checkpoint(indexes []disklog.CheckpointIndex, flushed ...uint32) map[uint32]disklog.BlobRef {
	h := o.h
	h.t.Helper()
	if err := h.log.BeginCheckpoint(indexes); err != nil {
		h.t.Fatal(err)
	}
	tickets := map[uint32]disklog.Ticket{}
	for _, owner := range flushed {
		buf := h.alloc(8)
		binary.LittleEndian.PutUint64(h.pool.Bytes(buf), uint64(len(o.live[owner])))
		t, err := h.log.CheckpointPiece(&h.ctx, owner, buf, 8, true, &h.out)
		if err != nil {
			h.t.Fatal(err)
		}
		h.tickets.track(t, disklog.BlobEntry(disklog.BlobRun, owner, 8))
		h.absorb()
		tickets[owner] = t
	}
	if err := h.log.EndCheckpoint(&h.ctx, &h.out); err != nil {
		h.t.Fatal(err)
	}
	h.absorb()
	h.run()
	if len(h.eventsOf(disklog.CheckpointDone)) == 0 {
		h.t.Fatalf("checkpoint did not complete: %+v", h.events)
	}
	h.events = nil
	runs := map[uint32]disklog.BlobRef{}
	for owner, t := range tickets {
		runs[owner] = o.refs[t]
	}
	return runs
}

// recover runs an open recovery in which each owner loads its newest run and takes the
// records past its own replay LSN, and resumes the log.
func (o *owners) recover() (uint64, facts) {
	h := o.h
	h.t.Helper()
	h.resetIO()
	got := facts{}
	replayLSN := map[uint32]uint64{}
	reading := map[disklog.BlobRef]uint32{}
	var durable uint64
	replay := func() {
		if err := h.rec.Replay(&h.ctx, &h.out); err != nil {
			h.t.Fatalf("replay: %v", err)
		}
		h.absorb()
	}
	saved := h.onEvent
	h.onEvent = func(ev disklog.Event) {
		switch ev.Kind {
		case disklog.ManifestLoaded:
			m, _ := h.rec.Manifest()
			for _, ix := range m.Indexes {
				replayLSN[ix.Owner] = ix.ReplayLSN
				if len(ix.Runs) > 0 {
					reading[ix.Runs[len(ix.Runs)-1]] = ix.Owner
				}
			}
			if len(reading) == 0 {
				replay()
				return
			}
			for _, ix := range m.Indexes {
				if len(ix.Runs) > 0 {
					if err := h.rec.ReadBlob(&h.ctx, ix.Runs[len(ix.Runs)-1], &h.out); err != nil {
						h.t.Fatalf("read run: %v", err)
					}
				}
			}
			h.absorb()
		case disklog.BlobRead:
			owner := reading[ev.Ref]
			delete(reading, ev.Ref)
			got[owner] = slices.Clone(o.live[owner][:binary.LittleEndian.Uint64(ev.Data)])
			if len(reading) == 0 {
				replay()
			}
		case disklog.Replayed:
			appendFacts(got, ev, replayLSN)
		case disklog.Recovered:
			durable = ev.LSN
		case disklog.RecoveryFailed:
			h.t.Fatalf("recovery: %v", ev.Err)
		}
	}
	rec, err := disklog.Recover(&h.ctx, h.cfg, h.disk.Blocks(), disklog.ModeOpen, firstIO, &h.out)
	if err != nil {
		h.t.Fatalf("recover: %v", err)
	}
	h.rec = rec
	h.absorb()
	h.run()
	h.onEvent = saved
	h.settle(durable)
	if h.log, err = h.rec.Log(&h.ctx); err != nil {
		h.t.Fatalf("resume: %v", err)
	}
	h.rec = nil
	h.own = h.pool.Live()
	h.trace = nil
	return durable, got
}

func TestOneCheckpointOverTwoIndexesAndAShardReplica(t *testing.T) {
	for _, landed := range []bool{false, true} {
		h := formatted(t, gib, testConfig(0))
		o := newOwners(h)
		all := []uint32{ownerIndexA, ownerIndexB, ownerReplica}
		for range 3 {
			o.put(all...)
		}
		first := h.log.DurableLSN()
		runs := o.checkpoint([]disklog.CheckpointIndex{
			{Owner: ownerIndexA, ReplayLSN: first},
			{Owner: ownerIndexB, ReplayLSN: first},
			{Owner: ownerReplica, ReplayLSN: first},
		}, all...)

		for range 3 {
			o.put(ownerIndexA, ownerReplica)
		}
		oldestA := o.live[ownerIndexA][slices.IndexFunc(o.live[ownerIndexA], func(f fact) bool { return f.lsn > first })].lsn
		second := h.log.DurableLSN()
		o.checkpoint([]disklog.CheckpointIndex{
			{Owner: ownerIndexA, ReplayLSN: first, Runs: []disklog.BlobRef{runs[ownerIndexA]}},
			{Owner: ownerIndexB, ReplayLSN: second, Runs: []disklog.BlobRef{runs[ownerIndexB]}},
			{Owner: ownerReplica, ReplayLSN: second, Runs: []disklog.BlobRef{runs[ownerReplica]}},
		}, ownerReplica)
		m := h.readManifestAt(h.log.Manifest())
		if m.BaseLSN != second || len(m.Indexes) != 3 {
			t.Fatalf("manifest %+v", m)
		}
		for _, ix := range m.Indexes {
			switch ix.Owner {
			case ownerIndexA:
				if ix.ReplayLSN >= oldestA || len(ix.Runs) != 1 {
					t.Fatalf("index A, whose flush failed, replays after LSN %d with runs %+v; its oldest unflushed write is LSN %d", ix.ReplayLSN, ix.Runs, oldestA)
				}
			case ownerIndexB:
				if ix.ReplayLSN != second || len(ix.Runs) != 1 {
					t.Fatalf("index B, with no new writes, replays after LSN %d with runs %+v", ix.ReplayLSN, ix.Runs)
				}
			case ownerReplica:
				if ix.ReplayLSN != second || len(ix.Runs) != 2 {
					t.Fatalf("replica replays after LSN %d with runs %+v", ix.ReplayLSN, ix.Runs)
				}
			}
		}

		o.put(all...)
		h.submit(disklog.Hot, o.item(ownerIndexA))
		inFlight := []disklog.Item{o.item(ownerIndexB), o.item(ownerReplica), o.item(ownerIndexA)}
		for _, it := range inFlight {
			h.submit(disklog.Hot, it)
		}
		h.round()
		h.step(0)
		acked := h.log.DurableLSN()
		h.disk.Crash(func(int, core.LBA) bool { return landed })
		durable, got := o.recover()
		wantLSN := acked
		if landed {
			wantLSN++
		}
		if durable != wantLSN {
			t.Fatalf("landed %v: recovered LSN %d, acknowledged %d", landed, durable, acked)
		}
		want, err := o.oracle.Recovered(durable)
		if err != nil {
			t.Fatalf("landed %v: %v", landed, err)
		}
		for _, owner := range all {
			if !slices.Equal(got[owner], want[owner]) {
				t.Fatalf("landed %v: owner %d recovered %d facts to LSN %d, want %d", landed, owner, len(got[owner]), durable, len(want[owner]))
			}
		}
	}
}
