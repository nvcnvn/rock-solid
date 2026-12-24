package fsclient

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// attrRun has one node chmod, link, truncate or open with O_TRUNC file f beside stats and LOOKUPs of it, the answers of the
// store in any order and some failed, while another node closes it larger each time, and the lease runs out, the session
// ends, a handle is closed or the daemon restarts in between. It returns the first answer that breaks a rule:
//   - none has mode 0 or no links;
//   - one the kernel takes unchecked shows every close from before a later request for the attributes was sent, unless
//     the daemon's second read failed, and then it has no timeout;
//   - a LOOKUP or GETATTR shows what was stored as it was sent;
//   - each is answered once the lease runs.
func attrRun(t *testing.T, seed uint64) (steps []string, bad string) {
	rng := rand.New(rand.NewPCG(seed, 2))
	h := newMount(t, Config{})
	ino, fh := h.create(1, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	say := func(f string, a ...any) { steps = append(steps, fmt.Sprintf(f, a...)) }
	type req struct {
		r        fuseproto.Request
		stored   int64 // the file's ctime as it was sent
		later    []*req
		answered bool
	}
	var rs []*req
	changing := func() *req {
		for _, q := range rs {
			if !q.answered && q.r.Opcode != fuseproto.OpGetattr && q.r.Opcode != fuseproto.OpLookup {
				return q
			}
		}
		return nil
	}
	failed, closed, left, session, names := false, false, false, uint64(8), 0
	size := uint64(4096)
	check := func() {
		for _, q := range rs {
			if q.answered || !h.answered(q.r.Unique) {
				continue
			}
			q.answered = true
			needs, unread := int64(0), false
			for _, p := range q.later {
				if !p.answered && slices.ContainsFunc(h.m.ops, func(o *op) bool {
					return o.req.Unique == p.r.Unique && o.req.Opcode == fuseproto.OpLookup && !o.resolved
				}) {
					unread = true // It may name any file; a SETATTR takes no notice of it (attribute-answers.md).
				} else {
					needs = max(needs, p.stored)
				}
			}
			e, b := h.reply(q.r.Unique)
			say("answer %d %v errno %d", q.r.Unique, q.r.Opcode, e)
			if e != 0 {
				if left && q.r.Opcode == fuseproto.OpCreate && (e == int32(EIO) || e == int32(ESTALE)) || left && q.r.Opcode == fuseproto.OpLink && e == int32(EEXIST) {
					continue
				}
				if e != int32(EIO) || !failed && q.r.Setattr.Valid&fuseproto.AttrFh == 0 {
					bad = fmt.Sprintf("%v failed %d", q.r.Opcode, e)
				}
				continue
			}
			var a fuseproto.Attr
			var sec uint64
			var nsec uint32
			if q.r.Opcode == fuseproto.OpSetattr || q.r.Opcode == fuseproto.OpGetattr {
				sec, nsec, a, _ = fuseproto.DecodeAttrOut(b)
			} else {
				en := h.entry(q.r.Unique)
				if en.NodeID != ino {
					bad = "another inode"
					continue
				}
				a, sec, nsec = en.Attr, en.AttrValid, en.AttrValidNsec
			}
			shows, timed := int64(a.Ctime)*1e9+int64(a.CtimeNsec), sec != 0 || nsec != 0
			say("  shows ctime %d size %d mode %o links %d timeout %v, needs %d", shows, a.Size, a.Mode, a.Nlink, timed, needs)
			switch {
			case a.Mode == 0 || a.Nlink == 0:
				bad = fmt.Sprintf("%v answered mode %o with %d links", q.r.Opcode, a.Mode, a.Nlink)
			case shows < q.stored && !failed:
				bad = fmt.Sprintf("%v shows less than was stored as it was sent", q.r.Opcode)
			case q.r.Opcode == fuseproto.OpGetattr || q.r.Opcode == fuseproto.OpLookup:
			case shows < needs && (!failed || timed):
				bad = fmt.Sprintf("%v hides a close from a request sent after it, timeout %v", q.r.Opcode, timed)
			case unread && timed:
				bad = fmt.Sprintf("%v has a timeout beside a LOOKUP", q.r.Opcode)
			case q.r.Setattr.Valid&fuseproto.AttrMode != 0 && a.Mode&0o777 != q.r.Setattr.Mode&0o777:
				bad = fmt.Sprintf("chmod to %o answered %o", q.r.Setattr.Mode, a.Mode)
			}
		}
	}
	type flight struct {
		rd     Read
		served []meta.KV
		ok     bool
	}
	var fl []flight
	take := func() {
		for _, rd := range h.take() {
			fl = append(fl, flight{rd: rd})
		}
	}
	send := func(r fuseproto.Request) {
		q := &req{stored: h.attr(ino).Ctime}
		for _, p := range rs {
			if !p.answered {
				p.later = append(p.later, q)
			}
		}
		r.Unique = h.unique + 2
		q.r = r
		rs = append(rs, q)
		h.send(r)
		say("send %d %v %v", r.Unique, r.Opcode, r.Setattr.Valid)
	}
	answer := func(i int) {
		f := fl[i]
		fl = slices.Delete(fl, i, i+1)
		if f.ok {
			h.m.ReadDone(&h.ctx, f.rd.Token, f.served, &h.out)
		} else {
			h.answerRead(f.rd)
		}
		h.serve()
	}
	lapse := func(on bool) {
		if on {
			h.m.left = 0
		} else if h.m.left == 0 {
			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
		}
	}
	for i := 0; i < 60 && bad == ""; i++ {
		take()
		switch r := rng.IntN(100); {
		case r < 10 && changing() == nil && h.m.left > 0:
			switch rng.IntN(5) {
			case 0:
				names++
				send(fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: 1, OldNodeID: ino, Name: fmt.Appendf(nil, "l%d", names)})
			case 1:
				send(fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: 1, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1})
			case 2:
				send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: uint64(4096 * rng.IntN(3))}})
			default:
				send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: uint32(0o600 + rng.IntN(64))}})
			}
		case r < 22 && h.m.left > 0:
			if rng.IntN(2) == 0 {
				send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
			} else {
				send(fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: 1, Name: []byte("f")})
			}
		case r < 32:
			a := h.attr(ino)
			size += 4096
			a.Size, a.Mtime, a.Ctime = size, a.Mtime+1e9, max(a.Ctime, a.Mtime)+1e9
			h.setAttr(ino, a)
			say("close at %d, ctime %d", size, a.Ctime)
		case r < 50 && len(fl) > 0:
			f := &fl[rng.IntN(len(fl))]
			if !f.ok && f.rd.Reg == meta.RegNone && !f.rd.Poll {
				f.served, f.ok = h.scanNow(f.rd), true
				say("served")
			}
		case r < 78 && len(fl) > 0:
			i := rng.IntN(len(fl))
			if !fl[i].rd.Poll {
				say("answer read")
				answer(i)
			}
		case r < 80 && len(fl) > 0 && changing() != nil:
			i := rng.IntN(len(fl))
			w := h.m.waits[fl[i].rd.Token]
			if w.o != nil && w.o.step == stepShown && w.o.pending == 1 {
				say("the second read fails")
				failed = true
				tok := fl[i].rd.Token
				fl = slices.Delete(fl, i, i+1)
				h.m.ReadFailed(&h.ctx, tok, &h.out)
				h.serve()
			}
		case r < 88 && (len(h.sent) > 0 || len(h.openers) > 0):
			say("answer Txn or opener")
			if len(h.openers) > 0 {
				tok := h.openers[0].Token
				h.openers = h.openers[1:]
				h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
			} else {
				s := h.takeSent()[0]
				h.answerTxn(s)
			}
			h.serve()
		case r < 91:
			say("lapse %v", h.m.left > 0)
			lapse(h.m.left > 0)
		case r < 93 && !closed:
			closed = true
			h.send(fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: ino, Fh: fh, Flags: 0})
			say("release")
		case r < 95:
			var pend []fuseproto.Request
			for _, q := range rs {
				if !q.answered {
					pend = append(pend, q.r)
				}
			}
			next := h.m.nextFh
			fl, h.openers = nil, nil
			h.crash()
			h.m.nextFh = max(next, h.m.nextFh)
			say("crash")
			for _, r := range pend {
				h.resend(r)
			}
			for _, q := range rs { // The kernel's requests are read again, in this order.
				if !q.answered {
					q.r.Unique |= fuseproto.UniqueResend
				}
			}
		case r < 96:
			session++
			left = true
			h.m.SetSession(session, &h.out)
			h.serve()
			say("new session")
		case r < 97:
			h.m.Reclaim(nil)
			say("reclaim")
		}
		check()
	}
	if bad != "" {
		return steps, bad
	}
	say("end")
	// The purge of each truncate ran.
	h.apply(&meta.Txn{Ops: []meta.Op{meta.Delete(h.m.key(nil, ino, meta.SlotPurge, nil))}})
	lapse(false)
	for i := 0; i < 2000 && bad == ""; i++ {
		take()
		n := len(fl)
		if n == 0 && len(h.sent) == 0 && len(h.openers) == 0 {
			break
		}
		if n > 0 {
			answer(0)
		} else {
			h.answerNext()
		}
		check()
	}
	for _, q := range rs {
		if bad == "" && !q.answered {
			bad = fmt.Sprintf("%v %d never answered", q.r.Opcode, q.r.Unique)
		}
	}
	return steps, bad
}

func TestReviewAttributeAnswersInAnyOrder(t *testing.T) {
	first, n := uint64(1), 300
	if s := os.Getenv("REVIEW_FIRST"); s != "" {
		first, _ = strconv.ParseUint(s, 10, 64)
	}
	if s := os.Getenv("REVIEW_COUNT"); s != "" {
		n, _ = strconv.Atoi(s)
	}
	fails, kinds := 0, map[string]int{}
	for s := first; s < first+uint64(n); s++ {
		if steps, bad := attrRun(t, s); bad != "" {
			fails++
			if kinds[bad]++; kinds[bad] == 1 && len(kinds) <= 4 {
				t.Errorf("seed %d: %s", s, bad)
				for _, l := range steps {
					t.Log("   ", l)
				}
			}
		}
	}
	t.Logf("%d of %d runs broke a rule: %v", fails, n, kinds)
}
