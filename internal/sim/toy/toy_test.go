package toy_test

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
	"github.com/nvcnvn/rock-solid/internal/sim/toy"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

const (
	ops   = 40
	steps = 3000
	// commitSeeds are the seeds every commit runs.
	commitSeeds = 100
	// quiet is the run's quiet period, past every retry deadline of the protocol.
	quiet = 100_000
)

func chaos() sim.Settings {
	set := sim.DefaultSettings()
	set.DropNum, set.DropDen = 1, 8
	set.CrashNum, set.CrashDen = 1, 300
	set.StaleNum, set.StaleDen = 1, 4
	return set
}

func run(seed uint64, set sim.Settings, bug toy.Bug) (*toy.Cluster, error) {
	c := toy.NewCluster(seed, set, ops, bug)
	return c, c.Run(steps)
}

// Under RS_SWEEP_CANARY the run plants a bug, so that the seed sweep's weekly canary fails (scripts/sweep-canary.sh).
func TestTheFixedProtocolKeepsEveryAcknowledgedWrite(t *testing.T) {
	bug := toy.NoBug
	if os.Getenv("RS_SWEEP_CANARY") != "" {
		bug = toy.AckBeforeReplica
	}
	acked, crashes, ran := 0, uint64(0), 0
	seeds.Run(t, 0, commitSeeds, func(seed uint64) {
		ran++
		c, err := run(seed, chaos(), bug)
		if err == nil {
			err = c.Settle(steps, quiet)
		}
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		acked += c.Acked()
		b := c.Boots()
		crashes += b[0] + b[1] + b[2] - toy.Nodes
	})
	if ran >= commitSeeds && (acked < ran*ops*3/4 || crashes < uint64(ran)) {
		t.Fatalf("%d writes acknowledged and %d crashes over %d seeds", acked, crashes, ran)
	}
}

// A write whose acknowledgment never comes fails the run once its faults stop and its quiet period runs.
func TestADroppedAnswerFailsTheRun(t *testing.T) {
	if !seeds.Catch(t, nil, 0, seeds.For(306, 1000), func(seed uint64) (bool, error) {
		c := toy.NewCluster(seed, chaos(), ops, toy.NoBug)
		c.Calls().Drop = 1
		err := c.Run(steps)
		if err != nil {
			t.Fatal(err)
		}
		err = c.Settle(steps, quiet)
		return err != nil && strings.Contains(err.Error(), "unanswered"), err
	}) {
		t.Fatal("no run with an answer dropped failed for it")
	}
}

func TestEachPlantedBugIsFoundAndItsSeedReplays(t *testing.T) {
	for _, p := range []struct {
		bug toy.Bug
		n   int
	}{{toy.AckBeforeReplica, 1}, {toy.IgnoreEpoch, seeds.For(19, 1000)}} {
		bug, seed := p.bug, uint64(0)
		var first error
		if !seeds.Catch(t, nil, 0, p.n, func(s uint64) (bool, error) {
			seed = s
			_, first = run(s, chaos(), bug)
			return first != nil, first
		}) {
			t.Fatalf("bug %d: no seed trips the invariant", bug)
		}
		var lost *toy.LostWriteError
		if !errors.As(first, &lost) {
			t.Fatalf("bug %d seed %d: %v", bug, seed, first)
		}
		a, errA := run(seed, chaos(), bug)
		b, errB := run(seed, chaos(), bug)
		if err := sim.CompareTraces(a.Scheduler().Trace(), b.Scheduler().Trace()); err != nil {
			t.Fatalf("bug %d seed %d replays differently: %v", bug, seed, err)
		}
		if errA == nil || errB == nil || errA.Error() != first.Error() || errB.Error() != first.Error() {
			t.Fatalf("bug %d seed %d failed with %v, then %v and %v", bug, seed, first, errA, errB)
		}
		if _, err := run(seed, chaos(), toy.NoBug); err != nil {
			t.Fatalf("seed %d fails the fixed protocol too: %v", seed, err)
		}
		t.Logf("bug %d: seed %d, %v", bug, seed, first)
	}
}

func TestAStaleReplyNeedsAPrimaryCrash(t *testing.T) {
	set := chaos()
	set.CrashNum, set.CrashDen = 0, 0
	seeds.Run(t, 0, commitSeeds, func(seed uint64) {
		if _, err := run(seed, set, toy.IgnoreEpoch); err != nil {
			t.Fatalf("seed %d with no crashes: %v", seed, err)
		}
	})
}

func TestTheHistoryHoldsEveryWriteAndOnlyAcknowledgedOnesComplete(t *testing.T) {
	incomplete := 0
	seeds.Run(t, 0, 20, func(seed uint64) {
		c, err := run(seed, chaos(), toy.NoBug)
		if err != nil {
			t.Fatal(err)
		}
		done := 0
		for i, op := range c.History().Ops() {
			if op.Input[0] != uint64(i+1) || op.Client != 0 {
				t.Fatalf("seed %d op %d: %+v", seed, i, op)
			}
			if !op.Done {
				incomplete++
				continue
			}
			done++
			if op.Complete < op.Invoke {
				t.Fatalf("seed %d op %d completes before it starts: %+v", seed, i, op)
			}
		}
		if done != c.Acked() {
			t.Fatalf("seed %d: %d complete, %d acknowledged", seed, done, c.Acked())
		}
	})
	if !seeds.Default() {
		return
	}
	if incomplete == 0 {
		t.Fatal("no write was left incomplete by a primary crash over 20 seeds")
	}
}

func TestTheMachineAllocatesNothingPerEvent(t *testing.T) {
	pool := sim.NewPool(64*core.BlockSize, 0)
	acks := 0
	client := core.NodeID{Node: 3}
	primary := toy.New(core.NewRand(1), toy.Config{Self: core.NodeID{}, Peers: []core.NodeID{{Node: 1}, {Node: 2}}, Epoch: 1, Client: client})
	replica := toy.New(core.NewRand(2), toy.Config{Self: core.NodeID{Node: 1}})
	ctx := core.Context{Now: 1000, Pool: pool}
	out := make([]core.Action, 0, 16)
	value := uint64(0)
	cycle := func() {
		value++
		out = primary.Propose(&ctx, value, out[:0])
		write, fsync, send := out[0], out[1], out[2]
		ctx.Now += 1000
		out = primary.OnEvent(&ctx, &core.Event{Kind: core.EvTimer, Timer: toy.RetryTimer}, out[:0])
		out = primary.OnEvent(&ctx, &core.Event{Kind: core.EvDiskDone, IO: write.IO}, out[:0])
		out = primary.OnEvent(&ctx, &core.Event{Kind: core.EvDiskDone, IO: fsync.IO}, out[:0])
		out = replica.OnEvent(&ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{}, Msg: send.Msg}, out[:0])
		rw, rf := out[0].IO, out[1].IO
		out = replica.OnEvent(&ctx, &core.Event{Kind: core.EvDiskDone, IO: rw}, out[:0])
		out = replica.OnEvent(&ctx, &core.Event{Kind: core.EvDiskDone, IO: rf}, out[:0])
		reply := out[0]
		if reply.Kind != core.ActNetSend || trace.Msg(reply.Msg.Body[0]) != trace.MsgWriteReply {
			t.Fatalf("replica emitted %+v", out)
		}
		out = primary.OnEvent(&ctx, &core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: 1}, Msg: reply.Msg}, out[:0])
		for _, a := range out {
			if a.Kind == core.ActNetSend && a.Reply && a.Peer == client {
				acks++
			}
		}
	}
	cycle()
	if got := testing.AllocsPerRun(100, cycle); got != 0 {
		t.Fatalf("%v allocations per write's events", got)
	}
	if acks != 102 || primary.Pending() != 0 || pool.Live() != 0 {
		t.Fatalf("%d acknowledged, %d pending, %d buffers live", acks, primary.Pending(), pool.Live())
	}
}

func TestMessagesRoundTripAndMalformedOnesAreIgnored(t *testing.T) {
	m := toy.Msg(trace.MsgWrite, 3, 5, 7)
	if m.Len != 25 || !bytes.Equal(m.Inline()[:9], []byte{byte(trace.MsgWrite), 3, 0, 0, 0, 0, 0, 0, 0}) {
		t.Fatalf("write %v", m.Inline())
	}
	if r := toy.Msg(trace.MsgWriteReply, 3, 5, 7); r.Len != 17 {
		t.Fatalf("reply of %d bytes", r.Len)
	}
	replica := toy.New(core.NewRand(1), toy.Config{Self: core.NodeID{Node: 1}})
	ctx := core.Context{Now: 1000, Pool: sim.NewPool(core.BlockSize, 0)}
	short := m
	short.Len = 24
	for _, bad := range []core.Msg{short, toy.Msg(trace.MsgWriteReply, 3, 5, 0), {}} {
		if out := replica.OnEvent(&ctx, &core.Event{Kind: core.EvNetRecv, Msg: bad}, nil); len(out) != 0 {
			t.Fatalf("%v gave %+v", bad.Inline(), out)
		}
	}
}

func FuzzMachineRecv(f *testing.F) {
	for _, m := range []core.Msg{toy.Msg(trace.MsgWrite, 1, 2, 3), toy.Msg(trace.MsgWriteReply, 1, 2, 0)} {
		f.Add(m.Inline())
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		var msg core.Msg
		if msg.SetInline(body) != nil {
			return
		}
		ctx := core.Context{Now: 1000, Pool: sim.NewPool(4*core.BlockSize, 0)}
		primary := toy.New(core.NewRand(1), toy.Config{Peers: []core.NodeID{{Node: 1}}, Epoch: 1})
		primary.Propose(&ctx, 1, nil)
		replica := toy.New(core.NewRand(2), toy.Config{Self: core.NodeID{Node: 1}})
		ev := core.Event{Kind: core.EvNetRecv, Msg: msg}
		write := len(body) == 25 && trace.Msg(body[0]) == trace.MsgWrite
		if out := replica.OnEvent(&ctx, &ev, nil); len(out) != 0 && !write {
			t.Fatalf("replica answered %v with %+v", body, out)
		}
		if out := primary.OnEvent(&ctx, &ev, nil); len(out) != 0 && !write {
			t.Fatalf("primary answered %v with %+v", body, out)
		}
	})
}
