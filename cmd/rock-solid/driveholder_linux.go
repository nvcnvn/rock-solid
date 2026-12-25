package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// maxHolder is how much of a drive's path and holder a node's report carries.
const maxHolder = 256

// heldDrive is the drive at path and what holds it, for the control-plane leader's refusal of a pool.
func heldDrive(path string) string {
	s := path + ", " + driveHolder(path)
	return strings.ToValidUTF8(s[:min(len(s), maxHolder)], "")
}

// driveHolder says what holds the drive at path, as far as this process may see: a mount, a RAID or device-mapper volume, on
// the drive or a partition of it, or the processes that have it open.
func driveHolder(path string) string {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return "which something else holds"
	}
	if st.Mode&unix.S_IFMT == unix.S_IFBLK {
		mounts, _ := os.ReadFile("/proc/self/mountinfo")
		if by := blockHolder("/sys/dev/block", string(mounts), fmt.Sprintf("%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))); by != "" {
			return by
		}
	}
	if by := openers("/proc", path, &st); len(by) > 0 {
		return "which is open in " + strings.Join(by, " and ")
	}
	return "which something else holds that this daemon cannot see: another container's process, or a killed daemon's last I/O"
}

// blockHolder is the mount or the volume that holds the block device numbered dev or a partition of it, "" for none, going by
// sys, a /sys/dev/block, and mounts, a mountinfo.
func blockHolder(sys, mounts, dev string) string {
	at := filepath.Join(sys, dev)
	devs, dirs := []string{dev}, []string{at}
	parts, _ := filepath.Glob(filepath.Join(at, "*", "partition"))
	for _, p := range parts {
		dir := filepath.Dir(p)
		if b, err := os.ReadFile(filepath.Join(dir, "dev")); err == nil {
			devs, dirs = append(devs, strings.TrimSpace(string(b))), append(dirs, dir)
		}
	}
	for l := range strings.SplitSeq(mounts, "\n") {
		if f := strings.Fields(l); len(f) > 4 && slices.Contains(devs, f[2]) {
			return "which is mounted at " + f[4]
		}
	}
	for _, dir := range dirs {
		if es, _ := os.ReadDir(filepath.Join(dir, "holders")); len(es) > 0 {
			return "which is part of the volume " + es[0].Name()
		}
	}
	return ""
}

// openers names, going by proc, a /proc, up to two processes that have the drive at path, whose stat is st, open. It looks only
// at descriptors whose name may be the drive's: a stat of any other can hang, on a dead NFS server or on this node's own mount.
func openers(proc, path string, st *unix.Stat_t) []string {
	block := st.Mode&unix.S_IFMT == unix.S_IFBLK
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	var by []string
	fds, _ := filepath.Glob(filepath.Join(proc, "[0-9]*", "fd", "*"))
	for _, fd := range fds {
		var o unix.Stat_t
		name, err := os.Readlink(fd)
		if err != nil || block && !strings.HasPrefix(name, "/dev/") || !block && filepath.Base(name) != filepath.Base(path) || unix.Stat(fd, &o) != nil {
			continue
		}
		same := o.Dev == st.Dev && o.Ino == st.Ino
		if block {
			same = o.Mode&unix.S_IFMT == unix.S_IFBLK && o.Rdev == st.Rdev
		}
		if !same {
			continue
		}
		dir := filepath.Dir(filepath.Dir(fd))
		comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
		if p := fmt.Sprintf("process %s (%s)", filepath.Base(dir), strings.TrimSpace(string(comm))); !slices.Contains(by, p) {
			if by = append(by, p); len(by) == 2 {
				break
			}
		}
	}
	return by
}
