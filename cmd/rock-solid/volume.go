package main

import (
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"go.etcd.io/raft/v3"
	"google.golang.org/grpc/status"
)

const volumeUsage = `usage:
  rock-solid volume create -pool <pool> -size <bytes> [-case-index] -ctl node=host:port,... -peers node=host:port,...
      make a filesystem volume; -peers names the storage nodes by their first loop's address
  rock-solid volume show <volume>|<CSI name> -ctl node=host:port,... -peers node=host:port,...
      print a volume's record, found by its ID or the name a CSI create gave it (a PV's name),
      and the client node IDs CSI claimed for its mounts
  rock-solid volume list -ctl node=host:port,... -peers node=host:port,...
      print every volume's record, CSI name and claims; volumes it could not read are named last
  rock-solid volume resize <volume>|<CSI name> -size <bytes> -ctl node=host:port,... -peers node=host:port,...
      grow a volume to -size bytes; a volume never shrinks. On Kubernetes, edit the PVC instead`

// volumeConfig is a volume command's settings: where the control plane and the storage nodes are,
// and the record of a volume to create, or Show, the volume to print, by ID or CSI name, or List,
// or the volume to Resize to the record's size.
type volumeConfig struct {
	adminConfig
	Peers    []voter
	Volume   meta.Volume
	Show     uint32
	ShowName string
	List     bool
	Resize   bool
}

// runVolume runs `rock-solid volume create`, args after the program's name, and returns its exit
// code as runAdmin does.
func runVolume(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseVolume(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n%s\n", err, volumeUsage)
		return ops.ExitUsage
	}
	if cfg.Resize {
		if err := resizeVolume(cfg, stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
			return 1
		}
		return 0
	}
	if cfg.Show != 0 || cfg.ShowName != "" || cfg.List {
		if err := showVolumes(cfg, stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
			return 1
		}
		return 0
	}
	id, err := createVolume(cfg, time.Now().UnixNano())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "volume %d created\n", id)
	return 0
}

func parseVolume(args []string) (volumeConfig, error) {
	var cfg volumeConfig
	fs := newFlagSet("rock-solid", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	peers := fs.String("peers", "", "the storage nodes as node=host:port of their first loop, comma-separated")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "how long to keep trying")
	pool := fs.Uint("pool", 0, "the pool the volume's data goes to")
	fs.Uint64Var(&cfg.Volume.Size, "size", 0, "the volume's size in bytes")
	fs.BoolVar(&cfg.Volume.CaseIndex, "case-index", false, "keep case-folded names, for volumes shared over SMB")
	pos, err := parseMixed(fs, args)
	if err == nil && (len(pos) == 3 && (pos[1] == "show" || pos[1] == "resize") || slices.Equal(pos, []string{"volume", "list"})) {
		cfg.Resize = pos[1] == "resize"
		if cfg.Resize && cfg.Volume.Size == 0 {
			return cfg, errors.New("-size must be above 0")
		}
		switch id, perr := strconv.ParseUint(pos[len(pos)-1], 10, 32); {
		case pos[1] == "list":
			cfg.List = true
		case perr == nil && id == 0:
			return cfg, errors.New("no volume has ID 0")
		case perr == nil:
			cfg.Show = uint32(id)
		default:
			cfg.ShowName = pos[2]
		}
		if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
			return cfg, err
		}
		cfg.Peers, err = parseAddrs("-peers", *peers)
		return cfg, err
	}
	switch {
	case err != nil:
		return cfg, err
	case !slices.Equal(pos, []string{"volume", "create"}):
		return cfg, errors.New("no such command")
	case *pool == 0 || *pool > math.MaxUint32:
		return cfg, fmt.Errorf("-pool %d is not a pool ID above 0", *pool)
	case cfg.Volume.Size == 0:
		return cfg, errors.New("-size must be above 0")
	}
	cfg.Volume.Pool = core.PoolID(*pool)
	if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
		return cfg, err
	}
	cfg.Peers, err = parseAddrs("-peers", *peers)
	return cfg, err
}

// createVolume creates a volume with cfg's record and a root directory of time now, and returns
// its ID. It reads the shard map and the disks' loops from the control-plane leader until they
// place the create, sends it to the data group's leader under a replay key, sending the same Txn
// again until it is answered, and builds it again only for the ID a failed counter check answers
// with.
func createVolume(cfg volumeConfig, now int64) (uint32, error) {
	root := meta.Attr{Mode: meta.ModeDir | 0o755, Nlink: 2, Atime: now, Mtime: now, Ctime: now}
	f := meta.FS{Volume: 1, Req: &meta.Request{ID: rand.Uint64()}}
	end := time.Now().Add(cfg.Timeout)
	var m meta.Membership
	for {
		if err := f.CreateVolume(&cfg.Volume, nil, 0, &root); err != nil {
			return 0, err
		}
		g, err := placed(cfg, &m, &f.Txn, end)
		if err != nil {
			return 0, err
		}
		r, err := sendTxn(cfg.Peers, &m, g, &f.Txn, end)
		switch {
		case errors.Is(err, errUnanswered):
			return 0, fmt.Errorf("%w; volume %d may exist, and a second create would make another: rock-solid volume list shows it, its record is volume/%d/record in group %d", err, f.Volume, f.Volume, g.ID)
		case err != nil:
			return 0, err
		case r.FailedCheck == -1:
			return f.Volume, nil
		case r.FailedCheck != 0:
			return 0, fmt.Errorf("volume %d's root exists, though the volume ID counter hands out its ID", f.Volume)
		}
		next := uint64(1)
		if len(r.Actual) == 8 {
			next = binary.BigEndian.Uint64(r.Actual)
		}
		if next == 0 || next > math.MaxUint32 {
			return 0, fmt.Errorf("the volume ID counter holds %x", r.Actual)
		}
		f.Volume = uint32(next)
	}
}

// showVolumes prints the record of volume cfg.Show, of the volume CSI named cfg.ShowName, or with
// cfg.List of every volume the ID counter has handed out that still has one, each with its CSI
// name and the client node IDs claimed for its mounts. It fetches the membership once. Listing,
// each volume's read has its own deadline, and one that fails is noted after the rest.
func showVolumes(cfg volumeConfig, stdout io.Writer) error {
	end := time.Now().Add(cfg.Timeout)
	var m meta.Membership
	f := meta.FS{}
	if err := f.ReadVolume(); err != nil {
		return err
	}
	g, err := placed(cfg, &m, &f.Txn, end)
	if err != nil {
		return err
	}
	r, err := sendTxn(cfg.Peers, &m, g, &f.Txn, end)
	if err != nil {
		return err
	}
	names, err := scanVolumes(cfg.Peers, &m, meta.VolumeName, end)
	if err != nil {
		return err
	}
	claims, err := scanVolumes(cfg.Peers, &m, meta.VolumeClient, end)
	if err != nil {
		return err
	}
	named := map[uint32]string{}
	for _, kv := range names {
		var k meta.Key
		if meta.DecodeKey(kv.Key, &k) == nil && len(kv.Value) == 8 {
			named[uint32(binary.BigEndian.Uint64(kv.Value))] = string(k.Name)
		}
	}
	first, last := cfg.Show, cfg.Show
	switch {
	case cfg.ShowName != "":
		i := slices.IndexFunc(names, func(kv meta.KV) bool {
			var k meta.Key
			return meta.DecodeKey(kv.Key, &k) == nil && string(k.Name) == cfg.ShowName
		})
		if i < 0 || len(names[i].Value) != 8 {
			return fmt.Errorf("no volume is named %s", cfg.ShowName)
		}
		first = uint32(binary.BigEndian.Uint64(names[i].Value))
		last = first
	case cfg.List:
		first, last = 1, 0
		if len(r.Actual) == 8 {
			last = uint32(min(binary.BigEndian.Uint64(r.Actual)-1, math.MaxUint32))
		}
	}
	var failed []string
	var lastErr error
	// ponytail: one Txn per ID ever handed out; a scan of volume/ once there are thousands.
	for id := uint64(first); id <= uint64(last); id++ {
		b, err := readVolume(cfg, &m, uint32(id))
		switch {
		case err != nil && cfg.List:
			failed, lastErr = append(failed, strconv.FormatUint(id, 10)), err
			continue
		case err != nil:
			return err
		case b == nil && cfg.List:
			continue
		case b == nil:
			return fmt.Errorf("volume %d does not exist", id)
		}
		v, err := meta.DecodeVolume(b)
		if err != nil {
			return fmt.Errorf("volume %d: %w", id, err)
		}
		name, deleting := "", ""
		if n, ok := named[uint32(id)]; ok {
			name = " (" + n + ")"
		}
		if v.Deleting {
			deleting = ", deleting"
		}
		_, _ = fmt.Fprintf(stdout, "volume %d%s: pool %d, size %d bytes, case_index %t%s\n", id, name, v.Pool, v.Size, v.CaseIndex, deleting)
		suffix := "/" + strconv.FormatUint(id, 10)
		for _, kv := range claims {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) == nil && strings.HasSuffix(string(kv.Value), suffix) {
				_, _ = fmt.Fprintf(stdout, "  client node %d claimed for %s\n", k.ID, kv.Value)
			}
		}
	}
	if len(failed) > 0 {
		_, _ = fmt.Fprintf(stdout, "volumes %s not read: %v\n", strings.Join(failed, ", "), lastErr)
	}
	return nil
}

// resizeVolume grows volume cfg.Show, or the volume CSI named cfg.ShowName, to cfg.Volume.Size
// bytes, refusing a size below the volume's, as a volume never shrinks.
func resizeVolume(cfg volumeConfig, stdout io.Writer) error {
	end := time.Now().Add(cfg.Timeout)
	id := cfg.Show
	if cfg.ShowName != "" {
		var m meta.Membership
		f := meta.FS{}
		if err := f.ReadVolume(); err != nil {
			return err
		}
		if _, err := placed(cfg, &m, &f.Txn, end); err != nil {
			return err
		}
		names, err := scanVolumes(cfg.Peers, &m, meta.VolumeName, end)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(names, func(kv meta.KV) bool {
			var k meta.Key
			return meta.DecodeKey(kv.Key, &k) == nil && string(k.Name) == cfg.ShowName && len(kv.Value) == 8
		})
		if i < 0 {
			return fmt.Errorf("no volume is named %s", cfg.ShowName)
		}
		id = uint32(binary.BigEndian.Uint64(names[i].Value))
	}
	ctx, cancel := context.WithDeadline(context.Background(), end)
	defer cancel()
	size, err := csi.Grow(ctx, &csiCluster{cfg: csiConfig{adminConfig: cfg.adminConfig, Peers: cfg.Peers}}, id, cfg.Volume.Size)
	switch {
	case err != nil:
		return errors.New(status.Convert(err).Message())
	case size > cfg.Volume.Size:
		return fmt.Errorf("volume %d is %d bytes, more than -size %d: a volume never shrinks", id, size, cfg.Volume.Size)
	}
	_, _ = fmt.Fprintf(stdout, "volume %d is %d bytes\n", id, size)
	return nil
}

// readVolume reads volume id's record from the group m places it in, nil if it has none.
func readVolume(cfg volumeConfig, m *meta.Membership, id uint32) ([]byte, error) {
	f := meta.FS{Volume: id}
	if err := f.ReadVolume(); err != nil {
		return nil, err
	}
	g, err := target(m, 0, &f.Txn)
	if err != nil {
		return nil, err
	}
	r, err := sendTxn(cfg.Peers, m, g, &f.Txn, time.Now().Add(cfg.Timeout))
	if err != nil || r.FailedCheck == -1 {
		return nil, err
	}
	return r.Actual, nil
}

// scanVolumes reads every key under volume/{0}/ with tag.
func scanVolumes(peers []voter, m *meta.Membership, tag byte, end time.Time) ([]meta.KV, error) {
	k, err := meta.AppendKey(nil, &meta.Key{Space: meta.SpaceVolume, Tag: tag, Name: []byte{0}, ID: 1})
	if err != nil {
		return nil, err
	}
	prefix := k[:6]
	smap := meta.ShardMap{Groups: m.Plans}
	id, err := smap.RouteScan(prefix, meta.PrefixEnd(prefix))
	if err != nil {
		return nil, err
	}
	g := &m.Plans[slices.IndexFunc(m.Plans, func(g meta.Group) bool { return g.ID == id })]
	var kvs []meta.KV
	rd := meta.Read{Start: prefix, End: meta.PrefixEnd(prefix), Limit: meta.MaxScanBytes}
	for {
		var a meta.ReadAnswer
		err := toLeader(peers, m, g, end, func(pool core.BufPool, addr netip.AddrPort, self core.NodeID, token uint64, deadline time.Time) (bool, error, error) {
			var err error
			var sent bool
			a, sent, err = tryRead(pool, addr, self, g.ID, token, &rd, deadline)
			return sent, a.Err, err
		})
		if err != nil {
			return nil, err
		}
		kvs = append(kvs, a.KVs...)
		if !a.More || len(a.KVs) == 0 {
			return kvs, nil
		}
		rd.Start = append(slices.Clone(a.KVs[len(a.KVs)-1].Key), 0)
	}
}

// errNotYet is a membership that does not yet say where a create goes.
var errNotYet = errors.New("not yet known")

// placed reads the membership into m until it places t, or until end, and returns the group t routes to.
func placed(cfg volumeConfig, m *meta.Membership, t *meta.Txn, end time.Time) (*meta.Group, error) {
	for {
		if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, m); err != nil {
			return nil, err
		}
		g, err := target(m, cfg.Volume.Pool, t)
		if !errors.Is(err, errNotYet) || !time.Now().Before(end) {
			return g, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// errNoPool is a pool the control plane does not have.
var errNoPool = errors.New("does not exist")

// target is the group of m that t routes to. It refuses a pool other than 0 that m's grants do not
// hold, unless they hold none, as a control-plane leader's do until its first grant step; that, no
// shard map or a group with no voter, as one committed before its node's disk was up, wraps errNotYet.
func target(m *meta.Membership, pool core.PoolID, t *meta.Txn) (*meta.Group, error) {
	switch {
	case pool == 0:
	case len(m.Grants) == 0:
		return nil, fmt.Errorf("%w: the control plane knows no pool", errNotYet)
	case !slices.ContainsFunc(m.Grants, func(g meta.PoolGrant) bool { return g.Pool == pool }):
		return nil, fmt.Errorf("pool %d %w", pool, errNoPool)
	}
	smap := meta.ShardMap{Groups: m.Plans}
	if err := smap.CheckRanges(); err != nil {
		return nil, fmt.Errorf("%w: no shard map: %w", errNotYet, err)
	}
	id, err := smap.Route(t)
	if err != nil {
		return nil, err
	}
	g := &m.Plans[slices.IndexFunc(m.Plans, func(g meta.Group) bool { return g.ID == id })]
	if len(g.Voters) == 0 {
		return nil, fmt.Errorf("%w: group %d has no voter", errNotYet, id)
	}
	return g, nil
}

// errUnanswered is a Txn sent and never answered, which may have committed.
var errUnanswered = errors.New("sent and not answered")

// sendTxn sends t to group g's leader and returns its result, as toLeader sends.
func sendTxn(peers []voter, m *meta.Membership, g *meta.Group, t *meta.Txn, end time.Time) (meta.Result, error) {
	var r meta.Result
	err := toLeader(peers, m, g, end, func(pool core.BufPool, addr netip.AddrPort, self core.NodeID, token uint64, deadline time.Time) (bool, error, error) {
		a, sent, err := tryTxn(pool, addr, self, g.ID, token, t, deadline)
		r = a.Result
		return sent, a.Err, err
	})
	return r, err
}

// toLeader has try send a request to group g's leader. It tries g's voters in turn at the loops m
// names for their disks, each at its node's first-loop address in peers plus the loop, goes to the
// leader a NotLeader names, and has try send the same request again, under the same token, after
// a dropped answer, a lost connection or attemptWait of silence, until end; any other error the
// answer carries is returned. try returns whether it sent, the answer's error and its own.
func toLeader(peers []voter, m *meta.Membership, g *meta.Group, end time.Time, try func(pool core.BufPool, addr netip.AddrPort, self core.NodeID, token uint64, deadline time.Time) (bool, error, error)) error {
	pool := core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0)
	self := core.NodeID{Node: 1<<31 | rand.Uint32()>>1}
	token := rand.Uint64() >> 1
	last, sent := errors.New("no voter tried"), false
	for at := 0; time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		v := g.Voters[at%len(g.Voters)]
		at++
		addr, err := loopAddr(peers, m, v)
		if err != nil {
			last = err
			continue
		}
		deadline := time.Now().Add(attemptWait)
		if deadline.After(end) {
			deadline = end
		}
		out, aErr, err := try(pool, addr, self, token, deadline)
		sent = sent || out
		var nl meta.NotLeader
		switch {
		case err != nil:
			last = fmt.Errorf("replica %d of group %d at %v: %w", v.ID, g.ID, addr, err)
		case errors.As(aErr, &nl):
			last = aErr
			if i := slices.IndexFunc(g.Voters, func(r meta.Replica) bool { return r.ID == nl.Leader }); nl.Leader != 0 && i >= 0 {
				at = i
			} else {
				time.Sleep(time.Second)
			}
		case errors.Is(aErr, raft.ErrProposalDropped) || errors.Is(aErr, meta.ErrOverloaded):
			last = aErr
			at--
		case errors.Is(aErr, meta.ErrHalted):
			last = aErr
		default:
			return aErr
		}
	}
	if sent {
		return fmt.Errorf("%w by group %d's leader: %w", errUnanswered, g.ID, last)
	}
	return fmt.Errorf("no answer from group %d's leader: %w", g.ID, last)
}

// loopAddr is the address of the loop m names for voter v's disk.
func loopAddr(peers []voter, m *meta.Membership, v meta.Replica) (netip.AddrPort, error) {
	i := slices.IndexFunc(m.Disks, func(d meta.DiskAddr) bool { return d.Disk == v.Disk })
	if i < 0 {
		return netip.AddrPort{}, fmt.Errorf("disk %d of replica %d has no loop in the membership", v.Disk, v.ID)
	}
	at := m.Disks[i].At
	j := slices.IndexFunc(peers, func(p voter) bool { return p.Node == at.Node })
	if j < 0 {
		return netip.AddrPort{}, fmt.Errorf("-peers names no node %d", at.Node)
	}
	return netip.AddrPortFrom(peers[j].Addr.Addr(), peers[j].Addr.Port()+uint16(at.Loop)), nil
}

// tryTxn sends t under token to the loop at addr and waits until deadline for its answer; it
// reports whether it sent t.
func tryTxn(pool core.BufPool, addr netip.AddrPort, self core.NodeID, group, token uint64, t *meta.Txn, deadline time.Time) (meta.Answer, bool, error) {
	c, err := tcp.Dial(addr, self, pool, time.Until(deadline))
	if err != nil {
		return meta.Answer{}, false, err
	}
	defer func() { _ = c.Close() }()
	var msg core.Msg
	if err := meta.EncodeTxn(pool, group, token, t, &msg); err != nil {
		return meta.Answer{}, false, err
	}
	if err := c.Send(&msg); err != nil {
		return meta.Answer{}, true, err
	}
	for {
		if err := c.Recv(deadline, &msg); err != nil {
			return meta.Answer{}, true, err
		}
		g, kind, tok, ok := meta.Peek(&msg)
		if ok && g == group && kind == meta.KindAnswer && tok == token {
			var a meta.Answer
			err := meta.DecodeAnswer(pool, &msg, &a)
			freeMsg(pool, &msg)
			return a, true, err
		}
		freeMsg(pool, &msg)
	}
}

// tryRead sends r under token to the loop at addr and waits until deadline for its answer, whose
// keys and values it copies; it reports whether it sent r.
func tryRead(pool core.BufPool, addr netip.AddrPort, self core.NodeID, group, token uint64, r *meta.Read, deadline time.Time) (meta.ReadAnswer, bool, error) {
	c, err := tcp.Dial(addr, self, pool, time.Until(deadline))
	if err != nil {
		return meta.ReadAnswer{}, false, err
	}
	defer func() { _ = c.Close() }()
	var msg core.Msg
	if err := meta.EncodeRead(pool, group, token, r, &msg); err != nil {
		return meta.ReadAnswer{}, false, err
	}
	if err := c.Send(&msg); err != nil {
		return meta.ReadAnswer{}, true, err
	}
	for {
		if err := c.Recv(deadline, &msg); err != nil {
			return meta.ReadAnswer{}, true, err
		}
		g, kind, tok, ok := meta.Peek(&msg)
		if ok && g == group && kind == meta.KindReadAnswer && tok == token {
			var a meta.ReadAnswer
			err := meta.DecodeReadAnswer(pool, &msg, &a)
			for i := range a.KVs {
				a.KVs[i] = meta.KV{Key: slices.Clone(a.KVs[i].Key), Value: slices.Clone(a.KVs[i].Value)}
			}
			freeMsg(pool, &msg)
			return a, true, err
		}
		freeMsg(pool, &msg)
	}
}
