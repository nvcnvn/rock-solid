package tcp

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/loop/nettest"
)

// lostWithin is how long after a fault both ends' PeerLost may take: the user timeout, and the
// keepalive interval before a probe notices it has passed.
const lostWithin = userTimeout + 2*time.Second

// netFaults skips t unless RS_NETFAULTS is set, and fails it outside a network namespace of its
// own, so the faults it makes reach only that namespace's loopback (scripts/net-faults.sh).
func netFaults(t *testing.T) {
	if os.Getenv("RS_NETFAULTS") == "" {
		t.Skip("needs RS_NETFAULTS, root and a network namespace of its own: scripts/net-faults.sh")
	}
	self, err := os.Readlink("/proc/self/ns/net")
	host, err2 := os.Readlink("/proc/1/ns/net")
	if err != nil || err2 != nil || self == host {
		t.Fatalf("not in a network namespace of its own: %q %q %v %v", self, host, err, err2)
	}
}

func run(t *testing.T, stdin string, cmd ...string) {
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Stdin = strings.NewReader(stdin)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("%v: %v\n%s", cmd, err, out)
	}
}

// netem puts a netem qdisc with args on lo until t ends.
func netem(t *testing.T, args ...string) {
	run(t, "", append([]string{"tc", "qdisc", "add", "dev", "lo", "root", "netem"}, args...)...)
	t.Cleanup(func() { _ = exec.Command("tc", "qdisc", "del", "dev", "lo", "root").Run() })
}

// cut applies rule to every packet of the connection between ports p and q as it arrives, until
// the returned function or t's end lifts it.
func cut(t *testing.T, rule string, p, q int) func() {
	run(t, fmt.Sprintf("table inet rsfaults {\n chain input {\n  type filter hook input priority 0;\n  tcp sport %d tcp dport %d %s\n  tcp sport %d tcp dport %d %s\n }\n}\n", p, q, rule, q, p, rule), "nft", "-f", "-")
	lift := func() { _ = exec.Command("nft", "delete", "table", "inet", "rsfaults").Run() }
	t.Cleanup(lift)
	return lift
}

// ports are the local and remote ports of node i's connection to peer.
func (n *suiteNet) ports(i int, peer core.NodeID) (int, int) {
	d := n.nodes[i].d
	cs := d.conn(d.peers[d.index[peer]].conn)
	if cs == nil {
		n.t.Fatalf("node %d has no connection to %v", i, peer)
	}
	local, err := unix.Getsockname(cs.fd)
	if err != nil {
		n.t.Fatal(err)
	}
	remote, err := unix.Getpeername(cs.fd)
	if err != nil {
		n.t.Fatal(err)
	}
	return local.(*unix.SockaddrInet4).Port, remote.(*unix.SockaddrInet4).Port
}

// midFrame reports node i holding part of a frame's data from peer.
func (n *suiteNet) midFrame(i int, peer core.NodeID) bool {
	d := n.nodes[i].d
	j, ok := d.index[peer]
	if !ok {
		return false
	}
	cs := d.conn(d.peers[j].conn)
	return cs != nil && cs.dec.got > 0 && cs.dec.got < cs.dec.dlen
}

// waitFor passes every running loop not held until done, held ones staying held, failing t past
// limit, and returns how long it took.
func (n *suiteNet) waitFor(what string, limit time.Duration, done func() bool) time.Duration {
	n.t.Helper()
	defer n.kernelErr()
	start := time.Now()
	for !done() {
		if time.Since(start) > limit {
			n.t.Fatalf("%s took over %v", what, limit)
		}
		for _, nd := range n.nodes {
			if nd.up && !nd.held {
				nd.l.Pass()
			}
		}
	}
	return time.Since(start)
}

// kernelBusy reports a TCP socket of this namespace with something in flight: a handshake not yet
// done, or sent bytes or a close not yet acknowledged while its peer's socket holds nothing unread,
// or is gone, as when a reset was lost. A sender whose peer holds unread bytes waits on a reader.
func kernelBusy(t testing.TB) bool {
	f, err := os.Open("/proc/net/tcp")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	type sock struct{ st, tx, rx uint64 }
	socks := map[[2]string]sock{}
	sc := bufio.NewScanner(f)
	sc.Scan()
	for sc.Scan() {
		fl := strings.Fields(sc.Text())
		tx, rx, _ := strings.Cut(fl[4], ":")
		var s sock
		s.st, _ = strconv.ParseUint(fl[3], 16, 8)
		s.tx, _ = strconv.ParseUint(tx, 16, 64)
		s.rx, _ = strconv.ParseUint(rx, 16, 64)
		socks[[2]string{fl[1], fl[2]}] = s
	}
	const established, synSent, synRecv, finWait1, closeWait, lastAck, closing = 1, 2, 3, 4, 8, 9, 11
	for k, s := range socks {
		p, ok := socks[[2]string{k[1], k[0]}]
		switch s.st {
		case synSent, synRecv:
			return true
		case established, finWait1, lastAck, closing:
			if !ok || s.st != established && p.rx == 0 {
				return true
			}
			fallthrough
		case closeWait:
			if s.tx > 0 && p.rx == 0 {
				return true
			}
		}
	}
	return false
}

// The whole suite with loopback delaying every packet 1 to 3 ms and losing 1%, so TCP retransmits
// and reorders; the network rests only once the kernel has nothing in flight.
func TestSuiteUnderLossAndDelay(t *testing.T) {
	netFaults(t)
	netem(t, "delay", "2ms", "1ms", "loss", "1%")
	nettest.Run(t, func(t *testing.T) nettest.Net {
		n := newSuiteNet(t).(*suiteNet)
		n.quiet, n.busy = 50*time.Millisecond, func() bool { return kernelBusy(t) }
		return n
	})
}

// twoNodes starts two nodes, a's first message to b opening their connection.
func twoNodes(t *testing.T) (*suiteNet, *nettest.Rig, core.NodeID, core.NodeID) {
	n := newSuiteNet(t).(*suiteNet)
	r := nettest.NewRig(t, n)
	r.StartNodes(2)
	a, b := r.ID(0), r.ID(1)
	r.Send(0, nettest.Msg{To: b, Inline: 8})
	r.Run("the connection is up", func() bool { return r.Peer(1).Got(a) == 1 })
	return n, r, a, b
}

// bothLost waits for one PeerLost at each end, then lifts the fault and checks the model.
func bothLost(n *suiteNet, r *nettest.Rig, lift func(), a, b core.NodeID) {
	took := n.waitFor("both ends' PeerLost", lostWithin, func() bool { return r.Peer(0).LostFrom(b) > 0 && r.Peer(1).LostFrom(a) > 0 })
	lift()
	r.Check()
	if r.Peer(0).LostFrom(b) != 1 || r.Peer(1).LostFrom(a) != 1 {
		n.t.Fatalf("a was handed %v, b %v", r.Peer(0).Events, r.Peer(1).Events)
	}
	n.t.Logf("both ends lost each other in %v", took)
}

// Every packet between two nodes is dropped: the dialer, with a message to send, and the
// acceptor, with none, each get one PeerLost within the user timeout, not the kernel's minutes.
func TestASilentDropEndsInOnePeerLost(t *testing.T) {
	netFaults(t)
	n, r, a, b := twoNodes(t)
	p, q := n.ports(0, b)
	lift := cut(t, "drop", p, q)
	r.Send(0, nettest.Msg{To: b, Inline: 8, Data: 4096})
	bothLost(n, r, lift, a, b)
}

// Each end's packets are answered with a reset while a 4 MiB frame is half read: both get one
// PeerLost, and the reader delivers nothing of the frame.
func TestAResetMidFrameDeliversNoPartialFrame(t *testing.T) {
	netFaults(t)
	n, r, a, b := twoNodes(t)
	netem(t, "rate", "20mbit")
	r.Send(0, nettest.Msg{To: b, Inline: 8, Data: 4 << 20})
	n.waitFor("b holding part of the frame", 10*time.Second, func() bool { return n.midFrame(1, a) })
	p, q := n.ports(0, b)
	lift := cut(t, "tcp flags & rst == 0 reject with tcp reset", p, q)
	bothLost(n, r, lift, a, b)
	if r.Peer(1).Got(a) != 1 {
		t.Fatalf("b got %v", r.Peer(1).Events)
	}
}

// A reader stops while 24 MiB are sent to it, less than the driver queues but more than the
// sockets hold: the sender's window stays shut until the user timeout ends the connection, with
// one PeerLost and every buffer freed, and what arrives once the reader reads again is in order.
func TestAPeerThatStopsReadingFillsTheSendBufferThenPeerLost(t *testing.T) {
	netFaults(t)
	n, r, a, b := twoNodes(t)
	n.Hold(1)
	for range 6 {
		r.Send(0, nettest.Msg{To: b, Inline: 8, Data: 4 << 20})
	}
	took := n.waitFor("a's PeerLost", lostWithin, func() bool { return r.Peer(0).LostFrom(b) > 0 })
	r.Check()
	if r.Peer(0).LostFrom(b) != 1 || r.Peer(1).Got(a) == 7 {
		t.Fatalf("a was handed %v, b %v", r.Peer(0).Events, r.Peer(1).Events)
	}
	t.Logf("a lost b in %v; b got %d of 7 messages", took, r.Peer(1).Got(a))
}

// Every packet to b's listening port is dropped, so the connection a dialed ends by the user
// timeout and a's next send dials into the drop: that dial, too, ends in a PeerLost within the
// bound, not after the kernel's SYN retries.
func TestADialIntoASilentDropEndsInPeerLost(t *testing.T) {
	netFaults(t)
	n, r, a, b := twoNodes(t)
	_, q := n.ports(0, b)
	run(t, fmt.Sprintf("table inet rsfaults {\n chain input {\n  type filter hook input priority 0;\n  tcp dport %d drop\n }\n}\n", q), "nft", "-f", "-")
	t.Cleanup(func() { _ = exec.Command("nft", "delete", "table", "inet", "rsfaults").Run() })
	r.Send(0, nettest.Msg{To: b, Inline: 8})
	n.waitFor("both ends' PeerLost", lostWithin, func() bool { return r.Peer(0).LostFrom(b) > 0 && r.Peer(1).LostFrom(a) > 0 })
	r.Send(0, nettest.Msg{To: b, Inline: 8})
	took := n.waitFor("a's PeerLost of its dial", lostWithin, func() bool { return r.Peer(0).LostFrom(b) > 1 })
	t.Logf("a's dial into the drop ended in %v", took)
}
