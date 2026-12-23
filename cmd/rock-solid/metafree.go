package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// freeBatch is how many files' purge entries one Txn adds.
const freeBatch = 256

// listedVolume is what the lists say of a volume: its pool, and of each file the chunks listed, as
// one range but for its widest gap.
type listedVolume struct {
	pool  core.PoolID
	files map[uint64]meta.Purge
}

// readLists reads the unnamed chunks of the saved outputs of `meta restore -disks` at paths, and the
// logs of the disks they are on, each with a list that names it.
func readLists(paths []string) (map[uint32]*listedVolume, map[uint64]string, error) {
	vols, logs := map[uint32]*listedVolume{}, map[uint64]string{}
	for _, path := range paths {
		f, err := os.Open(path)
		if err != nil {
			return nil, nil, err
		}
		in, n := bufio.NewScanner(f), 0
		for in.Scan() {
			n++
			line := strings.TrimSpace(in.Text())
			if !strings.HasPrefix(line, "unnamed chunk:") {
				continue
			}
			var pool, volume, index uint32
			var log, inode uint64
			if _, e := fmt.Sscanf(line, strings.ReplaceAll(unnamedLine, "%#x", "%v"), &log, &pool, &volume, &inode, &index); e != nil || fmt.Sprintf(unnamedLine, log, pool, volume, inode, index) != line {
				err = fmt.Errorf("%s:%d is no chunk as -disks lists one: %q", path, n, line)
				break
			}
			logs[log] = path
			v := vols[volume]
			if v == nil {
				v = &listedVolume{pool: core.PoolID(pool), files: map[uint64]meta.Purge{}}
				vols[volume] = v
			}
			if v.pool != core.PoolID(pool) {
				err = fmt.Errorf("%s:%d: volume %d is in pool %d on another line: %q", path, n, volume, v.pool, line)
				break
			}
			one := meta.Purge{Start: uint64(index) * core.ChunkSize, End: uint64(index) + 1}
			if was, ok := v.files[inode]; ok {
				one = was.Merge(one)
			}
			v.files[inode] = one
		}
		if err := errors.Join(err, in.Err(), f.Close()); err != nil {
			return nil, nil, err
		}
	}
	if len(vols) == 0 {
		return nil, nil, errors.New("the lists name no unnamed chunk, so there is nothing to free")
	}
	return vols, logs, nil
}

// checkLogs refuses the lists that name logs, unless each is of one of disks, those the cluster's nodes
// report now.
func checkLogs(logs map[uint64]string, disks []meta.DiskAddr) error {
	var unknown []string
	for _, log := range slices.Sorted(maps.Keys(logs)) {
		if !slices.ContainsFunc(disks, func(d meta.DiskAddr) bool { return d.Log == log }) {
			unknown = append(unknown, fmt.Sprintf("log %#x in %s", log, logs[log]))
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return fmt.Errorf(`nothing is freed: no node of this cluster reports these disks now: %s
  if a node or disk is down, bring it back and run this again
  if a disk was taken out for good, delete the lines with its log from the lists
  if a list is another cluster's, leave it out`, strings.Join(unknown, ", "))
}

// lostFiles is the files of a volume the cluster has that a restore lost: the volume's record as
// it was read, and the files by inode.
type lostFiles struct {
	volume uint32
	record meta.KV
	inodes []uint64
}

// freeLost frees the chunks the lists cfg names of files and volumes that a restore lost, once the
// operator confirms it on stdin. Only an ID from before the last restore that the metadata does not
// hold is lost: nothing takes such an ID again.
func freeLost(cfg metaConfig, stdin io.Reader, stdout io.Writer) error {
	vols, logs, err := readLists(cfg.Lists)
	if err != nil {
		return err
	}
	var m meta.Membership
	if _, err := sendAdmin(cfg.adminConfig, &meta.Admin{Op: meta.AdminMembership}, &m); err != nil {
		return err
	}
	gen := (&meta.ShardMap{Groups: m.Plans}).Generation()
	if gen == 0 {
		return errors.New("no restore replaced this cluster's metadata, so it lost no file")
	}
	if err := checkLogs(logs, m.Disks); err != nil {
		return err
	}
	read := func(k meta.Key) ([]meta.KV, error) {
		key, err := meta.AppendKey(nil, &k)
		if err != nil {
			return nil, err
		}
		return scanVolumes(cfg.Peers, &m, key, time.Now().Add(cfg.Timeout))
	}
	var whole []uint32
	var lost []lostFiles
	files := 0
	for _, id := range slices.Sorted(maps.Keys(vols)) {
		v := vols[id]
		rec, err := read(meta.Key{Space: meta.SpaceVolume, Volume: id, Tag: meta.VolumeRecord})
		switch {
		case err != nil:
			return err
		case id == 0 || len(rec) == 0 && !meta.RestoredVolume(id, gen):
			_, _ = fmt.Fprintf(stdout, "volume %d: not one a restore lost, so it is left alone\n", id)
			continue
		case len(rec) == 0:
			whole = append(whole, id)
			_, _ = fmt.Fprintf(stdout, "volume %d: lost whole, so every chunk of it is freed, listed or not\n", id)
			continue
		}
		if r, err := meta.DecodeVolume(rec[0].Value); err != nil || r.Deleting {
			_, _ = fmt.Fprintf(stdout, "volume %d: being deleted, which frees all of it\n", id)
			continue
		}
		l := lostFiles{volume: id, record: rec[0]}
		// ponytail: one read and connection a file, minutes for a million files; read ranges of attributes if that is ever slow.
		for _, ino := range slices.Sorted(maps.Keys(v.files)) {
			attr, err := read(meta.Key{Space: meta.SpaceFS, Volume: id, Inode: ino, Tag: meta.InodeAttr})
			switch {
			case err != nil:
				return err
			case len(attr) == 0 && meta.RestoredFile(id, ino, gen):
				l.inodes = append(l.inodes, ino)
			}
		}
		_, _ = fmt.Fprintf(stdout, "volume %d: %d lost files to free, %d files it has and keeps\n", id, len(l.inodes), len(v.files)-len(l.inodes))
		if len(l.inodes) > 0 {
			lost, files = append(lost, l), files+len(l.inodes)
		}
	}
	if files == 0 && len(whole) == 0 {
		_, _ = fmt.Fprintln(stdout, "nothing to free")
		return nil
	}
	_, _ = fmt.Fprintf(stdout, "this frees the data of %d files and %d volumes for good: no other export brings them back after it. To keep some, answer no and delete from every host's list the lines of the file, or for a volume lost whole all lines of the volume\n", files, len(whole))
	if err := confirm(stdin, stdout, cfg.Yes); err != nil {
		return err
	}
	send := func(ops []meta.Op) (meta.Result, error) {
		t := meta.Txn{Ops: ops}
		id, err := (&meta.ShardMap{Groups: m.Plans}).Route(&t)
		if err != nil {
			return meta.Result{}, err
		}
		g := &m.Plans[slices.IndexFunc(m.Plans, func(g meta.Group) bool { return g.ID == id })]
		return sendTxn(cfg.Peers, &m, g, &t, time.Now().Add(cfg.Timeout))
	}
	for _, id := range whole {
		ops := meta.FreeLostVolume(id, vols[id].pool)
		if _, err := send(ops[:]); err != nil {
			return fmt.Errorf("volume %d: %w; run it again", id, err)
		}
	}
	for _, l := range lost {
		if err := freeFiles(l, vols[l.volume].files, send); err != nil {
			return fmt.Errorf("volume %d: %w; run it again", l.volume, err)
		}
	}
	_, _ = fmt.Fprintln(stdout, "the cluster frees them now, in the background")
	return nil
}

// freeFiles adds a purge entry for each file of l, of what files lists. A file whose entry is there
// already, as one a run before this added, is left out.
func freeFiles(l lostFiles, files map[uint64]meta.Purge, send func([]meta.Op) (meta.Result, error)) error {
	for batch := range slices.Chunk(l.inodes, freeBatch) {
		for len(batch) > 0 {
			ops := []meta.Op{meta.Check(l.record.Key, l.record.Value, false)}
			for _, ino := range batch {
				one := meta.FreeLostFile(l.volume, ino, files[ino])
				ops = append(ops, one[:]...)
			}
			r, err := send(ops)
			switch {
			case err != nil:
				return err
			case r.FailedCheck == 0:
				return errors.New("its record changed meanwhile")
			case r.FailedCheck > 0:
				i := (r.FailedCheck - 1) / 3
				batch = slices.Delete(batch, i, i+1)
				continue
			}
			batch = nil
		}
	}
	return nil
}
