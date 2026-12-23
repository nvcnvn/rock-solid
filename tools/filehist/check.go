package main

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// maxDrift bounds how fast two hosts' CLOCK_MONOTONIC_RAW part, in parts per million: crystals keep within 100.
const maxDrift = 500

// enoent is a reader's open of a file no host has made yet.
const enoent = 2

type sample struct{ ask, host, answer int64 }

// clock maps one host's stamps onto the controller's clock.
type clock struct {
	raw, unix int64
	samples   []sample
}

type host struct {
	name  string
	ops   []sim.Op
	clock clock
}

func parseClock(s string) (clock, error) {
	var c clock
	head, rest, _ := strings.Cut(s, "\n")
	if _, err := fmt.Sscanf(head, "# %d %d", &c.raw, &c.unix); err != nil {
		return c, fmt.Errorf("its first line is no \"# <controller ns> <Unix ns>\": %w", err)
	}
	for l := range strings.Lines(rest) {
		var s sample
		if !strings.HasSuffix(l, "\n") {
			break
		}
		if _, err := fmt.Sscan(l, &s.ask, &s.host, &s.answer); err != nil {
			return c, fmt.Errorf("line %q: %w", l, err)
		}
		if n := len(c.samples); n > 0 && s.host < c.samples[n-1].host {
			return c, fmt.Errorf("the host's clock went back at %q: it restarted", strings.TrimSpace(l))
		}
		c.samples = append(c.samples, s)
	}
	return c, nil
}

// span bounds the controller's time when the host's clock read t. The bound from a sample before t
// and the one from a sample after it each hold also when the host slept in between, as its clock
// stops then and the controller's does not. The nearest near samples are tried, one round trip
// among which may be short. Without a sample on a side the bound there is open.
func (c clock) span(t int64) (from, to int64) {
	const near = 30
	i, _ := slices.BinarySearchFunc(c.samples, t, func(s sample, t int64) int { return cmp.Compare(s.host, t) })
	from, to = 0, 1<<62
	for _, s := range c.samples[max(0, i-near):i] {
		from = max(from, s.ask+shrunk(t-s.host))
	}
	for _, s := range c.samples[i:min(len(c.samples), i+near)] {
		to = min(to, s.answer-shrunk(s.host-t))
	}
	return from, to
}

func shrunk(d int64) int64 { return d - d/1e6*maxDrift - maxDrift }

type stall struct {
	Host    string  `json:"host"`
	Op      string  `json:"op"`
	At      float64 `json:"at"`
	Seconds float64 `json:"seconds"`
	Ended   bool    `json:"ended"`
}

type report struct {
	Ops        int            `json:"ops"`
	PerHost    map[string]int `json:"per_host"`
	Reads      int            `json:"reads"`
	CrossReads int            `json:"cross_reads"`
	Closes     int            `json:"closes"`
	Failed     int            `json:"failed"`
	Unended    int            `json:"unended"`
	WidenedMS  float64        `json:"widened_ms"`
	Stalls     []stall        `json:"stalls"`
	// Held counts, per host, the reads whose bytes another host closed at a time the clocks put before the
	// open: an older version there would have been a break. The other reads prove nothing about the mounts.
	Held  map[string]int `json:"held"`
	Break string         `json:"break"`
}

func (r report) String() string {
	s := fmt.Sprintf("%d operations, %d reads (%d of another host's bytes, held to its close per host: %v), %d closes, %d failed, %d never ended, stamps widened by %.1f ms at the median",
		r.Ops, r.Reads, r.CrossReads, r.Held, r.Closes, r.Failed, r.Unended, r.WidenedMS)
	for _, st := range r.Stalls {
		s += fmt.Sprintf("\nstall %.1f s: %s on %s at %s", st.Seconds, st.Op, st.Host, time.Unix(int64(st.At), 0).UTC().Format(time.DateTime))
	}
	if r.Break != "" {
		return s + "\nBROKEN: " + r.Break
	}
	return s
}

var names = map[uint64]string{sim.FileOpen: "open", sim.FileRead: "read", sim.FileWrite: "write", sim.FileFsync: "fsync", sim.FileClose: "close", sim.FileLock: "lock"}

// check joins the hosts' histories on the controller's clock, each operation widened to every time its
// stamps may stand for, so an order the clocks cannot tell apart is never called a break.
func check(hosts []host) (report, error) {
	rep := report{PerHost: map[string]int{}, Held: map[string]int{}}
	var ops []sim.Op
	var from []string
	var widened []int64
	clients := map[uint32]string{}
	var stalls []stall
	for _, h := range hosts {
		rep.PerHost[h.name] = len(h.ops)
		at := func(us core.Tick) float64 {
			t, _ := h.clock.span(int64(us) * 1000)
			return float64(h.clock.unix+t-h.clock.raw) / 1e9
		}
		last := core.Tick(0)
		for _, op := range h.ops {
			last = max(last, op.Invoke, op.Complete)
		}
		for _, op := range h.ops {
			if was, ok := clients[op.Client]; ok && was != h.name {
				return rep, fmt.Errorf("client %d records on both %s and %s", op.Client, was, h.name)
			}
			clients[op.Client] = h.name
			end := op.Complete
			if !op.Done {
				end = last
				rep.Unended++
			}
			stalls = append(stalls, stall{h.name, names[op.Input[0]&0xff], float64(op.Invoke), float64(end-op.Invoke) / 1e6, op.Done})
			if len(stalls) >= 4096 {
				stalls = longest(stalls)
			}
			lo, hi := h.clock.span(int64(op.Invoke) * 1000)
			widened = append(widened, hi-lo)
			op.Invoke = core.Tick(lo / 1000)
			if op.Done {
				_, hi = h.clock.span(int64(op.Complete) * 1000)
				op.Complete = core.Tick(hi/1000 + 1)
				if op.Output[0] != 0 && (op.Input[0]&0xff != sim.FileOpen || op.Output[0] != enoent) {
					rep.Failed++
				}
			}
			ops, from = append(ops, op), append(from, h.name)
		}
		for i := range stalls {
			if stalls[i].Host == h.name {
				stalls[i].At = at(core.Tick(stalls[i].At))
			}
		}
		stalls = longest(stalls)
	}
	rep.Ops, rep.Stalls = len(ops), stalls
	if len(widened) > 0 {
		slices.Sort(widened)
		rep.WidenedMS = float64(widened[len(widened)/2]) / 1e6
	}
	opened, wrote, closed := map[uint32]core.Tick{}, map[uint32]uint64{}, map[[2]uint64]core.Tick{}
	type cross struct {
		host  string
		bytes [2]uint64
		open  core.Tick
	}
	var crossed []cross
	for i, op := range ops {
		if !op.Done || op.Output[0] != 0 {
			continue
		}
		ino := op.Input[0] >> 8
		switch op.Input[0] & 0xff {
		case sim.FileOpen:
			opened[op.Client], wrote[op.Client] = op.Invoke, 0
		case sim.FileWrite:
			wrote[op.Client] = op.Input[3] >> 32
		case sim.FileClose:
			rep.Closes++
			closed[[2]uint64{ino, wrote[op.Client]}] = op.Complete
		case sim.FileRead:
			rep.Reads++
			if w := uint32(op.Output[2] & maxClient); op.Output[1] > 0 && op.Output[2] != ^uint64(0) && w != 0 && clients[w] != from[i] {
				rep.CrossReads++
				crossed = append(crossed, cross{from[i], [2]uint64{ino, op.Output[2]}, opened[op.Client]})
			}
		}
	}
	for _, c := range crossed {
		if at, ok := closed[c.bytes]; ok && at < c.open {
			rep.Held[c.host]++
		}
	}
	if b, broken := sim.CloseToOpen(ops, nil); broken {
		r := ops[b.Read]
		rep.Break = fmt.Sprintf("a read on %s of file %#x, %d bytes at %d, returned %d bytes, oldest writer ID %d, first zero word at %d",
			from[b.Read], r.Input[0]>>8, r.Input[2], r.Input[1], r.Output[1], r.Output[2], r.Output[3])
		if b.Close >= 0 {
			rep.Break += fmt.Sprintf("; writer ID %d closed it on %s %.3f s before the read ended, with bytes to %d", b.ID, from[b.Close],
				float64(int64(r.Complete)-int64(ops[b.Close].Complete))/1e6, b.End)
		}
	} else {
		rep.Break = lostName(ops, from)
	}
	return rep, nil
}

// lostName says which name was lost or leads to another file, which sim.CloseToOpen cannot see, as it knows
// a file by its inode: run makes each file once and removes none, so a name has one inode ever, and an open
// after a close of its file finds it.
func lostName(ops []sim.Op, from []string) string {
	first, closed := map[uint64]int{}, map[uint64]core.Tick{}
	for i, op := range ops {
		if !op.Done || op.Output[0] != 0 {
			continue
		}
		switch op.Input[0] & 0xff {
		case sim.FileOpen:
			name := op.Input[2]
			if was, ok := first[name]; !ok {
				first[name] = i
			} else if ops[was].Output[1] != op.Output[1] {
				return fmt.Sprintf("one name opened as file %#x on %s and as file %#x on %s: it was lost and made again", ops[was].Output[1], from[was], op.Output[1], from[i])
			}
		case sim.FileClose:
			ino := op.Input[0] >> 8
			if at, ok := closed[ino]; !ok || op.Complete < at {
				closed[ino] = op.Complete
			}
		}
	}
	for i, op := range ops {
		if op.Input[0]&0xff != sim.FileOpen || !op.Done || op.Output[0] != enoent {
			continue
		}
		if was, ok := first[op.Input[2]]; ok {
			if at, ok := closed[ops[was].Output[1]]; ok && at < op.Invoke {
				return fmt.Sprintf("an open on %s found no file %#x, %.3f s after its first close", from[i], ops[was].Output[1], float64(op.Invoke-at)/1e6)
			}
		}
	}
	return ""
}

func longest(s []stall) []stall {
	slices.SortStableFunc(s, func(a, b stall) int { return cmp.Compare(b.Seconds, a.Seconds) })
	return s[:min(len(s), 5)]
}
