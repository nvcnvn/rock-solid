package sim_test

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

var kernels = append(slices.Clone(sim.Supported), sim.Older...)

// cached keeps every entry, attribute and page an hour, so only the rule under test drops one.
func cached(k sim.Kernel) func(*daemon) {
	return func(d *daemon) { d.attrTTL, d.entryTTL, d.keep, d.kernel = 3600, 3600, keepAlways, k }
}

func opcode(f []byte) fuseproto.Opcode { return fuseproto.Opcode(binary.LittleEndian.Uint32(f[4:])) }

// Each release offers its own FUSE minor and INIT flags: INIT_EXT and the 64-byte INIT from 5.17,
// HAS_RESEND from 6.9, REQUEST_TIMEOUT from 6.15.
func TestEachKernelOffersItsInit(t *testing.T) {
	want := map[string]struct {
		minor                 uint32
		ext, resend, timeouts bool
	}{
		"7.3.8": {46, true, true, true}, "6.18.67": {45, true, true, true}, "6.12.121": {41, true, true, false},
		"6.12": {41, true, true, false}, "6.6.164": {39, true, false, false}, "6.1.194": {37, true, false, false},
		"5.15.227": {34, false, false, false}, "RHEL 9 (5.14)": {37, true, false, false},
	}
	for _, k := range kernels {
		w, ok := want[k.Name]
		if !ok {
			t.Fatalf("no INIT expected for %s", k.Name)
		}
		f, _ := k.Mount(func() core.Tick { return 1 }, nil).Read()
		var r fuseproto.Request
		if err := fuseproto.Decode(f, &r); err != nil {
			t.Fatalf("%s: %v", k.Name, err)
		}
		has := func(flag uint64) bool { return r.Init.Flags&flag != 0 }
		body := map[bool]int{true: 64, false: 16}[w.ext]
		if r.Opcode != fuseproto.OpInit || r.Init.Minor != w.minor || has(fuseproto.FlagInitExt) != w.ext || len(f) != fuseproto.InHeaderSize+body ||
			has(fuseproto.FlagHasResend) != w.resend || has(fuseproto.FlagRequestTimeout) != w.timeouts {
			t.Errorf("%s: INIT minor %d, flags %#x, %d bytes; want %+v", k.Name, r.Init.Minor, r.Init.Flags, len(f), w)
		}
	}
}

// A direct write drops the pages it writes over before its WRITEs from 6.6, and after them, the
// whole range from 6.19 and its stable backports, only the bytes written from 7.2: here a reader's
// cached pages, refilled while a WRITE of two pages is out that comes back one page short.
func TestADirectWriteDropsThePagesItsKernelDrops(t *testing.T) {
	want := map[string][2]int{
		"7.3.8": {2, 1}, "6.18.67": {2, 2}, "6.12.121": {2, 2}, "6.12": {2, 0},
		"6.6.164": {2, 2}, "6.1.194": {0, 0}, "5.15.227": {0, 0}, "RHEL 9 (5.14)": {0, 0},
	}
	for _, k := range kernels {
		c := newMounts(t, 1, 1, cached(k))
		f := c.file("f", words(1, 0, 2*sim.PageSize))
		d, r, w := c.d[0], c.proc(0), c.proc(0)
		c.do(r, func() { r.Open("f", oRDONLY) })
		c.do(r, func() { r.Read(0, 2*sim.PageSize) })
		d.direct = true
		c.do(w, func() { w.Open("f", oRDWR) })
		d.direct = false
		w.Write(0, words(2, 0, 2*sim.PageSize))
		c.holdWrites(0)
		reads := d.ops[fuseproto.OpRead]
		r.Read(0, 2*sim.PageSize)
		c.holdWrites(0)
		before := d.ops[fuseproto.OpRead] - reads
		var wr fuseproto.Request
		if err := fuseproto.Decode(d.queue[0], &wr); err != nil {
			t.Fatal(err)
		}
		d.queue = nil
		copy(f.data, wr.Data[:sim.PageSize])
		if err := d.m.Write(fuseproto.AppendWrite(nil, wr.Unique, sim.PageSize)); err != nil {
			t.Fatal(err)
		}
		c.pump()
		reads = d.ops[fuseproto.OpRead]
		got := c.do(r, func() { r.Read(0, 2*sim.PageSize) })
		after := d.ops[fuseproto.OpRead] - reads
		if [2]int{before, after} != want[k.Name] || w.Busy() || got[:8] != string(words(map[bool]uint64{true: 2, false: 1}[after > 0], 0, 8)) {
			t.Errorf("%s: the reader fetched %d pages again while the WRITE was out and %d after, reading %x; want %v",
				k.Name, before, after, got[:8], want[k.Name])
		}
	}
}

// A WRITE the daemon refused leaves the page it filled whole uptodate from 7.3, so a read on that
// mount returns the bytes the daemon refused; before 7.3 the read fetches the page again.
func TestAFailedWriteKeepsItsPagesFrom7_3(t *testing.T) {
	for _, k := range []sim.Kernel{sim.Linux7_3, sim.Linux6_18, sim.Linux6_12} {
		c := newMounts(t, 1, 1, cached(k))
		c.file("f", words(1, 0, sim.PageSize))
		d, p := c.d[0], c.proc(0)
		c.do(p, func() { p.Open("f", oRDWR) })
		d.errs = map[fuseproto.Opcode]fuseproto.Errno{fuseproto.OpWrite: 5}
		p.Write(0, words(2, 0, sim.PageSize))
		c.pump()
		if p.Errno != 5 {
			t.Fatalf("%s: the refused write returned errno %d", k.Name, p.Errno)
		}
		want := words(1, 0, 8)
		if k == sim.Linux7_3 {
			want = words(2, 0, 8)
		}
		if got := c.do(p, func() { p.Read(0, 8) }); got != string(want) {
			t.Errorf("%s: read %x after the refused write, want %x", k.Name, got, want)
		}
	}
}

// A short READ cuts the size the kernel holds when no attribute of the node changed since it was
// sent (5.16, 5.15.109), though another node's did; RHEL 9, without that change, cuts it only when
// no attribute of the mount changed, so it reads zeros past the daemon's end.
func TestAShortReadCutsTheSizeAsItsKernelDoes(t *testing.T) {
	for _, k := range kernels {
		c := newMounts(t, 1, 1, cached(k))
		f := c.file("f", words(1, 0, sim.PageSize))
		c.file("g", nil)
		p, q := c.proc(0), c.proc(0)
		c.do(p, func() { p.Open("f", oRDONLY) })
		c.do(q, func() { q.Open("g", oRDONLY) })
		f.data = f.data[:sim.PageSize/2]
		got := c.do(p, func() { p.Read(0, sim.PageSize) })
		if want := map[bool]int{true: sim.PageSize / 2, false: sim.PageSize}[k != sim.RHEL9]; len(got) != want {
			t.Errorf("%s: read %d bytes of a file the daemon holds %d of, want %d", k.Name, len(got), len(f.data), want)
		}
	}
}

// The answer to a mount's first LOOKUP, written after a later LOOKUP's newer one, leaves the size
// that one gave: attr_version starts at 1, and a reply is taken unchecked only for 0.
func TestAMountsFirstLookupAnsweredLateLeavesTheNewerSize(t *testing.T) {
	c := newMounts(t, 1, 1, cached(sim.Linux6_18))
	f, d := c.file("f", words(1, 0, 8)), c.d[0]
	d.staleAttrs = true
	p, q := c.proc(0), c.proc(0)
	c.pump()
	p.Open("f", oRDONLY)
	d.take()
	d.hold(d.queue[0])
	d.queue = nil
	f.write(0, words(2, 0, sim.PageSize))
	c.do(q, func() { q.Open("f", oRDONLY) })
	d.deliver(d.held[0])
	d.held = nil
	c.pump()
	if got := c.do(q, func() { q.Read(0, sim.PageSize) }); len(got) != sim.PageSize {
		t.Errorf("read %d bytes, want the %d the newer LOOKUP gave", len(got), sim.PageSize)
	}
}

// From 6.18 copy_file_range sends COPY_FILE_RANGE_64 and, once the daemon answers it ENOSYS, sends
// COPY_FILE_RANGE instead, then and from then on.
func TestACopyFallsBackFromTheWideCopy(t *testing.T) {
	for _, k := range []sim.Kernel{sim.Linux6_18, sim.Linux6_12} {
		c := newMounts(t, 1, 1, cached(k))
		c.file("f", words(1, 0, 2*sim.PageSize))
		d, p := c.d[0], c.proc(0)
		c.do(p, func() { p.Open("f", oRDWR) })
		var sent []fuseproto.Opcode
		for range 2 {
			p.CopyRange(0, sim.PageSize, 8)
			for f, ok := d.m.Read(); ok; f, ok = d.m.Read() {
				u := binary.LittleEndian.Uint64(f[8:])
				reply := fuseproto.AppendError(nil, u, 38)
				if sent = append(sent, opcode(f)); opcode(f) == fuseproto.OpCopyFileRange {
					reply = fuseproto.AppendWrite(nil, u, 8)
				}
				if err := d.m.Write(reply); err != nil {
					t.Fatal(err)
				}
			}
			if p.Busy() || p.Errno != 0 {
				t.Fatalf("%s: copy busy %v, errno %d", k.Name, p.Busy(), p.Errno)
			}
		}
		want := []fuseproto.Opcode{fuseproto.OpCopyFileRange, fuseproto.OpCopyFileRange}
		if k == sim.Linux6_18 {
			want = slices.Insert(want, 0, fuseproto.OpCopyFileRange64)
		}
		if !slices.Equal(sent, want) {
			t.Errorf("%s: two copies sent %v, want %v", k.Name, sent, want)
		}
	}
}

// Before 6.9 the kernel has no FUSE_NOTIFY_RESEND: the write fails and nothing is requeued, so a
// daemon cannot adopt a mount there.
func TestAKernelBefore6_9RefusesResend(t *testing.T) {
	for _, k := range []sim.Kernel{sim.Linux6_12a, sim.Linux6_6} {
		c := newMounts(t, 1, 1, cached(k))
		c.file("f", nil)
		d, p := c.d[0], c.proc(0)
		p.Open("f", oRDONLY)
		lost, _ := d.m.Read()
		err := d.m.Write(fuseproto.AppendResend(nil))
		again, resent := d.m.Read()
		accepts := k == sim.Linux6_12a
		if (err == nil) != accepts || resent != accepts || resent && binary.LittleEndian.Uint64(again[8:]) != binary.LittleEndian.Uint64(lost[8:])|fuseproto.UniqueResend {
			t.Fatalf("%s: resend error %v, requeued %v", k.Name, err, resent)
		}
		if !resent {
			again = lost
		}
		d.serve(again)
		c.pump()
		if p.Busy() || p.Errno != 0 {
			t.Fatalf("%s: open busy %v, errno %d", k.Name, p.Busy(), p.Errno)
		}
	}
}

// Under the adversary the daemon reads an INTERRUPT as soon as it is queued, a resent request
// before those not yet read, and the rest in any order.
func TestTheAdversaryReadsResentRequestsAndInterruptsFirst(t *testing.T) {
	isInterrupt := func(f []byte) bool { return opcode(f) == fuseproto.OpInterrupt }
	isResent := func(f []byte) bool { return binary.LittleEndian.Uint64(f[8:])&fuseproto.UniqueResend != 0 }
	var ahead, reordered int
	for seed := range uint64(64) {
		c := newMounts(t, seed, 1, func(d *daemon) { cached(sim.Linux6_18)(d); d.adv = core.NewRand(seed) })
		d := c.d[0]
		for _, n := range []string{"f", "g", "h", "i"} {
			c.file(n, nil)
		}
		l := c.proc(0)
		c.do(l, func() { l.Open("f", oRDWR) })
		l.Lock(true)
		setlkw, _ := d.m.Read()
		for _, n := range []string{"g", "h", "i"} {
			c.proc(0).Open(n, oRDONLY)
		}
		var requests [][]byte
		var r fuseproto.Request
		read := func() bool {
			f, ok := d.m.Read()
			switch {
			case slices.ContainsFunc(d.m.Queued(), isInterrupt):
				t.Fatalf("seed %d: an INTERRUPT left queued behind a read", seed)
			case ok && isInterrupt(f):
				if err := fuseproto.Decode(f, &r); err != nil || r.Interrupted&^fuseproto.UniqueResend != binary.LittleEndian.Uint64(setlkw[8:]) {
					t.Fatalf("seed %d: the INTERRUPT names %d (%v), not the SETLKW read", seed, r.Interrupted, err)
				}
				ahead += min(len(d.m.Queued()), 1)
			case ok:
				requests = append(requests, f)
			}
			return ok
		}
		for len(requests) == 0 {
			read()
		}
		if err := fuseproto.Decode(requests[0], &r); err != nil {
			t.Fatal(err)
		}
		if string(r.Name) != "g" {
			reordered++
		}
		if err := d.m.Write(fuseproto.AppendResend(nil)); err != nil {
			t.Fatal(err)
		}
		requests = requests[:0]
		for read() {
		}
		if k := slices.IndexFunc(requests, func(f []byte) bool { return !isResent(f) }); k != 2 || slices.ContainsFunc(requests[k:], isResent) {
			t.Fatalf("seed %d: after the resend %d requests read before the first not read before, and a resent one after it", seed, k)
		}
	}
	if ahead == 0 || reordered == 0 {
		t.Fatalf("over 64 seeds %d INTERRUPTs read ahead of other requests and %d reorders", ahead, reordered)
	}
}

// Under the adversary a signal may interrupt a SETLKW the daemon read; answered EINTR, the lock
// restarts as a new SETLKW, as fuse_setlk's ERESTARTSYS under SA_RESTART does, and the call returns
// only the restarted request's answer.
func TestAnInterruptedLockRestarts(t *testing.T) {
	for seed := range uint64(64) {
		c := newMounts(t, seed, 1, func(d *daemon) { cached(sim.Linux6_18)(d); d.adv = core.NewRand(seed) })
		c.file("f", nil)
		c.file("g", nil)
		d, l, o := c.d[0], c.proc(0), c.proc(0)
		c.do(l, func() { l.Open("f", oRDWR) })
		l.Lock(true)
		setlkw, _ := d.m.Read()
		o.Open("g", oRDONLY)
		intr, _ := d.m.Read()
		if opcode(intr) != fuseproto.OpInterrupt {
			continue
		}
		u := binary.LittleEndian.Uint64(setlkw[8:])
		if err := d.m.Write(fuseproto.AppendError(nil, u, 4)); err != nil {
			t.Fatal(err)
		}
		var again [][]byte
		for f, ok := d.m.Read(); ok; f, ok = d.m.Read() {
			if opcode(f) == fuseproto.OpSetlkw {
				again = append(again, f)
			} else {
				d.serve(f)
			}
		}
		if !l.Busy() || len(again) != 1 || binary.LittleEndian.Uint64(again[0][8:]) == u || string(again[0][16:]) != string(setlkw[16:]) {
			t.Fatalf("seed %d: after EINTR the lock is busy %v with %d SETLKWs sent again", seed, l.Busy(), len(again))
		}
		d.serve(again[0])
		c.pump()
		if l.Busy() || l.Errno != 0 {
			t.Fatalf("seed %d: the restarted lock is busy %v, errno %d", seed, l.Busy(), l.Errno)
		}
		return
	}
	t.Fatal("no seed of 64 interrupted the SETLKW at the next read")
}

// Under the adversary a cached read's READ may take several missing pages, readahead's, which the
// read then copies from the cache: every page is fetched once, and the bytes are the file's.
func TestAReadaheadReadFillsItsPages(t *testing.T) {
	const pages = 8
	wide := 0
	for seed := range uint64(16) {
		c := newMounts(t, seed, 1, func(d *daemon) { cached(sim.Linux6_18)(d); d.adv = core.NewRand(seed) })
		c.file("f", words(1, 0, pages*sim.PageSize))
		d, p := c.d[0], c.proc(0)
		c.do(p, func() { p.Open("f", oRDONLY) })
		p.Read(0, pages*sim.PageSize)
		var next uint64
		for d.take(); len(d.queue) > 0; d.take() {
			f := d.queue[0]
			d.queue = d.queue[1:]
			var r fuseproto.Request
			if err := fuseproto.Decode(f, &r); err != nil {
				t.Fatal(err)
			}
			if r.Opcode == fuseproto.OpRead {
				if r.Offset != next || r.Size%sim.PageSize != 0 {
					t.Fatalf("seed %d: READ of %d bytes at %d, want whole pages from %d", seed, r.Size, r.Offset, next)
				}
				next += uint64(r.Size)
				wide += int(r.Size/sim.PageSize) - 1
			}
			d.serve(f)
		}
		if p.Busy() || string(p.Data) != string(words(1, 0, pages*sim.PageSize)) || next != pages*sim.PageSize {
			t.Fatalf("seed %d: read busy %v, %d bytes, the READs ending at %d", seed, p.Busy(), len(p.Data), next)
		}
	}
	if wide == 0 {
		t.Fatal("no READ of 16 seeds took more than a page")
	}
}

// Reclaim frees no page a request still holds: the uptodate pages a cached WRITE filled stay in
// the cache until it is answered, their folios referenced by the WRITE (fuse_send_write_pages puts
// them at the reply) and __remove_mapping (mm/vmscan.c) freeing only an unreferenced folio. So a
// read of those bytes sends no READ while the WRITE is unanswered.
func TestTheAdversaryDropsNoPageAnUnansweredWriteHolds(t *testing.T) {
	for seed := range uint64(64) {
		c := newMounts(t, seed, 1, func(d *daemon) { cached(sim.Linux6_18)(d); d.adv = core.NewRand(seed) })
		f := c.file("f", words(1, 0, 2*sim.PageSize))
		for i := range 16 {
			c.file(fmt.Sprint("g", i), nil)
		}
		d, w, r := c.d[0], c.proc(0), c.proc(0)
		c.do(w, func() { w.Open("f", oRDWR) })
		c.do(r, func() { r.Open("f", oRDONLY) })
		c.do(r, func() { r.Read(0, 2*sim.PageSize) })
		w.Write(0, words(2, 0, 2*sim.PageSize))
		var writes [][]byte
		for i := range 16 {
			c.proc(0).Open(fmt.Sprint("g", i), oRDONLY)
			if !r.Busy() {
				r.Read(0, 2*sim.PageSize)
			}
			var held [][]byte
			for d.take(); len(d.queue) > 0; d.take() {
				fr := d.queue[0]
				d.queue = d.queue[1:]
				var q fuseproto.Request
				if err := fuseproto.Decode(fr, &q); err != nil {
					t.Fatal(err)
				}
				switch {
				case q.Opcode == fuseproto.OpWrite:
					held = append(held, fr)
					if !slices.ContainsFunc(writes, func(w []byte) bool { return string(w) == string(fr) }) {
						writes = append(writes, fr)
					}
				case q.Opcode == fuseproto.OpRead && q.NodeID == f.ino && slices.ContainsFunc(writes, func(w []byte) bool {
					var hw fuseproto.Request
					return fuseproto.Decode(w, &hw) == nil && q.Offset < hw.Offset+uint64(hw.Size) && hw.Offset < q.Offset+uint64(q.Size)
				}):
					t.Fatalf("seed %d: a READ of %d bytes at %d while the WRITE that filled them is unanswered", seed, q.Size, q.Offset)
				default:
					d.serve(fr)
				}
			}
			d.queue = held
		}
	}
}

// An io_uring's synced write past the end through a direct handle, without O_DIRECT, whose first WRITE fails: from 6.13
// the kernel sent both WRITEs at once and truncates the file to the size it holds, waiting in a call that is not
// known for a write; before, it sends the second only after the first, and no truncate. Through a cached handle the call
// has O_DIRECT, and every kernel truncates.
func TestAFailedRingWriteIsUndoneAsItsKernelDoes(t *testing.T) {
	const flagDirect, flagDsync = 0o40000, 0o10000
	for _, k := range []sim.Kernel{sim.Linux7_3, sim.Linux6_18, sim.Linux6_12, sim.Linux5_15} {
		for _, direct := range []bool{true, false} {
			c := newMounts(t, 1, 1, cached(k))
			c.file("f", words(1, 0, 8))
			d, p := c.d[0], c.proc(0)
			d.direct = direct
			c.do(p, func() { p.Open("f", oRDWR) })
			p.WriteSynced(8, words(2, 8, 16), 8)
			var sent []fuseproto.Opcode
			for f, ok := d.m.Read(); ok; f, ok = d.m.Read() {
				var r fuseproto.Request
				if err := fuseproto.Decode(f, &r); err != nil {
					t.Fatal(err)
				}
				if sent = append(sent, r.Opcode); r.Opcode == fuseproto.OpWrite && (r.Flags&flagDsync == 0 || (r.Flags&flagDirect == 0) != direct) {
					t.Errorf("%s, a direct handle %t: a WRITE with flags %#o", k.Name, direct, r.Flags)
				}
				if _, ring, undoing := d.m.Undoing(r.PID); undoing != (r.Opcode == fuseproto.OpSetattr) || ring != undoing {
					t.Errorf("%s, a direct handle %t: %v sent in a failed call %t, by a ring %t", k.Name, direct, r.Opcode, undoing, ring)
				}
				if err := d.m.Write(fuseproto.AppendError(nil, r.Unique, 5)); err != nil {
					t.Fatal(err)
				}
			}
			want := []fuseproto.Opcode{fuseproto.OpWrite, fuseproto.OpWrite, fuseproto.OpSetattr}
			if direct && (k == sim.Linux6_12 || k == sim.Linux5_15) {
				want = want[:1]
			}
			if !slices.Equal(sent, want) || p.Busy() || p.Errno != 5 {
				t.Errorf("%s, a direct handle %t: sent %v, want %v; errno %d", k.Name, direct, sent, want, p.Errno)
			}
		}
	}
}
