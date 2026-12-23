package main

import (
	"strings"
	"testing"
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
	for _, bad := range []string{"", "nodes -node-id a", "node", "controller -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100", "mounter -node-name a -ctl 1=10.0.0.1:7000", "mounter -node-name a -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100 -timeout 2m"} {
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
