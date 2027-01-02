package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The interface of a link-local address stays in every setting that takes an address, down to a mount's daemon.
func TestSettingsKeepALinkLocalAddressesInterface(t *testing.T) {
	const at = "[fe80::1%eth0]:7900"
	want := netip.MustParseAddrPort(at)
	ctl, err := parseCtl(strings.Fields("-node 9 -voters 9=" + at + " -disk /tmp/x"))
	if err != nil || ctl.Listen != want || ctl.Voters[0].Addr != want {
		t.Errorf("ctl takes %+v: %v", ctl, err)
	}
	if ctl, err = parseCtl(strings.Fields("-node 9 -voters 9=10.0.0.1:1 -disk /tmp/x -listen " + at)); err != nil || ctl.Listen != want {
		t.Errorf("ctl listens on %v: %v", ctl.Listen, err)
	}
	cs, err := parseCSI(strings.Fields("mounter -node-name n -ctl 1=" + at + " -peers 2=" + at))
	if err != nil {
		t.Fatal(err)
	}
	nd, err := parseNode(mountArgs(cs, 1<<24, 1, "/m")[1:])
	if err != nil || nd.Ctls[0].Addr != want || nd.Peers[0].Addr != want {
		t.Errorf("a mount's daemon takes %+v: %v", nd, err)
	}
	if nd, err = parseNode(strings.Fields("-node 2 -ctl 1=10.0.0.1:1 -device /d -listen " + at)); err != nil || nd.Listen != want {
		t.Errorf("a storage node listens on %v: %v", nd.Listen, err)
	}
}

// An admin port on a link-local address is read at the address as the settings write it.
func TestAnAdminPortOnALinkLocalAddressIsRead(t *testing.T) {
	ifs, _ := net.Interfaces()
	at := slices.IndexFunc(ifs, func(i net.Interface) bool { return linkLocalOf(i) != "" })
	if at < 0 {
		t.Skip("no interface of this machine has an IPv6 link-local address")
	}
	ln, err := net.Listen("tcp", "["+linkLocalOf(ifs[at])+"]:0")
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"schema":"x"}`)) }))
	s.Listener.Close()
	s.Listener = ln
	s.Start()
	defer s.Close()
	// As a setting writes it: on Linux the listener reports its address without the interface.
	addr := net.JoinHostPort(linkLocalOf(ifs[at]), strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))
	if f, err := readFacts(context.Background(), addr); err != nil || f.Schema != "x" {
		t.Errorf("reading %v: %+v, %v", addr, f, err)
	}
}

func linkLocalOf(i net.Interface) string {
	as, _ := i.Addrs()
	for _, a := range as {
		if p, err := netip.ParsePrefix(a.String()); err == nil && i.Flags&net.FlagUp != 0 && p.Addr().Is6() && p.Addr().IsLinkLocalUnicast() {
			return p.Addr().WithZone(i.Name).String()
		}
	}
	return ""
}
