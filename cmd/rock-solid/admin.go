package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// adminConfig is where an operator's command goes: the control-plane group's voters, the group,
// and how long to keep trying.
// For disk failed, Out is its output, text or json, and Nodes and AdminPort where it reads the
// nodes' facts from beside the voters' hosts.
type adminConfig struct {
	Ctls             []voter
	Group            uint64
	Timeout          time.Duration
	Out              string
	Nodes, AdminPort string
	Yes              bool
}

// attemptWait is how long the command line waits on one voter before it sends the command again,
// to the next voter.
const attemptWait = 5 * time.Second

const adminUsage = `usage:
  rock-solid disk lost <disk> -ctl node=host:port,... [-yes]  declare a down disk lost for good, after a confirm -yes skips
  rock-solid disk drain <disk> -ctl node=host:port,...     move every PG member off a disk
  rock-solid disk undrain <disk> -ctl node=host:port,... [-dry-run]  end a disk's drain, take it back if it is out of use, and reset its flicker count
  rock-solid disk remove <disk> -ctl node=host:port,...    remove a drained disk, or an empty one no pool takes
  rock-solid disk failed -ctl node=host:port,... [-o text|json] [-nodes admin addrs] [-admin-port port]
                                                           list the devices nodes left failed at start, with each one's path and reason
  rock-solid pool <pool> -ctl node=host:port,... [settings] create or change a pool
  rock-solid pg give-up <pool> <pg> -ctl node=host:port,... [-yes]  give up what a PG's lost disks alone held, after a confirm -yes skips
  rock-solid pg edit <pool> <pg> <disk,...> -ctl node=host:port,...    reorder a PG's members, primary first, unpinned
  rock-solid pg pin <pool> <pg> [<disk,...>] -ctl node=host:port,...   pin a PG, in that order if given
  rock-solid pg unpin <pool> <pg> -ctl node=host:port,...              unpin a PG`

// runAdmin runs an operator's command line, args after the program's name, and returns its exit
// code: 0 once the command took effect, 1 when the leader refused it, none answered or the operator
// did not confirm it, ops.ExitUsage for a command line that does not parse.
func runAdmin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return adminWith(func(cfg adminConfig, a *meta.Admin) (meta.AdminAnswer, error) { return sendAdmin(cfg, a, nil) }, args, stdin, stdout, stderr)
}

// adminWith is runAdmin sending through send, which tests stand in for.
func adminWith(send func(adminConfig, *meta.Admin) (meta.AdminAnswer, error), args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	a, cfg, err := parseAdmin(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n%s\n", err, adminUsage)
		return ops.ExitUsage
	}
	var unfound uint32
	var says []uint32
	if a.Op == meta.AdminGiveUp {
		an, err := send(cfg, &meta.Admin{Op: meta.AdminPG, Pool: a.Pool, PG: a.PG})
		if err == nil && an.Refused != "" {
			err = refusal(an.Refused)
		}
		if err != nil {
			printFailure(stderr, err)
			return 1
		}
		a.Interval, unfound, says = an.GiveUp.Interval, an.Unfound, an.GiveUp.Hear
	}
	if a.Op == meta.AdminLost || a.Op == meta.AdminGiveUp {
		printLoss(stdout, &a, unfound, says)
		if err := confirm(stdin, stdout, cfg.Yes); err != nil {
			printFailure(stderr, err)
			return 1
		}
	}
	an, err := send(cfg, &a)
	an.Unfound = unfound
	switch {
	case err != nil:
		printFailure(stderr, err)
		return 1
	case an.Refused != "":
		printFailure(stderr, refusal(an.Refused))
		return 1
	}
	if a.Op == meta.AdminFailed {
		printFailed(stdout, cfg, an.Failed)
		return 0
	}
	printDone(stdout, &a, &an)
	return 0
}

// printFailed prints the failed devices the leader lists, each with the path and reason its node's
// facts give, read from -nodes, ROCK_SOLID_NODES or the saved node list, and the voters' hosts.
func printFailed(stdout io.Writer, cfg adminConfig, failed []meta.FailedDevice) {
	var d ops.DiskFailed
	for _, f := range failed {
		d.Devices = append(d.Devices, ops.FailedDevice{Node: f.Node, Device: f.Device})
	}
	var reads []ops.Read
	if len(failed) > 0 {
		c := collector{cluster: "default", nodes: cfg.Nodes, port: cfg.AdminPort, kubectl: "none", timeout: 3 * time.Second}
		for _, v := range cfg.Ctls {
			c.seeds = append(c.seeds, net.JoinHostPort(v.Addr.Addr().String(), cfg.AdminPort))
		}
		reads = c.discover(nil)
	}
	d.Describe(reads)
	if cfg.Out == "json" {
		b, _ := json.MarshalIndent(&d, "", "  ")
		_, _ = fmt.Fprintf(stdout, "%s\n", b)
		return
	}
	_, _ = fmt.Fprint(stdout, d.Text())
}

// startingError is a failure that clears by itself while the cluster starts.
type startingError struct{ error }

func (e startingError) Unwrap() error { return e.error }

// refusal is the leader's refusal, a startingError when it says a node or a drive has yet to join, or
// a node to report a disk's size to a new leader.
func refusal(refused string) error {
	err := errors.New("refused: " + refused)
	if strings.Contains(refused, "has joined yet") || strings.Contains(refused, meta.ErrSizeUnknown.Error()) || drivesPending(refused) {
		return startingError{err}
	}
	return err
}

// drivesPending reports whether refused is a pool's for drives that have or may have yet to join, which can take minutes: it says
// itself what to do.
func drivesPending(refused string) bool {
	return strings.Contains(refused, meta.ErrDrivesPending.Error()) || strings.Contains(refused, meta.ErrNodesUnheard.Error())
}

// notLeader is why voter did not take the command: it names another node as leader, or knows none.
func notLeader(voter uint32, leader core.NodeID, known bool) error {
	if known {
		return fmt.Errorf("voter %d is not the leader, node %d is", voter, leader.Node)
	}
	return startingError{fmt.Errorf("voter %d is not the leader and knows none", voter)}
}

// printFailure prints err; one that clears as the cluster starts reads as waiting, not as a
// failure, and the command's exit status stays 1.
func printFailure(stderr io.Writer, err error) {
	switch {
	case errors.As(err, &startingError{}) && drivesPending(err.Error()):
		_, _ = fmt.Fprintf(stderr, "rock-solid: waiting: %v\n", err)
		return
	case errors.As(err, &startingError{}):
		_, _ = fmt.Fprintf(stderr, "rock-solid: waiting: %v; the cluster is still starting, so run the command again in a few seconds\n", err)
		return
	}
	_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
}

// printLoss prints what disk lost or pg give-up, command a, gives up for good; for a give-up, unfound is the chunks its PG's
// primary reports unfound in the interval it gives up, and says the disk of that primary or, with none unfound, the disks that
// answered its peering as past a lost record.
func printLoss(stdout io.Writer, a *meta.Admin, unfound uint32, says []uint32) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(stdout, format+"\n", args...) }
	if a.Op == meta.AdminLost {
		p("disk %d is declared lost for good: the cluster refuses its log from then on, and a chunk only it held stays unfound until pg give-up reverts it", a.Disk)
		return
	}
	p("PG %d.%d interval %d is given up.", a.Pool, a.PG, a.Interval)
	if unfound > 0 {
		p("- Its primary reports %d chunks unfound. Each goes back to the newest version a disk left holds, or is dropped and reads as zeros where none holds any.", min(unfound, chunkstore.MaxReportUnfound))
		from := "the PG's primary"
		if len(says) > 0 {
			from = fmt.Sprintf("%s, the PG's primary", diskList(says))
		}
		p("- The data of a chunk is kept from %s. Where that disk does not hold the version, it is kept from another member that does. The other members' copies are replaced by it.", from)
		p("- A chunk kept so may mix old and new blocks, and its reads then show no error: check the files the chunks belong to.")
		if unfound > chunkstore.MaxReportUnfound {
			p("- The other %d chunks stay unfound for another give-up.", unfound-chunkstore.MaxReportUnfound)
		}
		return
	}
	p("- Afterwards a chunk may read old data, or zeros, with no error, and nothing can name that chunk: check all files of the PG.")
	if len(says) > 0 {
		p("- These disks cannot say what the PG keeps: %s. Either a record of their own log is unreadable, or a storage machine was paused through a metadata restore and they may have logged a purge of data it brought back. If no other disk can say, the PG goes on with what they hold: a chunk the restore brought back may then be gone and read as zeros, or be an older version.", diskList(says))
	}
	p("- A write that only disks declared lost held is gone. A write that no client was ever told was safe, and that the PG had dropped, may show again.")
	p("- A second pg give-up may be needed: a chunk that a disk holds but cannot prove complete reads as an error until then.")
}

// printDone prints what command a, answered an, did; for a give-up, an.Unfound is the chunks its PG's primary reported
// unfound before it.
func printDone(stdout io.Writer, a *meta.Admin, an *meta.AdminAnswer) {
	switch a.Op {
	case meta.AdminLost:
		_, _ = fmt.Fprintf(stdout, "disk %d declared lost\n", a.Disk)
	case meta.AdminRemove:
		_, _ = fmt.Fprintf(stdout, "disk %d removed\n", a.Disk)
	case meta.AdminDrain:
		_, _ = fmt.Fprintf(stdout, "disk %d draining\n", a.Disk)
	case meta.AdminUndrain:
		if a.DryRun {
			_, _ = fmt.Fprint(stdout, "dry run: ")
		}
		_, _ = fmt.Fprintln(stdout, cmp.Or(an.Did, fmt.Sprintf("disk %d: no longer draining", a.Disk)))
	case meta.AdminPool:
		_, _ = fmt.Fprintf(stdout, "pool %d set\n", a.Pool)
	case meta.AdminEdit:
		pin := "unpinned"
		if a.Pin {
			pin = "pinned"
		}
		_, _ = fmt.Fprintf(stdout, "PG %d.%d %s\n", a.Pool, a.PG, pin)
	case meta.AdminGiveUp:
		g := an.GiveUp
		switch {
		case g.All && g.Drop:
			_, _ = fmt.Fprintf(stdout, "PG %d.%d interval %d given up, every chunk reverted\n", a.Pool, a.PG, g.Interval)
		case g.All:
			_, _ = fmt.Fprintf(stdout, "PG %d.%d interval %d given up, every chunk kept as the disks left hold it\n", a.Pool, a.PG, g.Interval)
			if len(g.Hear) > 0 {
				_, _ = fmt.Fprintf(stdout, "it now waits to hear from every disk left, %s, as each may hold the only copy of a write: explain pg %d.%d names the disks still silent: bring them back, or if one is off and lost for good run rock-solid disk lost with its number, then this command again\n", diskList(g.Hear), a.Pool, a.PG)
			}
		default:
			_, _ = fmt.Fprintf(stdout, "PG %d.%d interval %d given up, %d chunks reverted\n", a.Pool, a.PG, g.Interval, len(g.Chunks))
		}
		for _, c := range g.Chunks {
			_, _ = fmt.Fprintf(stdout, "chunk %d/%#x/%d reverted\n", c.Volume, c.Inode, c.Index)
		}
		if g.Drop {
			_, _ = fmt.Fprintf(stdout, "a reverted chunk keeps one disk's copy at the newest version a member left holds, or is dropped where none holds any: explain pg %d.%d after the next peering shows any still unfound\n", a.Pool, a.PG)
		}
		if n := len(g.Chunks); !g.All && int(an.Unfound) > n {
			_, _ = fmt.Fprintf(stdout, "%d more chunks stay unfound: give up again\n", int(an.Unfound)-n)
		}
	}
}

func diskList(ds []uint32) string {
	var names []string
	for _, d := range ds {
		names = append(names, fmt.Sprintf("disk %d", d))
	}
	return strings.Join(names, ", ")
}

// parseAdmin parses `disk lost|remove|drain|undrain <disk>`, `disk failed`, `pool <pool> [settings]`, `pg give-up <pool> <pg>`,
// `pg edit <pool> <pg> <disks>`, `pg pin <pool> <pg> [<disks>]` or `pg unpin <pool> <pg>` with the flags that say where the command goes, before or after the positional arguments.
func parseAdmin(args []string) (meta.Admin, adminConfig, error) {
	var a meta.Admin
	var cfg adminConfig
	fs := newFlagSet("rock-solid", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "how long to keep trying the voters")
	fs.StringVar(&cfg.Out, "o", "text", "disk failed's output: text or json")
	fs.StringVar(&cfg.Nodes, "nodes", "", "disk failed: comma-separated admin addresses to read the nodes' facts from, in place of ROCK_SOLID_NODES and the saved list")
	fs.StringVar(&cfg.AdminPort, "admin-port", "9400", "disk failed: the admin port of the voters' hosts and of a -nodes address given without one")
	pool := poolFlags(fs)
	fs.BoolVar(&a.DryRun, "dry-run", false, "disk undrain: print what it would do alone")
	fs.BoolVar(&cfg.Yes, "yes", false, "disk lost and pg give-up: skip the confirm")
	pos, err := parseMixed(fs, args)
	if err != nil {
		return a, cfg, err
	}
	if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
		return a, cfg, err
	}
	pooled, listed := false, false
	fs.Visit(func(f *flag.Flag) {
		pooled = pooled || pool.names[f.Name]
		listed = listed || f.Name == "o" || f.Name == "nodes" || f.Name == "admin-port"
	})
	if cfg.Out != "text" && cfg.Out != "json" {
		return a, cfg, fmt.Errorf("-o %q is neither text nor json", cfg.Out)
	}
	number := func(s string) (uint32, error) {
		n, err := strconv.ParseUint(s, 10, 32)
		if err != nil || n == 0 {
			return 0, fmt.Errorf("%q is not a number above 0", s)
		}
		return uint32(n), nil
	}
	switch {
	case len(pos) == 3 && pos[0] == "disk" && diskOps[pos[1]] != 0 && !pooled:
		a.Op = diskOps[pos[1]]
		a.Disk, err = number(pos[2])
	case len(pos) == 2 && pos[0] == "disk" && pos[1] == "failed" && !pooled:
		a.Op = meta.AdminFailed
	case len(pos) == 2 && pos[0] == "pool":
		a.Op = meta.AdminPool
		var id uint32
		id, err = number(pos[1])
		a.Pool = core.PoolID(id)
		if err == nil {
			a.Spec, err = pool.spec(fs)
		}
	case (len(pos) == 4 || len(pos) == 5) && pos[0] == "pg" && !pooled && pgOps[pos[1]].args[len(pos)-4]:
		a.Op, a.Pin = pgOps[pos[1]].op, pos[1] == "pin"
		var id uint32
		id, err = number(pos[2])
		a.Pool = core.PoolID(id)
		if err == nil {
			var n uint64
			n, err = strconv.ParseUint(pos[3], 10, 32)
			a.PG = uint32(n)
			if err != nil {
				err = fmt.Errorf("PG %q is not a number", pos[3])
			}
		}
		if len(pos) == 5 && err == nil {
			for d := range strings.SplitSeq(pos[4], ",") {
				var disk uint32
				if disk, err = number(d); err != nil {
					break
				}
				a.Disks = append(a.Disks, disk)
			}
		}
	default:
		err = errors.New("no such command")
	}
	if err == nil && listed && a.Op != meta.AdminFailed {
		err = errors.New("-o, -nodes and -admin-port are for disk failed only")
	}
	if err == nil && a.DryRun && a.Op != meta.AdminUndrain {
		err = errors.New("-dry-run is for disk undrain only")
	}
	if err == nil {
		words := pos[:2]
		if a.Op == meta.AdminPool {
			words = pos[:1]
		}
		a.Audit = auditOf(words, args)
	}
	return a, cfg, err
}

// auditOf is the audit entry of the command named by words, read now, args being its command line
// from its first word, flags anywhere: the arguments are the line less the command's words.
func auditOf(words, args []string) meta.AuditInfo {
	rest := slices.Clone(args)
	for _, w := range words {
		if i := slices.Index(rest, w); i >= 0 {
			rest = slices.Delete(rest, i, i+1)
		}
	}
	return meta.AuditInfo{At: uint64(time.Now().Unix()), Command: strings.Join(words, " "), Args: strings.Join(rest, " "), Operator: operator("none")}
}

// diskOps are the commands on one disk, by name.
var diskOps = map[string]meta.AdminOp{"lost": meta.AdminLost, "remove": meta.AdminRemove, "drain": meta.AdminDrain, "undrain": meta.AdminUndrain}

// pgOps are the commands on one PG, by name, each with whether it takes no disk list and a disk list after the PG.
var pgOps = map[string]struct {
	op   meta.AdminOp
	args [2]bool
}{"give-up": {meta.AdminGiveUp, [2]bool{true, false}}, "edit": {meta.AdminEdit, [2]bool{false, true}},
	"pin": {meta.AdminEdit, [2]bool{true, true}}, "unpin": {meta.AdminEdit, [2]bool{true, false}}}

// parseMixed parses fs over args, whose positional arguments may come before, between or after the
// flags, and returns the positional ones.
func parseMixed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if args = fs.Args(); len(args) == 0 {
			return pos, nil
		}
		pos, args = append(pos, args[0]), args[1:]
	}
}

// poolSettings are the pool command's flags, one per pool setting.
type poolSettings struct {
	preset                                                  *string
	replicas, minLive, data, parity, maxPerDomain, writeLim *int
	flickerLimit                                            *uint
	flickerWindow                                           *time.Duration
	pgCount                                                 *uint
	encodeOnWrite, overcommit                               *bool
	sealed, domain, locality, class                         *string
	names                                                   map[string]bool
}

func poolFlags(fs *flag.FlagSet) *poolSettings {
	before := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) { before[f.Name] = true })
	p := &poolSettings{
		preset:        fs.String("preset", "", "start from a preset pool: none, rep2 or rep3"),
		replicas:      fs.Int("replicas", 0, "replicas: copies of each chunk (default 3)"),
		minLive:       fs.Int("min-live", 0, "min_live: fewest up copies a PG takes writes and reads with (default the copies, at most 2)"),
		data:          fs.Int("data", 0, "data: erasure coding's data shards; refused, not built yet"),
		parity:        fs.Int("parity", 0, "parity: erasure coding's parity shards; refused, not built yet"),
		maxPerDomain:  fs.Int("max-per-domain", 0, "max_per_domain: copies of a chunk one failure domain may hold (default 1)"),
		writeLim:      fs.Int("write-limit", 0, "write_limit: percent fill past which writes that add data are refused, above 10 (default by disk size)"),
		flickerLimit:  fs.Uint("flicker-limit", chunkstore.DefaultFlickerLimit, "flicker_limit: a disk of the pool that stalls, fails or turns slow this many times within -flicker-window is taken out of use until disk undrain takes it back; 0 for never, at most 20"),
		flickerWindow: fs.Duration("flicker-window", chunkstore.DefaultFlickerWindow*time.Minute, "flicker_window: how far back a disk's flickers count, 10m to 720h"),
		pgCount:       fs.Uint("pg-count", 0, "pg_count: placement groups the pool's data is spread over (default by disk count)"),
		encodeOnWrite: fs.Bool("encode-on-write", false, "encode_on_write: erasure coding at write time; refused, not built yet"),
		overcommit:    fs.Bool("overcommit", true, "overcommit: admit volumes whose sizes add up past the pool's capacity"),
		sealed:        fs.String("sealed", "", "sealed: how idle data is kept, replicated; ec is refused, not built yet"),
		domain:        fs.String("failure-domain", "", "failure_domain: node puts a chunk's copies on different nodes, disk only on different disks (default node)"),
		locality:      fs.String("locality", "", "locality: node keeps a one-copy pool's data on the writing node, spread places it anywhere (default node for 1 copy, else spread)"),
		class:         fs.String("disk-class", "", "disk_class: use only disks of this class, a storage node's -class"),
	}
	p.names = map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) {
		p.names[f.Name] = !before[f.Name]
	})
	return p
}

// spec is the pool spec of the settings given, over the preset's if one is: a setting not given
// stays unset, so the leader keeps the pool's or, for a new pool, takes its default.
func (p *poolSettings) spec(fs *flag.FlagSet) (chunkstore.PoolSpec, error) {
	var s chunkstore.PoolSpec
	if *p.preset != "" {
		var ok bool
		if s, ok = chunkstore.Preset(*p.preset); !ok {
			return s, fmt.Errorf("-preset %q is none of none, rep2 or rep3", *p.preset)
		}
	}
	var err error
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "replicas":
			s.Replicas = new(*p.replicas)
		case "min-live":
			s.MinLive = new(*p.minLive)
		case "data":
			s.Data = new(*p.data)
		case "parity":
			s.Parity = new(*p.parity)
		case "max-per-domain":
			s.MaxPerDomain = new(*p.maxPerDomain)
		case "write-limit":
			if *p.writeLim < 0 || *p.writeLim > math.MaxUint8 {
				err = fmt.Errorf("-write-limit %d is past a percent", *p.writeLim)
			}
			s.WriteLimit = new(uint8(*p.writeLim))
		case "flicker-limit":
			if *p.flickerLimit > chunkstore.MaxFlickers {
				err = fmt.Errorf("-flicker-limit %d is past %d, as many as the cluster remembers", *p.flickerLimit, chunkstore.MaxFlickers)
			}
			s.FlickerLimit = new(uint8(*p.flickerLimit))
		case "flicker-window":
			m := *p.flickerWindow / time.Minute
			if m < 0 || m > math.MaxUint32 || *p.flickerWindow%time.Minute != 0 {
				err = fmt.Errorf("-flicker-window %v is not whole minutes", *p.flickerWindow)
			}
			s.FlickerWindow = new(uint32(m))
		case "pg-count":
			if *p.pgCount > math.MaxUint32 {
				err = fmt.Errorf("-pg-count %d is past 32 bits", *p.pgCount)
			}
			s.PGCount = new(uint32(*p.pgCount))
		case "encode-on-write":
			s.EncodeOnWrite = new(*p.encodeOnWrite)
		case "overcommit":
			s.Overcommit = new(*p.overcommit)
		case "sealed":
			s.Sealed = *p.sealed
		case "failure-domain":
			s.FailureDomain = *p.domain
		case "locality":
			s.Locality = *p.locality
		case "disk-class":
			s.DiskClass = *p.class
		}
	})
	for _, n := range []*int{s.Replicas, s.MinLive, s.Data, s.Parity, s.MaxPerDomain} {
		if n != nil && (*n < 0 || *n > math.MaxInt32) {
			err = fmt.Errorf("a setting of %d is out of range", *n)
		}
	}
	return s, err
}

// answered is the voter that last answered as the leader of the control plane whose first voter is the key, or the one after the last a command
// gave up on: the next command starts there, not at one whose machine may be off or hang, which costs each command a wait.
var answered sync.Map

// sendAdmin sends command a to the control-plane leader and returns its answer, or for
// AdminMembership decodes the membership answering it into m. It tries the voters in turn from the one that answered last, going
// to the leader a voter names, which may be one -ctl does not, and sends the command again under the same request, which the
// leader answers once, until cfg.Timeout runs out. A fenced voter's refusal sends it to the next.
func sendAdmin(cfg adminConfig, a *meta.Admin, m *meta.Membership) (meta.AdminAnswer, error) {
	pool := core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0)
	self := core.NodeID{Node: 1<<31 | rand.Uint32()>>1}
	request := rand.Uint64() | 1
	end := time.Now().Add(cfg.Timeout)
	last, at := errors.New("no voter tried"), 0
	first := cfg.Ctls[0]
	cfg.Ctls = slices.Clone(cfg.Ctls)
	if led, ok := answered.Load(first); ok {
		cfg.Ctls = withVoters(cfg.Ctls, meta.NodeAddr(led.(voter)))
		at = slices.Index(cfg.Ctls, led.(voter))
	}
	for ; time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		v, deadline := cfg.Ctls[at], time.Now().Add(attemptWait)
		if deadline.After(end) {
			deadline = end
		}
		an, leader, known, leaderAt, err := tryAdmin(pool, cfg, v, self, request, a, m, deadline)
		switch {
		case err != nil:
			last = fmt.Errorf("voter %d at %v: %w", v.Node, v.Addr, err)
			otherFirst(cfg.Ctls, at)
		case leader == nil && strings.Contains(an.Refused, meta.ErrVoterFenced.Error()):
			last = fmt.Errorf("voter %d: %w", v.Node, refusal(an.Refused))
		case leader == nil:
			answered.Store(first, v)
			return an, nil
		default:
			last = notLeader(v.Node, *leader, known)
			n := len(cfg.Ctls)
			if cfg.Ctls = withVoters(cfg.Ctls, meta.NodeAddr{Node: leader.Node, Addr: leaderAt}); len(cfg.Ctls) > n {
				at = n
				continue
			}
			if i := slices.IndexFunc(cfg.Ctls, func(c voter) bool { return c.Node == leader.Node }); known && i >= 0 && i != at {
				at = i
				continue
			}
		}
		at = (at + 1) % len(cfg.Ctls)
	}
	answered.Store(first, cfg.Ctls[at])
	return meta.AdminAnswer{}, fmt.Errorf("no answer from the control-plane leader within %v: %w", cfg.Timeout.Round(100*time.Millisecond), last)
}

// tryAdmin sends command a to voter v and waits until deadline for its answer, the membership into
// m for AdminMembership, or for the leader the voter names instead, nil when it answered, with its address if it gives one.
func tryAdmin(pool core.BufPool, cfg adminConfig, v voter, self core.NodeID, request uint64, a *meta.Admin, m *meta.Membership, deadline time.Time) (meta.AdminAnswer, *core.NodeID, bool, netip.AddrPort, error) {
	c, err := tcp.Dial(v.Addr, v.Node, self, pool, deadline)
	if err != nil {
		return meta.AdminAnswer{}, nil, false, netip.AddrPort{}, err
	}
	defer func() { _ = c.Close() }()
	var msg core.Msg
	if err := meta.EncodeAdmin(pool, cfg.Group, request, a, &msg); err != nil {
		return meta.AdminAnswer{}, nil, false, netip.AddrPort{}, err
	}
	if err := c.Send(&msg); err != nil {
		return meta.AdminAnswer{}, nil, false, netip.AddrPort{}, err
	}
	for {
		if err := c.Recv(deadline, &msg); err != nil {
			return meta.AdminAnswer{}, nil, false, netip.AddrPort{}, err
		}
		group, kind, token, ok := meta.Peek(&msg)
		switch {
		case !ok || group != cfg.Group:
		case kind == meta.KindAdminAnswer && token == request:
			an, err := meta.DecodeAdminAnswer(pool, &msg)
			freeMsg(pool, &msg)
			return an, nil, false, netip.AddrPort{}, err
		case kind == meta.KindDisks && m != nil:
			err := meta.DecodeDisks(pool, &msg, m)
			freeMsg(pool, &msg)
			return meta.AdminAnswer{}, nil, false, netip.AddrPort{}, err
		case kind == meta.KindLeader:
			at, known, addr, err := meta.DecodeLeader(pool, &msg)
			freeMsg(pool, &msg)
			return meta.AdminAnswer{}, &at, known, addr, err
		}
		freeMsg(pool, &msg)
	}
}

func freeMsg(pool core.BufPool, m *core.Msg) {
	if m.Buf != core.NoBuf {
		pool.Free(m.Buf)
		m.Buf = core.NoBuf
	}
}
