package main

import (
	"fmt"
	"net/netip"
	"slices"
	"sync/atomic"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// addrBook is where a daemon's loops dial: the command line's -ctl and -peers, and what the control plane's answers
// name, which loop 0 publishes.
type addrBook struct {
	ctls, peers []voter
	learned     atomic.Pointer[learned]
}

// learned is the storage nodes' and replacement voters' addresses the control plane named, never changed once published.
type learned struct{ nodes, voters []meta.NodeAddr }

// learn publishes the addresses an answer named, if they changed.
func (b *addrBook) learn(nodes, voters []meta.NodeAddr) {
	if l := b.learned.Load(); l == nil || !slices.Equal(l.nodes, nodes) || !slices.Equal(l.voters, voters) {
		b.learned.Store(&learned{slices.Clone(nodes), slices.Clone(voters)})
	}
}

// dialer is one loop's dialing: voterDial takes a voter's two addresses in turn over this loop's dials of it.
func (b *addrBook) dialer() func(core.NodeID) (netip.AddrPort, error) {
	dials := map[uint32]uint{}
	return func(peer core.NodeID) (netip.AddrPort, error) {
		ap := b.at(peer.Node, dials[peer.Node])
		dials[peer.Node]++
		if !ap.IsValid() || int(ap.Port())+int(peer.Loop) > 65535 {
			return netip.AddrPort{}, fmt.Errorf("no address for %v", peer)
		}
		return netip.AddrPortFrom(ap.Addr(), ap.Port()+uint16(peer.Loop)), nil
	}
}

// at is where to dial node's first loop the n-th time: a voter's address, which no storage node started under its ID hides, or a
// storage node's, whose -peers entry wins over the address it reported.
func (b *addrBook) at(node uint32, n uint) netip.AddrPort {
	var l learned
	if p := b.learned.Load(); p != nil {
		l = *p
	}
	if ap := voterDial(n, addrIn(b.ctls, node), nodeAddr(l.voters, node)); ap.IsValid() {
		return ap
	}
	if ap := addrIn(b.peers, node); ap.IsValid() {
		return ap
	}
	return nodeAddr(l.nodes, node)
}

// hosts is the nodes the control plane's answers name that the command line does not.
func (b *addrBook) hosts(dst []ops.Host) []ops.Host {
	l := b.learned.Load()
	if l == nil {
		return dst
	}
	for _, a := range l.nodes {
		if !addrIn(b.peers, a.Node).IsValid() {
			dst = append(dst, ops.Host{Node: a.Node, Addr: a.Addr.String()})
		}
	}
	for _, a := range l.voters {
		if !addrIn(b.ctls, a.Node).IsValid() {
			dst = append(dst, ops.Host{Node: a.Node, Addr: a.Addr.String(), Ctl: true})
		}
	}
	return dst
}

// voterDial is the address of the n-th dial of a voter that the command line gives at static and the group's
// state at committed, either invalid when not given: the committed one first, then each in turn, as
// a re-dial follows a failed or lost connection, so a wrong value in either still reaches the voter.
func voterDial(n uint, static, committed netip.AddrPort) netip.AddrPort {
	if !committed.IsValid() || static.IsValid() && n%2 == 1 {
		return static
	}
	return committed
}

func addrIn(vs []voter, node uint32) netip.AddrPort {
	if i := slices.IndexFunc(vs, func(v voter) bool { return v.Node == node }); i >= 0 {
		return vs[i].Addr
	}
	return netip.AddrPort{}
}

func nodeAddr(as []meta.NodeAddr, node uint32) netip.AddrPort {
	if i := slices.IndexFunc(as, func(a meta.NodeAddr) bool { return a.Node == node }); i >= 0 {
		return as[i].Addr
	}
	return netip.AddrPort{}
}

// otherFirst puts the other address of the voter at ctls[at], which just failed, before that one, so that who is sent to the
// voter next takes its addresses in turn.
func otherFirst(ctls []voter, at int) {
	for i := at + 1; i < len(ctls); i++ {
		if ctls[i].Node == ctls[at].Node {
			ctls[at], ctls[i] = ctls[i], ctls[at]
			return
		}
	}
}

// withVoters is a copy of ctls with each of more that it does not name at that address.
func withVoters(ctls []voter, more ...meta.NodeAddr) []voter {
	ctls = slices.Clone(ctls)
	for _, a := range more {
		if v := (voter{Node: a.Node, Addr: a.Addr}); a.Addr.IsValid() && !slices.Contains(ctls, v) {
			ctls = append(ctls, v)
		}
	}
	return ctls
}
