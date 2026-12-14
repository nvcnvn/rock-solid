package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/testenv"
)

// WIP repro of #213: xfstests' t_truncate_cmtime, timed, on a storage node's mount and a client
// node's.
func TestBug213TruncateCmtime(t *testing.T) {
	base0 := os.Getenv("RS_FUSE_DIR")
	switch {
	case base0 == "":
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	case os.Geteuid() != 0:
		testenv.Skip(t, "mounting with allow_other needs root")
	}
	mnt, _ := os.MkdirTemp(base0, "mnt")
	cmnt, _ := os.MkdirTemp(base0, "cmnt")
	dir := testDir(t)
	base := freeBase(t, 3)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "mount-dev")
	device(t, dev, false)
	var out, cout output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s -mount 1:%s", base, ctlGroup, base+1, dev, mnt), &out)
	t.Cleanup(func() {
		for _, m := range []string{mnt, cmnt} {
			if mounted(m) {
				_ = unix.Unmount(m, unix.MNT_DETACH)
			}
		}
	})
	if !within(60*time.Second, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("no voter; node said:\n%s", out.String())
	}
	if code, said := admin(pc, "pool", "2", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatalf("pool: %d %s", code, said)
	}
	if code, said := volume(base, base+1, "-pool", "2", "-size", "1073741824"); code != 0 {
		t.Fatalf("volume: %d %s", code, said)
	}
	if !within(60*time.Second, func() bool { return mounted(mnt) }) {
		t.Fatalf("never mounted; node said:\n%s", out.String())
	}
	startNode(t, fmt.Sprintf("-node 3 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s",
		base, ctlGroup, freeBase(t, 1), base+1, cmnt), &cout)
	if !within(60*time.Second, func() bool { return mounted(cmnt) }) {
		t.Fatalf("client never mounted; it said:\n%s", cout.String())
	}
	for i := 4; i < 7; i++ {
		if err := unix.Unmount(cmnt, 0); err != nil {
			t.Fatalf("unmount: %v", err)
		}
		var o output
		startNode(t, fmt.Sprintf("-node %d -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s",
			i, base, ctlGroup, freeBase(t, 1), base+1, cmnt), &o)
		if !within(60*time.Second, func() bool { return mounted(cmnt) }) {
			t.Fatalf("client %d never mounted; it said:\n%s", i, o.String())
		}
	}
	ctlArgs := []string{"-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup)}
	timed := func(what string, f func() error) {
		done := make(chan struct{})
		go func() {
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				var b bytes.Buffer
				runStatus(append([]string{"mounts"}, ctlArgs...), &b, &b)
				runFacts(ctlArgs, &b, &b)
				t.Logf("%s still running at 10 s; status mounts and facts:\n%s", what, b.String())
			}
		}()
		start := time.Now()
		err := f()
		close(done)
		t.Logf("%s: %v (%v)", what, time.Since(start), err)
	}
	for _, m := range []string{mnt, cmnt} {
		file := filepath.Join(m, "f")
		for _, ftrunc := range []bool{false, true} {
			var fd int
			timed(m+" open", func() (err error) { fd, err = unix.Open(file, unix.O_RDWR|unix.O_CREAT|unix.O_TRUNC, 0o644); return err })
			timed("write", func() error { _, err := unix.Write(fd, []byte("this is a test string\x00")); return err })
			for _, size := range []int64{0, 123} {
				time.Sleep(time.Second)
				timed(fmt.Sprintf("truncate ftrunc=%v to %d", ftrunc, size), func() error {
					if ftrunc {
						return unix.Ftruncate(fd, size)
					}
					return unix.Truncate(file, size)
				})
			}
			timed("close", func() error { return unix.Close(fd) })
		}
	}
	for _, m := range []string{mnt, cmnt} {
		fd, err := unix.Open(filepath.Join(m, "g"), unix.O_RDWR|unix.O_CREAT, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		var down, up, wr, plain time.Duration
		const n = 100
		for i := 0; i < n; i++ {
			s := time.Now()
			_ = unix.Ftruncate(fd, int64(1000+i))
			down += time.Since(s)
			s = time.Now()
			_ = unix.Ftruncate(fd, 200000)
			up += time.Since(s)
			_ = unix.Ftruncate(fd, int64(500+i))
			s = time.Now()
			_, _ = unix.Pwrite(fd, buf, 300000)
			wr += time.Since(s)
			s = time.Now()
			_, _ = unix.Pwrite(fd, buf, 0)
			plain += time.Since(s)
		}
		t.Logf("%s per op: truncate down %v, truncate up %v, extending write after a truncate %v, write inside %v", m, down/n, up/n, wr/n, plain/n)
		_ = unix.Close(fd)
	}
	t.Logf("node 2 said:\n%s\nnode 3 said:\n%s", out.String(), cout.String())
}
