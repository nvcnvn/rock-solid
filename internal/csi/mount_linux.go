package csi

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// HostFS is NodeFS on the host's mount table.
type HostFS struct{}

// Mounted reports whether path is a mount point: its device differs from its parent's, or it is
// a FUSE mount whose daemon is gone.
func Mounted(path string) bool {
	var st, up unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return errors.Is(err, unix.ENOTCONN)
	}
	return unix.Stat(filepath.Dir(path), &up) == nil && st.Dev != up.Dev
}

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
