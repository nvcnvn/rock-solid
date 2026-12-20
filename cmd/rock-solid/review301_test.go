package main

import (
	"slices"
	"strings"
	"testing"
)

// Review #301: a mounter not told -adopt-older-state never passes it to a daemon.
func TestReview301AMounterPassesAdoptOlderStateOnlyWhenTold(t *testing.T) {
	cfg, err := parseCSI(strings.Fields("mounter -socket /run/m.sock -node-name worker-1 -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100"))
	if err != nil {
		t.Fatal(err)
	}
	if args := mountArgs(cfg, 1<<24+5, 7, "/var/lib/kubelet/g"); slices.Contains(args, "-adopt-older-state") {
		t.Fatalf("an untold mounter starts %q", args)
	}
}
