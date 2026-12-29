package fuse

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
)

// ErrServed is a mount whose predecessor still runs.
var ErrServed = errors.New("fuse: the daemon before still serves the mount")

// Own takes the POSIX lock of the state memfd fd, waiting up to wait for the process that has it to exit, and else
// ErrServed. The kernel frees it once that process let go of its memory, so no store of its comes after. A process loses
// the lock when it closes any descriptor of the memfd, so nothing may close one from here on.
func Own(fd int, wait time.Duration) error {
	for end := time.Now().Add(wait); ; time.Sleep(20 * time.Millisecond) {
		err := unix.FcntlFlock(uintptr(fd), unix.F_SETLK, &unix.Flock_t{Type: unix.F_WRLCK, Whence: io.SeekStart})
		switch {
		case err == nil:
			return nil
		case err != unix.EAGAIN && err != unix.EACCES:
			return fmt.Errorf("fuse: the state's lock: %w", err)
		case time.Now().After(end):
			return ErrServed
		}
	}
}

// mapKept maps the kept area of the memfd fd, with buffers bytes for the buffers, shared.
func mapKept(fd, buffers int) ([]byte, error) {
	size := int64(keptAt + KeptSize(buffers))
	var st unix.Stat_t
	err := unix.Fstat(fd, &st)
	if err == nil && st.Size < size {
		err = unix.Ftruncate(fd, size)
	}
	if err != nil {
		return nil, fmt.Errorf("fuse: the kept area: %w", err)
	}
	mem, err := unix.Mmap(fd, keptAt, KeptSize(buffers), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return nil, fmt.Errorf("fuse: the kept area: %w", err)
	}
	return mem, nil
}

// punchKept gives the memory of the area of n bytes in the memfd fd back; it reads as zeros then.
func punchKept(fd, n int) error {
	if err := unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, keptAt, int64(n)); err != nil {
		return fmt.Errorf("fuse: the kept area's memory: %w", err)
	}
	return nil
}

// Keep has the mount buffer its WRITEs in the kept area of a state memfd of its own, buffers bytes for them, counting
// entries under generation: for a new mount, before its first session.
func (d *Daemon) Keep(buffers int, generation uint64) error {
	fd, err := unix.MemfdCreate("rock-solid-mount", unix.MFD_CLOEXEC)
	if err != nil {
		return fmt.Errorf("fuse: memfd: %w", err)
	}
	if err := Own(fd, 0); err != nil {
		return err
	}
	return d.keep(fd, buffers, generation)
}

func (d *Daemon) keep(fd, buffers int, generation uint64) error {
	mem, err := mapKept(fd, buffers)
	if err != nil {
		return err
	}
	d.kept, d.memfd = NewKept(mem, generation, d.writeState), fd
	d.kept.punch = func() error { return punchKept(fd, len(mem)) }
	d.g.SetKept(d.kept)
	return nil
}

// KeepOn is Keep for a mount about to adopt st, read from the memfd fd once this process owns it, whose entries that st's generation counts it
// takes over: before Adopt, which it returns st for, a handle's writes marked lost where an entry that can't be read may have held
// them. An area no generation counts, as after a release that knows none or one of another layout, it punches, and
// counts its own entries under generation. It returns how many files' writes were kept.
func (d *Daemon) KeepOn(st *State, fd, buffers int, generation uint64) (int, error) {
	counts := st.Generation != 0
	if counts {
		generation = st.Generation
	} else if err := punchKept(fd, KeptSize(buffers)); err != nil {
		return 0, err
	}
	if err := d.keep(fd, buffers, generation); err != nil || !counts {
		return 0, err
	}
	es, unread := d.kept.take()
	files := 0
	for _, e := range es {
		if e.Buf != core.NoBuf || e.End != 0 {
			files++
		}
	}
	if unread {
		for i := range st.Handles {
			h := &st.Handles[i]
			h.Unkept = h.Unkept || h.Lost && !slices.ContainsFunc(es, func(e fsclient.Entry) bool { return e.Ino == h.Ino })
		}
	}
	d.g.ResumeKept(st.Pool, es)
	return files, nil
}
