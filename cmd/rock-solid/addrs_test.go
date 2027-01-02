package main

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node that -peers names is dialed there whatever address it reports; one it does not name, where it reports, its loop k at
// that port plus k; and one nothing names is not dialed until the control plane does.
func TestAPeersEntryWinsOverTheMap(t *testing.T) {
	ap := netip.MustParseAddrPort
	b := addrBook{ctls: []voter{{1, ap("10.0.0.1:7000")}}, peers: []voter{{11, ap("192.168.0.11:7100")}}}
	dial := b.dialer()
	if at, err := dial(core.NodeID{Node: 12}); err == nil {
		t.Fatalf("dialed a node nothing names at %v", at)
	}
	b.learn([]meta.NodeAddr{{Node: 11, Addr: ap("10.0.0.11:7100")}, {Node: 12, Addr: ap("10.0.0.12:7100")}}, []meta.NodeAddr{{Node: 4, Addr: ap("10.0.0.4:7000")}})
	for _, c := range []struct {
		peer core.NodeID
		want string
	}{{core.NodeID{Node: 11, Loop: 2}, "192.168.0.11:7102"}, {core.NodeID{Node: 12, Loop: 1}, "10.0.0.12:7101"}, {core.NodeID{Node: 1}, "10.0.0.1:7000"}, {core.NodeID{Node: 4}, "10.0.0.4:7000"}} {
		for range 2 {
			if at, err := dial(c.peer); err != nil || at != ap(c.want) {
				t.Errorf("dialed %v at %v, %v, want %s", c.peer, at, err, c.want)
			}
		}
	}
	if hs := b.hosts(nil); len(hs) != 2 || hs[0].Node != 12 || hs[1].Node != 4 || !hs[1].Ctl {
		t.Errorf("the facts name %+v beside the flags", hs)
	}
}

// fakeLoop answers each connection as loop 0 of node, and each message by answer, nil for none.
func fakeLoop(t *testing.T, node uint32, answer func(kind byte) *core.Msg) netip.AddrPort {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	frame := func(kind byte, inline []byte) []byte {
		b := make([]byte, 12, 12+len(inline))
		b[0], b[1] = 1, kind
		binary.LittleEndian.PutUint16(b[2:], uint16(len(inline)))
		core.PutCRC32C(b[8:], core.CRC32CUpdate(core.CRC32C(b[:8]), inline))
		return append(b, inline...)
	}
	serve := func(c net.Conn) {
		defer func() { _ = c.Close() }()
		for {
			var h [12]byte
			if _, err := io.ReadFull(c, h[:]); err != nil {
				return
			}
			in := make([]byte, int(binary.LittleEndian.Uint16(h[2:]))+int(binary.LittleEndian.Uint32(h[4:])))
			if _, err := io.ReadFull(c, in); err != nil {
				return
			}
			if h[1] == 1 {
				hello := make([]byte, 16)
				binary.LittleEndian.PutUint32(hello, node)
				hello[8] = 1
				_, _ = c.Write(frame(1, hello))
				continue
			}
			m := core.Msg{Buf: core.NoBuf}
			m.Len = uint16(copy(m.Body[:], in[:binary.LittleEndian.Uint16(h[2:])]))
			_, kind, _, _ := meta.Peek(&m)
			if a := answer(kind); a != nil {
				_, _ = c.Write(frame(2, a.Inline()))
			} else {
				return
			}
		}
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go serve(c)
		}
	}()
	return netip.MustParseAddrPort(l.Addr().String())
}

// A command finds a storage node where -peers names it, before where it says it listens, and sends nothing to another node that
// answers there.
func TestACommandSendsOnlyToTheNodeItDials(t *testing.T) {
	got := make(chan byte, 10)
	at := fakeLoop(t, 99, func(kind byte) *core.Msg { got <- kind; return nil })
	m := meta.Membership{Disks: []meta.DiskAddr{{Disk: 1, At: core.NodeID{Node: 12, Loop: 2}}}, Addrs: []meta.NodeAddr{{Node: 12, Addr: netip.MustParseAddrPort("10.0.0.12:7100")}}}
	g := meta.Group{ID: 2, Voters: []meta.Replica{{ID: 1, Node: 12, Disk: 1}}}
	for _, c := range []struct {
		peers []voter
		want  string
	}{{nil, "10.0.0.12:7102"}, {[]voter{{12, netip.MustParseAddrPort("192.168.0.12:7100")}}, "192.168.0.12:7102"}} {
		if to, err := loopAddr(c.peers, &m, g.Voters[0]); err != nil || to != (voter{12, netip.MustParseAddrPort(c.want)}) {
			t.Errorf("with -peers %v dials %v, %v, want node 12 at %s", c.peers, to, err, c.want)
		}
	}
	m.Disks[0].At.Loop, m.Addrs[0].Addr = 0, at
	txn := meta.Txn{Ops: []meta.Op{meta.Put([]byte{meta.SpaceVolume, 1}, []byte{1})}}
	if _, err := sendTxn(nil, &m, &g, &txn, time.Now().Add(time.Second)); err == nil || errors.Is(err, errUnanswered) || len(got) > 0 {
		t.Fatalf("node 99, at node 12's old address, was sent %d messages: %v", len(got), err)
	}
}

// A daemon reports only an address others can dial: a storage node's -listen, unless it listens on every address, and no client's.
func TestANodeReportsOnlyAnAddressToDial(t *testing.T) {
	for args, want := range map[string]netip.AddrPort{
		"-device /dev/a -listen 10.0.0.2:7100": netip.MustParseAddrPort("10.0.0.2:7100"),
		"-device /dev/a -listen 0.0.0.0:7100":  {},
		"-device /dev/a -listen [::]:7100":     {},
		"-role client -listen 10.0.0.2:0":      {},
	} {
		cfg, err := parseNode(strings.Fields("-node 2 -ctl 1=10.0.0.1:7000 " + args))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.machine().Addr; got != want {
			t.Errorf("%s reports %v, want %v", args, got, want)
		}
	}
}
