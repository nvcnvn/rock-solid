package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/lsm"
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

// until runs the probe until done holds, or moved has read the same for quiet, or for 10 minutes.
func (p *probe) until(done func() bool, moved func() int) bool {
	was, at := moved(), time.Now()
	for end := at.Add(10 * time.Minute); !done() && time.Since(at) < quiet && time.Now().Before(end); p.l.Pass() {
		if now := moved(); now != was {
			was, at = now, time.Now()
		}
	}
	return done()
}

// reaches runs the probe until a Txn is answered with a count of at least n, while the count grows.
func (p *probe) reaches(n uint64) bool {
	return p.until(func() bool { return p.top >= n }, func() int { return int(p.top) })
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

// answered runs the probe until a fetch and a Txn made from now on are answered, while the voter
// answers anything or its disk file grows, and returns the lowest and the highest count answered to the Txns made from now on.
func (p *probe) answered(disk string) (lo, hi uint64, ok bool) {
	from := p.token
	ok = p.until(func() bool {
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
		return fetched && hi != 0
	}, func() int {
		n := p.other + len(p.answers) + len(p.counts)
		if fi, err := os.Stat(disk); err == nil {
			n += int(fi.Size())
		}
		return n
	})
	return lo, hi, ok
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
	if !within(2*time.Minute, func() bool { return recorderTail(rec, 10) != "" }) {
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
// without a checkpoint, so it checkpoints, compacts and reuses the segments it frees. inspect refuses
// its stopped disk file as a voter's. Killed and started again on its disk file, it loads its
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
	_, first, ok := pr.answered(disk)
	if !ok {
		t.Fatalf("no fetch answered; %d other messages; the process said:\n%s", pr.other, out.String())
	}
	pr.fill = 2000
	if !pr.reaches(first + 2000) {
		t.Fatalf("the counter reached %d of %d; the process said:\n%s", pr.top, first+2000, out.String())
	}
	before := pr.top
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	var err error
	if !within(5*time.Second, func() bool {
		_, err = inspect(disk, 1)
		return !errors.Is(err, errHeld)
	}) || !errors.Is(err, chunkstore.ErrNotStorageLog) || !strings.Contains(err.Error(), "control-plane voter's log") {
		t.Fatalf("inspect on a voter's disk gave %v", err)
	}
	out.Reset()
	startCtl(t, flags, &out)
	after, _, ok := pr.answered(disk)
	if !ok {
		t.Fatalf("no fetch answered after a kill and a restart; %d other messages; the process said:\n%s", pr.other, out.String())
	}
	if after <= before {
		t.Fatalf("after a kill and a restart the counter answered %d, before it %d", after, before)
	}
}

// -format makes a file that is not there, and makes again one whose first 64 MiB read as zeros, as
// a format cut short leaves it, so no earlier data past them is left for a NoTrim format's
// recovery to read as damaged segment headers; a file holding a superblock in either of its places is
// opened as it is, and one with any other byte in those 64 MiB is refused and left as it was, as
// is a device, here a link to /dev/zero, though it reads as zeros.
func TestCtlFormatRefusesOtherData(t *testing.T) {
	dir := testDir(t)
	const size = 72 << 20
	g, err := disklog.GeometryFor(size)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: 7, Geometry: g})
	if err != nil {
		t.Fatal(err)
	}
	copyAt := int64(g.SuperblockCopyLBA()) * core.BlockSize
	const (
		format = iota
		open
		refuse
	)
	for _, c := range []struct {
		name  string
		bytes int64
		at    int64
		data  []byte
		want  int
	}{
		{"absent", -1, 0, nil, format},
		{"zeros", size, 0, nil, format},
		{"short zeros", size / 4, 0, nil, format},
		{"data past the first 64 MiB", size, 64 << 20, []byte{1}, format},
		{"data in a segment", size, int64(g.LBA(1, 0)) * core.BlockSize, []byte{1}, refuse},
		{"btrfs", size, 64<<10 + 64, []byte("_BHRfS_M"), refuse},
		{"the last byte of the first 64 MiB", size, 64<<20 - 1, []byte{1}, refuse},
		{"log", size, 0, sb, open},
		{"log copy", size, copyAt, sb, open},
		{"data", size, 7, []byte{1}, refuse},
		{"data at the copy", size, copyAt + 7, []byte{1}, refuse},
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
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(c.data, c.at); err != nil {
				t.Fatal(err)
			}
			_ = f.Close()
		}
		held, err := createDisk(path, size)
		st, serr := os.Stat(path)
		switch {
		case serr != nil:
			t.Fatalf("%s: %v", c.name, serr)
		case c.want == format && (err != nil || held || st.Size() != size):
			t.Fatalf("%s: -format gave %v, held %v and a file of %d bytes", c.name, err, held, st.Size())
		case c.want == open && (err != nil || !held):
			t.Fatalf("%s: -format gave %v and held %v", c.name, err, held)
		case c.want == refuse && (err == nil || held || st.Size() != c.bytes):
			t.Fatalf("%s: -format gave %v, held %v and left a file of %d bytes", c.name, err, held, st.Size())
		}
		b := make([]byte, len(c.data))
		f, _ := os.Open(path)
		_, _ = f.ReadAt(b, c.at)
		_ = f.Close()
		switch {
		case c.want != format && !bytes.Equal(b, c.data):
			t.Fatalf("%s: -format changed the file", c.name)
		case c.want == format && slices.ContainsFunc(b, func(x byte) bool { return x != 0 }):
			t.Fatalf("%s: -format left the old data", c.name)
		}
	}
	device := filepath.Join(dir, "ctl-format-device")
	if err := os.Symlink("/dev/zero", device); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(device) })
	held, err := createDisk(device, size)
	if err == nil || held {
		t.Fatalf("a device read as zeros: -format gave %v and held %v", err, held)
	}
	if st, err := os.Lstat(device); err != nil || st.Mode().Type() != os.ModeSymlink {
		t.Fatalf("a refused -format of a device replaced its link: %v", err)
	}
}

// A voter's -max-replay-bytes is held to what its log's formatted size fits, not its file's:
// a file grown since its format holds no more log, so a restart on it with a bound only the
// larger file would fit is refused.
func TestTheMaxReplayBytesFitTheLogAFileWasFormattedWith(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-grown-disk")
	t.Cleanup(func() { _ = os.Remove(disk) })
	local := netip.MustParseAddrPort("127.0.0.1:0")
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local}}, Group: ctlGroup, Listen: local, Disk: disk, Format: true, DiskBytes: 512 << 20, MaxReplayBytes: 4 << 20}
	if err := runCtlUntil(t, cfg, ctlLeads); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(disk, 2<<30); err != nil {
		t.Fatal(err)
	}
	cfg.Format, cfg.MaxReplayBytes = false, 160<<20
	if err := runCtlUntil(t, cfg, ctlLeads); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("does not fit a disk of %d bytes", 512<<20)) {
		t.Fatalf("a restart whose bound fits the grown file but not its log gave %v", err)
	}
}

// A voter on a disk under 512 MiB is refused at -format, before it asks, as its log's segments
// hold no blob of its tree's largest piece and FormatCtlHost would refuse it, as #71's first voter
// was; on 512 MiB the same flags make a voter that leads.
func TestAVoterTheFormatFlagsTakeLeads(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-format-flags")
	t.Cleanup(func() { _ = os.Remove(disk) })
	flags := func(size int) string {
		return fmt.Sprintf("-node 1 -voters 1=127.0.0.1:0 -disk %s -format -disk-bytes %d -max-replay-bytes %d", disk, size, 16<<20)
	}
	if _, err := parseCtl(strings.Fields(flags(256 << 20))); err == nil {
		t.Fatal("a voter on a 256 MiB disk was taken at -format; its log refuses the tree's pieces")
	}
	cfg, err := parseCtl(strings.Fields(flags(512 << 20)))
	if err != nil {
		t.Fatal(err)
	}
	if err := runCtlUntil(t, cfg, ctlLeads); err != nil {
		t.Fatalf("flags parseCtl took at -format failed the format: %v", err)
	}
}

// A restart with -format on a file that already holds a log is judged by that log, which the
// open-time check reads, not by -disk-bytes, which createDisk ignores for a held file.
func TestARestartWithFormatOnAHeldLogIgnoresDiskBytes(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-held-1g")
	t.Cleanup(func() { _ = os.Remove(disk) })
	local := netip.MustParseAddrPort("127.0.0.1:0")
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local}}, Group: ctlGroup, Listen: local, Disk: disk, Format: true, DiskBytes: 1 << 30, MaxReplayBytes: 200 << 20}
	if err := runCtlUntil(t, cfg, ctlLeads); err != nil {
		t.Fatal(err)
	}
	if _, err := parseCtl(strings.Fields(fmt.Sprintf("-node 1 -voters 1=127.0.0.1:0 -disk %s -format -disk-bytes %d -max-replay-bytes %d", disk, 512<<20, 200<<20))); err != nil {
		t.Fatalf("a restart on a held 1 GiB log whose window fits it was refused for a -disk-bytes that does nothing: %v", err)
	}
}

// A file with the log of another release is refused by -format as that, not as one that holds other data, and is left as it was.
func TestFormatOnALogOfAnotherReleaseSaysSo(t *testing.T) {
	t.Parallel()
	const size = 64 << 20
	g, err := disklog.GeometryFor(size)
	if err != nil {
		t.Fatal(err)
	}
	b, err := disklog.AppendSuperblock(nil, disklog.Superblock{LogID: 7, Geometry: g})
	if err != nil {
		t.Fatal(err)
	}
	b[8]--
	clear(b[12:16])
	core.PutCRC32C(b[12:], core.CRC32C(b))
	image := make([]byte, size)
	copy(image, b)
	path := filepath.Join(testDir(t), "ctl-another-release")
	t.Cleanup(func() { _ = os.Remove(path) })
	if err := os.WriteFile(path, image, 0o600); err != nil {
		t.Fatal(err)
	}
	if held, err := createDisk(path, size); held || !errors.Is(err, disklog.ErrBadVersion) {
		t.Fatalf("held %v, %v; want the version named", held, err)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, image) {
		t.Fatalf("the refused file changed (%v)", err)
	}
}

// A voter in its ask, a peer down, names in its facts that it asks and whom it waits on.
func TestAnAskingVotersFactsNameTheSilentPeer(t *testing.T) {
	t.Parallel()
	base := freeBase(t, 3)
	disk := filepath.Join(testDir(t), "ctl-asking")
	t.Cleanup(func() { _ = os.Remove(disk) })
	admin := local(base + 2).String()
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local(base)}, {2, local(base + 1)}}, Group: ctlGroup, Listen: local(base), Disk: disk, Format: true,
		DiskBytes: 512 << 20, MaxReplayBytes: 64 << 20, Admin: admin}
	p, err := newCtl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	defer func() { p.Stop(); <-done }()
	var last string
	if !within(20*time.Second, func() bool {
		f, err := voterFacts(admin)
		if err != nil || f.CtlVoter == nil {
			last = fmt.Sprint(err)
			return false
		}
		last = fmt.Sprintf("%+v replicas %d", *f.CtlVoter, len(f.Replicas))
		return f.CtlVoter.Asking && slices.Contains(f.CtlVoter.Silent, 2)
	}) {
		t.Fatalf("the asking voter's facts never named its ask and silent peer 2: %s", last)
	}
	t.Logf("facts: %s", last)
}

// A lone voter whose format fails once its ask cleared it, on flags parseCtl refuses (#71's), stays
// up and names the error in its facts, rather than exit and leave its peers' status unable to say why,
// and tells a node it knows no leader, so the node moves on at once, freeing each message (#302).
func TestAVoterWhoseFormatFailsStaysUpAndSaysWhy(t *testing.T) {
	t.Parallel()
	base := freeBase(t, 2)
	disk := filepath.Join(testDir(t), "ctl-format-fails")
	t.Cleanup(func() { _ = os.Remove(disk) })
	admin := local(base + 1).String()
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local(base)}}, Group: ctlGroup, Listen: local(base), Disk: disk, Format: true,
		DiskBytes: 256 << 20, MaxReplayBytes: 16 << 20, Admin: admin}
	p, err := newCtl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	defer func() { p.Stop(); <-done }()
	var last string
	if !within(20*time.Second, func() bool {
		select {
		case err := <-done:
			done <- err
			t.Fatalf("the voter whose format failed exited: %v", err)
		default:
		}
		f, err := voterFacts(admin)
		if err != nil || f.CtlVoter == nil {
			last = fmt.Sprint(err)
			return false
		}
		last = f.CtlVoter.FormatError
		return strings.Contains(last, lsm.ErrBadConfig.Error()) && len(f.Replicas) == 0
	}) {
		t.Fatalf("the voter's facts never named its format's error: %s", last)
	}
	pool := core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0)
	c, err := tcp.Dial(local(base), 1, core.NodeID{Node: 2}, pool, time.Now().Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	failed := make([]uint64, 100)
	for i := range failed {
		failed[i] = uint64(i+1) * 0x9e3779b97f4a7c15
	}
	report := func() {
		var msg core.Msg
		if err := meta.EncodeNodeReport(pool, ctlGroup, &meta.NodeReport{Node: 2, Failed: failed}, &msg); err != nil {
			t.Fatal(err)
		}
		if err := c.Send(&msg); err != nil {
			t.Fatal(err)
		}
		if err := c.Recv(time.Now().Add(5*time.Second), &msg); err != nil {
			t.Fatalf("a node's report got no answer: %v", err)
		}
		if group, kind, _, ok := meta.Peek(&msg); !ok || group != ctlGroup || kind != meta.KindLeader {
			t.Fatalf("a node's report was answered with kind %d", kind)
		}
		if at, known, _, err := meta.DecodeLeader(pool, &msg); err != nil || known {
			t.Fatalf("a node's report was answered leader %v known %v: %v", at, known, err)
		}
	}
	report()
	live := ctlPoolLive(t, p)
	for range 200 {
		report()
	}
	if now := ctlPoolLive(t, p); now > live+5 {
		t.Fatalf("200 reports left %d of the voter's buffers live", now-live)
	}
}

// ctlPoolLive returns how many of the voter's pool buffers are taken, read on its loop.
func ctlPoolLive(t *testing.T, p *ctl) int {
	ch := make(chan int, 1)
	p.mail.post(func(ctx *core.Context) { ch <- ctx.Pool.(interface{ Live() int }).Live() })
	select {
	case n := <-ch:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("the voter's loop never ran a call")
		return 0
	}
}

// runCtlUntil runs a voter on cfg until until(p) holds or it stops, then stops it and returns its error.
func runCtlUntil(t *testing.T, cfg ctlConfig, until func(p *ctl) bool) error {
	p, err := newCtl(cfg)
	if err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	if s, ok := moving(func() (string, bool) {
		select {
		case err := <-done:
			done <- err
			return "stopped", true
		default:
			return voterState(p), until(p)
		}
	}); !ok {
		t.Fatalf("the voter neither led nor stopped: %s", s)
	}
	p.Stop()
	return <-done
}

func ctlLeads(p *ctl) bool { return ctlLeaderLog(p) != 0 }

// ctlLeaderLog returns the log ID of the voter's log once it leads, else 0.
func ctlLeaderLog(p *ctl) uint64 {
	ch := make(chan uint64, 1)
	p.call(func(_ *core.Context, h *meta.CtlHost) {
		if h.Control() == nil {
			ch <- 0
			return
		}
		ch <- h.Log().Superblock().LogID
	})
	select {
	case id := <-ch:
		return id
	case <-time.After(time.Second):
		return 0
	}
}

// A voter's supervisor passes -format on every start, so a second start with it opens the log the
// first formatted, under the same log ID, and leads again.
func TestCtlFormatTwiceOpensItsLog(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-format-twice")
	t.Cleanup(func() { _ = os.Remove(disk) })
	local := netip.MustParseAddrPort("127.0.0.1:0")
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local}}, Group: ctlGroup, Listen: local, Disk: disk, Format: true, DiskBytes: 512 << 20, MaxReplayBytes: 4 << 20}
	var logs []uint64
	for range 2 {
		if err := runCtlUntil(t, cfg, func(p *ctl) bool {
			id := ctlLeaderLog(p)
			if id != 0 {
				logs = append(logs, id)
			}
			return id != 0
		}); err != nil {
			t.Fatalf("start %d with -format: %v", len(logs)+1, err)
		}
	}
	if len(logs) != 2 || logs[0] != logs[1] {
		t.Fatalf("the two starts with -format led on logs %x", logs)
	}
}

// A voter -voters gives at one address and the group's state at another is dialed at the committed
// one first, then at each in turn, so a wrong value in either still reaches it; one given once is
// always dialed there.
func TestAVoterIsDialedAtEachOfItsAddressesInTurn(t *testing.T) {
	static, committed := netip.MustParseAddrPort("10.0.0.4:7000"), netip.MustParseAddrPort("10.0.0.5:7000")
	var got []netip.AddrPort
	for n := range uint(4) {
		got = append(got, voterDial(n, static, committed))
	}
	if want := []netip.AddrPort{committed, static, committed, static}; !slices.Equal(got, want) {
		t.Fatalf("dialed %v, want %v", got, want)
	}
	for n := range uint(2) {
		if voterDial(n, static, netip.AddrPort{}) != static || voterDial(n, netip.AddrPort{}, committed) != committed {
			t.Fatalf("dial %d of a voter one address gives went elsewhere", n)
		}
	}
}

// A voter started without -format whose log open fails at once (a disk of no blocks) exits with the
// error, rather than stay up as a voter whose format failed does.
func TestAVoterWhoseOpenFailsWithoutFormatExits(t *testing.T) {
	t.Parallel()
	disk := filepath.Join(testDir(t), "ctl-open-fails")
	if err := os.WriteFile(disk, make([]byte, core.BlockSize), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(disk) })
	cfg := ctlConfig{Node: 1, Voters: []voter{{1, local(freeBase(t, 1))}}, Group: ctlGroup, Disk: disk, MaxReplayBytes: 4 << 20}
	cfg.Listen = cfg.Voters[0].Addr
	p, err := newCtl(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.m.disk = &uring.Disk{}
	done := make(chan error, 1)
	go func() { done <- p.Run() }()
	select {
	case err := <-done:
		if !errors.Is(err, disklog.ErrBadConfig) {
			t.Fatalf("the voter whose open failed exited with %v, want disklog's bad config", err)
		}
	case <-time.After(15 * time.Second):
		p.Stop()
		<-done
		t.Fatal("a voter whose open failed without -format stayed up")
	}
}
