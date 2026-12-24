package fsclient

import (
	"fmt"
	"os"
	"strconv"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Random orders of a node's writes, its own truncates, fallocates and fsyncs, another node's truncates and the purges,
// the answers of the node's own calls coming late: the node never shows, nor commits by an fsync, a size below the end of
// a write it acknowledged since the last truncate below it; an open after another's truncate shows that size when the
// node wrote nothing since a call of its own stored the size; and the fsync after a write moves the mtime.
func TestReviewOwnSizesUnderCutsInAnyOrder(t *testing.T) {
	first, _ := strconv.ParseUint(os.Getenv("REVIEW_FIRST"), 10, 64)
	count := uint64(3000)
	if v, err := strconv.ParseUint(os.Getenv("REVIEW_COUNT"), 10, 64); err == nil {
		count = v
	}
	for _, planted := range []bool{false, true} {
		bad, shown := 0, 0
		for seed := first; seed < first+count; seed++ {
			if err := ownSizes(t, seed, planted); err != "" {
				bad++
				if !planted && shown < 5 {
					shown++
					t.Errorf("seed %d: %s", seed, err)
				}
			}
		}
		t.Logf("planted %v: %d of %d seeds fail", planted, bad, count)
		if planted && bad == 0 {
			t.Error("the test does not see a claim kept")
		}
	}
}

func ownSizes(t *testing.T, seed uint64, planted bool) string {
	x := seed*0x9E3779B97F4A7C15 + 1
	rnd := func(n uint64) uint64 { x ^= x << 13; x ^= x >> 7; x ^= x << 17; return x % n }
	cfg := Config{}
	if seed%2 == 1 {
		cfg = Config{Grants: granted(0, 1<<10), WriteBack: 1 << 20}
	}
	b := newMount(t, cfg)
	b.m.plant.truncKeepsClaim = planted
	ino, fh := b.create(meta.RootInode, "f")
	a := otherNode(b)
	b.peers = []*mount{b, a}
	b.ok(b.write(ino, fh, 0, pattern(4096)))
	b.ok(b.sync(fuseproto.OpFsync, ino, fh))
	log := ""
	// low is the end of the node's writes acknowledged since the last truncate below them; own says that a call of the
	// node stored the size and it wrote nothing since; wrote that it owes an mtime, past mtime.
	low, own, wrote, mtime := uint64(4096), true, false, b.attr(ino).Mtime
	pending := func() bool { _, ok := b.purgeOf(ino); return ok }
	cutByA := func() {
		s := 1 + rnd(9000)
		if s >= a.attr(ino).Size {
			return
		}
		a.resize(ino, s)
		low = min(low, s)
		log += fmt.Sprintf(" cut(%d)", s)
	}
	// late sends r and answers its calls one by one, with a cut of the other node at some point.
	late := func(r fuseproto.Request) uint64 {
		b.held = true
		u := b.send(r)
		done := false
		for i := 0; i < 200 && !b.replied(u); i++ {
			if !done && rnd(4) == 0 {
				done = true
				before := a.attr(ino).Size
				if len(b.sent) > 0 && rnd(2) == 0 {
					// The Txn lands, and its answer comes after the cut.
					s := b.sent[0]
					b.sent = b.sent[1:]
					var res meta.Result
					if err := b.s.Apply(s.Txn, &res); err != nil {
						t.Fatal(err)
					}
					b.held = false
					low = min(max(low, 0), max(a.attr(ino).Size, low))
					if a.attr(ino).Size < before {
						low = min(low, a.attr(ino).Size)
					}
					cutByA()
					b.held = true
					b.m.TxnDone(&b.ctx, s.Token, &res, nil, &b.out)
					b.serve()
				} else {
					cutByA()
				}
				continue
			}
			for len(b.openers) > 0 {
				tok := b.openers[0].Token
				b.openers = b.openers[1:]
				b.m.OpenerDone(&b.ctx, tok, &Creds{Call: CallTruncate}, &b.out)
				b.serve()
			}
			if !b.step() || len(b.reads) > 0 && b.reads[0].Poll {
				b.held = false
				b.serve()
				for len(b.reads) > 0 {
					if pending() {
						b.purgeRuns(ino)
						log += " (purge)"
					}
					b.settle()
					if len(b.reads) > 0 {
						rd := b.reads[0]
						b.reads = b.reads[1:]
						b.answerRead(rd)
						b.serve()
					}
				}
				b.held = true
			}
		}
		b.held = false
		b.serve()
		b.settle()
		return u
	}
	for range 16 {
		b.now += int64(rnd(3)) * 1000
		switch k := rnd(9); k {
		case 0, 1:
			if pending() {
				continue
			}
			off := rnd(9000)
			b.ok(b.write(ino, fh, off, pattern(500)))
			low, own, wrote = max(low, off+500), false, true
			log += fmt.Sprintf(" write(%d)", off)
		case 2, 3:
			if pending() {
				continue
			}
			s := 1 + rnd(10000)
			if rnd(4) == 0 {
				s = b.sizeAnswered(ino)
			}
			low = min(low, s)
			log += fmt.Sprintf(" own[%d", s)
			var u uint64
			if rnd(3) == 0 {
				u = late(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: s}})
			} else {
				u = b.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: s}})
			}
			log += "]"
			if errno, _ := b.reply(u); errno != 0 {
				return fmt.Sprintf("%s: truncate answered %d", log, errno)
			}
			own = true
		case 4:
			if pending() {
				continue
			}
			e := 1 + rnd(10000)
			grew := e > b.sizeAnswered(ino)
			log += fmt.Sprintf(" fallocate[%d", e)
			r := fuseproto.Request{Opcode: fuseproto.OpFallocate, NodeID: ino, Fh: fh, Length: e}
			var u uint64
			if rnd(3) == 0 {
				u = late(r)
				grew = false
			} else {
				u = b.send(r)
			}
			log += "]"
			if errno, _ := b.reply(u); errno != 0 {
				return fmt.Sprintf("%s: fallocate answered %d", log, errno)
			}
			own = own || grew
		case 5:
			b.purgeRuns(ino)
			log += " purge"
		case 6:
			if pending() {
				continue
			}
			b.ok(b.sync(fuseproto.OpFsync, ino, fh))
			log += " fsync"
			if at := b.attr(ino); at.Size < low {
				return fmt.Sprintf("%s: an fsync left size %d, below the node's write to %d", log, at.Size, low)
			} else if wrote && at.Mtime <= mtime {
				return fmt.Sprintf("%s: the mtime owed was not committed", log)
			}
			own, wrote = true, false
		default:
			cutByA()
		}
		if !wrote {
			mtime = b.attr(ino).Mtime
		}
		fh = b.open(ino).Fh
		s, stored := b.sizeAnswered(ino), b.attr(ino).Size
		if s < low || s < stored {
			return fmt.Sprintf("%s: shows %d, its write reaches %d, stored %d", log, s, low, stored)
		}
		if own && s != stored {
			return fmt.Sprintf("%s: shows %d though a call of its own stored the size, now %d", log, s, stored)
		}
	}
	return ""
}

// overtakenSettle is a mount that writes to 300, uncommitted, and answers a settle's ask which another mount's truncate to
// 80 overtook: it cuts nothing (docs/design/freeing-space.md), so the mount's own truncate to 40 compares 300.
func overtakenSettle(t *testing.T, p plants) *fileTrace {
	f := &fileTrace{}
	h := newMount(t, Config{Trace: f.on(1)})
	h.m.plant = p
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(100)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	other := otherNode(h)
	other.m.cfg.Trace = f.on(2)
	other.entry(other.lookup(meta.RootInode, "f"))
	other.open(ino)
	h.ok(h.write(ino, fh, 100, pattern(200)))
	ask := h.ask(ino)
	other.resize(ino, 80)
	ask.Cuts = false
	h.m.Drain(&h.ctx, ask, &h.out)
	h.serve()
	h.settle()
	h.resize(ino, 40)
	return f
}

// The recording recall-scripted-cut-settle and its plant settleCuts went as the right size after a node's own truncate
// changed. This one holds their rule with no such truncate: CONFORM_DIR gets a trace the check takes and one it refuses.
func TestReviewASettleOvertakenByATruncateKeepsATrace(t *testing.T) {
	overtakenSettle(t, plants{}).write(t, "recall-scripted-overtaken")
	overtakenSettle(t, plants{settleCuts: true}).write(t, "recall-plant-settleCuts")
}

// Which seeds catch the plant of TestALossNotedByNobodyFailsTheMountsRuns: SCAN=first,count prints them.
func TestReviewScanTheLossNotedByNobody(t *testing.T) {
	var first, count uint64
	if n, _ := fmt.Sscanf(os.Getenv("SCAN"), "%d,%d", &first, &count); n != 2 {
		t.Skip("SCAN=first,count")
	}
	for seed := first; seed < first+count; seed++ {
		r := newFSRun(t, seed, plants{leftForgetsLoss: true})
		r.writeBack, r.adopting = true, true
		r.inv.Only(invLossReported)
		if caught, _ := breaks(r.run(), invLossReported); caught {
			fmt.Println("caught by seed", seed)
		}
	}
}

// A WRITE inside the file, well below the size set, is acknowledged while the node's own truncate up is on its way. The
// truncate stored a size past every write of the node all the same, so an open after another node's lower truncate shows that one.
func TestReviewASmallWriteDuringTheOwnTruncateKeepsNoClaim(t *testing.T) {
	h, ino, fh := gapMount(t)
	h.ok(h.write(ino, fh, 4096, pattern(4096)))
	h.held = true
	u := h.send(fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrSize, Size: 9000}})
	s := h.until(func(*meta.Txn) bool { return true })
	w := h.write(ino, fh, 0, pattern(500))
	for len(h.chunks) > 0 {
		c := h.chunks[0]
		h.chunks = h.chunks[1:]
		h.answerChunk(c)
		h.serve()
	}
	during := h.replied(w)
	h.held = false
	h.answerTxn(s)
	h.serve()
	h.ok(u)
	if !during {
		h.ok(w)
		t.Skip("the WRITE waits for the truncate, so the case can't arise")
	}
	otherNode(h).resize(ino, 1000)
	h.open(ino)
	if size := h.sizeAnswered(ino); size != 1000 {
		t.Errorf("after another node cut the file to 1000 an open shows %d", size)
	}
}
