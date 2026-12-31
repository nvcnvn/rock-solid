package main

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// warm has the node hold a grant of space, under which its plain writes stay in its buffer.
func warm(t *testing.T, mnt string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(mnt, "warm"), aligned(1, 16<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
}

// keptFile is a file a program writes on a mount whose daemon is killed, with the bytes its answered writes left.
type keptFile struct {
	f    *os.File
	want []byte
}

func newKeptFile(t *testing.T, mnt, name string) *keptFile {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(mnt, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return &keptFile{f: f}
}

func (k *keptFile) write(t *testing.T, b []byte, off int) {
	t.Helper()
	if n, err := k.f.WriteAt(b, int64(off)); err != nil || n != len(b) {
		t.Fatalf("a write of %d bytes at %d of %s: %d, %v", len(b), off, k.f.Name(), n, err)
	}
	k.want = append(k.want, make([]byte, max(0, off+len(b)-len(k.want)))...)
	copy(k.want[off:], b)
}

func (k *keptFile) check(t *testing.T, mnt, when string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(mnt, filepath.Base(k.f.Name())))
	if err != nil || !bytes.Equal(got, k.want) {
		at := 0
		for at < min(len(got), len(k.want)) && got[at] == k.want[at] {
			at++
		}
		t.Fatalf("%s, %s has %d bytes, %v, the first wrong one at %d; its answered writes make %d", when, k.f.Name(), len(got), err, at, len(k.want))
	}
}

// A daemon killed at any moment under a program that writes loses no answered write: no call of the program fails, and what it wrote is read
// on both nodes. A new daemon takes about a second to answer writes at pace, longer
// than most of these live, so every second kill waits until its daemon has answered some.
func TestAKilledDaemonsAnsweredWritesAreAllThere(t *testing.T) {
	const kills, met = 30, 20
	mnts, restart, _ := heldMounts(t, "")
	warm(t, mnts[1])
	var files []*keptFile
	for _, name := range []string{"a", "b", "c"} {
		files = append(files, newKeptFile(t, mnts[1], name))
	}
	seed := uint64(time.Now().UnixNano())
	rng, stop := rand.New(rand.NewPCG(seed, 1)), make(chan struct{})
	var writes atomic.Int64
	var done sync.WaitGroup
	done.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			k := files[rng.IntN(len(files))]
			b := make([]byte, 1+rng.IntN(9000))
			for i := range b {
				b[i] = byte(rng.Uint32())
			}
			off := len(k.want)
			if rng.IntN(2) == 0 {
				off = rng.IntN(len(k.want) + 1)
			}
			if off > 4<<20 {
				off = rng.IntN(4 << 20)
			}
			if n, err := k.f.WriteAt(b, int64(off)); err != nil || n != len(b) {
				t.Errorf("seed %d: write %d, of %d bytes at %d: %d, %v", seed, writes.Load(), len(b), off, n, err)
				return
			}
			k.want = append(k.want, make([]byte, max(0, off+len(b)-len(k.want)))...)
			copy(k.want[off:], b)
			if writes.Add(1); rng.IntN(200) == 0 {
				if err := k.f.Sync(); err != nil {
					t.Errorf("seed %d: an fsync after %d writes: %v", seed, writes.Load(), err)
					return
				}
			}
			if rng.IntN(20) == 0 {
				time.Sleep(time.Duration(rng.IntN(5)) * time.Millisecond)
			}
		}
	})
	kill := rand.New(rand.NewPCG(seed, 2))
	for i := range kills {
		if before := writes.Load(); i%2 == 1 && !within(time.Minute, func() bool { return t.Failed() || writes.Load() >= before+met }) {
			t.Errorf("seed %d: before kill %d the daemon answered %d writes in a minute, not %d", seed, i, writes.Load()-before, met)
			break
		}
		time.Sleep(time.Duration(50+kill.IntN(500)) * time.Millisecond)
		restart("")
	}
	close(stop)
	done.Wait()
	t.Logf("seed %d: %d writes across %d kills", seed, writes.Load(), kills)
	if t.Failed() {
		return
	}
	for _, k := range files {
		k.check(t, mnts[1], "before an fsync")
		if err := k.f.Sync(); err != nil {
			t.Fatal(err)
		}
		k.check(t, mnts[0], "on the other node")
	}
}

// The release before takes the mount of a daemon that crashed, as in a rollback, and knows no kept buffer: it tells of the loss once. The daemon
// after it takes none of the entries that lie there still, and keeps its own writes across its own crash.
func TestARollbackTellsOfTheKeptWritesAndTheNextUpgradeKeepsItsOwn(t *testing.T) {
	mnts, restart, _ := heldMounts(t, "")
	warm(t, mnts[1])
	k := newKeptFile(t, mnts[1], "f")
	k.write(t, aligned(1, 8192), 0)
	if err := k.f.Sync(); err != nil {
		t.Fatal(err)
	}
	k.write(t, aligned(2, 4096), 0)
	restart("nothing")
	told := k.f.Sync()
	// A write the node had no grant of space for is stored before its answer, so the crash loses none.
	got, err := os.ReadFile(filepath.Join(mnts[0], "f"))
	if err != nil || len(got) != 8192 {
		t.Fatalf("the other node reads %d bytes, %v", len(got), err)
	}
	stored := bytes.Equal(got, k.want)
	t.Logf("the crash lost the last write: %v; the fsync after it: %v", !stored, told)
	if !stored && told == nil {
		t.Fatal("the release before says nothing of the writes it lost")
	}
	if stored && told != nil {
		t.Fatalf("the release before tells of a loss, and the write is stored: %v", told)
	}
	k.write(t, aligned(3, 4096), 0)
	if err := k.f.Sync(); err != nil {
		t.Fatalf("an fsync after the one that told of the loss: %v", err)
	}
	restart("")
	k.check(t, mnts[1], "after the upgrade")
	k.write(t, aligned(4, 4096), 4096)
	restart("")
	if err := unix.Fsync(int(k.f.Fd())); err != nil {
		t.Fatalf("an fsync after a crash that lost nothing: %v", err)
	}
	k.check(t, mnts[0], "on the other node")
}

// A daemon that can write its mount's state no more, and can't have the holder drop the mount, stops by itself before it answers: an
// append under a lock, whose place only that state would tell. Its successor has every answered write, and the append in the file once.
func TestADaemonThatCannotWriteItsStateLeavesTheMountToItsSuccessor(t *testing.T) {
	mnts, restart, sock := heldMounts(t, "")
	pid := restart("")
	warm(t, mnts[1])
	k := newKeptFile(t, mnts[1], "f")
	k.write(t, aligned(1, 8192), 0)
	if err := k.f.Sync(); err != nil {
		t.Fatal(err)
	}
	a, err := os.OpenFile(k.f.Name(), os.O_RDWR|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	if err := unix.FcntlFlock(a.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
		t.Fatal(err)
	}
	append := func(id uint64) error {
		b := aligned(id, 4096)
		k.want = slices.Concat(k.want, b)
		_, err := a.Write(b)
		return err
	}
	if err := append(2); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(os.Rename(sock, sock+"-away"), unix.Prlimit(pid, unix.RLIMIT_FSIZE, &unix.Rlimit{}, nil)); err != nil {
		t.Fatal(err)
	}
	last := make(chan error, 1)
	go func() { last <- append(3) }()
	stopped, early := within(30*time.Second, func() bool {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		return err != nil || bytes.Contains(b, []byte(") Z "))
	}), len(last)
	if err := os.Rename(sock+"-away", sock); err != nil {
		t.Fatal(err)
	}
	restart("")
	if !stopped || early != 0 {
		t.Fatalf("with its state unwritten and its holder gone the daemon stopped: %v, and answered the append: %v", stopped, early != 0)
	}
	if err := <-last; err != nil {
		t.Fatalf("the append sent again to the successor: %v", err)
	}
	k.check(t, mnts[1], "after the successor")
	if err := k.f.Sync(); err != nil {
		t.Fatal(err)
	}
	k.check(t, mnts[0], "on the other node")
}

// A second daemon started beside a live one, the way a supervisor that lost sight of it would, leaves the mount to it: it ends by itself, and
// every answered write, before and after, is there after the first one's kill.
func TestASecondDaemonLeavesALiveOneItsMount(t *testing.T) {
	mnts, restart, _ := heldMounts(t, "")
	warm(t, mnts[1])
	k := newKeptFile(t, mnts[1], "f")
	pid := restart("")
	k.write(t, aligned(1, 8192), 0)
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(os.Args[0], "-test.run=^TestNodeProcess$", "-test.v")
	for _, e := range bytes.Split(env, []byte{0}) {
		if len(e) > 0 {
			c.Env = append(c.Env, regexp.MustCompile(`-listen \S+`).ReplaceAllString(string(e), "-listen 127.0.0.1:0"))
		}
	}
	var out bytes.Buffer
	c.Stdout, c.Stderr = &out, &out
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	for i := range 20 {
		k.write(t, aligned(uint64(i+2), 4096), 4096*i)
		time.Sleep(100 * time.Millisecond)
	}
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = c.Process.Kill()
		<-done
		t.Errorf("the second daemon goes on beside the first after 22 s:\n%s", out.String())
	}
	if !bytes.Contains(out.Bytes(), []byte("still serves the mount")) {
		t.Errorf("the second daemon said:\n%s", out.String())
	}
	k.write(t, aligned(99, 4096), 4096*30)
	restart("")
	k.check(t, mnts[1], "after the first one's kill")
	if err := k.f.Sync(); err != nil {
		t.Fatal(err)
	}
	k.check(t, mnts[0], "on the other node")
}
