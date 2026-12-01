package csi

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMounts is a mount table where a child's start is its mount.
type fakeMounts struct {
	mu      sync.Mutex
	mounted map[string]bool
	starts  int
	nodes   []uint32
}

func (f *fakeMounts) mounter(cmd string) *Mounter {
	return &Mounter{
		NodeName: "worker-1",
		Wait:     2 * time.Second,
		Command: func(node, _ uint32, path string) *exec.Cmd {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.starts++
			f.nodes = append(f.nodes, node)
			f.mounted[path] = cmd == "sleep"
			return exec.Command(cmd, "60")
		},
		Mounted: func(path string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.mounted[path] },
		Unmount: func(path string) error { f.mu.Lock(); defer f.mu.Unlock(); delete(f.mounted, path); return nil },
	}
}

func serve(t *testing.T, m *Mounter) *MountClient {
	dir, err := os.MkdirTemp("/tmp", "csi")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "m.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: m}
	go func() { _ = s.Serve(l) }()
	t.Cleanup(func() { s.Close() })
	return NewMountClient(sock)
}

// A stage sent again finds its daemon running and starts no second; another volume at that path
// is refused; an unstage stops the daemon and unmounts; a daemon that exits unmounted fails the
// stage at once.
func TestMounterOneDaemonPerStagedVolume(t *testing.T) {
	f := &fakeMounts{mounted: map[string]bool{}}
	m := f.mounter("sleep")
	c := serve(t, m)
	ctx := context.Background()
	for range 2 {
		if err := c.Mount(ctx, 7, "/stage/a"); err != nil {
			t.Fatal(err)
		}
	}
	if f.starts != 1 {
		t.Fatalf("two stages of volume 7 started %d daemons", f.starts)
	}
	if err := c.Mount(ctx, 8, "/stage/a"); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("volume 8 at volume 7's path answered %v, want 409", err)
	}
	m.mu.Lock()
	ch := m.children["/stage/a"]
	m.mu.Unlock()
	if err := c.Mount(ctx, 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if ch.cmd.ProcessState == nil || f.mounted["/stage/a"] {
		t.Fatalf("after the unstage the daemon's state is %v and the path mounted %v", ch.cmd.ProcessState, f.mounted["/stage/a"])
	}
	if err := c.Mount(ctx, 0, "/stage/a"); err != nil {
		t.Fatalf("a second unstage answered %v", err)
	}
	if err := serve(t, (&fakeMounts{mounted: map[string]bool{}}).mounter("false")).Mount(ctx, 7, "/stage/b"); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("a daemon that exits answered %v", err)
	}
}

// A node's mount of a volume keeps its node ID across restarts, and other nodes and volumes draw
// others, past every storage node's ID and below the command line's.
func TestClientNodeIsStable(t *testing.T) {
	a := ClientNode("worker-1", 7)
	if a != ClientNode("worker-1", 7) || a == ClientNode("worker-2", 7) || a == ClientNode("worker-1", 8) {
		t.Fatalf("node IDs %d %d %d %d", a, ClientNode("worker-1", 7), ClientNode("worker-2", 7), ClientNode("worker-1", 8))
	}
	if a < firstClientNode || a >= 1<<31 {
		t.Fatalf("node ID %d is outside the client range", a)
	}
}

// A stage at a path still holding a dead daemon's mount, which Mounted reports as a mount, waits
// for its own daemon to mount: here that daemon exits, so the stage fails rather than answer the
// dead mount.
func TestMounterStageOverADeadMountWaitsForItsDaemon(t *testing.T) {
	f := &fakeMounts{mounted: map[string]bool{"/stage/a": true}}
	m := f.mounter("false")
	m.Command = func(_, _ uint32, _ string) *exec.Cmd { return exec.Command("false") }
	if err := serve(t, m).Mount(context.Background(), 7, "/stage/a"); err == nil {
		t.Fatal("a stage over a dead mount whose daemon exited answered success")
	}
}

// A stage that fails because its daemon never mounted leaves no daemon running: kubelet takes the
// failure as final and sends no unstage for it.
func TestMounterFailedStageLeavesNoDaemon(t *testing.T) {
	f := &fakeMounts{mounted: map[string]bool{}}
	m := f.mounter("sleep")
	m.Wait = 200 * time.Millisecond
	m.Command = func(_, _ uint32, _ string) *exec.Cmd { return exec.Command("sleep", "60") }
	if err := serve(t, m).Mount(context.Background(), 7, "/stage/a"); err == nil {
		t.Fatal("a stage whose daemon never mounted answered success")
	}
	m.mu.Lock()
	c := m.children["/stage/a"]
	m.mu.Unlock()
	if c != nil {
		_ = c.cmd.Process.Kill()
		t.Fatal("the failed stage's daemon still runs, and nothing will stop it")
	}
}
