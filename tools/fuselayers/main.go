// Command fuselayers splits the FUSE requests of a queue-depth-1 run into the layers each crossed,
// from the kernel's fuse_request_send and fuse_request_end events, recorded by a tracefs instance on
// the boot clock, and the trace rings (GET /rings) of the node serving the mount, on its loop 0, and
// of the storage node it sends to, whose ticks are microseconds of the same clock (scripts/fuse-bench.sh).
//
//	fuselayers -kernel trace.txt -client rings.txt -node 3 -store rings.txt
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/frontend/fuse"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// request is one FUSE request as the kernel saw it, its times in microseconds of the boot clock.
type request struct {
	op        string
	send, end float64
}

// layers is the time a request spent in each layer, in microseconds.
type layers [numLayers]float64

const (
	inQueue = iota
	inOut
	inStore
	inDisk
	inBack
	inMount
	inReply
	numLayers
)

var layerNames = [numLayers]string{"kernel to daemon", "daemon to store", "store's loop", "disk", "store to daemon", "daemon between", "daemon to kernel"}

func main() {
	kernel := flag.String("kernel", "", "the tracefs instance's trace, with the fuse events on the boot clock")
	client := flag.String("client", "", "the rings of the node serving the mount")
	node := flag.Uint("node", 0, "the node serving the mount")
	store := flag.String("store", "", "the rings of the storage node it sends to")
	op := flag.String("op", "", "the opcode one operation is counted by, as FUSE_CREATE; empty for the most frequent, READ or WRITE first")
	flag.Parse()
	if err := run(os.Stdout, *kernel, *client, *store, uint32(*node), *op); err != nil {
		fmt.Fprintln(os.Stderr, "fuselayers:", err)
		os.Exit(1)
	}
}

func run(w io.Writer, kernel, client, store string, node uint32, op string) error {
	reqs, err := readKernel(kernel)
	if err != nil {
		return err
	}
	c, err := readRings(client)
	if err != nil {
		return err
	}
	s, err := readRings(store)
	if err != nil {
		return err
	}
	report(w, split(reqs, c[0], s, trace.Peer(core.NodeID{Node: node})), len(reqs), op)
	return nil
}

// readKernel reads the requests whose send and end the trace holds both of, in the order sent.
func readKernel(path string) ([]request, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	sent := map[[2]uint64]request{}
	var done []request
	for line := range bytes.Lines(b) {
		f := strings.Fields(string(line))
		i := slices.IndexFunc(f, func(s string) bool { return strings.HasPrefix(s, "fuse_request_") })
		if i < 1 || len(f) < i+5 {
			continue
		}
		at, err1 := strconv.ParseFloat(strings.TrimSuffix(f[i-1], ":"), 64)
		conn, err2 := strconv.ParseUint(f[i+2], 10, 64)
		uniq, err3 := strconv.ParseUint(f[i+4], 10, 64)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, fmt.Errorf("%s: %q: %w", path, line, err)
		}
		key := [2]uint64{conn, uniq}
		switch f[i] {
		case "fuse_request_send:":
			op := ""
			if len(f) > i+7 {
				op = strings.Trim(f[i+7], "()")
			}
			sent[key] = request{op: op, send: at * 1e6}
		case "fuse_request_end:":
			if r, ok := sent[key]; ok {
				r.end = at * 1e6
				done = append(done, r)
				delete(sent, key)
			}
		}
	}
	slices.SortFunc(done, func(a, b request) int { return cmp.Compare(a.send, b.send) })
	return done, nil
}

// readRings reads a GET /rings dump into each loop's records, oldest first.
func readRings(path string) (map[uint16][]trace.Record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	loops := map[uint16][]trace.Record{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		r, err := trace.Parse(sc.Bytes())
		if err != nil {
			continue // a Gap or Clock line, or one of a name this build does not know
		}
		loops[r.Loop] = append(loops[r.Loop], r)
	}
	return loops, sc.Err()
}

// split places each request on the rings: the mount's loop reads it in the first pass the device
// woke after the send. Each message it then sends to the store node before the request ends is a
// trip: the store's loop takes it in its next pass and answers it, the mount's loop takes the
// answer, and the time until its next send or the reply is the mount's own. A request the mount
// answered itself has only its queue and reply. Requests before either ring's oldest record, and
// the last, whose gap to the next is unknown, are left out. A message the mount sent another
// request's way in the meantime, as a lease renewal, would count as a trip.
func split(reqs []request, client []trace.Record, store map[uint16][]trace.Record, self uint64) (out []timed) {
	if len(client) == 0 {
		return nil
	}
next:
	for i, r := range reqs {
		if r.send < float64(client[0].Tick) || i+1 == len(reqs) {
			continue
		}
		t := timed{request: r, gap: reqs[i+1].send - r.end}
		ready := first(client, r.send, func(c *trace.Record) bool {
			return c.Name == trace.EvTimer && core.TimerID(c.Fields[0]) == fuse.ReadyTimer
		})
		if ready < 0 || float64(client[ready].Tick) > r.end {
			continue
		}
		t.l[inQueue] = float64(client[ready].Tick) - r.send
		held, at := float64(client[ready].Tick), ready
		for {
			send := first(client[at:], held, func(c *trace.Record) bool { return c.Name == trace.ActNetSend })
			if send < 0 || float64(client[at+send].Tick) > r.end {
				break
			}
			at += send
			st := float64(client[at].Tick)
			peer := trace.PeerID(client[at].Fields[0])
			s := store[uint16(peer.Loop)]
			if len(s) == 0 || st < float64(s[0].Tick) {
				continue next
			}
			recv := first(s, st, func(x *trace.Record) bool { return x.Name == trace.EvNetRecv && x.Fields[0] == self })
			if recv < 0 {
				continue next
			}
			bt := float64(s[recv].Tick)
			answer := first(s[recv:], bt, func(x *trace.Record) bool { return x.Name == trace.ActNetSend && x.Fields[0] == self })
			if answer < 0 {
				continue next
			}
			dt := float64(s[recv+answer].Tick)
			var disk float64
			if sub := first(s[recv:recv+answer+1], bt, isDiskAction); sub >= 0 {
				last := -1
				for j := recv + sub; j <= recv+answer; j++ {
					if s[j].Name == trace.EvDiskDone {
						last = j
					}
				}
				if last >= 0 {
					disk = float64(s[last].Tick - s[recv+sub].Tick)
				}
			}
			back := first(client[at:], dt, func(c *trace.Record) bool { return c.Name == trace.EvNetRecv && c.Fields[0] == trace.Peer(peer) })
			if back < 0 || float64(client[at+back].Tick) > r.end+1 {
				continue next
			}
			at += back
			ft := float64(client[at].Tick)
			t.l[inMount] += st - held
			t.l[inOut] += bt - st
			t.l[inStore] += dt - bt - disk
			t.l[inDisk] += disk
			t.l[inBack] += ft - dt
			t.trips++
			held = ft
		}
		t.l[inReply] = r.end - held
		out = append(out, t)
	}
	return out
}

func isDiskAction(r *trace.Record) bool {
	switch r.Name {
	case trace.ActDiskRead, trace.ActDiskWrite, trace.ActDiskFsync:
		return true
	}
	return false
}

// first is the index of the first record at tick floor(at) or later that ok accepts, -1 if none.
func first(rs []trace.Record, at float64, ok func(*trace.Record) bool) int {
	from, _ := slices.BinarySearchFunc(rs, core.Tick(at), func(r trace.Record, t core.Tick) int { return int(r.Tick) - int(t) })
	for i := from; i < len(rs); i++ {
		if ok(&rs[i]) {
			return i
		}
	}
	return -1
}

// timed is a request placed on the rings.
type timed struct {
	request
	l     layers
	trips int
	// gap is the time from its end to the next request's send.
	gap float64
}

// report prints each opcode's mean layers, then one operation, counted by op's requests or, for
// op empty, by READs or WRITEs if the run has them, over the run's steady part from the first such request to the last: every request it took
// and the time between requests, the application's and its system calls'. It first says how many of
// the trace's total requests it placed, since an unplaced request's time is missing from the shares.
func report(w io.Writer, ts []timed, total int, op string) {
	fmt.Fprintf(w, "placed %d of %d requests on the rings\n", len(ts), total)
	if len(ts) == 0 {
		return
	}
	n := map[string]int{}
	var ops []string
	for _, t := range ts {
		if n[t.op] == 0 {
			ops = append(ops, t.op)
		}
		n[t.op]++
	}
	slices.SortStableFunc(ops, func(a, b string) int { return n[b] - n[a] })
	fmt.Fprintf(w, "%-14s %6s %6s", "request", "n", "trips")
	for _, name := range layerNames {
		fmt.Fprintf(w, " %16s", name)
	}
	fmt.Fprintf(w, " %8s\n", "total")
	for _, op := range ops {
		var l layers
		var total float64
		trips := 0
		for _, t := range ts {
			if t.op == op {
				l.add(&t.l)
				total += t.end - t.send
				trips += t.trips
			}
		}
		fmt.Fprintf(w, "%-14s %6d %6.2f", op, n[op], float64(trips)/float64(n[op]))
		for j := range numLayers {
			fmt.Fprintf(w, " %16.1f", l[j]/float64(n[op]))
		}
		fmt.Fprintf(w, " %8.1f\n", total/float64(n[op]))
	}

	if !slices.Contains(ops, op) {
		op = ops[0]
		if i := slices.IndexFunc(ops, func(o string) bool { return o == "FUSE_READ" || o == "FUSE_WRITE" }); i >= 0 {
			op = ops[i]
		}
	}
	from := slices.IndexFunc(ts, func(t timed) bool { return t.op == op })
	to := len(ts) - 1
	for ts[to].op != op {
		to--
	}
	steady := ts[from:to]
	if len(steady) == 0 {
		return
	}
	var all layers
	var between, period float64
	count := 0
	for _, t := range steady {
		all.add(&t.l)
		between += t.gap
		period += t.end - t.send + t.gap
		if t.op == op {
			count++
		}
	}
	per := float64(count)
	period /= per
	fmt.Fprintf(w, "\none %s, %.1f µs from one to the next, over %d of them (%d requests):\n", op, period, count, len(steady))
	share := func(name string, v float64) {
		fmt.Fprintf(w, "  %-58s %8.1f µs %5.1f%%\n", name, v/per, 100*v/per/period)
	}
	share("application and its system calls, between requests", between)
	share("kernel FUSE round trip (send to device read, reply to end)", all[inQueue]+all[inReply])
	share("daemon's loop between trips to the store", all[inMount])
	share("daemon's and store's loops and network, out and back", all[inOut]+all[inBack])
	share("store's loop", all[inStore])
	share("disk (submit to last completion)", all[inDisk])
}

func (l *layers) add(o *layers) {
	for j := range numLayers {
		l[j] += o[j]
	}
}
