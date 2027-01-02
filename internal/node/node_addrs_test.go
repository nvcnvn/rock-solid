package node

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

func addrOf(s string) netip.AddrPort { return netip.MustParseAddrPort(s) }

func (r *run) member(addrs []meta.NodeAddr) {
	r.t.Helper()
	r.from(ctl, func(pool core.BufPool, m *core.Msg) error {
		return meta.EncodeDisks(pool, group, &meta.Membership{Addrs: addrs}, m)
	})
}

// A node dials the others where the newest membership says: one that moved at its new address, one a new leader has not heard
// yet at the last address given, and one the membership no longer lists, its disks gone, nowhere. An older leader's membership
// lists no address and takes none away.
func TestANodeTakesTheOthersAddressesFromTheMembership(t *testing.T) {
	r := newRun(t, 1)
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.5:7100")}, {Node: 6, Addr: addrOf("10.0.0.6:7100")}, {Node: 8}})
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}, {Node: 6}})
	if want := []meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}, {Node: 6, Addr: addrOf("10.0.0.6:7100")}}; !slices.Equal(r.n.Addrs(), want) {
		t.Fatalf("dials %v, want %v", r.n.Addrs(), want)
	}
	r.member([]meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}})
	if len(r.n.Addrs()) != 1 {
		t.Fatalf("still dials a node with no disk left: %v", r.n.Addrs())
	}
	r.member(nil)
	if want := []meta.NodeAddr{{Node: 5, Addr: addrOf("10.0.0.15:7100")}}; !slices.Equal(r.n.Addrs(), want) {
		t.Fatalf("dials %v after the answer of a leader of a build before the addresses, want %v", r.n.Addrs(), want)
	}
}

func TestTheHeartbeatNamesTheNodesAddress(t *testing.T) {
	r := newRun(t, 1)
	r.n.cfg.Addr = addrOf("10.0.0.4:7100")
	if got := r.report().Addr; got != r.n.cfg.Addr {
		t.Fatalf("reports %v", got)
	}
}
