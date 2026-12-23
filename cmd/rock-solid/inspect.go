package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/disklog"
	"github.com/nvcnvn/rock-solid/internal/loop"
	"github.com/nvcnvn/rock-solid/internal/lsm"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/raftshard"
)

// errHeld refuses a disk something else holds open exclusively.
var errHeld = errors.New("the disk is held, by its daemon, another inspect, a mounted filesystem or an md or dm device: stop it first")

// runInspect prints what inspect reads of the disk args name, as JSON.
func runInspect(args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pool := fs.Uint("pool", 1, "the pool whose PGs on the disk to list")
	if err := fs.Parse(args); err != nil {
		return ops.ExitUsage
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: rock-solid inspect [-pool N] /dev/disk/by-id/<id>")
		return ops.ExitUsage
	}
	in, err := inspect(fs.Arg(0), uint32(*pool))
	if err != nil {
		fmt.Fprintf(stderr, "inspect %s: %v\n", fs.Arg(0), err)
		return 1
	}
	b, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	_, _ = stdout.Write(append(b, '\n'))
	return 0
}

// inspect reads the disk at path, whose daemon is stopped, by running its store's own recovery on
// a disk whose writes go to memory, so nothing it does reaches the device, and restoring each
// MetaStore replica from the runs and Raft records that recovery mails it.
func inspect(path string, pool uint32) (ops.Inspect, error) { return inspectWith(path, pool, nil) }

// inspectWith is inspect, handing the recovered store to each, when not nil, before it reads it.
func inspectWith(path string, pool uint32, each func(*chunkstore.Store)) (ops.Inspect, error) {
	f, err := openExclusive(path)
	if err != nil {
		return ops.Inspect{}, err
	}
	defer func() { _ = f.Close() }()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return ops.Inspect{}, err
	}
	bufs, err := loop.NewPool(64<<20, 0)
	if err != nil {
		return ops.Inspect{}, err
	}
	defer func() { _ = bufs.Close() }()
	d := &memWrites{f: f, blocks: uint64(size) / core.BlockSize, pool: bufs, written: map[core.LBA][]byte{}}
	cfg := chunkstore.Config{Log: disklog.DefaultConfig().ScaledTo(uint64(size)), MergeCache: chunkstore.DefaultMergeCache, NoSizeCheck: true}
	cfg.Replicas = func(owner uint32, rep disklog.Replica, maxBlob uint64) error {
		d.st.AddRemote(owner, 0, uint32(len(d.replicas)), rep)
		d.replicas = append(d.replicas, &restoring{rep: rep, owner: owner, maxBlob: maxBlob, tree: metaTree(cfg), st: raftshard.NewStorage()})
		return nil
	}
	st, err := d.recover(cfg)
	defer d.close()
	if errors.Is(err, chunkstore.ErrNotStorageLog) && errors.Is(err, lsm.ErrMalformed) {
		return ops.Inspect{}, fmt.Errorf("%w: this looks like a control-plane voter's log, or this drive's chunk index is corrupt; do not reformat it until you have checked which", err)
	}
	if errors.Is(err, chunkstore.ErrNotStorageLog) {
		return ops.Inspect{}, fmt.Errorf("%w: it is a control-plane voter's log, which inspect does not read", err)
	}
	if err != nil {
		return ops.Inspect{}, err
	}
	defer st.Close()
	lg, sb := st.Log(), st.Log().Superblock()
	for _, r := range d.replicas {
		if r.rs != nil {
			if err := lg.RaftBlobsDead(r.rs.Dead(nil)); err != nil {
				return ops.Inspect{}, err
			}
		}
	}
	if each != nil {
		each(st)
	}
	in := ops.Inspect{Schema: ops.InspectV1, Wall: time.Now().UTC().Format(time.RFC3339Nano), Torn: uint32(st.Erased()), LostLSN: st.LostLSN(), GaveUp: gaveUp(st),
		Disk:    ops.InspectDisk{Path: path, Device: deviceID(path), Log: disklog.LogDigest(sb.LogID), Blocks: sb.DiskBlocks(), Reserve: lg.ReserveBlocks(), Fill: st.Fill()},
		Members: []ops.InspectMember{}, Replicas: []ops.InspectReplica{}, Listed: []ops.Listed{}, Cleaner: ops.CleanerOf(st)}
	lanes, free := lg.Strays(func(s uint32) []byte { return d.read(sb.LBA(s, 0)) })
	in.Disk.OpenInFree, in.Disk.FreeUnderHeader = []ops.InspectLane{}, append([]uint32{}, free...)
	for _, l := range lanes {
		in.Disk.OpenInFree = append(in.Disk.OpenInFree, ops.InspectLane{Lane: l[0], Segment: l[1]})
	}
	var pgs []chunkstore.DiskPG
	pgs, in.PGCount, in.Chunks = st.DiskPGs(core.PoolID(pool))
	for _, pg := range pgs {
		in.Members = append(in.Members, ops.InspectMember{Pool: pool, PG: pg.PG, Decided: pg.Decided, SinceDecision: pg.Gated})
		for _, c := range pg.Listed {
			in.Listed = append(in.Listed, ops.Listed{Pool: pool, PG: pg.PG, Kept: c.Kept,
				Chunk: ops.Chunk{Volume: uint32(c.Chunk.Volume), Inode: uint64(c.Chunk.Inode), Index: c.Chunk.Index}})
		}
	}
	for _, r := range d.replicas {
		if r.err != nil {
			return ops.Inspect{}, fmt.Errorf("MetaStore replica %d of group %d does not restore: %w", r.rep.ID, r.rep.Group, r.err)
		}
		hs := r.st.HardState()
		last, _ := r.st.LastIndex()
		in.Replicas = append(in.Replicas, ops.InspectReplica{Group: r.rep.Group, ID: r.rep.ID, Term: hs.Term, Vote: hs.Vote, Commit: hs.Commit,
			Last: last, Base: r.st.Base().Index})
	}
	return in, nil
}

func gaveUp(st *chunkstore.Store) []ops.InspectLost {
	ls := []ops.InspectLost{}
	for _, l := range st.Overwritten() {
		ls = append(ls, ops.InspectLost{LSN: l.LSN, Block: uint64(l.LBA)})
	}
	return ls
}

// restoring is a MetaStore replica restored as meta.RoundShard restores one at a restart, from
// the runs and Raft blobs its disk's replay mails it, with no loop to run it on.
type restoring struct {
	rep     disklog.Replica
	owner   uint32
	maxBlob uint64
	tree    lsm.Config
	state   *meta.State
	st      *raftshard.Storage
	rs      *raftshard.Rounds
	err     error
}

func (r *restoring) mail(m *raftshard.Mail) {
	if r.err != nil {
		return
	}
	switch m.Kind {
	case raftshard.MailRun:
		r.state, r.err = meta.LoadRun(r.state, r.tree, m.Ref, m.Bound, m.Pieces)
	case raftshard.MailReplayed:
		if r.restore() {
			r.err = r.rs.Replay(m.Ref, m.Blob, m.Data)
		}
	case raftshard.MailRecovered:
		if r.restore() {
			r.rs.Replayed()
		}
	}
}

// restore makes the base the loaded runs record the storage's, once, before the replay.
func (r *restoring) restore() bool {
	if r.rs == nil {
		if r.state != nil {
			r.err = meta.RestoreBase(r.state, r.st)
		}
		r.rs = raftshard.NewRounds(r.owner, r.st, r.maxBlob)
	}
	return r.err == nil
}

// metaTree is the tree a MetaStore replica's state keeps on a disk whose store cfg configures.
func metaTree(cfg chunkstore.Config) lsm.Config {
	return lsm.Config{MaxPiece: 32 << 10, StepBytes: int(cfg.Log.CompactionStepBytes), Pages: cfg.Pages}
}

// deviceID is the device's stable identity: its path, which names the same drive at every start,
// as a /dev/disk/by-id link does.
func deviceID(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return h.Sum64()
}

// heldWait is how long openExclusive retries a held device: a daemon just killed holds it until the
// kernel closes its descriptors. Tests, which poll for the hold themselves, set it to 0.
var heldWait = 2 * time.Second

// openExclusive opens the device at path read-only, refusing one a daemon holds after heldWait: a
// block device with O_EXCL and a file under an exclusive flock, as the daemon holds each.
func openExclusive(path string) (*os.File, error) { return openExclusiveWithin(path, heldWait) }

func openExclusiveWithin(path string, wait time.Duration) (*os.File, error) {
	end := time.Now().Add(wait)
	for {
		f, err := openExclusiveOnce(path)
		if !errors.Is(err, errHeld) || time.Now().After(end) {
			return f, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func openExclusiveOnce(path string) (*os.File, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	block := fi.Mode()&os.ModeDevice != 0 && fi.Mode()&os.ModeCharDevice == 0
	flags := os.O_RDONLY
	if block {
		flags |= unix.O_EXCL
	}
	f, err := os.OpenFile(path, flags, 0)
	if errors.Is(err, unix.EBUSY) {
		return nil, errHeld
	}
	if err != nil {
		return nil, err
	}
	if !block {
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			_ = f.Close()
			if errors.Is(err, unix.EWOULDBLOCK) {
				return nil, errHeld
			}
			return nil, err
		}
	}
	return f, nil
}

// memWrites is a disk that reads the device and keeps every block written in memory, reading it
// back from there; a trim changes nothing, which a store takes as a trim that left the old blocks.
type memWrites struct {
	f       io.ReaderAt
	blocks  uint64
	pool    core.BufPool
	written map[core.LBA][]byte
	// st is the store recovering on d, which Config.Replicas restores the disk's replicas to, and
	// replicas what its recovery mails them restores, by the shard ID AddRemote gave each.
	st       *chunkstore.Store
	replicas []*restoring
}

func (d *memWrites) close() {
	for _, r := range d.replicas {
		if r.state != nil {
			r.state.Close()
		}
	}
}

// recover runs a store's recovery on d to its end, executing each action at once and waiting out the timer after which it
// reads a bad block again.
func (d *memWrites) recover(cfg chunkstore.Config) (*chunkstore.Store, error) {
	ctx := core.Context{Now: 1, Raw: 1, Pool: d.pool}
	var out chunkstore.Output
	st, err := chunkstore.Open(&ctx, cfg, d.blocks, &out)
	if err != nil {
		return nil, err
	}
	d.st = st
	var evs []core.Event
	var reread core.Tick
	for {
		for i := range out.Mail {
			if m := &out.Mail[i]; int(m.Shard) < len(d.replicas) {
				d.replicas[m.Shard].mail(m)
			}
		}
		if st.Serving() || st.Err() != nil {
			break
		}
		evs = evs[:0]
		for i := range out.Actions {
			switch a := &out.Actions[i]; {
			case a.Kind != core.ActSetTimer:
				evs = append(evs, core.Event{Kind: core.EvDiskDone, IO: a.IO, Err: d.execute(a)})
			case a.Timer == disklog.TrimTimer:
				reread = a.At
			}
		}
		out.Reset()
		for c := st.MergeDue(); c != nil; c = st.MergeDue() {
			c.Run()
			if err := st.InstallMerge(&ctx, c, &out); err != nil {
				st.Close()
				return nil, err
			}
		}
		if len(evs) == 0 && len(out.Actions) == 0 && reread != 0 {
			time.Sleep(time.Duration(reread-ctx.Now) * time.Microsecond)
			ctx.Now, reread = reread, 0
			evs = append(evs, core.Event{Kind: core.EvTimer, Timer: disklog.TrimTimer})
		}
		if len(evs) == 0 && len(out.Actions) == 0 {
			st.Close()
			return nil, errors.New("the store's recovery stopped short of serving")
		}
		for i := range evs {
			st.OnEvent(&ctx, &evs[i], &out)
		}
	}
	if err := st.Err(); err != nil {
		st.Close()
		return nil, err
	}
	return st, nil
}

// read is block lba as recovery left it: written in memory, else on the device; zeros past its end
// or on a failed read.
func (d *memWrites) read(lba core.LBA) []byte {
	if w, ok := d.written[lba]; ok {
		return w
	}
	b := make([]byte, core.BlockSize)
	_, _ = d.f.ReadAt(b, int64(lba)*core.BlockSize)
	return b
}

func (d *memWrites) execute(a *core.Action) core.DiskError {
	if a.Kind == core.ActDiskFsync {
		return core.DiskOK
	}
	n := a.Len / core.BlockSize
	if a.Len%core.BlockSize != 0 || n == 0 || uint64(a.LBA) >= d.blocks || n > d.blocks-uint64(a.LBA) {
		return core.DiskInvalidRange
	}
	switch a.Kind {
	case core.ActDiskRead:
		b := d.pool.Bytes(a.Buf)[:a.Len]
		if _, err := d.f.ReadAt(b, int64(a.LBA)*core.BlockSize); err != nil {
			return core.DiskIO
		}
		for i := range n {
			if w, ok := d.written[a.LBA+core.LBA(i)]; ok {
				copy(b[i*core.BlockSize:], w)
			}
		}
	case core.ActDiskWrite:
		var img []byte
		if len(a.Vec) == 0 {
			img = d.pool.Bytes(a.Buf)[:a.Len]
		}
		for _, v := range a.Vec {
			img = append(img, d.pool.Bytes(v.Buf)[:v.Len]...)
		}
		for i := range n {
			d.written[a.LBA+core.LBA(i)] = append([]byte(nil), img[i*core.BlockSize:(i+1)*core.BlockSize]...)
		}
	}
	return core.DiskOK
}
