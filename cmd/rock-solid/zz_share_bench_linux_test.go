package main

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

type benchClient struct {
	c              *chunkstore.Client
	l              *loop.Loop
	tbl            chunkstore.Table
	addrs          map[uint32]core.NodeID
	size, qd, n    int
	inode          core.InodeID
	data           []byte
	begun, stopped bool
	out            chunkstore.ClientOutput
	sent           map[uint64]core.Tick
	bytes          uint64
	from, to       core.Tick
	worst          core.Tick
	bad            int
	lost           int
	seen           []string
	closes         map[string]int
}

func (b *benchClient) next(ctx *core.Context) {
	for len(b.sent) < b.qd && !b.stopped {
		b.n++
		off := uint64(b.n*b.size) % (32 << 20)
		if err := b.c.Write(ctx, uint64(b.n), chunkstore.File{Pool: 1, Volume: 1, Inode: b.inode}, off, b.data, true, &b.out); err != nil {
			b.n--
			return
		}
		b.sent[uint64(b.n)] = ctx.Now
	}
}

func (b *benchClient) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	b.out.Reset()
	if len(b.seen) < 12 && ev.Kind != core.EvTimer {
		f, data := chunkstore.Frame(ctx.Pool, &ev.Msg)
		var rp chunkstore.Response
		err := chunkstore.DecodeResponse(f, data, &rp)
		b.seen = append(b.seen, fmt.Sprintf("%d: event %v from %v, %v, %+v", ctx.Now, ev.Kind, ev.Peer, err, rp))
	}
	if !b.begun {
		b.begun = true
		for d, at := range b.addrs {
			b.c.SetAddr(d, at)
		}
		b.c.SetTable(ctx, b.tbl, &b.out)
	} else {
		if ev.Kind == core.EvPeerLost {
			b.lost++
		}
		b.c.OnEvent(ctx, ev, &b.out)
	}
	for _, d := range b.out.Done {
		if d.Status != chunkstore.StatusOK {
			b.bad++
		}
		at, ok := b.sent[d.Token]
		if !ok {
			continue
		}
		delete(b.sent, d.Token)
		if ctx.Now >= b.from && ctx.Now < b.to {
			b.bytes += uint64(b.size)
			b.worst = max(b.worst, ctx.Now-at)
		}
	}
	b.next(ctx)
	if ev.Kind == core.EvTimer && ev.Timer == probeTimer {
		out = append(out, core.Action{Kind: core.ActSetTimer, Timer: probeTimer, At: ctx.Now + 50_000})
	}
	return append(out, b.out.Actions...)
}

func TestShareThroughput(t *testing.T) {
	const nodes = 4
	secs, _ := strconv.Atoi(os.Getenv("SHARE_SECS"))
	if secs == 0 {
		secs = 5
	}
	gb, _ := strconv.Atoi(os.Getenv("SHARE_GB"))
	if gb == 0 {
		gb = 3
	}
	flight, _ := strconv.Atoi(os.Getenv("SHARE_FLIGHT"))
	if flight == 0 {
		flight = 32
	}
	p := runCtl(t, testDir(t))
	var bases []int
	want := map[uint32]int{}
	var devs []string
	var ps []*storageNode
	for i := range nodes {
		dev := filepath.Join(testDir(t), fmt.Sprintf("bench-dev-%d", i))
		t.Cleanup(func() { _ = os.Remove(dev) })
		if err := uring.CreateFile(dev, int64(gb)<<30); err != nil {
			t.Fatal(err)
		}
		devs = append(devs, dev)
	}
	for range devs {
		bases = append(bases, freeBase(t, 2))
	}
	for i, dev := range devs {
		base, id := bases[i], uint32(i+2)
		var peers []voter
		for k, b := range bases {
			if k != i {
				peers = append(peers, voter{uint32(k + 2), local(b)})
			}
		}
		np, _ := runNodeStop(t, nodeConfig{Node: id, Ctls: []voter{{1, local(int(p.Port))}}, Group: ctlGroup, Listen: local(base), Peers: peers, Devices: []string{dev}})
		ps = append(ps, np)
		want[id] = 1
		disksUp(t, []*ctl{p}, want, func() string { return "" })
	}
	setPool(t, []*ctl{p}, 3, 32)
	time.Sleep(8 * time.Second)
	addrs := map[uint32]core.NodeID{}
	tbl := onLeader(t, p, func(_ *core.Context, c *meta.Control) chunkstore.Table {
		c.EachDisk(func(d meta.DiskEntry) { addrs[d.ID] = core.NodeID{Node: d.Node, Loop: 1} })
		return *c.Table()
	})
	t.Logf("disks %v, table epoch %d", addrs, tbl.Epoch)
	inode := uint64(1)
	for _, clients := range []int{1, 16} {
		for _, size := range []int{4 << 10, 128 << 10, 1 << 20, 4 << 20} {
			var bs []*benchClient
			done := make(chan int, clients)
			for k := range clients {
				kn, err := loop.NewEpoll("/nonexistent/vmclock0")
				if err != nil {
					t.Fatal(err)
				}
				qd := min(64, flight<<20/size)
				pool, err := loop.NewPool(3*qd*size+16<<20, 0)
				if err != nil {
					t.Fatal(err)
				}
				inode++
				b := &benchClient{c: chunkstore.NewClient(chunkstore.ClientConfig{Session: chunkstore.PurgerSession(inode), Incarnation: 1, Timer: chunkstore.ClientTimer, IDBase: core.RequestID(inode << 40)}), tbl: tbl, addrs: addrs, size: size, qd: qd, inode: core.InodeID(k + 1), data: make([]byte, size), sent: map[uint64]core.Tick{}}
				td := tcp.New(tcp.Config{Self: core.NodeID{Node: uint32(100 + inode)}, Seed: inode, Dial: func(id core.NodeID) (int, error) {
					return tcp.DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(bases[id.Node-2]+int(id.Loop))))
				}})
				b.l = loop.New(loop.Config{Node: uint32(100 + inode), Pool: pool}, kn, b, td)
				td.L = b.l
				b.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: probeTimer})
				bs = append(bs, b)
				go func() {
					start := time.Now()
					for b.l.Pass(); time.Since(start) < time.Duration(secs+1)*time.Second; b.l.Pass() {
						if b.from == 0 {
							b.from = b.l.Context().Now + 1_000_000
							b.to = b.from + core.Tick(secs)*1_000_000
						}
					}
					b.stopped = true
					for end := time.Now().Add(20 * time.Second); len(b.sent) > 0 && time.Now().Before(end); {
						b.l.Pass()
					}
					td.Links(func(l tcp.Link) {
						if l.Lost != 0 || l.Why != 0 {
							b.closes = map[string]int{fmt.Sprintf("%v errno %v", l.Why, l.Errno): 1}
						}
					})
					kn.Close()
					done <- k
				}()
			}
			for range clients {
				<-done
			}
			var total uint64
			var worst core.Tick
			bad, left, lost, least := 0, 0, 0, ^uint64(0)
			for _, b := range bs {
				total += b.bytes
				worst = max(worst, b.worst)
				bad, left, lost, least = bad+b.bad, left+len(b.sent), lost+b.lost, min(least, b.bytes)
			}
			if total == 0 {
				for i, p := range ps {
					f := getFacts(t, &p.facts)
					t.Logf("node %d: %+v\n\nlinks %+v", i+2, f.Disks, f.Links)
					b, _ := get(&p.facts, "/facts")
					t.Logf("facts %s", b)
				}
				t.Logf("events %q, refusals to wait for epoch, pending %d", bs[0].seen, bs[0].c.Pending())
				t.Fatalf("no write was answered")
			}
			why := map[string]int{}
			for _, p := range ps {
				for _, l := range getFacts(t, &p.facts).Links {
					if l.Node > 100 && l.LastClose != "" {
						why[l.LastClose]++
					}
				}
			}
			own := map[string]int{}
			for _, b := range bs {
				for w, n := range b.closes {
					own[w] += n
				}
			}
			t.Logf("closes so far %v, clients' own %v", why, own)
			t.Logf("RESULT clients %d size %d KiB: %.1f MiB/s, %.0f writes/s, slowest %d ms, least client %.1f MiB/s, bad %d, unanswered %d, links lost %d", clients, size>>10, float64(total)/float64(secs)/(1<<20),
				float64(total)/float64(secs)/float64(size), worst/1000, float64(least)/float64(secs)/(1<<20), bad, left, lost)
		}
	}
}
