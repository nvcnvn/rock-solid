package tcp

import (
	"net/netip"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// One SYN lost to a healthy machine, as a full queue drops it: the kernel sends it again after 1 s, and Dial has 5 s.
func TestDialSurvivesOneLostSYN(t *testing.T) {
	fd, port, err := ListenTCP(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	at := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
	if err := unix.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c, err := DialTCP(at)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(c) }()
	}
	time.Sleep(50 * time.Millisecond)
	go func() {
		time.Sleep(400 * time.Millisecond)
		_ = unix.Listen(fd, 64)
		for range 3 {
			for {
				if _, _, err := unix.Accept(fd); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}()
	start := time.Now()
	_, err = Dial(at, 1, core.NodeID{Node: 9}, core.NewPool([][]byte{make([]byte, core.BlockSize)}, 0), start.Add(3*time.Second))
	// No hello comes: a connection made shows as a wait of the whole 3 s.
	if d := time.Since(start); d < 2*time.Second {
		t.Fatalf("gave up after %v: %v", d.Round(time.Millisecond), err)
	}
}

// A machine that is off answers no SYN, as a queue that stays full: Dial leaves its caller the time to ask another.
func TestDialGivesUpOnAMachineThatIsOff(t *testing.T) {
	fd, port, err := ListenTCP(netip.MustParseAddrPort("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fd) }()
	at := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port))
	if err := unix.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		c, err := DialTCP(at)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(c) }()
	}
	time.Sleep(50 * time.Millisecond)
	start := time.Now()
	_, err = Dial(at, 1, core.NodeID{Node: 9}, core.NewPool([][]byte{make([]byte, core.BlockSize)}, 0), start.Add(5*time.Second))
	if d := time.Since(start); err == nil || d > 3*time.Second {
		t.Fatalf("waited %v of 5 s: %v", d.Round(time.Millisecond), err)
	}
}
