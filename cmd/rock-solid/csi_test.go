package main

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/meta"
)

// The mounter's command line parses, and the daemon command line it gives each mount parses as a
// client node mounting that volume, on a port the kernel picks, handing its mount to the holder.
func TestMounterStartsClientDaemons(t *testing.T) {
	cfg, err := parseCSI(strings.Fields("mounter -socket /run/m.sock -node-name worker-1 -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100 -holder /run/h.sock -adopt-older-state"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := parseNode(mountArgs(cfg, 1<<24+5, 7, "/var/lib/kubelet/g")[1:])
	if err != nil {
		t.Fatalf("the mount daemon's command line %q: %v", mountArgs(cfg, 1<<24+5, 7, "/var/lib/kubelet/g"), err)
	}
	if !n.Client || n.Node != 1<<24+5 || n.Mount != 7 || n.MountPath != "/var/lib/kubelet/g" || n.Listen.String() != "127.0.0.1:0" || len(n.Peers) != 1 || len(n.Ctls) != 1 || n.Holder != "/run/h.sock" || !n.AdoptOlderState {
		t.Fatalf("the mount daemon's config is %+v", n)
	}
	if cfg, err = parseCSI(strings.Fields("mounter -node-name worker-1 -ctl 1=10.0.0.1:7000")); err != nil {
		t.Fatal(err)
	}
	if n, err := parseNode(mountArgs(cfg, 5, 7, "/g")[1:]); err != nil || len(n.Peers) != 0 {
		t.Fatalf("with no -peers the mount daemon's config is %+v, %v", n, err)
	}
	for _, bad := range []string{"", "nodes -node-id a", "node", "controller -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100", "mounter -node-name a -peers 2=10.0.0.2:7100", "mounter -node-name a -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100 -timeout 2m"} {
		if _, err := parseCSI(strings.Fields(bad)); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
}

// A mount path means the same to every user of it, the descriptor holder's key and the mount table
// included, however the flag writes it.
func TestAMountPathIsCleanedAtTheFlag(t *testing.T) {
	for _, path := range []string{"/mnt/v1", "/mnt/v1/", "/mnt//v1/.", "/mnt/x/../v1"} {
		cfg, err := parseNode(strings.Fields("-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -role client -mount 1:" + path))
		if err != nil || cfg.MountPath != "/mnt/v1" {
			t.Errorf("%s: mount path %q, %v", path, cfg.MountPath, err)
		}
	}
}

// A mount that waits names the addresses that take no connection, and no other.
func TestUnreachedNamesTheAddressesThatTakeNoConnection(t *testing.T) {
	up, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	at := func(l net.Listener) netip.AddrPort { return netip.MustParseAddrPort(l.Addr().String()) }
	if got := unreached([]voter{{1, at(up)}}, time.Second); got != "" {
		t.Errorf("unreached says %q of an address that listens", got)
	}
	got := unreached([]voter{{1, at(up)}, {11, at(gone)}}, time.Second)
	if !strings.HasPrefix(got, "node 11 (") || !strings.Contains(got, gone.Addr().String()) || strings.Contains(got, up.Addr().String()) {
		t.Errorf("unreached says %q, want node 11 at %v alone", got, gone.Addr())
	}
}

// A controller call that reaches no voter answers with the voter's address before its caller gives up, which would show the
// user "context deadline exceeded" alone: the provisioner allows 10 s, less than the controller's own -timeout.
func TestAControllerCallNamesTheVoterBeforeItsCallerGivesUp(t *testing.T) {
	gone, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gone.Close()
	at := netip.MustParseAddrPort(gone.Addr().String())
	c := &csiCluster{cfg: csiConfig{adminConfig: adminConfig{Ctls: []voter{{1, at}}, Group: 1, Timeout: 30 * time.Second}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = c.Txn(ctx, 1, &meta.Txn{Ops: []meta.Op{meta.Put([]byte{meta.SpaceVolume, 1}, []byte{1})}})
	if ctx.Err() != nil || err == nil || !strings.Contains(err.Error(), at.String()) {
		t.Errorf("the call answers %v, its caller's context %v; want %v named before that ends", err, ctx.Err(), at)
	}
}
