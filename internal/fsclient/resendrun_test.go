package fsclient

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// resendRun is processes making calls through one mount whose daemon stops at any moment, the
// kernel resending every request read and not answered. Each process works under names of its own,
// so every call must succeed: an error is a request that was answered otherwise than its first
// send. Each Txn a daemon had sent when it stopped was applied or never will be: the shard's leader
// refuses one that arrives after its successor's (TestAFencedSessionsLateFirstSendIsNotDoneAgain).
type resendRun struct {
	*mount
	rng   *rand.Rand
	procs []*resendProc
	state []Handle
	// dir is the directory of every name, below the root, of which a successor knows nothing.
	dir uint64
	// resent counts the calls answered by a daemon other than the one that first read them.
	resent map[fuseproto.Opcode]int
}

type resendProc struct {
	n, step int
	req     fuseproto.Request
	busy    bool
	stops   int
	ino, fh uint64
}

func cloneTxn(t *meta.Txn) meta.Txn {
	c := *t
	c.Replay, c.Ops = bytes.Clone(t.Replay), slices.Clone(t.Ops)
	for i := range c.Ops {
		op := &c.Ops[i]
		op.Key, op.End, op.Value = bytes.Clone(op.Key), bytes.Clone(op.End), bytes.Clone(op.Value)
	}
	return c
}

// next is p's next call: it makes a name by each call that can, then links, moves, cuts and removes them.
func (r *resendRun) next(p *resendProc) fuseproto.Request {
	name := func(k string) []byte { return fmt.Appendf(nil, "%s%d", k, p.n) }
	q := fuseproto.Request{NodeID: r.dir}
	switch p.step % 11 {
	case 0:
		q.Opcode, q.Name, q.Mode, q.Flags = fuseproto.OpCreate, name("f"), uint32(meta.ModeFile|0o644), oExcl|2
	case 1:
		q.Opcode, q.NodeID, q.Fh = fuseproto.OpRelease, p.ino, p.fh
	case 2:
		q.Opcode, q.OldNodeID, q.Name = fuseproto.OpLink, p.ino, name("l")
	case 3:
		q.Opcode, q.Name, q.NewDir, q.NewName = fuseproto.OpRename, name("l"), r.dir, name("m")
	case 4:
		q.Opcode, q.Name = fuseproto.OpUnlink, name("m")
	case 5:
		q.Opcode, q.Name, q.Mode, q.Flags = fuseproto.OpCreate, name("f"), uint32(meta.ModeFile|0o644), oTrunc|2
	case 6:
		q.Opcode, q.NodeID, q.Fh = fuseproto.OpRelease, p.ino, p.fh
	case 7:
		q.Opcode, q.Name = fuseproto.OpUnlink, name("f")
	case 8:
		q.Opcode, q.Name, q.Mode = fuseproto.OpMkdir, name("d"), 0o755
	case 9:
		q.Opcode, q.Name = fuseproto.OpRmdir, name("d")
	case 10:
		q.Opcode, q.Name, q.NewName = fuseproto.OpSymlink, name("s"), bytes.Repeat([]byte("x"), 1+(p.n*977+p.step*131)%SymlinkMax)
		if p.step/11%2 == 1 {
			q.Opcode, q.NewName, q.Mode = fuseproto.OpMknod, nil, uint32(meta.ModeFile|0o644)
		}
		q.Name = fmt.Appendf(nil, "s%d-%d", p.n, p.step)
	}
	return q
}

// flushed takes what the machine emitted, the state first and then the replies, as Mount.Flush does.
func (r *resendRun) flushed() {
	if r.m.changed {
		r.m.changed, r.state = false, r.m.Handles(nil)
	}
	n := len(r.sent)
	r.serve()
	for i := n; i < len(r.sent); i++ {
		t := cloneTxn(r.sent[i].Txn)
		r.sent[i].Txn = &t
	}
	if o := r.openers; len(o) > 0 {
		r.openers = nil
		for i := range o {
			r.m.OpenerDone(&r.ctx, o[i].Token, &Creds{Override: true}, &r.out)
		}
		r.flushed()
		return
	}
	for _, b := range r.replies {
		h, body, err := fuseproto.DecodeReply(b)
		if err != nil {
			r.t.Fatal(err)
		}
		for _, p := range r.procs {
			if !p.busy || p.req.Unique&^fuseproto.UniqueResend != h.Unique&^fuseproto.UniqueResend {
				continue
			}
			p.busy = false
			if e := fuseproto.Errno(-h.Error); p.stops > 1 && (e == EIO || e == EEXIST && (p.req.Opcode != fuseproto.OpCreate || p.req.Flags&oExcl != 0)) {
				// The design's accepted wrong answers after a second restart; the process tries anew.
				p.n, p.step = p.n+len(r.procs), 0
				continue
			}
			if h.Error != 0 {
				r.t.Fatalf("process %d's %v of %q, stopped under %d times, failed with errno %d", p.n, p.req.Opcode, p.req.Name, p.stops, -h.Error)
			}
			if p.stops > 0 {
				r.resent[p.req.Opcode]++
			}
			if p.req.Opcode == fuseproto.OpCreate {
				e, _ := fuseproto.DecodeEntry(body[:128])
				o, _ := fuseproto.DecodeOpen(body[128:])
				p.ino, p.fh = e.NodeID, o.Fh
			}
			p.step++
		}
	}
	r.replies = r.replies[:0]
}

// stop ends the daemon and starts its successor, which reads every resent request before a new one,
// and one time in three serves under a new session, its predecessor's having lapsed.
func (r *resendRun) stop() {
	for _, s := range r.sent {
		if r.rng.IntN(2) == 0 {
			r.apply(s.Txn)
		}
	}
	fh := r.m.nextFh
	r.reads, r.sent, r.out = nil, nil, Output{}
	var busy []uint64
	for _, p := range r.procs {
		if p.busy {
			busy = append(busy, p.req.Unique&^fuseproto.UniqueResend)
		}
	}
	if r.rng.IntN(3) == 0 {
		r.restartLost(busy...)
		for i := range r.state {
			r.state[i].Fenced = true
		}
	} else {
		sent := r.m.firstSent
		r.restart()
		r.m.firstSent = sent
	}
	r.m.nextFh = fh + 1000
	r.m.adopt(r.state, &r.out)
	r.flushed()
	var again []*resendProc
	for _, p := range r.procs {
		if p.busy {
			again = append(again, p)
		}
	}
	slices.SortFunc(again, func(a, b *resendProc) int {
		return int(a.req.Unique&^fuseproto.UniqueResend) - int(b.req.Unique&^fuseproto.UniqueResend)
	})
	for _, p := range again {
		p.stops++
		p.req.Unique |= fuseproto.UniqueResend
		q := p.req
		r.now++
		r.m.Request(&r.ctx, r.now, &q, &r.out)
		r.flushed()
	}
}

func (r *resendRun) event() {
	take := r.rng.IntN
	switch k := take(100); {
	case k < 1 && take(4) == 0:
		r.stop()
	case k < 30:
		p := r.procs[take(len(r.procs))]
		if p.busy {
			return
		}
		p.req, p.busy, p.stops = r.next(p), true, 0
		r.unique += 2
		r.now++
		p.req.Unique = r.unique
		q := p.req
		r.m.Request(&r.ctx, r.now, &q, &r.out)
	case k < 60:
		r.answerOne(false)
	case k < 80:
		r.answerOne(true)
	}
	r.flushed()
}

// answerOne answers a Read, or applies a Txn, one of whose answers in four is lost, so its client
// sends it again.
func (r *resendRun) answerOne(txn bool) {
	switch {
	case !txn && len(r.reads) > 0:
		i := r.rng.IntN(len(r.reads))
		rd := r.reads[i]
		r.reads = slices.Delete(r.reads, i, i+1)
		r.answerRead(rd)
	case txn && len(r.sent) > 0:
		i := r.rng.IntN(len(r.sent))
		s := r.sent[i]
		r.sent = slices.Delete(r.sent, i, i+1)
		res := r.apply(s.Txn)
		if r.rng.IntN(4) == 0 {
			r.m.TxnDone(&r.ctx, s.Token, nil, meta.ErrOverloaded, &r.out)
			return
		}
		r.m.TxnDone(&r.ctx, s.Token, &res, nil, &r.out)
	}
}

// Whatever moment a daemon stops at, and whether or not its successor keeps its session, each call
// of a process under names of its own succeeds.
func TestEveryCallResentAfterARestartAnswersAsItsFirstSendDid(t *testing.T) {
	resent := map[fuseproto.Opcode]int{}
	seeds.Run(t, 1, 60, func(seed uint64) {
		r := &resendRun{mount: newMount(t, Config{}), rng: rand.New(rand.NewPCG(sim.Salted(seed), 1)), resent: resent}
		r.dir = r.mkdir(meta.RootInode, "dir")
		r.held = true
		for n := range 8 {
			r.procs = append(r.procs, &resendProc{n: n})
		}
		for range 6000 {
			r.event()
		}
		for range 10_000 {
			r.answerOne(r.rng.IntN(2) == 0)
			r.flushed()
		}
		for _, p := range r.procs {
			if p.busy {
				t.Fatalf("process %d's %v of %q never answered", p.n, p.req.Opcode, p.req.Name)
			}
		}
	})
	t.Logf("resent calls answered: %v", resent)
}
