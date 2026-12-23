package main

import (
	"errors"
	"fmt"
	"log"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/node"
)

// adopt takes back, before the node starts, the mount a predecessor on this node served, if the
// holder holds one: the node resumes the predecessor's session in cfg under a new incarnation, this
// start's time on CLOCK_BOOTTIME, above every earlier one, and the daemon serves the device without
// mounting again, after writing FUSE_NOTIFY_RESEND. With nothing held, or no holder reachable, the
// mount starts as a new one. The daemon keeps the predecessor's state memfd as its own. A state
// neither of whose slots reads whole, whose newest is a later release's (readState), or parameters
// other than its own, stop the node and leave the mount to the holder.
func (m *mount) adopt(ctx *core.Context, p *node.Process) {
	fds, err := fuse.Take(m.holder, m.path)
	if err != nil {
		log.Printf("mount %s: nothing taken from the holder, so a new mount: %v", m.path, err)
		return
	}
	if len(fds) == 0 {
		return
	}
	lost, err := m.adoptFds(ctx, p, fds)
	if err != nil {
		p.Stop(fmt.Errorf("mount %s: not adopted, left to the holder: %w", m.path, err))
		return
	}
	log.Printf("volume %d adopted at %s, session %d incarnation %d, %d requests resent, %d open files with writes lost", m.Volume(), m.path, p.Cfg.Resume, p.Cfg.Incarnation, m.Resent(), lost)
	if m.NodeLocalLocks() {
		log.Printf("mount %s: negotiated without cluster locks, so its locks exclude nothing beyond this node until it is mounted again", m.path)
	}
}

// adoptedLosses counts the files of the handles whose acknowledged writes the predecessor lost.
func adoptedLosses(handles []fsclient.Handle) int {
	files := map[uint64]bool{}
	for _, h := range handles {
		if h.Lost {
			files[h.Ino] = true
		}
	}
	return len(files)
}

// adoptFds adopts the mount of fds and counts its adoptedLosses.
func (m *mount) adoptFds(ctx *core.Context, p *node.Process, fds []int) (lost int, err error) {
	if len(fds) != 2 {
		closeFds(fds)
		return 0, fmt.Errorf("the holder gave back %d descriptors, not a device and its state", len(fds))
	}
	inc := node.Incarnation(ctx)
	st, err := m.readState(fds[1])
	if err == nil {
		err = unix.SetNonblock(fds[0], true)
	}
	if err == nil {
		err = m.Adopt(ctx, fuse.Device{Fd: fds[0]}, &st, fds[1], inc)
	}
	if err != nil {
		closeFds(fds)
		return 0, err
	}
	p.Adopt(st.Session, inc)
	c, err := m.drv.l.AddConn(fds[0], true)
	if err != nil {
		return 0, err
	}
	m.drv.l.Own(c)
	m.drv.c, m.drv.on = c, true
	return adoptedLosses(st.Handles), nil
}

// readState is the state the memfd fd holds for the mount to adopt. A newest copy of a later
// release's version it refuses, naming the ways out, or with -adopt-older-state adopts the copy
// before it, logging what that loses.
func (m *mount) readState(fd int) (fuse.State, error) {
	st, err := fuse.ReadState(fd)
	var newer *fuse.NewerError
	switch {
	case !errors.As(err, &newer) || !newer.HasOlder:
	case m.adoptOlder:
		log.Printf("mount %s: adopted under -adopt-older-state: %v", m.path, err)
		err = nil
	default:
		err = fmt.Errorf("%w; run a release that reads version %d, or start the daemon once with -adopt-older-state to adopt write %d without them", err, newer.Version, newer.Older)
	}
	return st, err
}

func closeFds(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
