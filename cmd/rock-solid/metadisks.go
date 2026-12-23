package main

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// fileChunks is what an export says of a file's chunks: its attributes and its pending purge entry.
type fileChunks struct {
	attr  meta.Attr
	purge meta.Purge
}

// names reports that chunk i is the restored file's: below its size, where a restore keeps what the
// disks hold, or in its allocation past it or in its purge entry's range, outside the hole of each.
func (f *fileChunks) names(i uint64) bool {
	a, p := &f.attr, &f.purge
	return i < meta.Chunks(a.Size) || a.Holds(i, i) ||
		p.Start/core.ChunkSize <= i && i < p.End && (i < p.HoleLo || i >= p.HoleHi)
}

// had reports that chunk i may have held bytes of the file, below its size, when it was exported.
func (f *fileChunks) had(i uint64) bool { return i < meta.Chunks(f.attr.Size) && f.attr.Holds(i, i) }

// fileID names a file of the cluster.
type fileID struct {
	volume core.VolumeID
	inode  core.InodeID
}

// exported is what an export says of the chunks on the cluster's disks: each file's, the pools its
// volumes use, and the disks the control plane knew.
type exported struct {
	files map[fileID]*fileChunks
	pools []core.PoolID
	disks []meta.DiskEntry
}

// readExported is what the export at path says of the chunks on the disks, an error when it holds a
// volume or a disk this build cannot read, whose files or marks the list would leave out unsaid.
func readExported(path string) (*exported, error) {
	ex := &exported{files: map[fileID]*fileChunks{}}
	file := func(vol uint32, inode uint64) *fileChunks {
		id := fileID{core.VolumeID(vol), core.InodeID(inode)}
		if ex.files[id] == nil {
			ex.files[id] = &fileChunks{}
		}
		return ex.files[id]
	}
	var unknown error
	err := exportKeys(path, func(k *meta.Key, value []byte) {
		switch {
		case k.Space == meta.SpaceVolume && k.Tag == meta.VolumeRecord && k.Volume != 0:
			v, err := meta.DecodeVolume(value)
			if err != nil {
				unknown = cmp.Or(unknown, fmt.Errorf("the export's record of volume %d does not decode, so nothing is listed; try the rock-solid that wrote the export: %w", k.Volume, err))
			} else if !slices.Contains(ex.pools, v.Pool) {
				ex.pools = append(ex.pools, v.Pool)
			}
		case k.Space == meta.SpaceFS && k.Tag == meta.InodeAttr:
			if f := file(k.Volume, k.Inode); meta.DecodeAttr(value, &f.attr) != nil {
				f.attr = meta.Attr{}
			}
		case k.Space == meta.SpaceFS && k.Tag == meta.SlotPurge:
			if p, err := meta.DecodePurge(value); err == nil {
				file(k.Volume, k.ID).purge = p
			}
		case k.Space == meta.SpaceCtl:
			d, ok, err := meta.ExportedDisk(k, value)
			if err != nil {
				unknown = cmp.Or(unknown, fmt.Errorf("the export's record of disk %d does not decode, so nothing is listed; try the rock-solid that wrote the export: %w", binary.BigEndian.Uint32(k.Name), err))
			} else if ok && !d.Gone {
				ex.disks = append(ex.disks, d)
			}
		}
	})
	return ex, cmp.Or(err, unknown)
}

// exportKeys hands each pair of the export at path whose key decodes to f.
func exportKeys(path string, f func(k *meta.Key, value []byte)) error {
	return readExport(path, func(b *meta.ExportBlock) error {
		for _, kv := range b.KVs {
			var k meta.Key
			if meta.DecodeKey(kv.Key, &k) == nil {
				f(&k, kv.Value)
			}
		}
		return nil
	})
}

// listLimits is what the disks cannot show of any file, which ends every list.
const listLimits = "no list shows a file that was cut shorter, emptied and written again, or had a hole punched within 4 MiB since the export: it may read zeros or newer bytes"

// listDisks prints, of the stopped disks, each chunk no inode or purge entry of the export at path
// names, in each pool a volume of the export is in, each file of the export that lost chunks or may
// have, by what these disks know, and what they cannot tell.
func listDisks(path string, disks []string, stdout io.Writer) error {
	ex, err := readExported(path)
	if err != nil {
		return err
	}
	var held []chunkstore.HeldChunk
	var unread error
	read := 0
	for _, d := range disks {
		first, log, listed := len(held), uint64(0), false
		_, err := inspectWith(d, 1, func(st *chunkstore.Store) {
			for _, pool := range ex.pools {
				held = st.HeldChunks(held, pool)
			}
			log, listed = st.Log().Superblock().LogID, true
		})
		if err != nil && listed {
			_, _ = fmt.Fprintf(stdout, "disk %s: its chunks are listed, though %v\n", d, err)
		} else if err != nil {
			err = fmt.Errorf("disk %s was not read, so what it freed is not listed: %w", d, err)
			_, _ = fmt.Fprintln(stdout, err)
			unread = errors.Join(unread, err)
			continue
		}
		ex.disks = slices.DeleteFunc(ex.disks, func(e meta.DiskEntry) bool { return e.Log == log })
		listUnnamed(d, log, ex.files, held[first:], stdout)
		read++
	}
	if read == 0 {
		return unread
	}
	if err := listFreed(path, ex, held, stdout); err != nil {
		return errors.Join(err, unread)
	}
	if len(ex.disks) > 0 {
		var on []string
		for _, d := range ex.disks {
			on = append(on, fmt.Sprintf("disk %d of node %d", d.ID, d.Node))
		}
		_, _ = fmt.Fprintf(stdout, "not read here, so list them too: %s, and any disk added since the export\n", strings.Join(on, ", "))
	}
	_, _ = fmt.Fprintln(stdout, listLimits)
	return unread
}

// unnamedLine is how listUnnamed prints a chunk and readLists reads one back. The log is the disk's, a
// random number by which the cluster knows the disk, so that no other cluster takes the line for its own.
const unnamedLine = "unnamed chunk: log %#x pool %d volume %d inode %#x chunk %d"

// listUnnamed prints each chunk disk, whose log is log, holds data of that files do not name.
func listUnnamed(disk string, log uint64, files map[fileID]*fileChunks, held []chunkstore.HeldChunk, stdout io.Writer) {
	var data int
	var unnamed []chunkstore.HeldChunk
	for _, h := range held {
		if !h.Data {
			continue
		}
		data++
		if f := files[fileID{h.Chunk.Volume, h.Chunk.Inode}]; f == nil || !f.names(uint64(h.Chunk.Index)) {
			unnamed = append(unnamed, h)
		}
	}
	_, _ = fmt.Fprintf(stdout, "disk %s: %d chunks, %d of them named by no inode of the export\n", disk, data, len(unnamed))
	for _, h := range unnamed {
		_, _ = fmt.Fprintf(stdout, "  "+unnamedLine+"\n", log, h.Pool, h.Chunk.Volume, uint64(h.Chunk.Inode), h.Chunk.Index)
	}
}

// lostFile is a file of an export, the chunks of it freed since, and how many more a newer version
// that no disk read holds may have freed.
type lostFile struct {
	id     fileID
	freed  []uint32
	unsure int
}

// lostOf is each of files that may have held a chunk whose newest version in held is a tombstone, or
// is known of and not held, by volume and inode.
func lostOf(files map[fileID]*fileChunks, held []chunkstore.HeldChunk) (lost []lostFile) {
	newest := map[core.ChunkID]chunkstore.HeldChunk{}
	for _, h := range held {
		if f := files[fileID{h.Chunk.Volume, h.Chunk.Inode}]; f == nil || !f.had(uint64(h.Chunk.Index)) {
			continue
		}
		was, ok := newest[h.Chunk]
		known := max(h.Newest, was.Newest)
		if ok && was.Version >= h.Version {
			h = was
		}
		h.Newest = known
		newest[h.Chunk] = h
	}
	at := map[fileID]int{}
	for c, h := range newest {
		if !h.Freed && h.Newest <= h.Version {
			continue
		}
		id := fileID{c.Volume, c.Inode}
		i, ok := at[id]
		if !ok {
			i, at[id] = len(lost), len(lost)
			lost = append(lost, lostFile{id: id})
		}
		if h.Freed {
			lost[i].freed = append(lost[i].freed, c.Index)
		} else {
			lost[i].unsure++
		}
	}
	for _, f := range lost {
		slices.Sort(f.freed)
	}
	slices.SortFunc(lost, func(a, b lostFile) int {
		return cmp.Or(cmp.Compare(a.id.volume, b.id.volume), cmp.Compare(a.id.inode, b.id.inode))
	})
	return lost
}

// listFreed prints each file of ex, the export at path, that may have lost chunks on these disks, by
// its path: first those the disks freed chunks of, then those a disk missed a newer version of.
func listFreed(path string, ex *exported, held []chunkstore.HeldChunk, stdout io.Writer) error {
	lost := lostOf(ex.files, held)
	names, err := exportPaths(path, lost)
	if err != nil {
		return err
	}
	var freed, unsure []string
	for i, f := range lost {
		if len(f.freed) > 0 {
			freed = append(freed, fmt.Sprintf("%s: %d of its %d chunks of 4 MiB, the first at byte %d",
				names[i], len(f.freed), meta.Chunks(ex.files[f.id].attr.Size), uint64(f.freed[0])*core.ChunkSize))
		} else {
			unsure = append(unsure, fmt.Sprintf("%s: %d of its %d chunks of 4 MiB", names[i], f.unsure, meta.Chunks(ex.files[f.id].attr.Size)))
		}
	}
	if len(unsure) > 0 {
		_, _ = fmt.Fprintf(stdout, "%s of the export these disks cannot tell of, as they lack a newer version of a chunk: only a disk that has it can list the file as lost:\n", fileCount(len(unsure)))
		for _, f := range unsure {
			_, _ = fmt.Fprintf(stdout, "  cannot tell: %s\n", f)
		}
	}
	switch {
	case len(freed) > 0:
		_, _ = fmt.Fprintf(stdout, "%s of the export may have lost data, reading zeros there once restored:\n", fileCount(len(freed)))
	case len(unsure) > 0:
		_, _ = fmt.Fprintf(stdout, "the disks read know of no freed chunk of a file of the export, but cannot tell of %s, above\n", fileCount(len(unsure)))
	default:
		_, _ = fmt.Fprintln(stdout, "the disks read know of no freed chunk of a file of the export")
	}
	for _, f := range freed {
		_, _ = fmt.Fprintf(stdout, "  may have lost data: %s\n", f)
	}
	return nil
}

func fileCount(n int) string {
	if n == 1 {
		return "1 file"
	}
	return fmt.Sprintf("%d files", n)
}

// exportPaths is the path in its volume of each file of lost, by the export at path: one of its
// links, or its inode number when it had none.
func exportPaths(path string, lost []lostFile) ([]string, error) {
	type entry struct {
		dir  core.InodeID
		name string
	}
	at := map[fileID]entry{}
	for _, f := range lost {
		at[f.id] = entry{}
	}
	volumes := map[core.VolumeID]string{}
	err := exportKeys(path, func(k *meta.Key, value []byte) {
		switch {
		case k.Space == meta.SpaceVolume && k.Tag == meta.VolumeName && len(value) == 8:
			volumes[core.VolumeID(uint32(binary.BigEndian.Uint64(value)))] = " (" + string(k.Name) + ")"
		case k.Space == meta.SpaceFS && k.Tag == meta.InodeEntry:
			child, mode, err := meta.DecodeEntry(value)
			id := fileID{core.VolumeID(k.Volume), core.InodeID(child)}
			if _, ok := at[id]; err == nil && (ok || mode == meta.ModeDir) {
				at[id] = entry{core.InodeID(k.Inode), string(k.Name)}
			}
		}
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, len(lost))
	for i, f := range lost {
		name := ""
		for id, depth := f.id, 0; depth <= len(at); depth++ {
			e := at[id]
			if e.name == "" {
				break
			}
			name, id.inode = "/"+e.name+name, e.dir
		}
		if name == "" {
			name = fmt.Sprintf("inode %#x, which no directory of the export names", f.id.inode)
		}
		names[i] = printable(fmt.Sprintf("volume %d%s %s", f.id.volume, volumes[f.id.volume], name))
	}
	return names, nil
}

// printable is s, quoted if it holds a character that would break its line or drive the terminal.
func printable(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !strconv.IsPrint(r) || r == utf8.RuneError }) {
		return strconv.Quote(s)
	}
	return s
}
