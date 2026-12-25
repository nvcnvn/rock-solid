package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// asKernel is name as mountinfo writes it.
func asKernel(name string) string {
	return strings.NewReplacer(" ", `\040`, "\t", `\011`, "\n", `\012`, `\`, `\134`, "#", `\043`).Replace(name)
}

// FuzzReviewMountPoint: bash reads the printed mount point as the one the kernel has, and it prints on one line of printable characters.
func FuzzReviewMountPoint(f *testing.F) {
	for _, s := range []string{"/a b", "/it's", "/$(x)", "/\\x41", "/\xff\xfe", "/a\\040b", "/-rf", "/~", "/!x", "/{a,b}", "/\u202ex", "/\u3164", "/é", "/a\rb", "/'\"`$"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		name = "/" + strings.ReplaceAll(name, "\x00", "")
		by := blockHolder("/nonexistent", "36 22 8:1 /r "+asKernel(name)+" rw - ext4 /dev/sda1 rw\n", "8:1")
		word, ok := strings.CutPrefix(by, "which is mounted at ")
		if !ok {
			t.Fatalf("%q: %q", name, by)
		}
		for _, r := range word {
			if r == utf8.RuneError || !unicode.IsPrint(r) {
				t.Fatalf("%q prints as %q", name, word)
			}
		}
		out, err := exec.Command("bash", "-c", "printf %s "+word).Output()
		if err != nil || string(out) != name {
			t.Fatalf("bash reads %s as %q, want %q (%v)", word, out, name, err)
		}
	})
}

// FuzzReviewMountinfo: no mountinfo, however malformed, panics or gives a holder of more than one line.
func FuzzReviewMountinfo(f *testing.F) {
	f.Add("36 22 8:1 / /mnt/a\\040b rw - ext4 /dev/sda1 rw\n", "8:1")
	f.Add("36 22 8:1 / \\", "8:1")
	f.Add("36 22 8:1 / \\9999\\777", "8:1")
	f.Fuzz(func(t *testing.T, mounts, dev string) {
		if strings.ContainsAny(dev, "/\x00") {
			return
		}
		if by := blockHolder("/nonexistent", mounts, dev); strings.ContainsAny(by, "\n\r\x1b") {
			t.Fatalf("%q", by)
		}
	})
}

// A mount point as long as those kubelet makes is given whole or not at all: a word cut short names another directory, or leaves a quote open.
func TestReviewALongMountPointIsNotCutToAnother(t *testing.T) {
	drive := "/dev/disk/by-id/nvme-SAMSUNG_MZQL23T8HCLS-00A07_S64HNE0T123456_1"
	for _, at := range []string{
		"/var/lib/kubelet/plugins/kubernetes.io/csi/local.csi.example.com/" + strings.Repeat("0123456789abcdef", 4) + "/globalmount/" + strings.Repeat("d", 40),
		"/var/lib/kubelet/pods/00000000-0000-0000-0000-000000000000/volumes/kubernetes.io~csi/pvc-00000000-0000-0000-0000-000000000000/mount/" + strings.Repeat("d", 40),
	} {
		by := blockHolder("/nonexistent", "36 22 8:1 / "+asKernel(at)+" rw - ext4 /dev/sda1 rw\n", "8:1")
		held := heldDrive(drive, by)
		_, word, _ := strings.Cut(held, "which is mounted at ")
		if out, err := exec.Command("bash", "-c", "printf %s "+word).CombinedOutput(); err != nil || string(out) != at {
			t.Errorf("a mount point of %d bytes prints as %s, which bash reads as %q (%v)", len(at), word, out, err)
		}
	}
}

// The search beside the loops, with the drive let go of, failed or still held, and the node stopped, at any time of it. For -race.
func TestReviewTheSearchRacesItsDrive(t *testing.T) {
	null, err := os.Open("/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = null.Close() }()
	many := make([]*os.File, 200)
	for i := range many {
		many[i] = null
	}
	for range 100 {
		openIn(t, "/bin/sleep", many...)
	}
	dir := testDir(t)
	c := runCtl(t, dir)
	for i := range 12 {
		a, b := filepath.Join(dir, fmt.Sprintf("a%d", i)), filepath.Join(dir, fmt.Sprintf("b%d", i))
		device(t, a, false)
		device(t, b, false)
		letGoA, letGoB := holdDrive(t, a), holdDrive(t, b)
		p, stop := runNodeStop(t, nodeConfig{Node: uint32(i + 2), Ctls: []voter{{1, local(c.Port)}}, Group: ctlGroup, Listen: local(freeBase(t, 3)), Devices: []string{a, b}, Class: "ssd"})
		time.Sleep(time.Duration(i) * 7 * time.Millisecond)
		switch i % 4 {
		case 0:
			letGoA()
		case 1:
			_ = os.Remove(b)
			letGoB()
		case 2:
			letGoA()
			letGoB()
		}
		if i%3 != 0 {
			time.Sleep(700 * time.Millisecond)
			if i%4 == 0 || i%4 == 2 {
				held := make(chan bool, 1)
				if !within(20*time.Second, func() bool {
					p.loops[0].mail.post(func(*core.Context) { held <- p.nm.nl.N.HeldBy(deviceID(a), "x") })
					return !<-held
				}) {
					t.Errorf("round %d: a drive let go of still counts as held", i)
				}
			}
		}
		at := time.Now()
		stop()
		if d := time.Since(at); d > 10*time.Second {
			t.Errorf("round %d: the node took %v to stop", i, d)
		}
		_ = os.Remove(a)
		_ = os.Remove(b)
	}
}

// Three voters and one node with two drives, the leader stopped and the node killed: the next leader is asked at once and again until it makes
// the pool, the node back after down with a third drive.
func TestReviewAPoolAcrossAChangeOfLeaderOfThree(t *testing.T) {
	for _, down := range []time.Duration{0, 3 * time.Second, 8 * time.Second} {
		t.Run(down.String(), func(t *testing.T) {
			ps, stops, vs := runVoters(t, 3)
			dir := testDir(t)
			var devs []string
			for i := range 3 {
				devs = append(devs, filepath.Join(dir, fmt.Sprintf("dev-%d", i)))
				device(t, devs[i], false)
			}
			var ctls []string
			for _, v := range vs {
				ctls = append(ctls, fmt.Sprintf("%d=%s", v.Node, v.Addr))
			}
			args := func(n int) string {
				s := fmt.Sprintf("-node 9 -ctl %s -group %d -listen 127.0.0.1:%d", strings.Join(ctls, ","), ctlGroup, freeBase(t, 4))
				for _, d := range devs[:n] {
					s += " -device " + d
				}
				return s
			}
			var out output
			cmd := startNode(t, args(1), &out)
			if !within(40*time.Second, func() bool {
				return onLeaderOf(t, ps, func(_ *core.Context, c *meta.Control) bool { return len(upDisks(c, 9)) == 1 })
			}) {
				t.Fatalf("never joined:\n%s", out.String())
			}
			time.Sleep(1500 * time.Millisecond)
			_ = unix.Kill(cmd.Process.Pid, unix.SIGKILL)
			killed := time.Now()
			var left []*ctl
			for i, p := range ps {
				if onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil }) {
					stops[i]()
					continue
				}
				left = append(left, p)
			}
			var again *os.Process
			var last string
			for time.Since(killed) < 60*time.Second {
				if again == nil && time.Since(killed) >= down {
					again = startNode(t, args(3), &out).Process
					t.Logf("%.1f s after the kill: the node is back", time.Since(killed).Seconds())
				}
				code, said := 0, ""
				for _, p := range left {
					if !onCtl(t, p, func(_ *core.Context, c *meta.Control) bool { return c != nil }) {
						continue
					}
					code, said = admin(p, "pool", "1", "-preset", "none")
					if said != last {
						t.Logf("%.1f s after the kill, exit %d: %s", time.Since(killed).Seconds(), code, strings.TrimSpace(said))
						last = said
					}
					if code == 0 {
						pgs := onLeaderOf(t, left, func(_ *core.Context, c *meta.Control) uint32 { return c.Pools()[0].Pool.PGCount })
						alive := again != nil && again.Signal(unix.Signal(0)) == nil
						t.Logf("made with %d PGs, 3 drives call for %d; the node runs: %v", pgs, chunkstore.PGCountFor(3, 1), alive)
						if want := chunkstore.PGCountFor(3, 1); pgs != want && down < 5*time.Second {
							t.Errorf("made with %d PGs, 3 drives call for %d; the node said:\n%s", pgs, want, out.String())
						}
						return
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			t.Errorf("no pool in 60 s: %s", last)
		})
	}
}

// A node that stops does not wait for a search stuck in the stat of a file under /dev on a mount that answers nothing.
func TestReviewAStuckSearchDoesNotKeepANodeFromStopping(t *testing.T) {
	if unix.Geteuid() != 0 {
		t.Skip("needs root")
	}
	drive := loopDrive(t, testDir(t))
	at, err := os.MkdirTemp("/dev", "rs-review-")
	if err != nil {
		t.Skip(err)
	}
	defer func() { _ = os.Remove(at) }()
	fuse, err := unix.Open("/dev/fuse", unix.O_RDWR, 0)
	if err != nil {
		t.Skip(err)
	}
	if err := unix.Mount("x", at, "fuse", 0, fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0", fuse)); err != nil {
		_ = unix.Close(fuse)
		t.Skip(err)
	}
	fd, err := unix.Open(at, unix.O_PATH, 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { driveHolders(ctx, []string{drive}); close(done) }()
	time.Sleep(2 * time.Second)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the search goes on 10 s after its node stopped")
	}
	_ = unix.Close(fuse)
	_ = unix.Unmount(at, unix.MNT_DETACH)
	_ = unix.Close(fd)
	<-done
}
