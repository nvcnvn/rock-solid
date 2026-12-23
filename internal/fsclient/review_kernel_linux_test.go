package fsclient

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/fuseproto"
	"github.com/nvcnvn/rock-solid/internal/meta"
	"github.com/nvcnvn/rock-solid/internal/sim"
)

// result is a read's length and first byte: 1 for old bytes, 2 for another node's.
type result struct {
	n int
	b byte
}

// realMount serves h's machine to this machine's kernel; one goroutine owns h, and others reach it by do.
type realMount struct {
	*mount
	dir    string
	fd     int
	calls  chan func()
	frames chan []byte
	// first is called with each request before the machine takes it; it reports whether it served it.
	first func(r *fuseproto.Request) bool
	seen  map[fuseproto.Opcode]int
}

func newRealMount(t *testing.T, cfg Config) *realMount {
	base := os.Getenv("RS_FUSE_DIR")
	if base == "" {
		t.Skip("RS_FUSE_DIR names no directory to mount under")
	}
	dir, err := os.MkdirTemp(base, "mnt")
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open("/dev/fuse", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,allow_other,default_permissions", fd)
	if err := unix.Mount("rock-solid:review", dir, "fuse.rock-solid", unix.MS_NOSUID|unix.MS_NODEV, data); err != nil {
		t.Fatal(err)
	}
	h := newMount(t, cfg)
	h.ctx.Pool = sim.NewPool(256<<20, 1<<20+4096)
	r := &realMount{mount: h, dir: dir, fd: fd, calls: make(chan func()), frames: make(chan []byte, 256), seen: map[fuseproto.Opcode]int{}}
	go func() {
		defer close(r.frames)
		for {
			b := make([]byte, MaxWrite+4096)
			n, err := unix.Read(fd, b)
			if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ENOENT) {
				continue
			}
			if err != nil {
				return
			}
			r.frames <- b[:n]
		}
	}()
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		for {
			select {
			case f := <-r.calls:
				r.clock(start)
				f()
				r.flush()
			case b, ok := <-r.frames:
				if !ok {
					return
				}
				r.clock(start)
				r.serveFrame(b)
				r.flush()
			}
		}
	}()
	stop := time.AfterFunc(40*time.Second, func() { _ = unix.Unmount(dir, unix.MNT_FORCE|unix.MNT_DETACH) })
	t.Cleanup(func() {
		stop.Stop()
		_ = unix.Unmount(dir, unix.MNT_FORCE|unix.MNT_DETACH)
		<-done
		_ = unix.Close(fd)
		_ = os.Remove(dir)
	})
	return r
}

func (r *realMount) clock(start time.Time) {
	r.ctx.Now = core.Tick(time.Since(start).Microseconds()) + 1
	r.now = time.Now().UnixNano()
}

func (r *realMount) flush() {
	r.serve()
	for i, b := range r.replies {
		if i > 0 && replyGap > 0 {
			time.Sleep(replyGap)
		}
		_, _ = unix.Write(r.fd, b)
	}
	r.replies = r.replies[:0]
}

// replyGap, $RS_REPLY_GAP, is a wait between two replies of one flush: what a daemon that held a SETATTR's
// answer back behind the later requests' would give their threads to take theirs first.
var replyGap, _ = time.ParseDuration(os.Getenv("RS_REPLY_GAP"))

func (r *realMount) serveFrame(b []byte) {
	var rq fuseproto.Request
	err := fuseproto.Decode(b, &rq)
	r.seen[rq.Opcode]++
	switch {
	case errors.Is(err, fuseproto.ErrOpcode):
		r.replies = append(r.replies, fuseproto.AppendError(nil, binary.LittleEndian.Uint64(b[8:]), fuseproto.ENOSYS))
	case err != nil:
		r.replies = append(r.replies, fuseproto.AppendError(nil, binary.LittleEndian.Uint64(b[8:]), fuseproto.EIO))
	case rq.Opcode == fuseproto.OpInit:
		o, _ := Negotiate(&rq.Init)
		r.replies = append(r.replies, fuseproto.AppendInit(nil, rq.Unique, &o))
	case r.first != nil && r.first(&rq):
	default:
		r.m.Request(&r.ctx, r.now, &rq, &r.out)
	}
}

// do runs f on the goroutine that owns the machine.
func (r *realMount) do(f func()) {
	c := make(chan struct{})
	r.calls <- func() { f(); close(c) }
	<-c
}

// otherNodeCloses stores data as another node's write and close of ino does.
func (r *realMount) otherNodeCloses(ino uint64, data []byte) {
	r.data[ino] = bytes.Clone(data)
	a := r.attr(ino)
	a.Size, a.Mtime = uint64(len(data)), max(a.Mtime+1, r.now)
	a.Ctime = max(a.Ctime+1, a.Mtime)
	r.setAttr(ino, a)
}

// holdLanded has the next request of opcode op go on to its Txn, which lands, with its answer held; the
// call it returns gives the machine that answer.
func (r *realMount) holdLanded(op fuseproto.Opcode, landed chan<- struct{}) (answer func()) {
	var tok uint64
	var res meta.Result
	r.first = func(q *fuseproto.Request) bool {
		if q.Opcode != op {
			return false
		}
		r.first = nil
		r.serve()
		r.held = true
		r.m.Request(&r.ctx, r.now, q, &r.out)
		r.serve()
		r.settleToTxn()
		s := r.takeSent()[0]
		tok, res = s.Token, r.apply(s.Txn)
		r.held = false
		close(landed)
		return true
	}
	return func() { r.m.TxnDone(&r.ctx, tok, &res, nil, &r.out) }
}

// A read(2) through an open handle, called after another node's close, while a chmod, a utimes or a link of
// the file on the reader's node has landed and is not answered. It counts the reads that miss the close.
func TestReviewRealKernelReadBesideALateAnswer(t *testing.T) {
	const rounds = 200
	for _, c := range []struct {
		name string
		op   fuseproto.Opcode
		call func(path string, i int) error
	}{
		{"chmod", fuseproto.OpSetattr, func(p string, i int) error { return os.Chmod(p, os.FileMode(0o600+i%8)) }},
		{"utimes", fuseproto.OpSetattr, func(p string, i int) error { return os.Chtimes(p, time.Unix(int64(i), 0), time.Unix(int64(i), 0)) }},
		{"link", fuseproto.OpLink, func(p string, i int) error { return os.Link(p, fmt.Sprintf("%s.%d", p, i)) }},
		{"truncate to its size", fuseproto.OpSetattr, func(p string, _ int) error { return os.Truncate(p, 4096) }},
	} {
		for _, grow := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, the close grows the file %v", c.name, grow), func(t *testing.T) {
				r := newRealMount(t, Config{Strict: true})
				missed := map[string]int{}
				for i := range rounds {
					path := filepath.Join(r.dir, fmt.Sprintf("f%d", i))
					old, fresh := bytes.Repeat([]byte{1}, 4096), bytes.Repeat([]byte{2}, 4096)
					if grow {
						fresh = bytes.Repeat([]byte{2}, 8192)
					}
					if err := os.WriteFile(path, old, 0o644); err != nil {
						t.Fatal(err)
					}
					f, err := os.Open(path)
					if err != nil {
						t.Fatal(err)
					}
					st, err := f.Stat()
					if err != nil {
						t.Fatal(err)
					}
					ino := inodeOf(st)
					buf := make([]byte, 16384)
					if n, _ := unix.Pread(int(f.Fd()), buf, 0); n != 4096 || buf[0] != 1 {
						t.Fatalf("the first read gave %d bytes of %d", n, buf[0])
					}
					landed, asked := make(chan struct{}), make(chan struct{})
					var answer func()
					r.do(func() { answer = r.holdLanded(c.op, landed) })
					called := make(chan error, 1)
					go func() { called <- c.call(path, i) }()
					<-landed
					r.do(func() {
						r.otherNodeCloses(ino, fresh)
						r.first = func(q *fuseproto.Request) bool {
							if q.Opcode != fuseproto.OpGetattr {
								return false
							}
							r.first = nil
							r.held = true
							r.m.Request(&r.ctx, r.now, q, &r.out)
							r.serve()
							close(asked)
							return true
						}
					})
					read := make(chan result, 1)
					go func() {
						n, _ := unix.Pread(int(f.Fd()), buf, 0)
						read <- result{n, buf[0]}
					}()
					<-asked
					r.do(answer)
					time.Sleep(3 * time.Millisecond)
					r.do(func() {
						r.held = false
						r.settle()
					})
					if err := <-called; err != nil {
						t.Fatalf("the call failed: %v", err)
					}
					switch got := <-read; {
					case got.n < len(fresh):
						missed["ended at the old size"]++
					case got.b != 2:
						missed["the new size with old bytes in the first page"]++
					}
					if n, _ := unix.Pread(int(f.Fd()), buf, 0); n != len(fresh) || buf[0] != 2 {
						t.Errorf("the next read gave %d bytes of %d too", n, buf[0])
					}
					_ = f.Close()
				}
				t.Logf("of %d reads, those that missed the close: %v", rounds, missed)
				if len(missed) > 0 && grow {
					t.Errorf("reads missed another node's close that grew the file")
				}
			})
		}
	}
}

// linkedElsewhere stores name in the root as a further name of ino, made by another node.
func (r *realMount) linkedElsewhere(name string, ino uint64) {
	a := r.attr(ino)
	f := meta.FS{Volume: vol}
	if err := f.Link(meta.RootInode, 0, []byte(name), ino, &a, r.now); err != nil {
		r.t.Error(err)
		return
	}
	if res := r.apply(&f.Txn); res.FailedCheck != -1 {
		r.t.Error(res)
	}
}

// A read(2) called after another node's close, in a lapse of the lease, while an open(2) with O_CREAT of the
// file on the reader's node, whose fetch was served before that close, is answered in the lapse.
func TestReviewRealKernelReadInALapseBesideAnOpenThatCreates(t *testing.T) {
	const rounds = 300
	r := newRealMount(t, Config{Strict: true})
	missed := map[result]int{}
	for i := range rounds {
		path := filepath.Join(r.dir, fmt.Sprintf("f%d", i))
		other := fmt.Sprintf("g%d", i)
		old, fresh := bytes.Repeat([]byte{1}, 4096), bytes.Repeat([]byte{2}, 8192)
		if err := os.WriteFile(path, old, 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		ino := inodeOf(st)
		buf := make([]byte, 16384)
		if n, _ := unix.Pread(int(f.Fd()), buf, 0); n != 4096 {
			t.Fatalf("the first read gave %d bytes", n)
		}
		// The kernel finds the name free; another node then gives it to the file, so the CREATE finds it.
		fetching, asked := make(chan struct{}), make(chan struct{})
		var rd Read
		var served []meta.KV
		var waiting []*fuseproto.Request
		r.do(func() {
			r.first = func(q *fuseproto.Request) bool {
				if r.m.left == 0 {
					// The mount holds what it reads in a lapse (Mount.Request).
					c := *q
					c.Name, c.Data = bytes.Clone(q.Name), bytes.Clone(q.Data)
					if waiting = append(waiting, &c); len(waiting) == 1 {
						close(asked)
					}
					return true
				}
				switch q.Opcode {
				case fuseproto.OpLookup:
					r.linkedElsewhere(other, ino)
					r.replies = append(r.replies, fuseproto.AppendError(nil, q.Unique, ENOENT))
					return true
				case fuseproto.OpCreate:
					r.held = true
					r.m.Request(&r.ctx, r.now, q, &r.out)
					r.serve()
					for len(r.sent) > 0 || r.reads[0].Reg == meta.RegNone {
						if len(r.sent) > 0 {
							for _, x := range r.takeSent() {
								r.answerTxn(x)
							}
						} else {
							x := r.reads[0]
							r.reads = r.reads[1:]
							r.answerRead(x)
						}
						r.serve()
					}
					rd = r.take()[0]
					served = r.scanNow(rd)
					close(fetching)
					return true
				}
				return false
			}
		})
		opened := make(chan int, 1)
		go func() {
			fd, err := unix.Open(filepath.Join(r.dir, other), unix.O_CREAT|unix.O_RDONLY|unix.O_CLOEXEC, 0o644)
			if err != nil {
				t.Errorf("the open: %v", err)
			}
			opened <- fd
		}()
		<-fetching
		r.do(func() {
			r.m.left = 0
			r.otherNodeCloses(ino, fresh)
		})
		read := make(chan result, 1)
		go func() {
			n, _ := unix.Pread(int(f.Fd()), buf, 0)
			read <- result{n, buf[0]}
		}()
		<-asked
		r.do(func() {
			r.m.ReadDone(&r.ctx, rd.Token, served, &r.out)
			r.serve()
			for _, p := range r.openers {
				r.m.OpenerDone(&r.ctx, p.Token, &Creds{Override: true}, &r.out)
			}
			r.openers = nil
			r.held = false
		})
		time.Sleep(3 * time.Millisecond)
		r.do(func() {
			r.first = nil
			r.held = true
			r.m.left = meta.SessionLease
			r.m.Leased(&r.ctx, &r.out)
			r.serve()
			for _, q := range waiting {
				r.m.Request(&r.ctx, r.now, q, &r.out)
				r.serve()
			}
			r.held = false
			r.settle()
		})
		_ = unix.Close(<-opened)
		if got := <-read; got.n != len(fresh) || got.b != 2 {
			missed[got]++
		}
		_ = f.Close()
	}
	if len(missed) > 0 {
		t.Errorf("of %d reads, those that missed the close, by length and first byte: %v", rounds, missed)
	}
}

// A read(2) called after another node's close, while a pwrite(2) inside the file on the reader's node, with
// no lock, is unanswered.
func TestReviewRealKernelReadBesideALocalWrite(t *testing.T) {
	const rounds = 50
	r := newRealMount(t, Config{Strict: true})
	missed := 0
	for i := range rounds {
		path := filepath.Join(r.dir, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 8192), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		ino := inodeOf(st)
		buf := make([]byte, 16384)
		if n, _ := unix.Pread(int(f.Fd()), buf, 0); n != 8192 {
			t.Fatalf("the first read gave %d bytes", n)
		}
		wrote, asked := make(chan struct{}), make(chan struct{})
		var w *fuseproto.Request
		r.do(func() {
			r.first = func(q *fuseproto.Request) bool {
				c := *q
				switch q.Opcode {
				case fuseproto.OpWrite:
					c.Data = bytes.Clone(q.Data)
					w = &c
					close(wrote)
				case fuseproto.OpGetattr:
					r.held = true
					r.m.Request(&r.ctx, r.now, q, &r.out)
					r.serve()
					r.first = nil
					close(asked)
				default:
					return false
				}
				return true
			}
		})
		done := make(chan struct{})
		go func() {
			_, _ = unix.Pwrite(int(f.Fd()), []byte{3}, 4096)
			close(done)
		}()
		<-wrote
		r.do(func() { r.otherNodeCloses(ino, bytes.Repeat([]byte{2}, 12288)) })
		read := make(chan result, 1)
		go func() {
			n, _ := unix.Pread(int(f.Fd()), buf, 0)
			read <- result{n, buf[0]}
		}()
		<-asked
		r.do(func() { r.replies = append(r.replies, fuseproto.AppendWrite(nil, w.Unique, 1)) })
		<-done
		r.do(func() {
			r.held = false
			r.settle()
		})
		if got := <-read; got.n != 12288 || got.b != 2 {
			missed++
		}
		_ = f.Close()
	}
	t.Logf("%d of %d reads missed the close", missed, rounds)
}

func inodeOf(st os.FileInfo) uint64 { return st.Sys().(*syscall.Stat_t).Ino }

// Two GETATTRs of one file, a stat's and a read's called after another node's close, answered together: the
// race of their two threads that a late SETATTR's or LINK's answer shares.
func TestReviewRealKernelReadBesideAStat(t *testing.T) {
	const rounds = 300
	r := newRealMount(t, Config{Strict: true})
	missed := map[result]int{}
	for i := range rounds {
		path := filepath.Join(r.dir, fmt.Sprintf("f%d", i))
		if err := os.WriteFile(path, bytes.Repeat([]byte{1}, 4096), 0o644); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		st, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		ino := inodeOf(st)
		buf := make([]byte, 16384)
		_, _ = unix.Pread(int(f.Fd()), buf, 0)
		asked := make(chan struct{}, 2)
		r.do(func() {
			r.first = func(q *fuseproto.Request) bool {
				if q.Opcode != fuseproto.OpGetattr {
					return false
				}
				r.held = true
				r.m.Request(&r.ctx, r.now, q, &r.out)
				r.serve()
				asked <- struct{}{}
				return true
			}
		})
		done := make(chan struct{})
		go func() {
			_, _ = f.Stat()
			close(done)
		}()
		<-asked
		r.do(func() { r.otherNodeCloses(ino, bytes.Repeat([]byte{2}, 8192)) })
		read := make(chan result, 1)
		go func() {
			n, _ := unix.Pread(int(f.Fd()), buf, 0)
			read <- result{n, buf[0]}
		}()
		<-asked
		r.do(func() {
			r.first, r.held = nil, false
			r.settle()
		})
		<-done
		if got := <-read; got.n != 8192 || got.b != 2 {
			missed[got]++
		}
		_ = f.Close()
	}
	t.Logf("of %d reads, those that missed the close, by length and first byte: %v", rounds, missed)
}
