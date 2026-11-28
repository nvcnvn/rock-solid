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
	"github.com/nvcnvn/rock-solid/internal/ops"
)

// errHeld refuses a disk a daemon holds.
var errHeld = errors.New("the disk is held, by its daemon or another inspect: stop it first")

// runInspect prints what inspect reads of the disk args name, as JSON.
func runInspect(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pool := fs.Uint("pool", 1, "the pool the disk's store serves, its node's -pool")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: rock-solid inspect [-pool N] /dev/disk/by-id/<id>")
		return 2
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
// a disk whose writes go to memory, so nothing it does reaches the device.
func inspect(path string, pool uint32) (ops.Inspect, error) {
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
	var replicas []ops.Replica
	cfg := chunkstore.Config{Log: disklog.DefaultConfig(), Pool: core.PoolID(pool), MergeCache: chunkstore.DefaultMergeCache}
	cfg.Replicas = func(owner uint32, rep disklog.Replica, _ uint64) error {
		d.st.AddRemote(owner, 0, uint32(len(replicas)), rep)
		replicas = append(replicas, ops.Replica{Group: rep.Group, ID: rep.ID})
		return nil
	}
	st, err := d.recover(cfg)
	if err != nil {
		return ops.Inspect{}, err
	}
	defer st.Close()
	lg, sb := st.Log(), st.Log().Superblock()
	in := ops.Inspect{Schema: ops.InspectV1, Path: path, Wall: time.Now().UTC().Format(time.RFC3339Nano), Clean: st.Erased() == 0,
		Facts: ops.Facts{Schema: ops.FactsV1, Replicas: replicas, Disks: []ops.Disk{{Path: path, Device: deviceID(path), State: "open",
			Log: sb.LogID, Blocks: sb.DiskBlocks(), Reserve: uint64(lg.Reserve()) * uint64(sb.SegmentBlocks), Fill: lg.LiveBlocks()}}}}
	for _, pg := range st.DiskPGs() {
		in.Facts.Members = append(in.Facts.Members, ops.Member{Pool: pool, PG: pg.PG, Held: pg.Held, Decided: pg.Decided})
		for _, c := range pg.Listed {
			in.Listed = append(in.Listed, ops.Listed{Pool: pool, PG: pg.PG, Kept: c.Kept,
				Chunk: ops.Chunk{Volume: uint32(c.Chunk.Volume), Inode: uint64(c.Chunk.Inode), Index: c.Chunk.Index}})
		}
	}
	return in, nil
}

// deviceID is the device's stable identity: its path, which names the same drive at every start,
// as a /dev/disk/by-id link does.
func deviceID(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(path))
	return h.Sum64()
}

// openExclusive opens the device at path read-only, refusing one a daemon holds: a block device
// with O_EXCL and a file under an exclusive flock, as the daemon holds each.
func openExclusive(path string) (*os.File, error) {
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
	f       *os.File
	blocks  uint64
	pool    core.BufPool
	written map[core.LBA][]byte
	// st is the store recovering on d, which Config.Replicas restores the disk's replicas to.
	st *chunkstore.Store
}

// recover runs a store's recovery on d to its end, executing each action at once.
func (d *memWrites) recover(cfg chunkstore.Config) (*chunkstore.Store, error) {
	ctx := core.Context{Now: 1, Raw: 1, Pool: d.pool}
	var out chunkstore.Output
	st, err := chunkstore.Open(&ctx, cfg, d.blocks, &out)
	if err != nil {
		return nil, err
	}
	d.st = st
	var evs []core.Event
	for !st.Serving() && st.Err() == nil {
		evs = evs[:0]
		for i := range out.Actions {
			if a := &out.Actions[i]; a.Kind != core.ActSetTimer {
				evs = append(evs, core.Event{Kind: core.EvDiskDone, IO: a.IO, Err: d.execute(a)})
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
