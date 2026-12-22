package meta

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
)

// newRestoredGroup is newGroup of a group a metadata restore made.
func newRestoredGroup(t *testing.T) *group {
	c := newGroup(t, 3, false)
	c.restored = true
	for i := range c.n {
		c.start(i)
	}
	return c
}

// open reports whether leader l serves clients, failing the test unless a write, a read, an export
// and an open are all answered or all refused as by a replica that leads nothing, with no volume's
// deletion reported and no purge or grace period run while they are refused.
func (c *group) open(l int) bool {
	c.t.Helper()
	c.renewLeases()
	c.heartbeat()
	var nl NotLeader
	refused := func(what string, err error) bool {
		c.t.Helper()
		if err == ErrGrace {
			return false
		}
		if err != nil && (!errors.As(err, &nl) || nl.Leader != 0) {
			c.t.Fatalf("%s was refused with %v", what, err)
		}
		return err != nil
	}
	var got []bool
	sv, s := NewServer(), c.n[l].s
	read := func(reg byte) error {
		rd := Read{Start: exportKey(0), End: PrefixEnd(exportKey(0)), Limit: 1, Reg: reg, Session: 1, Mount: 1}
		ctx := c.ctx(l)
		ev := core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 9}}
		if err := EncodeRead(ctx.Pool, s.group, 7, &rd, &ev.Msg); err != nil {
			c.t.Fatal(err)
		}
		acts := sv.ServeRead(&ctx, &ev, s, nil)
		var a ReadAnswer
		if len(acts) != 1 {
			c.t.Fatalf("a read got %d answers", len(acts))
		}
		if err := DecodeReadAnswer(ctx.Pool, &acts[0].Msg, &a); err != nil {
			c.t.Fatal(err)
		}
		return a.Err
	}
	got = append(got, refused("a read", read(RegNone)), refused("an open", read(RegOpen)))
	got = append(got, refused("an export", exportStep(c.t.(*testing.T), c, l, ExportRead{View: uint64(c.now)}).Err))
	got = append(got, sv.reg.own(s) == nil)
	t := ops(Put(attr(1, 9, 9), b("client's")))
	c.call(l, func(ctx *core.Context, out *Output) {
		got = append(got, refused("a write", s.Txn(ctx, &t, 1<<40, out)))
	})
	c.settle()
	if slices.Contains(got, !got[0]) || got[0] && len(s.Deleting(nil)) > 0 {
		c.t.Fatalf("refused read, open, export, ownership, write: %v; deletions reported: %v", got, s.Deleting(nil))
	}
	return !got[0]
}

// loadStep has leader l commit t of a load and returns its result.
func (c *group) loadStep(l int, t Txn, token uint64) Result {
	c.t.Helper()
	c.txn(l, t, token)
	c.settle()
	a := c.answer(l, token)
	if a.Err != nil {
		c.t.Fatalf("a load Txn was answered %v", a.Err)
	}
	return a.Result
}

// A group a restore made serves no client before its load's last Txn: not when it is empty, begun
// or half loaded, nor after another replica takes the lead, every replica restarts, or one that
// restored a snapshot of it leads. The last Txn opens it on every replica, for good; the load's
// Txns sent again after it, as after a lost answer, change nothing.
func TestAGroupARestoreMadeServesNobodyUntilItsLoadEnds(t *testing.T) {
	c := newRestoredGroup(t)
	const load, other = Load(7), Load(8)
	pairs := func(i int) Txn {
		return ops(load.Check(), Put(exportKey(i), b("restored")),
			Put(mustKey(&Key{Space: SpaceVolume, Volume: uint32(i) + 1, Tag: VolumeRecord}), AppendVolume(nil, &Volume{Pool: 1, Size: 1, Deleting: true})))
	}
	l := c.elect()
	closed := func(when string) {
		t.Helper()
		if c.open(l) {
			t.Fatalf("the group serves clients %s", when)
		}
	}
	closed("empty")
	if r := c.loadStep(l, load.Begin(), 1); !load.Began(&r) {
		t.Fatalf("the load's first Txn answered %+v", r)
	}
	closed("once its load began")
	if r := c.loadStep(l, load.Begin(), 2); !load.Began(&r) {
		t.Fatalf("the load's first Txn sent again answered %+v", r)
	}
	if r := c.loadStep(l, other.Begin(), 3); other.Began(&r) {
		t.Fatal("a second restore's load began in the same group")
	}
	idle := func() core.Tick {
		_, d := c.n[l].s.Restoring(c.now)
		return d
	}
	c.now += 60_000_000
	before := idle()
	c.loadStep(l, pairs(0), 4)
	if after := idle(); before < 60_000_000 || after >= before {
		t.Fatalf("the load counts as idle for %d us before one of its Txns and %d after", before, after)
	}
	closed("half loaded")
	if r := c.loadStep(l, other.End(), 10); other.Ended(&r) {
		t.Fatal("a second restore ended the first one's load")
	}
	closed("half loaded, once another restore tried to end its load")

	// behind has follower f miss what do proposes and take a snapshot of the leader's state instead.
	behind := func(f int, do func()) {
		c.cut[f] = true
		do()
		if err := c.n[l].st.Compact(c.n[l].s.Applied()); err != nil {
			t.Fatal(err)
		}
		c.cut[f] = false
		c.peerLost(l, f)
		c.heartbeat()
		if got, want := c.n[f].st.Base().Index, c.n[l].st.Base().Index; got != want {
			t.Fatalf("the follower's base is %d, not the snapshot's %d", got, want)
		}
	}
	f := (l + 1) % 3
	behind(f, func() { c.loadStep(l, pairs(1), 5) })
	if on, _ := c.n[f].s.Restoring(c.now); !on {
		t.Fatal("a replica that restored a snapshot of a half-loaded group counts it as loaded")
	}
	old := l
	c.cut[old] = true
	l = c.elect()
	closed("half loaded, under a new leader")
	c.cut[old] = false
	c.heartbeat()
	c.start(l)
	l = c.elect()
	closed("half loaded, after its leader restarted")

	f = (l + 1) % 3
	behind(f, func() {
		if r := c.loadStep(l, load.End(), 6); !load.Ended(&r) {
			t.Fatalf("the load's last Txn answered %+v", r)
		}
	})
	if !c.open(l) || len(c.n[l].s.Deleting(nil)) != 2 {
		t.Fatalf("the group serves nobody once loaded, or reports deletions %v", c.n[l].s.Deleting(nil))
	}
	c.heartbeat()
	for i := range c.n {
		if on, _ := c.n[i].s.Restoring(c.now); on {
			t.Fatalf("replica %d still waits for the load", i)
		}
	}
	c.loadStep(l, ops(Put(exportKey(0), b("newer"))), 7)
	if r := c.loadStep(l, pairs(0), 8); r.FailedCheck != 0 {
		t.Fatalf("a load Txn sent again after the load ended answered %+v", r)
	}
	if r := c.loadStep(l, load.End(), 9); !load.Ended(&r) {
		t.Fatalf("the load's last Txn sent again answered %+v", r)
	}
	if v, _ := c.n[l].s.State().Tree().Get(exportKey(0)); !bytes.Equal(v, b("newer")) {
		t.Fatalf("a load Txn sent again put %q back", v)
	}
	c.start(l)
	l = c.elect()
	if !c.open(l) {
		t.Fatal("the loaded group serves nobody after a restart")
	}
}

// A group that a build from before loads were marked restored holds pairs and no load, and one no
// restore made may hold nothing: both serve.
func TestAGroupWithNoLoadToWaitForServes(t *testing.T) {
	c := newGroup(t, 3, false)
	l := c.elect()
	if !c.open(l) {
		t.Fatal("a new cluster's empty group serves nobody")
	}
	c.loadStep(l, ops(Put(exportKey(0), b("restored"))), 1)
	c.restored = true
	for i := range c.n {
		c.start(i)
	}
	if l = c.elect(); !c.open(l) {
		t.Fatal("a group an older build restored serves nobody")
	}
}

// A client paused shorter than its lease would come back under a live session, and hold locks and
// files the restored group knows nothing of: the restore waits until the session is fenced.
func TestARestoreWaitsForEverySessionToBeFenced(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	if s := r.start(core.NodeID{Node: 9}, 5); len(s) != 1 {
		t.Fatalf("the client's start answered %+v", s)
	}
	r.run(chunkstore.NodeDownAfter + StepInterval)
	r.answers()
	r.admin(1, Admin{Op: AdminRestore})
	r.run(StepInterval)
	if got := r.answers(); len(got[1]) != 1 || got[1][0].Refused == "" {
		t.Fatalf("a restore with a live session answered %+v", got)
	}
	r.run(DeadWait + StepInterval*5)
	r.answers()
	const above = hostGroup + 5
	r.admin(2, Admin{Op: AdminRestore, Above: above})
	r.run(StepInterval * 5)
	if got := r.answers(); len(got[2]) != 1 || got[2][0].Refused != "" {
		t.Fatalf("a restore once the session is fenced answered %+v", got)
	}
	if got := r.h.Control().ShardMap().Groups[1].ID; got != above+1 {
		t.Fatalf("the restore asked for groups above %d made group %d", above, got)
	}
}
