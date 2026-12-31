package node

import (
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
	swarmFileName = "f"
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
		ops[i].Done = ops[i].Done && !w.hist.BesideDrop(i) // Issue #681.
	}
	ops = slices.DeleteFunc(ops, func(op sim.Op) bool {
		if op.Input[0]&0xff == sim.FileOpen {
			return !inos[op.Output[1]]
		}
		return !inos[op.Input[0]>>8]
	})
	w.closeReads = heldReads(ops)
	if b, bad := sim.CloseToOpen(ops, nil); bad {
		s := "client " + fmt.Sprint(ops[b.Read].Client) + ": " + swarmCall(ops[b.Read])
		if b.Close >= 0 {
			s += fmt.Sprintf("\n  misses client %d's %s, which covers write ID %d to %d", ops[b.Close].Client, swarmCall(ops[b.Close]), b.ID, b.End)
		}
		return fmt.Errorf("a read misses what a close before its open covers:\n  %s", s)
	}
	return nil
}

// heldReads is how many reads of ops sim.CloseToOpen holds to a close: those of bytes that a close before their open covers.
func heldReads(ops []sim.Op) int {
	type covered struct {
		at  core.Tick
		end uint64
	}
	n, closes, held, wrote := 0, map[uint64][]covered{}, map[uint32]core.Tick{}, map[uint32]uint64{}
	for _, op := range ops {
		if !op.Done || op.Output[0] != 0 {
			continue
		}
		ino := op.Input[0] >> 8
		switch op.Input[0] & 0xff {
		case sim.FileOpen:
			held[op.Client], wrote[op.Client] = op.Invoke, 0
		case sim.FileWrite:
			wrote[op.Client] = max(wrote[op.Client], op.Input[1]+op.Output[1])
		case sim.FileClose:
			closes[ino] = append(closes[ino], covered{op.Complete, wrote[op.Client]})
		case sim.FileRead:
			if slices.ContainsFunc(closes[ino], func(c covered) bool { return c.at < held[op.Client] && op.Input[1] < c.end }) {
				n++
			}
		}
	}
	return n
}
