package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"golang.org/x/sys/unix"
)

// mountWriteBack is the bytes a mount buffers WRITEs in, in its loop's pool or, with a holder, in the state memfd's kept area. The
// pool grows by it once more, as the chunk client copies each flush into the pool again. Only a test sets it.
var mountWriteBack = 32 << 20

// keepWrites has a held mount's buffers outlive the daemon. Only a test clears it, for a daemon as the release before was.
var keepWrites = true

const (
	poolBytes = 64 << 20
	// pageRegion is the regions a loop's page slab maps, for its trees' memtable pages.
	pageRegion  = 64 << 20
	ringEntries = 256
	// bootTimer is the event that starts a loop's machine, mailTimer the one that wakes it for its mail.
	bootTimer core.TimerID = 0x6374626f6f74
	mailTimer core.TimerID = 0x6d61696c
	// claimTimer is a device's loop's next try to open a drive something else holds.
	claimTimer core.TimerID = 0x636c61696d
)

// wake reports whether ev only wakes a loop, to start its machine or take its mail.
func wake(ev *core.Event) bool {
	return ev.Kind == core.EvTimer && (ev.Timer == bootTimer || ev.Timer == mailTimer)
}

// mail is how other goroutines hand a loop work off the data path: calls the loop runs at its
// next event.
type mail struct {
	mu      sync.Mutex
	fs      []func(*core.Context)
	waiting atomic.Bool
	in      *loop.Inbox
}

// post queues f and wakes the loop. A full inbox drops the wake but not f: the loop is busy, and
// its next event runs f.
func (m *mail) post(f func(*core.Context)) {
	m.mu.Lock()
	m.fs = append(m.fs, f)
	m.mu.Unlock()
	m.waiting.Store(true)
	m.in.Post(&core.Event{Kind: core.EvTimer, Timer: mailTimer})
}

// run runs the calls posted, on the loop's goroutine, before the machine takes ev. EvResumed goes first, as the machine ends its
// leases on it and a call that ran before would act under them; the calls wait for the event after it.
func (m *mail) run(ctx *core.Context, ev *core.Event) {
	if ev.Kind == core.EvResumed || !m.waiting.Swap(false) {
		return
	}
	m.mu.Lock()
	fs := m.fs
	m.fs = nil
	m.mu.Unlock()
	for _, f := range fs {
		f(ctx)
	}
}

// loopDriver sends over TCP and runs disk actions on the ring; its disk is nil until the loop claimed it.
type loopDriver struct {
	*tcp.Driver
	disk *uring.Disk
}

func (d *loopDriver) Execute(a *core.Action) {
	if a.Kind == core.ActNetSend {
		d.Driver.Execute(a)
		return
	}
	d.disk.Execute(a)
}

// openDisk opens a voter's disk. A killed process's ring keeps its files open, and so their locks and a raw device's O_EXCL
// claim, until the kernel's teardown of the ring, in a worker after its I/O in flight, and the dead
// process leaves nothing to wait on, so a busy disk is retried every 10 ms for up to 2 s; past that the voter, which has
// nothing else to serve, exits for its supervisor to start again. A storage node's drive waits in its loop (claim).
func openDisk(r *uring.Ring, path string) (*uring.Disk, error) {
	d, err := r.Open(path, false)
	for deadline := time.Now().Add(2 * time.Second); errors.Is(err, unix.EBUSY) && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
		d, err = r.Open(path, false)
	}
	return d, err
}
