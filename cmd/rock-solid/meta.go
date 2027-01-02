package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
)

const metaUsage = `usage:
  rock-solid meta export -to <directory> -ctl node=host:port,... -peers node=host:port,...
      write the control-plane group and every metadata group, each at one applied index, to a new
      export in the directory, verify it with the auditor's metadata checks, and keep the
      verified exports of the last 2 days, the first and the newest of each of the last -daily days
      (UTC) and the newest of each of the last -weekly weeks, naming those it removed; never write
      over an export of the same name; record its verdict in the control plane, whose status raises
      At risk once none is recorded for twice -every (24h by default, how often the export runs);
      exit 4 when it fails the checks, 1 on any other error, a verdict the control plane did not
      record included, even after failed checks
  rock-solid meta restore -from <export> -ctl node=host:port,... -peers node=host:port,... [-disks <path>,...] [-yes]
      with every storage node and client stopped: list the chunks on the stopped disks named that
      no inode of the export names, say what the restore loses and ask to confirm (-yes skips it),
      replace every metadata group with an empty one, wait (up to
      -timeout, 10m by default) for the nodes to be started again, and load the groups from the
      export, which must have verified; with -disks and no -ctl, only list the chunks, as on every
      other host of the cluster
  rock-solid meta free-lost -lists <file>,... -ctl node=host:port,... -peers node=host:port,... [-yes]
      once a restore is done: of the chunks the files list, each file the saved output of restore's
      -disks on one host, say which belong to files and volumes the restore lost, ask to confirm
      (-yes skips it), and free them, and every chunk of those volumes; what the cluster still has
      is left alone
  rock-solid meta replace-voter -node <fenced voter> -with node=host:port -ctl node=host:port,...
      replace a control-plane voter whose disk was lost, which the group fenced once it started
      again on an empty disk, with a new voter on a node ID the group never used, at that address;
      the new voter starts with -format -join, and the group's leader adds it, then drops the
      fenced one; refused while the group's configuration is changing or a voter removed while it
      ran awaits its deletion: replace one voter at a time
  rock-solid meta voter-addr -voter node=host:port -ctl node=host:port,...
      correct the address replace-voter gave a control-plane voter, mistyped or moved since: every
      voter dials it there, and at its -voters one in turn, so a replacement stuck on its new
      voter's address goes on;
      refused for a voter replace-voter did not add, whose peers dial it at their -voters`

// exportNameLayout names an export by its time, UTC, so names sort by time.
const exportNameLayout = "20060102T150405Z"

// metaConfig is a meta command's settings.
type metaConfig struct {
	volumeConfig
	To            string
	Daily, Weekly int
	Every         time.Duration
	// From, Disks, Restore and Yes are restore's: the export, the stopped disks to list chunks of,
	// that the command is restore, and to skip its confirm or free-lost's.
	From    string
	Disks   []string
	Restore bool
	Yes     bool
	// Lists is free-lost's: the saved outputs of restore's -disks.
	Lists []string
	// Replace is replace-voter's fenced voter, With the new one; Readdress is voter-addr's voter at
	// its new address.
	Replace   uint32
	With      voter
	Readdress voter
}

// runMeta runs `rock-solid meta`, args after the program's name, and returns its exit code.
func runMeta(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	cfg, err := parseMeta(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n%s\n", err, metaUsage)
		return ops.ExitUsage
	}
	if cfg.Replace != 0 {
		a := meta.Admin{Op: meta.AdminReplaceVoter, Node: cfg.Replace, Voter: meta.Replica{ID: uint64(cfg.With.Node), Node: cfg.With.Node}, Addr: cfg.With.Addr.String(),
			Audit: meta.AuditInfo{At: uint64(time.Now().Unix()), Command: "meta replace-voter", Args: strings.Join(args[2:], " "), Operator: operator("none")}}
		an, err := sendAdmin(cfg.adminConfig, &a, nil)
		if err == nil && an.Refused != "" {
			err = refusal(an.Refused)
		}
		if err != nil {
			printFailure(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "voter %d replaces voter %d in the plan: start it with -format -join\n", cfg.With.Node, cfg.Replace)
		return 0
	}
	if cfg.Readdress.Node != 0 {
		a := meta.Admin{Op: meta.AdminVoterAddr, Node: cfg.Readdress.Node, Addr: cfg.Readdress.Addr.String(),
			Audit: meta.AuditInfo{At: uint64(time.Now().Unix()), Command: "meta voter-addr", Args: strings.Join(args[2:], " "), Operator: operator("none")}}
		an, err := sendAdmin(cfg.adminConfig, &a, nil)
		if err == nil && an.Refused != "" {
			err = refusal(an.Refused)
		}
		if err != nil {
			printFailure(stderr, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "voter %d is at %s\n", cfg.Readdress.Node, cfg.Readdress.Addr)
		return 0
	}
	if cfg.Restore {
		if err := restoreMeta(cfg, stdin, stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
			return 1
		}
		return 0
	}
	if len(cfg.Lists) > 0 {
		if err := freeLost(cfg, stdin, stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
			return 1
		}
		return 0
	}
	verified, err := exportMeta(cfg, time.Now().UTC(), stdout)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
		return 1
	case !verified:
		return 4
	}
	return 0
}

func parseMeta(args []string) (metaConfig, error) {
	var cfg metaConfig
	fs := newFlagSet("rock-solid", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	peers := fs.String("peers", "", "storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "how long to keep trying each group; for restore, how long to wait for the nodes, and then for the load, 10m unless given")
	fs.StringVar(&cfg.To, "to", "", "the directory exports go to")
	fs.IntVar(&cfg.Daily, "daily", meta.ExportDailies, "how many days (UTC) to keep the first and the newest verified export of, beside all of the last 2 days")
	fs.IntVar(&cfg.Weekly, "weekly", meta.ExportWeeklies, "how many weeks to keep the newest verified export of")
	fs.DurationVar(&cfg.Every, "every", 24*time.Hour, "how often the export runs")
	fs.StringVar(&cfg.From, "from", "", "the export a restore loads")
	fs.BoolVar(&cfg.Yes, "yes", false, "restore and free-lost: skip the confirm")
	lists := fs.String("lists", "", "the files free-lost reads, each the saved output of restore's -disks on one host, comma-separated")
	disks := fs.String("disks", "", "the stopped disks to list the lost files and unnamed chunks of, comma-separated")
	replace := fs.Uint("node", 0, "the fenced voter replace-voter replaces")
	with := fs.String("with", "", "the voter replace-voter adds, as node=host:port")
	readdress := fs.String("voter", "", "the voter voter-addr corrects, at its new address, as node=host:port")
	pos, err := parseMixed(fs, args)
	if err == nil && slices.Equal(pos, []string{"meta", "replace-voter"}) {
		return parseReplace(cfg, *ctls, *replace, *with)
	}
	if err == nil && slices.Equal(pos, []string{"meta", "voter-addr"}) {
		return parseReaddress(cfg, *ctls, *readdress)
	}
	cfg.Restore = slices.Equal(pos, []string{"meta", "restore"})
	if cfg.Restore && *disks != "" {
		cfg.Disks = strings.Split(*disks, ",")
	}
	free := slices.Equal(pos, []string{"meta", "free-lost"})
	if free && *lists != "" {
		cfg.Lists = strings.Split(*lists, ",")
	}
	timed := false
	fs.Visit(func(f *flag.Flag) { timed = timed || f.Name == "timeout" })
	switch {
	case err != nil:
		return cfg, err
	case cfg.Restore && cfg.From == "":
		return cfg, errors.New("-from names no export")
	case cfg.Restore:
		if !timed {
			cfg.Timeout = 10 * time.Minute
		}
	case free && len(cfg.Lists) == 0:
		return cfg, errors.New("-lists names no file")
	case free:
	case !slices.Equal(pos, []string{"meta", "export"}):
		return cfg, errors.New("no such command")
	case cfg.To == "":
		return cfg, errors.New("-to names no directory")
	case cfg.Daily < 1 || cfg.Weekly < 0:
		return cfg, errors.New("-daily must be at least 1 and -weekly at least 0")
	case cfg.Every < time.Minute:
		return cfg, errors.New("-every must be at least a minute")
	}
	if cfg.Restore && *ctls == "" && len(cfg.Disks) > 0 {
		return cfg, nil
	}
	if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
		return cfg, err
	}
	cfg.Peers, err = parsePeers(*peers)
	return cfg, err
}

// parseReplace reads replace-voter's flags: the fenced voter, the new one at its address, and
// the voters to send the command to.
func parseReplace(cfg metaConfig, ctls string, node uint, with string) (metaConfig, error) {
	if node == 0 || node >= firstClientNode {
		return cfg, fmt.Errorf("-node %d is not a voter's node ID, above 0 and below %d", node, firstClientNode)
	}
	cfg.Replace = uint32(node)
	vs, err := parseAddrs("-with", with)
	switch {
	case err != nil:
		return cfg, err
	case len(vs) != 1 || vs[0].Node >= firstClientNode || vs[0].Node == cfg.Replace:
		return cfg, fmt.Errorf("-with %q is not one new voter, node=host:port, its node below %d", with, firstClientNode)
	}
	cfg.With = vs[0]
	cfg.Ctls, err = parseAddrs("-ctl", ctls)
	return cfg, err
}

// parseReaddress reads voter-addr's flags: the voter at its new address, and the voters to send
// the command to.
func parseReaddress(cfg metaConfig, ctls, v string) (metaConfig, error) {
	vs, err := parseAddrs("-voter", v)
	switch {
	case err != nil:
		return cfg, err
	case len(vs) != 1 || vs[0].Node >= firstClientNode:
		return cfg, fmt.Errorf("-voter %q is not one voter, node=host:port, its node below %d", v, firstClientNode)
	}
	cfg.Readdress = vs[0]
	cfg.Ctls, err = parseAddrs("-ctl", ctls)
	return cfg, err
}

// exportMeta writes an export named for now into cfg.To, verifies it and applies the retention,
// printing each group read, the verdict and what retention removed; it records the verdict in the
// control plane, whose status raises At risk while the newest export failed, and reports whether
// the export verified.
func exportMeta(cfg metaConfig, now time.Time, stdout io.Writer) (bool, error) {
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		return false, err
	}
	name := now.Format(exportNameLayout) + ".rsx"
	path := filepath.Join(cfg.To, name)
	f, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if errors.Is(err, os.ErrExist) {
		return false, fmt.Errorf("%s.tmp is there already: another export started in this second, so run this one again", path)
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(path + ".tmp"); _ = f.Close() }()
	// Checked once the .tmp is this run's, so no other run can finish the same name after the check.
	if _, err := os.Lstat(path); err == nil {
		return false, fmt.Errorf("%s is there already, made in this second or before the clock was set back, and is not written over: run the export again", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if _, err := f.WriteString(meta.ExportMagic); err != nil {
		return false, err
	}
	x := metaExporter{f: f, pool: core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0),
		self: core.NodeID{Node: 1<<31 | rand.Uint32()>>1}}
	groups := []meta.Group{{ID: cfg.Group}}
	for _, g := range m.Plans {
		if g.ID != cfg.Group {
			groups = append(groups, g)
		}
	}
	for i := range groups {
		g := &groups[i]
		var n, index uint64
		var err error
		end := time.Now().Add(cfg.Timeout)
		if g.ID == cfg.Group {
			n, index, err = x.group(g.ID, true, end, func(try exportTry) error { return x.ctlLeader(withVoters(cfg.Ctls, m.Voters...), try, end) })
		} else {
			n, index, err = x.group(g.ID, false, end, func(try exportTry) error {
				return toLeader(cfg.Peers, &m, g, end, func(_ core.BufPool, to voter, _ core.NodeID, _ uint64, deadline time.Time) (bool, error, error) {
					return try(to, deadline)
				})
			})
		}
		if err != nil {
			return false, fmt.Errorf("group %d: %w", g.ID, err)
		}
		what := ""
		if g.ID == cfg.Group {
			what = " (control plane)"
		}
		_, _ = fmt.Fprintf(stdout, "group %d%s: %d keys at index %d\n", g.ID, what, n, index)
	}
	if err := x.block(&meta.ExportBlock{Kind: meta.ExportEnd, Count: uint64(len(groups)), At: now.UnixNano()}); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return false, err
	}
	if err := syncDir(cfg.To); err != nil {
		return false, err
	}
	keys, _, findings, err := verifyExport(path)
	verdict, mark := "verified", ".verified"
	if err != nil || len(findings) > 0 {
		verdict, mark = "failed verification", ".failed"
		if err != nil {
			findings = append([]string{err.Error()}, findings...)
		}
	}
	if err := os.WriteFile(path+mark, []byte(strings.Join(append(findings, ""), "\n")), 0o644); err != nil {
		return false, err
	}
	_, _ = fmt.Fprintf(stdout, "export %s: %d keys of %d groups, %s\n", name, keys, len(groups), verdict)
	for _, l := range findings {
		_, _ = fmt.Fprintf(stdout, "  %s\n", l)
	}
	verified := mark == ".verified"
	an, rerr := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminExported, Export: meta.ExportRecord{At: uint64(now.Unix()), Every: uint64(cfg.Every / time.Second), Verified: verified}}, nil)
	if rerr == nil && an.Refused != "" {
		rerr = errors.New(an.Refused)
	}
	if rerr != nil {
		rerr = fmt.Errorf("the control plane did not record the verdict: %w", rerr)
	}
	removed, err := pruneExports(cfg.To, now, cfg.Daily, cfg.Weekly)
	if len(removed) > 0 {
		_, _ = fmt.Fprintf(stdout, "removed by retention: %s\n", strings.Join(removed, ", "))
	}
	return verified, errors.Join(rerr, err)
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}

// metaExporter writes an export's frames to f, reading groups over pool's connections as self.
type metaExporter struct {
	f    *os.File
	pool core.BufPool
	self core.NodeID
	buf  []byte
}

// exportTry sends one step to the replica at to and reports whether it sent, the answer's error
// and its own, as toLeader's try does.
type exportTry func(to voter, deadline time.Time) (bool, error, error)

func (x *metaExporter) block(b *meta.ExportBlock) error {
	var err error
	if x.buf, err = meta.AppendExportBlock(x.buf[:0], b); err != nil {
		return err
	}
	_, err = x.f.Write(x.buf)
	return err
}

// group writes group's blocks and returns its key count and index. lead has the group's leader
// answer the first step, which opens the view; the rest go to the replica that opened it. A view
// that closed, or a replica lost, starts the group again from its start in the file, until end.
func (x *metaExporter) group(group uint64, ctl bool, end time.Time, lead func(exportTry) error) (uint64, uint64, error) {
	at, err := x.f.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, 0, err
	}
	for time.Now().Before(end) {
		if err := x.f.Truncate(at); err != nil {
			return 0, 0, err
		}
		if _, err := x.f.Seek(at, io.SeekStart); err != nil {
			return 0, 0, err
		}
		r := meta.ExportRead{View: rand.Uint64()}
		var a meta.ExportAnswer
		var held voter
		step := func(to voter, deadline time.Time) (bool, error, error) {
			var err error
			a, err = x.step(to, group, &r, deadline)
			held = to
			return true, a.Err, err
		}
		if err := lead(step); err != nil {
			return 0, 0, err
		}
		if err := x.block(&meta.ExportBlock{Kind: meta.ExportGroup, Group: group, Index: a.Index, Ctl: ctl}); err != nil {
			return 0, 0, err
		}
		var n uint64
		for {
			if len(a.KVs) > 0 {
				if err := x.kvs(a.KVs); err != nil {
					return 0, 0, err
				}
				n += uint64(len(a.KVs))
				r.Start = append(slices.Clone(a.KVs[len(a.KVs)-1].Key), 0)
			}
			if !a.More {
				return n, a.Index, x.block(&meta.ExportBlock{Kind: meta.ExportGroupEnd, Count: n})
			}
			index := a.Index
			var err error
			if a, err = x.step(held, group, &r, time.Now().Add(attemptWait)); err != nil || a.Err != nil || a.Gone || a.Index != index {
				break
			}
		}
	}
	return 0, 0, fmt.Errorf("no export of the group finished within its timeout")
}

// kvs writes pairs as blocks of at most MaxExportBlock.
func (x *metaExporter) kvs(kvs []meta.KV) error {
	for len(kvs) > 0 {
		n, size := 0, 0
		for n < len(kvs) && (n == 0 || size+len(kvs[n].Key)+len(kvs[n].Value)+20 <= meta.MaxExportBlock) {
			size += len(kvs[n].Key) + len(kvs[n].Value) + 20
			n++
		}
		if err := x.block(&meta.ExportBlock{Kind: meta.ExportKVs, KVs: kvs[:n]}); err != nil {
			return err
		}
		kvs = kvs[n:]
	}
	return nil
}

// step sends r to the replica at to and returns its answer, copied out of the pool.
func (x *metaExporter) step(to voter, group uint64, r *meta.ExportRead, deadline time.Time) (meta.ExportAnswer, error) {
	c, err := tcp.Dial(to.Addr, to.Node, x.self, x.pool, deadline)
	if err != nil {
		return meta.ExportAnswer{}, err
	}
	defer func() { _ = c.Close() }()
	token := rand.Uint64()
	var msg core.Msg
	if err := meta.EncodeExportRead(x.pool, group, token, r, &msg); err != nil {
		return meta.ExportAnswer{}, err
	}
	if err := c.Send(&msg); err != nil {
		return meta.ExportAnswer{}, err
	}
	for {
		if err := c.Recv(deadline, &msg); err != nil {
			return meta.ExportAnswer{}, err
		}
		g, kind, tok, ok := meta.Peek(&msg)
		if ok && g == group && kind == meta.KindExportAnswer && tok == token {
			var a meta.ExportAnswer
			err := meta.DecodeExportAnswer(x.pool, &msg, &a)
			for i := range a.KVs {
				a.KVs[i] = meta.KV{Key: slices.Clone(a.KVs[i].Key), Value: slices.Clone(a.KVs[i].Value)}
			}
			freeMsg(x.pool, &msg)
			return a, err
		}
		freeMsg(x.pool, &msg)
	}
}

// ctlLeader has try reach the control-plane voters in turn, going to the leader a NotLeader names,
// until one answers without an error or end.
func (x *metaExporter) ctlLeader(ctls []voter, try exportTry, end time.Time) error {
	last := errors.New("no voter tried")
	for at := 0; time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		at %= len(ctls)
		v := ctls[at]
		deadline := time.Now().Add(attemptWait)
		if deadline.After(end) {
			deadline = end
		}
		_, aErr, err := try(v, deadline)
		var nl meta.NotLeader
		switch {
		case err != nil:
			last = fmt.Errorf("voter %d at %v: %w", v.Node, v.Addr, err)
			otherFirst(ctls, at)
		case errors.As(aErr, &nl):
			last = aErr
			if i := slices.IndexFunc(ctls, func(c voter) bool { return c.Node == nl.Node }); nl.Leader != 0 && i >= 0 {
				at = i
				continue
			}
		case aErr != nil:
			last = aErr
		default:
			return nil
		}
		at++
	}
	return fmt.Errorf("no answer from the control-plane leader: %w", last)
}

// readExport reads the export at path, checking its frames and their order, and hands each block
// to fn, whose KVs alias a buffer the next block reuses.
func readExport(path string, fn func(b *meta.ExportBlock) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	r := bufio.NewReaderSize(f, 1<<20)
	magic := make([]byte, len(meta.ExportMagic))
	if _, err := io.ReadFull(r, magic); err != nil || string(magic) != meta.ExportMagic {
		return fmt.Errorf("%s is no export of this release: %w", path, meta.ErrBadExport)
	}
	var o meta.ExportOrder
	var b meta.ExportBlock
	frame := make([]byte, 0, meta.MaxExportBlock+8)
	for {
		head, err := r.Peek(4)
		if errors.Is(err, io.EOF) && len(head) == 0 {
			break
		}
		n, err := meta.ExportFrameLen(head)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		frame = frame[:n]
		if _, err := io.ReadFull(r, frame); err != nil {
			return fmt.Errorf("%s cut short: %w", path, meta.ErrBadExport)
		}
		if _, err := meta.DecodeExportBlock(frame, &b); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if err := o.Feed(&b); err != nil {
			return fmt.Errorf("%s: block %c out of place: %w", path, b.Kind, err)
		}
		if err := fn(&b); err != nil {
			return err
		}
	}
	if !o.Ended() {
		return fmt.Errorf("%s has no end block: %w", path, meta.ErrBadExport)
	}
	return nil
}

// verifyExport reads the export at path whole and runs the metadata checks over it, returning its
// key count, when it was written and their findings.
func verifyExport(path string) (uint64, time.Time, []string, error) {
	var c meta.ExportCheck
	var keys uint64
	var at int64
	err := readExport(path, func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			c.Feed(kv.Key, kv.Value)
		}
		keys += uint64(len(b.KVs))
		if b.Kind == meta.ExportEnd {
			at = b.At
		}
		return nil
	})
	if err != nil {
		return keys, time.Time{}, nil, err
	}
	return keys, time.Unix(0, at).UTC(), c.Findings(), nil
}

// pruneExports removes the exports in dir, with their verdicts, that retention does not keep, and
// returns their names. It leaves alone, and out of the days and weeks it counts, an export named later than now, the
// time of the one just made, which another run is writing or a clock that was ahead named; and one
// of the last day with no verdict yet, which another run is checking.
func pruneExports(dir string, now time.Time, daily, weekly int) ([]string, error) {
	names, err := filepath.Glob(filepath.Join(dir, "*.rsx"))
	if err != nil {
		return nil, err
	}
	var runs []meta.ExportRun
	var kept []string
	for _, p := range names {
		at, err := time.Parse(exportNameLayout, strings.TrimSuffix(filepath.Base(p), ".rsx"))
		if err != nil {
			continue
		}
		_, verr := os.Stat(p + ".verified")
		_, ferr := os.Stat(p + ".failed")
		if at.After(now) || verr != nil && ferr != nil && now.Sub(at) < 24*time.Hour {
			continue
		}
		runs, kept = append(runs, meta.ExportRun{At: at.UnixNano(), Verified: verr == nil}), append(kept, p)
	}
	var removed []string
	for i, keep := range meta.ExportKeep(runs, daily, weekly) {
		if keep {
			continue
		}
		for _, suffix := range []string{"", ".verified", ".failed"} {
			if err := os.Remove(kept[i] + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return removed, err
			}
		}
		removed = append(removed, filepath.Base(kept[i]))
	}
	return removed, nil
}
