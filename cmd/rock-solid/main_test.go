package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// quietFlags sends the flag sets' error and usage output to io.Discard until the test ends, so a
// refusal the test expects prints nothing a failing run's reader could take for its cause.
func quietFlags(t *testing.T) {
	f := newFlagSet
	t.Cleanup(func() { newFlagSet = f })
	newFlagSet = func(name string, h flag.ErrorHandling) *flag.FlagSet {
		fs := f(name, h)
		fs.SetOutput(io.Discard)
		return fs
	}
}

var held [][]byte

// main turns the heap profiler off, which importing net/http/pprof links in: what a command allocates is not sampled.
func TestMainTakesNoHeapSample(t *testing.T) {
	if os.Getenv("HEAP_SAMPLES") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestMainTakesNoHeapSample$")
		cmd.Env = append(os.Environ(), "HEAP_SAMPLES=1", "GOMAXPROCS=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "samples: 0\n") {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	// A size nothing else allocates tells these from what the test binary sampled before main ran.
	const size = 129 * 8192
	newFlagSet = func(string, flag.ErrorHandling) *flag.FlagSet {
		// A processor samples its first allocation after the rate changes.
		held = append(held, make([]byte, 1<<20))
		for range 64 {
			held = append(held, make([]byte, size))
		}
		runtime.GC()
		runtime.GC()
		rs := make([]runtime.MemProfileRecord, 10_000)
		k, ok := runtime.MemProfile(rs, true)
		if !ok {
			t.Fatalf("%d heap samples, more than the test reads", k)
		}
		n := int64(0)
		for _, r := range rs[:k] {
			if r.AllocBytes == r.AllocObjects*size {
				n += r.AllocObjects
			}
		}
		fmt.Printf("samples: %d\n", n)
		os.Exit(0)
		return nil
	}
	os.Args = []string{"rock-solid", "node"}
	main()
}

func TestParseNodeRefusesABadConfiguration(t *testing.T) {
	quietFlags(t)
	ok := "-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a"
	if cfg, err := parseNode(strings.Fields(ok)); err != nil || cfg.MetaOnly {
		t.Fatalf("%q: %v, role meta %v", ok, err, cfg.MetaOnly)
	}
	if cfg, err := parseNode(strings.Fields(ok + " -role meta")); err != nil || !cfg.machine().MetaOnly {
		t.Fatalf("-role meta: %v, the node machine's role meta %v", err, cfg.machine().MetaOnly)
	}
	if cfg, err := parseNode(strings.Fields("-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -role client")); err != nil || !cfg.machine().Client {
		t.Fatalf("-role client with no device: %v, the node machine's role client %v", err, cfg.machine().Client)
	}
	for _, args := range []string{
		"-node 4294967298 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2147483648 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 2147483648=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -peers 2147483648=127.0.0.1:7200 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -pool 1 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 1 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -peers 1=127.0.0.1:7200 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -peers 3=127.0.0.1:7200,3=127.0.0.1:7300 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:65535 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:0 -device /dev/a",
		"-node 2 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -device /dev/a",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a -role data",
		"-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a -role client",
		"-node 16777216 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
		"-node 16777216 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -role meta",
		"-node 2 -group 18446744073709551615 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a",
	} {
		if _, err := parseNode(strings.Fields(args)); err == nil {
			t.Errorf("%q taken", args)
		}
	}
}

// A node whose -peers names it at its own -listen leaves itself out of its peers, so every daemon
// can be given the whole list; one naming it at another address is refused.
func TestNodePeersNameItself(t *testing.T) {
	base := "-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a -peers "
	cfg, err := parseNode(strings.Fields(base + "2=127.0.0.1:7100,3=127.0.0.1:7200"))
	if err != nil || len(cfg.Peers) != 1 || cfg.Peers[0].Node != 3 {
		t.Fatalf("named at its own -listen: %v, peers %v", err, cfg.Peers)
	}
	if _, err := parseNode(strings.Fields(base + "2=127.0.0.1:7300,3=127.0.0.1:7200")); err == nil {
		t.Fatal("named at another address: taken")
	}
}

// A voter's node ID past 32 bits, or among the client daemons' or in the upper half the command
// line draws its own from, is refused, as is a group ID with no next ID for the first data group.
func TestParseCtlRefusesANodeOutOfRange(t *testing.T) {
	if _, err := parseCtl(strings.Fields("-node 1 -voters 1=127.0.0.1:7000 -disk d")); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{
		"-node 4294967297 -voters 1=127.0.0.1:7000 -disk d",
		"-node 2147483648 -voters 2147483648=127.0.0.1:7000 -disk d",
		"-node 1 -voters 1=127.0.0.1:7000,2147483649=127.0.0.1:7001 -disk d",
		"-node 16777216 -voters 16777216=127.0.0.1:7000 -disk d",
		"-node 1 -group 18446744073709551615 -voters 1=127.0.0.1:7000 -disk d",
		"-node 1 -voters 1=127.0.0.1:7000 -disk d -join",
	} {
		if _, err := parseCtl(strings.Fields(args)); err == nil {
			t.Errorf("%q taken", args)
		}
	}
}

// replace-voter takes one fenced voter and one new voter, at its address, on another node.
func TestParseMetaReplaceVoter(t *testing.T) {
	cfg, err := parseMeta(strings.Fields("meta replace-voter -node 3 -with 4=10.0.0.4:7000 -ctl 1=10.0.0.1:7000"))
	if err != nil || cfg.Replace != 3 || cfg.With.Node != 4 || cfg.With.Addr.String() != "10.0.0.4:7000" || len(cfg.Ctls) != 1 {
		t.Fatalf("%+v, %v", cfg, err)
	}
	for _, args := range []string{
		"meta replace-voter -with 4=10.0.0.4:7000 -ctl 1=10.0.0.1:7000",
		"meta replace-voter -node 3 -with 3=10.0.0.4:7000 -ctl 1=10.0.0.1:7000",
		"meta replace-voter -node 3 -with 4=10.0.0.4:7000,5=10.0.0.5:7000 -ctl 1=10.0.0.1:7000",
		"meta replace-voter -node 3 -with 4=10.0.0.4:7000",
	} {
		if _, err := parseMeta(strings.Fields(args)); err == nil {
			t.Errorf("%q taken", args)
		}
	}
}

// voter-addr takes one voter at its new address.
func TestParseMetaVoterAddr(t *testing.T) {
	cfg, err := parseMeta(strings.Fields("meta voter-addr -voter 4=10.0.0.14:7000 -ctl 1=10.0.0.1:7000"))
	if err != nil || cfg.Readdress.Node != 4 || cfg.Readdress.Addr.String() != "10.0.0.14:7000" || len(cfg.Ctls) != 1 || cfg.Replace != 0 {
		t.Fatalf("%+v, %v", cfg, err)
	}
	for _, args := range []string{
		"meta voter-addr -ctl 1=10.0.0.1:7000",
		"meta voter-addr -voter 4=10.0.0.14 -ctl 1=10.0.0.1:7000",
		"meta voter-addr -voter 4=10.0.0.14:7000,5=10.0.0.5:7000 -ctl 1=10.0.0.1:7000",
		"meta voter-addr -voter 4=10.0.0.14:7000",
	} {
		if _, err := parseMeta(strings.Fields(args)); err == nil {
			t.Errorf("%q taken", args)
		}
	}
}

// The recorder is on by default, in a directory of the daemon's node, and an empty -recorder turns
// it off.
func TestTheRecorderIsOnByDefault(t *testing.T) {
	node := "-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a"
	ctl := "-node 1 -voters 1=127.0.0.1:7000 -disk d"
	n, err1 := parseNode(strings.Fields(node))
	c, err2 := parseCtl(strings.Fields(ctl))
	off, err3 := parseNode(strings.Fields("-recorder= " + node))
	if err := errors.Join(err1, err2, err3); err != nil || n.Recorder.Dir != "/var/lib/rock-solid/recorder/2" || c.Recorder.Dir != "/var/lib/rock-solid/recorder/1" || off.Recorder.Dir != "" {
		t.Fatalf("%v: -recorder %q, %q and, set empty, %q", err, n.Recorder.Dir, c.Recorder.Dir, off.Recorder.Dir)
	}
}

func TestParseAdminTakesEachCommand(t *testing.T) {
	for args, want := range map[string]meta.Admin{
		"disk lost 5 -ctl 1=127.0.0.1:7000":                         {Op: meta.AdminLost, Disk: 5},
		"-ctl 1=127.0.0.1:7000 disk remove 6":                       {Op: meta.AdminRemove, Disk: 6},
		"disk drain 7 -ctl 1=127.0.0.1:7000":                        {Op: meta.AdminDrain, Disk: 7},
		"-ctl 1=127.0.0.1:7000 disk undrain 8":                      {Op: meta.AdminUndrain, Disk: 8},
		"disk undrain 9 -dry-run -ctl 1=127.0.0.1:7000":             {Op: meta.AdminUndrain, Disk: 9, DryRun: true},
		"disk failed -ctl 1=127.0.0.1:7000,2=127.0.0.1:7001":        {Op: meta.AdminFailed},
		"disk failed -o json -nodes 10.0.0.1 -ctl 1=127.0.0.1:7000": {Op: meta.AdminFailed},
		"pool 2 -ctl 1=127.0.0.1:7000 -preset rep2 -pg-count 64":    {Op: meta.AdminPool, Pool: 2, Spec: chunkstore.PoolSpec{Replicas: new(2), MinLive: new(2), PGCount: new(uint32(64))}},
		"pool 3 -ctl 1=127.0.0.1:7000 -overcommit=false -failure-domain disk": {Op: meta.AdminPool, Pool: 3,
			Spec: chunkstore.PoolSpec{Overcommit: new(false), FailureDomain: "disk"}},
		"pg give-up 2 0 -ctl 1=127.0.0.1:7000":    {Op: meta.AdminGiveUp, Pool: 2},
		"pg give-up 2 7 -ctl 1=127.0.0.1:7000":    {Op: meta.AdminGiveUp, Pool: 2, PG: 7},
		"pg edit 2 7 4,1,9 -ctl 1=127.0.0.1:7000": {Op: meta.AdminEdit, Pool: 2, PG: 7, Disks: []uint32{4, 1, 9}},
		"pg pin 2 7 -ctl 1=127.0.0.1:7000":        {Op: meta.AdminEdit, Pool: 2, PG: 7, Pin: true},
		"pg pin 2 0 3 -ctl 1=127.0.0.1:7000":      {Op: meta.AdminEdit, Pool: 2, Pin: true, Disks: []uint32{3}},
		"-ctl 1=127.0.0.1:7000 pg unpin 2 7":      {Op: meta.AdminEdit, Pool: 2, PG: 7},
	} {
		a, cfg, err := parseAdmin(strings.Fields(args))
		if err != nil || a.Op != want.Op || a.DryRun != want.DryRun || a.Disk != want.Disk || a.Pool != want.Pool || a.PG != want.PG || !reflect.DeepEqual(a.Spec, want.Spec) || a.Pin != want.Pin || !slices.Equal(a.Disks, want.Disks) || cfg.Group != 1 || len(cfg.Ctls) == 0 {
			t.Errorf("%q parsed as %+v, %+v, %v", args, a, cfg, err)
		}
	}
	for _, args := range []string{
		"disk lost -ctl 1=127.0.0.1:7000",
		"disk lost 0 -ctl 1=127.0.0.1:7000",
		"disk lost 5",
		"disk lost 5 -ctl 1=127.0.0.1:7000 -replicas 2",
		"disk lost 5 -ctl 1=127.0.0.1:7000 -o json",
		"disk failed -ctl 1=127.0.0.1:7000 -o yaml",
		"disk drop 5 -ctl 1=127.0.0.1:7000",
		"disk drain 0 -ctl 1=127.0.0.1:7000",
		"disk undrain 5 -ctl 1=127.0.0.1:7000 -replicas 2",
		"disk drain 5 -ctl 1=127.0.0.1:7000 -dry-run",
		"pool -ctl 1=127.0.0.1:7000",
		"pool 4294967296 -ctl 1=127.0.0.1:7000",
		"pool 1 -ctl 1=127.0.0.1:7000 -preset rep9",
		"pool 1 -ctl 1=127.0.0.1:7000 -write-limit 300",
		"pool 1 -ctl 1=127.0.0.1:7000 -replicas -1",
		"pg give-up 2 -ctl 1=127.0.0.1:7000",
		"pg give-up 0 1 -ctl 1=127.0.0.1:7000",
		"pg give-up 2 x -ctl 1=127.0.0.1:7000",
		"pg give-up 2 4294967296 -ctl 1=127.0.0.1:7000",
		"pg give-up 2 1 -ctl 1=127.0.0.1:7000 -replicas 2",
		"pg give-up 2 1 3 -ctl 1=127.0.0.1:7000",
		"pg edit 2 1 -ctl 1=127.0.0.1:7000",
		"pg edit 2 1 3,,4 -ctl 1=127.0.0.1:7000",
		"pg edit 2 1 0 -ctl 1=127.0.0.1:7000",
		"pg pin 2 1 3 4 -ctl 1=127.0.0.1:7000",
		"pg unpin 2 1 3 -ctl 1=127.0.0.1:7000",
		"pg move 2 1 -ctl 1=127.0.0.1:7000",
	} {
		if _, _, err := parseAdmin(strings.Fields(args)); err == nil {
			t.Errorf("%q taken", args)
		}
	}
}

// A give-up prints the interval it gave up and each chunk it reverted, or that it reverted none, and how many more stay unfound.
func TestAGiveUpPrintsWhatItDropped(t *testing.T) {
	a := meta.Admin{Op: meta.AdminGiveUp, Pool: 1, PG: 3}
	two := []core.ChunkID{{Volume: 1, Index: 4}, {Volume: 1, Inode: 2, Index: 9}}
	for g, want := range map[*meta.AdminAnswer]string{
		{GiveUp: chunkstore.GiveUp{Interval: 5, All: true}, Unfound: 3}:                    "PG 1.3 interval 5 given up, every chunk kept as the disks left hold it\n",
		{GiveUp: chunkstore.GiveUp{Interval: 5, All: true, Hear: []uint32{1, 4}}}:          "PG 1.3 interval 5 given up, every chunk kept as the disks left hold it\nit now waits to hear from every disk left, disk 1, disk 4, as each may hold the only copy of a write: explain pg 1.3 names the disks still silent: bring them back, or if one is off and lost for good run rock-solid disk lost with its number, then this command again\n",
		{GiveUp: chunkstore.GiveUp{Interval: 6, Drop: true, Chunks: two}, Unfound: 2}:      "PG 1.3 interval 6 given up, 2 chunks reverted\nchunk 1/0x0/4 reverted\nchunk 1/0x2/9 reverted\na reverted chunk keeps one disk's copy at the newest version a member left holds, or is dropped where none holds any: explain pg 1.3 after the next peering shows any still unfound\n",
		{GiveUp: chunkstore.GiveUp{Interval: 6, Drop: true, Chunks: two[:1]}, Unfound: 70}: "PG 1.3 interval 6 given up, 1 chunks reverted\nchunk 1/0x0/4 reverted\na reverted chunk keeps one disk's copy at the newest version a member left holds, or is dropped where none holds any: explain pg 1.3 after the next peering shows any still unfound\n69 more chunks stay unfound: give up again\n",
	} {
		var out bytes.Buffer
		printDone(&out, &a, g)
		if out.String() != want {
			t.Errorf("%+v printed %q, want %q", *g, out.String(), want)
		}
	}
}

// GOMEMLIMIT follows the budget less every slab mapped, at start and as page slabs grow; a budget
// the start's slabs fill is refused, and none leaves GOMEMLIMIT alone.
func TestTheHeapLimitIsTheBudgetLessTheMappedSlabs(t *testing.T) {
	var logged bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&logged)
	var limits []int64
	h := newHeapLimit(256)
	h.set = func(n int64) int64 { limits = append(limits, n); return 0 }
	h.add(64 << 20)
	if err := h.check(64 << 20); err != nil {
		t.Fatal(err)
	}
	h.add(64 << 20)
	h.add(64 << 20)
	if logged.Len() != 0 {
		t.Fatalf("logged %q with the heap at its minimum", logged.String())
	}
	h.add(64 << 20)
	h.add(64 << 20)
	if want := []int64{192 << 20, 128 << 20, 64 << 20, 64 << 20, 64 << 20}; !reflect.DeepEqual(limits, want) {
		t.Fatalf("limits %v, want %v", limits, want)
	}
	if n := strings.Count(logged.String(), "\n"); n != 1 {
		t.Fatalf("logged %d lines, want 1, as the slabs passed the minimum heap: %q", n, logged.String())
	}
	for _, c := range []struct {
		budget, pages int64
		ok            bool
	}{{192, 64 << 20, true}, {191, 64 << 20, false}, {192, 128 << 20, false}} {
		b := newHeapLimit(c.budget)
		b.set = func(int64) int64 { return 0 }
		b.add(64 << 20)
		if err := b.check(c.pages); (err == nil) != c.ok {
			t.Fatalf("-memory %d MiB with a 64 MiB pool and %d MiB of page slabs: %v", c.budget, c.pages>>20, err)
		}
	}
	none := newHeapLimit(0)
	none.set = func(int64) int64 { t.Fatal("no budget set a limit"); return 0 }
	none.add(1 << 30)
	if none.check(1<<30) != nil {
		t.Fatal("no budget was refused")
	}
	if _, err := parseNode(strings.Fields("-node 2 -ctl 1=127.0.0.1:7000 -listen 127.0.0.1:7100 -device /dev/a -memory -1")); err == nil {
		t.Fatal("a negative -memory was taken")
	}
}

// A deleted control-plane voter exits with its own status, so a service manager can leave it down;
// every other failure exits 1.
func TestADeletedVoterExitsWithItsOwnStatus(t *testing.T) {
	if got := exitStatus(fmt.Errorf("ctl: %w", meta.ErrDeleted)); got != exitDeleted || exitDeleted == 1 || exitDeleted == 2 {
		t.Fatalf("a deleted voter exits %d, exitDeleted %d: want a status of its own", got, exitDeleted)
	}
	if got := exitStatus(errors.New("disk failed")); got != 1 {
		t.Fatalf("a failed voter exits %d, want 1", got)
	}
}

// A voter formats its disk only with a -max-replay-bytes its log has room for: a 64 MiB disk,
// which the reserve for a merge step fills alone, is refused before the voters ask, where the
// voter that formatted first stopped and the others waited on it for good (#71); on larger disks
// the most that fits is taken, its reserve fits the geometry, and a block more is refused.
func TestTheMaxReplayBytesFitTheDisk(t *testing.T) {
	if _, err := parseCtl(strings.Fields("-node 1 -voters 1=127.0.0.1:7000 -disk d -format -disk-bytes 67108864 -max-replay-bytes 16777216")); err == nil {
		t.Fatal("a voter on a 64 MiB disk with a 16 MiB replay window was taken; its log cannot format")
	}
	if _, err := parseCtl(strings.Fields("-node 1 -voters 1=127.0.0.1:7000 -disk d -format")); err != nil {
		t.Fatalf("the default disk and replay window: %v", err)
	}
	for disk, want := range map[uint64]uint64{512 << 20: 117047296, 1 << 30: 250871808} {
		most, err := mostReplay(disk)
		if err != nil || most != want {
			t.Fatalf("a disk of %d bytes fits a replay window of %d, want %d: %v", disk, most, want, err)
		}
		if err := replayFits(most, disk); err != nil {
			t.Fatal(err)
		}
		if err := replayFits(most+core.BlockSize, disk); err == nil {
			t.Fatalf("a replay window of %d, past the most a disk of %d bytes fits, was taken", most+core.BlockSize, disk)
		}
		g, _ := disklog.GeometryFor(disk)
		if _, ok := disklog.Room(ctlLog(most), g, 0); !ok {
			t.Fatalf("a disk of %d bytes has no room for the reserve of a replay window of %d", disk, most)
		}
	}
}

// A -disk-bytes and -max-replay-bytes parseCtl takes at -format make a log whose largest blob holds
// the voter's tree pieces: FormatCtlHost refuses one that does not with lsm.ErrBadConfig, the voter
// cleared to format first exits, and its peers wait on it for good (#71).
func TestAVoterTakenAtFormatHasRoomForItsTreesPieces(t *testing.T) {
	for _, disk := range []uint64{128 << 20, 256 << 20, 511 << 20} {
		const window = 16 << 20
		if _, err := parseCtl(strings.Fields(fmt.Sprintf("-node 1 -voters 1=127.0.0.1:7000 -disk d -format -disk-bytes %d -max-replay-bytes %d", disk, window))); err != nil {
			continue
		}
		g, err := disklog.GeometryFor(disk)
		if err != nil {
			t.Fatal(err)
		}
		ctx := &core.Context{Now: 1, Pool: sim.NewPool(64<<20, 0)}
		var out disklog.Output
		l, err := disklog.Format(ctx, ctlLog(window), disklog.Superblock{LogID: 1, Geometry: g}, 1, &out)
		if err != nil {
			t.Fatalf("a disk of %d bytes was taken with a window of %d; its log refuses: %v", disk, window, err)
		}
		if l.MaxBlobBytes() < ctlMaxPiece {
			t.Errorf("a disk of %d bytes was taken with a window of %d; its log's largest blob is %d bytes, under the voter tree's pieces, so FormatCtlHost refuses it", disk, window, l.MaxBlobBytes())
		}
	}
}

// disk, pool and pg commands record the command, its arguments as typed and the operator in the
// audit entry they send, whatever order the flags come in.
func TestAdminCommandsFillTheirAuditEntry(t *testing.T) {
	t.Setenv("USER", "ops")
	host, _ := os.Hostname()
	for args, want := range map[string]meta.AuditInfo{
		"disk lost 5 -ctl 1=127.0.0.1:7000":              {Command: "disk lost", Args: "5 -ctl 1=127.0.0.1:7000"},
		"-ctl 1=127.0.0.1:7000 disk drain 6":             {Command: "disk drain", Args: "-ctl 1=127.0.0.1:7000 6"},
		"pool 2 -ctl 1=127.0.0.1:7000 -preset rep2":      {Command: "pool", Args: "2 -ctl 1=127.0.0.1:7000 -preset rep2"},
		"pg pin 2 7 4,1 -ctl 1=127.0.0.1:7000":           {Command: "pg pin", Args: "2 7 4,1 -ctl 1=127.0.0.1:7000"},
		"pg give-up 2 7 -timeout 5s -ctl 1=127.0.0.1:70": {Command: "pg give-up", Args: "2 7 -timeout 5s -ctl 1=127.0.0.1:70"},
	} {
		a, _, err := parseAdmin(strings.Fields(args))
		if err != nil || a.Audit.Command != want.Command || a.Audit.Args != want.Args || a.Audit.Operator != "ops@"+host || a.Audit.At == 0 {
			t.Errorf("%q: %v, audit %+v", args, err, a.Audit)
		}
	}
}

// A command line that does not parse, an unknown command's included, exits 64, sysexits.h's
// EX_USAGE, as status documents, never a code status gives a cluster state.
func TestABadCommandLineExitsUsage(t *testing.T) {
	for _, args := range []string{"", "statsu", "disk drop 5 -ctl 1=127.0.0.1:7000", "pool -ctl 1=127.0.0.1:7000",
		"volume create -pool x", "meta replace-voter", "node maintenance x -ctl 1=127.0.0.1:7000", "inspect", "inspect -x /dev/a", "csi -bogus"} {
		if p, code, err := dispatch(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); p != nil || err != nil || code != ops.ExitUsage {
			t.Errorf("%q: exit %d, %v", args, code, err)
		}
	}
	for _, args := range []string{"ctl -bogus", "node -node 0"} {
		if p, code, err := dispatch(strings.Fields(args), strings.NewReader(""), io.Discard, io.Discard); p != nil || err == nil || code != ops.ExitUsage {
			t.Errorf("%q: exit %d, %v", args, code, err)
		}
	}
}
