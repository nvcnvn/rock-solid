package tcp

import (
	"net/netip"
	"os/exec"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A listening socket closed by its opener frees its port within the fork-to-exec of the processes
// other goroutines start all the while: no child inherits the socket between its creation and its
// close-on-exec flag, which would hold the port for the child's lifetime (issue #37).
func TestAClosedListenerIsHeldByNoChild(t *testing.T) {
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				c := exec.Command("sleep", "2")
				if c.Start() == nil {
					go func() { _ = c.Wait() }()
				}
			}
		}()
	}
	defer func() { close(stop); wg.Wait() }()
	local := netip.MustParseAddr("127.0.0.1")
	for end := time.Now().Add(time.Second); time.Now().Before(end); {
		fd, port, err := ListenTCP(netip.AddrPortFrom(local, 0))
		if err != nil {
			t.Fatal(err)
		}
		_ = unix.Close(fd)
		var again int
		for range 50 {
			if again, _, err = ListenTCP(netip.AddrPortFrom(local, uint16(port))); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("port %d, its listener closed, is held by a child for 500 ms: %v", port, err)
		}
		_ = unix.Close(again)
	}
}
