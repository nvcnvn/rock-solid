package sim_test

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// A write whose whole page leaves the cache before its WRITE goes out records it in its third
// output word: here an open without keep_cache drops the page while the write waits for the next
// page's lock, and a READ sent meanwhile puts the old bytes back as current, a READ the daemon
// cannot hold behind a WRITE it has not seen (fuse_fill_write_pages unlocks a page it filled
// whole before it sends the WRITE). A write whose pages stay records nothing.
func TestAWriteWhosePageLeftTheCacheBeforeItsWRITERecordsIt(t *testing.T) {
	c := newMounts(t, 1, 1, func(d *daemon) { d.attrTTL, d.entryTTL, d.keep = 3600, 3600, keepNever })
	c.file("f", words(1, 0, 3*sim.PageSize))
	d, w, r, o := c.d[0], c.proc(0), c.proc(0), c.proc(0)
	c.do(w, func() { w.Open("f", oRDWR) })
	c.do(r, func() { r.Open("f", oRDONLY) })
	c.do(w, func() { w.Write(0, words(2, 0, 8)) })
	r.Read(2*sim.PageSize, 8)
	var held [][]byte
	for d.take(); len(held) == 0; d.take() {
		f := d.queue[0]
		d.queue = d.queue[1:]
		if fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])) == fuseproto.OpRead {
			held = append(held, f)
		} else {
			d.serve(f)
		}
	}
	w.Write(sim.PageSize, words(3, sim.PageSize, sim.PageSize+8))
	c.do(o, func() { o.Open("f", oRDONLY) })
	if got := c.do(o, func() { o.Read(sim.PageSize, 8) }); got != string(words(1, sim.PageSize, 8)) {
		t.Fatalf("read %x of the page the write filled before its WRITE went out, want the old %x", got, words(1, sim.PageSize, 8))
	}
	for _, f := range held {
		d.serve(f)
	}
	c.pump()
	if w.Busy() || w.Errno != 0 || d.ops[fuseproto.OpWrite] != 2 {
		t.Fatalf("write busy %v, errno %d, after %d WRITEs", w.Busy(), w.Errno, d.ops[fuseproto.OpWrite])
	}
	var exposed []uint64
	for _, op := range c.h.Ops() {
		if op.Input[0]&0xff == sim.FileWrite {
			exposed = append(exposed, op.Output[2])
		}
	}
	if len(exposed) != 2 || exposed[0] != 0 || exposed[1] != 1 {
		t.Errorf("writes record %v, want [0 1]", exposed)
	}
}
