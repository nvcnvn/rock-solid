package looptest

import (
	"encoding/binary"
	"fmt"
	"os"
	"runtime/debug"
	"slices"
	"strconv"
	"testing"

	"go.etcd.io/raft/v3/raftpb"

	"github.com/nvcnvn/rock-solid/internal/chunkstore/storetest"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// walk is a random order of the steps around a failed checkpoint on one disk, over the real store,
// log, host and replicas: a checkpoint asked for, room taken away and given back, entries, a
// snapshot, chunk writes, and a crash, each followed by any number of the scheduler's steps, not by
// a settle. Replica 0 is a voter alone on the other loop, which takes Txns; replica 1, on the disk's
// loop, a voter of three whose leader the test plays. The mail to each replica and the replies of
// each may be held back, in order, for as long as the walk likes.
type walk struct {
	*metaFollower
	rnd    *core.Rand
	noRoom bool
	// snaps are the snapshots the leader sent, each holding one key naming its index.
	snaps        []uint64
	mails        [2][]raftshard.Mail
	backs        [2][]loop.Reply
	slowM, slowR [2]bool
	// cps is the checkpoints that failed, each with a number, for a reply to be late to.
	n             walkCounts
	flushCP       [2]uint64
	failedCP      [2]map[uint64]bool
	oldShard      [2]any
	firstFail     bool
	base          uint64
	lastFlushBase uint64
	used          uint64
	path          []string
	// inStep counts the asks for a flush since the scheduler's last step or the walk's last call.
	inStep int
}

type walkCounts struct {
	Begun, Failed, FailedAfterRun, Ended, Late, SameBase, Snaps, SnapBehindFrozen, InPlace, Crashes, CrashFull, CrashInFlush, CrashAfterFail, AckedAfterFail, Lives, Near, FrozenLeft int
}

func (c *walkCounts) add(o walkCounts) {
	c.Begun += o.Begun
	c.Failed += o.Failed
	c.FailedAfterRun += o.FailedAfterRun
	c.Ended += o.Ended
	c.Late += o.Late
	c.SameBase += o.SameBase
	c.Snaps += o.Snaps
	c.SnapBehindFrozen += o.SnapBehindFrozen
	c.InPlace += o.InPlace
	c.Crashes += o.Crashes
	c.CrashFull += o.CrashFull
	c.CrashInFlush += o.CrashInFlush
	c.CrashAfterFail += o.CrashAfterFail
	c.AckedAfterFail += o.AckedAfterFail
	c.Lives += o.Lives
	c.Near += o.Near
	c.FrozenLeft += o.FrozenLeft
}

func snapKey(i uint64) []byte { return []byte(fmt.Sprintf("\x01snap%06d", i)) }

func newWalk(t *testing.T, seed uint64) *walk {
	cfg := smallSegments()
	cfg.Log.MaxReplayBytes = 32 * core.BlockSize
	w := &walk{rnd: core.NewRand(seed)}
	sh := &metaShards{t: t, cfg: cfg, on: []int{0, 1}, trio: true, solo: true}
	w.metaFollower = &metaFollower{sh.format(), 1}
	w.failedCP = [2]map[uint64]bool{{}, {}}
	w.hooks()
	w.r.Settle()
	w.tick0()
	return w
}

func (w *walk) hooks() {
	w.r.Mail = func(m *raftshard.Mail) {
		i := int(m.Loop)
		switch m.Kind {
		case raftshard.MailFlush:
			w.n.Begun++
			if w.inStep++; w.inStep == 200 {
				l := w.r.S.Log()
				w.t.Fatalf("a pass of the loop does not end: 200 asks for a flush in it, %d items queued, %d rounds in flight, stalled %v", l.Queued(), l.InFlight(), l.Stalled())
			}
			w.flushCP[i] = m.Base
			if l := w.lg.Log(); l != nil && i == 0 {
				if l.DurableLSN() == w.lastFlushBase {
					w.n.SameBase++
				}
				w.lastFlushBase = l.DurableLSN()
			}
		case raftshard.MailFlushFailed:
			w.n.Failed++
			w.firstFail = true
			w.failedCP[i][w.flushCP[i]] = true
			if s := w.reps[i].a.Shard(); s != nil && !s.State().Tree().Frozen() {
				w.n.FailedAfterRun++
			} else if s != nil {
				w.n.FrozenLeft++
			}
		case raftshard.MailCheckpointed:
			w.n.Ended++
		}
		if w.slowM[i] || len(w.mails[i]) > 0 {
			w.mails[i] = append(w.mails[i], *m)
			return
		}
		w.mail(m)
	}
	w.heard = func(r loop.Reply) bool {
		i := int(r.Owner - metaOwner(0))
		if w.slowR[i] || len(w.backs[i]) > 0 {
			w.backs[i] = append(w.backs[i], r)
			return true
		}
		return false
	}
}

// tick0 has replica 0 lead; replica 1 never ticks, as its leader is the test's.
func (w *walk) tick0() {
	for n := 0; ; n++ {
		s := w.reps[0].a.Shard()
		if s != nil && s.Raft().Leader() == 1 {
			break
		}
		if n == 1_000_000 {
			w.t.Fatalf("replica 0 never led: %v", w.reps[0].a.Err())
		}
		if n%1000 == 0 && s != nil {
			w.campaign = true
			w.loops[0].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaRaftTimer})
		}
		w.s.Step()
	}
	w.campaign = false
}

func (w *walk) say(f string, a ...any) {
	w.path = append(w.path, fmt.Sprintf(f, a...))
	if os.Getenv("WALK_SAY") != "" {
		fmt.Printf(f+"\n", a...)
	}
}

func (w *walk) steps(k uint64) {
	for range k {
		w.inStep = 0
		if !w.s.Step() {
			return
		}
	}
}

func (w *walk) poke() {
	for i := range w.loops {
		w.loops[i].Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: metaTxnTimer, IO: 60})
	}
}

// give hands over up to k held mails or replies of replica i.
func (w *walk) give(i int, k int) {
	for ; k > 0 && len(w.mails[i]) > 0; k-- {
		m := w.mails[i][0]
		w.mails[i] = w.mails[i][1:]
		w.mail(&m)
	}
	for ; k > 0 && len(w.backs[i]) > 0; k-- {
		r := w.backs[i][0]
		w.backs[i] = w.backs[i][1:]
		if r.Kind == loop.ReplyPiece && w.failedCP[i][r.LSN] {
			w.n.Late++
		}
		w.reply(r)
	}
}

func (w *walk) room(on bool) {
	w.noRoom = !on
	w.r.S.Log().SetNoRoom(!on)
}

func (w *walk) entries() {
	a := w.reps[1].a
	if a.Shard() == nil || a.Err() != nil {
		return
	}
	// The leader sends from what the follower holds, as after a rejection: an index it used once always
	// stands for the same state, so past a snapshot the follower lacks it sends that one again.
	last, _ := a.Storage().LastIndex()
	if last < w.last && w.acked < w.last && !a.Shard().Raft().Flushing() {
		if k := len(w.snaps); k > 0 && w.snaps[k-1] > last {
			w.sendSnapshot(w.snaps[k-1])
			w.last = w.snaps[k-1]
			return
		}
		w.last = max(last, w.acked)
	}
	logTerm := min(w.last, 2)
	w.post(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: logTerm, Index: w.last, Commit: w.last, Entries: []raftpb.Entry{{Term: 2, Index: w.last + 1}, {Term: 2, Index: w.last + 2}}})
	w.last += 2
	w.used = max(w.used, w.last)
	if w.rnd.Below(2) == 0 {
		w.post(raftpb.Message{Type: raftpb.MsgApp, From: 2, Term: 2, LogTerm: 2, Index: w.last, Commit: w.last})
	}
}

func (w *walk) snapshot() {
	w.used = max(w.used, w.last) + 3
	w.last = w.used
	w.snaps = append(w.snaps, w.last)
	w.n.Snaps++
	if s := w.reps[1].a.Shard(); s != nil && s.State().Tree().Frozen() {
		w.n.SnapBehindFrozen++
	}
	w.sendSnapshot(w.last)
}

func (w *walk) sendSnapshot(at uint64) {
	k := snapKey(at)
	data := append(binary.AppendUvarint([]byte{1}, uint64(len(k))), k...)
	data = append(binary.AppendUvarint(data, 1), 'x')
	w.post(raftpb.Message{Type: raftpb.MsgSnap, From: 2, Term: 2, Snapshot: &raftpb.Snapshot{Data: data,
		Metadata: raftpb.SnapshotMetadata{Index: at, Term: 2, ConfState: raftpb.ConfState{Voters: []uint64{1, 2, 3}}}}})
}

func (w *walk) txns(k int) {
	rep := w.reps[0]
	if rep.a.Shard() == nil || rep.a.Err() != nil || rep.a.Shard().Raft().Leader() != 1 {
		return
	}
	for range k {
		rep.next++
		rep.keys[rep.next] = []byte(fmt.Sprintf("\x01k%06d", rep.next))
		rep.pending = append(rep.pending, rep.next)
	}
}

// chunkWrite sends a write, half the time one that waits for a pass of the loop to end, as those that
// reach the store within a pass do.
func (w *walk) chunkWrite() {
	if w.rnd.Below(2) == 0 {
		w.r.S.Log().Hold()
	}
	w.r.Write(storetest.Chunk(uint32(1+w.rnd.Below(3))), 0, storetest.Fill(core.BlockSize*int(1+w.rnd.Below(3)), 7), 0)
}

// near takes, in order, most of the steps of one of the orders that lost something before, with any
// number of the scheduler's steps between them.
func (w *walk) near() {
	i := int(w.rnd.Below(2))
	ask := func() { w.r.S.RemoteFull(); w.chunkWrite() }
	full, free := func() { w.room(false) }, func() { w.room(true) }
	more := func() { w.entries(); w.txns(2) }
	slow, prompt := func() { w.slowR[i] = true }, func() { w.slowR[i] = false; w.give(i, 1000) }
	orders := [][]func(){
		{more, ask, full, free, more, ask, w.chunkWrite, w.crash},
		{more, ask, full, free, w.snapshot, ask, w.chunkWrite, w.crash},
		{more, ask, full, free, w.snapshot, ask, w.chunkWrite, w.chunkWrite, w.crash},
		{more, slow, ask, full, free, more, ask, func() { w.give(i, 1) }, func() { w.give(i, 1) }, w.chunkWrite, prompt},
		{more, slow, ask, func() { w.give(i, 2) }, full, free, w.chunkWrite, func() { w.give(i, 1) }, func() { w.give(i, 1) }, prompt, w.crash},
		{more, ask, full, more, w.chunkWrite, w.chunkWrite, free, ask, w.crash},
	}
	// The word of replica i that it wrote all it has is held back while the checkpoint fails on the
	// other's piece, and comes once the next one, begun with a write waiting, has asked for more.
	other := 1 - i
	word := func() {
		for range 40 {
			b := w.backs[i]
			if len(b) > 0 && b[0].Kind == loop.ReplyPiece && len(b[0].Data) == 0 {
				return
			}
			w.give(i, 1)
			w.poke()
			w.steps(40)
		}
	}
	waiting := func() {
		w.r.S.RemoteFull()
		w.r.S.Log().Hold()
		w.r.Write(storetest.Chunk(1), 0, storetest.Fill(core.BlockSize, 7), 0)
	}
	orders = append(orders, []func(){more, func() { w.slowR = [2]bool{true, true} }, ask, word, full,
		func() { w.slowR[other] = false; w.give(other, 1000) }, free, waiting, func() { w.give(i, 1) }, prompt, w.chunkWrite, w.crash})
	k := w.rnd.Below(uint64(len(orders)))
	w.say("near %d of %d", k, i)
	w.n.Near++
	for _, f := range orders[k] {
		if w.rnd.Below(8) == 0 {
			continue
		}
		f()
		w.inStep = 0
		w.poke()
		w.steps([]uint64{0, 3, 10, 30, 100, 2000}[w.rnd.Below(6)])
	}
}

// keeps fails the walk if a replica's tree keeps a piece in a segment the log counts none in.
func (w *walk) keeps() {
	log := w.r.S.Log()
	for i, rep := range w.reps {
		if rep.a.Shard() == nil || rep.a.Err() != nil {
			continue
		}
		for _, ref := range rep.a.Shard().State().Tree().Pieces(nil) {
			if !log.HoldsPiece(ref.Segment) {
				w.t.Fatalf("the log counts no piece in segment %d, though replica %d keeps one there", ref.Segment, i)
			}
		}
	}
}

func (w *walk) op() {
	defer w.keeps()
	if w.rnd.Below(6) == 0 {
		w.near()
		return
	}
	acked := w.acked
	switch x := w.rnd.Below(24); {
	case x < 4:
		w.say("ask")
		w.r.S.RemoteFull()
	case x < 6:
		w.room(w.noRoom)
		w.say("room %v", !w.noRoom)
	case x < 10:
		w.say("entries after %d", w.last)
		w.entries()
	case x < 11:
		w.snapshot()
		w.say("snapshot %d", w.last)
	case x < 14:
		w.say("txns")
		w.txns(1 + int(w.rnd.Below(4)))
	case x < 17:
		w.say("write")
		w.chunkWrite()
	case x < 20 && os.Getenv("WALK_PROMPT") != "":
		w.say("prompt")
	case x < 19:
		i := int(w.rnd.Below(2))
		w.slowR[i] = !w.slowR[i]
		w.say("replies of %d slow %v", i, w.slowR[i])
	case x < 20:
		i := int(w.rnd.Below(2))
		w.slowM[i] = !w.slowM[i]
		w.say("mail to %d slow %v", i, w.slowM[i])
	default:
		i, k := int(w.rnd.Below(2)), int(1+w.rnd.Below(4))
		w.say("give %d of %d", k, i)
		w.give(i, k)
	}
	w.inStep = 0
	w.poke()
	for i, rep := range w.reps {
		if s := rep.a.Shard(); s != nil && w.oldShard[i] != nil && w.oldShard[i] != any(s) {
			w.n.InPlace++
			w.say("replica %d started again", i)
		}
		if s := rep.a.Shard(); s != nil {
			w.oldShard[i] = s
		}
	}
	switch w.rnd.Below(4) {
	case 0:
	case 1:
		w.steps(w.rnd.Below(6))
	case 2:
		w.steps(w.rnd.Below(60))
	case 3:
		w.steps(2000)
	}
	if w.firstFail && w.acked > acked {
		w.n.AckedAfterFail++
	}
}

// alive has the disk room again and every held message delivered: a checkpoint ends, and both
// replicas run and take new entries, within a few writes.
func (w *walk) alive() {
	w.n.Lives++
	w.room(true)
	w.slowM, w.slowR = [2]bool{}, [2]bool{}
	for range 40 {
		for i := range w.reps {
			w.give(i, 1000)
		}
		w.inStep = 0
		w.poke()
		w.r.Settle()
	}
	w.running("with room again")
	log := w.r.S.Log()
	was := log.Manifest().LSN
	for n := 0; log.Manifest().LSN == was; n++ {
		if n == 6 {
			w.t.Fatalf("no checkpoint ended in %d writes with %d segments free", n, log.FreeSegments())
		}
		w.inStep = 0
		w.r.S.RemoteFull()
		w.write()
		w.poke()
		w.r.Settle()
	}
	for n := 0; w.acked < w.last || n == 0; n++ {
		if n == 20 {
			w.t.Fatalf("replica 1 acknowledged %d of %d with room again", w.acked, w.last)
		}
		w.entries()
		w.write()
		w.r.Settle()
	}
	// A replica started again in place leads again once its clock ran.
	w.tick0()
	w.r.Settle()
	rep := w.reps[0]
	first := rep.next + 1
	w.txns(1)
	w.poke()
	w.r.Settle()
	if err, ok := rep.answers[first]; !ok || err != nil {
		w.t.Fatalf("replica 0 answered a Txn %v, %v with room again; full %v", ok, err, slices.Contains(rep.refused, first))
	}
	w.holds("with room again")
	w.leaks()
	w.say("alive")
}

// leaks fails the walk if the log goes on counting a run piece that no tree keeps, over checkpoints
// enough to report it dead.
func (w *walk) leaks() {
	var leaked []disklog.BlobRef
	for range 12 {
		w.inStep = 0
		w.r.S.RemoteFull()
		w.write()
		w.poke()
		w.r.Settle()
		kept := map[disklog.BlobRef]bool{}
		pieces := w.r.S.Index().Tree().Pieces(nil)
		for _, rep := range w.reps {
			pieces = rep.a.Shard().State().Tree().Pieces(pieces)
		}
		for _, ref := range pieces {
			ref.Block = 0
			kept[ref] = true
		}
		leaked = slices.DeleteFunc(w.r.S.Log().ReviewPieces(), func(ref disklog.BlobRef) bool { return kept[ref] })
		if len(leaked) == 0 {
			return
		}
	}
	w.t.Fatalf("the log counts %d run pieces live that no tree keeps", len(leaked))
}

func (w *walk) running(when string) {
	for i, rep := range w.reps {
		if rep.a.Err() != nil || rep.a.Shard() == nil {
			w.t.Fatalf("%s: replica %d runs %v, its error %v", when, i, rep.a.Shard() != nil, rep.a.Err())
		}
	}
}

// holds checks the replicas' states against what they answered and acknowledged.
func (w *walk) holds(when string) {
	rep := w.reps[0]
	tree := rep.a.Shard().State().Tree()
	for tok, key := range rep.keys {
		if err, ok := rep.answers[tok]; ok && err == nil {
			if _, ok := tree.Get(key); !ok {
				w.t.Fatalf("%s: replica 0 lost Txn %d, which it answered", when, tok)
			}
		}
	}
	a := w.reps[1].a
	last, _ := a.Storage().LastIndex()
	if last < w.acked {
		w.t.Fatalf("%s: replica 1 acknowledged %d and holds %d", when, w.acked, last)
	}
	applied, newest := a.Shard().State().Applied(), uint64(0)
	for _, s := range w.snaps {
		if s <= applied {
			newest = s
		}
	}
	for _, s := range w.snaps {
		if _, ok := a.Shard().State().Tree().Get(snapKey(s)); ok != (s == newest) {
			w.t.Fatalf("%s: replica 1 at %d holds the key of snapshot %d: %v, its newest is %d", when, applied, s, ok, newest)
		}
	}
}

func (w *walk) crash() {
	w.n.Crashes++
	if w.noRoom {
		w.n.CrashFull++
	}
	if w.firstFail {
		w.n.CrashAfterFail++
	}
	if w.r.S.Log().Stalled() || len(w.mails[0])+len(w.mails[1])+len(w.backs[0])+len(w.backs[1]) > 0 {
		w.n.CrashInFlush++
	}
	w.say("crash with %d acknowledged", w.acked)
	w.sd.Crash(w.rnd)
	w.mails, w.backs, w.slowM, w.slowR = [2][]raftshard.Mail{}, [2][]loop.Reply{}, [2]bool{}, [2]bool{}
	w.noRoom, w.firstFail, w.oldShard = false, false, [2]any{}
	w.failedCP = [2]map[uint64]bool{{}, {}}
	w.r.Reopen()
	w.r.Settle()
	w.running("after the crash")
	a := w.reps[1].a
	last, _ := a.Storage().LastIndex()
	if last < w.acked {
		w.t.Fatalf("after the crash: replica 1 acknowledged %d and holds %d", w.acked, last)
	}
	if k := len(w.snaps); k == 0 || w.snaps[k-1] <= last {
		w.last = last
	}
	w.tick0()
	w.r.Settle()
	w.holds("after the crash")
}

func (w *walk) run(ops int) {
	defer func() {
		if p := recover(); p != nil {
			w.t.Errorf("panic: %v\n%s", p, debug.Stack())
		}
		if w.t.Failed() {
			w.t.Logf("%v", w.path)
		}
	}()
	for k := range ops {
		w.op()
		w.running("while it runs")
		if k%12 == 11 {
			switch w.rnd.Below(3) {
			case 0:
				w.alive()
			case 1:
				w.crash()
			}
		}
	}
	w.crash()
	w.alive()
}

// review: every order the walk takes keeps what the replicas acknowledged and answered over each
// crash, no replica stops, and with room again each goes on. WALK_SEEDS and WALK_FIRST widen it.
func TestReviewAnyOrderAroundAFailedCheckpointLosesNothing(t *testing.T) {
	first, seeds := envInt("WALK_FIRST", 0), envInt("WALK_SEEDS", 60)
	var n walkCounts
	for s := range seeds {
		t.Run(strconv.Itoa(first+s), func(t *testing.T) {
			w := newWalk(t, uint64(first+s))
			defer func() { n.add(w.n) }()
			w.run(60)
		})
	}
	t.Logf("%d seeds: %+v", seeds, n)
}

func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return v
	}
	return def
}
