package fsclient

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	deadByte, growerByte, otherByte = 0xdd, 0xaa, 0xbb
	gapFrom, gapTo                  = 8192, 12288
)

// gapCase is what goes on beside a grower's write past a dead client's bytes: another client's write of
// otherLen bytes at otherAt, 0 for none, whose steps come first and which does not fsync with idle set, that client's
// death, a new purger, and the loss of the answer to a settle.
type gapCase struct {
	name              string
	otherAt, otherLen uint64
	idle, dies        bool
	changes, loses    bool
}

// gapNode is one live client of a gapOrder, which writes and then fsyncs.
type gapNode struct {
	*mount
	ino, fh, off, n uint64
	fill            byte
	call            uint64
	synced, dead    bool
	landed          []func()
	answered        bool
}

func (n *gapNode) start() {
	n.call = n.write(n.ino, n.fh, n.off, bytes.Repeat([]byte{n.fill}, int(n.n)))
}

// gapOrder is one order of a gapCase's steps: at each, picks says which of those that can come next does, the first
// once it ran out, and widths how many there were.
type gapOrder struct {
	gapCase
	picks, widths []int
	nodes         []*gapNode
	ino           uint64
	key           []byte
	// term is the purger's, asked says that it began its drain, mark the highest answer counted, oldPunch the
	// byte from which a purger that lost its term still has a punch in flight, 0 for none.
	term           uint64
	asked, punched bool
	mark, oldPunch uint64
	changed, lost  bool
	// spared says that a purge left the other client's bytes under its mark, kept that its own Txn raised the size
	// over them, look and wrote the steps at which the grower last looked and the other client's bytes last landed.
	spared, kept bool
	look, wrote  int
	broken       string
}

func (g *gapOrder) entry() (meta.Purge, bool) {
	kvs := g.nodes[0].scanNow(Read{Start: g.key, End: append(bytes.Clone(g.key), 0), Limit: 1})
	if len(kvs) == 0 {
		return meta.Purge{}, false
	}
	e, err := meta.DecodePurge(kvs[0].Value)
	if err != nil {
		g.nodes[0].t.Fatal(err)
	}
	return e, true
}

// shows checks what the file's size covers of the gap.
func (g *gapOrder) shows() {
	h, other := g.nodes[0], g.nodes[len(g.nodes)-1]
	b := h.data[g.ino]
	shown := b[gapFrom:max(gapFrom, min(gapTo, h.attr(g.ino).Size))]
	switch {
	case bytes.IndexByte(shown, deadByte) >= 0:
		g.broken = "the size covers a dead client's bytes"
	case other.dead && bytes.IndexByte(shown, otherByte) >= 0 && !g.spared && !g.kept && g.wrote < g.look:
		g.broken = "the size covers the bytes of a client that died before it answered the settle"
	}
}

func (g *gapOrder) punch(from uint64) {
	b := g.nodes[0].data[g.ino]
	clear(b[min(from, uint64(len(b))):])
}

// steps are the steps that can come next.
func (g *gapOrder) steps() (s []func()) {
	e, pending := g.entry()
	turn := slices.Clone(g.nodes)
	if g.idle {
		slices.Reverse(turn)
	}
	for _, n := range turn {
		if n.dead {
			continue
		}
		if len(n.landed) > 0 {
			s = append(s, func() { f := n.landed[0]; n.landed = n.landed[1:]; f(); n.serve() })
		}
		if i := slices.IndexFunc(n.reads, func(rd Read) bool { return !rd.Poll || !pending }); i >= 0 {
			s = append(s, func() { g.answerRead(n, i) })
		}
		if len(n.sent) > 0 {
			s = append(s, func() { g.land(n) })
		}
		if len(n.chunks) > 0 {
			s = append(s, func() {
				c := n.chunks[0]
				n.chunks = n.chunks[1:]
				if n == g.nodes[0] && c.Read {
					g.look = len(g.widths)
				} else if !c.Read && n != g.nodes[0] {
					g.wrote = len(g.widths)
				}
				n.answerChunk(c)
				n.serve()
			})
		}
	}
	counted := g.asked && !slices.ContainsFunc(g.nodes, func(n *gapNode) bool { return !n.dead && !n.answered })
	switch {
	case !pending:
	case !g.asked:
		s = append(s, g.drain)
	case counted && !g.punched:
		s = append(s, func() {
			g.punch(max(e.Start, g.mark))
			g.punched, g.oldPunch, g.spared = true, 0, g.spared || g.mark > gapFrom
		})
	case counted:
		s = append(s, func() {
			g.nodes[0].apply(&meta.Txn{Ops: []meta.Op{meta.Delete(g.key)}})
			g.asked, g.punched, g.mark = false, false, 0
		})
	}
	if g.changes && !g.changed && g.asked {
		s = append(s, func() {
			if counted && !g.punched {
				g.oldPunch, g.spared = max(e.Start, g.mark), g.spared || g.mark > gapFrom
			}
			g.changed, g.asked, g.punched, g.mark = true, false, false, 0
			g.term++
		})
	}
	if g.oldPunch != 0 {
		s = append(s, func() { g.punch(g.oldPunch); g.oldPunch = 0 })
	}
	if o := g.nodes[len(g.nodes)-1]; g.dies && !o.dead {
		s = append(s, func() { o.dead = true })
	}
	return s
}

func (g *gapOrder) drain() {
	g.asked = true
	for _, n := range g.nodes {
		n.answered = false
		if !n.dead {
			a := n.ask(g.ino)
			a.Term = g.term
			n.m.Drain(&n.ctx, a, &n.out)
			n.serve()
		}
	}
}

// answerRead answers n's read i. A drain's answer is counted here, and its reply heard at a later step.
func (g *gapOrder) answerRead(n *gapNode, i int) {
	rd := n.reads[i]
	n.reads = slices.Delete(n.reads, i, i+1)
	if rd.Reg != meta.RegDrained {
		n.answerRead(rd)
		n.serve()
		return
	}
	if rd.Term == g.term && g.asked && !n.answered {
		n.answered, g.mark = true, max(g.mark, rd.Mark)
	}
	kvs := append(n.scanNow(rd), n.scanNow(Read{Start: g.key, End: append(bytes.Clone(g.key), 0), Limit: 1})...)
	n.landed = append(n.landed, func() { n.m.ReadDone(&n.ctx, rd.Token, kvs, &n.out) })
}

// land applies n's next Txn, whose answer comes at a later step, or never.
func (g *gapOrder) land(n *gapNode) {
	s := n.sent[0]
	n.sent = n.sent[1:]
	r := n.apply(s.Txn)
	g.kept = g.kept || n != g.nodes[0] && n.attr(g.ino).Size > gapFrom
	g.shows()
	_, settles := g.entry()
	if g.loses && !g.lost && n == g.nodes[0] && settles && r.FailedCheck < 0 {
		g.lost = true
		n.landed = append(n.landed, func() { n.m.TxnDone(&n.ctx, s.Token, nil, fmt.Errorf("no answer"), &n.out) })
		return
	}
	n.landed = append(n.landed, func() { n.m.TxnDone(&n.ctx, s.Token, &r, nil, &n.out) })
}

// goesOn has each client whose call was answered make its next: a write that failed again, or the fsync.
func (g *gapOrder) goesOn() (done bool) {
	done = true
	for _, n := range g.nodes {
		if n.dead || n.synced && n.call == 0 {
			continue
		}
		if !n.replied(n.call) {
			done = false
			continue
		}
		errno, _ := n.reply(n.call)
		switch {
		case errno != 0 && !g.lost:
			g.broken = fmt.Sprintf("a call failed with errno %d", errno)
		case errno != 0:
			n.start()
		case n.synced, g.idle && n != g.nodes[0]:
			n.synced, n.call = true, 0
			continue
		default:
			n.synced, n.call = true, n.sync(fuseproto.OpFsync, n.ino, n.fh)
		}
		done = false
	}
	return done
}

func (g *gapOrder) run(t *testing.T, p plants) string {
	h := newMountOn(t, Config{}, sim.NewPool(4<<20, 1<<16))
	ino, fh := h.create(meta.RootInode, "f")
	h.ok(h.write(ino, fh, 0, pattern(4096)))
	h.ok(h.sync(fuseproto.OpFsync, ino, fh))
	g.ino, g.term = ino, 1
	g.key, _ = meta.AppendKey(nil, &meta.Key{Space: meta.SpaceFS, Volume: vol, Inode: ino >> meta.SeqBits << meta.SeqBits, Tag: meta.SlotPurge, ID: ino})
	other := otherNode(h)
	ofh := other.open(ino).Fh
	dead := otherNode(h)
	dead.m.cfg.Session = 9
	dead.ok(dead.write(ino, dead.open(ino).Fh, gapFrom, bytes.Repeat([]byte{deadByte}, gapTo-gapFrom)))
	h.m.plant = p
	g.nodes = []*gapNode{{mount: h, ino: ino, fh: fh, off: gapTo, n: 4096, fill: growerByte}}
	if g.otherLen > 0 {
		g.nodes = append(g.nodes, &gapNode{mount: other, ino: ino, fh: ofh, off: g.otherAt, n: g.otherLen, fill: otherByte})
	}
	for _, n := range g.nodes {
		n.held, n.heldLooks = true, true
		n.start()
	}
	for !g.goesOn() && g.broken == "" {
		s := g.steps()
		if len(s) == 0 || len(g.widths) > 500 {
			return "the calls never end"
		}
		i := 0
		if len(g.widths) < len(g.picks) {
			i = g.picks[len(g.widths)]
		}
		g.widths = append(g.widths, len(s))
		s[i]()
	}
	b := h.data[ino]
	last := g.nodes[len(g.nodes)-1]
	switch {
	case g.broken != "":
		return g.broken
	case h.attr(ino).Size < gapTo+4096 || !bytes.Equal(b[gapTo+1024:gapTo+4096], bytes.Repeat([]byte{growerByte}, 3072)):
		return "the grower's own bytes are gone"
	case last != g.nodes[0] && !last.dead && !bytes.Equal(b[last.off:last.off+last.n], bytes.Repeat([]byte{otherByte}, int(last.n))):
		return "a live client's bytes are gone"
	}
	return ""
}

// gapOrders runs every order of c that departs at most turns times from the first step that can come next, and
// returns how many there are, how many leave the bytes of a client that died later, and the first that breaks a rule.
func gapOrders(t *testing.T, c gapCase, turns int, p plants) (n, spared int, broken string) {
	for todo := [][]int{nil}; len(todo) > 0 && broken == ""; n++ {
		picks := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		g := &gapOrder{gapCase: c, picks: picks}
		if broken = g.run(t, p); broken != "" {
			broken = fmt.Sprintf("%s, picks %v", broken, picks)
		}
		if g.spared && !g.kept && g.nodes[len(g.nodes)-1].dead {
			spared++
		}
		left := turns
		for _, i := range picks {
			if i > 0 {
				left--
			}
		}
		if left == 0 {
			continue
		}
		for at := len(picks); at < len(g.widths); at++ {
			for i := 1; i < g.widths[at]; i++ {
				todo = append(todo, append(append(slices.Clone(picks), make([]int, at-len(picks))...), i))
			}
		}
	}
	return n, spared, broken
}

var gapCases = []gapCase{
	{name: "alone"},
	{name: "alone, a new purger", changes: true},
	{name: "alone, a settle's answer lost", loses: true},
	{name: "a write below them", otherAt: 4096, otherLen: 2048},
	{name: "a write over some of them", otherAt: gapFrom, otherLen: 1024},
	{name: "a write past them, which settles too", otherAt: gapTo, otherLen: 1024},
	{name: "a write over some of them, a new purger", otherAt: gapFrom, otherLen: 1024, idle: true, changes: true},
	{name: "a write over some of them by a client that dies", otherAt: gapFrom, otherLen: 1024, dies: true},
	{name: "an unsynced write over some of them by a client that dies", otherAt: gapFrom, otherLen: 1024, idle: true, dies: true},
	{name: "a write past them by a client that dies, a new purger", otherAt: gapTo, otherLen: 1024, dies: true, changes: true},
}

// A client died and left bytes past the file's size. Another writes past them and fsyncs, while a third writes there
// too, or dies, while the purger changes, or while the answer to the settle is lost or late. In each order the bytes
// are gone by the Txn that raises the size over them. Those of the third client may show if it died after it answered
// the settle, or wrote after the grower looked, and not if it died before.
func TestADeadClientsBytesAreGoneBeforeAnySizeCoversThem(t *testing.T) {
	for _, c := range gapCases {
		n, spared, broken := gapOrders(t, c, 2, plants{})
		if broken != "" {
			t.Errorf("%s: %s", c.name, broken)
		}
		t.Logf("%s: %d orders, %d spare a client that died later", c.name, n, spared)
	}
	for name, p := range map[string]plants{"unsettled": {unsettled: true}, "extendOverPurge": {extendOverPurge: true}} {
		if _, _, broken := gapOrders(t, gapCases[0], 2, p); broken == "" {
			t.Errorf("planted %s: no order shows the dead client's bytes", name)
		} else {
			t.Logf("planted %s: %s", name, broken)
		}
	}
}
