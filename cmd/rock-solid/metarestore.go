package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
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
	_, _ = fmt.Fprintf(stdout, "every metadata group is replaced by the export's, written %s: a metadata change since is lost, a file created since is gone and one deleted since may have lost its bytes; a client still mounted keeps names the restore drops, so unmount every one first\n", at.Format(time.RFC3339))
	if err := confirm(stdin, stdout, cfg.Yes); err != nil {
		return err
	}
	restore := meta.Admin{Op: meta.AdminRestore}
	if restore.Above, err = groupsAbove(cfg); err != nil {
		return err
	}
	end := time.Now().Add(cfg.Timeout)
	for {
		an, err := sendAdmin(cfg.adminConfig, &restore, nil)
		if err != nil {
			return err
		}
		if an.Refused == "" {
			break
		}
		if !strings.Contains(an.Refused, meta.ErrNodesReport.Error()) || time.Now().After(end) {
			return fmt.Errorf("the control plane refused the restore: %s", an.Refused)
		}
		time.Sleep(time.Second)
	}
	var m meta.Membership
	_, _ = fmt.Fprintln(stdout, "every metadata group is replaced by an empty one: start the storage nodes")
	for {
		if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
			return err
		}
		if !slices.ContainsFunc(m.Plans[1:], func(g meta.Group) bool { return len(g.Voters) == 0 }) {
			break
		}
		if time.Now().After(end) {
			return errors.New("no node took the new groups' voters within -timeout")
		}
		time.Sleep(time.Second)
	}
	return loadExport(cfg, &m, end, stdout)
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

// loadExport puts every pair of the export's metadata groups into the groups of m that route it,
// the ID counters moved to the groups' generation, in Txns of one group each, up to their size
// limit, printing each group's count. The volume ID counter goes first, so that a volume created
// while the rest loads takes no ID used before.
func loadExport(cfg metaConfig, m *meta.Membership, end time.Time, stdout io.Writer) error {
	sm := meta.ShardMap{Groups: m.Plans}
	counts := map[uint64]uint64{}
	var t meta.Txn
	at, gen := uint64(0), sm.Generation()
	if gen == 0 || gen > meta.MaxGeneration {
		return fmt.Errorf("the new groups are in generation %d of the cluster's IDs, not 1 to %d", gen, meta.MaxGeneration)
	}
	flush := func() error {
		if len(t.Ops) == 0 {
			return nil
		}
		g := &m.Plans[slices.IndexFunc(m.Plans, func(g meta.Group) bool { return g.ID == at })]
		if r, err := sendTxn(cfg.Peers, m, g, &t, end); err != nil || r.FailedCheck != -1 {
			return fmt.Errorf("group %d: a load Txn answered %+v, %v", at, r, err)
		}
		counts[at] += uint64(len(t.Ops))
		t.Ops = t.Ops[:0]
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
			if bytes.Equal(kv.Key, first.Key) {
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
	for _, g := range m.Plans[1:] {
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
