package main

import (
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A voter that both -ctl and the control plane name is dialed at each address in turn, and a storage node started by mistake
// under a voter's ID takes no daemon's way to that voter.
func TestAVoterIsDialedAtBothItsAddressesAndNoOther(t *testing.T) {
	ap := netip.MustParseAddrPort
	b := addrBook{ctls: []voter{{1, ap("10.0.0.1:7000")}, {4, ap("10.0.0.9:7000")}}}
	b.learn([]meta.NodeAddr{{Node: 4, Addr: ap("10.0.0.44:7100")}, {Node: 5, Addr: ap("10.0.0.55:7100")}},
		[]meta.NodeAddr{{Node: 4, Addr: ap("10.0.0.4:7000")}, {Node: 5, Addr: ap("10.0.0.5:7000")}})
	dial := b.dialer()
	for node, want := range map[uint32][2]string{1: {"10.0.0.1:7000", "10.0.0.1:7000"}, 4: {"10.0.0.4:7000", "10.0.0.9:7000"}, 5: {"10.0.0.5:7000", "10.0.0.5:7000"}} {
		for n := range 4 {
			if at, err := dial(core.NodeID{Node: node}); err != nil || at != ap(want[n%2]) {
				t.Errorf("dial %d of voter %d goes to %v, %v, want %s", n, node, at, err, want[n%2])
			}
		}
	}
}

// answerOf is what a fakeLoop sends back: what encode writes.
func answerOf(t *testing.T, encode func(pool core.BufPool, m *core.Msg) error) *core.Msg {
	m := new(core.Msg)
	if err := encode(core.NewPool([][]byte{make([]byte, 1<<20)}, 0), m); err != nil {
		t.Error(err)
	}
	return m
}

// dead is an address nothing listens at.
func dead(t *testing.T) netip.AddrPort {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return netip.MustParseAddrPort(l.Addr().String())
}

// namesFour is a fakeLoop of voter 1, which names voter 4 at four as the leader, and the count of what it was asked.
func namesFour(t *testing.T, four netip.AddrPort) (netip.AddrPort, *int) {
	asked := new(int)
	return fakeLoop(t, 1, func(byte) *core.Msg {
		*asked++
		return answerOf(t, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeLeader(pool, 7, core.NodeID{Node: 4}, true, four, m)
		})
	}), asked
}

// Voter 4's -ctl address is wrong and its committed one right, and its first answer is lost: a command asks it there again, and
// the next command goes straight to it.
func TestACommandTriesAVotersTwoAddressesInTurn(t *testing.T) {
	asked := 0
	four := fakeLoop(t, 4, func(byte) *core.Msg {
		if asked++; asked == 1 {
			return nil
		}
		return answerOf(t, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeDisks(pool, 7, &meta.Membership{Addrs: []meta.NodeAddr{{Node: 12, Addr: netip.MustParseAddrPort("10.0.0.12:7100")}}}, m)
		})
	})
	one, redirects := namesFour(t, four)
	cfg := adminConfig{Ctls: []voter{{4, dead(t)}, {1, one}}, Group: 7, Timeout: 10 * time.Second}
	var m meta.Membership
	if _, err := sendAdmin(cfg, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil || asked != 2 || len(m.Addrs) != 1 {
		t.Fatalf("voter 4 was asked %d times: %v, %v", asked, m.Addrs, err)
	}
	before := *redirects
	if _, err := sendAdmin(cfg, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil || *redirects != before {
		t.Fatalf("the next command asked voter 1 %d times more: %v", *redirects-before, err)
	}

	x, tries := metaExporter{}, map[netip.AddrPort]int{}
	if err := x.ctlLeader([]voter{{4, cfg.Ctls[0].Addr}, {1, one}, {4, four}}, func(to voter, _ time.Time) (bool, error, error) {
		tries[to.Addr]++
		switch to.Addr {
		case one:
			return true, meta.NotLeader{Leader: 4, Node: 4}, nil
		case four:
			if tries[four] > 1 {
				return true, nil, nil
			}
		}
		return false, nil, net.ErrClosed
	}, time.Now().Add(10*time.Second)); err != nil {
		t.Fatalf("an export never went on to voter 4's other address: %v, tries %v", err, tries)
	}
}

// A mounter that is not ready names the nodes that take no connection, those only the control plane names too, and a node that
// -peers names at that address alone.
func TestAMounterNamesTheLearnedNodesItCannotReach(t *testing.T) {
	gone, hidden := dead(t), dead(t)
	up := fakeLoop(t, 11, func(byte) *core.Msg { return nil })
	one := fakeLoop(t, 1, func(byte) *core.Msg {
		return answerOf(t, func(pool core.BufPool, m *core.Msg) error {
			return meta.EncodeDisks(pool, 7, &meta.Membership{Addrs: []meta.NodeAddr{{Node: 11, Addr: hidden}, {Node: 12, Addr: gone}}, Voters: []meta.NodeAddr{{Node: 4, Addr: gone}}}, m)
		})
	})
	said := unreached(storageNodes(csiConfig{adminConfig: adminConfig{Ctls: []voter{{1, one}}, Group: 7}, Peers: []voter{{11, up}}}), time.Second)
	if !strings.Contains(said, "node 12 (") || !strings.Contains(said, "node 4 (") || strings.Contains(said, "node 11 (") || strings.Contains(said, "node 1 (") {
		t.Fatalf("said %q, want nodes 12 and 4", said)
	}
}
