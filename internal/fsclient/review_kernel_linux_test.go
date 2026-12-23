package fsclient

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// kmount serves h's machine to this machine's kernel at dir. race, once set, runs as a second node just before
// each Txn of an UNLINK, RMDIR or RENAME is applied.
type kmount struct {
	h    *mount
	dir  string
	fd   int
	do   chan func()
	race func(o *mount)
	// other is the second node, one mount throughout, as its requests' numbers name their replay records.
	other *mount
	// tries counts the Txns race ran before.
	tries int
}

func kernelMount(t *testing.T) *kmount {
	base := os.Getenv("RS_FUSE_DIR")
	if base == "" || os.Geteuid() != 0 {
		t.Skip("wants root and RS_FUSE_DIR, a directory to mount under")
	}
	dir, err := os.MkdirTemp(base, "mnt")
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount("rock-solid:review", dir, "fuse.rock-solid", unix.MS_NOSUID|unix.MS_NODEV,
		fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other,default_permissions", fd)); err != nil {
		t.Fatal(err)
	}
	k := &kmount{h: newMount(t, Config{}), dir: dir, fd: fd, do: make(chan func())}
	k.other = k.h.another()
	done := make(chan struct{})
	go func() { defer close(done); k.serve(t) }()
	t.Cleanup(func() {
		_ = unix.Unmount(dir, unix.MNT_DETACH)
		<-done
		_ = unix.Close(fd)
		_ = os.Remove(dir)
	})
	return k
}

func (k *kmount) serve(t *testing.T) {
	h, start, buf := k.h, time.Now(), make([]byte, 2<<20)
	for {
		select {
		case f := <-k.do:
			f()
		default:
		}
		_, _ = unix.Poll([]unix.PollFd{{Fd: int32(k.fd), Events: unix.POLLIN}}, 5)
		n, err := unix.Read(k.fd, buf)
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) || errors.Is(err, unix.ENOENT) {
			continue
		}
		if err != nil {
			return
		}
		var r fuseproto.Request
		if err := fuseproto.Decode(buf[:n], &r); err != nil {
			_, _ = unix.Write(k.fd, fuseproto.AppendError(nil, r.Unique, fuseproto.ENOSYS))
			continue
		}
		if r.Opcode == fuseproto.OpInit {
			o, err := Negotiate(&r.Init)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = unix.Write(k.fd, fuseproto.AppendInit(nil, r.Unique, &o))
			continue
		}
		h.now = time.Now().UnixNano()
		h.ctx.Now = core.Tick(time.Since(start).Microseconds())
		h.m.left = h.ctx.Now + meta.SessionLease
		raced := k.race != nil && (r.Opcode == fuseproto.OpUnlink || r.Opcode == fuseproto.OpRmdir || r.Opcode == fuseproto.OpRename)
		h.replies = nil
		h.held = raced
		h.m.Request(&h.ctx, h.now, &r, &h.out)
		h.serve()
		for raced && len(h.reads)+len(h.sent) > 0 {
			if len(h.reads) > 0 {
				rd := h.reads[0]
				h.reads = h.reads[1:]
				h.answerRead(rd)
			} else {
				if k.race != nil {
					k.tries++
					k.other.now, k.other.ctx.Now = h.now, h.ctx.Now
					k.other.m.left = h.m.left
					k.race(k.other)
				}
				s := h.sent[0]
				h.sent = h.sent[1:]
				h.answerTxn(s)
			}
			h.serve()
		}
		h.held = false
		for _, b := range h.replies {
			_, _ = unix.Write(k.fd, b)
		}
	}
}

// with runs f between two requests.
func (k *kmount) with(f func()) {
	done := make(chan struct{})
	k.do <- func() { f(); close(done) }
	<-done
}

func (k *kmount) at(name string) string { return filepath.Join(k.dir, name) }

// once is a race that runs moves, pairs of names of the root, one time.
func (k *kmount) once(moves ...string) {
	k.with(func() {
		k.race = func(o *mount) {
			k.race = nil
			for i := 0; i < len(moves); i += 2 {
				o.ok(o.rename(meta.RootInode, moves[i], meta.RootInode, moves[i+1]))
			}
		}
	})
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Another node moves d to k and e to d, while this node, where a process has d open as its working directory or
// a listing would, runs rmdir d.
func TestReview476RmdirOfAReplacedDirectoryLeavesTheMovedOneUsable(t *testing.T) {
	k := kernelMount(t)
	for _, d := range []string{"d", "e"} {
		must(t, os.Mkdir(k.at(d), 0o755))
	}
	in, err := os.Open(k.at("d"))
	must(t, err)
	defer in.Close()
	k.once("d", "k", "e", "d")
	t.Logf("rmdir d: %v", unix.Rmdir(k.at("d")))
	for _, wait := range []time.Duration{0, 1500 * time.Millisecond} {
		time.Sleep(wait)
		_, err := os.ReadDir(k.at("k"))
		werr := os.WriteFile(k.at("k/new"), nil, 0o644)
		if err != nil || werr != nil {
			t.Errorf("%v later: k, a directory nobody removed: ls: %v, touch k/new: %v", wait, err, werr)
		}
	}
}

// Another node moves d to k and e to d, while this node runs mv d g.
func TestReview476RenameOfAReplacedDirectoryNamesTheOneItMoved(t *testing.T) {
	k := kernelMount(t)
	for _, d := range []string{"d", "e"} {
		must(t, os.Mkdir(k.at(d), 0o755))
	}
	k.once("d", "k", "e", "d")
	t.Logf("mv d g: %v", unix.Rename(k.at("d"), k.at("g")))
	t.Logf("touch g/new: %v", os.WriteFile(k.at("g/new"), nil, 0o644))
	time.Sleep(1500 * time.Millisecond)
	_, inG := os.Stat(k.at("g/new"))
	_, inK := os.Stat(k.at("k/new"))
	if inK == nil {
		t.Errorf("a file made as g/new is in k: stat g/new: %v, k/new: %v", inG, inK)
	}
}

// The same three, but the other node is done before the call is made, and this kernel still caches the names.
func TestReview476EarlierADirectoryReplacedBeforeTheCallIsMade(t *testing.T) {
	set := func(t *testing.T, call func(k *kmount) error, moves ...string) *kmount {
		k := kernelMount(t)
		for _, d := range []string{"d", "e", "x"} {
			must(t, os.Mkdir(k.at(d), 0o755))
		}
		for _, d := range []string{"d", "e"} {
			in, err := os.Open(k.at(d))
			must(t, err)
			t.Cleanup(func() { _ = in.Close() })
		}
		k.with(func() {
			o := k.other
			for i := 0; i < len(moves); i += 2 {
				o.ok(o.rename(meta.RootInode, moves[i], meta.RootInode, moves[i+1]))
			}
		})
		time.Sleep(300 * time.Millisecond)
		t.Logf("the call: %v", call(k))
		return k
	}
	t.Run("rmdir", func(t *testing.T) {
		k := set(t, func(k *kmount) error { return unix.Rmdir(k.at("d")) }, "d", "k", "x", "d")
		if _, err := os.ReadDir(k.at("k")); err != nil {
			t.Errorf("ls k: %v", err)
		}
	})
	t.Run("rename", func(t *testing.T) {
		k := set(t, func(k *kmount) error { return unix.Rename(k.at("d"), k.at("g")) }, "d", "k", "x", "d")
		must(t, os.WriteFile(k.at("g/new"), nil, 0o644))
		time.Sleep(1500 * time.Millisecond)
		if _, err := os.Stat(k.at("k/new")); err == nil {
			t.Error("a file made as g/new is in k")
		}
	})
	t.Run("rename over", func(t *testing.T) {
		k := set(t, func(k *kmount) error { return unix.Rename(k.at("d"), k.at("e")) }, "e", "k", "x", "e")
		if _, err := os.ReadDir(k.at("k")); err != nil {
			t.Errorf("ls k: %v", err)
		}
	})
}

// Another node moves the target e to k and x, empty, to e, while this node, where a process has e open, runs mv d e.
func TestReview476RenameOverAReplacedDirectoryLeavesTheMovedOneUsable(t *testing.T) {
	k := kernelMount(t)
	for _, d := range []string{"d", "e", "x"} {
		must(t, os.Mkdir(k.at(d), 0o755))
	}
	in, err := os.Open(k.at("e"))
	must(t, err)
	defer in.Close()
	k.once("e", "k", "x", "e")
	t.Logf("mv d e: %v", unix.Rename(k.at("d"), k.at("e")))
	if _, err := os.ReadDir(k.at("k")); err != nil {
		t.Errorf("ls k, a directory nobody removed: %v", err)
	}
}

// asUser runs f on a thread of uid's own, which ends with it.
func asUser(uid uintptr, f func() error) error {
	done := make(chan error)
	go func() {
		runtime.LockOSThread()
		if _, _, e := unix.RawSyscall(unix.SYS_SETRESUID, uid, uid, uid); e != 0 {
			done <- e
			return
		}
		done <- f()
	}()
	return <-done
}

// In a sticky directory only a file's owner removes or moves it. uid 65534 removes its own f, over which root
// on another node renames a file of root's meanwhile.
func TestReview476AStickyDirectorysFileOfAnotherUserStays(t *testing.T) {
	for _, call := range []string{"unlink", "rename"} {
		t.Run(call, func(t *testing.T) {
			k := kernelMount(t)
			must(t, os.Mkdir(k.at("tmp"), 0o755))
			must(t, os.Chmod(k.at("tmp"), 0o777|os.ModeSticky))
			must(t, os.WriteFile(k.at("tmp/f"), nil, 0o644))
			must(t, os.Chown(k.at("tmp/f"), 65534, 65534))
			must(t, os.WriteFile(k.at("tmp/roots"), nil, 0o600))
			var st unix.Stat_t
			must(t, unix.Stat(k.at("tmp"), &st))
			do := func(name string) error {
				if call == "rename" {
					return unix.Rename(k.at("tmp/"+name), k.at("tmp/g"))
				}
				return unix.Unlink(k.at("tmp/" + name))
			}
			if err := asUser(65534, func() error { return do("roots") }); err != unix.EPERM {
				t.Fatalf("the sticky bit does not hold without a race: %v", err)
			}
			k.with(func() {
				k.race = func(o *mount) {
					k.race = nil
					o.ok(o.rename(st.Ino, "roots", st.Ino, "f"))
				}
			})
			t.Logf("%s of its own f by uid 65534: %v", call, asUser(65534, func() error { return do("f") }))
			if err := unix.Stat(k.at("tmp/f"), &st); err != nil || st.Uid != 0 {
				t.Errorf("root's file, which root put at tmp/f, was taken by uid 65534: %v", err)
			}
		})
	}
}

// Another node replaces f before every try of an rm, which gets SIGKILL.
func TestReview476AKilledRmOfANameReplacedAtEveryTryEnds(t *testing.T) {
	k := kernelMount(t)
	must(t, os.WriteFile(k.at("f"), nil, 0o644))
	n := 0
	k.with(func() {
		until := time.Now().Add(5 * time.Second)
		k.race = func(o *mount) {
			if time.Now().After(until) {
				k.race = nil
				return
			}
			n++
			name := fmt.Sprint("n", n)
			o.create(meta.RootInode, name)
			o.ok(o.rename(meta.RootInode, name, meta.RootInode, "f"))
			time.Sleep(time.Millisecond)
		}
	})
	c := exec.Command(os.Args[0], "-test.run", "^TestReview476Unlinks$")
	c.Env = append(os.Environ(), "REVIEW_UNLINK="+k.at("f"))
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	must(t, c.Start())
	time.Sleep(500 * time.Millisecond)
	killed := time.Now()
	must(t, c.Process.Signal(syscall.SIGKILL))
	err := c.Wait()
	d := time.Since(killed)
	t.Logf("ended %v after the signal: %v, %d Txns", d.Round(time.Millisecond), err, k.tries)
	if d > time.Second {
		t.Errorf("rm ended %v after its SIGKILL, once the other node stopped: %v, %d Txns", d.Round(time.Millisecond), err, k.tries)
	}
}

// TestReview476Unlinks is the process that the test above kills.
func TestReview476Unlinks(t *testing.T) {
	if f := os.Getenv("REVIEW_UNLINK"); f != "" {
		must(t, unix.Unlink(f))
	}
}
