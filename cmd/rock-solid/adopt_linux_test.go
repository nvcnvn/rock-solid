package main

import (
	"bytes"
	"encoding/binary"
	"log"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// A rolled-back daemon whose mount's newest state is a later release's refuses it, naming the
// version and both ways out; with -adopt-older-state it adopts the copy before it and logs what
// that loses (#301).
func TestARolledBackDaemonRefusesTheOlderStateUnlessTold(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "state")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fd := int(f.Fd())
	if _, err := unix.Pwrite(fd, fuse.AppendState(nil, &fuse.State{Seq: 4, Session: 7, Handles: []fsclient.Handle{{Fh: 3, Ino: 9}}}), 0); err != nil {
		t.Fatal(err)
	}
	later := binary.LittleEndian.AppendUint64(binary.LittleEndian.AppendUint32(nil, 99), 5)
	if _, err := unix.Pwrite(fd, append(later, make([]byte, 200)...), 1<<30); err != nil {
		t.Fatal(err)
	}
	if _, err := (&mount{path: "/mnt/v1"}).readState(fd); err == nil || !strings.Contains(err.Error(), "version 99") || !strings.Contains(err.Error(), "-adopt-older-state") || !strings.Contains(err.Error(), "write 4") {
		t.Fatalf("refused with %v", err)
	}
	var b bytes.Buffer
	log.SetOutput(&b)
	defer log.SetOutput(os.Stderr)
	st, err := (&mount{path: "/mnt/v1", adoptOlder: true}).readState(fd)
	if err != nil || st.Seq != 4 || len(st.Handles) != 1 || !strings.Contains(b.String(), "AttrLost") || !strings.Contains(b.String(), "/mnt/v1") {
		t.Fatalf("adopted %+v, %v, logging %q", st, err, b.String())
	}
}
