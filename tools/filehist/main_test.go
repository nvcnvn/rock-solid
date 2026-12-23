package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// Two clients of one local directory, whose clock files map one clock onto itself.
func TestTurnsOnALocalFileSystemKeepCloseToOpen(t *testing.T) {
	dir := t.TempDir()
	stop, clk := filepath.Join(dir, "stop"), filepath.Join(dir, "clock")
	lines := fmt.Sprintf("# %d %d\n", raw(), time.Now().UnixNano())
	ask := func() { r := raw(); lines += fmt.Sprintf("%d %d %d\n", r, r, r) }
	ask()
	errs := make(chan error)
	for c := uint32(1); c <= 2; c++ {
		w := workload{dir: filepath.Join(dir, "d"), stop: stop, files: 2, size: 128 << 10}
		go func() { errs <- w.run(filepath.Join(dir, fmt.Sprint(c)), c, 7) }()
	}
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(stop, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	ask()
	if err := os.WriteFile(clk, []byte(lines), 0o644); err != nil {
		t.Fatal(err)
	}
	var hosts []host
	for c := 1; c <= 2; c++ {
		h, err := readHost(fmt.Sprint(c), filepath.Join(dir, fmt.Sprint(c)), clk)
		if err != nil {
			t.Fatal(err)
		}
		hosts = append(hosts, h)
	}
	rep, err := check(hosts)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Break != "" || rep.Failed != 0 || rep.CrossReads == 0 || rep.Closes == 0 || rep.Held["1"] == 0 || rep.Held["2"] == 0 {
		t.Fatal(rep)
	}
}

func op(client uint32, from, to core.Tick, in, out [sim.OpWords]uint64) sim.Op {
	return sim.Op{Client: client, Invoke: from, Complete: to, Done: true, Input: in, Output: out}
}

// writer and reader each run on a host whose clock is off by its own amount from the controller's.
func histories(readerOpens core.Tick, sees uint64) []host {
	const ino, ahead, behind = 5 << 8, 3_000_000, 1_000_000
	write := func(at core.Tick, client uint32, id uint64) []sim.Op {
		at += ahead
		return []sim.Op{
			op(client, at, at+1, [4]uint64{sim.FileOpen}, [4]uint64{0, 5}),
			op(client, at+2, at+3, [4]uint64{sim.FileWrite | ino, 0, 4096, id << 32}, [4]uint64{0, 4096}),
			op(client, at+4, at+5, [4]uint64{sim.FileClose | ino}, [4]uint64{}),
		}
	}
	at := readerOpens + behind
	r := []sim.Op{
		op(2, at, at+1, [4]uint64{sim.FileOpen}, [4]uint64{0, 5}),
		op(2, at+2, at+3, [4]uint64{sim.FileRead | ino, 0, 4096}, [4]uint64{0, 4096, sees, 4096}),
	}
	clk := func(off int64) clock {
		var c clock
		for s := int64(1); s < 20; s++ {
			c.samples = append(c.samples, sample{s*1e9 - 4e6, s*1e9 + off*1000, s*1e9 + 4e6})
		}
		return c
	}
	return []host{{"w", append(write(5_000_000, 1, 9), write(6_000_000, 1, 17)...), clk(ahead)}, {"r", r, clk(behind)}}
}

func TestAStaleReadOnAnotherHostIsNamedOnceTheClocksTellTheOrder(t *testing.T) {
	for _, c := range []struct {
		opens  core.Tick
		sees   uint64
		broken bool
		held   int
	}{
		{6_100_000, 9, true, 1},   // the close came 100 ms before the open, clocks are known to 5 ms
		{6_100_000, 17, false, 1}, // it reads what that close covers
		{6_002_000, 9, false, 1},  // 2 ms: the clocks cannot tell
		{5_500_000, 9, false, 1},  // before the second write
		{6_002_000, 17, false, 0}, // what it reads may have been closed after it opened
	} {
		rep, err := check(histories(c.opens, c.sees))
		if err != nil {
			t.Fatal(err)
		}
		if (rep.Break != "") != c.broken {
			t.Errorf("open at %d seeing writer %d: broken %q, want %v", c.opens, c.sees, rep.Break, c.broken)
		}
		if held := rep.Held["r"]; held != c.held {
			t.Errorf("open at %d seeing writer %d: %d reads held to the other host's close", c.opens, c.sees, held)
		}
		if c.broken && !strings.Contains(rep.Break, "a read on r") {
			t.Errorf("the break does not name the host: %s", rep.Break)
		}
	}
}

// A host whose clock was never asked: every order is open, so its reads prove nothing, and the report says so.
func TestAHostWithoutClockSamplesIsHeldToNothing(t *testing.T) {
	for _, h := range []int{0, 1} {
		hs := histories(9_000_000, 17)
		hs[h].clock.samples = nil
		if rep, err := check(hs); err != nil || rep.Held["r"] != 0 {
			t.Errorf("host %d has no clock: %v, %v", h, rep, err)
		}
	}
}

// What a mount could do wrong between b's completed write and a's next look.
func TestPlantedFaultsAreNamed(t *testing.T) {
	type step = func(a, b *workload, path string) error
	var old []byte
	writes := func(_, b *workload, p string) error { return b.write(p) }
	reads := func(a, _ *workload, p string) error { return a.read(p) }
	remove := func(_, _ *workload, p string) error { return os.Remove(p) }
	cut := func(size int64) step { return func(_, _ *workload, p string) error { return os.Truncate(p, size) } }
	for name, c := range map[string]struct {
		steps  []step
		broken bool
	}{
		"nothing wrong":        {[]step{reads, writes, reads, writes, reads}, false},
		"cut short":            {[]step{writes, cut(4096 - 8), reads}, true},
		"emptied":              {[]step{writes, cut(0), reads}, true},
		"gone, then read":      {[]step{writes, remove, reads}, true},
		"gone, then made anew": {[]step{writes, remove, func(a, _ *workload, p string) error { return a.write(p) }, reads}, true},
		"an older version": {[]step{writes, func(_, _ *workload, p string) (err error) { old, err = os.ReadFile(p); return err }, writes,
			func(_, _ *workload, p string) error { return os.WriteFile(p, old, 0o644) }, reads}, true},
	} {
		dir := t.TempDir()
		lines := fmt.Sprintf("# %d %d\n", raw(), time.Now().UnixNano())
		var ws []*workload
		for n := uint32(1); n <= 2; n++ {
			f, err := os.Create(filepath.Join(dir, fmt.Sprint(n)))
			if err != nil {
				t.Fatal(err)
			}
			ws = append(ws, &workload{size: 64 << 10, client: n, rec: &recorder{f: f, client: n}, rng: rand.New(rand.NewPCG(1, uint64(n))), buf: make([]byte, 64<<10)})
		}
		for _, s := range append([]step{func(_, _ *workload, _ string) error { return nil }}, c.steps...) {
			if err := s(ws[0], ws[1], filepath.Join(dir, "f0")); err != nil {
				t.Fatal(name, err)
			}
			time.Sleep(10 * time.Millisecond)
			r := raw()
			lines += fmt.Sprintf("%d %d %d\n", r, r, r)
		}
		clk := filepath.Join(dir, "clock")
		if err := os.WriteFile(clk, []byte(lines), 0o644); err != nil {
			t.Fatal(err)
		}
		var hosts []host
		for _, n := range []string{"1", "2"} {
			h, err := readHost(n, filepath.Join(dir, n), clk)
			if err != nil {
				t.Fatal(err)
			}
			hosts = append(hosts, h)
		}
		if rep, err := check(hosts); err != nil || (rep.Break != "") != c.broken {
			t.Errorf("%s: want broken %v, got %v, %v", name, c.broken, rep, err)
		}
	}
}

// A host asleep for an hour between two samples stops its clock: a stamp from before the sleep and
// one from after it must each still span the controller's true time.
func TestASpanHoldsTheTrueTimeAcrossASleep(t *testing.T) {
	const hour = int64(3600e9)
	c := clock{samples: []sample{{10e9, 5e9, 10e9 + 2e6}, {20e9 + hour, 15e9, 20e9 + hour + 2e6}}}
	for _, s := range []struct{ host, truth int64 }{{7e9, 12e9 + 1e6}, {14e9, 19e9 + hour + 1e6}} {
		if from, to := c.span(s.host); from > s.truth || to < s.truth {
			t.Errorf("host %d spans %d to %d, true time %d", s.host, from, to, s.truth)
		}
	}
}

func TestAClockThatWentBackIsRefused(t *testing.T) {
	if _, err := parseClock("# 1 1\n1 50 2\n3 40 4\n"); err == nil {
		t.Fatal("a restarted host's clock was taken")
	}
	if c, err := parseClock("# 1 1\n1 50 2\n3 6"); err != nil || len(c.samples) != 1 {
		t.Fatalf("a line cut short: %v, %v", c, err)
	}
}
