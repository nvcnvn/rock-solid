package main

import (
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Five voters, the first two hung: their kernels take connections, nothing answers. A command gives up
// before the third, and the next goes on from there.
func TestCommandsPassTwoHungVotersOfFive(t *testing.T) {
	var cfg adminConfig
	var hits [5]atomic.Int32
	for i := range 5 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				hits[i].Add(1)
				if i > 1 {
					_ = c.Close()
				}
			}
		}()
		cfg.Ctls = append(cfg.Ctls, voter{uint32(i + 1), netip.MustParseAddrPort(l.Addr().String())})
	}
	cfg.Group, cfg.Timeout = 7, 6*time.Second
	for range 2 {
		var m meta.Membership
		_, err := sendAdmin(cfg, &meta.Admin{Op: meta.AdminMembership}, &m)
		t.Log(err)
	}
	t.Logf("connections: %d %d %d %d %d", hits[0].Load(), hits[1].Load(), hits[2].Load(), hits[3].Load(), hits[4].Load())
	if hits[2].Load() == 0 {
		t.Error("two commands of 6 s each never asked the third voter")
	}
}
