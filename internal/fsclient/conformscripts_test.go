package fsclient

import (
	"os"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// openedByTwo is a trace of a file, inode 9, that sessions 5 and 6 have open, and what adds a record of the purge's steps and
// of a session's to it.
func openedByTwo() (f *fileTrace, of func(ino uint64, step trace.PurgeStep, a, b, c uint64), file func(session uint64, step trace.FileStep, v, w uint64)) {
	f = &fileTrace{purges: true}
	of = func(ino uint64, step trace.PurgeStep, a, b, c uint64) {
		f.on(1)(trace.Record{Name: trace.OutPurge, Fields: [trace.MaxFields]uint64{ino, uint64(step), a, b, c}})
	}
	file = func(session uint64, step trace.FileStep, v, w uint64) {
		f.on(2)(trace.Record{Name: trace.OutFile, Fields: [trace.MaxFields]uint64{9, session, uint64(step), v, w}})
	}
	of(0, trace.PurgeOwns, 2, 0, 0)
	of(0, trace.PurgeGraceEnds, 2, 0, 0)
	for s := uint64(5); s < 7; s++ {
		of(0, trace.PurgeBegins, s, 0, 0)
		file(s, trace.FileOpening, 0, 0)
		of(9, trace.PurgeOpen, s, 1, 1)
		file(s, trace.FileOpened, 0, 0)
	}
	return f, of, file
}

// fencedCommit is a session that commits one of its two writes past the size, reads the attributes again for the other, and
// sends that commit to the metadata log just before the control plane fences it, so that it applies after. With grown
// another session's commit applies between the two: the late one, which checks the size it read, would then apply nothing.
func fencedCommit(grown bool) *fileTrace {
	f, of, file := openedByTwo()
	txns := uint64(0)
	commit := func(session, size uint64) {
		txns++
		of(0, trace.PurgeTxn, txns, 2<<32, session)
		of(9, trace.PurgeSize, size, 1, 0)
	}
	write := func(session, off, end uint64) {
		file(session, trace.FileSent, end, off<<1)
		file(session, trace.FileWrote, end, off<<1|1)
	}
	write(5, 0, 100)
	write(5, 100, 300)
	commit(5, 100)
	if grown {
		write(6, 100, 200)
	}
	of(0, trace.PurgeFences, 5, 3, 0)
	of(0, trace.PurgeTable, 3, 3, 0)
	if grown {
		commit(6, 200)
	}
	commit(5, 300)
	return f
}

// foundUnheard is a session that has a file settled for the bytes of another live one's write, which are on the disk though
// their writer has yet to hear so. With heard it does right after, and with dies its session is fenced before it could; with
// neither, nothing in the trace says that they landed.
func foundUnheard(heard, dies bool) *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(6, trace.FileSent, 300, 100<<1)
	file(5, trace.FileSettles, 500, 300<<1|1)
	of(0, trace.PurgeTxn, 2, 2<<32, 0)
	of(9, trace.PurgeSize, 100, 1, 0)
	of(9, trace.PurgeEntry, 100, 1, 1)
	if heard {
		file(6, trace.FileWrote, 300, 100<<1|1)
	}
	if dies {
		of(0, trace.PurgeFences, 6, 3, 0)
		of(0, trace.PurgeTable, 3, 3, 0)
	}
	return f
}

// cutSettled is a session that truncates a file to below its own uncommitted write while a settle of the file waits for its
// answer: the truncate cut the write, so the answer to the settle's drain claims none of it.
func cutSettled() *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(6, trace.FileSent, 300, 100<<1)
	file(6, trace.FileWrote, 300, 100<<1|1)
	file(5, trace.FileSettles, 500, 300<<1|1)
	of(0, trace.PurgeTxn, 2, 2<<32, 0)
	of(9, trace.PurgeSize, 100, 1, 0)
	of(9, trace.PurgeEntry, 100, 1, 1)
	of(9, trace.PurgeDrain, 1, 2, 0)
	of(0, trace.PurgeTxn, 3, 2<<32, 6)
	of(9, trace.PurgeSize, 50, 1, 0)
	of(9, trace.PurgeEntry, 50, 1, 0)
	file(6, trace.FileDrain, 2|1<<32, 0)
	of(9, trace.PurgeCounted, 6, 1, 0)
	return f
}

// reopenedUnheard is a session whose release of a file gets no answer, as the owner never hears it, and that opens the file
// again: a drain begun before that open reaches the owner waits for both sessions.
func reopenedUnheard() *fileTrace {
	f, of, file := openedByTwo()
	file(5, trace.FileSent, 100, 0)
	file(5, trace.FileWrote, 100, 1)
	of(0, trace.PurgeTxn, 1, 2<<32, 5)
	of(9, trace.PurgeSize, 100, 1, 0)
	file(5, trace.FileReleased, 0, 0)
	file(5, trace.FileOpening, 0, 0)
	of(0, trace.PurgeTxn, 2, 2<<32, 6)
	of(9, trace.PurgeSize, 50, 1, 0)
	of(9, trace.PurgeEntry, 50, 1, 0)
	of(9, trace.PurgeDrain, 1, 2, 0)
	of(9, trace.PurgeOpen, 5, 1, 1)
	file(5, trace.FileOpened, 0, 0)
	return f
}

func TestConformScriptedPurge(t *testing.T) {
	truncScript(t, plants{}).write(t, "purge-scripted-truncates")
	fencedCommit(false).write(t, "purge-scripted-late-commit")
	foundUnheard(true, false).write(t, "purge-scripted-found-unheard")
	foundUnheard(false, true).write(t, "purge-scripted-found-unheard-fenced")
	cutSettled().write(t, "purge-scripted-cut-settled")
	reopenedUnheard().write(t, "purge-scripted-reopened-unheard")
	if os.Getenv("CONFORM_PLANTS") == "" {
		return
	}
	fencedCommit(true).write(t, "purge-plant-lateCommitUnchecked-scripted")
	foundUnheard(false, false).write(t, "purge-plant-foundUnsaid-scripted")
	for _, c := range scriptedTruncPlants {
		truncScript(t, c.p).write(t, "purge-plant-"+c.name+"-scripted")
	}
}
