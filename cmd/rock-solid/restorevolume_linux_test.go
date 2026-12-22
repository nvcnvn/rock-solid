package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Through the kernel, a volume of 1500 files is deleted by mistake and its node killed once the
// control plane has the disks free its chunks. The restore says which volume that is, before and
// after; every file it brings back reads as written or, freed by then, as zeros, reads the same
// 10 s later, and takes writes.
func TestARestoreEndsTheDeletionOfAVolumeAndNamesIt(t *testing.T) {
	r := newRestoreRun(t)
	const files = 1500
	name := func(i int) string { return filepath.Join(r.mnt, fmt.Sprintf("f%d", i)) }
	body := func(i int) []byte { return bytes.Repeat([]byte{byte(i%251) + 1}, 5000) }
	for i := range files {
		if err := os.WriteFile(name(i), body(i), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	unix.Sync()
	path := r.export()
	var m meta.Membership
	if _, err := sendAdmin(r.cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		t.Fatal(err)
	}
	fs := meta.FS{Volume: 1}
	if err := fs.DeleteVolume(&meta.Volume{Pool: 1, Size: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if res, err := sendTxn(r.cfg.Peers, &m, &m.Plans[1], &fs.Txn, time.Now().Add(time.Minute)); err != nil || res.FailedCheck != -1 {
		t.Fatalf("the delete answered %+v, %v", res, err)
	}
	for end := time.Now().Add(time.Minute); !onCtl(t, r.pc, func(_ *core.Context, c *meta.Control) bool { return c != nil && len(c.SessionTable().Deleting) > 0 }); {
		if time.Now().After(end) {
			t.Fatal("the control plane never listed the volume as being deleted")
		}
	}
	said := r.restore(path)
	for _, want := range []string{"waiting for the control plane to take the restore, up to ", "the disks are freeing these volumes of the export now, which the restore ends: volume 1.", "a file of theirs may have holes, which read as zeros: volume 1."} {
		if !strings.Contains(said, want) {
			t.Errorf("the restore did not say %q", want)
		}
	}
	if strings.Contains(said, namedBefore) {
		t.Error("the cluster's first restore speaks of one before it")
	}
	r.mountClient()
	read := func() (whole int, got [files]byte) {
		for i := range files {
			b, err := os.ReadFile(name(i))
			if err != nil || len(b) != 5000 || !bytes.Equal(b, body(i)) && !bytes.Equal(b, make([]byte, 5000)) {
				t.Fatalf("file %d reads %d bytes that are neither its own nor zeros: %v", i, len(b), err)
			}
			if got[i] = b[0]; b[0] != 0 {
				whole++
			}
		}
		return whole, got
	}
	whole, first := read()
	t.Logf("%d of %d files are whole", whole, files)
	time.Sleep(10 * time.Second)
	if err := os.WriteFile("/proc/sys/vm/drop_caches", []byte("3"), 0); err != nil {
		t.Fatal(err)
	}
	if again, second := read(); second != first {
		t.Fatalf("%d files are whole 10 s after %d were", again, whole)
	}
	r.write(map[string][]byte{"f0": body(1), "new": body(2)})
	r.expect(map[string][]byte{"f0": body(1), "new": body(2)})
}
