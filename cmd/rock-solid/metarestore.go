package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/driver/tcp"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// restoreMeta restores cfg.From: it refuses an export that does not verify, lists the chunks on
// cfg.Disks no inode of the export names, and, given the control plane, replaces every metadata
// group with an empty one once the operator confirms it on stdin, waits for the nodes to place
// them, and loads them with the export's pairs.
func restoreMeta(cfg metaConfig, stdin io.Reader, stdout io.Writer) error {
	keys, at, findings, err := verifyExport(cfg.From)
	switch {
	case err != nil:
		return err
	case len(findings) > 0:
		return fmt.Errorf("%s fails verification, so restore refuses it:\n  %s", cfg.From, strings.Join(findings, "\n  "))
	}
	_, _ = fmt.Fprintf(stdout, "export %s: %d keys, verified\n", cfg.From, keys)
	if len(cfg.Disks) > 0 {
		if err := listUnnamed(cfg.From, cfg.Disks, stdout); err != nil {
			return err
		}
	}
	if len(cfg.Ctls) == 0 {
		return nil
	}
	_, _ = fmt.Fprintf(stdout, "every metadata group is replaced by the export's, written %s: a metadata change since is lost, a file created since is gone and a file or volume deleted since comes back without the bytes the disks have freed. Every node and control-plane voter must run this version or a newer one: finish an upgrade first. Stop every storage node and unmount every client first: the restore is refused while one still reports, and a client cut off or paused now keeps names and open files the restore drops, so mount it again before it is used\n", at.Format(time.RFC3339))
	holed, again, err := deletionsEnded(cfg)
	switch {
	case err != nil:
		_, _ = fmt.Fprintf(stdout, "which volumes of the export the disks are freeing now is not known (%v): the files of one may come back with holes, which read as zeros\n", err)
	case len(holed) > 0:
		_, _ = fmt.Fprintf(stdout, "the disks are freeing these volumes of the export now, which the restore ends: %s. What they free until every storage node is stopped is gone, so stop the nodes at once\n", strings.Join(holed, ", "))
	}
	if again {
		_, _ = fmt.Fprint(stdout, namedBefore)
	}
	if err := confirm(stdin, stdout, cfg.Yes); err != nil {
		return err
	}
	restore := meta.Admin{Op: meta.AdminRestore}
	if restore.Above, err = groupsAbove(cfg); err != nil {
		return err
	}
	end, waits := time.Now().Add(cfg.Timeout), -1
	for {
		an, err := sendAdmin(cfg.adminConfig, &restore, nil)
		if err != nil {
			return err
		}
		if an.Refused == "" {
			break
		}
		why := slices.IndexFunc([]error{meta.ErrNewLeader, meta.ErrNodesReport}, func(e error) bool { return strings.Contains(an.Refused, e.Error()) })
		if why < 0 || time.Now().After(end) {
			return fmt.Errorf("the control plane refused the restore: %s", an.Refused)
		}
		if why != waits {
			_, _ = fmt.Fprintf(stdout, "waiting for the control plane to take the restore, up to %v: %s\n", cfg.Timeout, an.Refused)
			waits = why
		}
		time.Sleep(time.Second)
	}
	var m meta.Membership
	_, _ = fmt.Fprintln(stdout, "every metadata group is replaced by an empty one, which answers no client until it is loaded: start the storage nodes, and if this command stops before it says the restore is done, run it again")
	for {
		if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
			return unfinished(err)
		}
		if !slices.ContainsFunc(m.Plans[1:], func(g meta.Group) bool { return len(g.Voters) == 0 }) {
			break
		}
		if time.Now().After(end) {
			return unfinished(errors.New("no node took the new groups' voters within -timeout"))
		}
		time.Sleep(time.Second)
	}
	err = loadExport(cfg, &m, time.Now().Add(cfg.Timeout), stdout)
	switch {
	case errors.Is(err, errOpenGroup):
		return fmt.Errorf("the restore is unfinished: %w", err)
	case err != nil:
		return unfinished(err)
	}
	if len(holed) > 0 {
		_, _ = fmt.Fprintf(stdout, "these volumes were being deleted, so a file of theirs may have holes, which read as zeros: %s. Compare their files with another copy before you use them\n", strings.Join(holed, ", "))
	}
	if again {
		_, _ = fmt.Fprint(stdout, namedBefore)
	}
	_, _ = fmt.Fprintln(stdout, "the restore is done: mount the clients again")
	return nil
}

// namedBefore is what a restore says of one run before it, which ended the deletions this one would
// name.
const namedBefore = "this cluster was restored before: if that run stopped before it was done, the volumes it named count too, as their files may have holes\n"

// deletionsEnded names each volume the export holds alive that the control plane lists as being
// deleted, whose deletion the restore ends, and reports whether a restore replaced the metadata
// groups before.
func deletionsEnded(cfg metaConfig) (vols []string, again bool, err error) {
	quick := cfg.adminConfig
	quick.Timeout = min(attemptWait, cfg.Timeout)
	t, err := fetchSessions(quick, time.Now().Add(quick.Timeout))
	if err != nil {
		return nil, false, err
	}
	var m meta.Membership
	if _, err := sendAdmin(quick, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		return nil, false, err
	}
	again = (&meta.ShardMap{Groups: m.Plans}).Generation() > 0
	if len(t.Deleting) == 0 {
		return nil, again, nil
	}
	var ids []uint32
	names := map[uint32]string{}
	err = readExport(cfg.From, func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) != nil || k.Space != meta.SpaceVolume {
				continue
			}
			switch {
			case k.Tag == meta.VolumeName && len(kv.Value) == 8:
				names[uint32(binary.BigEndian.Uint64(kv.Value))] = " (" + string(k.Name) + ")"
			case k.Tag == meta.VolumeRecord && k.Volume != 0:
				if v, err := meta.DecodeVolume(kv.Value); err == nil && !v.Deleting && t.Deletes(v.Pool, core.VolumeID(k.Volume)) {
					ids = append(ids, k.Volume)
				}
			}
		}
		return nil
	})
	for _, id := range ids {
		vols = append(vols, fmt.Sprintf("volume %d%s", id, names[id]))
	}
	return vols, again, err
}

// fetchSessions asks each control-plane voter in turn, until end, for the session table, which
// only the leader answers with.
func fetchSessions(cfg adminConfig, end time.Time) (chunkstore.SessionTable, error) {
	last := errors.New("no voter tried")
	for time.Now().Before(end) {
		for _, v := range cfg.Ctls {
			t, err := trySessions(cfg.Group, v, end)
			if err == nil {
				return t, nil
			}
			last = fmt.Errorf("voter %d at %v: %w", v.Node, v.Addr, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
	return chunkstore.SessionTable{}, last
}

func trySessions(group uint64, v voter, end time.Time) (t chunkstore.SessionTable, err error) {
	pool := core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0)
	c, err := tcp.Dial(v.Addr, core.NodeID{Node: 1<<31 | rand.Uint32()>>1}, pool, time.Until(end))
	if err != nil {
		return t, err
	}
	defer func() { _ = c.Close() }()
	var msg core.Msg
	if err := meta.EncodeSessionFetch(pool, group, 1, &msg); err != nil {
		return t, err
	}
	if err := c.Send(&msg); err != nil {
		return t, err
	}
	for {
		if err := c.Recv(end, &msg); err != nil {
			return t, err
		}
		g, kind, _, ok := meta.Peek(&msg)
		switch {
		case !ok || g != group:
		case kind == meta.KindSessions:
			err := meta.DecodeSessions(pool, &msg, &t)
			freeMsg(pool, &msg)
			return t, err
		case kind == meta.KindLeader:
			freeMsg(pool, &msg)
			return t, errors.New("it does not lead the control plane")
		}
		freeMsg(pool, &msg)
	}
}

// unfinished is a restore that err stopped once the groups were replaced.
func unfinished(err error) error {
	return fmt.Errorf("the restore is unfinished and the metadata groups answer no client: run it again: %w", err)
}

// groupsAbove is the group ID the restore's new groups must be above for their generation to be
// one no ID handed out so far is in, 0 when the control plane's next group ID is. It refuses a
// restore past the last generation, before anything is replaced.
func groupsAbove(cfg metaConfig) (uint64, error) {
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		return 0, err
	}
	var lowest uint64
	err := readExport(cfg.From, func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			gen, err := meta.RestoreGeneration(kv.Key, kv.Value)
			if err != nil {
				return err
			}
			lowest = max(lowest, gen)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return (&meta.ShardMap{Groups: m.Plans}).RestoreAbove(lowest)
}

// errOtherRestore is a group of this restore another one loads.
var errOtherRestore = errors.New("another meta restore runs at once: let one end, then run it again")

// errOpenGroup is a group that serves clients before it is loaded, as a build from before Load does.
var errOpenGroup = errors.New("runs an older version, which serves clients from a metadata group that is not loaded: stop every storage node and client, finish the upgrade of every node, and run the restore again")

// closedToReads asks each voter of g that answers for one key, which no replica of a group being
// loaded serves; a build from before Load does, and is errOpenGroup.
func closedToReads(peers []voter, m *meta.Membership, g *meta.Group, key []byte, end time.Time) error {
	pool := core.NewPool([][]byte{make([]byte, tcp.MaxData+core.BlockSize)}, 0)
	self := core.NodeID{Node: 1<<31 | rand.Uint32()>>1}
	rd := meta.Read{Start: key, End: append(slices.Clone(key), 0), Limit: 1}
	for _, v := range g.Voters {
		addr, err := loopAddr(peers, m, v)
		if err != nil {
			continue
		}
		deadline := time.Now().Add(attemptWait)
		if deadline.After(end) {
			deadline = end
		}
		a, _, err := tryRead(pool, addr, self, g.ID, rand.Uint64()>>1, &rd, deadline)
		if err == nil && a.Err == nil {
			return fmt.Errorf("group %d: node %d %w", g.ID, v.Node, errOpenGroup)
		}
	}
	return nil
}

// loadExport puts every pair of the export's metadata groups into the groups of m that route it,
// the ID counters moved to the groups' generation, in Txns of one group each, up to their size
// limit, printing each group's count. The groups serve nobody until the last Txns, which open them.
func loadExport(cfg metaConfig, m *meta.Membership, end time.Time, stdout io.Writer) error {
	sm := meta.ShardMap{Groups: m.Plans}
	counts := map[uint64]uint64{}
	load := meta.Load(rand.Uint64())
	at, gen := uint64(0), sm.Generation()
	if gen == 0 || gen > meta.MaxGeneration {
		return fmt.Errorf("the new groups are in generation %d of the cluster's IDs, not 1 to %d", gen, meta.MaxGeneration)
	}
	for i := range m.Plans[1:] {
		g, t := &m.Plans[1+i], load.Begin()
		if r, err := sendTxn(cfg.Peers, m, g, &t, end); err != nil || !load.Began(&r) {
			return fmt.Errorf("group %d: the load's first Txn answered %+v, %w", g.ID, r, cmp.Or(err, errOtherRestore))
		}
		if err := closedToReads(cfg.Peers, m, g, t.Ops[0].Key, end); err != nil {
			return err
		}
	}
	t := meta.Txn{Ops: []meta.Op{load.Check()}}
	flush := func() error {
		if len(t.Ops) == 1 {
			return nil
		}
		g := &m.Plans[slices.IndexFunc(m.Plans, func(g meta.Group) bool { return g.ID == at })]
		if r, err := sendTxn(cfg.Peers, m, g, &t, end); err != nil || r.FailedCheck != -1 {
			return fmt.Errorf("group %d: a load Txn answered %+v, %v", at, r, err)
		}
		counts[at] += uint64(len(t.Ops) - 1)
		t.Ops = t.Ops[:1]
		return nil
	}
	put := func(key, value []byte) error {
		op := meta.Put(slices.Clone(key), slices.Clone(value))
		one := meta.Txn{Ops: []meta.Op{op}}
		g, err := sm.Route(&one)
		if err != nil {
			return fmt.Errorf("pair %x: %w", key, err)
		}
		if g == at {
			t.Ops = append(t.Ops, op)
			if _, err := t.Check(); err == nil {
				return nil
			}
			t.Ops = t.Ops[:len(t.Ops)-1]
		}
		if err := flush(); err != nil {
			return err
		}
		at, t.Ops = g, append(t.Ops, op)
		return nil
	}
	first := meta.VolumeCounter(gen)
	if err := put(first.Key, first.Value); err != nil {
		return err
	}
	ctl := false
	err := readExport(cfg.From, func(b *meta.ExportBlock) error {
		if b.Kind == meta.ExportGroup {
			ctl = b.Ctl
		}
		if ctl {
			return nil
		}
		for _, kv := range b.KVs {
			if bytes.Equal(kv.Key, first.Key) || meta.IsLoadKey(kv.Key) {
				continue
			}
			if err := put(kv.Key, meta.RestoreValue(kv.Key, kv.Value, gen)); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return err
	}
	for i := range m.Plans[1:] {
		g, t := &m.Plans[1+i], load.End()
		if r, err := sendTxn(cfg.Peers, m, g, &t, end); err != nil || !load.Ended(&r) {
			return fmt.Errorf("group %d: the load's last Txn answered %+v, %w", g.ID, r, cmp.Or(err, errOtherRestore))
		}
		_, _ = fmt.Fprintf(stdout, "group %d: loaded %d keys\n", g.ID, counts[g.ID])
	}
	return nil
}

// fileChunks is what an export says of a file's chunks: its attributes and its pending purge entry.
type fileChunks struct {
	attr  meta.Attr
	purge meta.Purge
}

// names reports that the export names chunk i of the file: below its allocation end or its size's
// end, or in its purge entry's range, outside the hole of each.
func (f *fileChunks) names(i uint64) bool {
	a, p := &f.attr, &f.purge
	return i < max(a.AllocEnd, meta.Chunks(a.Size)) && (i < a.HoleLo || i >= a.HoleHi) ||
		p.Start/core.ChunkSize <= i && i < p.End && (i < p.HoleLo || i >= p.HoleHi)
}

// listUnnamed prints each chunk on the stopped disks no inode or purge entry of the export at path
// names, in each pool a volume of the export is in.
func listUnnamed(path string, disks []string, stdout io.Writer) error {
	files := map[core.ChunkID]*fileChunks{}
	file := func(vol uint32, inode uint64) *fileChunks {
		id := core.ChunkID{Volume: core.VolumeID(vol), Inode: core.InodeID(inode)}
		if files[id] == nil {
			files[id] = &fileChunks{}
		}
		return files[id]
	}
	var pools []core.PoolID
	err := readExport(path, func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) != nil {
				continue
			}
			switch {
			case k.Space == meta.SpaceVolume && k.Tag == meta.VolumeRecord && k.Volume != 0:
				if v, err := meta.DecodeVolume(kv.Value); err == nil && !slices.Contains(pools, v.Pool) {
					pools = append(pools, v.Pool)
				}
			case k.Space == meta.SpaceFS && k.Tag == meta.InodeAttr:
				if f := file(k.Volume, k.Inode); meta.DecodeAttr(kv.Value, &f.attr) != nil {
					f.attr = meta.Attr{}
				}
			case k.Space == meta.SpaceFS && k.Tag == meta.SlotPurge:
				if p, err := meta.DecodePurge(kv.Value); err == nil {
					file(k.Volume, k.ID).purge = p
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, d := range disks {
		var unnamed []core.ChunkID
		var held int
		_, err := inspectWith(d, 1, func(st *chunkstore.Store) {
			for _, pool := range pools {
				for _, c := range st.HeldChunks(nil, pool) {
					held++
					f := files[core.ChunkID{Volume: c.Volume, Inode: c.Inode}]
					if f == nil || !f.names(uint64(c.Index)) {
						unnamed = append(unnamed, c)
					}
				}
			}
		})
		if err != nil {
			return fmt.Errorf("disk %s: %w", d, err)
		}
		_, _ = fmt.Fprintf(stdout, "disk %s: %d chunks, %d of them named by no inode of the export\n", d, held, len(unnamed))
		for _, c := range unnamed {
			_, _ = fmt.Fprintf(stdout, "  unnamed chunk: volume %d inode %#x chunk %d\n", c.Volume, c.Inode, c.Index)
		}
	}
	return nil
}
