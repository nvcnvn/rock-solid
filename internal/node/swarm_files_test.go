package node

import (
	"encoding/binary"
	"fmt"
	"slices"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

const (
	swarmFiles    = 2
	swarmFileMax  = 128 << 10
	swarmPages    = 16
	flagsWrite    = 2
	swarmFileName = "f"
	swarmSyncName = "c"
)

// swarmFenced is how long after a client machine's death its session surely ended everywhere.
var swarmFenced = meta.DeadWait + meta.SessionLease

// fileJob is what the file job's processes share: each file's writer, one at a time as sim.CloseToOpen
// asks, the last writer's ID and the file's size, and from when it may be written again after its
// writer's machine died.
type fileJob struct {
	writer [swarmFiles]*swarmProc
	size   [swarmFiles]int64
	from   [swarmFiles]core.Tick
	ids    uint64
}

// fileProc is a process's place in the file job: the file it holds, the ID it writes, 0 as a reader, and
// the reads it has left.
type fileProc struct {
	file          int
	id            uint64
	written, size int64
	left          int
	synced        bool
}

// fileNext makes the file job's next call: a writer writes its file whole, may fsync it and closes it, a
// reader reads anywhere in it.
func (p *swarmProc) fileNext() {
	w, f, j := p.w, &p.file, &p.w.files
	switch {
	case p.p.Fh() == 0:
		p.leaveFile()
		if w.draining {
			p.closed = true
			return
		}
		*f = fileProc{file: int(p.rng.Below(swarmFiles)), left: int(p.rng.Range(1, 4))}
		p.failed = false
		flags := uint32(flagsRead)
		if j.writer[f.file] == nil && w.s.Time() >= j.from[f.file] && p.rng.Chance(1, 2) {
			j.ids++
			j.writer[f.file], f.id, flags = p, j.ids, flagsWrite
			f.size = max(j.size[f.file], 8*int64(p.rng.Range(1, swarmFileMax/8)))
		}
		p.p.Open(fmt.Sprintf("%s%d", swarmFileName, f.file), flags)
	case p.failed || w.draining && f.id == 0:
		p.p.Close()
	case f.written < f.size:
		if f.id == 0 {
			break
		}
		n := min(f.size-f.written, 8*int64(p.rng.Range(1, 8<<10)))
		p.p.Write(f.written, wbWords(f.id, f.written, int(n)))
	case f.id != 0 && !f.synced && p.rng.Chance(1, 2):
		f.synced = true
		p.p.Fsync()
	case f.id == 0 && f.left > 0:
		f.left--
		p.p.Read(8*int64(p.rng.Below(uint64(j.size[f.file]+sim.PageSize)/8)), 8*int(p.rng.Range(1, 8<<10)))
	default:
		p.p.Close()
	}
}

// leaveFile gives up the file the process wrote, once it holds it open no more.
func (p *swarmProc) leaveFile() {
	if j := &p.w.files; p.file.id != 0 && j.writer[p.file.file] == p {
		j.writer[p.file.file] = nil
	}
}

func (p *swarmProc) fileTook(op sim.Op) {
	if op.Output[0] != 0 {
		p.failed = true
		return
	}
	if op.Input[0]&0xff == sim.FileWrite {
		p.file.written = int64(op.Input[1] + op.Output[1])
		j := &p.w.files
		j.size[p.file.file] = max(j.size[p.file.file], p.file.written)
	}
}

// closeToOpen is the file job's first read that misses what a close before its open covers. A close after a
// failed write leaves the file partly written, so it covers nothing.
func (w *swarmRun) closeToOpen() error {
	inos := map[uint64]bool{}
	for _, op := range w.hist.Ops() {
		if op.Input[0]&0xff == sim.FileOpen && op.Done && op.Output[0] == 0 && sim.UnpackName(op.Input[2])[:1] == swarmFileName {
			inos[op.Output[1]] = true
		}
	}
	ops := slices.Clone(w.hist.Ops())
	short := map[uint32]bool{}
	for i := range ops {
		switch op := &ops[i]; op.Input[0] & 0xff {
		case sim.FileOpen:
			short[op.Client] = false
		case sim.FileWrite:
			short[op.Client] = short[op.Client] || !op.Done || op.Output[0] != 0
		case sim.FileClose:
			if short[op.Client] {
				op.Output[0] = uint64(fsclient.EIO)
			}
		}
		if w.hist.StoppedShort(i) {
			ops[i].Input[2] = ops[i].Output[1]
		}
		if k := ops[i].Input[0] & 0xff; k == sim.FileClose && ops[i].Done && ops[i].Output[0] == 0 {
			w.closes++
		}
	}
	ops = slices.DeleteFunc(ops, func(op sim.Op) bool {
		if op.Input[0]&0xff == sim.FileOpen {
			return !inos[op.Output[1]]
		}
		return !inos[op.Input[0]>>8]
	})
	if b, bad := sim.CloseToOpen(ops, nil); bad {
		s := "client " + fmt.Sprint(ops[b.Read].Client) + ": " + swarmCall(ops[b.Read])
		if b.Close >= 0 {
			s += fmt.Sprintf("\n  misses client %d's %s, which covers write ID %d to %d", ops[b.Close].Client, swarmCall(ops[b.Close]), b.ID, b.End)
		}
		return fmt.Errorf("a read misses what a close before its open covers:\n  %s", s)
	}
	return nil
}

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
	switch kind := op.Input[0] & 0xff; {
	case op.Output[0] != 0:
		p.failed = true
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
		if err := syncedRead(p.p.Data, want, f.ids); err != nil {
			p.w.fail(fmt.Errorf("client %d on mount %d: %s: %w", p.client, p.m.k, swarmCall(op), err))
			return
		}
		if p.w.syncReads++; !c.own {
			p.w.deadReads++
		}
	}
}

// syncedRead checks a read of a whole file of the commit job: each word is a write's of its page, no
// older than want says and none past last.
func syncedRead(data []byte, want *[swarmPages]uint64, last uint64) error {
	if len(data) != swarmPages*sim.PageSize {
		return fmt.Errorf("%d bytes, want %d", len(data), swarmPages*sim.PageSize)
	}
	for i := 0; i < len(data); i += 8 {
		v := binary.LittleEndian.Uint64(data[i:])
		if id := v >> 32; id < want[i/sim.PageSize] || id > last || v&(1<<32-1) != uint64(i/8) {
			return fmt.Errorf("offset %d holds %#x of write %d, want write %d, which an fsync answered, or a later one", i, v, id, want[i/sim.PageSize])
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
