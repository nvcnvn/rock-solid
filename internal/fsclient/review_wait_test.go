package fsclient

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

type timed struct {
	at, seq int
	f       func()
}
type timeline []timed

func (q timeline) Len() int { return len(q) }
func (q timeline) Less(i, j int) bool {
	return q[i].at < q[j].at || q[i].at == q[j].at && q[i].seq < q[j].seq
}
func (q timeline) Swap(i, j int) { q[i], q[j] = q[j], q[i] }
func (q *timeline) Push(x any)   { *q = append(*q, x.(timed)) }
func (q *timeline) Pop() any     { o := *q; x := o[len(o)-1]; *q = o[:len(o)-1]; return x }

// Four nodes save over f without a pause, procs processes each, while a fifth removes it, over and over. Each
// message takes 100 to 200 us one way, and commit us more to commit a Txn; the unlinking node's are slow times
// that. It logs how long the removals took and how many Txns each sent.
func TestReview476HowLongAnUnlinkWaitsForFourNodesReplacingItsName(t *testing.T) {
	for _, c := range []struct{ procs, commit, slow int }{{1, 300, 1}, {4, 300, 1}, {16, 300, 1}, {1, 300, 2}, {4, 300, 2}, {1, 300, 4}, {4, 300, 4}} {
		t.Run(fmt.Sprintf("%d processes a node, unlinker %dx as far", c.procs, c.slow), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(1, 2))
			var q timeline
			now, seq, n := 0, 0, 0
			after := func(d int, f func()) { seq++; heap.Push(&q, timed{now + d, seq, f}) }
			first := newMount(t, Config{})
			nodes := []*mount{first}
			for i := range 4 {
				o := first.another()
				o.m.cfg.Session = uint64(20 + i)
				nodes = append(nodes, o)
			}
			waits := map[*mount]map[uint64]func(errno int32){}
			var pump func(h *mount)
			pump = func(h *mount) {
				slow := 1
				if h == first {
					slow = c.slow
				}
				way := func() int { return slow * (100 + rng.IntN(100)) }
				for _, rd := range h.reads {
					after(way(), func() {
						kvs := h.scanNow(rd)
						after(way(), func() { h.m.ReadDone(&h.ctx, rd.Token, kvs, &h.out); h.serve(); pump(h) })
					})
				}
				for _, s := range h.sent {
					after(way(), func() {
						after(c.commit, func() {
							r := h.apply(s.Txn)
							after(way(), func() { h.m.TxnDone(&h.ctx, s.Token, &r, nil, &h.out); h.serve(); pump(h) })
						})
					})
				}
				h.reads, h.sent = nil, nil
				rs := h.replies
				h.replies = nil
				for _, b := range rs {
					u := binary.LittleEndian.Uint64(b[8:])
					if f := waits[h][u]; f != nil {
						delete(waits[h], u)
						f(-int32(binary.LittleEndian.Uint32(b[4:])))
					}
				}
			}
			call := func(h *mount, r fuseproto.Request, f func(errno int32)) {
				h.now = 1_000_000_000 + int64(now)*1000
				h.unique += 2
				r.Unique = h.unique
				if waits[h] == nil {
					waits[h] = map[uint64]func(int32){}
				}
				waits[h][r.Unique] = f
				h.m.Request(&h.ctx, h.now, &r, &h.out)
				h.serve()
				pump(h)
			}
			root := uint64(meta.RootInode)
			for _, h := range nodes {
				h.held = true
			}
			saves := 0
			var save func(h *mount)
			save = func(h *mount) {
				n++
				own := fmt.Sprint("own", n)
				call(h, fuseproto.Request{Opcode: fuseproto.OpMknod, NodeID: root, Name: []byte(own), Mode: 0o100644}, func(errno int32) {
					if errno != 0 {
						t.Fatalf("mknod: %d", errno)
					}
					call(h, fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: root, Name: []byte(own), NewDir: root, NewName: []byte("f")}, func(errno int32) {
						if errno != 0 {
							t.Fatalf("a save: %d", errno)
						}
						saves++
						after(0, func() { save(h) })
					})
				})
			}
			for _, h := range nodes[1:] {
				for range c.procs {
					save(h)
				}
			}
			var took, txns []int
			var remove func()
			remove = func() {
				if first.names("f") == 0 {
					after(50, remove)
					return
				}
				began, sent := now, len(first.txns)
				call(first, fuseproto.Request{Opcode: fuseproto.OpUnlink, NodeID: root, Name: []byte("f")}, func(errno int32) {
					if errno != 0 {
						t.Fatalf("unlink: %d", errno)
					}
					took, txns = append(took, now-began), append(txns, len(first.txns)-sent)
					after(2000, remove)
				})
			}
			remove()
			const end = 20_000_000
			for len(q) > 0 && now < end {
				e := heap.Pop(&q).(timed)
				now = e.at
				e.f()
			}
			slices.Sort(took)
			slices.Sort(txns)
			if len(took) == 0 {
				t.Errorf("no unlink ended in %d s; %d saves, %d Txns of the unlink", end/1_000_000, saves, len(first.txns))
				return
			}
			at := func(s []int, p int) int { return s[(len(s)-1)*p/1000] }
			t.Logf("%d removals, %d saves in %d s; ms: median %.1f, 99%% %.1f, 99.9%% %.1f, longest %.1f; Txns: median %d, 99%% %d, most %d",
				len(took), saves, end/1_000_000, float64(at(took, 500))/1000, float64(at(took, 990))/1000, float64(at(took, 999))/1000, float64(took[len(took)-1])/1000, at(txns, 500), at(txns, 990), txns[len(txns)-1])
		})
	}
}
