package main

import (
	"encoding/binary"
	"errors"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
)

// Review #301: -adopt-older-state reaches the mount the daemon builds.
func TestReview301TheFlagReachesTheMount(t *testing.T) {
	cfg, err := parseCSI(strings.Fields("mounter -socket /run/m.sock -node-name worker-1 -ctl 1=10.0.0.1:7000 -peers 2=10.0.0.2:7100 -adopt-older-state"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := parseNode(mountArgs(cfg, 1<<24+5, 7, "/mnt/v1")[1:])
	if err != nil {
		t.Fatal(err)
	}
	if m := newMount(n, nil, nil); !m.adoptOlder {
		t.Fatal("the mount ignores -adopt-older-state")
	}
}

// Review #301: with -adopt-older-state, a state both of whose copies are a later release's is
// still refused: there is no older copy to adopt.
func TestReview301TheFlagStillRefusesWhenBothCopiesAreLater(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())
	for slot, seq := range []uint64{6, 5} {
		later := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(nil, 99), seq)
		if _, err := unix.Pwrite(fd, append(later, make([]byte, 200)...), int64(slot)<<30); err != nil {
			t.Fatal(err)
		}
	}
	var newer *fuse.NewerError
	if _, err := (&mount{path: "/mnt/v1", adoptOlder: true}).readState(fd); !errors.As(err, &newer) || !strings.Contains(err.Error(), "no copy before it") || !strings.Contains(err.Error(), "run a release that reads version 99") {
		t.Fatalf("both copies later, told to adopt: %v", err)
	}
}
