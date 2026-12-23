package sim

import (
	"bytes"
	"encoding/binary"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// Adversary makes the mount take, drawing from rng, the liberties the FUSE protocol and the VFS
// allow that Linux takes only rarely or under load, so a daemon that relies on Linux's usual
// choices fails. Each is legal as its rule says:
//   - The daemon reads any request the kernel holds, not the oldest. Requests waiting together
//     come from different processes, a process waiting on its own, or one is a RELEASE, which
//     waits behind max_background (fuse_request_send_background, dev.c), or they are a direct call's
//     WRITEs, which keep their order (flush_bg_queue, dev.c); any other of them could have
//     been queued first, as a process may be preempted after its last step and before it queues
//     its request. One queued first has the lowest ID, taken under the queue's lock
//     (fuse_dev_queue_req). An INTERRUPT goes before every request, and resent requests before the rest
//     (fuse_dev_do_read and fuse_resend, dev.c).
//   - Before a read of the device, it may drop a page no request holds, clean as every page
//     without writeback_cache is, as reclaim does (shrink_folio_list, mm/vmscan.c, unmapping a
//     mapped one first), which frees no folio a cached WRITE still references until its reply
//     (fuse_send_write_pages, file.c; __remove_mapping); let a node's attributes go stale, as another process's statx with
//     AT_STATX_FORCE_SYNC asking at once does (fuse_update_get_attr, dir.c); forget the entries of
//     the names whose nodes no file holds open, as the dcache shrinker does, so the next open
//     looks the name up again; or interrupt a SETLKW the daemon read, as a signal does
//     (request_wait_answer, dev.c), the lock restarted on an EINTR answer (Process.Lock).
//   - A cached read's READ takes up to max_pages missing pages, stopping at a page the cache holds
//     and at the size, as readahead does (fuse_readahead, file.c); a WRITE, or a direct I/O
//     request, may end at a page short of the most it could carry, as a fault in the process's
//     buffer ends fuse_fill_write_pages, and a buffer across more pages bounds fuse_get_user_pages.
//
// It sends no FORGET, as the model's kernel sends none.
func (m *Mount) Adversary(rng *core.Rand) { m.adv = rng }

// pick is the request of the queue the daemon reads next, after the adversary's mischief.
func (m *Mount) pick() int {
	if m.adv == nil || !m.ready {
		return 0
	}
	m.mischief()
	if i := slices.IndexFunc(m.queue, func(f []byte) bool {
		return fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])) == fuseproto.OpInterrupt
	}); i >= 0 {
		return i
	}
	if i := slices.IndexFunc(m.queue, func(f []byte) bool { return binary.LittleEndian.Uint64(f[8:])&fuseproto.UniqueResend != 0 }); i >= 0 {
		return i
	}
	f := m.queue[m.adv.Below(uint64(len(m.queue)))]
	i := slices.IndexFunc(m.queue, func(g []byte) bool {
		return &f[0] == &g[0] || writes(f) && writes(g) && bytes.Equal(f[16:24], g[16:24]) && bytes.Equal(f[32:36], g[32:36])
	})
	m.first(i)
	return i
}

func writes(f []byte) bool {
	return fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])) == fuseproto.OpWrite
}

// first gives request i of the queue its lowest ID, as had it been queued first, and each one before it the next's.
func (m *Mount) first(i int) {
	for j := i - 1; j >= 0; j-- {
		a, b := m.queue[i][8:], m.queue[j][8:]
		ua, ub := binary.LittleEndian.Uint64(a), binary.LittleEndian.Uint64(b)
		m.replies[ua], m.replies[ub] = m.replies[ub], m.replies[ua]
		binary.LittleEndian.PutUint64(a, ub)
		binary.LittleEndian.PutUint64(b, ua)
	}
}

func (m *Mount) mischief() {
	r := m.adv
	if len(m.ids) > 0 && r.Chance(1, 3) {
		in := m.inodes[m.ids[r.Below(uint64(len(m.ids)))]]
		switch r.Below(3) {
		case 0:
			if len(in.pages) > 0 {
				i := r.Below(uint64(len(in.pages)))
				if pg := in.pages[i]; pg != nil && !pg.locked && pg.writes == 0 {
					in.pages[i] = nil
				}
			}
		case 1:
			in.stale = true
		default:
			for _, name := range m.names {
				if d, ok := m.dentries[name]; ok && (d.ino == 0 || m.inodes[d.ino].opens == 0) {
					delete(m.dentries, name)
				}
			}
		}
	}
	if !r.Chance(1, 8) {
		return
	}
	for i := range m.processing {
		s := &m.processing[i]
		if !s.interrupted && fuseproto.Opcode(binary.LittleEndian.Uint32(s.frame[4:])) == fuseproto.OpSetlkw {
			s.interrupted = true
			// FUSE_INT_REQ_BIT marks the INTERRUPT's own unique (queue_interrupt, dev.c).
			m.queue = append(m.queue, fuseproto.AppendRequest(nil, &fuseproto.Request{Opcode: fuseproto.OpInterrupt,
				Unique: s.unique | 1, Interrupted: s.unique}))
			return
		}
	}
}

// answered drops request unique from those the daemon is processing, and an INTERRUPT of it the
// daemon has not read, which request_end (dev.c) takes off the queue.
func (m *Mount) answered(unique uint64) {
	m.processing = slices.DeleteFunc(m.processing, func(r sent) bool { return r.unique == unique })
	m.queue = slices.DeleteFunc(m.queue, func(f []byte) bool {
		return fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])) == fuseproto.OpInterrupt && binary.LittleEndian.Uint64(f[40:]) == unique
	})
}

// setDentry caches name's entry.
func (m *Mount) setDentry(name string, d dentry) {
	if !slices.Contains(m.names, name) {
		m.names = append(m.names, name)
	}
	m.dentries[name] = d
}

// readahead is how many pages a cached read's READ from missing page i takes.
func (m *Mount) readahead(in *inode, i int64) int64 {
	if m.adv == nil {
		return 1
	}
	n := int64(1)
	for limit := min(m.maxPages, (int64(in.size)+PageSize-1)/PageSize-i); n < limit; n++ {
		if pg := in.page(i + n); pg != nil && (pg.uptodate || pg.locked) {
			break
		}
	}
	return 1 + int64(m.adv.Below(uint64(n)))
}

// split reports whether a WRITE ends at the page it holds.
func (m *Mount) split() bool { return m.adv != nil && m.adv.Chance(1, 4) }

// piece is how many of the n bytes a direct I/O request may carry.
func (m *Mount) piece(n int64) int64 {
	if m.adv == nil || n <= PageSize || !m.adv.Chance(1, 4) {
		return n
	}
	return PageSize * (1 + int64(m.adv.Below(uint64(n/PageSize))))
}
