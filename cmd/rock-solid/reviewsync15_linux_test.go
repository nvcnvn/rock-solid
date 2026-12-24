package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// heldMounts is twoMounts with the second mount kept by a holder, and a call that kills its daemon and starts a
// successor, which adopts it. RS_REVIEW_BIN is a built rock-solid, for its holder.
func heldMounts(t *testing.T) (mnts [2]string, restart func(down time.Duration)) {
	bin, base0 := os.Getenv("RS_REVIEW_BIN"), os.Getenv("RS_FUSE_DIR")
	if bin == "" || base0 == "" || os.Geteuid() != 0 {
		t.Skip("needs root, RS_FUSE_DIR and RS_REVIEW_BIN")
	}
	for i := range mnts {
		var err error
		if mnts[i], err = os.MkdirTemp(base0, "mnt"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(mnts[i]) })
	}
	dir := testDir(t)
	sock := filepath.Join(t.TempDir(), "h.sock")
	holder := exec.Command(bin, "holder", "-socket", sock)
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Process.Kill(); _ = holder.Wait() })
	base := freeBase(t, 5)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "held-mounts-dev")
	device(t, dev, false)
	var outs [2]output
	args := fmt.Sprintf("-ctl 1=127.0.0.1:%d -group %d", base, ctlGroup)
	startNode(t, fmt.Sprintf("-node 2 %s -listen 127.0.0.1:%d -device %s -mount 1:%s", args, base+1, dev, mnts[0]), &outs[0])
	client := fmt.Sprintf("-node 3 %s -listen 127.0.0.1:%d -peers 2=127.0.0.1:%d -role client -mount 1:%s -holder %s", args, base+3, base+1, mnts[1], sock)
	// A process that holds files of the mount can't start its daemon: the child's exec closes them, and each close's
	// FLUSH waits for the daemon. So a shell started before any is open does.
	sh := exec.Command("bash", "-c", `p=; while read -r d; do [ -z "$p" ] || { kill -9 $p; wait $p; }; sleep $d; "$0" -test.run='^TestNodeProcess$' -test.v </dev/null & p=$!; echo up >&3; done; kill -9 $p; wait $p`, os.Args[0])
	sh.Env = append(os.Environ(), "RS_NODE_ARGS=-recorder= "+client)
	sh.Stdout, sh.Stderr = &outs[1], &outs[1]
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
	t.Cleanup(func() { _ = in.Close(); _ = sh.Wait() })
	restart = func(down time.Duration) {
		_, _ = fmt.Fprintf(in, "%.3f\n", down.Seconds())
		_, _ = up.Read(make([]byte, 3))
	}
	restart(0)
	t.Cleanup(func() {
		for _, mnt := range mnts {
			if mounted(mnt) {
				_ = unix.Unmount(mnt, unix.MNT_DETACH)
			}
		}
		if t.Failed() {
			s := outs[1].String()
			t.Logf("node 3 said:\n%s", s[max(0, len(s)-3000):])
		}
	})
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatal("no first data group")
	}
	if code, said := admin(pc, "pool", "2", "-replicas", "1", "-min-live", "1", "-failure-domain", "disk", "-pg-count", "8"); code != 0 {
		t.Fatal(said)
	}
	if code, said := volume(base, base+1, "-pool", "2", "-size", "1073741824"); code != 0 {
		t.Fatal(said)
	}
	if !within(60*time.Second, func() bool { return mounted(mnts[0]) && mounted(mnts[1]) }) {
		t.Fatalf("no mounts: %s", outs[1].String())
	}
	return mnts, restart
}

func warm(t *testing.T, mnt string) {
	if err := os.WriteFile(filepath.Join(mnt, "warm"), aligned(1, 16<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
}

// A synced write by io_uring past the end, the first call to report what a daemon's crash lost, takes no other
// node's fsynced bytes with it.
func TestReviewALossReportedToARingCutsNoOtherNodesBytes(t *testing.T) {
	for _, flags := range []int{0, unix.O_DIRECT} {
		t.Run(fmt.Sprintf("flags=%#x", flags), func(t *testing.T) {
			mnts, restart := heldMounts(t)
			r := newDeepRing(t)
			path := func(m int) string { return filepath.Join(mnts[m], "log") }
			old, err := unix.Open(path(1), unix.O_CLOEXEC|unix.O_RDWR|unix.O_CREAT, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(old)
			if _, err := unix.Pwrite(old, aligned(1, 4096), 0); err != nil {
				t.Fatal(err)
			}
			if err := unix.Fsync(old); err != nil {
				t.Fatal(err)
			}
			warm(t, mnts[1])
			if _, err := unix.Pwrite(old, aligned(2, 4096), 0); err != nil {
				t.Fatal(err)
			}
			restart(0)
			fd, err := unix.Open(path(1), unix.O_CLOEXEC|unix.O_RDWR|unix.O_DSYNC|flags, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer unix.Close(fd)
			other, err := unix.Open(path(0), unix.O_CLOEXEC|unix.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := unix.Pwrite(other, aligned(9, 4096), 8192); err != nil {
				t.Fatal(err)
			}
			if err := unix.Fsync(other); err != nil {
				t.Fatal(err)
			}
			_ = unix.Close(other)
			r.put(fd, aligned(3, 4096), 4096, 0, 7)
			_, res := r.next(1)
			b, err := os.ReadFile(path(0))
			t.Logf("the ring's write answered %d; the other node then reads %d bytes, %v", res, len(b), err)
			if res != -int32(unix.EIO) {
				t.Errorf("setup: the write reported no loss")
			}
			if len(b) != 12288 || !bytes.Equal(b[8192:], aligned(9, 4096)) {
				t.Errorf("the other node fsynced bytes up to 12288; the file has %d", len(b))
			}
		})
	}
}

// A daemon killed at random again and again under 16 synced writes in flight and plain ones beside, its successors
// adopting the mount: each page holds the last write of it answered, or a later one; a loss is told and then ends.
func TestReviewSyncedWritesOutliveRandomKills(t *testing.T) {
	const page, pages, files = 4096, 1024, 4
	mnts, restart := heldMounts(t)
	r := newDeepRing(t)
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewPCG(seed, 0))
	var fd, plain [files]int
	name := func(m, f int) string { return filepath.Join(mnts[m], fmt.Sprint("load", f)) }
	open := func(f int) {
		flags := unix.O_RDWR | unix.O_DSYNC
		if f%2 == 0 {
			flags |= unix.O_DIRECT
		}
		var err error
		if fd[f], err = unix.Open(name(1, f), flags|unix.O_CLOEXEC, 0); err != nil {
			t.Fatal(err)
		}
	}
	for f := range files {
		// Each file at its full size, so that a failed call truncates nothing.
		if err := os.WriteFile(name(1, f), aligned(1, pages*page), 0o644); err != nil {
			t.Fatal(err)
		}
		open(f)
		var err error
		if plain[f], err = unix.Open(name(1, f), unix.O_CLOEXEC|unix.O_RDWR, 0); err != nil {
			t.Fatal(err)
		}
	}
	warm(t, mnts[1])
	type write struct {
		f, p int
		b    []byte
	}
	acked, sent, busy := map[[2]int]uint64{}, map[[2]int]uint64{}, map[[2]int]bool{}
	inFlight, id := map[uint64]write{}, uint64(1)
	n, eio, queued := 0, 0, 0
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		b := aligned(3, page)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = unix.Pwrite(plain[i%files], b, int64(i*7%(pages/2)*2+1)*page)
			time.Sleep(300 * time.Microsecond)
		}
	}()
	for round := range 8 {
		wait, down := time.Duration(300+rng.IntN(1500))*time.Millisecond, time.Duration(rng.IntN(1500))*time.Millisecond
		done := make(chan struct{})
		go func() { time.Sleep(wait); restart(down); close(done) }()
		before, was, open16, end := n, eio, true, time.Time{}
		for {
			for open16 && len(inFlight) < 16 {
				w := write{f: rng.IntN(files), p: rng.IntN(pages/2) * 2}
				k := [2]int{w.f, w.p}
				if busy[k] {
					continue
				}
				id++
				w.b = aligned(id, page)
				sent[k], busy[k], inFlight[id] = id, true, w
				r.put(fd[w.f], w.b, int64(w.p)*page, 0, id)
				queued++
			}
			if len(inFlight) == 0 {
				break
			}
			tag, res := r.next(queued)
			queued = 0
			w := inFlight[tag]
			k := [2]int{w.f, w.p}
			delete(inFlight, tag)
			delete(busy, k)
			switch res {
			case page:
				acked[k] = tag
				n++
			case -int32(unix.EIO):
				eio++
			default:
				t.Fatalf("a write answered %d", res)
			}
			select {
			case <-done:
				if end.IsZero() {
					end = time.Now().Add(700 * time.Millisecond)
				}
			default:
			}
			open16 = end.IsZero() || time.Now().Before(end)
		}
		t.Logf("round %d: killed after %v, down %v: %d answered, %d EIO", round, wait, down, n-before, eio-was)
		if eio-was > 4*files {
			t.Errorf("round %d: %d writes failed, for at most %d losses", round, eio-was, files)
		}
		// A handle opened while a loss may wait, and one that was open at it.
		f := round % files
		_ = unix.Close(fd[f])
		open(f)
	}
	close(stop)
	<-stopped
	bad := 0
	for f := range files {
		b, err := os.ReadFile(name(0, f))
		if err != nil {
			t.Fatal(err)
		}
		for k, a := range acked {
			if k[0] != f {
				continue
			}
			got := binary.NativeEndian.Uint64(b[k[1]*page:]) >> 32
			if !bytes.Equal(b[k[1]*page:][:page], aligned(got, page)) || got < a || got > sent[k] {
				if bad++; bad < 5 {
					t.Errorf("file %d page %d: write %d was answered, %d sent last, the other node reads %d", f, k[1], a, sent[k], got)
				}
			}
		}
	}
	t.Logf("%d answered, %d EIO, %d pages wrong of %d", n, eio, bad, len(acked))
}
