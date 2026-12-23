package fsclient

import (
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// What a chmod, a touch, a link and an open with O_CREAT and O_TRUNC of a file there cost in reads, Txns and
// round trips, alone and while n processes each stat the file again as soon as they are answered. An answer of
// the owner takes 10 ticks, served half way.
func TestReviewCostOfTheSecondRead(t *testing.T) {
	const trip, calls = 10, 200
	type due struct {
		at   int
		read *Read
		kvs  []meta.KV
		txn  *TxnSend
		res  meta.Result
		done bool
	}
	has := func(h *mount, u uint64) bool {
		for _, b := range h.replies {
			if unique := uint64(b[8]) | uint64(b[9])<<8 | uint64(b[10])<<16 | uint64(b[11])<<24; unique == u {
				return true
			}
		}
		return false
	}
	for _, op := range []string{"chmod", "touch", "ln", "open(O_CREAT|O_TRUNC)"} {
		for _, n := range []int{0, 1, 3} {
			h := newMount(t, Config{})
			ino, fh := h.create(meta.RootInode, "f")
			h.ok(h.write(ino, fh, 0, words(1, 0, 4096)))
			h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpFlush, NodeID: ino, Fh: fh}))
			h.held = true
			var flight []*due
			tick, reads, txns, worst, total, stats := 0, 0, 0, 0, 0, 0
			collect := func() {
				h.serve()
				for _, p := range h.openers {
					h.m.OpenerDone(&h.ctx, p.Token, &Creds{Override: true}, &h.out)
				}
				h.openers = nil
				h.serve()
				for i := range h.reads {
					flight = append(flight, &due{at: tick + trip, read: &h.reads[i]})
					reads++
				}
				for i := range h.sent {
					flight = append(flight, &due{at: tick + trip, txn: &h.sent[i]})
					txns++
				}
				h.reads, h.sent = nil, nil
			}
			procs := make([]uint64, n)
			for c := range calls {
				rq := fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: uint32(0o600 + c%8)}}
				switch op {
				case "touch":
					rq.Setattr = fuseproto.Setattr{Valid: fuseproto.AttrMtime | fuseproto.AttrAtime, Mtime: uint64(c), Atime: uint64(c)}
				case "ln":
					rq = fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: []byte(fmt.Sprint("l", c))}
				case "open(O_CREAT|O_TRUNC)":
					a := h.attr(ino)
					a.Size, a.Mtime, a.Ctime = 4096, a.Mtime+1, a.Ctime+1
					h.setAttr(ino, a)
					rq = fuseproto.Request{Opcode: fuseproto.OpCreate, NodeID: meta.RootInode, Name: []byte("f"), Mode: 0o100644, Flags: oTrunc | 1}
				}
				h.replies = h.replies[:0]
				u, start := h.send(rq), tick
				collect()
				for ; !has(h, u); tick++ {
					if tick > start+5000 {
						t.Fatalf("%s beside %d: no answer", op, n)
					}
					for i := range procs {
						if tick%trip == i*3+1 && procs[i] == 0 || procs[i] != 0 && has(h, procs[i]) {
							procs[i] = h.send(fuseproto.Request{Opcode: fuseproto.OpGetattr, NodeID: ino})
							stats++
							collect()
						}
					}
					for i := 0; i < len(flight); i++ {
						d := flight[i]
						if !d.done && d.at-trip/2 <= tick {
							d.done = true
							if d.read != nil {
								d.kvs = h.scanNow(*d.read)
							} else {
								d.res = h.apply(d.txn.Txn)
							}
						}
						if d.at > tick {
							continue
						}
						flight = append(flight[:i:i], flight[i+1:]...)
						i--
						if d.read != nil {
							h.m.ReadDone(&h.ctx, d.read.Token, d.kvs, &h.out)
						} else {
							h.m.TxnDone(&h.ctx, d.txn.Token, &d.res, nil, &h.out)
						}
						collect()
					}
				}
				for i := range procs {
					if procs[i] != 0 && has(h, procs[i]) {
						procs[i] = 0
					}
				}
				worst, total = max(worst, tick-start), total+tick-start
			}
			t.Logf("%-22s beside %d stats: %.1f round trips, worst %.1f; %.2f Txns, %.2f reads and %.2f stats a call",
				op, n, float64(total)/trip/calls, float64(worst)/trip, float64(txns)/calls, float64(reads)/calls, float64(stats)/calls)
		}
	}
}
