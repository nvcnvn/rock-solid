package fuse

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// The call another process's thread waits in is read from this kernel's /proc, that of one in a
// user namespace of its own too: dd fills a pipe nobody reads and waits in write.
func TestTheCallOfAnotherProcessIsReadFromThisKernel(t *testing.T) {
	if err := CallsReadable(); err != nil {
		t.Skipf("this process may read no other's call: %v", err)
	}
	for _, apart := range []bool{false, true} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = r.Close(), w.Close() }()
		c := exec.Command("dd", "if=/dev/zero", "bs=65536")
		c.Stdout = w
		if apart {
			c.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWUSER,
				UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
				GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}}}
		}
		if err := c.Start(); err != nil {
			if apart {
				t.Skipf("no user namespace to start a process in: %v", err)
			}
			t.Fatal(err)
		}
		defer func() { _ = c.Process.Kill(); _ = c.Wait() }()
		var got *fsclient.Creds
		for range 200 {
			if got = New(Config{}).opener(fsclient.Opener{PID: uint32(c.Process.Pid), Call: true}); got.Call == fsclient.CallWrite {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got.Call != fsclient.CallWrite {
			t.Errorf("in a user namespace of its own %t: a process that waits in write gives call %d", apart, got.Call)
		}
	}
}
