package fsclient

import (
	"bytes"
	"errors"
	"fmt"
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
	for id := range r.nodes() {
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
				b = strconv.AppendUint(append(b, " blocks "...), dv.blocks, 10)
				b = appendFlag(b, " at-write-limit", dv.fl.filled)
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

// head is d's line in the run's dump: its session, lease and state, and whether a crash cut its pass.
func (d *daemon) head(b []byte) []byte {
	b = strconv.AppendInt(append(b, "  daemon "...), int64(d.k), 10)
	b = appendFlag(b, " ready", d.ready)
	b = strconv.AppendUint(append(b, " session "...), d.session, 10)
	b = strconv.AppendUint(append(b, " live "...), d.live, 10)
	b = strconv.AppendUint(append(b, " inc "...), d.inc, 10)
	b = strconv.AppendUint(append(b, " lease-end "...), uint64(d.leaseEnd), 10)
	b = strconv.AppendUint(append(b, " state-session "...), d.stSession, 10)
	if d.cutDone {
		b = strconv.AppendInt(append(b, " pass cut after "...), int64(d.cutAfter), 10)
		b = append(b, " writes"...)
	}
	if d.adoptsCut {
		b = strconv.AppendInt(append(b, " adopted a pass cut after "...), int64(d.cutBefore), 10)
		b = append(b, " writes"...)
	}
	return append(b, '\n')
}

func (d *daemon) dump(b []byte) []byte {
	b = d.head(b)
	for _, pr := range d.procs {
		b = strconv.AppendUint(append(b, "  process "...), uint64(pr.client), 10)
		b = strconv.AppendUint(append(b, " fh "...), pr.p.Fh(), 10)
		b = appendIno(append(b, " node "...), pr.ino)
		if ops := d.r.hist.Ops(); pr.p.Busy() && pr.op < len(ops) {
			b = append(append(b, " in "...), callNames[ops[pr.op].Input[0]&0xff]...)
			b = strconv.AppendUint(append(b, " since "...), uint64(ops[pr.op].Invoke), 10)
		}
		b = append(b, '\n')
	}
	return d.mount.Dump(d.g.Dump(b))
}

var callNames = [...]string{sim.FileOpen: "open", sim.FileRead: "read", sim.FileMapRead: "mapped read",
	sim.FileWrite: "write", sim.FileFsync: "fsync", sim.FileClose: "close", sim.FileTruncate: "truncate", sim.FileCopy: "copy", sim.FileLock: "lock", sim.FileAppend: "append"}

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

// failedRun is the first failure, from seed 0, of the write-back adoption run whose end check
// counts no process's handle, so it names a handle a process holds, and that handle: a failure
// scripted to need no seed a rare planted bug catches at. 37 of seeds 0-39 fail so.
func failedRun(t *testing.T) (v *sim.Violation, handle string) {
	n := seeds.For(37, 40)
	if !seeds.Catch(t, &seeds.Budget{Seeds: n}, 0, n, func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.writeBack, r.procsUnseen = true, true, true
		r.inv.Only(invAdopted)
		err := r.run()
		return errors.As(err, &v), err
	}) {
		t.Fatal("counting no process's handle, the scan from seed 0 failed no run")
	}
	_, after, ok := strings.Cut(v.Err.Error(), "holds handle ")
	fh, _, ok2 := strings.Cut(after, ",")
	if !ok || !ok2 {
		t.Fatalf("the failed run named no handle: %v", v.Err)
	}
	return v, "handle fh " + strings.Replace(fh, " of node ", " node ", 1)
}

// A run's state dump at a failed check is the same bytes on every run of its seed.
func TestARunsStateDumpIsTheSameForItsSeed(t *testing.T) {
	a, _ := failedRun(t)
	b, _ := failedRun(t)
	if len(a.Dump) == 0 || !bytes.Equal(a.Dump, b.Dump) {
		t.Fatalf("two runs of the seed dumped %d and %d bytes, not the same", len(a.Dump), len(b.Dump))
	}
}

// The state dump of the failed run lists the handle its failure names, in the machine that holds
// it.
func TestAFailedRunsDumpNamesTheHandleItsFailureNames(t *testing.T) {
	v, handle := failedRun(t)
	if !bytes.Contains(v.Dump, []byte(handle)) {
		t.Fatalf("the dump lists no %q:\n%s", handle, v.Dump)
	}
}

// The failed run's message lists the processes' operations on the node it names, its open among
// them.
func TestAFailedRunsMessageListsTheNodesOperations(t *testing.T) {
	v, handle := failedRun(t)
	_, node, _ := strings.Cut(handle, " node ")
	msg := v.Err.Error()
	if !strings.Contains(msg, "operations on inode "+node+",") || !strings.Contains(msg, " open flags ") {
		t.Fatalf("the failure lists no open of inode %s:\n%s", node, msg)
	}
}

// opsShown is the most operations a failure on one inode lists, the last ones invoked up to it.
const opsShown = 50

// inodeErrorf is inodeErrorAt up to the run's last operation, for a failure seen as it happens.
func (r *fsRun) inodeErrorf(ino uint64, format string, a ...any) error {
	return r.inodeErrorAt(ino, len(r.hist.Ops())-1, format, a...)
}

// inodeErrorAt is fmt.Errorf's error followed by the last opsShown of the run's processes'
// operations on inode ino up to and including operation upTo.
func (r *fsRun) inodeErrorAt(ino uint64, upTo int, format string, a ...any) error {
	ops := r.hist.Ops()[:upTo+1]
	var on []int
	for i, op := range ops {
		if op.Input[0]>>8 == ino || op.Input[0]&0xff == sim.FileOpen && op.Done && op.Output[0] == 0 && op.Output[1] == ino {
			on = append(on, i)
		}
	}
	b := fmt.Appendf(nil, format, a...)
	b = fmt.Appendf(b, "\noperations on inode %#x, the last %d of %d up to op %d:", ino, min(len(on), opsShown), len(on), upTo)
	for _, i := range on[max(0, len(on)-opsShown):] {
		b = appendOp(append(b, "\n  "...), i, ops[i])
	}
	return errors.New(string(b))
}

// appendOp names history operation i: its client, call and arguments, when it was invoked and,
// once it returned, when, its errno and what it returned.
func appendOp(b []byte, i int, op sim.Op) []byte {
	kind, in, out := op.Input[0]&0xff, op.Input, op.Output
	b = fmt.Appendf(b, "op %d client %d %s", i, op.Client, callNames[kind])
	switch kind {
	case sim.FileOpen:
		b = fmt.Appendf(b, " flags %#x", in[1])
	case sim.FileRead, sim.FileMapRead:
		b = fmt.Appendf(b, " [%d, +%d)", in[1], in[2])
	case sim.FileWrite:
		b = fmt.Appendf(b, " [%d, +%d) word %#x", in[1], in[2], in[3])
	case sim.FileTruncate:
		b = fmt.Appendf(b, " size %d", in[1])
	case sim.FileCopy:
		b = fmt.Appendf(b, " [%d, +%d) to %d", in[1], in[2], in[3])
	}
	b = fmt.Appendf(b, " invoked %d", op.Invoke)
	if !op.Done {
		return append(b, " not returned"...)
	}
	b = fmt.Appendf(b, " returned %d errno %d", op.Complete, out[0])
	switch kind {
	case sim.FileOpen:
		b = fmt.Appendf(b, " inode %#x", out[1])
	case sim.FileRead, sim.FileMapRead:
		b = fmt.Appendf(b, " got %d", out[1])
		if out[1] > 0 {
			b = fmt.Appendf(b, " least-id %d first-zero %d", out[2], out[3])
		}
	case sim.FileWrite, sim.FileCopy:
		b = fmt.Appendf(b, " wrote %d", out[1])
	}
	return b
}

// A close-to-open failure names its file's name gaps, its daemon's untaken fences and what the
// current state holds of its inode, which tell a read on a file freed under a fence apart.
func TestACloseToOpenFailureNamesTheFilesGapsFencesAndState(t *testing.T) {
	var v *sim.Violation
	n := seeds.For(29, 59)
	if !seeds.Catch(t, &seeds.Budget{Seeds: n}, 0, n, func(seed uint64) (bool, error) {
		r := newFSRun(t, seed, plants{entryCached: true})
		r.inv.Only(invCloseToOpen)
		err := r.run()
		return errors.As(err, &v), err
	}) {
		t.Fatal("caching entries, the scan from seed 0 broke no close-to-open")
	}
	for _, want := range []string{"'s gaps ", "'s untaken fences ", "the state "} {
		if !strings.Contains(v.Err.Error(), want) {
			t.Fatalf("the failure names no %q:\n%s", want, v.Err)
		}
	}
}
