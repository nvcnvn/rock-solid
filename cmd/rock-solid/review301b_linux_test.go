package main

import (
	"encoding/binary"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// Review #301: a mount's first state is write 0 (Daemon.State's NewState, before any Seq++). A
// later release that wrote once more (write 1) and was rolled back leaves write 0 as the older
// copy: the daemon must name the ways out and, told -adopt-older-state, adopt write 0. NewerError
// uses Older 0 for "no older copy", so both fail.
func TestReview301TheFlagAdoptsAMountsFirstState(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())
	if _, err := unix.Pwrite(fd, fuse.AppendState(nil, &fuse.State{Seq: 0, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}}), 0); err != nil {
		t.Fatal(err)
	}
	later := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(nil, 99), 1)
	if _, err := unix.Pwrite(fd, append(later, make([]byte, 200)...), 1<<30); err != nil {
		t.Fatal(err)
	}
	if _, err := (&mount{path: "/mnt/v1"}).readState(fd); err == nil || !strings.Contains(err.Error(), "-adopt-older-state") {
		t.Errorf("refused without naming the flag: %v", err)
	}
	if st, err := (&mount{path: "/mnt/v1", adoptOlder: true}).readState(fd); err != nil || len(st.Handles) != 1 {
		t.Errorf("told to adopt write 0: %+v, %v", st, err)
	}
}
