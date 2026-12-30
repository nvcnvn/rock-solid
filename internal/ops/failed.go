package ops

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
)

// Why a mount failed a request with an input/output error, or, for FailedLost, with the lost writes' own, as its facts name it.
const (
	FailedSuspend  = "suspend"
	FailedSession  = "session lost"
	FailedLost     = "lost writes"
	FailedUnfound  = "chunk unfound"
	FailedChunk    = "chunk call failed"
	FailedMeta     = "metadata call failed"
	FailedHandover = "resent after a restart"
	FailedMemory   = "out of buffers"
	FailedOther    = "other"
)

// failedText says each reason in words, with what to do or read next.
var failedText = map[string]string{
	FailedSuspend:  "the host was suspended while the call was under way; the program may try again",
	FailedSession:  "the file was open, or the call made, under a session the mount has lost: open the file again",
	FailedLost:     "the file lost writes that had been acknowledged; an fsync of it reports the loss and ends this",
	FailedUnfound:  "no disk in reach has the newest copy of a chunk: see rock-solid status",
	FailedChunk:    "the storage nodes refused the read or write, or the mount had lost its session: see rock-solid status",
	FailedMeta:     "the metadata group refused the call: see rock-solid status",
	FailedHandover: "the call was sent again, after a restart of the daemon or a lost answer, and what its first send did is not known",
	FailedMemory:   "the daemon had no free buffer; if it goes on, please report it",
	FailedOther:    "metadata that does not read back, or a change that lost to other nodes each time; if it goes on, please report it",
}

// FailedText is why's meaning, or why itself from a release after this one.
func FailedText(why string) string {
	if t := failedText[why]; t != "" {
		return t
	}
	return why
}

// MountFailed is the requests a mount failed for one reason since its daemon started: how many, and the newest one's age, opcode and inode.
type MountFailed struct {
	Why   string    `json:"why" name:"no"`
	Count uint64    `json:"count"`
	AgeUs core.Tick `json:"age_us"`
	Op    string    `json:"op" name:"no"`
	Inode uint64    `json:"inode,string" name:"no"`
}

// MountResume is a mount's return from a stop of its host: how long ago, how long the host was suspended, Moved for a virtual machine
// restored or moved meanwhile, and the files whose attributes it had the kernel drop.
type MountResume struct {
	AgeUs        core.Tick `json:"age_us"`
	SleptUs      core.Tick `json:"slept_us"`
	Moved        bool      `json:"moved"`
	DroppedFiles uint32    `json:"dropped_files"`
}

// MountTakeover is a daemon's take of a mount from one before it, Host its host's stop between the two if any, with the time
// suspended since boot that the state it took carried and the one it read.
type MountTakeover struct {
	Host         MountResume `json:"host"`
	SavedSleptUs core.Tick   `json:"saved_slept_us"`
	ReadSleptUs  core.Tick   `json:"read_slept_us"`
}

// stop says what the host did.
func (r *MountResume) stop() string {
	if r.Moved {
		return "its virtual machine was restored or moved"
	}
	return "its host was suspended for " + us(r.SleptUs).String()
}

// ago is an age with the wall time it began at on the mount's node, to the millisecond, wall being that node's at the read, zero for not known.
func ago(age core.Tick, wall time.Time) string {
	s := inHandFor(age) + " ago"
	if !wall.IsZero() {
		s += ", at " + wall.Add(-time.Duration(age)*time.Microsecond).UTC().Format("2006-01-02 15:04:05.000 MST")
	}
	return s
}

// FailedLines are a mount's lines of the calls it failed, the newest first, and of its host's stops, as explain mount prints them
// from facts its node built at wall.
func FailedLines(failed []MountFailed, r *MountResume, t *MountTakeover, wall time.Time) string {
	var b strings.Builder
	fs := slices.Clone(failed)
	slices.SortStableFunc(fs, func(x, y MountFailed) int { return cmp.Compare(x.AgeUs, y.AgeUs) })
	for _, f := range fs {
		b.WriteString(fmt.Sprintf("failed   %s with an error, the last %s (%s of inode %#x): %s\n", count(int(f.Count), "call"), ago(f.AgeUs, wall), f.Op, f.Inode, FailedText(f.Why)))
	}
	if r != nil {
		b.WriteString(fmt.Sprintf("resumed  %s: %s, so the kernel dropped its cached attributes of %s\n", ago(r.AgeUs, wall), r.stop(), count(int(r.DroppedFiles), "file")))
	}
	if t == nil {
		return b.String()
	}
	b.WriteString(fmt.Sprintf("restart  its daemon took the mount over from the one before %s; ", ago(t.Host.AgeUs, wall)))
	if t.Host.DroppedFiles == 0 && !t.Host.Moved {
		b.WriteString("it dropped nothing the kernel had cached\n")
	} else {
		b.WriteString(fmt.Sprintf("%s meanwhile, so the kernel dropped its cached attributes of %s\n", t.Host.stop(), count(int(t.Host.DroppedFiles), "file")))
	}
	return b.String()
}
