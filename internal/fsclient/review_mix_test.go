package fsclient

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Chmods, links, opens that create, stats, lookups, reads, writes, closes, drains and reclaims of one file
// come at random and are answered in a random order, through lapses of the lease, while another node's closes
// grow the file. Each request ends without an error, and a chmod, link or CREATE answered while a later stat
// waits shows every close from before that stat. REVIEW_LAPSED_CREATE=1 has a CREATE answered in a lapse count.
func TestReviewMixedAnswersHideNoClose(t *testing.T) {
	seeds := 1500
	if n, err := strconv.Atoi(os.Getenv("REVIEW_SEEDS")); err == nil {
		seeds = n
	}
	kinds := map[string]int{}
	for seed := range seeds {
		if err := reviewMix(t, uint64(seed), kinds); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
	t.Log(kinds)
}

type asked struct {
	unique uint64
	order  int
	kind   string
	size   uint64
	mode   uint32
}

func reviewMix(t *testing.T, seed uint64, kinds map[string]int) error {
	rng := rand.New(rand.NewPCG(seed, 1))
	h := newMount(t, Config{})
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
	h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
	h.held = true
	var out []asked
	var waiting []fuseproto.Request
	served, landed := map[uint64][]meta.KV{}, map[uint64]meta.Result{}
	order, links, lapsed := 0, 0, false
	busy := func(k string) bool {
		for _, a := range out {
			if a.kind == k {
				return true
			}
		}
		return false
	}
	check := func() error {
		for _, b := range h.replies {
			u := uint64(b[8]) | uint64(b[9])<<8 | uint64(b[10])<<16 | uint64(b[11])<<24
			for i, a := range out {
				if a.unique != u {
					continue
				}
				errno, body := h.reply(u)
				if errno != 0 {
					return fmt.Errorf("the %s failed with errno %d", a.kind, errno)
				}
				out = append(out[:i:i], out[i+1:]...)
				var at fuseproto.Attr
				switch a.kind {
				case "chmod":
					_, _, at, _ = fuseproto.DecodeAttrOut(body)
					if at.Mode&0o777 != a.mode {
						return fmt.Errorf("the chmod to %o showed %o", a.mode, at.Mode)
					}
				case "link", "create":
					e, _ := fuseproto.DecodeEntry(body[:128])
					at = e.Attr
				default:
					goto next
				}
				if a.kind == "create" && lapsed && os.Getenv("REVIEW_LAPSED_CREATE") == "" {
					goto next
				}
				for _, s := range out {
					if s.kind == "stat" && s.order > a.order {
						kinds[a.kind+" beside a stat"]++
						if at.Size < s.size {
							return fmt.Errorf("a %s answered size %d beside a stat sent after a close of %d, in a lapse %v", a.kind, at.Size, s.size, lapsed)
						}
					}
				}
			next:
				break
			}
		}
		h.replies = h.replies[:0]
		return nil
	}
	send := func(kind string, rq fuseproto.Request) {
		h.unique += 2
		rq.Unique = h.unique
		order++
		out = append(out, asked{unique: rq.Unique, order: order, kind: kind, size: h.attr(ino).Size, mode: rq.Setattr.Mode})
		kinds[kind]++
		if lapsed {
			waiting = append(waiting, rq)
			return
		}
		h.now++
		h.m.Request(&h.ctx, h.now, &rq, &h.out)
	}
	for step := 0; step < 120 || len(out) > 0 || lapsed || h.m.Pending() > 0; step++ {
		if step > 5000 {
			return fmt.Errorf("%d requests never answered: %+v; %d in the machine", len(out), out, h.m.Pending())
		}
		n := rng.IntN(20)
		if step >= 120 {
			n = max(n, 12)
		}
		// The kernel holds the inode's lock over a chmod, link and write.
		free := !busy("chmod") && !busy("link") && !busy("write")
		switch {
		case n < 2 && free:
			send("chmod", fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: uint32(0o600 + rng.IntN(64))}})
		case n < 3 && free:
			links++
			send("link", fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte(fmt.Sprint("l", links))})
		case n == 3 && free:
			send("write", fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: fh, Size: 1, Data: []byte{9}})
		case n == 4 && !busy("create"):
			send("create", fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: 1})
		case n < 7:
			send("stat", fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
		case n == 7:
			send("lookup", fuseproto.Request{Opcode: fuseproto.OpLookup, NodeID: meta.RootInode, Name: []byte("f")})
		case n == 8:
			send("read", fuseproto.Request{Opcode: fuseproto.OpRead, NodeID: ino, Fh: fh, Size: 100})
		case n == 9:
			send("fsync", fuseproto.Request{Opcode: fuseproto.OpFsync, NodeID: ino, Fh: fh})
		case n == 10:
			if rng.IntN(3) == 0 && !lapsed {
				h.m.Drain(&h.ctx, h.ask(ino), &h.out)
				kinds["drain"]++
			} else {
				h.m.Reclaim(nil)
			}
		case n == 11:
			a := h.attr(ino)
			a.Size, a.Mtime, a.Ctime = a.Size+1, a.Mtime+1e6, max(a.Ctime, a.Mtime+1e6)+1
			h.setAttr(ino, a)
			h.data[ino] = append(h.data[ino], 7)
		case n == 12 && (lapsed || step < 120 && rng.IntN(4) == 0):
			if lapsed = !lapsed; lapsed {
				h.m.left = 0
				kinds["lapse"]++
				break
			}
			h.m.left = meta.SessionLease
			h.m.Leased(&h.ctx, &h.out)
			h.serve()
			for _, rq := range waiting {
				h.now++
				h.m.Request(&h.ctx, h.now, &rq, &h.out)
				h.serve()
			}
			waiting = nil
		case len(h.openers) > 0:
			tok := h.openers[0].Token
			h.openers = h.openers[1:]
			h.m.OpenerDone(&h.ctx, tok, &Creds{Override: true}, &h.out)
		case len(h.sent) > 0 && n%2 == 0 && !lapsed:
			i := rng.IntN(len(h.sent))
			s := h.sent[i]
			r, early := landed[s.Token]
			if !early {
				r = h.apply(s.Txn)
				if rng.IntN(2) == 0 {
					landed[s.Token] = r
					break
				}
			}
			delete(landed, s.Token)
			h.sent = append(h.sent[:i:i], h.sent[i+1:]...)
			h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out)
		case len(h.chunks) > 0:
			c := h.chunks[0]
			h.chunks = h.chunks[1:]
			h.answerChunk(c)
		case len(h.reads) > 0:
			i := rng.IntN(len(h.reads))
			rd := h.reads[i]
			kvs, early := served[rd.Token]
			if !early && !rd.Poll && rd.Reg != meta.RegDrained && rng.IntN(2) == 0 {
				served[rd.Token] = h.scanNow(rd)
				break
			}
			h.reads = append(h.reads[:i:i], h.reads[i+1:]...)
			if early {
				delete(served, rd.Token)
				h.m.ReadDone(&h.ctx, rd.Token, kvs, &h.out)
			} else {
				h.answerRead(rd)
			}
		}
		h.serve()
		if err := check(); err != nil {
			return fmt.Errorf("step %d: %w", step, err)
		}
	}
	if n := h.m.Pending(); n > 1 {
		return fmt.Errorf("%d requests left in the machine", n)
	}
	return nil
}
