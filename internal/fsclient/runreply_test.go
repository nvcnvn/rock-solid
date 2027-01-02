package fsclient

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// dropEnd is the end of a Drop (Machine.DropDone).
type dropEnd struct {
	token uint64
	end   DropEnd
}

// grant has kernel k make d, as the rule of planted p has it, or as where nobody can ask it for the attributes.
func grant(k *sim.Mount, p *plants, unasked bool, d Drop, done func(dropEnd)) error {
	end := func(e DropEnd) func() { return func() { done(dropEnd{d.Token, e}) } }
	switch {
	case p.lockKeepsKernelSize:
		return k.Drop(d.AppendDrop(nil), end(DropSized))
	case d.Size > 0:
		return k.Drop(d.AppendDrop(nil), func() {
			if err := k.Raise(d.AppendRaise(nil), func() {
				if err := k.Drop(d.AppendDrop(nil), end(DropSized)); err != nil {
					panic(err)
				}
			}); err != nil {
				panic(err)
			}
		})
	case unasked:
		return k.Drop(d.AppendDrop(nil), end(DropUnsized))
	}
	k.AskOnce = p.lockAsksOnce
	return k.Grant(d.AppendDrop(nil), d.Token, func(sized bool) {
		if sized {
			end(DropSized)()
			return
		}
		end(DropUnsized)()
	})
}

// drop has a thread beside the loop make each drop asked for, whose end comes to the loop with dropTimer.
func (d *daemon) drop() {
	if d.cutDone {
		return
	}
	for _, dr := range d.out.Drops {
		if err := grant(d.mount, &d.g.plant, false, dr, func(e dropEnd) { d.dropped = append(d.dropped, e) }); err != nil {
			panic(err)
		}
	}
	if len(d.dropped) > 0 {
		d.acts = append(d.acts, core.Action{Kind: core.ActSetTimer, Timer: dropTimer, At: d.ctx.Now + 1})
	}
}

// drops hands the mount the drops that ended.
func (d *daemon) drops() {
	ended := d.dropped
	d.dropped = nil
	for _, e := range ended {
		d.g.DropDone(d.ctx, e.token, e.end, &d.out)
	}
}

// reply writes a reply to the mount, or takes a setup reply and sends setup's next request.
func (d *daemon) reply(frame []byte) {
	if u := binary.LittleEndian.Uint64(frame[8:]); !d.setups[u&^fuseproto.UniqueResend] {
		// Setup's requests, which the kernel never sent, open files it may not hold.
		switch err := d.mount.Write(frame); {
		case errors.Is(err, sim.ErrWedged):
			if d.r.wedgedErr == nil {
				d.r.wedgedErr = fmt.Errorf("daemon %d at %d µs: %w", d.k, d.ctx.Now, err)
			}
		case err != nil && !errors.Is(err, sim.ErrNoInode):
			panic(fmt.Sprintf("the mount refused a reply: %v", err))
		}
		// The kernel counts the timeout in jiffies, at CLOCK_BOOTTIME's slewed rate, at its slowest
		// bootSlowest thousandths of the raw clock's, which may be the one that ends the lease.
		if t, left := d.mount.Longest(), d.h.Left(leaseGrantor, lease.Now(d.ctx)); t*1000/bootSlowest > left && d.r.timeoutErr == nil {
			d.r.timeoutErr = fmt.Errorf("daemon %d gave a timeout of %d µs, up to %d µs of its raw clock, with %d µs of its lease left", d.k, t, t*1000/bootSlowest, left)
		}
		return
	}
	h, body, err := fuseproto.DecodeReply(frame)
	if err != nil {
		panic(err)
	}
	d.waiting, d.advance = false, true
	rq := d.steps[d.step-1]
	if rq.Opcode == fuseproto.OpRename && h.Error == 0 && rq.NodeID != rq.NewDir {
		d.r.dirMoves++
	}
	if h.Error != 0 && d.ready {
		// A fault failed a churn request, which may still apply.
		if name := d.r.rename(rq.Name); name != "" {
			if len(name) > NameMax {
				panic(fmt.Sprintf("daemon %d's churn failed until its file's name passed NameMax, last with errno %d", d.k, -h.Error))
			}
			d.steps = append(d.steps[:d.step], createStep(name))
		}
		// While a process relies on a lock of a session the mount left, the mount refuses every
		// change at once: the create waits for the next churn rather than failing again in a loop.
		d.parked = len(d.g.m.leftLocks) != 0
		d.advance = !d.parked
		return
	}
	if rq.Opcode == fuseproto.OpCreate || rq.Opcode == fuseproto.OpMknod {
		if h.Error != 0 {
			panic(fmt.Sprintf("setup's create of %q failed with errno %d", rq.Name, -h.Error))
		}
		e, err := fuseproto.DecodeEntry(body[:min(len(body), 128)])
		if err != nil {
			panic(err)
		}
		if g := d.r.gaps[string(rq.Name)]; len(g) > 0 && g[len(g)-1][1] == 0 {
			g[len(g)-1][1] = d.r.s.Time()
		}
		d.r.names[e.NodeID] = string(rq.Name)
		for i := range d.r.files {
			if f := &d.r.files[i]; f.name == string(rq.Name) {
				f.ino = e.NodeID
			}
		}
		if rq.Opcode == fuseproto.OpMknod {
			return
		}
		o, err := fuseproto.DecodeOpen(body[128:])
		if err != nil {
			panic(err)
		}
		d.steps = append(d.steps, fuseproto.Request{Opcode: fuseproto.OpRelease, NodeID: e.NodeID, Fh: o.Fh})
	}
}
