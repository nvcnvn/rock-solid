package tcp

import (
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A dialed and an accepted socket both carry the keepalives and the user timeout, no shorter than
// a control-plane failover on a clock running 22.6% fast.
func TestDialedAndAcceptedSocketsEndADeadConnection(t *testing.T) {
	if userTimeout*1000 < ops.Failover*1226 {
		t.Fatalf("user timeout %v is shorter than a failover, %v, on a clock running 22.6%% fast", userTimeout, ops.Failover)
	}
	lfd, port, err := ListenTCP(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(lfd)
	dfd, err := DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)))
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dfd)
	afd := -1
	for end := time.Now().Add(5 * time.Second); afd < 0; {
		if afd, _, err = unix.Accept(lfd); err != nil && (err != unix.EAGAIN || time.Now().After(end)) {
			t.Fatal(err)
		}
	}
	defer unix.Close(afd)
	for _, fd := range []int{dfd, afd} {
		for _, o := range []struct{ level, opt, want int }{
			{unix.SOL_SOCKET, unix.SO_KEEPALIVE, 1},
			{unix.IPPROTO_TCP, unix.TCP_KEEPIDLE, keepIdle},
			{unix.IPPROTO_TCP, unix.TCP_KEEPINTVL, keepInterval},
			{unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(userTimeout / time.Millisecond)},
		} {
			if got, err := unix.GetsockoptInt(fd, o.level, o.opt); err != nil || got != o.want {
				t.Errorf("fd %d option %d: %d, %v, want %d", fd, o.opt, got, err, o.want)
			}
		}
	}
}
