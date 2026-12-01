package fsclient

import (
	"bytes"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// dump appends the run's state, node by node: what the scheduler holds for the node, then a line
// for each meta replica and device on it and the whole state of each daemon on it, with its
// mount's and its kernel's.
func (r *fsRun) dump(b []byte) []byte {
	b = strconv.AppendUint(append(b, "step "...), r.s.Steps(), 10)
	b = strconv.AppendUint(append(b, " time "...), uint64(r.s.Time()), 10)
	b = append(b, '\n')
	for id := range uint32(firstClient + 1) {
		b = r.s.Node(id).Dump(b, appendMsg)
		for _, m := range r.reps {
			if m.i == int(id) && m.s != nil {
				idx, _ := m.s.Applied()
				b = strconv.AppendInt(append(b, "  meta replica "...), int64(m.i), 10)
				b = strconv.AppendUint(append(b, " term "...), m.s.Raft().Term(), 10)
				b = strconv.AppendUint(append(b, " leader "...), m.s.Raft().Leader(), 10)
				b = strconv.AppendUint(append(b, " applied "...), idx, 10)
				b = strconv.AppendUint(append(b, " sessions "...), m.sess, 10)
				b = append(b, '\n')
			}
		}
		for _, dv := range r.devs {
			if devAt(dv.i).Node == id {
				b = strconv.AppendInt(append(b, "  device "...), int64(dv.i), 10)
				b = appendFlag(b, " opened", dv.opened)
				b = strconv.AppendUint(append(b, " table "...), dv.table, 10)
				b = append(b, '\n')
			}
		}
		for _, d := range r.ds {
			if d != nil && d.n.ID() == id {
				b = d.dump(b)
			}
		}
	}
	return b
}

func (d *daemon) dump(b []byte) []byte {
	b = strconv.AppendInt(append(b, "  daemon "...), int64(d.k), 10)
	b = appendFlag(b, " ready", d.ready)
	b = strconv.AppendUint(append(b, " session "...), d.session, 10)
	b = strconv.AppendUint(append(b, " live "...), d.live, 10)
	b = strconv.AppendUint(append(b, " inc "...), d.inc, 10)
	b = strconv.AppendUint(append(b, " lease-end "...), uint64(d.leaseEnd), 10)
	b = strconv.AppendUint(append(b, " state-session "...), d.stSession, 10)
	b = append(b, '\n')
	for _, pr := range d.procs {
		b = strconv.AppendUint(append(b, "  process "...), uint64(pr.client), 10)
		b = strconv.AppendUint(append(b, " fh "...), pr.p.Fh(), 10)
		b = strconv.AppendUint(append(b, " node "...), pr.ino, 10)
		if ops := d.r.hist.Ops(); pr.p.Busy() && pr.op < len(ops) {
			b = append(append(b, " in "...), callNames[ops[pr.op].Input[0]&0xff]...)
			b = strconv.AppendUint(append(b, " since "...), uint64(ops[pr.op].Invoke), 10)
		}
		b = append(b, '\n')
	}
	return d.mount.Dump(d.g.Dump(b))
}

var callNames = [...]string{sim.FileOpen: "open", sim.FileRead: "read", sim.FileMapRead: "mapped read",
	sim.FileWrite: "write", sim.FileFsync: "fsync", sim.FileClose: "close", sim.FileTruncate: "truncate"}

func appendFlag(b []byte, name string, v bool) []byte {
	if v {
		return append(b, name...)
	}
	return b
}

// appendMsg names a message's group protocol kind and token, the token a mount's read or Txn is
// listed under.
func appendMsg(b []byte, m *core.Msg) []byte {
	group, kind, tok, ok := meta.Peek(m)
	if !ok {
		return append(b, "other"...)
	}
	b = strconv.AppendUint(append(b, "group "...), group, 10)
	b = strconv.AppendUint(append(b, " kind "...), uint64(kind), 10)
	return strconv.AppendUint(append(b, " token "...), tok, 10)
}

// dumpOnPanic, deferred, logs the run's state when a machine panics, then panics again.
func (r *fsRun) dumpOnPanic() {
	if p := recover(); p != nil {
		r.t.Logf("state:\n%s", r.dump(nil))
		panic(p)
	}
}

// dumpAt logs the run's state once the scheduler has taken -seeds.dump-at steps.
func (r *fsRun) dumpAt() {
	if at := seeds.DumpAt(); at != 0 && !r.dumped && r.s.Steps() >= at {
		r.dumped = true
		r.t.Logf("state:\n%s", r.dump(nil))
	}
}

// plantedDump is the state dump of seed 278 of the adoption run with a RELEASE in hand listed
// unfenced after the mount left its session, which the successor adopts as its own open, the bug
// 290fd772 fixed; and the handle the failure names.
func plantedDump(t *testing.T) (dump []byte, handle string) {
	r := newFSRun(t, 278, plants{releaseUnfenced: true})
	r.adopting = true
	r.inv.Only(invAdopted)
	var v *sim.Violation
	if !errors.As(r.run(), &v) {
		t.Fatal("the planted run passed")
	}
	_, after, ok := strings.Cut(v.Err.Error(), "holds handle ")
	fh, node, ok2 := strings.Cut(after, ",")
	if !ok || !ok2 {
		t.Fatalf("the planted run failed naming no handle: %v", v.Err)
	}
	return v.Dump, "handle fh " + strings.Replace(fh, " of node ", " node ", 1) + strings.TrimSuffix(node, " which no process holds")
}

// A run's state dump at a failed check is the same bytes on every run of its seed.
func TestARunsStateDumpIsTheSameForItsSeed(t *testing.T) {
	a, _ := plantedDump(t)
	b, _ := plantedDump(t)
	if len(a) == 0 || !bytes.Equal(a, b) {
		t.Fatalf("two runs of the seed dumped %d and %d bytes, not the same", len(a), len(b))
	}
}

// The state dump of the planted run's failure lists the handle its daemon holds that no process
// does, in the machine that holds it.
func TestAFailedRunsDumpNamesThePlantedBugsHandle(t *testing.T) {
	dump, handle := plantedDump(t)
	if !bytes.Contains(dump, []byte(handle)) {
		t.Fatalf("the dump lists no %q:\n%s", handle, dump)
	}
}
