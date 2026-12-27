package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// maxHolder is how much of a drive's path and holder a node's report carries.
const maxHolder = 256

const (
	// heldUnsaid is said of a held drive until its holder was looked for.
	heldUnsaid = "which something else holds"
	heldUnseen = heldUnsaid + " that this daemon cannot see (a mount or a process of the host, swap, another container, or a killed daemon's last I/O)"
	// heldMounted precedes the mount point of a held drive, heldFar replaces the two where the report has no room for them.
	heldMounted = "which is mounted at "
	heldFar     = "which is mounted, with no room here to show where (its node's log has it)"
)

// heldDrive is the drive at path and by, what holds it, for the control-plane leader's refusal of a pool. A mount point that does not fit
// beside the path is left out, as the first part of it may be another directory, and a path of the drive that does not shows only its end, after dots.
func heldDrive(path, by string) string {
	path = printable(path)
	if len(path)+len(", ")+len(by) > maxHolder && strings.HasPrefix(by, heldMounted) {
		by = heldFar
	}
	if over := len(path) + len(", ") + len(by) - maxHolder; over > 0 {
		path = "..." + strings.ToValidUTF8(path[min(over+len("..."), len(path)):], "")
	}
	return path + ", " + by
}

// wantedDrive is a drive whose holder is looked for: its name with no symbolic link, and the processes found to have it open.
type wantedDrive struct {
	name  string
	st    unix.Stat_t
	block bool
	procs []string
}

// driveHolders is findHolders, or nil once ctx ends: a search stuck in the stat of a file on a dead mount is left behind.
func driveHolders(ctx context.Context, paths []string) []string {
	by := make(chan []string, 1)
	go func() { by <- findHolders(ctx, paths) }()
	select {
	case by := <-by:
		return by
	case <-ctx.Done():
		return nil
	}
}

// findHolders says of the drive at each path what holds it, as far as this process may see: a mount, a RAID or device-mapper
// volume, on the drive or a partition of it, or the processes that have it open, for which it goes through /proc once.
func findHolders(ctx context.Context, paths []string) []string {
	by := make([]string, len(paths))
	drives := make([]*wantedDrive, len(paths))
	mounts, _ := os.ReadFile("/proc/self/mountinfo")
	for i, path := range paths {
		d := &wantedDrive{name: path}
		if unix.Stat(path, &d.st) != nil {
			by[i] = heldUnsaid
			continue
		}
		if d.block = d.st.Mode&unix.S_IFMT == unix.S_IFBLK; d.block {
			by[i] = blockHolder("/sys/dev/block", string(mounts), fmt.Sprintf("%d:%d", unix.Major(d.st.Rdev), unix.Minor(d.st.Rdev)))
		}
		if by[i] != "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(path); err == nil {
			d.name = real
		}
		drives[i] = d
	}
	findOpeners(ctx, "/proc", slices.DeleteFunc(slices.Clone(drives), func(d *wantedDrive) bool { return d == nil }))
	for i, d := range drives {
		switch {
		case d == nil:
		case len(d.procs) > 0:
			by[i] = "which is open in " + strings.Join(d.procs, " and ")
		default:
			by[i] = heldUnseen
		}
	}
	return by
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
		if f := strings.Split(l, " "); len(f) > 4 && slices.Contains(devs, f[2]) {
			return heldMounted + shellWord(mountPoint(f[4]))
		}
	}
	for _, dir := range dirs {
		if es, _ := os.ReadDir(filepath.Join(dir, "holders")); len(es) > 0 {
			return "which is part of the volume " + es[0].Name()
		}
	}
	return ""
}

// findOpeners notes with each drive up to two processes that have it open, going by proc, a /proc, until ctx ends. It stats only
// descriptors whose name may be a drive's: a stat of any other can hang, on a dead NFS server or on this node's own mount.
func findOpeners(ctx context.Context, proc string, drives []*wantedDrive) {
	drives = slices.Clone(drives)
	pids, _ := filepath.Glob(filepath.Join(proc, "[0-9]*"))
	for _, dir := range pids {
		if len(drives) == 0 || ctx.Err() != nil {
			return
		}
		fds, _ := os.ReadDir(filepath.Join(dir, "fd"))
		for _, e := range fds {
			fd := filepath.Join(dir, "fd", e.Name())
			name, err := os.Readlink(fd)
			if err != nil || !slices.ContainsFunc(drives, func(d *wantedDrive) bool { return d.mayBe(name) }) {
				continue
			}
			var o unix.Stat_t
			if unix.Stat(fd, &o) != nil {
				continue
			}
			for _, d := range drives {
				if !d.mayBe(name) || !d.is(&o) {
					continue
				}
				comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
				if p := fmt.Sprintf("process %s (%s)", filepath.Base(dir), printable(strings.TrimSuffix(string(comm), "\n"))); !slices.Contains(d.procs, p) {
					d.procs = append(d.procs, p)
				}
			}
			drives = slices.DeleteFunc(drives, func(d *wantedDrive) bool { return len(d.procs) == 2 })
		}
	}
}

// mayBe reports whether a descriptor named name may be of the drive.
func (d *wantedDrive) mayBe(name string) bool {
	if d.block {
		return strings.HasPrefix(name, "/dev/")
	}
	return filepath.Base(name) == filepath.Base(d.name)
}

// is reports whether o is the stat of the drive.
func (d *wantedDrive) is(o *unix.Stat_t) bool {
	if d.block {
		return o.Mode&unix.S_IFMT == unix.S_IFBLK && o.Rdev == d.st.Rdev
	}
	return o.Dev == d.st.Dev && o.Ino == d.st.Ino
}

// mountPoint is a path as mountinfo writes it, where a space, a tab, a newline and a backslash are three octal digits.
func mountPoint(s string) string {
	var b strings.Builder
	for len(s) > 0 {
		if s[0] == '\\' && len(s) > 3 {
			if c, err := strconv.ParseUint(s[1:4], 8, 8); err == nil {
				b.WriteByte(byte(c))
				s = s[4:]
				continue
			}
		}
		b.WriteByte(s[0])
		s = s[1:]
	}
	return b.String()
}

// shellWord is s in printable characters as one word of a shell's command line, in quotes only if it needs them.
func shellWord(s string) string {
	clean := func(r rune) bool {
		return unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("/._-+:@%,=", r)
	}
	unclean := func(r rune) bool { return r == utf8.RuneError || !clean(r) }
	odd := func(r rune) bool { return r == utf8.RuneError || r == '\'' || !unicode.IsPrint(r) }
	switch {
	case !strings.ContainsFunc(s, unclean):
		return s
	case !strings.ContainsFunc(s, odd):
		return "'" + s + "'"
	}
	var b strings.Builder
	for _, c := range []byte(s) {
		if c < ' ' || c > '~' || c == '\'' || c == '\\' {
			fmt.Fprintf(&b, `\x%02x`, c)
		} else {
			b.WriteByte(c)
		}
	}
	return "$'" + b.String() + "'"
}
