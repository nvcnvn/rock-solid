package loop_test

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"golang.org/x/sys/unix"
)

// The kernel completes a direct read or write on the thread that submitted it, and not while that thread sleeps uninterruptibly. So no
// other goroutine, which may sleep so until the loop answers, as one that drops a mount's pages does, runs on a thread a loop ran on.
func TestNoOtherGoroutineRunsOnALoopsThread(t *testing.T) {
	r := newRealLoop(t, 0)
	loops := map[int]bool{}
	running := make(chan struct{})
	r.c.afterWait = func() {
		if len(loops) == 0 {
			close(running)
		}
		loops[unix.Gettid()] = true
	}
	done := make(chan struct{})
	go func() { r.l.Run(); close(done) }()
	r.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: 1})
	<-running
	var stop atomic.Bool
	var mu sync.Mutex
	others := map[int]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for !stop.Load() {
				r.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: 1})
				_ = unix.Nanosleep(&unix.Timespec{Nsec: 50_000}, nil)
				mu.Lock()
				others[unix.Gettid()] = true
				mu.Unlock()
			}
		})
	}
	time.Sleep(time.Second)
	stop.Store(true)
	wg.Wait()
	r.l.Stop()
	<-done
	if len(loops) == 0 || len(others) == 0 {
		t.Fatalf("the case shows nothing: the loop ran on %d threads, the others on %d", len(loops), len(others))
	}
	for tid := range loops {
		if others[tid] {
			t.Errorf("thread %d ran the loop and another goroutine", tid)
		}
	}
}
