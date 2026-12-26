package fsclient

import (
	"slices"

	"github.com/nvcnvn/rock-solid/internal/trace"
)

// run joins the steps of parts.
func run(parts ...[][4]uint64) *fileTrace { return written(slices.Concat(parts...)) }

// gaveUp is a file of 128 bytes that nodes 7 and 8 have open, of whose truncate or utimes to size, recorded as step, 7 gets no answer.
func gaveUp(step, size uint64) [][4]uint64 {
	return slices.Concat(opened, commits(7, 128, 0), unanswered(step, size, 0))
}

var opened = [][4]uint64{{7, stepOpening, 0, 0}, {7, stepOpened, 0, 0}, {8, stepOpening, 0, 0}, {8, stepOpened, 0, 0}}

// unanswered is a call of node 7's, recorded as step, that sets the size of a file of 128 bytes and gets no answer. owes is 1 while
// the node has writes to commit.
func unanswered(step, size, owes uint64) [][4]uint64 {
	return [][4]uint64{{7, step, size, 128}, {7, stepUnanswered, step, owes}}
}

// commits is a write of node n from the file's size was, or inside it, to size to, and its commit.
func commits(n, to, was uint64) [][4]uint64 {
	return slices.Concat(writes(n, to, was), [][4]uint64{{n, stepCommit, to, was}, {n, stepCommitted, to, 0}})
}

// writes is that write, answered.
func writes(n, to, was uint64) [][4]uint64 {
	from := was
	if to == was {
		from, to = 0, 64
	}
	return [][4]uint64{{n, stepSent, to, from << 1}, {n, stepWrote, to, from<<1 | 1}}
}

// resized is a call of node n that sets the size to to, answered, and timed one that sets the times.
func resized(n, to, was uint64) [][4]uint64 {
	return [][4]uint64{{n, stepResize, to, was}, {n, stepTruncated, to, 0}}
}

func timed(n, size uint64) [][4]uint64 {
	return [][4]uint64{{n, stepTimes, size, size}, {n, stepTimed, size, 0}}
}

// settled is a settle of node n's of the gap from the size to to, which both nodes answer at that size.
func settled(n, size, to uint64) [][4]uint64 {
	drain, drained := uint64(trace.FileDrain), uint64(trace.FileDrained)
	return [][4]uint64{{n, uint64(trace.FileSettles), to, 0}, {n, uint64(trace.FileGapSettled), to, 0},
		{7, drain, 0, 2}, {7, drained, size, 0}, {8, drain, 0, 2}, {8, drained, size, 0}}
}

// synced is an fsync of node 7's answered with no error, no commit sent, that leaves the node nothing to commit.
var synced = [][4]uint64{{7, stepSync, 40, 1}, {7, stepSynced, 40, 0}}

// lateGrowth is a truncate up whose mount gave up waiting for its answer, landing after another node's commit found the old size. Its Txn
// compares no mtime, which is all that a commit inside the size moves.
func lateGrowth() *fileTrace {
	return run(gaveUp(stepResize, 192), commits(8, 128, 128), commits(8, 192, 192))
}

// lateTimes is the same of a utimes that stores a write past the size. The node wrote again before it landed, and commits that.
func lateTimes() *fileTrace {
	return run(opened, commits(7, 128, 0), writes(7, 192, 128), unanswered(stepTimes, 192, 1), writes(7, 64, 64), commits(8, 128, 128), commits(8, 192, 192),
		[][4]uint64{{7, stepSync, 40, 1}, {7, stepCommit, 192, 192}, {7, stepCommitted, 192, 0}, {7, stepSynced, 40, 0}})
}

// lateLandings are runs that no store and no mount take together, of a call that gets no answer, but the last. In those named cuts, shrinks,
// grows and stamps it lands after a change that its Txn compares landed (TestACallThatLandsLateIsRefusedAfterWhatItCompares): node 8 finds the
// size it set, or an fsync that sent no commit returns 0, as if a utimes had carried the write before it. In those named timesTakes an fsync does
// that over a write that came after the utimes was sent.
func lateLandings() map[string]*fileTrace {
	runs := map[string]*fileTrace{
		// A truncate down that frees nothing, as the file grew by a truncate.
		"shrinksAfterCommit": run(opened, commits(7, 64, 0), resized(7, 128, 64), unanswered(stepResize, 64, 0), commits(8, 128, 128), commits(8, 64, 64)),
		// The utimes was built at 128 bytes, a size the file had before it was sent and has again by the commit.
		"stampsAfterCommit": run(opened, commits(7, 64, 0), resized(8, 128, 64), resized(8, 64, 128), writes(7, 64, 64), unanswered(stepTimes, 128, 1),
			commits(8, 128, 64), synced),
		"timesTakesLaterWrite": run(gaveUp(stepTimes, 128), writes(7, 64, 64), synced),
		"timesTakesLaterSyncedWrite": run(gaveUp(stepTimes, 128), writes(7, 64, 64),
			[][4]uint64{{7, stepSync, 40, 3}, {7, stepSynced, 40, 0}}),
		"timesTakesRefusedCommit": run(gaveUp(stepTimes, 128), writes(7, 64, 64),
			[][4]uint64{{7, stepCommit, 128, 128}, {7, stepRefused, stepCommit, 1}}, synced),
		"timesTakesWriteBeforeItsAnswer": run(opened, commits(7, 128, 0), [][4]uint64{{7, stepTimes, 128, 128}}, writes(7, 64, 64),
			[][4]uint64{{7, stepTimed, 128, 1}}, synced),
	}
	for name, change := range map[string][][4]uint64{
		"OwnCommit": commits(7, 128, 128),
		"Commit":    commits(8, 128, 128),
		"Truncate":  resized(8, 128, 128),
		"Times":     timed(8, 128),
		"Settle":    settled(8, 128, 192),
	} {
		runs["cutsAfter"+name] = run(gaveUp(stepTruncate, 64), change, commits(8, 64, 64))
	}
	for name, change := range map[string][][4]uint64{
		"Truncate":  resized(8, 128, 128),
		"Times":     timed(8, 128),
		"Settle":    settled(8, 128, 192),
		"OwnSettle": settled(7, 128, 192),
	} {
		runs["growsAfter"+name] = run(gaveUp(stepResize, 192), change, commits(8, 192, 192))
	}
	return runs
}
