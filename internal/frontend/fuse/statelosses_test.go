package fuse

import (
	"encoding/binary"
	"os/signal"
	"slices"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fsclient"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
)

// ReadState reads the losses no FSYNC reported back, with and without a Sleep before them, however
// many, and the appends in hand before them, and one that follows a longer state in its slot reads none of that one's.
func TestReadStateKeepsTheLossesNoFsyncReported(t *testing.T) {
	many := make([]fsclient.Unreported, 3000)
	for i := range many {
		many[i] = fsclient.Unreported{Ino: uint64(i), Fh: uint64(i % 2)}
	}
	for name, st := range map[string]State{
		"alone":         {Unreported: many[:2]},
		"after sleep":   {Unreported: many[:2], Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"many":          {Unreported: many},
		"many, slept":   {Unreported: many, Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"with a floor":  {Unreported: many[:1], Floor: 3, Handles: make([]fsclient.Handle, 5)},
		"none":          {Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"after appends": {Unreported: many[:2], Appends: []fsclient.Append{{Unique: 12, Offset: 4096}, {Unique: 14}}, FirstSent: []fsclient.FirstSent{{Session: 5, Last: 6}}, Sleep: fsclient.Sleep{Slept: 9, Known: true}},
		"appends, none": {Appends: []fsclient.Append{{Unique: 12, Offset: 4096}}},
	} {
		for slot := range int64(2) {
			fd := tempState(t)
			longer := State{Seq: uint64(slot), Session: 7, Handles: make([]fsclient.Handle, 5), Unreported: many}
			if err := pwriteState(fd, AppendState(nil, &longer), slot*stateSlot, true); err != nil {
				t.Fatal(err)
			}
			st.Seq, st.Session = 4+uint64(slot), 7
			if err := pwriteState(fd, AppendState(nil, &st), slot*stateSlot, len(st.Unreported) > 0); err != nil {
				t.Fatal(err)
			}
			got, err := ReadState(fd)
			if err != nil || got.Seq != st.Seq || !slices.Equal(got.Unreported, st.Unreported) || !slices.Equal(got.Appends, st.Appends) || got.Sleep != st.Sleep {
				t.Errorf("%s in slot %d: read back %d losses, sleep %+v, %v; want %d", name, slot, len(got.Unreported), got.Sleep, err, len(st.Unreported))
			}
		}
	}
}

// A state write a crash cuts anywhere leaves a state that names the loss: the older slot's, or the
// whole new one.
func TestACutStateWriteForgetsNoLoss(t *testing.T) {
	loss := []fsclient.Unreported{{Ino: 9}}
	older := State{Seq: 4, Session: 7, Unreported: loss, Sleep: fsclient.Sleep{Slept: 9, Known: true}}
	newer := State{Seq: 5, Session: 7, Unreported: loss, Handles: make([]fsclient.Handle, 2), Sleep: older.Sleep}
	b := AppendState(nil, &newer)
	state := int(stateEnd(b)) + 4
	for cut := range len(b) + 1 {
		fd := tempState(t)
		if err := pwriteState(fd, AppendState(nil, &older), 0, true); err != nil {
			t.Fatal(err)
		}
		tail := min(cut, len(b)-state)
		if _, err := unix.Pwrite(fd, b[state:state+tail], stateSlot+int64(state)); err != nil {
			t.Fatal(err)
		}
		if _, err := unix.Pwrite(fd, b[:cut-tail], stateSlot); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadState(fd); err != nil || !slices.Equal(got.Unreported, loss) {
			t.Fatalf("a write cut after %d of %d bytes: state %d names losses %+v, %v", cut, len(b), got.Seq, got.Unreported, err)
		}
	}
}

// A daemon that adopted a state naming a loss writes the loss in its own next state, before a session
// gave it a machine too, and what names it before the state: a write that fails or is cut between the
// two leaves the older state, which names it, not one that forgot it.
func TestAnAdoptingDaemonWritesTheLossesOn(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fds[0]); _ = unix.Close(fds[1]) })
	for _, fd := range fds {
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
	}
	ctx := core.Context{Pool: core.NewPool([][]byte{make([]byte, 4<<20)}, 0)}
	in := fuseproto.InitIn{Major: 7, Minor: 45, MaxReadahead: 128 << 10, Flags: fuseproto.FlagParallelDirops}
	o, _ := fsclient.Negotiate(&in)
	st := State{Seq: 4, Session: 7, Params: fuseproto.Params{Kernel: in, Daemon: o}, Unreported: []fsclient.Unreported{{Ino: 9}}}
	state := tempState(t)
	if err := pwriteState(state, AppendState(nil, &st), 0, true); err != nil {
		t.Fatal(err)
	}
	d := New(Config{Volume: 1, Pool: 1, Inc: 1})
	if err := d.Adopt(&ctx, Device{Fd: fds[1]}, &st, state, 9); err != nil {
		t.Fatal(err)
	}
	limit := unix.Rlimit{}
	if err := unix.Getrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	signal.Ignore(unix.SIGXFSZ)
	defer signal.Reset(unix.SIGXFSZ)
	for _, c := range []struct {
		name      string
		most, seq uint64
	}{{"no further than the state", stateSlot + stateEnd(AppendState(nil, d.current())) + 4, 4}, {"whole", limit.Cur, 5}} {
		d.st.Seq, d.broken, d.halted = 4, nil, false
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &unix.Rlimit{Cur: c.most, Max: limit.Max}); err != nil {
			t.Fatal(err)
		}
		_ = d.writeState()
		if err := unix.Setrlimit(unix.RLIMIT_FSIZE, &limit); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadState(state); err != nil || got.Seq != c.seq || !slices.Equal(got.Unreported, st.Unreported) {
			t.Errorf("written %s: state %d names losses %+v, %v; want state %d with %+v", c.name, got.Seq, got.Unreported, err, c.seq, st.Unreported)
		}
	}
}

// What follows a state may be what a longer one left there: a count past the most a state names sizes
// no read.
func TestACountNoStateHasSizesNoRead(t *testing.T) {
	for count, want := range map[uint32]uint64{maxStateLosses: 4 + maxStateLosses*stateLoss + 4, maxStateLosses + 1: 0, 1<<32 - 1: 0} {
		if end := lossesEnd(binary.LittleEndian.AppendUint32(nil, count), 0); end != want {
			t.Errorf("a count of %d ends the losses at %d, want %d", count, end, want)
		}
	}
}
