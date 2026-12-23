package node

import (
	"fmt"
	"slices"
)

// wbBackRead is the size of each read of the read-back.
const wbBackRead = 128 << 10

// readBack reads every file whole past the kernel's page cache once the quiet time ends, so invWbLost checks the bytes
// of every write a clean close covered against what the stores serve: the quiet time's reads mostly hit the pages the
// writers left, which an open with keep_cache keeps. Every process but a writer still owing first closes the file it
// holds and opens none, then the reader opens each file, drops its pages and reads it to its end, for as long as bytes keep
// coming: a disk drawn 100 times slow serves half a megabyte a second. What stopped the run meanwhile is the invariants' to report.
func (w *wbRun) readBack() error {
	idle := func() bool {
		return w.errnoErr != nil || !slices.ContainsFunc(w.procs, func(pr *wbProc) bool { return !pr.owing() && (pr.open || pr.p.Busy()) })
	}
	w.draining = true
	if !w.until(wbQuiet, idle) && !w.stopped() {
		return fmt.Errorf("at %d a process still holds a file open", w.s.Time())
	}
	if w.errnoErr != nil || w.stopped() {
		return nil
	}
	w.readingBack = true
	done := func() bool { return w.backNext == wbFiles && idle() }
	for !done() {
		if n := w.backBytes; !w.until(wbQuiet, func() bool { return done() || w.backBytes > n }) {
			if w.stopped() {
				return nil
			}
			return fmt.Errorf("at %d the read-back read %d bytes of %d files and no more for %d s", w.s.Time(), w.backBytes, w.backNext, wbQuiet/Interval)
		}
	}
	return nil
}

// owing reports whether the process writes a file it has not yet written to the size it owes. It goes on writing as
// before the drain, beside the read-back: CloseToOpen holds a writer's close to every byte the file holds, and a
// writer whose writes fail EIO for good, as after a new session, never stops owing, so every process may be one.
func (pr *wbProc) owing() bool { return pr.id != 0 && pr.written < pr.size }

// readNext is the process's next call once the run drains: close the file it holds; the reader's, in the read-back,
// open the next file not read (back 1), drop its pages and read it from its start (back 2) until a read fails or comes
// back short.
func (pr *wbProc) readNext() {
	w, p := pr.w, pr.p
	switch {
	case !pr.reader:
		if pr.open {
			p.Close()
			pr.closing = true
		}
	case pr.back == 0 && w.backNext < wbFiles:
		pr.file, pr.id, pr.back = w.backNext, 0, 1
		w.backNext++
		fallthrough
	case pr.back == 1 && !pr.open:
		pr.open, pr.ino, pr.openAt, pr.reported = true, 0, w.s.Time(), 0
		p.Open(fmt.Sprintf("f%d", pr.file), 0)
	case pr.back == 1:
		w.kern.DropCache(pr.ino)
		pr.back, pr.backAt = 2, 0
		p.Read(0, wbBackRead)
	case pr.back == 2:
		got := int64(w.hist.Ops()[pr.op].Output[1])
		w.backBytes += int(got)
		if pr.backAt += got; p.Errno != 0 || got < wbBackRead {
			pr.back = 0
			p.Close()
			pr.closing = true
			return
		}
		p.Read(pr.backAt, wbBackRead)
	}
}
