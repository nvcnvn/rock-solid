package csi

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
)

// HolderRelease is a Mounter's Release through the descriptor holder at sock.
func HolderRelease(sock string) func(path string) error {
	return func(path string) error { return fuse.Release(sock, filepath.Clean(path)) }
}

// Held is each path the descriptor holder at sock keeps a mount for.
func Held(sock string) ([]string, error) { return fuse.List(sock) }

// HostFS is NodeFS on the host's mount table.
type HostFS struct{}

// Mounted reports whether path is a mount point, by the mount table rather than a stat of path:
// a stat of a FUSE mount whose descriptor the holder keeps waits until a daemon serves it again, and
// one by the daemon that serves it for ever.
func Mounted(path string) bool {
	path, ok := mountPoint(path)
	if !ok {
		return false
	}
	b, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 4 && mountinfoEscapes.Replace(f[4]) == path {
			return true
		}
	}
	return false
}

// mountPoint is path as the mount table names it, its links followed as mount(2) does, false if a
// directory on the way is missing or the links loop. The last element is read with readlink, which the
// kernel refuses on a FUSE mount's root without asking its daemon.
func mountPoint(path string) (string, bool) {
	for range 40 {
		path = filepath.Clean(path)
		dir, err := filepath.EvalSymlinks(filepath.Dir(path))
		if err != nil {
			return "", false
		}
		path = filepath.Join(dir, filepath.Base(path))
		to, err := os.Readlink(path)
		if err != nil {
			return path, true
		}
		if path = to; !filepath.IsAbs(to) {
			path = filepath.Join(dir, to)
		}
	}
	return "", false
}

// mountinfoEscapes undoes the octal escapes of /proc/self/mountinfo's mount points.
var mountinfoEscapes = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// Unmount detaches the mount at path, which a dead daemon's mount needs.
func Unmount(path string) error {
	err := unix.Unmount(path, unix.MNT_DETACH)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

// Bind bind-mounts source at target, read-only if ro.
func (HostFS) Bind(source, target string, ro bool) error {
	if err := os.MkdirAll(target, 0o750); err != nil {
		return err
	}
	if Mounted(target) {
		return nil
	}
	if err := unix.Mount(source, target, "", unix.MS_BIND, ""); err != nil {
		return err
	}
	if !ro {
		return nil
	}
	if err := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
		return errors.Join(err, Unmount(target))
	}
	return nil
}

// Unbind unmounts target and removes it.
func (HostFS) Unbind(target string) error {
	if Mounted(target) {
		if err := Unmount(target); err != nil {
			return err
		}
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Group gives path group gid, group rwx and setgid, so what pods make in it is the group's.
func (HostFS) Group(path string, gid int) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if err := os.Lchown(path, -1, gid); err != nil {
		return err
	}
	return os.Chmod(path, fi.Mode().Perm()|0o070|os.ModeSetgid)
}

// startDaemon starts cmd's daemon so that the kernel kills it when the mounter dies, before the
// mounter is reaped and a new mounter's daemons adopt the mounts: the mounter shares the host's
// PID namespace, so its death alone would leave its daemons running. PR_SET_PDEATHSIG fires when
// the forking thread exits, not the process, so every daemon is forked from one locked thread
// that lives as long as the mounter (https://go.dev/issue/27505).
func startDaemon(cmd *exec.Cmd) error {
	forkerOnce.Do(func() {
		go func() {
			runtime.LockOSThread()
			for f := range forks {
				f.done <- f.cmd.Start()
			}
		}()
	})
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Pdeathsig = syscall.SIGKILL
	done := make(chan error, 1)
	forks <- fork{cmd, done}
	return <-done
}

type fork struct {
	cmd  *exec.Cmd
	done chan error
}

var (
	forks      = make(chan fork)
	forkerOnce sync.Once
)
