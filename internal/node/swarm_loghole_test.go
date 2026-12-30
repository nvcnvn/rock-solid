package node

import (
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Two processes of one mount append to the log in turn under its lock. The daemon buffers the first's record, passes the
// lock on as the first closes the file, takes the second's record behind it, and is killed before it answers either call. The
// next daemon tells the first's close that its write is lost and stores the second's record where it was placed. So the
// log has a hole that its writer knows of, both mounts read the record behind it, and the run takes that log as right.
func TestARecordLostWithItsDaemonLeavesAHoleItsWriterIsToldOf(t *testing.T) {
	w := handOnRun(t, swarmDraw{writeBack: swarmWriteBack})
	m := w.mounts[1]
	first, second, far := m.procs[0], m.procs[1], w.mounts[0].procs[0]
	taken := func(p *swarmProc) sim.Op {
		t.Helper()
		if !w.until(callsWithin, func() bool { return !p.p.Busy() }) {
			t.Fatal("a call never returned")
		}
		ops := w.hist.Ops()
		i := len(ops) - 1
		for ops[i].Client != p.client {
			i--
		}
		if !p.took(i) {
			t.Fatal(w.err)
		}
		return ops[i]
	}
	do := func(p *swarmProc, call func(p *sim.Process)) sim.Op {
		t.Helper()
		call(p.p)
		p.m.drain()
		return taken(p)
	}
	open := func(p *sim.Process) { p.Open(swarmLogName, flagsAppend) }
	lock := func(p *sim.Process) { p.Lock(true) }
	appends := func(p *swarmProc) func(*sim.Process) {
		return func(q *sim.Process) {
			p.log.id = w.log.append(p)
			q.Append(recordBytes(p.log.id))
		}
	}
	letGo := func(p *swarmProc) {
		p.log.letGo = true
		if w.log.holder == p {
			w.log.holder = nil
		}
		p.p.Close()
		p.m.drain()
	}
	reads := func(p *swarmProc) []uint64 {
		t.Helper()
		do(p, open)
		do(p, lock)
		p.readLog()
		p.m.drain()
		if op := taken(p); op.Output[0] != 0 {
			t.Fatalf("a read of the log fails with errno %d", op.Output[0])
		}
		var ids []uint64
		for b := range slices.Chunk(p.p.Data, swarmRec) {
			ids = append(ids, binary.LittleEndian.Uint64(b))
		}
		letGo(p)
		taken(p)
		return ids
	}
	for _, p := range []*swarmProc{first, second, far} {
		p.job = jobLog
	}

	do(first, open)
	do(second, open)
	do(first, lock)
	do(first, appends(first))
	// The heartbeat after a write brings the room to buffer the next.
	if !w.until(setupWithin, func() bool { grant, _, _ := m.sr.nl.N.Grants().Granted(runPool); return grant > 0 }) {
		t.Fatal("the mount got no room to buffer")
	}
	kept := first.log.id
	letGo(first)
	taken(first)

	do(first, open)
	do(first, lock)
	do(first, appends(first))
	letGo(first)
	do(second, lock)
	if !first.p.Busy() {
		t.Fatal("the close returned before the lock was passed on")
	}
	appends(second)(second.p)
	m.drain()
	behind := second.log.id
	w.killOnce(t, m, second.p, 1_000_000, func() bool { return len(m.st.appends) > 0 })
	if op := taken(first); op.Output[0] != uint64(fsclient.EIO) {
		t.Fatalf("the close of a handle whose write died with its daemon answers errno %d, want EIO", op.Output[0])
	}
	if op := taken(second); op.Output[0] != 0 {
		t.Fatalf("the append sent again to the next daemon fails with errno %d", op.Output[0])
	}
	if op := do(second, (*sim.Process).Fsync); op.Output[0] != uint64(fsclient.EIO) {
		t.Fatalf("the first fsync after the loss answers errno %d, want EIO", op.Output[0])
	}
	letGo(second)
	taken(second)

	for _, p := range []*swarmProc{first, far, first} {
		if ids := reads(p); !slices.Equal(ids, []uint64{kept, 0, behind}) {
			t.Fatalf("mount %d reads the records %#x, want %#x, a hole and %#x", p.m.k, ids, kept, behind)
		}
	}
	if w.log.holes != 1 {
		t.Errorf("the run counts %d holes in the log, want 1", w.log.holes)
	}
}

// Zeros in the log are a hole only where a record stood whose writer was told it is lost, and only before a later record.
func TestZerosInTheLogOfARecordNotLostFailTheRun(t *testing.T) {
	const kept, gone, behind = 1 << 16, 2 << 16, 3 << 16
	near, far := &swarmProc{m: &swarmMount{k: 0}}, &swarmProc{m: &swarmMount{k: 1}, fh: 7}
	for name, c := range map[string]struct {
		certain, failed bool
		// died has the daemon die with the record, and says its writer's fsync or close succeeded.
		died, says bool
		reader     int
		own        uint64
		found      []uint64
		err        string
	}{
		"lost, a hole":                        {failed: true, reader: 0, found: []uint64{kept, 0, behind}},
		"lost, a hole, read beside its mount": {failed: true, reader: 1, found: []uint64{kept, 0, behind}},
		"lost, none":                          {failed: true, reader: 0, found: []uint64{kept, behind}},
		"lost, yet there":                     {failed: true, reader: 0, found: []uint64{kept, gone, behind}},
		"let go of":                           {certain: true, reader: 0, found: []uint64{kept, 0, behind}, err: "is missing"},
		"its daemon died, no word yet":        {died: true, reader: 0, found: []uint64{kept, 0, behind}},
		"its daemon died, its close succeeds": {died: true, says: true, reader: 0, found: []uint64{kept, 0, behind}, err: "out of place"},
		"nobody told":                         {reader: 0, found: []uint64{kept, 0, behind}, err: "out of place"},
		"the reader's own":                    {failed: true, reader: 0, own: gone, found: []uint64{kept, 0, behind}, err: "is missing"},
		"nothing behind it":                   {failed: true, reader: 0, found: []uint64{kept, 0}, err: "ends in zeros"},
		"two holes for one":                   {failed: true, reader: 0, found: []uint64{kept, 0, 0, behind}, err: "out of place"},
	} {
		t.Run(name, func(t *testing.T) {
			lg := swarmLog{pend: []logRec{{id: kept, certain: true, lockedChange: lockedChange{by: near}}, {id: gone, certain: c.certain, lockedChange: lockedChange{by: far, failed: c.failed}}, {id: behind, lockedChange: lockedChange{by: far}}}}
			far.m.lost = map[uint64]bool{7: c.died}
			lg.pend[1].fh = 7
			if c.says {
				lg.heard(far, sim.FileClose, true)
			}
			var data []byte
			for _, id := range c.found {
				if id == 0 {
					data = append(data, make([]byte, swarmRec)...)
				} else {
					data = append(data, recordBytes(id)...)
				}
			}
			err := lg.read(0, data, c.own, c.reader)
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Fatalf("the read of %#x gives %v, want %q", c.found, err, c.err)
			}
			if c.err != "" {
				return
			}
			if err := lg.read(0, data, 0, 0); err != nil {
				t.Fatalf("the same read again: %v", err)
			}
			if slices.Contains(c.found, 0) {
				copy(data[swarmRec:], recordBytes(gone))
				if err := lg.read(0, data, 0, 0); err == nil {
					t.Fatal("a record comes back where every reader found a hole")
				}
			}
		})
	}
}
