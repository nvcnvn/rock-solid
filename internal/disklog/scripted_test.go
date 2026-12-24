package disklog_test

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/datadriven"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/disklog/disklogtest"
)

// caseTB fails a check the harness makes during a scripted case with the case's testdata line
// and the command running, as the case's own checks do, unless the case expects the command to
// fail: then it records the failure and stops the case.
type caseTB struct {
	testing.TB
	d    *datadriven.TestData
	line *string
	fail *expectedFailure
}

// expectedFailure is the command a case's closing fails line expects a harness check to fail,
// and the failure, once it happens.
type expectedFailure struct {
	command string
	running bool
	msg     string
}

// caseStopped is the panic that stops a case at its expected failure.
type caseStopped struct{}

func (c caseTB) Fatalf(format string, args ...any) {
	c.TB.Helper()
	c.failed(fmt.Sprintf(format, args...))
}

func (c caseTB) Fatal(args ...any) {
	c.TB.Helper()
	c.failed(fmt.Sprint(args...))
}

func (c caseTB) failed(msg string) {
	c.TB.Helper()
	if c.fail.running {
		c.fail.running, c.fail.msg = false, msg
		panic(caseStopped{})
	}
	c.d.Fatalf(c.TB, "%q: %s", *c.line, msg)
}

// scriptedRecovery runs one case of testdata/recovery on a freshly formatted 1 GiB disk and
// returns what its commands print.
func scriptedRecovery(t testing.TB, d *datadriven.TestData) string {
	cfg := testConfig(0)
	var plant func(*disklog.Recovery)
	swap := false
	for _, a := range d.CmdArgs {
		switch {
		case a.Key == "depth" && len(a.Vals) == 1:
			n, err := strconv.Atoi(a.Vals[0])
			if err != nil {
				d.Fatalf(t, "depth: %v", err)
			}
			cfg.CommitDepth = n
		case a.Key == "plant" && len(a.Vals) == 1 && a.Vals[0] == "stop-early":
			plant = disklog.StopEarly
		case a.Key == "plant" && len(a.Vals) == 1 && a.Vals[0] == "past-gaps":
			plant = disklog.ReplayPastGaps
		case a.Key == "plant" && len(a.Vals) == 1 && a.Vals[0] == "swap-tickets":
			swap = true
		default:
			d.Fatalf(t, "unknown argument %q", a.String())
		}
	}
	lines := strings.Split(strings.TrimSpace(d.Input), "\n")
	fail := &expectedFailure{}
	want, expectFail := strings.CutPrefix(lines[len(lines)-1], "fails ")
	if expectFail {
		lines = lines[:len(lines)-1]
		if len(lines) == 0 || strings.TrimSpace(want) == "" {
			d.Fatalf(t, "fails <text> follows the command expected to fail")
		}
		fail.command = lines[len(lines)-1]
	}
	line := "format"
	h := formatted(caseTB{TB: t, d: d, line: &line, fail: fail}, gib, cfg)
	h.plant = plant
	if swap {
		disklog.SwapTickets(h.log)
	}
	h.watch(model{})
	var b strings.Builder
	func() {
		defer func() {
			fail.running = false
			if r := recover(); r != nil && r != (caseStopped{}) {
				panic(r)
			}
		}()
		runCommands(t, d, h, lines, &line, fail, &b)
	}()
	if expectFail {
		switch {
		case fail.msg == "":
			d.Fatalf(t, "%q: no harness check failed, the case expects %q", fail.command, "fails "+want)
		case !containsInOrder(fail.msg, strings.Split(want, " ... ")):
			d.Fatalf(t, "%q: failed with %q, the case expects it to contain %q", fail.command, fail.msg, want)
		}
		// The case stopped inside a harness call, so the tickets it left unanswered say nothing.
		h.tickets.log = nil
		fmt.Fprintf(&b, "%s: fails: %s\n", fail.command, fail.msg)
	}
	return b.String()
}

// containsInOrder reports whether s holds each part, each after the one before.
func containsInOrder(s string, parts []string) bool {
	for _, p := range parts {
		i := strings.Index(s, p)
		if i < 0 {
			return false
		}
		s = s[i+len(p):]
	}
	return true
}

// runCommands runs a scripted case's commands on h, writing what they print to b; when fail names
// a command, the last one, a harness failure while it runs is recorded in fail rather than
// failing the test.
func runCommands(t testing.TB, d *datadriven.TestData, h *harness, lines []string, linep *string, fail *expectedFailure, b *strings.Builder) {
	var last *recovered
	for i, line := range lines {
		*linep = line
		fail.running = fail.command != "" && i == len(lines)-1
		f := strings.Fields(line)
		nums := func(from, n int) []uint64 {
			if n >= 0 && len(f) != from+n {
				d.Fatalf(t, "%q: %s takes %d arguments", line, f[0], from-1+n)
			}
			var out []uint64
			for _, s := range f[from:] {
				v, err := strconv.ParseUint(s, 0, 64)
				if err != nil {
					d.Fatalf(t, "%q: %v", line, err)
				}
				out = append(out, v)
			}
			return out
		}
		stream := func() disklog.Stream {
			if len(f) < 2 {
				d.Fatalf(t, "%q: %s needs a stream", line, f[0])
			}
			switch f[1] {
			case "hot":
				return disklog.Hot
			case "cold":
				return disklog.Cold
			}
			d.Fatalf(t, "%q: unknown stream %q", line, f[1])
			return 0
		}
		switch f[0] {
		case "write", "submit":
			s := stream()
			v := nums(2, 4)
			h.trace = nil
			h.submit(s, h.chunkWrite(uint32(v[0]), uint16(v[1]), uint16(v[2]), v[3]))
			if f[0] == "write" {
				h.run()
			} else {
				fmt.Fprintf(b, "%s: %s\n", line, strings.Join(h.trace, ", "))
			}
			h.trace = nil
		case "exec":
			if len(f) != 2 {
				d.Fatalf(t, "%q: exec takes an action's IO", line)
			}
			io, err := strconv.ParseUint(strings.TrimPrefix(f[1], "io"), 10, 64)
			i := slices.IndexFunc(h.pending, func(p pendingIO) bool { return uint64(p.act.IO) == io })
			if err != nil || i < 0 {
				d.Fatalf(t, "%q: no pending action %s", line, f[1])
			}
			h.step(i)
			h.trace = nil
		case "crash":
			lbas := nums(1, -1)
			h.disk.Crash(func(_ int, lba core.LBA) bool { return slices.Contains(lbas, uint64(lba)) })
		case "xor":
			v := nums(1, 2)
			xorBlock(h, core.LBA(v[0]), byte(v[1]))
		case "flip":
			v := nums(1, 3)
			disklogtest.RotHeader(h.disk, core.LBA(v[0]), int(v[1]), byte(v[2]))
		case "zeros":
			v := nums(1, 1)
			fmt.Fprintf(b, "%s: %v\n", line, isZeroBlock(h.read(core.LBA(v[0]), 1)))
		case "recover":
			mode := disklog.ModeOpen
			switch {
			case len(f) == 2 && f[1] == "open":
			case len(f) == 2 && f[1] == "rebuild":
				mode = disklog.ModeRebuild
			default:
				d.Fatalf(t, "%q: recover open or rebuild", line)
			}
			last = h.recover(mode)
			fmt.Fprintf(b, "%s: %s\n", line, recoveryResult(last))
		case "index":
			rejected := len(f) == 2 && f[1] == "rejected"
			if len(f) != 1 && !rejected || last == nil || last.err != nil {
				d.Fatalf(t, "%q: index [rejected] follows a successful recover", line)
			}
			switch err := oracleCheck(last); {
			case err != nil && !rejected:
				d.Fatalf(t, "%q: the crash oracle rejects the index: %v", line, err)
			case err == nil && rejected:
				d.Fatalf(t, "%q: the crash oracle accepts an index the case expects it to reject", line)
			}
			b.WriteString(indexResult(h, last))
		default:
			d.Fatalf(t, "unknown command %q", line)
		}
	}
}

// recoveryResult prints a recovery's LSNs, as a range when they are contiguous, its error, and the
// headers it erased and segments it quarantined.
func recoveryResult(res *recovered) string {
	var ce *disklog.CorruptError
	switch {
	case errors.As(res.err, &ce):
		return fmt.Sprintf("Corrupt(LSN %d)", ce.LSN)
	case res.err != nil:
		return res.err.Error()
	}
	lsns := res.lsns()
	var out string
	switch {
	case len(lsns) == 0:
		out = "no records"
	case slices.Equal(lsns, lsnRange(lsns[0], lsns[len(lsns)-1])):
		out = fmt.Sprintf("LSNs %d-%d", lsns[0], lsns[len(lsns)-1])
	default:
		out = fmt.Sprintf("LSNs %v", lsns)
	}
	out += fmt.Sprintf(", durable %d", res.durable)
	if res.erased > 0 {
		out += fmt.Sprintf(", headers erased: %d", res.erased)
	}
	if len(res.quarantined) > 0 {
		out += fmt.Sprintf(", segments %v quarantined", res.quarantined)
	}
	return out
}

// indexResult prints a recovered index as extents, each a run of blocks of one chunk version and
// pool at consecutive LBAs, whether every block reads back the data its version wrote, and whether
// the index is what the crash oracle expects at the recovered LSN.
func indexResult(h *harness, res *recovered) string {
	m := res.index
	var lines []string
	status := ""
	keys := m.keys()
	for i := 0; i < len(keys); {
		k, v := keys[i], m[keys[i]]
		n := 1
		for ; i+n < len(keys); n++ {
			nk, nv := keys[i+n], m[keys[i+n]]
			if nk.chunk != k.chunk || nk.block != k.block+uint16(n) || nv.version != v.version || nv.pool != v.pool || nv.lba != v.lba+core.LBA(n) {
				break
			}
		}
		for j := range n {
			kj, vj := keys[i+j], m[keys[i+j]]
			if status == "" && !bytes.Equal(h.read(vj.lba, 1), blockData(kj.chunk, vj.version, kj.block)) {
				status = fmt.Sprintf("chunk %d block %d does not read back", kj.chunk.Index, kj.block)
			}
		}
		blocks, lbas := fmt.Sprintf("block %d", k.block), fmt.Sprintf("%d", v.lba)
		if n > 1 {
			blocks = fmt.Sprintf("blocks %d-%d", k.block, k.block+uint16(n-1))
			lbas = fmt.Sprintf("%d-%d", v.lba, v.lba+core.LBA(n-1))
		}
		lines = append(lines, fmt.Sprintf("  chunk %d %s v%d pool %d at %s\n", k.chunk.Index, blocks, v.version, v.pool, lbas))
		i += n
	}
	if status == "" {
		status = "every block reads back"
	}
	oracle := fmt.Sprintf("as the oracle expects at LSN %d", res.durable)
	if err := oracleCheck(res); err != nil {
		oracle = "oracle: " + err.Error()
	}
	return fmt.Sprintf("index: %d blocks, %s, %s\n", len(keys), status, oracle) + strings.Join(lines, "")
}

// Recovery from disk images that testdata/recovery's commands build: write (submit and complete),
// submit (only queue, printing the actions), exec ioN, crash landing the listed unflushed blocks,
// xor a block with a mask, flip bits of a byte, zeros, recover open or rebuild, and index
// [rejected], the last recovery's index read back and checked against the crash oracle.
func TestScriptedRecovery(t *testing.T) {
	t.Parallel()
	datadriven.RunTest(t, "testdata/recovery", func(t *testing.T, d *datadriven.TestData) string {
		if d.Cmd != "run" {
			d.Fatalf(t, "unknown command %q", d.Cmd)
		}
		return scriptedRecovery(t, d)
	})
}
