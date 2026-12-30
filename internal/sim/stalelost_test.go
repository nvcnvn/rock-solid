package sim_test

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
)

// A link breaks while its node stands still. Once the node runs again it hears first that it stood
// still, and sends its peer a buffer on a new connection; then the broken one's PeerLost comes, at
// which it may free all it sent that peer. The send arrives whole and no contract is broken, also
// when the pass takes time and the send leaves only at its end. The loss of another peer, or none,
// lets it free nothing of the kind.
func TestABufferSentOnANewConnectionMayBeFreedOnlyAtItsPeersLoss(t *testing.T) {
	for _, c := range []struct {
		name string
		busy core.Tick
		// lost is the node whose link breaks, the send's peer being node 1.
		lost  uint32
		broke bool
	}{
		{name: "its peer's", lost: 1},
		{name: "its peer's, in a pass that takes time", lost: 1, busy: 1000},
		{name: "another's", lost: 2, broke: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			set := sim.DefaultSettings()
			set.PoolLive = 0
			set.FailAfter = 1000
			s := sim.New(1, set)
			var got []string
			sent, freed := core.NoBuf, false
			s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) {
				n.Start(sim.MachineFunc(func(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
					switch ev.Kind {
					case core.EvResumed:
						b, err := ctx.Pool.Alloc(core.BlockSize)
						if err != nil {
							t.Fatal(err)
						}
						copy(ctx.Pool.Bytes(b), "resumed")
						sent = b
						if c.busy > 0 {
							n.Spend(0, c.busy)
						}
						m := echoMsg(msgRequest, 2)
						m.Buf = b
						return append(out, core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: 1}, Msg: m})
					case core.EvPeerLost:
						if sent != core.NoBuf {
							clear(ctx.Pool.Bytes(sent))
							ctx.Pool.Free(sent)
							sent, freed = core.NoBuf, true
						}
					}
					return out
				}), nil)
			})
			for range 2 {
				s.AddNode(sim.DefaultClock, nil, func(n *sim.Node) {
					n.Start(sim.MachineFunc(func(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
						if ev.Kind == core.EvNetRecv && ev.Msg.Buf != core.NoBuf {
							got = append(got, string(ctx.Pool.Bytes(ev.Msg.Buf)[:7]))
							ctx.Pool.Free(ev.Msg.Buf)
						}
						return out
					}), nil)
				})
			}
			s.Partition(0, c.lost, false)
			s.Node(0).Call(core.NodeID{}, func(_ *core.Context, out []core.Action) []core.Action {
				return append(out, core.Action{Kind: core.ActNetSend, Peer: core.NodeID{Node: c.lost}, Msg: echoMsg(msgRequest, 1)})
			})
			s.Heal(0, c.lost)
			s.Pause(0, clock.Suspend, 2*second, false)
			if n := s.Run(100_000); n == 100_000 {
				t.Fatal("the run did not settle")
			}
			err := s.DriverContract()
			if !freed || (err != nil) != c.broke || !c.broke && (len(got) != 1 || got[0] != "resumed") {
				t.Fatalf("the peer got %q, the buffer freed %v, contract %v", got, freed, err)
			}
		})
	}
}
