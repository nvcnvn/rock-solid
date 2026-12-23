package csi

import (
	"bufio"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Mounted reads the mount table, so it knows /proc as a mount and a plain directory as none, and
// undoes the table's escapes.
func TestMountedReadsTheMountTable(t *testing.T) {
	if !Mounted("/proc") || Mounted(t.TempDir()) {
		t.Fatalf("/proc mounted %v, a new directory mounted %v", Mounted("/proc"), Mounted(t.TempDir()))
	}
	if got := mountinfoEscapes.Replace(`/a\040b\134c`); got != `/a b\c` {
		t.Fatalf("unescaped %q", got)
	}
}

// A mount is found by every path mount(2) takes to it: with a slash at its end, through a link, a
// relative one and one of a link's own included.
func TestAMountIsFoundByAnyPathThatNamesIt(t *testing.T) {
	dir := t.TempDir()
	for name, to := range map[string]string{"abs": "/proc", "again": "abs", "root": "/", "loop": "loop", "plain": dir} {
		if err := os.Symlink(to, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]bool{"/proc": true, "/proc/": true, dir + "/abs": true, dir + "/abs/": true, dir + "/again": true,
		dir + "/root/proc": true, dir + "/loop": false, dir + "/plain": false, dir + "/none/x": false} {
		if got := Mounted(path); got != want {
			t.Errorf("%s: mounted %v, want %v", path, got, want)
		}
	}
}

// A mounter that dies takes its daemons with it, as one killed by an OOM or a crash does: the
// kernel kills each before a new mounter's daemons adopt their mounts. A daemon outlives the
// thread that asked for it, which Go ends when its goroutine exits locked to it. The mounter here
// is this test's binary run again, its daemon a sleep.
func TestADaemonDiesWithItsMounter(t *testing.T) {
	if os.Getenv("RS_CSI_MOUNTER") != "" {
		daemon := exec.Command("sleep", "60")
		started := make(chan error)
		for err := errMainThread; err == errMainThread; err = <-started {
			go func() {
				runtime.LockOSThread()
				if syscall.Gettid() == os.Getpid() {
					// Go keeps the main thread when its locked goroutine exits, so this one
					// holds it and the next asks from a thread that ends.
					started <- errMainThread
					select {}
				}
				started <- startDaemon(daemon)
			}()
		}
		if daemon.Process == nil {
			t.Fatal("the daemon did not start")
		}
		time.Sleep(100 * time.Millisecond)
		os.Stdout.WriteString(strconv.Itoa(daemon.Process.Pid) + "\n")
		time.Sleep(time.Minute)
		return
	}
	mounter := exec.Command(os.Args[0], "-test.run=^TestADaemonDiesWithItsMounter$")
	mounter.Env = append(os.Environ(), "RS_CSI_MOUNTER=1")
	out, err := mounter.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := mounter.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mounter.Process.Kill(); _ = mounter.Wait() }()
	line, err := bufio.NewReader(out).ReadString('\n')
	pid, perr := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || perr != nil {
		t.Fatalf("the mounter named no daemon: %q, %v", line, err)
	}
	if !alive(pid) {
		t.Fatal("the daemon died with the thread that asked for it")
	}
	_ = mounter.Process.Kill()
	_ = mounter.Wait()
	for range 100 {
		if !alive(pid) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("daemon %d outlived its mounter", pid)
}

var errMainThread = errors.New("on the main thread")

// alive reports whether process pid runs, not gone nor a zombie.
func alive(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	return err == nil && !strings.Contains(string(b), ") Z ")
}
