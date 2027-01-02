package chunkstore

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// failPool counts the buffers held and refuses the Alloc that in reaches 0 at.
type failPool struct {
	core.BufPool
	held map[core.IOBuf]bool
	in   int
}

var errListsRoom = errors.New("no room")

func (p *failPool) Alloc(n int) (core.IOBuf, error) {
	if p.in > 0 {
		if p.in--; p.in == 0 {
			return core.NoBuf, errListsRoom
		}
	}
	b, err := p.BufPool.Alloc(n)
	if err == nil {
		p.held[b] = true
	}
	return b, err
}

func (p *failPool) Free(b core.IOBuf) {
	if !p.held[b] {
		panic("a buffer freed twice")
	}
	delete(p.held, b)
	p.BufPool.Free(b)
}

// plainOp is one part as the plain list holds it; id is learned from the client and must then fit the rules.
type plainOp struct {
	token uint64
	kind  Kind
	pool  core.PoolID
	chunk core.ChunkID
	id    core.RequestID
	sent  bool
	// passed says a link broke while the write was not sent: it stays behind the writes that go again, and new ones may pass it.
	passed bool
	// sends is how often the write was sent under its ID since clear, which says that every send was refused as untaken, and untaken
	// says it gave its ID up and has not come back for another.
	sends          int
	clear, untaken bool
}

type plainCounts struct {
	answers, refusals, untaken, gaveUp, unfound, late, dropped, tables, splits, named, abandons, replaced, failed, lost, waited, regrouped int
}

// plainLists makes random calls on a client and holds it against a plain list of its unanswered parts in the order asked.
func plainLists(seed uint64, plant clientPlants, n *plainCounts) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	rng := core.NewRand(seed ^ 0xba7c4c)
	below := func(n int) int { return int(rng.Below(uint64(n))) }
	untaken := core.NewRand(seed ^ 0x547)
	pool := &failPool{BufPool: sim.NewPool(64<<20, 0), held: map[core.IOBuf]bool{}}
	ctx := &core.Context{Now: 1, Raw: 1, Pool: pool}
	var out ClientOutput
	// The control plane's pools: made is the count each was truly made with.
	pools := []core.PoolID{testPool, testPool + 1, testPool + 2}
	made := map[core.PoolID]uint32{}
	tbl := Table{Epoch: 1}
	for i, p := range pools {
		made[p] = 1 << below(4)
		pt := rtable(made[p], 2).Pools[0]
		pt.ID = p
		if i < 2 {
			tbl.Pools = append(tbl.Pools, pt)
		}
	}
	for below(3) == 0 {
		tbl = split(tbl)
	}
	// know is the count the client may go by, 1 until it knows better, and named the pools it saw named.
	know, named := map[core.PoolID]uint32{}, map[core.PoolID]bool{}
	learn := func(t *Table) {
		for _, p := range t.Pools {
			if !named[p.ID] {
				named[p.ID] = true
				if p.Split == 0 {
					know[p.ID] = uint32(len(p.PGs))
				}
			}
		}
	}
	count := func(p core.PoolID) uint32 { return max(1, know[p]) }
	group := func(o *plainOp) uint32 { return core.PGIndexOf(o.chunk.Hash(), count(o.pool)) }
	var list []*plainOp
	inc, unf := uint64(1), below(3) == 0
	fresh := func(base core.RequestID) *Client {
		c := NewClient(ClientConfig{Session: 3, Incarnation: inc, IDBase: base, Unfound: unf})
		c.plant = plant
		for d := uint32(1); d <= 3; d++ {
			c.SetAddr(d, core.NodeID{Node: d - 1})
		}
		return c
	}
	c := fresh(core.RequestID(rng.Below(1 << 40)))
	type wire struct {
		u    Update
		r    core.RequestID
		peer core.NodeID
		// probe is a read of no pool, which a storage loop refuses at once.
		probe bool
	}
	var sends []wire
	heard := map[core.RequestID]bool{}
	low := func(p core.PoolID, h uint64, cnt uint32) (id core.RequestID) {
		for _, o := range list {
			if o.kind != KindRead && o.pool == p && o.id != 0 && core.PGIndexOf(o.chunk.Hash(), cnt) == core.PGIndexOf(h, cnt) && (id == 0 || o.id < id) {
				id = o.id
			}
		}
		return id
	}
	// were is the writes that gave their ID up, in that order.
	var were []*plainOp
	// sync learns the IDs given, checks the client's own links, then its sends and completions.
	sync := func(want []Completion) error {
		slot := map[int32]string{}
		put := func(s int32, where string) error {
			if s < 0 || int(s) >= len(c.ops) {
				return fmt.Errorf("slot %d of %s is none", s, where)
			}
			if slot[s] != "" {
				return fmt.Errorf("slot %d is in %s and in %s", s, slot[s], where)
			}
			slot[s] = where
			return nil
		}
		for _, s := range c.free {
			if e := put(s, "free"); e != nil {
				return e
			}
		}
		last := core.RequestID(0)
		for _, s := range c.writes {
			if e := put(s, "writes"); e != nil {
				return e
			}
			if c.ops[s].id <= last {
				return fmt.Errorf("writes hold ID %d after %d", c.ops[s].id, last)
			}
			last = c.ops[s].id
		}
		// A write gives its ID up only once nothing can have taken it and its window's end stops another.
		for _, o := range list {
			if o.id == 0 || o.kind == KindRead {
				continue
			}
			s := slices.IndexFunc(c.ops, func(op clientOp) bool { return op.token == o.token && op.chunk == o.chunk })
			if s < 0 || c.ops[s].id == o.id {
				continue
			}
			if !o.clear || c.next+1-uint64(o.id-c.cfg.IDBase) <= RequestWindow {
				return fmt.Errorf("ID %d was given up, every send untaken %v, %d IDs past it", o.id, o.clear, c.next-uint64(o.id-c.cfg.IDBase))
			}
			heard[o.id] = true
			o.id, o.sent, o.sends, o.clear, o.untaken = 0, false, 0, false, true
			were = append(were, o)
			n.gaveUp++
		}
		var back []*plainOp
		list = slices.DeleteFunc(list, func(o *plainOp) bool {
			if o.untaken && !slices.ContainsFunc(c.untaken, func(s int32) bool { return c.ops[s].token == o.token && c.ops[s].chunk == o.chunk }) {
				o.untaken, o.passed = false, false
				back = append(back, o)
				return true
			}
			return false
		})
		for _, s := range c.untaken {
			if e := put(s, "untaken"); e != nil {
				return e
			}
			if op := &c.ops[s]; op.id != 0 || !slices.ContainsFunc(list, func(o *plainOp) bool { return o.untaken && o.token == op.token && o.chunk == op.chunk }) {
				return fmt.Errorf("write %d of %v, ID %d, waits as untaken", op.token, op.chunk, op.id)
			}
		}
		// What came back stands behind every other, each made PG's in the order they came back.
		slices.SortStableFunc(back, func(a, b *plainOp) int { return slices.Index(were, a) - slices.Index(were, b) })
		list, were = append(list, back...), slices.DeleteFunc(were, func(o *plainOp) bool { return !o.untaken })
		for _, s := range c.reads {
			if e := put(s, "reads"); e != nil {
				return e
			}
		}
		type key struct {
			p core.PoolID
			g uint32
		}
		plain := map[key][]*plainOp{}
		reads, writes := 0, 0
		for _, o := range list {
			if o.kind == KindRead {
				reads++
				continue
			}
			if o.untaken {
				continue
			}
			writes++
			k := key{o.pool, group(o)}
			plain[k] = append(plain[k], o)
		}
		inLists, waiting := 0, 0
		for i := range c.made {
			m := &c.made[i]
			if slices.IndexFunc(c.made, func(x madePool) bool { return x.id == m.id }) != i {
				return fmt.Errorf("pool %d is twice in made", m.id)
			}
			if want := uint8(64 - bits.TrailingZeros32(count(m.id))); m.shift != want {
				return fmt.Errorf("pool %d has shift %d, want %d", m.id, m.shift, want)
			}
			for g := range m.pgs {
				pg, prev, k := &m.pgs[g], int32(0), 0
				queued := int32(0)
				ops := plain[key{m.id, uint32(g)}]
				var first core.RequestID
				freed := false
				for l := pg.oldest; l != 0; l = c.ops[l-1].next {
					op := &c.ops[l-1]
					if k == len(ops) {
						return fmt.Errorf("PG %d of pool %d has more writes than the %d asked for", g, m.id, len(ops))
					}
					o := ops[k]
					if op.token != o.token || op.chunk != o.chunk || op.kind != o.kind || op.prev != prev {
						return fmt.Errorf("write %d of PG %d is %d of %v (prev %d), want %d of %v (prev %d)", k, g, op.token, op.chunk, op.prev, o.token, o.chunk, prev)
					}
					if o.id != 0 && op.id != o.id {
						return fmt.Errorf("a write's ID went from %d to %d", o.id, op.id)
					}
					o.id = op.id
					if op.id == 0 {
						if e := put(l-1, "waiting"); e != nil {
							return e
						}
						waiting++
						if queued == 0 {
							queued = l
						}
					} else {
						if queued != 0 {
							return fmt.Errorf("ID %d comes after a write with none", op.id)
						}
						if slot[l-1] != "writes" {
							return fmt.Errorf("ID %d is not in writes", op.id)
						}
						if first == 0 {
							first, freed = op.id, o.clear
						}
					}
					prev, k, inLists = l, k+1, inLists+1
				}
				if pg.newest != prev || pg.queued != queued || k != len(ops) {
					return fmt.Errorf("PG %d: newest %d, queued %d, %d writes, want %d, %d, %d", g, pg.newest, pg.queued, k, prev, queued, len(ops))
				}
				if queued != 0 && (first == 0 || freed || c.next+1-uint64(first-c.cfg.IDBase) <= RequestWindow) {
					return fmt.Errorf("a write of PG %d waits though its window has room", g)
				}
			}
		}
		if inLists != writes || waiting != c.waiting || len(c.reads) != reads || c.Pending() != len(list) || len(slot) != len(c.ops) {
			return fmt.Errorf("lists hold %d of %d writes, waiting %d of %d, %d of %d reads, pending %d of %d, %d of %d slots placed",
				inLists, writes, c.waiting, waiting, len(c.reads), reads, c.Pending(), len(list), len(slot), len(c.ops))
		}
		n.waited += waiting
		for _, a := range out.Actions {
			if a.Kind != core.ActNetSend {
				continue
			}
			switch k := Kind(a.Msg.Body[1]); k {
			case KindWrite, KindPunch:
				var u Update
				if e := DecodeUpdate(a.Msg.Inline(), dataLen(pool, a.Msg.Buf), &u); e != nil {
					return fmt.Errorf("a send does not decode: %v", e)
				}
				i := slices.IndexFunc(list, func(o *plainOp) bool {
					return o.kind == k && o.id == u.ID && o.chunk == u.Chunk && o.pool == u.PG.PG.Pool
				})
				if i < 0 {
					return fmt.Errorf("ID %d sent for no unanswered write", u.ID)
				}
				h := u.Chunk.Hash()
				if w := low(list[i].pool, h, count(list[i].pool)); u.Oldest != uint64(w) {
					return fmt.Errorf("ID %d names oldest %d, want %d", u.ID, u.Oldest, w)
				}
				if w := low(list[i].pool, h, made[list[i].pool]); u.Oldest > uint64(w) {
					return fmt.Errorf("ID %d names oldest %d past %d of its true made PG", u.ID, u.Oldest, w)
				}
				if !list[i].sent {
					for _, o := range list[:i] {
						if o.kind != KindRead && o.chunk == u.Chunk && o.pool == list[i].pool && !o.sent && !o.passed && !o.untaken {
							return fmt.Errorf("ID %d went ahead of an older write of its chunk", u.ID)
						}
					}
				}
				if list[i].sent = true; list[i].clear {
					list[i].sends, list[i].clear = 0, false
				}
				list[i].sends++
				sends = append(sends, wire{u: u, peer: a.Peer})
			case KindRead:
				var r Read
				if e := DecodeRead(a.Msg.Inline(), 0, &r); e != nil {
					return e
				}
				sends = append(sends, wire{r: r.ID, peer: a.Peer, probe: r.PG.PG.Pool == 0})
			}
		}
		if len(out.Done) != len(want) {
			return fmt.Errorf("%d completions, want %d", len(out.Done), len(want))
		}
		byToken := func(a, b Completion) int { return int(int64(a.Token) - int64(b.Token)) }
		got := slices.Clone(out.Done)
		slices.SortStableFunc(got, byToken)
		slices.SortStableFunc(want, byToken)
		for i, d := range got {
			if d.Token != want[i].Token || d.Status != want[i].Status || d.Version != want[i].Version {
				return fmt.Errorf("completed %+v, want %+v", d, want[i])
			}
			freeBuf(ctx, d.Buf)
		}
		out.Reset()
		bufs := len(c.spent)
		for _, s := range slices.Concat(c.writes, c.untaken, c.free) {
			if c.ops[s].buf != core.NoBuf {
				bufs++
			}
		}
		for i := range c.made {
			for g := range c.made[i].pgs {
				for l := c.made[i].pgs[g].queued; l != 0; l = c.ops[l-1].next {
					if c.ops[l-1].buf != core.NoBuf {
						bufs++
					}
				}
			}
		}
		if bufs != len(pool.held) {
			return fmt.Errorf("%d buffers held, the client's writes name %d", len(pool.held), bufs)
		}
		return nil
	}
	setTable := func() {
		learn(&tbl)
		c.SetTable(ctx, cloneTable(tbl), &out)
	}
	drop := func(i int) { list = slices.Delete(list, i, i+1) }
	token := uint64(0)
	for step := range 500 {
		var want []Completion
		if below(3) > 0 {
			ctx.Now += core.Tick(below(300_000))
		}
		what := "nothing"
		switch k := below(100); {
		case k < 34:
			what = "a write, punch or read"
			token++
			f := File{Pool: pools[below(3)], Volume: 1, Inode: core.InodeID(1 + below(2))}
			first, parts := below(12), 1+below(4)
			off, size := uint64(first)*core.ChunkSize+core.ChunkSize-core.BlockSize, uint64(parts-1)*core.ChunkSize+1
			kind := []Kind{KindWrite, KindPunch, KindPunch, KindRead}[below(4)]
			if kind == KindWrite {
				off, size, parts = off+core.BlockSize-1, 2, 2
				if below(4) == 0 {
					pool.in = 1 + below(2)
				}
			}
			var e error
			switch kind {
			case KindWrite:
				e = c.Write(ctx, token, f, off, make([]byte, size), false, &out)
			case KindPunch:
				e = c.Punch(ctx, token, f, off, size, &out)
			default:
				e = c.Read(ctx, token, f, off, uint32(size), &out)
			}
			if (e != nil) != (pool.in == 0 && errors.Is(e, errListsRoom)) {
				return fmt.Errorf("step %d: %v", step, e)
			}
			if e != nil {
				n.failed++
				what = "a failed write"
				break
			}
			pool.in = 0
			for i := uint64(0); i < uint64(parts); i++ {
				idx := uint32(off/core.ChunkSize + i)
				if uint64(idx)*core.ChunkSize < off+size {
					list = append(list, &plainOp{token: token, kind: kind, pool: f.Pool, chunk: core.ChunkID{Volume: 1, Inode: f.Inode, Index: idx}})
				}
			}
		case k < 64 && len(sends) > 0:
			// An answer to any send ever made: the ones of a client replaced, or answered before, change nothing.
			i := below(len(sends))
			// Now and then as untaken, a write sent once.
			once := -1
			if untaken.Chance(1, 8) {
				once = slices.IndexFunc(sends, func(w wire) bool {
					return w.r == 0 && slices.ContainsFunc(list, func(o *plainOp) bool { return o.id == w.u.ID && o.kind == KindWrite && o.sends == 1 && !o.clear })
				})
			}
			if once >= 0 {
				i = once
			}
			w := sends[i]
			kept := below(4) == 0
			if !kept {
				sends = slices.Delete(sends, i, i+1)
			}
			rp := Response{Kind: KindReply, ID: w.u.ID, Version: MakeVersion(1, 1)}
			if w.r != 0 {
				rp = Response{Kind: KindReadReply, ID: w.r, Status: StatusMissing}
			}
			peer := w.peer
			how := below(8)
			if once >= 0 {
				how = 0
			}
			switch how {
			case 0:
				rp.Status, rp.Version, rp.Interval = StatusRefused, 0, 1
				if rp.Epoch = tbl.Epoch; below(2) == 0 {
					rp.Epoch++
				}
				n.refusals++
				what = "a refusal"
				if once >= 0 || w.r == 0 && untaken.Chance(1, 2) {
					// A connection brings each refusal once, on which the client's count of refused sends rests.
					if rp.Status = StatusUntaken; kept {
						sends = slices.Delete(sends, i, i+1)
					}
				}
			case 1:
				if w.r == 0 {
					rp.Status, rp.Version = StatusUnfound, 0
					n.unfound++
					what = "unfound"
				}
			case 2:
				if w.r == 0 {
					rp.Status, rp.Version = StatusStale, 0
				}
			}
			ends := rp.Status != StatusRefused && rp.Status != StatusUntaken && (rp.Status != StatusUnfound || unf)
			ours := -1
			if w.r != 0 {
				if j := slices.IndexFunc(c.reads, func(s int32) bool { return c.ops[s].id == w.r }); j >= 0 {
					tok, ch := c.ops[c.reads[j]].token, c.ops[c.reads[j]].chunk
					ours = slices.IndexFunc(list, func(o *plainOp) bool { return o.kind == KindRead && o.token == tok && o.chunk == ch })
				}
			} else {
				ours = slices.IndexFunc(list, func(o *plainOp) bool { return o.kind != KindRead && o.id == w.u.ID })
				if heard[w.u.ID] && ours >= 0 {
					return fmt.Errorf("step %d: ID %d was used again", step, w.u.ID)
				}
			}
			if ours < 0 {
				n.late++
			} else if o := list[ours]; rp.Status == StatusUntaken && o.kind == KindWrite && o.sends == 1 {
				o.clear = true
				n.untaken++
			} else if ends {
				want = append(want, Completion{Token: list[ours].token, Status: rp.Status, Version: rp.Version})
				if w.r == 0 {
					heard[w.u.ID] = true
				}
				drop(ours)
				n.answers++
				what = "an answer"
			}
			ev := core.Event{Kind: core.EvNetRecv, Peer: peer}
			ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &rp)))
			c.OnEvent(ctx, &ev, &out)
		case k < 70 && len(list) > 0:
			what = "a dropped punch"
			tok := list[below(len(list))].token
			for i := len(list) - 1; i >= 0; i-- {
				if list[i].token == tok && list[i].kind == KindPunch {
					drop(i)
					n.dropped++
				}
			}
			c.DropPunch(tok)
		case k < 80:
			what = "a table"
			tbl = cloneTable(tbl)
			switch below(4) {
			case 0:
				if i := below(len(tbl.Pools)); len(tbl.Pools[i].PGs) < 64 {
					tbl.Pools[0], tbl.Pools[i] = tbl.Pools[i], tbl.Pools[0]
					tbl = split(tbl)
					tbl.Epoch--
					tbl.Pools[0].Split = tbl.Epoch
					tbl.Pools[0], tbl.Pools[i] = tbl.Pools[i], tbl.Pools[0]
					n.splits++
				}
			case 1:
				if len(tbl.Pools) == 2 {
					pt := rtable(made[pools[2]], 2).Pools[0]
					pt.ID = pools[2]
					tbl.Pools = append(tbl.Pools, pt)
					n.named++
				}
			default:
				p := &tbl.Pools[below(len(tbl.Pools))]
				ms := p.PGs[below(len(p.PGs))].Members
				m := MarkDown
				if below(2) == 0 {
					m = MarkUp
				}
				for i := range ms {
					ms[i].Mark = m
				}
			}
			tbl.Epoch++
			if below(3) > 0 {
				for i := range c.made {
					if !c.made[i].named && len(c.made[i].pgs) > 0 && c.made[i].pgs[0].oldest != 0 {
						n.regrouped++
					}
				}
				setTable()
				n.tables++
			}
		case k < 84 && (seed%2 == 0 || below(12) == 0):
			what = "a new client"
			for _, o := range list {
				want = append(want, Completion{Token: o.token, Status: StatusMissing})
			}
			list, were = nil, nil
			old := c
			if below(3) == 0 {
				old.Abandon(ctx, &out)
				n.abandons++
				break
			}
			inc++
			c = fresh(old.LastID())
			if below(3) > 0 {
				c.InheritMade(old)
				for p := range know {
					if !named[p] {
						delete(know, p)
					}
				}
			} else {
				clear(know)
				clear(named)
			}
			old.Abandon(ctx, &out)
			if below(3) > 0 {
				setTable()
			}
			n.replaced++
		case k < 88:
			what = "a lost peer"
			for _, o := range list {
				o.passed = o.passed || !o.sent
			}
			c.OnEvent(ctx, &core.Event{Kind: core.EvPeerLost, Peer: core.NodeID{Node: uint32(below(3))}}, &out)
			n.lost++
		case k < 93:
			what = "the timer"
			ctx.Now += 2_100_000
			c.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ClientTimer}, &out)
		default:
			// IDs that writes of other PGs, answered at once, used up; a full window at once now and then.
			what = "IDs used"
			c.next += rng.Below(3000)
		}
		if e := sync(want); e != nil {
			return fmt.Errorf("step %d, %s: %w", step, what, e)
		}
	}
	// Each write left lands once every PG serves and answers.
	for i := range tbl.Pools {
		for _, e := range tbl.Pools[i].PGs {
			for j := range e.Members {
				e.Members[j].Mark = MarkUp
			}
		}
	}
	tbl = cloneTable(tbl)
	if len(tbl.Pools) == 2 {
		pt := rtable(made[pools[2]], 2).Pools[0]
		pt.ID = pools[2]
		tbl.Pools = append(tbl.Pools, pt)
	}
	tbl.Epoch += 2
	setTable()
	if e := sync(nil); e != nil {
		return fmt.Errorf("the last table: %w", e)
	}
	for round := 0; len(list) > 0; round++ {
		if round > 5000 {
			return fmt.Errorf("%d parts are never answered", len(list))
		}
		if slices.ContainsFunc(list, func(o *plainOp) bool { return o.untaken }) {
			ctx.Now += ClientRetryMax
			c.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ClientTimer}, &out)
			if e := sync(nil); e != nil {
				return fmt.Errorf("the end: %w", e)
			}
			continue
		}
		o := list[0]
		if o.kind == KindRead || o.id == 0 {
			if j := slices.IndexFunc(list, func(o *plainOp) bool { return o.kind != KindRead && o.id != 0 }); j >= 0 {
				o = list[j]
			}
		}
		rp := Response{Kind: KindReply, ID: o.id, Version: MakeVersion(1, 1)}
		if o.kind == KindRead {
			s := c.reads[0]
			o = list[slices.IndexFunc(list, func(o *plainOp) bool { return o.token == c.ops[s].token && o.chunk == c.ops[s].chunk })]
			rp = Response{Kind: KindReadReply, ID: c.ops[s].id, Status: StatusMissing}
		}
		if !o.sent && o.kind != KindRead {
			// It waits for its link's first write since a break to arrive, which the answer to the probe behind that says.
			ctx.Now += ClientRetryAfter
			c.OnEvent(ctx, &core.Event{Kind: core.EvTimer, Timer: ClientTimer}, &out)
			if e := sync(nil); e != nil {
				return fmt.Errorf("the end: %w", e)
			}
			for _, w := range slices.Clone(sends) {
				if w.probe && !o.sent {
					ev := core.Event{Kind: core.EvNetRecv, Peer: w.peer}
					ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &Response{Kind: KindReadReply, ID: w.r, Status: StatusRefused, Interval: 1})))
					c.OnEvent(ctx, &ev, &out)
					if e := sync(nil); e != nil {
						return fmt.Errorf("the end: %w", e)
					}
				}
			}
			if !o.sent {
				return fmt.Errorf("ID %d was never sent though every PG serves and every probe is answered", o.id)
			}
		}
		drop(slices.Index(list, o))
		ev := core.Event{Kind: core.EvNetRecv}
		ev.Msg.Len = uint16(copy(ev.Msg.Body[:], AppendResponse(nil, &rp)))
		c.OnEvent(ctx, &ev, &out)
		if e := sync([]Completion{{Token: o.token, Status: rp.Status, Version: rp.Version}}); e != nil {
			return fmt.Errorf("the end: %w", e)
		}
	}
	return nil
}

func TestAClientsListsMatchAPlainList(t *testing.T) {
	t.Parallel()
	var n plainCounts
	seeds.Run(t, 0, 2000, func(seed uint64) {
		if err := plainLists(seed, clientPlants{}, &n); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
	t.Logf("%+v", n)
}

// A device's older client goes on beside the one that took over what it knew of the made PGs. Neither's writes may show in
// the other's lists.
func TestAClientThatInheritsSharesNoList(t *testing.T) {
	h := newTClient(t, stopped())
	h.write(1, offIn(0), []byte("the old one's"))
	h.write(2, offIn(1), []byte("the old one's"))
	h.updates()
	next := newTClient(t, Table{})
	next.c = NewClient(ClientConfig{Session: 4, Incarnation: 1, IDBase: 1 << 40})
	next.c.InheritMade(h.c)
	for d := uint32(1); d <= 3; d++ {
		next.c.SetAddr(d, core.NodeID{Node: d - 1})
	}
	next.c.SetTable(&next.ctx, stopped(), &next.out)
	next.take()
	next.write(1, offIn(1), []byte("the new one's"))
	us, _ := next.updates()
	if len(us) != 1 || us[0].Oldest != uint64(us[0].ID) || h.c.Pending() != 2 || h.c.waiting != 0 {
		t.Fatalf("the new client sent %+v, want one that names itself as the oldest; the old one has %d pending", us, h.c.Pending())
	}
	h.ok()
	if g := &h.c.made[0].pgs[1]; g.newest != 2 {
		t.Fatalf("the old client's list ends at link %d, want 2", g.newest)
	}
}
