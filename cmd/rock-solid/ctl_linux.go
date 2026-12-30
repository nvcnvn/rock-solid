package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"sync"
	"time"

	"go.etcd.io/raft/v3/raftpb"
	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/driver/uring"
	"github.com/nvcnvn/rock-solid/internal/lease"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/node"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// raftTimer is the timer of the voter's replica.
const raftTimer core.TimerID = 0x6374726674

// ctl is a control-plane voter: one loop running its CtlHost over the TCP driver and an io_uring
// ring on its disk file.
type ctl struct {
	cfg   ctlConfig
	l     *loop.Loop
	pool  *loop.Pool
	pages *loop.Slab
	ring  *uring.Ring
	k     *loop.Epoll
	m     *ctlMachine
	mail  mail
	// lfd is the listening socket, closed with the rest once Run ends, so a voter started again in
	// the same process can listen on its port.
	lfd int
	// Port is the port the voter listens on.
	Port  int
	mu    sync.Mutex
	err   error
	facts facts
	rec   *rings
}

// ctlMachine boots the host on the loop's first event and hands it every event.
type ctlMachine struct {
	p    *ctl
	disk *uring.Disk
	h    *meta.CtlHost
	// ask is the voter, with no log, asking its peers before it makes one.
	ask     *meta.CtlAsk
	waiting []uint32
	fenced  bool
	// formatErr is why its format failed once its ask cleared it: it stays up with no log, which
	// never votes, to serve the error in its facts, its ask answering nodes.
	formatErr error
	voter     ops.CtlVoter
	del       meta.VoterDeletion
	// later are the calls posted while the host was not yet made.
	later []func(*core.Context, *meta.CtlHost)
	out   meta.CtlHostOutput
	td    *tcp.Driver
	// report is the voter's facts, kept between answers.
	report node.CtlReport
	// fits is set once the served log's formatted size passed replayFits: a file grown since its
	// format holds no more log.
	fits bool
}

func newCtl(cfg ctlConfig) (_ *ctl, err error) {
	if cfg.Format {
		stop, err := serveFormat(cfg)
		if err != nil {
			return nil, err
		}
		held, err := createDisk(cfg.Disk, cfg.DiskBytes)
		cfg.Format = !held
		stop()
		if err != nil {
			return nil, err
		}
	}
	p := &ctl{cfg: cfg}
	defer func() {
		if err != nil {
			p.close()
		}
	}()
	if p.pool, err = loop.NewPool(poolBytes, 0); err != nil {
		return nil, err
	}
	limit := newHeapLimit(cfg.Memory)
	limit.add(p.pool.Mapped())
	if p.rec, err = newRings(cfg.Recorder.Records, limit); err != nil {
		return nil, err
	}
	if err := limit.check(pageRegion); err != nil {
		return nil, err
	}
	p.pages = loop.NewSlab(pageRegion)
	p.pages.OnMap = limit.add
	if p.k, err = loop.NewEpoll(loop.VMClockPath); err != nil {
		return nil, err
	}
	if p.ring, err = uring.New(p.pool, ringEntries); err != nil {
		return nil, err
	}
	disk, err := openDisk(p.ring, cfg.Disk)
	if err != nil {
		return nil, err
	}
	addrs := map[uint32]netip.AddrPort{}
	for _, v := range cfg.Voters {
		addrs[v.Node] = v.Addr
	}
	dials := map[uint32]uint{}
	td := tcp.New(tcp.Config{Self: core.NodeID{Node: cfg.Node}, Seed: rand.Uint64(), Dial: func(peer core.NodeID) (int, error) {
		committed, _ := p.m.voterAddr(peer.Node)
		ap := voterDial(dials[peer.Node], addrs[peer.Node], committed)
		dials[peer.Node]++
		if !ap.IsValid() || peer.Loop != 0 {
			return -1, fmt.Errorf("no address for %v", peer)
		}
		return tcp.DialTCP(ap)
	}})
	p.m = &ctlMachine{p: p, disk: disk, td: td}
	msgType := func(m *core.Msg) uint64 { return chunkstore.MsgType(p.pool, m) }
	p.l = loop.New(loop.Config{Node: cfg.Node, Pool: p.pool, Trace: p.rec.ring, Kept: p.rec.kept, MsgType: msgType}, p.k, p.m, &loopDriver{td, disk})
	td.L, p.mail.in = p.l, p.l.Inbox()
	if err := p.l.AttachDisk(p.ring); err != nil {
		return nil, err
	}
	lfd, port, err := tcp.ListenTCP(cfg.Listen)
	if err != nil {
		return nil, err
	}
	p.lfd = lfd
	if err := td.Listen(lfd); err != nil {
		return nil, err
	}
	p.Port = port
	p.facts = facts{node: cfg.Node, flags: cfg.Flags, hosts: hostsOf(cfg.Voters, true), mails: []*mail{&p.mail}, rings: []*rings{p.rec}, recorder: cfg.Recorder,
		fill: func(_ int, ctx *core.Context, f *ops.Facts) { links(p.m.td, f); p.m.facts(ctx, cfg.Node, release, f) }, pg: func(int, *core.Context, *ops.PGFacts) bool { return false }}
	if err := p.facts.listen(cfg.Admin); err != nil {
		return nil, err
	}
	if !p.l.Inbox().Post(&core.Event{Kind: core.EvTimer, Timer: bootTimer}) {
		return nil, errors.New("ctl: the loop's inbox is full at start")
	}
	return p, nil
}

// serveFormat answers GET /facts on -admin while the voter formats its disk file, with the bytes
// written so far, the file's size, so status tells a formatting voter from a dead one; the function
// it returns stops it, freeing the port for the facts server.
func serveFormat(cfg ctlConfig) (func(), error) {
	if cfg.Admin == "" {
		return func() {}, nil
	}
	ln, err := net.Listen("tcp", cfg.Admin)
	if err != nil {
		return nil, fmt.Errorf("-admin: %w", err)
	}
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/facts" {
			http.Error(w, "formatting its disk file", http.StatusServiceUnavailable)
			return
		}
		f := ops.Facts{Schema: ops.FactsV1, Node: ops.Node{ID: cfg.Node, BuiltUs: boottime(), Wall: time.Now().UTC().Format(time.RFC3339Nano), Flags: cfg.Flags,
			Hosts: hostsOf(cfg.Voters, true)}, Formatting: &ops.Formatting{Path: cfg.Disk, Of: uint64(cfg.DiskBytes)}}
		if st, err := os.Stat(cfg.Disk); err == nil {
			f.Formatting.Bytes = uint64(st.Size())
		}
		b, err := json.Marshal(&f)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})}
	go func() { _ = srv.Serve(ln) }()
	return func() { _ = srv.Close() }, nil
}

// createDisk makes the file -format formats, of size bytes, and reports whether the file holds a
// log already, which the voter opens as if -format were absent, since its supervisor passes
// -format on every start. A file already there is made again only if its first 64 MiB
// read as zeros, as a format cut short leaves them and as a device's start formats one
// (chunkstore.StartDevice); one that holds anything else there is refused, so -format never
// overwrites data. Anything but a regular file is refused: a device's
// size reads 0, and making it again would replace the device
// node with a file.
func createDisk(path string, size int64) (bool, error) {
	err := uring.CreateFile(path, size)
	if !errors.Is(err, unix.EEXIST) {
		return false, err
	}
	if st, serr := os.Stat(path); serr != nil {
		return false, serr
	} else if !st.Mode().IsRegular() {
		return false, fmt.Errorf("ctl: -format: %s is a %v, not a regular file: -format makes and opens only files: %w", path, st.Mode().Type(), err)
	}
	if held, serr := holdsLog(path); held || serr != nil {
		return held, serr
	}
	switch at, serr := firstNonZero(path); {
	case serr != nil:
		return false, serr
	case at >= 0:
		return false, fmt.Errorf("ctl: -format: %s holds data other than a log, its byte %d is not zero, so it is never formatted over: remove the file if nothing in it is needed: %w", path, at, err)
	}
	if err := os.Remove(path); err != nil {
		return false, err
	}
	return false, uring.CreateFile(path, size)
}

// Run runs the loop until Stop or the host stops for good, which it returns.
func (p *ctl) Run() error {
	p.facts.serve()
	stop := p.facts.startRecorder(p.cfg.Recorder)
	p.l.Run()
	stop()
	p.close()
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Stop ends Run.
func (p *ctl) Stop() { p.l.Stop() }

// call runs f on the voter's loop at its next event, once its host has started.
func (p *ctl) call(f func(ctx *core.Context, h *meta.CtlHost)) {
	p.mail.post(func(ctx *core.Context) {
		if p.m.h == nil {
			p.m.later = append(p.m.later, f)
			return
		}
		f(ctx, p.m.h)
	})
}

func (p *ctl) fail(err error) {
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.mu.Unlock()
	p.l.Stop()
}

func (p *ctl) close() {
	p.facts.close()
	if p.lfd > 0 {
		_ = unix.Close(p.lfd)
	}
	if p.ring != nil {
		p.ring.Close()
	}
	if p.k != nil {
		p.k.Close()
	}
	if p.pool != nil {
		_ = p.pool.Close()
	}
	if p.pages != nil {
		_ = p.pages.Close()
	}
	if p.rec != nil {
		p.rec.close()
	}
}

func (m *ctlMachine) OnEvent(ctx *core.Context, ev *core.Event, acts []core.Action) []core.Action {
	m.out.Reset()
	asked := false
	switch {
	case m.formatErr != nil:
		m.ask.OnEvent(ctx, ev, &m.out)
	case m.h == nil:
		h, err := m.boot(ctx, ev)
		switch {
		case err != nil && m.p.cfg.Format:
			m.formatErr = err
			log.Printf("ctl: -format of %s failed: %v; it stays up with no log, never voting, to serve its facts, telling nodes it knows no leader", m.p.cfg.Disk, err)
		case err != nil:
			m.p.fail(err)
			return acts
		}
		m.h, asked = h, m.p.cfg.Format
	}
	m.p.mail.run(ctx, ev)
	if m.h == nil {
		return append(acts, m.out.Actions...)
	}
	for _, f := range m.later {
		f(ctx, m.h)
	}
	m.later = nil
	if !asked && !wake(ev) {
		m.h.OnEvent(ctx, ev, &m.out)
	}
	for _, err := range m.out.Errs {
		log.Print(err)
	}
	if err := m.h.Err(); err != nil {
		m.p.fail(err)
	}
	if log := m.h.Log(); log != nil && !m.fits {
		m.fits = true
		if err := replayFits(m.p.cfg.MaxReplayBytes, log.Superblock().DiskBlocks()*core.BlockSize); err != nil {
			m.p.fail(err)
		}
	}
	return append(acts, m.out.Actions...)
}

// voterDial is the address of the n-th dial of a voter that -voters gives at static and the group's
// state at committed, either invalid when not given: the committed one first, then each in turn, as
// a re-dial follows a failed or lost connection, so a wrong value in either still reaches the voter.
func voterDial(n uint, static, committed netip.AddrPort) netip.AddrPort {
	if !committed.IsValid() || static.IsValid() && n%2 == 1 {
		return static
	}
	return committed
}

// voterAddr is the address of the voter on node that the group's applied state holds, as a
// replacement added it, for a voter -voters does not name.
func (m *ctlMachine) voterAddr(node uint32) (netip.AddrPort, bool) {
	if m.h == nil {
		return netip.AddrPort{}, false
	}
	s, ok := m.h.VoterAddr(node)
	if !ok {
		return netip.AddrPort{}, false
	}
	ap, err := netip.ParseAddrPort(s)
	return ap, err == nil
}

// facts copies the voter's facts into f, with the address each node that dialed it dialed from, the
// one place a client-only node's address is held.
func (m *ctlMachine) facts(ctx *core.Context, node, release uint32, f *ops.Facts) {
	m.report.Facts(ctx, m.h, node, release, f)
	f.Node.Build = binaryBuild
	v := &m.voter
	switch {
	case m.h != nil:
		*v = ops.CtlVoter{Foreign: m.h.Foreign()}
		if err := m.h.Deletion(&m.del); err != nil {
			v.DeletionError = err.Error()
		}
		d := &m.del
		v.Removed, v.DeletionRound, v.Answered, v.Unheld, v.DeletionDurable = d.Removed, d.Round, d.Answered, d.Unheld, d.Durable
	case m.formatErr != nil:
		*v = ops.CtlVoter{FormatError: m.formatErr.Error()}
	case m.ask != nil:
		v.Asking, v.Fenced = true, m.fenced
		v.Silent, v.NoLog = m.ask.Silent(v.Silent[:0]), m.ask.Named(v.NoLog[:0])
	}
	f.CtlVoter = v
	m.td.Peers(func(id core.NodeID, from netip.Addr) {
		f.Node.Hosts = append(f.Node.Hosts, ops.Host{Node: id.Node, Addr: netip.AddrPortFrom(from, 0).String()})
	})
}

// boot recovers the disk, or, with -format, asks the voters whether it may make a log, ev going to
// the ask, and formats the disk once it may; the replica's boot state is the configuration of the
// voters, each under its node ID as its Raft ID. It returns no host while the ask waits.
func (m *ctlMachine) boot(ctx *core.Context, ev *core.Event) (*meta.CtlHost, error) {
	cfg := m.p.cfg
	if cfg.Format {
		if m.ask == nil {
			var voters []uint32
			for _, v := range cfg.Voters {
				voters = append(voters, v.Node)
			}
			m.ask = meta.NewCtlAsk(cfg.Group, cfg.Node, rand.Uint64()|1, voters)
		}
		m.ask.OnEvent(ctx, ev, &m.out)
		if ok, err := m.ask.Done(); !ok {
			switch w := m.ask.Waiting(nil); {
			case err != nil && !m.fenced:
				m.fenced = true
				log.Printf("ctl: %v; it stays up, fenced, to serve its facts", err)
			case err == nil && !slices.Equal(w, m.waiting):
				m.waiting = w
				log.Printf("ctl: no log: waiting on voters %v to answer with their logs before making one", w)
			}
			return nil, nil
		}
	}
	cs := raftpb.ConfState{}
	var peers []raftshard.Peer
	for _, v := range cfg.Voters {
		cs.Voters = append(cs.Voters, uint64(v.Node))
		peers = append(peers, raftshard.Peer{ID: uint64(v.Node), Node: core.NodeID{Node: v.Node}})
	}
	st := raftshard.NewStorage()
	if !cfg.Join {
		if err := st.ApplySnapshot(raftpb.Snapshot{Metadata: raftpb.SnapshotMetadata{Index: 1, Term: 1, ConfState: cs}}); err != nil {
			return nil, err
		}
	}
	lc := ctlLog(cfg.MaxReplayBytes)
	mc := meta.Config{Raft: raftshard.Config{Group: cfg.Group, ID: uint64(cfg.Node), Peers: peers, Storage: st, Seed: rand.Uint64(), Timer: raftTimer,
		Holder: lease.NewHolder(lease.DefaultConfig), Grantor: lease.NewGrantor(lease.DefaultConfig, rand.Uint64(), lease.Now(ctx))},
		Tree: lsm.Config{MaxPiece: ctlMaxPiece, StepBytes: int(lc.CompactionStepBytes), Pages: m.p.pages}, Release: release}
	if !cfg.Format {
		return meta.OpenCtlHost(ctx, mc, lc, m.disk.Blocks(), &m.out)
	}
	g, err := disklog.GeometryFor(m.disk.Blocks() * core.BlockSize)
	if err != nil {
		return nil, err
	}
	return m.ask.Format(ctx, mc, lc, g, &m.out)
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
