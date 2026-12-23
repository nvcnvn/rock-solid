package sim_test

import (
	"encoding/binary"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// pick returns the place in the queue of the request to answer when i is asked for: i, or, i a READ, the first WRITE of
// its bytes sent before it. A daemon answering that READ first has the kernel cache the old bytes over the write, once a
// new mtime dropped the page.
func (d *daemon) pick(i int) int {
	var r, w fuseproto.Request
	if err := fuseproto.Decode(d.queue[i], &r); err != nil {
		d.t.Fatal(err)
	}
	for j := 0; r.Opcode == fuseproto.OpRead && j < i; j++ {
		if err := fuseproto.Decode(d.queue[j], &w); err != nil {
			d.t.Fatal(err)
		}
		if w.Opcode == fuseproto.OpWrite && w.NodeID == r.NodeID && w.Offset < r.Offset+uint64(r.Size) && r.Offset < w.Offset+uint64(w.Size) {
			return j
		}
	}
	return i
}

// A page a write filled whole can leave the cache before its WRITE goes out: here an open without
// keep_cache drops it while the write waits for the next page's lock, and a READ sent meanwhile
// puts the old bytes back as current, a READ the daemon cannot hold behind a WRITE it has not seen
// (fuse_fill_write_pages unlocks a page it filled whole before it sends the WRITE).
func TestAPageAWriteFilledCanBeReadBackOldBeforeItsWRITE(t *testing.T) {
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
}

// A read after drop_caches goes to the daemon though the open kept the cache: here the daemon changed the file behind
// the kernel's back, and only the read after the drop sees it.
func TestAReadAfterDropCacheGoesToTheDaemon(t *testing.T) {
	c := newMounts(t, 1, 1, func(d *daemon) { d.attrTTL, d.entryTTL, d.keep = 3600, 3600, keepAlways })
	f := c.file("f", words(1, 0, 8))
	p := c.proc(0)
	read := func() string {
		c.do(p, func() { p.Open("f", oRDONLY) })
		defer c.do(p, p.Close)
		return c.do(p, func() { p.Read(0, 8) })
	}
	read()
	f.data = words(2, 0, 8)
	if got := read(); got != string(words(1, 0, 8)) {
		t.Fatalf("read %x with the cache kept, want the cached %x", got, words(1, 0, 8))
	}
	c.d[0].m.DropCache(f.ino)
	if got := read(); got != string(words(2, 0, 8)) {
		t.Fatalf("read %x after the drop, want the daemon's %x", got, words(2, 0, 8))
	}
}
