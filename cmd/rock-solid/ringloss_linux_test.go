package main

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// heldMounts is twoMounts whose second mount a holder keeps, and a call that kills the daemon of that mount and starts
// one that adopts it, which keeps its write buffers for the next unless told "nothing", as the first is by first.
func heldMounts(t *testing.T, first string) (mnts [2]string, restart func(keeps string) (pid int), sock string) {
	t.Helper()
	sock = filepath.Join(t.TempDir(), "holder.sock")
	mnts, _ = twoMountsBy(t, func(args string, out *output) {
		go runHolder([]string{"-socket", sock}, out)
		if !within(10*time.Second, func() bool { _, err := os.Stat(sock); return err == nil }) {
			t.Fatalf("the holder never listened: %s", out.String())
		}
		// A shell started before any file of the mount is open starts the daemons: a child of the test process closes the
		// files it inherits, and the FLUSH of each waits for the daemon that this child is to become.
		sh := exec.Command("bash", "-c", `p=; while read -r keeps; do [ -z "$p" ] || { kill -9 $p; wait $p; }; RS_NODE_KEEPS=$keeps "$0" -test.run='^TestNodeProcess$' -test.v </dev/null & p=$!; echo $p >&3; done; kill -9 $p; wait $p`, os.Args[0])
		sh.Env = append(os.Environ(), "RS_NODE_ARGS=-recorder= "+args+" -holder "+sock)
		sh.Stdout, sh.Stderr = out, out
		up, upW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		sh.ExtraFiles = []*os.File{upW}
		in, err := sh.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := sh.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = in.Close()
			_ = sh.Wait()
			_ = up.Close()
			_ = upW.Close()
			if t.Failed() {
				t.Logf("the daemons on %s said:\n%s", args, out.String())
			}
		})
		said := bufio.NewReader(up)
		restart = func(keeps string) (pid int) {
			if _, err := fmt.Fprintln(in, keeps); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fscanln(said, &pid); err != nil {
				t.Fatal(err)
			}
			return pid
		}
		restart(first)
	})
	return mnts, restart, sock
}

// A synced write by io_uring past the end is the first call to report what its daemon's crash lost. Linux truncates the
// file to the size it knew after it (since 6.13 also without O_DIRECT, through the direct handle that an open beside
// a loss gives), which takes no byte that another node wrote past that size and fsynced, nor the write's own.
func TestALossReportedToARingCutsNoOtherNodesBytes(t *testing.T) {
	mnts, restart, _ := heldMounts(t, "nothing")
	r := newDeepRing(t)
	open := func(m int, name string, flags int) int {
		fd, err := unix.Open(filepath.Join(mnts[m], name), unix.O_CLOEXEC|unix.O_RDWR|flags, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		return fd
	}
	write := func(fd int, id uint64, off int64, sync bool) {
		if _, err := unix.Pwrite(fd, aligned(id, 4096), off); err != nil {
			t.Fatal(err)
		}
		if sync {
			if err := unix.Fsync(fd); err != nil {
				t.Fatal(err)
			}
		}
	}
	flags := map[string]int{"plain": 0, "direct": unix.O_DIRECT}
	for name := range flags {
		fd := open(1, name, unix.O_CREAT)
		defer func() { _ = unix.Close(fd) }()
		write(fd, 1, 0, true)
	}
	// Once the node has a grant of space, its plain writes stay in its buffer, which the crash loses.
	if err := os.WriteFile(filepath.Join(mnts[1], "warm"), aligned(1, 16<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	for name := range flags {
		fd := open(1, name, 0)
		defer func() { _ = unix.Close(fd) }()
		write(fd, 2, 0, false)
	}
	restart("nothing")
	for name, flag := range flags {
		fd := open(1, name, unix.O_DSYNC|flag)
		other := open(0, name, 0)
		write(other, 9, 8192, true)
		_ = unix.Close(other)
		r.put(fd, aligned(3, 4096), 4096, 0, 7)
		_, res := r.next(1)
		_ = unix.Close(fd)
		if res != -int32(unix.EIO) {
			t.Errorf("%s: setup: the ring's write answered %d, not the loss", name, res)
		}
		if b, err := os.ReadFile(filepath.Join(mnts[0], name)); err != nil || len(b) != 12288 || !bytes.Equal(b[8192:], aligned(9, 4096)) || !bytes.Equal(b[4096:8192], aligned(3, 4096)) {
			t.Errorf("%s: the file has %d bytes, %v; another node fsynced up to 12288, and the ring's write is stored", name, len(b), err)
		}
	}
}
