package main

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// ctlGroup is 257, whose ID begins with the bytes a chunkstore frame of kind 1 begins with.
const ctlGroup = 257

var ctlNode = core.NodeID{Node: 1}

const probeTimer core.TimerID = 1

// probe is a storage node's loop as far as the review needs: every 100 ms it sends the voter its
// report, a session fetch and a Txn adding 1 to a counter, each under a new token, and keeps the
// session tables and counts answered. While fill is above 0 it sends one more Txn at each count
// answered, taking one from fill.
type probe struct {
	t       *testing.T
	l       *loop.Loop
	token   uint64
	answers map[uint64]chunkstore.SessionTable
	counts  map[uint64]uint64
	top     uint64
	fill    int
	other   int
}

var probeTxn = meta.Txn{Ops: []meta.Op{meta.Update([]byte("probe"), 0, meta.Add, 1)}}

func (p *probe) OnEvent(ctx *core.Context, ev *core.Event, out []core.Action) []core.Action {
	switch ev.Kind {
	case core.EvTimer:
		p.token++
		r := core.Action{Kind: core.ActNetSend, Peer: ctlNode}
		f := core.Action{Kind: core.ActNetSend, Peer: ctlNode}
		if err := meta.EncodeNodeReport(ctx.Pool, ctlGroup, &meta.NodeReport{Node: 2}, &r.Msg); err != nil {
			p.t.Error(err)
		}
		if err := meta.EncodeSessionFetch(ctx.Pool, ctlGroup, p.token, &f.Msg); err != nil {
			p.t.Error(err)
		}
		out = append(out, r, f, p.txn(ctx), core.Action{Kind: core.ActSetTimer, Timer: probeTimer, At: ctx.Now + 100_000})
	case core.EvNetRecv:
		group, kind, token, ok := meta.Peek(&ev.Msg)
		var st chunkstore.SessionTable
		if ok && group == ctlGroup && kind == meta.KindSessions && meta.DecodeSessions(ctx.Pool, &ev.Msg, &st) == nil {
			p.answers[token] = st
			return out
		}
		var a meta.Answer
		if ok && group == ctlGroup && kind == meta.KindAnswer && meta.DecodeAnswer(ctx.Pool, &ev.Msg, &a) == nil {
			if a.Err == nil && len(a.Result.Updated) == 1 {
				p.counts[token] = a.Result.Updated[0]
				p.top = max(p.top, a.Result.Updated[0])
			}
			if p.fill > 0 {
				p.fill--
				p.token++
				out = append(out, p.txn(ctx))
			}
			return out
		}
		p.other++
		if ev.Msg.Buf != core.NoBuf {
			ctx.Pool.Free(ev.Msg.Buf)
		}
	}
	return out
}

// txn is the Txn adding 1 to the counter, under the probe's token.
func (p *probe) txn(ctx *core.Context) core.Action {
	c := core.Action{Kind: core.ActNetSend, Peer: ctlNode}
	if err := meta.EncodeTxn(ctx.Pool, ctlGroup, p.token, &probeTxn, &c.Msg); err != nil {
		p.t.Error(err)
	}
	return c
}

// reaches runs the probe until a Txn is answered with a count of at least n.
func (p *probe) reaches(n uint64, within time.Duration) bool {
	for end := time.Now().Add(within); time.Now().Before(end) && p.top < n; {
		p.l.Pass()
	}
	return p.top >= n
}

func newProbe(t *testing.T, port int) *probe {
	k, err := loop.NewEpoll("/nonexistent/vmclock0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.Close)
	pool, err := loop.NewPool(16<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	p := &probe{t: t, answers: map[uint64]chunkstore.SessionTable{}, counts: map[uint64]uint64{}}
	td := tcp.New(tcp.Config{Self: core.NodeID{Node: 2}, Seed: 2, Dial: func(core.NodeID) (int, error) {
		return tcp.DialTCP(netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(port)))
	}})
	p.l = loop.New(loop.Config{Node: 2, Pool: pool}, k, p, td)
	td.L = p.l
	p.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: probeTimer})
	return p
}

// answered runs the probe until a fetch and a Txn made from now on are answered, and returns the
// lowest and the highest count answered to the Txns made from now on.
func (p *probe) answered(within time.Duration) (lo, hi uint64, ok bool) {
	from := p.token
	for end := time.Now().Add(within); time.Now().Before(end); {
		p.l.Pass()
		fetched := false
		for tok := range p.answers {
			fetched = fetched || tok > from
		}
		lo, hi = 0, 0
		for tok, n := range p.counts {
			if tok > from && (lo == 0 || n < lo) {
				lo = n
			}
			if tok > from {
				hi = max(hi, n)
			}
		}
		if fetched && hi != 0 {
			return lo, hi, true
		}
	}
	return 0, 0, false
}

// TestCtlProcess is the ctl process the review starts and kills: the test binary run again with
// its flags in RS_CTL_ARGS.
func TestCtlProcess(t *testing.T) {
	args := os.Getenv("RS_CTL_ARGS")
	if args == "" {
		t.Skip("run by TestASingleVoterControlPlaneAnswersOverTCPAndSurvivesAKill as the ctl process")
	}
	cfg, err := parseCtl(strings.Fields(args))
	if err != nil {
		t.Fatal(err)
	}
	p, err := newCtl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Run(); err != nil {
		t.Fatal(err)
	}
}

// startCtl starts the ctl process with args, its output going to out, with no recorder files
// unless args name a -recorder.
func startCtl(t *testing.T, args string, out io.Writer) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCtlProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "RS_CTL_ARGS=-recorder= "+args)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd
}

// keepRecorder is the flags that give voter node, a process a test starts, a recorder of at most
// 4 MiB under dir, whose newest lines the test logs if it fails, and the recorder's directory.
func keepRecorder(t *testing.T, dir string, node uint32) (string, string) {
	rec := filepath.Join(dir, fmt.Sprintf("recorder-%d", node))
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("voter %d's recorder in %s, its newest lines:\n%s", node, rec, recorderTail(rec, 300))
		}
	})
	return fmt.Sprintf("-recorder %s -recorder-bytes %d", rec, 4<<20), rec
}

// recorderTail is the last n trace lines of the recorder files in dir.
func recorderTail(dir string, n int) string {
	files, _ := filepath.Glob(filepath.Join(dir, "*"+traceSuffix))
	var lines []string
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && len(b) > 0 {
			lines = append(lines, strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")...)
		}
	}
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// A voter process a test starts keeps a recorder of its own, which a failed test logs.
func TestAVoterProcessKeepsARecorder(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	base := freeBase(t, 2)
	flags, rec := keepRecorder(t, dir, 1)
	var out bytes.Buffer
	startCtl(t, fmt.Sprintf("-node 1 -voters 1=%s -group %d -disk %s -disk-bytes %d -max-replay-bytes %d -admin %s -format %s",
		local(base), ctlGroup, filepath.Join(dir, "ctl-disk"), 512<<20, 256<<10, local(base+1), flags), &out)
	if !within(30*time.Second, func() bool { return recorderTail(rec, 10) != "" }) {
		t.Fatalf("the voter's recorder holds no line; the process said:\n%s", out.String())
	}
}

// A voter formatting its disk file answers on its admin port with how far it got, which status
// shows, rather than refuse connections as a dead process does.
func TestAFormattingVoterSaysHowFarItGot(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ctl-disk")
	if err := os.WriteFile(path, make([]byte, 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	admin := local(freeBase(t, 1)).String()
	stop, err := serveFormat(ctlConfig{Node: 4, Disk: path, DiskBytes: 8 << 20, Admin: admin})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	c := collector{cluster: "test", nodes: admin, kubectl: "none", timeout: 3 * time.Second, config: t.TempDir()}
	want := "node-4 is formatting its disk file " + path + " before it serves: 1.0 MiB of 8.0 MiB written"
	if text := c.collect().Text(); !strings.Contains(text, want) {
		t.Fatalf("status says\n%s\nwant it to hold %q", text, want)
	}
}

// A voter process started with -format answers status as formatting while it writes its disk file,
// before its loop serves anything.
func TestAVoterProcessAnswersWhileItFormats(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	disk := filepath.Join(dir, "ctl-disk")
	t.Cleanup(func() { _ = os.Remove(disk) })
	base := freeBase(t, 2)
	admin := local(base + 1).String()
	var out bytes.Buffer
	startCtl(t, fmt.Sprintf("-node 1 -voters 1=%s -group %d -disk %s -disk-bytes %d -max-replay-bytes %d -admin %s -format",
		local(base), ctlGroup, disk, 2<<30, 256<<10, admin), &out)
	c := collector{cluster: "test", nodes: admin, kubectl: "none", timeout: time.Second, config: t.TempDir()}
	if !within(60*time.Second, func() bool { return strings.Contains(c.collect().Text(), "node-1 is formatting its disk file "+disk) }) {
		t.Fatalf("status never said the voter was formatting; the process said:\n%s", out.String())
	}
}

// A single-voter control plane of group 257, a process over TCP, elects itself, leases, commits a
// session table of its own and answers a node's fetch under its token, so a group-257 frame is
// never taken for a chunkstore one. 2000 Txns, one after another, write rounds of a block or more
// each, many times its max_replay_bytes of 256 KiB, which it could not answer past twice that
// without a checkpoint, so it checkpoints, compacts and reuses the segments it frees. Killed and started again on its disk file, it loads its
// manifest's runs, replays the log after them and answers again, its counter past every count it
// answered before, where a control plane started over would count from 1 again.
func TestASingleVoterControlPlaneAnswersOverTCPAndSurvivesAKill(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	disk := filepath.Join(dir, "ctl-disk")
	t.Cleanup(func() { _ = os.Remove(disk) })
	port := freeBase(t, 1)
	flags := fmt.Sprintf("-node 1 -voters 1=127.0.0.1:%d -group %d -disk %s -disk-bytes %d -max-replay-bytes %d", port, ctlGroup, disk, 512<<20, 256<<10)
	var out bytes.Buffer
	cmd := startCtl(t, flags+" -format", &out)
	pr := newProbe(t, port)
	_, first, ok := pr.answered(60 * time.Second)
	if !ok {
		t.Fatalf("no fetch answered; %d other messages; the process said:\n%s", pr.other, out.String())
	}
	pr.fill = 2000
	if !pr.reaches(first+2000, 60*time.Second) {
		t.Fatalf("the counter reached %d of %d; the process said:\n%s", pr.top, first+2000, out.String())
	}
	before := pr.top
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	out.Reset()
	startCtl(t, flags, &out)
	after, _, ok := pr.answered(60 * time.Second)
	if !ok {
		t.Fatalf("no fetch answered after a kill and a restart; %d other messages; the process said:\n%s", pr.other, out.String())
	}
	if after <= before {
		t.Fatalf("after a kill and a restart the counter answered %d, before it %d", after, before)
	}
}

// -format makes a file that is not there, and makes again one whose superblock blocks both read
// as zeros, as a format cut short leaves it; a file with a byte in either block is refused and
// left as it was.
func TestFormatMakesAFileNeverWrittenAndRefusesAnyOther(t *testing.T) {
	dir := testDir(t)
	const size = 8 << 20
	g, err := disklog.GeometryFor(size)
	if err != nil {
		t.Fatal(err)
	}
	copyAt := int64(g.SuperblockCopyLBA()) * core.BlockSize
	for _, c := range []struct {
		name  string
		bytes int64
		at    int64
		ok    bool
	}{
		{"absent", -1, 0, true},
		{"zeros", size, -1, true},
		{"short zeros", size / 4, -1, true},
		{"superblock", size, 0, false},
		{"copy", size, copyAt, false},
	} {
		path := filepath.Join(dir, "ctl-format-"+strings.ReplaceAll(c.name, " ", "-"))
		t.Cleanup(func() { _ = os.Remove(path) })
		if c.bytes >= 0 {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Truncate(path, c.bytes); err != nil {
				t.Fatal(err)
			}
		}
		if c.at >= 0 && c.bytes >= 0 {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt([]byte{1}, c.at+7); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		}
		err := createDisk(path, size)
		st, serr := os.Stat(path)
		switch {
		case serr != nil:
			t.Fatalf("%s: %v", c.name, serr)
		case c.ok && (err != nil || st.Size() != size):
			t.Fatalf("%s: -format gave %v and a file of %d bytes", c.name, err, st.Size())
		case !c.ok && (err == nil || st.Size() != c.bytes):
			t.Fatalf("%s: -format gave %v and left a file of %d bytes", c.name, err, st.Size())
		}
		if !c.ok {
			b := make([]byte, 1)
			f, _ := os.Open(path)
			_, _ = f.ReadAt(b, c.at+7)
			_ = f.Close()
			if b[0] != 1 {
				t.Fatalf("%s: a refused -format changed the file", c.name)
			}
		}
	}
}

// A voter's -max-replay-bytes is held to a quarter of its log's formatted size, not its file's:
// a file grown since its format holds no more log, so a restart on it with a bound only the
// larger file would fit is refused.
func TestTheMaxReplayBytesFitTheLogAFileWasFormattedWith(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-grown-disk")
	t.Cleanup(func() { _ = os.Remove(disk) })
	local := netip.MustParseAddrPort("127.0.0.1:0")
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local}}, Group: ctlGroup, Listen: local, Disk: disk, Format: true, DiskBytes: 512 << 20, MaxReplayBytes: 4 << 20}
	run := func(cfg ctlConfig, until func(p *ctl) bool) error {
		p, err := newCtl(cfg)
		if err != nil {
			return err
		}
		done := make(chan error, 1)
		go func() { done <- p.Run() }()
		if !within(30*time.Second, func() bool {
			select {
			case err := <-done:
				done <- err
				return true
			default:
				return until(p)
			}
		}) {
			t.Fatal("the voter neither led nor stopped")
		}
		p.Stop()
		return <-done
	}
	leads := func(p *ctl) bool {
		ch := make(chan bool, 1)
		p.call(func(_ *core.Context, h *meta.CtlHost) { ch <- h.Control() != nil })
		select {
		case led := <-ch:
			return led
		case <-time.After(time.Second):
			return false
		}
	}
	if err := run(cfg, leads); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(disk, 2<<30); err != nil {
		t.Fatal(err)
	}
	cfg.Format, cfg.MaxReplayBytes = false, 160<<20
	if err := run(cfg, leads); err == nil || !strings.Contains(err.Error(), "above a quarter") {
		t.Fatalf("a restart whose bound fits the grown file but not its log gave %v", err)
	}
}
