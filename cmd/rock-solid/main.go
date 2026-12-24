// Command rock-solid runs a rock-solid daemon: `rock-solid ctl` a voter of the control-plane group,
// `rock-solid node` a storage node; and the operator's commands, `rock-solid disk` and
// `rock-solid pool`, which the control-plane leader answers.
package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// minHeap is the least GOMEMLIMIT a budget sets: at 0 the collector would run back to back.
const minHeap = 64 << 20

// heapLimit holds the Go heap's limit, GOMEMLIMIT, at the daemon's memory budget less the slabs it
// has mapped, as each maps, and never below minHeap; a budget of 0 leaves the limit alone.
type heapLimit struct {
	budget  int64
	mu      sync.Mutex
	mapped  int64
	floored bool
	// set is debug.SetMemoryLimit, which tests replace.
	set func(int64) int64
}

func newHeapLimit(budgetMiB int64) *heapLimit {
	return &heapLimit{budget: budgetMiB << 20, set: debug.SetMemoryLimit}
}

// add counts n more bytes mapped.
func (h *heapLimit) add(n int) {
	if h.budget == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.mapped += int64(n)
	if h.budget-h.mapped < minHeap && !h.floored {
		h.floored = true
		log.Printf("memory: %d MiB of slabs leave less than %d MiB of the -memory %d MiB for the Go heap; GOMEMLIMIT stays at %d MiB",
			h.mapped>>20, minHeap>>20, h.budget>>20, minHeap>>20)
	}
	h.set(max(h.budget-h.mapped, minHeap))
}

// check reports a budget that cannot hold the slabs mapped at start, pages more bytes of page slabs
// the start will map, and minHeap.
func (h *heapLimit) check(pages int64) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.budget != 0 && h.budget < h.mapped+pages+minHeap {
		return fmt.Errorf("-memory %d MiB is under the %d MiB of slabs and trace rings at start plus a %d MiB Go heap",
			h.budget>>20, (h.mapped+pages)>>20, minHeap>>20)
	}
	return nil
}

// ctlConfig is a control-plane voter's settings.
type ctlConfig struct {
	// Node is this voter's node ID, one of Voters.
	Node uint32
	// Voters are the voters, by node ID, each at its address: the group's configuration only at the first start.
	Voters []voter
	Group  uint64
	// Listen is the address this voter takes connections on.
	Listen netip.AddrPort
	// Disk is the file the group's log lives in; Format makes it, of DiskBytes bytes, and formats it unless it holds a log.
	// Join formats it with no configuration, as a voter `meta replace-voter` added, which the group's leader brings in.
	Disk      string
	Format    bool
	Join      bool
	DiskBytes int64
	// Memory is the daemon's memory budget in MiB, 0 for none.
	Memory int64
	// MaxReplayBytes is the log's max_replay_bytes.
	MaxReplayBytes uint64
	// Admin is the admin port's address, "" for none; Flags every flag's value, which it reports.
	Admin    string
	Flags    []ops.Flag
	Recorder recorderConfig
}

type voter struct {
	Node uint32
	Addr netip.AddrPort
}

// nodeConfig is a storage node's settings.
type nodeConfig struct {
	Node uint32
	// Ctls are the control-plane group's voters, each at its address.
	Ctls  []voter
	Group uint64
	// Listen is the address of the node's first loop; loop k listens on its port plus k.
	Listen netip.AddrPort
	// Peers are the other storage nodes, each at its first loop's address.
	Peers []voter
	// Devices are the paths of the node's devices, its loops 1 on.
	Devices []string
	Class   string
	// Memory is the daemon's memory budget in MiB, 0 for none.
	Memory int64
	// MetaOnly is role meta: the node holds metadata and no PG member; Client is role client: it
	// holds neither, and a client session only if it mounts.
	MetaOnly bool
	Client   bool
	// Mount is the volume the node mounts at MountPath, 0 for none.
	Mount     uint32
	MountPath string
	// Holder is the descriptor holder's socket, which keeps the mount's /dev/fuse descriptor and
	// state for a successor; "" for none.
	Holder string
	// AdoptOlderState adopts a held mount whose newest state is a later release's from the copy
	// before it (fuse.NewerError).
	AdoptOlderState bool
	// Session gives the node a client session with no mount; only tests set it, to renew a session
	// over TCP without the root a mount needs.
	Session bool
	// Admin is the admin port's address, "" for none; Flags every flag's value, which it reports.
	Admin    string
	Flags    []ops.Flag
	Recorder recorderConfig
}

// release is the format level this build's nodes report.
const release = 1

// binaryBuild names this binary in its facts.
var binaryBuild = build()

// tag is the release tag a release build sets with -ldflags "-X main.tag=...", so the image and
// the host binaries of one release name one build.
var tag string

// build names the binary: its release tag, else its module version, else its VCS revision, with
// "+dirty" for a tree built with changes, or "" when the binary carries none.
func build() string {
	bi, ok := debug.ReadBuildInfo()
	if tag != "" || !ok {
		return tag
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev, dirty string
	for _, s := range bi.Settings {
		switch {
		case s.Key == "vcs.revision":
			rev = s.Value[:min(12, len(s.Value))]
		case s.Key == "vcs.modified" && s.Value == "true":
			dirty = "+dirty"
		}
	}
	if rev == "" {
		return ""
	}
	return rev + dirty
}

// machine is the configuration of cfg's node machine.
func (cfg nodeConfig) machine() node.Config {
	nc := node.Config{Node: cfg.Node, Release: release, Build: binaryBuild, Group: cfg.Group, Seed: rand.Uint64(), MetaOnly: cfg.MetaOnly, Client: cfg.Client, Session: cfg.Mount != 0 || cfg.Session}
	for _, v := range cfg.Ctls {
		nc.Ctls = append(nc.Ctls, core.NodeID{Node: v.Node})
	}
	return nc
}

// daemon is a process's loops, run until Stop.
type daemon interface {
	Run() error
	Stop()
}

func main() {
	// Importing net/http/pprof keeps the heap profiler's sampling in the binary; no page of ours reads it.
	runtime.MemProfileRate = 0
	p, code, err := dispatch(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	if p == nil && err == nil {
		os.Exit(code)
	}
	if err != nil {
		log.Print(err)
		os.Exit(cmp.Or(code, 1))
	}
	stopOnSignal(p)
	if err := p.Run(); err != nil {
		log.Print(err)
		os.Exit(exitStatus(err))
	}
}

// stopOnSignal stops p on each SIGINT or SIGTERM.
func stopOnSignal(p daemon) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		for range sig {
			p.Stop()
		}
	}()
}

// exitDeleted is the exit status of a control-plane voter whose group deleted it: it exits so at
// every start, so a service manager should not restart it (systemd's RestartPreventExitStatus).
const exitDeleted = 3

// dispatch runs the command args name and returns its exit code, or for a daemon's command the
// daemon to run, or why it cannot start with its exit code, ops.ExitUsage for a command line that
// does not parse.
func dispatch(args []string, stdin io.Reader, stdout, stderr io.Writer) (daemon, int, error) {
	if len(args) == 0 {
		usage(stderr)
		return nil, ops.ExitUsage, nil
	}
	sub := ""
	if len(args) > 1 {
		sub = args[1]
	}
	switch cmd := args[0]; {
	case cmd == "ctl":
		cfg, err := parseCtl(args[1:])
		if err != nil {
			return nil, ops.ExitUsage, err
		}
		p, err := newCtl(cfg)
		return p, 0, err
	case cmd == "node" && sub == "safe-to-stop":
		return nil, runSafeToStop(args[2:], stdout, stderr), nil
	case cmd == "node" && nodeActions[sub] != 0:
		return nil, runNodeAction(args[1:], stdin, stdout, stderr), nil
	case cmd == "node":
		cfg, err := parseNode(args[1:])
		if err != nil {
			return nil, ops.ExitUsage, err
		}
		p, err := newNode(cfg)
		return p, 0, err
	case cmd == "disk" || cmd == "pool" || cmd == "pg":
		return nil, runAdmin(args, stdin, stdout, stderr), nil
	case cmd == "inspect":
		return nil, runInspect(args[1:], stdout, stderr), nil
	case cmd == "volume":
		return nil, runVolume(args, stdout, stderr), nil
	case cmd == "status":
		return nil, runStatus(args[1:], stdout, stderr), nil
	case cmd == "exporter":
		return nil, runExporter(args[1:], stderr), nil
	case cmd == "ui":
		return nil, runUI(args[1:], stdout, stderr), nil
	case cmd == "audit":
		return nil, runAudit(args[1:], stdout, stderr), nil
	case cmd == "explain":
		return nil, runExplain(args[1:], stdout, stderr), nil
	case cmd == "support-bundle":
		return nil, runBundle(args[1:], stdout, stderr), nil
	case cmd == "debug":
		return nil, runDebug(args[1:], stdout, stderr), nil
	case cmd == "facts":
		return nil, runFacts(args[1:], stdout, stderr), nil
	case cmd == "csi":
		return nil, runCSI(args[1:], stderr), nil
	case cmd == "meta":
		return nil, runMeta(args, stdin, stdout, stderr), nil
	case cmd == "upgrade":
		return nil, runUpgrade(args[1:], stdout, stderr), nil
	case cmd == "holder":
		return nil, runHolder(args[1:], stderr), nil
	}
	usage(stderr)
	return nil, ops.ExitUsage, nil
}

func exitStatus(err error) int {
	if errors.Is(err, meta.ErrDeleted) {
		return exitDeleted
	}
	return 1
}

func parseCtl(args []string) (ctlConfig, error) {
	var cfg ctlConfig
	fs := newFlagSet("ctl", flag.ContinueOnError)
	node := fs.Uint("node", 0, "this voter's node ID, one of -voters")
	voters := fs.String("voters", "", "the group's voters as node=host:port, comma-separated: their addresses, and the group's configuration at the voter's first start alone")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	listen := fs.String("listen", "", "the address to take connections on (default: this voter's address in -voters)")
	fs.StringVar(&cfg.Disk, "disk", "", "the file the group's log lives in")
	fs.BoolVar(&cfg.Format, "format", false, "create the disk file and format it, as at a voter's first start; a file already holding a log is opened, one whose first 64 MiB read as zeros made again, any other refused")
	fs.BoolVar(&cfg.Join, "join", false, "with -format, make the log with no configuration, as a voter `rock-solid meta replace-voter` added to a running group, whose leader brings it in")
	fs.Int64Var(&cfg.DiskBytes, "disk-bytes", 1<<30, "the size of the disk file -format creates, 512 MiB or more")
	fs.Int64Var(&cfg.Memory, "memory", 0, "the daemon's memory budget in MiB, which GOMEMLIMIT is held at less the slabs mapped outside the Go heap; 0 leaves GOMEMLIMIT alone")
	fs.StringVar(&cfg.Admin, "admin", "", "the address of the admin port, which answers GET /facts, /rings and /recorder from this daemon's own state, and /debug/pprof/profile, its CPU profile; empty for none")
	fs.Uint64Var(&cfg.MaxReplayBytes, "max-replay-bytes", disklog.DefaultConfig().MaxReplayBytes, "the bytes of log records after the last checkpoint that begin the next, at most what the disk holds (111 MiB of 512 MiB, 239 MiB of 1 GiB, none under 512 MiB; a refusal names the most); a restart replays at most twice this")
	cfg.Recorder.flags(fs)
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if err := cfg.Recorder.check(); err != nil {
		return cfg, err
	}
	cfg.Recorder.place(*node)
	cfg.Flags = flagsOf(fs)
	if *node >= firstClientNode {
		return cfg, fmt.Errorf("-node %d is not below %d: a voter's ID is below the client daemons'", *node, firstClientNode)
	}
	if cfg.Group == math.MaxUint64 {
		return cfg, errors.New("-group leaves no ID for the first data group, the next one")
	}
	if cfg.Memory < 0 || cfg.Memory >= 1<<43 {
		return cfg, fmt.Errorf("-memory %d MiB is not 0 or a budget", cfg.Memory)
	}
	cfg.Node = uint32(*node)
	var err error
	if cfg.Voters, err = parseAddrs("-voters", *voters); err != nil {
		return cfg, err
	}
	i := slices.IndexFunc(cfg.Voters, func(v voter) bool { return v.Node == cfg.Node })
	switch {
	case i < 0:
		return cfg, fmt.Errorf("-node %d is not one of -voters", cfg.Node)
	case cfg.Disk == "":
		return cfg, errors.New("-disk names no file")
	case cfg.Join && !cfg.Format:
		return cfg, errors.New("-join formats a new log: it needs -format")
	case *listen == "":
		cfg.Listen = cfg.Voters[i].Addr
	default:
		ap, err := netip.ParseAddrPort(*listen)
		if err != nil {
			return cfg, fmt.Errorf("-listen: %w", err)
		}
		cfg.Listen = ap
	}
	if held, _ := holdsLog(cfg.Disk); cfg.Format && !held {
		return cfg, replayFits(cfg.MaxReplayBytes, uint64(cfg.DiskBytes))
	}
	return cfg, nil
}

// parseHolder is `rock-solid holder`'s socket, or "" and the exit code for a command line it cannot parse.
func parseHolder(args []string, stderr io.Writer) (string, int) {
	fs := newFlagSet("holder", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sock := fs.String("socket", "", "the Unix socket daemons hand descriptors to")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || *sock == "" {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid holder --socket path")
		}
		return "", ops.ExitUsage
	}
	return *sock, 0
}

// flagsOf is the value of each of fs's flags.
func flagsOf(fs *flag.FlagSet) []ops.Flag {
	var fl []ops.Flag
	fs.VisitAll(func(f *flag.Flag) { fl = append(fl, ops.Flag{Name: f.Name, Value: f.Value.String()}) })
	return fl
}

// ctlMaxPiece is the largest piece of a voter's tree, which its log's largest blob must hold.
const ctlMaxPiece = 64 << 10

// ctlLog is the log settings of a voter whose -max-replay-bytes is maxReplayBytes.
func ctlLog(maxReplayBytes uint64) disklog.Config {
	lc := disklog.DefaultConfig()
	lc.NoTrim, lc.MaxReplayBytes = true, maxReplayBytes
	return lc
}

// replayFits refuses a -max-replay-bytes above mostReplay's for a disk of diskBytes.
func replayFits(maxReplayBytes, diskBytes uint64) error {
	most, err := mostReplay(diskBytes)
	switch {
	case err != nil:
		return err
	case most == 0:
		least := sort.Search(1<<20, func(mib int) bool { m, err := mostReplay(uint64(mib) << 20); return err == nil && m != 0 })
		return fmt.Errorf("-disk-bytes %d is too small for a voter's log: it needs %d MiB or more", diskBytes, least)
	case maxReplayBytes == 0 || maxReplayBytes > most:
		return fmt.Errorf("-max-replay-bytes %d does not fit a disk of %d bytes: at most %d does", maxReplayBytes, diskBytes, most)
	}
	return nil
}

// mostReplay is the largest max_replay_bytes, in whole blocks, whose voter log a disk of diskBytes
// has room for: outside the reserve, sized for a checkpoint of up to twice it and the merge steps,
// the log fills up to two replay windows and its lanes' open segments with nothing a cleaner frees.
// It is 0 when the disk's segments are too small for a blob of the voter tree's largest piece.
func mostReplay(diskBytes uint64) (uint64, error) {
	g, err := disklog.GeometryFor(diskBytes)
	if err != nil {
		return 0, fmt.Errorf("-disk-bytes %d: %w", diskBytes, err)
	}
	if disklog.MaxBlobFor(ctlLog(0), g) < ctlMaxPiece {
		return 0, nil
	}
	fits := func(r uint64) bool {
		lc := ctlLog(r)
		workers, _ := disklog.MergeWorkers(lc.MergeWorkers)
		reserve := uint64(disklog.ReserveSegments(r, lc.CompactionStepBytes, workers, g.SegmentBlocks))
		return reserve+disklog.RoomSegments(r, g.SegmentBlocks) < uint64(g.SegmentCount)-1
	}
	blocks := sort.Search(int(diskBytes/core.BlockSize), func(b int) bool { return !fits(uint64(b+1) * core.BlockSize) })
	return uint64(blocks) * core.BlockSize, nil
}

// holdsLog reports whether block 0 of the file or the superblock copy its size places holds a superblock.
func holdsLog(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return false, err
	}
	at := []int64{0}
	if g, err := disklog.GeometryFor(uint64(st.Size())); err == nil {
		at = append(at, int64(g.SuperblockCopyLBA())*core.BlockSize)
	}
	b := make([]byte, core.BlockSize)
	for _, off := range at {
		n, err := f.ReadAt(b, off)
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		if _, err := disklog.DecodeSuperblock(b[:n]); err == nil {
			return true, nil
		}
	}
	return false, nil
}

// firstNonZero is the place of the first byte in the file's first disklog.StartBytes that is not zero, or -1.
func firstNonZero(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, 1<<20)
	for off := int64(0); off < disklog.StartBytes; off += int64(len(b)) {
		n, err := f.ReadAt(b, off)
		if i := disklog.FirstNonZero(b[:n]); i >= 0 {
			return off + int64(i), nil
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	return -1, nil
}

// daemonNodes bounds every daemon's node ID; the command line draws its own above it, so it never
// takes a daemon's.
const daemonNodes = 1 << 31

// firstClientNode bounds the node IDs of voters and of storage and meta daemons (core.ClientNode).
const firstClientNode = core.FirstClientNode

// parseAddrs parses s, node=host:port pairs separated by commas, each node above 0, below
// daemonNodes and named once.
func parseAddrs(name, s string) ([]voter, error) {
	var vs []voter
	for _, v := range strings.Split(s, ",") {
		id, addr, ok := strings.Cut(v, "=")
		n, err := strconv.ParseUint(id, 10, 32)
		if !ok || err != nil || n == 0 || n >= daemonNodes {
			return nil, fmt.Errorf("%s: %q is not node=host:port with a node above 0 and below %d", name, v, uint64(daemonNodes))
		}
		ap, err := netip.ParseAddrPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%s: %q: %w", name, v, err)
		}
		if slices.ContainsFunc(vs, func(x voter) bool { return x.Node == uint32(n) }) {
			return nil, fmt.Errorf("%s: node %d named twice", name, n)
		}
		vs = append(vs, voter{Node: uint32(n), Addr: ap})
	}
	return vs, nil
}

// devices is the -device flag, given once per device.
type devices []string

func (d *devices) String() string     { return strings.Join(*d, ",") }
func (d *devices) Set(s string) error { *d = append(*d, s); return nil }

func parseNode(args []string) (nodeConfig, error) {
	var cfg nodeConfig
	fs := newFlagSet("node", flag.ContinueOnError)
	node := fs.Uint("node", 0, "this node's ID, above 0 and no voter's")
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	listen := fs.String("listen", "", "the address of the node's first loop; device k's loop listens on its port plus k; port 0 on role client, which nothing dials, takes any")
	peers := fs.String("peers", "", "the storage nodes as node=host:port, comma-separated, each its first loop's address; this node's own entry, if named, must be its -listen")
	fs.Var((*devices)(&cfg.Devices), "device", "a device of the node, by a path that names the drive at every start, such as its /dev/disk/by-id link; given once per device")
	fs.StringVar(&cfg.Class, "class", "ssd", "the class of the node's devices")
	fs.Int64Var(&cfg.Memory, "memory", 0, "the daemon's memory budget in MiB, which GOMEMLIMIT is held at less the slabs mapped outside the Go heap; 0 leaves GOMEMLIMIT alone")
	role := fs.String("role", "storage", "storage, holding PG members and metadata, meta, holding metadata alone, or client, holding a client session and no device")
	fs.StringVar(&cfg.Admin, "admin", "", "the address of the admin port, which answers GET /facts, /rings and /recorder from this daemon's own state, and /debug/pprof/profile, its CPU profile; empty for none")
	mount := fs.String("mount", "", "a volume to mount through FUSE as volume:path, such as 1:/mnt/vol1")
	fs.StringVar(&cfg.Holder, "holder", "", "the socket of the descriptor holder (rock-solid holder) that keeps the mount's descriptors across restarts; empty for none")
	fs.BoolVar(&cfg.AdoptOlderState, "adopt-older-state", false, "on a rollback, adopt a mount whose newest state is a later release's from the copy before it, losing what that release's last write recorded (revalidations a resume dropped, files opened, locks taken); give it once, then remove it")
	cfg.Recorder.flags(fs)
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if err := cfg.Recorder.check(); err != nil {
		return cfg, err
	}
	cfg.Recorder.place(*node)
	cfg.Flags = flagsOf(fs)
	if *mount != "" {
		v, path, ok := strings.Cut(*mount, ":")
		id, err := strconv.ParseUint(v, 10, 32)
		if !ok || err != nil || id == 0 || !filepath.IsAbs(path) {
			return cfg, fmt.Errorf("-mount %q is not volume:path with a volume above 0 and an absolute path", *mount)
		}
		cfg.Mount, cfg.MountPath = uint32(id), filepath.Clean(path)
	}
	if *role != "storage" && *role != "meta" && *role != "client" {
		return cfg, fmt.Errorf("-role %q is not storage, meta or client", *role)
	}
	cfg.MetaOnly, cfg.Client = *role == "meta", *role == "client"
	if !cfg.Client && *node >= firstClientNode {
		return cfg, fmt.Errorf("-node %d is not below %d: a %s node's ID is below the client daemons'", *node, firstClientNode, *role)
	}
	if *node >= daemonNodes {
		return cfg, fmt.Errorf("-node %d is not below %d, where a daemon's node lies", *node, daemonNodes)
	}
	if cfg.Group == math.MaxUint64 {
		return cfg, errors.New("-group leaves no ID for the first data group, the next one")
	}
	if cfg.Memory < 0 || cfg.Memory >= 1<<43 {
		return cfg, fmt.Errorf("-memory %d MiB is not 0 or a budget", cfg.Memory)
	}
	cfg.Node = uint32(*node)
	var err error
	if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
		return cfg, err
	}
	if *peers != "" {
		if cfg.Peers, err = parseAddrs("-peers", *peers); err != nil {
			return cfg, err
		}
	}
	if cfg.Listen, err = netip.ParseAddrPort(*listen); err != nil {
		return cfg, fmt.Errorf("-listen: %w", err)
	}
	if i := slices.IndexFunc(cfg.Peers, func(v voter) bool { return v.Node == cfg.Node }); i >= 0 {
		if cfg.Peers[i].Addr != cfg.Listen {
			return cfg, fmt.Errorf("-peers names node %d at %s, not its -listen %s", cfg.Node, cfg.Peers[i].Addr, cfg.Listen)
		}
		cfg.Peers = slices.Delete(cfg.Peers, i, i+1)
	}
	named := func(n uint32) bool {
		return slices.ContainsFunc(append(slices.Clone(cfg.Ctls), cfg.Peers...), func(v voter) bool { return v.Node == n })
	}
	switch {
	case cfg.Node == 0 || named(cfg.Node):
		return cfg, fmt.Errorf("-node %d is 0, a voter or a peer", cfg.Node)
	case slices.ContainsFunc(cfg.Peers, func(v voter) bool {
		return slices.ContainsFunc(cfg.Ctls, func(c voter) bool { return c.Node == v.Node })
	}):
		return cfg, errors.New("-peers names a voter")
	case len(cfg.Devices) == 0 && !cfg.Client:
		return cfg, errors.New("no -device")
	case len(cfg.Devices) != 0 && cfg.Client:
		return cfg, errors.New("a -device on role client")
	case len(slices.Compact(slices.Sorted(slices.Values(cfg.Devices)))) != len(cfg.Devices):
		return cfg, errors.New("a -device is named twice")
	case int(cfg.Listen.Port())+len(cfg.Devices) > 65535 || cfg.Listen.Port() == 0 && !cfg.Client:
		return cfg, fmt.Errorf("-listen: port %d leaves no port for each device's loop", cfg.Listen.Port())
	}
	return cfg, nil
}
