package node

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func addrOf(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

func (r *run) member(addrs, voters []meta.NodeAddr) {
	r.t.Helper()
	r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{Addrs: addrs, Voters: voters}, m)
	})
}

// A node dials the others where the newest membership says: one that moved at its new address, one a new leader has not heard
// yet at the last address given, and one the membership no longer lists, its disks gone, nowhere. An older leader's membership
// lists no address and takes none away.
func TestANodeTakesTheOthersAddressesFromTheMembership(t *testing.T) {
	r := newRun(t, 1)
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.5:7100")}, {Node: 6, Addr: addrOf("10.0.0.6:7100")}, {Node: 8}}, nil)
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}, {Node: 6}}, nil)
	if want := []meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}, {Node: 6, Addr: addrOf("10.0.0.6:7100")}}; !slices.Equal(r.n.Addrs(), want) {
		t.Fatalf("dials %v, want %v", r.n.Addrs(), want)
	}
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}}, nil)
	if len(r.n.Addrs()) != 1 {
		t.Fatalf("still dials a node with no disk left: %v", r.n.Addrs())
	}
	r.member(nil, nil)
	if want := []meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}}; !slices.Equal(r.n.Addrs(), want) {
		t.Fatalf("dials %v after the answer of a leader of a build before the addresses, want %v", r.n.Addrs(), want)
	}
}

// A node started before a replacement reports to the new voter once a membership names it, and one started after it, on the old
// -ctl, follows a redirect to it; each takes the new voter's membership as a leader's.
func TestANodeFollowsAVoterAReplacementAdded(t *testing.T) {
	added := core.NodeID{Node: 12}
	at := meta.NodeAddr{Node: 12, Addr: addrOf("10.0.0.12:7000")}
	for name, learn := range map[string]func(r *run){
		"membership": func(r *run) { r.member(nil, []meta.NodeAddr{at}) },
		"redirect": func(r *run) {
			r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
				return meta.EncodeLeader(pool, group, added, true, at.Addr, m)
			})
			if r.n.Ctl() != added {
				t.Fatalf("redirected to %v, talks to %v", added, r.n.Ctl())
			}
		},
	} {
		r := newRun(t, 1)
		r.from(added, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeDisks(pool, group, &meta.Membership{}, m)
		})
		if r.out.Member {
			t.Fatalf("%s: took a membership from a node it did not know for a voter", name)
		}
		learn(r)
		if !slices.Equal(r.n.Voters(), []meta.NodeAddr{at}) {
			t.Fatalf("%s: voters %v", name, r.n.Voters())
		}
		r.ctx.Now += Interval
		r.event(core.Event{Kind: core.EvTimer, Timer: HeartbeatTimer})
		if !slices.ContainsFunc(r.out.Actions, func(a core.Action) bool { return a.Kind == core.ActNetSend && a.Peer == added }) {
			t.Fatalf("%s: no report to the added voter", name)
		}
		r.from(added, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeDisks(pool, group, &meta.Membership{}, m)
		})
		if !r.out.Member || r.n.Ctl() != added {
			t.Fatalf("%s: once the added voter leads, talks to %v", name, r.n.Ctl())
		}
	}
}

// A node takes a voter's address again once it is corrected, and in a daemon with a mount a learned voter's answers go to the
// node, not the mount.
func TestALearnedVotersAddressIsCorrectedAndItsAnswersAreTheNodes(t *testing.T) {
	r := newRun(t, 1)
	at := meta.NodeAddr{Node: 12, Addr: addrOf("10.0.0.12:7000")}
	moved := meta.NodeAddr{Node: 12, Addr: addrOf("10.0.0.22:7000")}
	r.member(nil, []meta.NodeAddr{at})
	r.member(nil, []meta.NodeAddr{moved})
	if !slices.Equal(r.n.Voters(), []meta.NodeAddr{moved}) {
		t.Fatalf("voters %v, want %v", r.n.Voters(), moved)
	}
	p := Process{N: r.n, Mount: &procMount{}}
	for peer, want := range map[uint32]bool{12: false, 13: true} {
		if got := p.mounts(&core.Event{Kind: core.EvNetRecv, Peer: core.NodeID{Node: peer}}); got != want {
			t.Errorf("a message of node %d goes to the mount: %v, want %v", peer, got, want)
		}
	}
}

func TestTheHeartbeatNamesTheNodesAddress(t *testing.T) {
	r := newRun(t, 1)
	r.n.cfg.Addr = addrOf("10.0.0.4:7100")
	if got := r.report().Addr; got != r.n.cfg.Addr {
		t.Fatalf("reports %v", got)
	}
}
