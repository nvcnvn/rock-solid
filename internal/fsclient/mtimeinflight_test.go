package fsclient

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// counterElsewhere has another node, its clock behind, write the counter page under the lock and commit.
func counterElsewhere(h *mount, ino uint64) {
	copy(h.data[ino], words(8, 0, 8))
	a := h.attr(ino)
	a.Mtime++
	h.setAttr(ino, a)
}

func wantCounter(t *testing.T, h *mount, k *sim.Mount, r *sim.Process) {
	t.Helper()
	r.Lock(true)
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	if want := words(8, 0, 8); !bytes.Equal(r.Data, want) {
		t.Fatalf("the read under the lock returned %x, not the counter %x the other node committed before the grant", r.Data, want)
	}
}

// inFlight has send put a commit in flight, and returns the Txn, built and sent but not applied.
func inFlight(h *mount, send func()) TxnSend {
	h.t.Helper()
	h.held = true
	send()
	for len(h.sent) == 0 && h.step() {
	}
	h.held = false
	if len(h.sent) != 1 || len(h.reads)+len(h.chunks) > 0 {
		h.t.Fatalf("%d Txns, %d reads and %d chunk calls in flight, not one commit", len(h.sent), len(h.reads), len(h.chunks))
	}
	s := h.sent[0]
	h.sent = nil
	return s
}

// A lock carries another node's write past this node's own commit, in flight while a WRITE over
// bytes read back, or faulted in through a mapping, had the node show its kernel a later mtime: a
// cached write()'s, or the write-back of a page a process stored to through a mapping.
func TestALockCarriesAWriteACommitInFlightLandedOn(t *testing.T) {
	for _, by := range []string{"write", "write over a mapped read", "write-back"} {
		t.Run(by, func(t *testing.T) {
			h, k, w, r := markedFile(t, 2)
			ino := h.m.handles[r.Fh()].ino
			h.now += 5e9
			w2 := k.Process(4)
			w2.Open("f", 2)
			h.kernel(k, -1)
			r.Read(0, 2*sim.PageSize)
			h.kernel(k, -1)
			w.Write(sim.PageSize, words(7, sim.PageSize, 64))
			h.kernel(k, -1)
			s := inFlight(h, func() { w.Close(); h.kernel(k, -1) })

			if by == "write over a mapped read" {
				k.DropCache(ino)
				r.MapRead(sim.PageSize, 8)
			} else {
				r.Read(sim.PageSize, 8)
			}
			h.kernel(k, -1)
			h.now += 1e6
			if data := words(6, sim.PageSize, 64); by == "write-back" {
				h.ok(h.send(fuseproto.Request{Opcode: fuseproto.OpWrite, NodeID: ino, Fh: w2.Fh(), Offset: sim.PageSize, Size: 64, Data: data, OpFlags: fuseproto.WriteCache}))
				// A write-back that ends has the kernel fetch the attributes again.
				h.replies = append(h.replies[:0], fuseproto.AppendInvalInode(nil, ino, -1, 0))
				h.deliver(k)
			} else {
				w2.Write(sim.PageSize, data)
				h.kernel(k, -1)
			}
			r.Read(0, 8)
			h.kernel(k, -1)

			counterElsewhere(h, ino)
			h.answerTxn(s)
			h.serve()
			h.deliver(k)
			if w.Busy() {
				t.Fatal("the close did not return")
			}
			wantCounter(t, h, k, r)
		})
	}
}

// The same with no WRITE meanwhile: the node fetches one commit of the other's while its own is in
// flight, which moves the mtime it shows onto the one its own stores, and the other commits again.
// The node's own is an fsync, or an allocation or zeroed range that raises the size.
func TestALockCarriesAWriteAFetchMovedTheShownMtimeOnto(t *testing.T) {
	for _, c := range []struct {
		name string
		mode uint32
	}{{"fsync", 0}, {"allocation", 0}, {"zero range", fuseproto.FallocZeroRange}} {
		t.Run(c.name, func(t *testing.T) {
			h, k, w, r := markedFile(t, 2)
			ino := h.m.handles[r.Fh()].ino
			h.now += 5e9
			r.Read(0, 2*sim.PageSize)
			h.kernel(k, -1)
			w.Write(sim.PageSize, words(7, sim.PageSize, 64))
			h.kernel(k, -1)
			s := inFlight(h, func() {
				if c.name == "fsync" {
					w.Fsync()
					h.kernel(k, -1)
				} else {
					h.fallocate(ino, w.Fh(), 2*sim.PageSize, sim.PageSize, c.mode)
				}
			})
			copy(h.data[ino], words(3, 0, 8))
			a := h.attr(ino)
			a.Mtime++
			h.setAttr(ino, a)
			r.Read(0, 8)
			h.kernel(k, -1)
			if want := words(3, 0, 8); !bytes.Equal(r.Data, want) {
				t.Fatalf("read %x, want %x", r.Data, want)
			}

			counterElsewhere(h, ino)
			h.answerTxn(s)
			h.serve()
			if c.name == "fsync" {
				h.deliver(k)
			} else {
				h.ok(h.unique)
				h.replies = h.replies[:0]
				// The kernel sets the size itself once a FALLOCATE raised it, as after a write to its end.
				w.Write(3*sim.PageSize-8, words(5, 3*sim.PageSize-8, 8))
				h.kernel(k, -1)
			}
			if w.Busy() {
				t.Fatal("the call did not return")
			}
			wantCounter(t, h, k, r)
		})
	}
}

// A lock carries another node's write past this node's commit of a size its own write extended,
// which the kernel holds already: only the mtime tells it of the other's write.
func TestALockCarriesAWriteAnExtendingCommitLandedOn(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	h.now += 5e9
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	w.Write(2*sim.PageSize, words(7, 2*sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	shown := h.mtime(ino)
	counterElsewhere(h, ino)
	w.Fsync()
	h.kernel(k, -1)
	if a := h.attr(ino); a.Size != 2*sim.PageSize+64 || a.Mtime <= shown {
		t.Fatalf("the fsync stored size %d and mtime %d, the kernel shown %d", a.Size, a.Mtime, shown)
	}
	wantCounter(t, h, k, r)
}

// A lock carries another node's write past a successor that does not know the mtime its
// predecessor showed.
func TestALockCarriesAWriteAfterASuccessorForgotTheShownMtime(t *testing.T) {
	h, k, w, r := markedFile(t, 2)
	ino := h.m.handles[r.Fh()].ino
	r.Read(0, 2*sim.PageSize)
	h.kernel(k, -1)
	w.Write(sim.PageSize, words(7, sim.PageSize, 64))
	h.kernel(k, -1)
	r.Read(0, 8)
	h.kernel(k, -1)
	h.successor(h.m.Handles(nil), h.m.Locks(nil))
	counterElsewhere(h, ino)
	wantCounter(t, h, k, r)
}

// Two nodes write the same page of a file under no lock, and the first's write waits in its buffer
// or is sent through. At each step of that write or of its flush the other writes and closes, and a process of the first reads the page,
// takes the lock and reads it again: what the disks hold then, the other's bytes where they landed
// last (issue #597). A daemon that answers a READ from the bytes of a flush in flight (readFromBuffer)
// leaves its kernel those under the other's mtime, and the read under the lock keeps them.
func TestALockCarriesAWriteThatLandedOverOneWhoseAnswerIsOut(t *testing.T) {
	for _, by := range []string{"write", "fsync", "close", "read", "write elsewhere"} {
		for _, planted := range []bool{false, true} {
			if (by == "write" || by == "read") && planted {
				continue
			}
			t.Run(fmt.Sprintf("%s/planted %v", by, planted), func(t *testing.T) {
				theirs, stale := 0, 0
				for at, met := 0, true; met; at++ {
					cfg := Config{Grants: granted(0, 64), WriteBack: 1 << 20}
					if by == "write" {
						cfg = Config{}
					}
					h, k, ino := pagedFileOn(t, cfg, 4)
					h.m.plant.readFromBuffer = planted
					w, r := k.Process(1), k.Process(2)
					w.Open("f", 2)
					r.Open("f", 2)
					h.kernel(k, -1)
					b := otherNode(h)
					fh := b.open(ino).Fh
					if by != "write" {
						w.Write(0, words(7, 0, sim.PageSize))
						h.kernel(k, -1)
					}

					calls := []func(){func() { r.Read(0, 8) }, func() { r.Lock(true) }, func() { r.Read(0, 8) }}
					reader := func() {
						for ; len(calls) > 0 && !r.Busy(); calls = calls[1:] {
							calls[0]()
							h.kernel(k, -1)
						}
					}
					points := 0
					h.point = func() {
						if points++; points == at+1 {
							b.ok(b.write(ino, fh, 0, words(8, 0, sim.PageSize)))
							b.ok(b.sync(fuseproto.OpFlush, ino, fh))
						}
						if points > at {
							reader()
						}
					}
					switch by {
					case "write":
						w.Write(0, words(7, 0, sim.PageSize))
					case "fsync":
						w.Fsync()
					case "close":
						w.Close()
					case "read":
						k.DropCache(ino)
						w.Read(0, 8)
					case "write elsewhere":
						w.Write(3*sim.PageSize, words(7, 0, sim.PageSize))
					}
					h.kernel(k, -1)
					h.point, met = nil, points > at
					reader()
					if w.Busy() || r.Busy() {
						t.Fatalf("at step %d a call did not return", at)
					}
					want := h.data[ino][:8]
					if bytes.Equal(want, words(8, 0, 8)) {
						theirs++
					}
					if !bytes.Equal(r.Data, want) {
						stale++
						if !planted {
							t.Errorf("at step %d the read under the lock returned %x, and the disks hold %x", at, r.Data, want)
						}
					}
				}
				if theirs == 0 || planted && stale == 0 {
					t.Fatalf("the other node's write landed last %d times, and %d reads were stale", theirs, stale)
				}
			})
		}
	}
}
