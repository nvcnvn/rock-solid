package node

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	swarmPages    = 16
	swarmSyncName = "c"
)

// syncFile is what the commit job's file of one slot must hold, by page: the write ID of the newest write
// an fsync answered, and the one that every node must read from settledAt on, its writer's machine having
// died.
type syncFile struct {
	ids       uint64
	synced    [swarmPages]uint64
	settled   [swarmPages]uint64
	settledAt core.Tick
}

// syncProc is a process's place in the commit job: whether the file it holds is its own, the pages it
// wrote since its last fsync, by write ID, the file another slot's it reads and the page it reads.
type syncProc struct {
	own     bool
	checked bool
	wrote   [swarmPages]uint64
	dirty   bool
	slot    int
}

// syncNext makes the commit job's next call. A process reads its own file, which its predecessor on a machine that
// died may have written, then overwrites pages in place and syncs them for as long as it runs, never
// closing the file, as a database does its log; in one mount's place in two it reads the others' files instead.
func (p *swarmProc) syncNext() {
	w, c := p.w, &p.sync
	if p.p.Fh() == 0 {
		if w.draining {
			p.closed = true
			return
		}
		*c = syncProc{own: p.slot%2 == 0, slot: p.slot}
		p.failed = false
		flags := uint32(flagsWrite)
		if !c.own {
			c.slot, flags = int(p.rng.Below(swarmMounts*swarmProcs/2))*2, flagsRead
		}
		p.p.Open(fmt.Sprintf("%s%d", swarmSyncName, c.slot), flags)
		return
	}
	f := &w.syncs[c.slot]
	switch {
	case p.failed || c.checked && (w.draining || !c.own):
		p.p.Close()
	case !c.checked:
		c.checked = true
		p.p.Read(0, swarmPages*sim.PageSize)
	case c.dirty && p.rng.Chance(1, 2):
		if p.rng.Chance(1, 4) {
			p.p.Fsync()
		} else {
			p.p.Fdatasync()
		}
	default:
		page := p.rng.Below(swarmPages)
		f.ids++
		c.wrote[page], c.dirty = f.ids, true
		p.p.Write(int64(page)*sim.PageSize, wbWords(f.ids, int64(page)*sim.PageSize, sim.PageSize))
	}
}

func (p *swarmProc) syncTook(op sim.Op) {
	c, f := &p.sync, &p.w.syncs[p.sync.slot]
	kind, failed := op.Input[0]&0xff, op.Output[0] != 0
	p.failed = p.failed || failed
	switch {
	case failed && (kind != sim.FileRead || len(p.p.Data) == 0):
	case kind == sim.FileFsync:
		for i, id := range c.wrote {
			f.synced[i] = max(f.synced[i], id)
		}
		c.wrote, c.dirty = [swarmPages]uint64{}, false
		p.w.syncsKept++
	case kind == sim.FileRead:
		want := &f.synced
		if !c.own {
			if p.openAt < f.settledAt || f.settledAt == 0 {
				return
			}
			want = &f.settled
		}
		if p.m.left(p.openAt) {
			return
		}
		check := syncedRead
		if failed {
			check = syncedPages
		}
		if err := check(p.p.Data, want, f.ids); err != nil {
			p.w.fail(fmt.Errorf("client %d on mount %d: %s: %w", p.client, p.m.k, swarmCall(op), err))
			return
		}
		if failed {
			return
		}
		if p.w.syncReads++; !c.own {
			p.w.deadReads++
		}
	}
}

// syncedRead checks a read of a whole file of the commit job.
func syncedRead(data []byte, want *[swarmPages]uint64, last uint64) error {
	if len(data) != swarmPages*sim.PageSize {
		return fmt.Errorf("%d bytes, want %d", len(data), swarmPages*sim.PageSize)
	}
	return syncedPages(data, want, last)
}

// syncedPages checks the first bytes of a file of the commit job: each word is a write's of its page, no
// older than want says and none past last.
func syncedPages(data []byte, want *[swarmPages]uint64, last uint64) error {
	for i := 0; i < len(data); i += 8 {
		v := binary.LittleEndian.Uint64(data[i:])
		if id := v >> 32; id < want[i/sim.PageSize] || id > last || v&(1<<32-1) != uint64(i/8) {
			return fmt.Errorf("offset %d holds %#x of write %d, want write %d, which an fsync answered, or a later one", i, v, id, want[i/sim.PageSize])
		}
	}
	return nil
}

// report ends the loss of file name that p's mount holds, if any, as an operator's sync -d of it does.
func (w *swarmRun) report(p *swarmProc, name string) error {
	if !slices.ContainsFunc(p.m.g.Unreported(nil), func(l fsclient.Unreported) bool { return l.Ino == w.inos[name] }) {
		return nil
	}
	if err := w.do(p, probeWithin, "report's open of "+name, func(p *sim.Process) { p.Open(name, flagsRead) }); err != nil {
		return err
	}
	if err := w.do(p, probeWithin, "report's fsync of "+name, (*sim.Process).Fsync); p.p.Busy() || p.p.Errno != int32(fsclient.EIO) {
		return fmt.Errorf("at %d mount %d's fsync of %s, which lost writes, fails with errno %d, want EIO: %w", w.s.Time(), p.m.k, name, p.p.Errno, err)
	}
	return w.do(p, probeWithin, "report's close of "+name, (*sim.Process).Close)
}

// readSynced reads every commit file whole through each mount, from what its kernel holds and again from the disks, and
// checks it holds what an fsync answered.
func (w *swarmRun) readSynced() error {
	for _, m := range w.mounts {
		p := m.procs[0]
		for i := 0; i < len(w.syncs); i += 2 {
			f, name := &w.syncs[i], fmt.Sprintf("%s%d", swarmSyncName, i)
			if err := w.report(p, name); err != nil {
				return err
			}
			if err := w.do(p, probeWithin, "read-back's open of "+name, func(p *sim.Process) { p.Open(name, flagsRead) }); err != nil {
				return err
			}
			for range 2 {
				if err := w.do(p, probeWithin, "read-back of "+name, func(p *sim.Process) { p.Read(0, swarmPages*sim.PageSize) }); err != nil {
					return err
				}
				if err := syncedRead(p.p.Data, &f.synced, f.ids); err != nil {
					return fmt.Errorf("at %d mount %d's read-back of %s: %w", w.s.Time(), m.k, name, err)
				}
				m.kern.DropCache(w.inos[name])
			}
			for _, id := range f.synced {
				if id > 0 {
					w.readBack++
				}
			}
			if err := w.do(p, probeWithin, "read-back's close of "+name, (*sim.Process).Close); err != nil {
				return err
			}
		}
	}
	return nil
}

// machineDied notes what the death of mount m's machine leaves: its writers' files wait until its session
// ended, and what its commit jobs synced is what every node must read from then on.
func (w *swarmRun) machineDied(m *swarmMount) {
	at := w.s.Time() + swarmFenced
	for _, p := range m.procs {
		if p.job == jobFile && p.file.id != 0 {
			if w.files.writer[p.file.file] == p {
				w.files.from[p.file.file] = at
			}
			p.leaveFile()
		}
		if p.job == jobSync && p.sync.own {
			f := &w.syncs[p.slot]
			f.settled, f.settledAt = f.synced, at
		}
	}
}
