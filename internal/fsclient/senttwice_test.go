package fsclient

import (
	"testing"

	"go.etcd.io/raft/v3"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// landsUnanswered applies the oldest Txn h holds and loses its answer, so that h sends it again.
func (h *mount) landsUnanswered() {
	h.t.Helper()
	s := h.sent[0]
	h.sent = h.sent[1:]
	if r := h.apply(s.Txn); r.FailedCheck != -1 {
		h.t.Fatalf("the first send fails check %d", r.FailedCheck)
	}
	h.m.TxnDone(&h.ctx, s.Token, nil, raft.ErrProposalDropped, &h.out)
	h.serve()
	if len(h.sent) != 1 {
		h.t.Fatalf("%d Txns out once an answer was lost, want the one sent again", len(h.sent))
	}
}

// commitTwice is a process that unlocks a file it wrote: the commit of its writes lands, the answer is lost, and a
// commit of another node's writes over the first shows it landed before the first is sent again and refused.
func commitTwice(t *testing.T) (f *fileTrace, h *mount, ino, fh uint64) {
	f = &fileTrace{}
	h = newMount(t, Config{Trace: f.on(1)})
	ino, fh = h.create(meta.RootInode, "f")
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.held = true
	unlock := h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
	h.settleToTxn()
	h.landsUnanswered()
	other.ok(other.write(ino, ofh, 4096, pattern(4096)))
	other.ok(other.sync(fuseproto.OpFsync, ino, ofh))
	h.held = false
	h.settle()
	h.ok(unlock)
	return f, h, ino, fh
}

// settleTwice is a client whose write finds in its gap the bytes of one that died after a drain and settles them: the settle lands, its
// answer is lost, and it is sent again and refused, as the file has its entry.
func settleTwice(t *testing.T) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	ino, fh := h.create(meta.RootInode, "f")
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	ofh := other.open(ino).Fh
	h.peers = []*mount{h, other}
	other.peers = h.peers
	other.ok(other.write(ino, ofh, 8192, pattern(4096)))
	ask := other.ask(ino)
	ask.Cuts = false
	other.m.Drain(&other.ctx, ask, &other.out)
	other.serve()
	other.successor(other.m.Handles(nil), nil)

	h.held = true
	w := h.write(ino, fh, 12288, pattern(4096))
	for len(h.sent) == 0 && h.step() {
	}
	if len(f.recs) == 0 || trace.FileStep(f.recs[len(f.recs)-1].Fields[2]) != trace.FileSettles {
		t.Fatal("the write settles nothing")
	}
	h.landsUnanswered()
	h.held = false
	h.chunksLand()
	h.settle()
	h.ok(w)
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	return f
}

// refusing has the trace say of each Txn whose outcome its mount does not know that it changed nothing.
func (f *fileTrace) refusing() *fileTrace {
	for i := range f.recs {
		if r := &f.recs[i]; trace.FileStep(r.Fields[2]) == trace.FileUnanswered {
			r.Fields[2] = uint64(trace.FileRefused)
		}
	}
	return f
}

// unansweredSynced is an FSYNC answered with no error after a commit whose outcome its mount does not know, with no other.
func unansweredSynced() *fileTrace {
	return written([][4]uint64{
		{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0},
		{7, stepSent, 64, 0}, {7, stepWrote, 64, 1}, {7, uint64(trace.FileSync), 2, 1}, {7, stepCommit, 64, 0},
		{7, uint64(trace.FileUnanswered), stepCommit, 1}, {7, uint64(trace.FileSynced), 2, 1},
	})
}

// A Txn with no replay key that is sent again fails the check its own first copy made fail, so the refusal does not say
// that nothing changed: no record says so.
func TestATxnRefusedOverItsOwnFirstCopyIsNotRecordedAsNeverLanded(t *testing.T) {
	commits, h, ino, fh := commitTwice(t)
	for name, f := range map[string]*fileTrace{"a commit": commits, "a settle": settleTwice(t)} {
		unknown := 0
		for _, r := range f.recs {
			switch trace.FileStep(r.Fields[2]) {
			case trace.FileRefused:
				t.Errorf("%s that landed is recorded as one that changed nothing", name)
			case trace.FileUnanswered:
				unknown++
			}
		}
		if unknown != 1 {
			t.Errorf("%s: %d Txns recorded with their outcome not known, want 1", name, unknown)
		}
	}
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	if n := len(h.m.losses); n != 0 {
		t.Errorf("%d losses counted of a commit that landed", n)
	}
	if got := h.attr(ino).Size; got != 8192 {
		t.Errorf("the size is %d, want the other node's 8192", got)
	}
}
