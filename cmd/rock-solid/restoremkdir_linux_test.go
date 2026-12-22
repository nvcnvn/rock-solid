package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// timed runs do and reports whether it ended within d.
func timed(d time.Duration, do func() error) (error, bool) {
	ch := make(chan error, 1)
	go func() { ch <- do() }()
	select {
	case err := <-ch:
		return err, true
	case <-time.After(d):
		return nil, false
	}
}

// A client that made one directory after the export, so holds 15 more slots, is paused across the
// restore and makes one more after it; a client started after the restore then makes three. Every
// mkdir ends.
func TestMkdirEndsBesideAClientFromBeforeARestore(t *testing.T) {
	r := newRestoreRun(t)
	other, err := os.MkdirTemp(os.Getenv("RS_FUSE_DIR"), "paused")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Unmount(other, unix.MNT_DETACH); _ = os.Remove(other) })
	var out output
	client := startNode(t, fmt.Sprintf("-node 3 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s",
		r.base, ctlGroup, freeBase(t, 1), r.base+1, other), &out)
	if !within(60*time.Second, func() bool { return mounted(other) }) {
		t.Fatalf("the client never mounted; it said:\n%s", out.String())
	}
	r.write(map[string][]byte{"kept": []byte("kept")})
	path := r.export()
	if err := os.Mkdir(filepath.Join(other, "lost"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = client.Process.Signal(syscall.SIGSTOP)
	at := time.Now()
	r.restore(path)
	t.Logf("the restore took %v", time.Since(at))
	_ = client.Process.Signal(syscall.SIGCONT)
	if !within(60*time.Second, func() bool { return os.WriteFile(filepath.Join(other, "back"), nil, 0o644) == nil }) {
		t.Fatalf("the client never came back; it said:\n%s", out.String())
	}
	if err, ok := timed(20*time.Second, func() error { return os.Mkdir(filepath.Join(other, "paused0"), 0o755) }); err != nil || !ok {
		t.Errorf("the paused client's mkdir: ended %v, %v", ok, err)
	}
	r.mountClient()
	for i := range 3 {
		if err, ok := timed(20*time.Second, func() error { return os.Mkdir(filepath.Join(r.mnt, fmt.Sprint("new", i)), 0o755) }); err != nil || !ok {
			t.Fatalf("mkdir %d of a client started after the restore: ended %v, %v", i, ok, err)
		}
	}
}
