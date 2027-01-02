package fsclient

import (
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// Two syncs in hand as a lock's release fails to commit the file's writes, each an fsync, an fdatasync, a close or a synced
// WRITE: each answered with no error has its handle's writes read by another node, through one handle and through two.
// The handle's next fsync has nothing left to say, unless only closes, or a direct handle's WRITEs, took the report.
func TestEverySyncInHandHearsOfALoss(t *testing.T) {
	type call struct {
		name string
		send func(h *mount, ino, fh, off uint64) uint64
	}
	calls := []call{
		{"fsync", func(h *mount, ino, fh, _ uint64) uint64 { return h.sync(fuseproto.OpFsync, ino, fh) }},
		{"fdatasync", func(h *mount, ino, fh, _ uint64) uint64 { return h.datasync(ino, fh) }},
		{"close", func(h *mount, ino, fh, _ uint64) uint64 { return h.sync(fuseproto.OpFlush, ino, fh) }},
		{"write", func(h *mount, ino, fh, off uint64) uint64 { return h.dsyncWrite(ino, fh, off, []byte("bbbb")) }},
	}
	for i := range len(calls) * len(calls) * 4 {
		cs, oneHandle, direct := [2]call{calls[i%4], calls[i/4%4]}, i/16%2 == 0, i/32 == 1
		name := cs[0].name + " and " + cs[1].name
		h := newMount(t, Config{})
		ino, fh := h.create(meta.RootInode, "log")
		fhs := [2]uint64{fh, fh}
		if !oneHandle {
			fhs[1] = h.openAs(ino, rdwr).Fh
		}
		for _, fh := range fhs {
			h.m.handles[fh].direct = direct
		}
		h.ok(h.send(lk(fuseproto.OpSetlkw, ino, fh, 1, 0, wholeFile, fuseproto.LockWrite, false)))
		h.ok(h.write(ino, fh, 0, []byte("aaaa")))
		h.held = true
		h.send(lk(fuseproto.OpSetlk, ino, fh, 1, 0, wholeFile, fuseproto.LockUnlock, false))
		release := h.takeSent()
		if len(release) != 1 {
			t.Fatalf("the release sent %d Txns", len(release))
		}
		var us, ends [2]uint64
		end := uint64(4)
		for i, c := range cs {
			if us[i] = c.send(h, ino, fhs[i], end); c.name == "write" {
				end += 4
			}
			ends[i] = end
		}
		h.chunksLand()
		if h.answered(us[0]) || h.answered(us[1]) {
			t.Fatalf("%s: one was answered with no commit", name)
		}
		h.held = false
		h.m.TxnDone(&h.ctx, release[0].Token, nil, &core.PoolExhaustedError{Requested: 246}, &h.out)
		h.serve()
		b := otherNode(h)
		got := string(b.read(ino, b.open(ino).Fh, 0, 64))
		for i, c := range cs {
			if errno, _ := h.reply(us[i]); errno == 0 && uint64(len(got)) < ends[i] {
				t.Errorf("%s, one handle %v, direct %v: the %s, number %d, was answered with no error, and another node reads %q", name, oneHandle, direct, c.name, i, got)
			}
		}
		fsynced := func(c call) bool { return c.name != "close" && (c.name != "write" || !direct) }
		if oneHandle && (fsynced(cs[0]) || fsynced(cs[1])) {
			if errno, _ := h.reply(h.sync(fuseproto.OpFsync, ino, fh)); errno != 0 {
				t.Errorf("%s, direct %v: the next fsync fails again, with errno %d", name, direct, errno)
			}
		}
	}
}
