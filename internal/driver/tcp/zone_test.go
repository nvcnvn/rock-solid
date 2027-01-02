package tcp

import (
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// linkLocal is a link-local address of this machine with its interface's name, and the interface's index.
func linkLocal(t *testing.T) (netip.Addr, int) {
	ifs, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range ifs {
		as, _ := i.Addrs()
		for _, a := range as {
			p, err := netip.ParsePrefix(a.String())
			if err == nil && i.Flags&net.FlagUp != 0 && p.Addr().Is6() && p.Addr().IsLinkLocalUnicast() {
				return p.Addr().WithZone(i.Name), i.Index
			}
		}
	}
	t.Skip("no interface of this machine has an IPv6 link-local address")
	return netip.Addr{}, 0
}

// A link-local address listens and dials through its interface, named or numbered, and an accepted peer's address names it (issue #702).
func TestALinkLocalAddressKeepsItsInterface(t *testing.T) {
	local, index := linkLocal(t)
	lfd, port, err := ListenTCP(netip.AddrPortFrom(local, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(lfd) }()
	for _, zone := range []string{local.Zone(), strconv.Itoa(index)} {
		fd, err := DialTCP(netip.AddrPortFrom(local.WithZone(zone), uint16(port)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(fd) }()
		var from unix.Sockaddr
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			var c int
			if c, from, err = unix.Accept(lfd); err == nil {
				_ = unix.Close(c)
				break
			}
			if time.Now().After(end) {
				t.Fatalf("no connection from a dial of %v: %v", local.WithZone(zone), err)
			}
		}
		if got := addrOf(from); got != local {
			t.Fatalf("a peer at %v is seen at %v", local, got)
		}
	}
}

// An address no socket takes is named in the error, with what is wrong with it.
func TestAnUnusableAddressIsNamed(t *testing.T) {
	for addr, why := range map[string]string{
		"[fe80::1%nosuch0]:7900": `interface "nosuch0"`,
		"[fe80::1]:7900":         "needs its interface, as in fe80::1%eth0",
		"203.0.113.7:7900":       "",
	} {
		ap := netip.MustParseAddrPort(addr)
		if _, _, err := ListenTCP(ap); err == nil || !strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), why) {
			t.Errorf("listening on %s: %v, want the address and %q", addr, err, why)
		}
		if ap.Addr().Is4() {
			continue
		}
		if _, err := DialTCP(ap); err == nil || !strings.Contains(err.Error(), addr) || !strings.Contains(err.Error(), why) {
			t.Errorf("dialing %s: %v, want the address and %q", addr, err, why)
		}
	}
}
