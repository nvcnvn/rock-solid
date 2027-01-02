package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/csi"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const csiUsage = `usage:
  rock-solid csi controller -endpoint unix:///path -ctl node=host:port,... -peers node=host:port,... -admin host:port,...
      the CSI controller service; -admin names the control-plane voters' admin ports, which GetCapacity reads
  rock-solid csi node -endpoint unix:///path -node-id <name> -mounter /path/mounter.sock
      the CSI node service, which asks the mounter for each staged volume
  rock-solid csi mounter -socket /path/mounter.sock -node-name <name> -ctl node=host:port,... -peers node=host:port,...
          [-holder /path/holder.sock -state /path/mounts.json]
      the node's mounts, each a client-role daemon (rock-solid node -role client) of its own; its
      -timeout, how long a daemon may take to mount, stays under kubelet's 2m NodeStage timeout;
      the daemons hand their descriptors to the holder (rock-solid holder), and -state names the
      staged volumes, whose daemons a restarted mounter starts again to adopt their mounts
  rock-solid csi ready -socket /path/mounter.sock | -holder /path/holder.sock -state /path/mounts.json
      exit 0 once a restart of the other client pod loses no mount, as each pod's readiness probe asks: with -socket, the
      mounter's daemons have taken every staged mount over; with -holder, this holder has every one from its daemon`

// csiConfig is a csi command's settings; which apply depends on Mode.
type csiConfig struct {
	adminConfig
	Mode     string
	Endpoint string
	Peers    []voter
	Admins   []string
	NodeID   string
	Socket   string
	Holder   string
	State    string
	// AdoptOlderState passes -adopt-older-state to each daemon.
	AdoptOlderState bool
}

func parseCSI(args []string) (csiConfig, error) {
	var cfg csiConfig
	if len(args) == 0 {
		return cfg, errors.New("no mode")
	}
	cfg.Mode = args[0]
	fs := newFlagSet("csi", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&cfg.Endpoint, "endpoint", "unix:///csi/csi.sock", "the CSI socket, unix:///path")
	ctls := fs.String("ctl", "", "the control-plane group's voters as node=host:port, comma-separated")
	peers := fs.String("peers", "", "storage nodes to dial at another address than the -listen they report, as node=host:port of their first loop, comma-separated")
	admins := fs.String("admin", "", "the control-plane voters' admin ports as host:port, comma-separated")
	fs.Uint64Var(&cfg.Group, "group", 1, "the control-plane group's ID")
	fs.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "how long a call keeps trying")
	fs.StringVar(&cfg.NodeID, "node-id", "", "the Kubernetes node's name")
	fs.StringVar(&cfg.NodeID, "node-name", "", "the Kubernetes node's name")
	fs.StringVar(&cfg.Socket, "mounter", "/var/lib/rock-solid/mounter.sock", "the mounter's socket")
	fs.StringVar(&cfg.Socket, "socket", "/var/lib/rock-solid/mounter.sock", "the mounter's socket")
	fs.StringVar(&cfg.Holder, "holder", "", "the descriptor holder's socket, which each daemon hands its mount to; empty for none")
	fs.BoolVar(&cfg.AdoptOlderState, "adopt-older-state", false, "mounter: pass -adopt-older-state to each daemon it starts (rock-solid node)")
	fs.StringVar(&cfg.State, "state", "", "the file that names the staged volumes, so a restarted mounter starts their daemons again; empty for none")
	if err := fs.Parse(args[1:]); err != nil {
		return cfg, err
	}
	if fs.NArg() != 0 {
		return cfg, fmt.Errorf("unexpected %q", fs.Args())
	}
	var err error
	if cfg.Mode == "controller" || cfg.Mode == "mounter" {
		if cfg.Ctls, err = parseAddrs("-ctl", *ctls); err != nil {
			return cfg, err
		}
		if cfg.Peers, err = parsePeers(*peers); err != nil {
			return cfg, err
		}
	}
	switch cfg.Mode {
	case "controller":
		if *admins == "" {
			return cfg, errors.New("no -admin")
		}
		cfg.Admins = strings.Split(*admins, ",")
	case "node":
		if cfg.NodeID == "" {
			return cfg, errors.New("no -node-id")
		}
	case "mounter":
		if cfg.NodeID == "" {
			return cfg, errors.New("no -node-name")
		}
		if cfg.Timeout >= kubeletStageTimeout {
			return cfg, fmt.Errorf("-timeout %v: a mount must fail here before kubelet gives up at %v", cfg.Timeout, kubeletStageTimeout)
		}
	case "ready":
		if cfg.Holder != "" && cfg.State == "" {
			return cfg, errors.New("-holder goes with -state")
		}
	default:
		return cfg, fmt.Errorf("mode %q is not controller, node, mounter or ready", cfg.Mode)
	}
	return cfg, nil
}

// runCSI runs a csi command, args after "csi", until it fails.
func runCSI(args []string, stderr io.Writer) int {
	cfg, err := parseCSI(args)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n%s\n", err, csiUsage)
		return ops.ExitUsage
	}
	switch cfg.Mode {
	case "mounter":
		err = runMounter(cfg)
	case "ready":
		if err = clientReady(cfg); err == nil {
			return 0
		}
	default:
		err = serveCSI(cfg)
	}
	_, _ = fmt.Fprintf(stderr, "rock-solid: %v\n", err)
	return 1
}

// clientReady is nil once a restart of the node's other client pod loses no mount.
func clientReady(cfg csiConfig) error {
	if cfg.Holder == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return csi.NewMountClient(cfg.Socket).Ready(ctx)
	}
	held, err := csi.Held(cfg.Holder)
	if err != nil {
		return err
	}
	paths, err := csi.Unheld(cfg.State, held)
	if err == nil && len(paths) > 0 {
		err = fmt.Errorf("not handed to this holder by their daemons yet: %s", strings.Join(paths, ", "))
	}
	return err
}

func serveCSI(cfg csiConfig) error {
	l, err := csi.Listen(cfg.Endpoint)
	if err != nil {
		return err
	}
	id := &csi.Identity{Version: strconv.Itoa(release)}
	if cfg.Mode == "controller" {
		return csi.Server(id, &csi.Controller{Cluster: &csiCluster{cfg: cfg}, Now: time.Now}, nil).Serve(l)
	}
	n := &csi.Node{ID: cfg.NodeID, Mounter: csi.NewMountClient(cfg.Socket), FS: csi.HostFS{}}
	return csi.Server(id, nil, n).Serve(l)
}

func runMounter(cfg csiConfig) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	m := &csi.Mounter{
		NodeName: cfg.NodeID,
		Wait:     cfg.Timeout,
		Mounted:  csi.Mounted,
		Unmount:  csi.Unmount,
		State:    cfg.State,
		Again:    time.Second,
		Unreached: func() string {
			return unreached(storageNodes(cfg), 2*time.Second)
		},
		Command: func(node, volume uint32, path string) *exec.Cmd {
			cmd := exec.Command(self, mountArgs(cfg, node, volume, path)...)
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			return cmd
		},
	}
	if cfg.Holder != "" {
		m.Release = csi.HolderRelease(cfg.Holder)
	}
	if err := m.Restore(); err != nil {
		return err
	}
	if err := os.Remove(cfg.Socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", cfg.Socket)
	if err != nil {
		return err
	}
	log.Printf("mounter: serving %s", cfg.Socket)
	return http.Serve(l, m)
}

// storageNodes is the voters and storage nodes a mount dials: those the command line names and, if a voter answers
// in time, those the control plane does.
func storageNodes(cfg csiConfig) []voter {
	cfg.Timeout = 500 * time.Millisecond // The pod's readiness probe waits 3 s in all.
	vs := slices.Concat(cfg.Ctls, cfg.Peers)
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		return vs
	}
	m.Addrs = slices.DeleteFunc(m.Addrs, func(a meta.NodeAddr) bool { return addrIn(cfg.Peers, a.Node).IsValid() })
	return withVoters(withVoters(vs, m.Voters...), m.Addrs...)
}

// unreached names each of vs that takes no connection within wait, with why, "" for none.
func unreached(vs []voter, wait time.Duration) string {
	why := make([]string, len(vs))
	var wg sync.WaitGroup
	for i, v := range vs {
		wg.Go(func() {
			c, err := net.DialTimeout("tcp", v.Addr.String(), wait)
			if err != nil {
				why[i] = fmt.Sprintf("node %d (%v)", v.Node, err)
				return
			}
			_ = c.Close()
		})
	}
	wg.Wait()
	return strings.Join(slices.DeleteFunc(why, func(s string) bool { return s == "" }), ", ")
}

// kubeletStageTimeout is how long kubelet waits for NodeStageVolume.
const kubeletStageTimeout = 2 * time.Minute

// mountArgs is the command line of node's daemon mounting volume at path, on loopback since
// nothing dials a client.
func mountArgs(cfg csiConfig, node, volume uint32, path string) []string {
	args := []string{"node", "-role", "client", "-node", strconv.FormatUint(uint64(node), 10),
		"-ctl", joinVoters(cfg.Ctls), "-group", strconv.FormatUint(cfg.Group, 10),
		"-listen", "127.0.0.1:0", "-mount", fmt.Sprintf("%d:%s", volume, path)}
	if len(cfg.Peers) > 0 {
		args = append(args, "-peers", joinVoters(cfg.Peers))
	}
	if cfg.Holder != "" {
		args = append(args, "-holder", cfg.Holder)
	}
	if cfg.AdoptOlderState {
		args = append(args, "-adopt-older-state")
	}
	return args
}

func joinVoters(vs []voter) string {
	s := make([]string, len(vs))
	for i, v := range vs {
		s[i] = fmt.Sprintf("%d=%v", v.Node, v.Addr)
	}
	return strings.Join(s, ",")
}

// csiCluster is the cluster the controller sends to, as `rock-solid volume create` does.
type csiCluster struct {
	cfg csiConfig
}

func (c *csiCluster) Txn(ctx context.Context, pool core.PoolID, t *meta.Txn) (meta.Result, error) {
	end := time.Now().Add(c.cfg.Timeout)
	if d, ok := ctx.Deadline(); ok {
		// Before the caller stops listening, by more than the last try runs over, so it gets the answer's reason.
		if d = d.Add(-min(2*time.Second, time.Until(d)/5)); d.Before(end) {
			end = d
		}
	}
	vc := volumeConfig{adminConfig: c.cfg.adminConfig, Peers: c.cfg.Peers, Volume: meta.Volume{Pool: pool}}
	var m meta.Membership
	g, err := placed(vc, &m, t, end)
	switch {
	case errors.Is(err, errNoPool):
		return meta.Result{}, status.Error(codes.InvalidArgument, err.Error())
	case err != nil:
		return meta.Result{}, status.Error(codes.Unavailable, err.Error())
	}
	r, err := sendTxn(c.cfg.Peers, &m, g, t, end)
	if err != nil {
		return r, status.Error(codes.Unavailable, err.Error())
	}
	return r, nil
}

// Available reads the control-plane leader's facts for pool's available blocks.
func (c *csiCluster) Available(ctx context.Context, pool core.PoolID) (uint64, error) {
	var last error = errors.New("no admin address")
	for _, a := range c.cfg.Admins {
		f, err := readFacts(ctx, a)
		switch {
		case err != nil:
			last = err
		case f.Leader == nil:
			last = fmt.Errorf("%s does not lead", a)
		default:
			for _, p := range f.Leader.Pools {
				if p.Pool == uint32(pool) {
					return p.Available * core.BlockSize, nil
				}
			}
			return 0, status.Errorf(codes.InvalidArgument, "pool %d does not exist", pool)
		}
	}
	return 0, status.Errorf(codes.Unavailable, "no control-plane leader's facts: %v", last)
}

func readFacts(ctx context.Context, addr string) (*ops.Facts, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ops.AdminURL(addr, "/facts"), nil)
	if err != nil {
		return nil, err
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", addr, r.Status)
	}
	var f ops.Facts
	return &f, json.NewDecoder(r.Body).Decode(&f)
}
