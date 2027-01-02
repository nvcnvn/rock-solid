package meta

import (
	"net/netip"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A membership says where to dial each node with a disk, as the node's newest report says, and lists a node whose report says
// nothing with no address; a node with no disk, or none left, is not listed.
func TestAMembershipNamesEachNodesAddress(t *testing.T) {
	r := newHostRun(t)
	r.lead()
	two, three := netip.MustParseAddrPort("10.0.0.2:7100"), netip.MustParseAddrPort("10.0.0.3:7100")
	listed := func() []NodeAddr {
		r.dropDisks()
		r.report(&NodeReport{Node: 2, Opened: []OpenedDisk{{Device: 1, Log: 0x55}}, Addr: two})
		for _, a := range r.sent {
			if _, k, _, _ := Peek(&a.Msg); k == KindDisks {
				var m Membership
				if err := DecodeDisks(r.pool, &a.Msg, &m); err != nil {
					t.Fatal(err)
				}
				return m.Addrs
			}
		}
		return nil
	}
	for _, at := range []netip.AddrPort{three, netip.MustParseAddrPort("10.0.0.13:7100"), {}} {
		r.report(&NodeReport{Node: 2, Opened: []OpenedDisk{{Device: 1, Log: 0x55}}, Addr: two})
		r.report(&NodeReport{Node: 3, Opened: []OpenedDisk{{Device: 2, Log: 0x56}}, Addr: at})
		r.report(&NodeReport{Node: 5, Addr: two})
		r.run(StepInterval * 3)
		if got, want := listed(), []NodeAddr{{2, two}, {3, at}}; !slices.Equal(got, want) {
			t.Fatalf("with node 3 at %v the membership names %v, want %v", at, got, want)
		}
	}
	r.admin(1, Admin{Op: AdminDrain, Disk: 2})
	r.run(StepInterval * 5)
	r.admin(2, Admin{Op: AdminRemove, Disk: 2})
	r.run(StepInterval * 5)
	r.answers()
	if got, want := listed(), []NodeAddr{{2, two}}; !slices.Equal(got, want) {
		t.Fatalf("with node 3's disk removed the membership names %v, want %v", got, want)
	}
}

// A report whose address is none that can be dialed is no report.
func TestAReportWithABadAddressIsRefused(t *testing.T) {
	pool := sim.NewPool(1<<20, 0)
	bare := appendNodeReport(nil, &NodeReport{Node: 2})
	for _, addr := range [][]byte{{1, 2, 3}, {0, 0}} {
		var m core.Msg
		if err := encodeBody(pool, 1, KindNodeReport, 0, appendBytes(bare[:len(bare)-1:len(bare)-1], addr), &m); err != nil {
			t.Fatal(err)
		}
		var nr NodeReport
		if err := DecodeNodeReport(pool, &m, &nr); err != ErrMalformed {
			t.Errorf("the address %v decoded as %v, %v", addr, nr.Addr, err)
		}
		free(&core.Context{Pool: pool}, &m)
	}
}
