package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// maxClient keeps a client's number inside the low bits of its writers' IDs.
const maxClient = 7

const word = 8

type workload struct {
	dir, stop   string
	files, size int
	pause       time.Duration

	rec    *recorder
	rng    *rand.Rand
	client uint32
	seq    uint32
	buf    []byte
}

// recorder appends one client's events to its host's history file, each in one O_APPEND write.
type recorder struct {
	f      *os.File
	client uint32
	op     uint64
	event  [sim.EventBytes]byte
	err    error
}

func raw() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC_RAW, &ts); err != nil {
		panic(err)
	}
	return ts.Nano()
}

// do records call as one operation with input in: its start rounded down, its end rounded up.
func (r *recorder) do(in [sim.OpWords]uint64, call func() [sim.OpWords]uint64) [sim.OpWords]uint64 {
	r.op++
	r.put(false, core.Tick(raw()/1000), in)
	out := call()
	r.put(true, core.Tick((raw()+999)/1000), out)
	return out
}

func (r *recorder) put(complete bool, t core.Tick, words [sim.OpWords]uint64) {
	sim.PutEvent(&r.event, complete, r.client, r.op, t, words)
	if _, err := r.f.Write(r.event[:]); err != nil && r.err == nil {
		r.err = err
	}
}

func (w *workload) run(out string, client uint32, seed uint64) error {
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := os.MkdirAll(w.dir, 0o755); err != nil {
		return err
	}
	w.rec, w.client, w.rng = &recorder{f: f, client: client}, client, rand.New(rand.NewPCG(seed, uint64(client)))
	w.buf = make([]byte, w.size)
	for w.rec.err == nil {
		if _, err := os.Stat(w.stop); err == nil {
			return nil
		}
		path, began, turn := filepath.Join(w.dir, fmt.Sprintf("f%d", w.rng.IntN(w.files))), time.Now().Unix(), w.read
		if w.rng.IntN(2) == 0 {
			turn = w.write
		}
		if err := turn(path); err != nil {
			fmt.Println(began, err)
		}
		time.Sleep(w.pause)
	}
	return w.rec.err
}

func code(err error) uint64 {
	var e unix.Errno
	if errors.As(err, &e) {
		return uint64(e)
	}
	if err != nil {
		return uint64(unix.EIO)
	}
	return 0
}

// named stands for path's last element in an open's record: a failed open has no inode to tell its file by.
func named(path string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(filepath.Base(path)))
	return h.Sum64()
}

func (w *workload) open(path string, flags int) (*os.File, uint64, error) {
	var f *os.File
	var ino uint64
	var err error
	w.rec.do([sim.OpWords]uint64{sim.FileOpen, uint64(flags), named(path)}, func() [sim.OpWords]uint64 {
		var st unix.Stat_t
		if f, err = os.OpenFile(path, flags, 0o644); err == nil {
			if err = unix.Fstat(int(f.Fd()), &st); err != nil {
				_ = f.Close()
			}
			ino = st.Ino
		}
		return [sim.OpWords]uint64{code(err), ino}
	})
	return f, ino, err
}

// close ends a turn that failed with cause, if any: its close is then recorded as failed whatever it
// returns, as a turn cut short did not write every byte below its end.
func (w *workload) close(f *os.File, ino uint64, cause error) error {
	err := cause
	w.rec.do([sim.OpWords]uint64{sim.FileClose | ino<<8}, func() [sim.OpWords]uint64 {
		if e := f.Close(); err == nil && e != nil {
			err = fmt.Errorf("close: %w", e)
		}
		return [sim.OpWords]uint64{code(err)}
	})
	return err
}

// lock takes the flock on path's lock file, as one operation with what the wait for its holder takes.
func (w *workload) lock(path string) (*os.File, error) {
	var f *os.File
	var err error
	w.rec.do([sim.OpWords]uint64{sim.FileLock, unix.LOCK_EX}, func() [sim.OpWords]uint64 {
		if f, err = os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o644); err != nil {
			return [sim.OpWords]uint64{code(err)}
		}
		for {
			if err = unix.Flock(int(f.Fd()), unix.LOCK_EX); !errors.Is(err, unix.EINTR) {
				break
			}
		}
		if err != nil {
			err = fmt.Errorf("flock %s: %w", path, err)
			_ = f.Close()
		}
		return [sim.OpWords]uint64{code(err)}
	})
	return f, err
}

// readWhole reads the file in pieces, records each, and returns the highest writer ID and the size it saw.
func (w *workload) readWhole(f *os.File, ino uint64) (id uint32, size int, err error) {
	for off := 0; off < w.size; {
		n := min(w.piece(), w.size-off)
		b, got := w.buf[:n], 0
		w.rec.do([sim.OpWords]uint64{sim.FileRead | ino<<8, uint64(off), uint64(n)}, func() [sim.OpWords]uint64 {
			got, err = f.ReadAt(b, int64(off))
			if errors.Is(err, io.EOF) {
				err = nil
			}
			least, zero := words(b[:got], uint64(off))
			return [sim.OpWords]uint64{code(err), uint64(got), least, zero}
		})
		if err != nil {
			return 0, 0, err
		}
		for i := 0; i+word <= got; i += word {
			id = max(id, uint32(binary.LittleEndian.Uint64(b[i:])>>32))
		}
		off += got
		size = off
		if got < n {
			break
		}
	}
	return id, size, nil
}

// words says what a read's words name, as sim's file operations record it: the least writer ID among
// those not zero, a word of another offset counting as ID 0, and the offset of the first zero word.
func words(b []byte, off uint64) (least, zero uint64) {
	least, zero = ^uint64(0), off+uint64(len(b))
	for i := 0; i+word <= len(b); i += word {
		v, at := binary.LittleEndian.Uint64(b[i:]), off+uint64(i)
		switch {
		case v == 0:
			zero = min(zero, at)
		case uint64(uint32(v)) != at/word:
			least = 0
		default:
			least = min(least, v>>32)
		}
	}
	return least, zero
}

func (w *workload) piece() int { return (1 + w.rng.IntN(16)) * 4096 }

func (w *workload) read(path string) (err error) {
	f, ino, err := w.open(path, os.O_RDONLY)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { err = w.close(f, ino, err) }()
	_, _, err = w.readWhole(f, ino)
	return err
}

func (w *workload) write(path string) (err error) {
	lock, err := w.lock(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	f, ino, err := w.open(path, os.O_RDWR|os.O_CREATE)
	if err != nil {
		return err
	}
	defer func() { err = w.close(f, ino, err) }()
	// A fence fails every call on a file opened before it. This write going through says none came
	// between the lock and the open, so a later one, which frees the lock, also fails f's writes.
	if _, err = lock.WriteAt([]byte("held"), 0); err == nil {
		err = lock.Sync()
	}
	if err != nil {
		return err
	}
	last, size, err := w.readWhole(f, ino)
	if err != nil {
		return err
	}
	w.seq = max(w.seq, last>>3) + 1
	id := uint64(w.seq<<3 | w.client)
	size = min(w.size, size+w.piece())
	var starts []int
	for off := 0; off < size; off += 32 << 10 {
		starts = append(starts, off)
	}
	w.rng.Shuffle(len(starts), func(i, j int) { starts[i], starts[j] = starts[j], starts[i] })
	for _, off := range starts {
		b := w.buf[:min(32<<10, size-off)]
		for i := 0; i < len(b); i += word {
			binary.LittleEndian.PutUint64(b[i:], id<<32|uint64(off+i)/word)
		}
		w.rec.do([sim.OpWords]uint64{sim.FileWrite | ino<<8, uint64(off), uint64(len(b)), id<<32 | uint64(off)/word}, func() [sim.OpWords]uint64 {
			var n int
			n, err = f.WriteAt(b, int64(off))
			return [sim.OpWords]uint64{code(err), uint64(n)}
		})
		if err != nil {
			return err
		}
	}
	if w.rng.IntN(2) == 0 {
		w.rec.do([sim.OpWords]uint64{sim.FileFsync | ino<<8}, func() [sim.OpWords]uint64 {
			err = f.Sync()
			return [sim.OpWords]uint64{code(err)}
		})
	}
	return err
}
