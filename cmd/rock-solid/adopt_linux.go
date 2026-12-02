package main

import (
	"fmt"
	"log"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/node"
)

// adopt takes back, before the node starts, the mount a predecessor on this node served, if the
// holder holds one: the node resumes the predecessor's session in cfg under a new incarnation, this
// start's time on CLOCK_BOOTTIME, above every earlier one, and the daemon serves the device without
// mounting again, after writing FUSE_NOTIFY_RESEND. With nothing held, or no holder reachable, the
// mount starts as a new one. The daemon keeps the predecessor's state memfd as its own. A state
// neither of whose slots reads whole, or parameters other than its own, stop the node and leave the
// mount to the holder.
func (m *mount) adopt(ctx *core.Context, cfg *node.Config) {
	if m.holder == "" {
		return
	}
	fds, err := fuse.Take(m.holder, m.path)
	if err != nil {
		log.Printf("mount %s: nothing taken from the holder, so a new mount: %v", m.path, err)
		return
	}
	if len(fds) == 0 {
		return
	}
	m.mounted = true
	if err := m.adoptFds(ctx, cfg, fds); err != nil {
		m.err = fmt.Errorf("mount %s: not adopted, left to the holder: %w", m.path, err)
		m.stop()
		return
	}
	log.Printf("volume %d adopted at %s, session %d incarnation %d", m.d.Volume(), m.path, cfg.Resume, cfg.Incarnation)
	if m.d.NodeLocalLocks() {
		log.Printf("mount %s: negotiated without cluster locks, so its locks exclude nothing beyond this node until it is mounted again", m.path)
	}
}

func (m *mount) adoptFds(ctx *core.Context, cfg *node.Config, fds []int) error {
	if len(fds) != 2 {
		closeFds(fds)
		return fmt.Errorf("the holder gave back %d descriptors, not a device and its state", len(fds))
	}
	st, err := fuse.ReadState(fds[1])
	if err == nil {
		err = unix.SetNonblock(fds[0], true)
	}
	inc := uint64(ctx.Now)
	if err == nil {
		err = m.d.Adopt(ctx, fuse.Device{Fd: fds[0]}, &st, fds[1], inc)
	}
	if err != nil {
		closeFds(fds)
		return err
	}
	cfg.Resume, cfg.Incarnation = st.Session, inc
	c, err := m.drv.l.AddConn(fds[0], true)
	if err != nil {
		return err
	}
	m.drv.l.Own(c)
	m.drv.c, m.drv.on = c, true
	return nil
}

func closeFds(fds []int) {
	for _, fd := range fds {
		_ = unix.Close(fd)
	}
}
