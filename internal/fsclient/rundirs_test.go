package fsclient

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim/clock"
	"github.com/nvcnvn/rock-solid/internal/sim/seeds"
)

// runDirs are the directories a run with dirs makes and moves, and dirGap the most time between
// two of one daemon's steps on them.
var runDirs = []string{"d0", "d1", "d2", "d3"}

const dirGap = churnGap / 4

// opDirStep is a setup step that next resolves to a directory's MKDIR or RENAME when it sends it, and
// opFileCall one it resolves to a file's SETXATTR or LINK.
const (
	opDirStep  fuseproto.Opcode = 1<<32 - 16
	opFileCall fuseproto.Opcode = 1<<32 - 17
)

// The adoption run's invariants hold while both daemons set an xattr of the files, link and chmod them. A
// successor sent a chmod again that its predecessor's Txn did holds the ctime that Txn stored.
func TestTheMountsAdoptionRunKeepsItsInvariantsWithFileCalls(t *testing.T) {
	seeds.Run(t, 1, 5, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.adopting, r.fileCalls = true, true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}

// callGap is the most time between two of one daemon's calls on the files in a run with fileCalls.
const callGap = core.Tick(20_000)

// dirStep has daemon d make or move one of runDirs next, while the other daemon may move another, or,
// in a run with fileCalls, set an xattr of a file or link it.
func (r *fsRun) dirStep(d *daemon) {
	if len(r.names) == 0 {
		return // The volume may have no root yet: an adopting daemon is ready before setup made a file.
	}
	op, gap := opDirStep, dirGap
	if r.fileCalls {
		op, gap = opFileCall, callGap
	}
	d.dirAt = r.s.Time() + core.Tick(r.rng.Below(uint64(gap)))
	d.steps = append(d.steps, fuseproto.Request{Opcode: op})
	d.n.Call(d.loop, func(ctx *core.Context, acts []core.Action) []core.Action { return d.pass(ctx, acts, d.next) })
}

// resolve replaces a step that is decided as it is sent.
func (r *fsRun) resolve(rq *fuseproto.Request) {
	switch rq.Opcode {
	case opDirStep:
		*rq = r.dirRequest()
	case opFileCall:
		*rq = r.fileCall()
	}
}

// fileCall is a SETXATTR of one of the run's files, or, one time in four each, a LINK of it by a new name or a
// chmod, which a successor is sent again; of the root while the file's name is gone.
func (r *fsRun) fileCall() fuseproto.Request {
	r.ids++
	ino := r.files[r.rng.Below(2)].ino
	if ino == 0 {
		ino = meta.RootInode
	} else if r.rng.Chance(1, 4) {
		return fuseproto.Request{Opcode: fuseproto.OpLink, NodeID: meta.RootInode, OldNodeID: ino, Name: fmt.Appendf(nil, "l%d", r.ids)}
	} else if r.rng.Chance(1, 3) {
		return fuseproto.Request{Opcode: fuseproto.OpSetattr, NodeID: ino, Setattr: fuseproto.Setattr{Valid: fuseproto.AttrMode, Mode: 0o644}}
	}
	v := binary.LittleEndian.AppendUint64(nil, r.ids)
	return fuseproto.Request{Opcode: fuseproto.OpSetxattr, NodeID: ino, Name: []byte("user.a"), Data: v, Size: uint32(len(v))}
}

// links reports that v, the attributes a Txn that puts an entry of the inode puts, are a LINK's.
func links(v []byte) bool {
	var a meta.Attr
	return meta.DecodeAttr(v, &a) == nil && a.Mode&meta.ModeType == meta.ModeFile && a.Nlink > 1
}

// dirRequest is a MKDIR of one of runDirs, under the root or another of them, if the leader's state
// lacks it, or else its RENAME, keeping its name, from its parent to the root or any of them, its
// own descendants and itself included, as the kernel of a node whose cache is behind may send.
func (r *fsRun) dirRequest() fuseproto.Request {
	at := map[string][2]uint64{}
	dirs := []uint64{meta.RootInode}
	_ = r.each(func(k *meta.Key, v []byte) error {
		ino, mode, err := meta.DecodeEntry(v)
		if k.Tag == meta.InodeEntry && err == nil && mode == meta.ModeDir && slices.Contains(runDirs, string(k.Name)) {
			at[string(k.Name)] = [2]uint64{k.Inode, ino}
			dirs = append(dirs, ino)
		}
		return nil
	})
	name := runDirs[r.rng.Below(uint64(len(runDirs)))]
	to := dirs[r.rng.Below(uint64(len(dirs)))]
	if e, ok := at[name]; ok {
		return fuseproto.Request{Opcode: fuseproto.OpRename, NodeID: e[0], Name: []byte(name), NewDir: to, NewName: []byte(name)}
	}
	return fuseproto.Request{Opcode: fuseproto.OpMkdir, NodeID: to, Name: []byte(name), Mode: 0o755}
}

// The mount run's invariants hold while both daemons make directories and move them across each
// other, into their own descendants too, and no directory becomes its own ancestor.
func TestTheMountsRunKeepsItsInvariantsMovingDirectoriesAcrossEachOther(t *testing.T) {
	moves := 0
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newFSRun(t, seed, plants{})
		r.dirs = true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		moves += r.dirMoves
	})
	if seeds.Default() && moves < 50 {
		t.Fatalf("%d directories moved across directories in the run's seeds", moves)
	}
}

// The directory-moving run's found seeds, kept as regression runs: 7579 read a file its node's
// kernel still trusted, within its lease, after a pause had moved the node's clocks past the lease's
// end before the daemon noticed it lapsed.
func TestTheMountsRunMovingDirectoriesKeepsItsInvariantsOnItsFoundSeeds(t *testing.T) {
	for _, seed := range []uint64{7579} {
		r := newFSRun(t, seed, plants{})
		r.dirs = true
		if err := r.run(); err != nil {
			t.Errorf("seed %d: %v", seed, err)
		}
	}
}

// Seed 7579's schedule, scripted on the clocks alone: a daemon passes at 500 with its lease ending at
// CLOCK_BOOTTIME 1000, its node pauses, counted, from 1200 to 3000, and its next pass at 3100 finds the
// lease out. The lapse dates from 1000, when the lease's end came; dated from the last pass, as the
// harness once did, it would start at 500 and count the reads between as after the lapse.
func TestALapseDatesFromWhenTheLeasesEndCame(t *testing.T) {
	m := clock.New(0, core.Clocks{}, clock.Unit)
	const pass, end, now = core.Tick(500), core.Tick(1000), core.Tick(3100)
	out, _ := m.When(pass, end)
	m.Stop(1200, clock.PauseCounted)
	m.Resume(3000)
	if at := lapseAt(m, out, end, now, false); at != end {
		t.Fatalf("the lapse dates from %d, want %d", at, end)
	}
	if at := lapseAt(m, pass, end, now, false); at != pass {
		t.Fatalf("dated from the last pass, the lapse starts at %d: the rebased clocks no longer show the bug", at)
	}
}

// The truncate run's invariants hold while both daemons set an xattr of its files and link them, whose
// answers may bring a cut of the other node's before its drain does.
func TestTheTruncateRunKeepsItsInvariantsWithXattrsAndLinks(t *testing.T) {
	seeds.Run(t, 1, 10, func(seed uint64) {
		r := newTruncRun(t, seed, plants{})
		r.writeBack, r.fileCalls = seed%2 == 1, true
		if err := r.run(); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	})
}
