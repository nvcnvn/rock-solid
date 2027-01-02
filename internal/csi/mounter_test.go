package csi

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/nvcnvn/rock-solid/internal/core"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeMounts is a mount table, counting the mounts stacked at each path, where a child's start is
// its mount.
type fakeMounts struct {
	mu      sync.Mutex
	mounted map[string]int
	starts  int
	nodes   []uint32
	// unmounts counts Unmount calls, and released names each path the holder was asked to release.
	unmounts int
	released []string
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
			if cmd == "sleep" {
				f.mounted[path]++
			}
			return exec.Command(cmd, "60")
		},
		Mounted: func(path string) bool { return f.at(path) > 0 },
		Unmount: func(path string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.mounted[path]--
			f.unmounts++
			return nil
		},
		Release: func(path string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.released = append(f.released, path)
			return nil
		},
		Again: 10 * time.Millisecond,
	}
}

func (f *fakeMounts) count() (starts, unmounts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.starts, f.unmounts
}

func (m *Mounter) child(path string) *child {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.children[path]
}

func (f *fakeMounts) at(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mounted[path]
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
	f := &fakeMounts{mounted: map[string]int{}}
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
	if ch.cmd.ProcessState == nil || f.at("/stage/a") != 0 {
		t.Fatalf("after the unstage the daemon's state is %v and the path has %d mounts", ch.cmd.ProcessState, f.at("/stage/a"))
	}
	if err := c.Mount(ctx, 0, "/stage/a"); err != nil {
		t.Fatalf("a second unstage answered %v", err)
	}
	if err := serve(t, (&fakeMounts{mounted: map[string]int{}}).mounter("false")).Mount(ctx, 7, "/stage/b"); err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("a daemon that exits answered %v", err)
	}
}

// A node's mount of a volume keeps its node ID across restarts, and other nodes and volumes draw
// others, past every storage node's ID and below the command line's.
func TestClientNodeIsStable(t *testing.T) {
	a := core.ClientNode("worker-1", 7)
	if a != core.ClientNode("worker-1", 7) || a == core.ClientNode("worker-2", 7) || a == core.ClientNode("worker-1", 8) {
		t.Fatalf("node IDs %d %d %d %d", a, core.ClientNode("worker-1", 7), core.ClientNode("worker-2", 7), core.ClientNode("worker-1", 8))
	}
	if a < core.FirstClientNode || a >= 1<<31 {
		t.Fatalf("node ID %d is outside the client range", a)
	}
}

// A stage at a path still holding a dead daemon's mount, which Mounted reports as a mount, waits
// for its own daemon to mount: here that daemon exits, so the stage fails rather than answer the
// dead mount.
func TestMounterStageOverADeadMountWaitsForItsDaemon(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{"/stage/a": 1}}
	m := f.mounter("false")
	m.Command = func(_, _ uint32, _ string) *exec.Cmd { return exec.Command("false") }
	if err := serve(t, m).Mount(context.Background(), 7, "/stage/a"); err == nil {
		t.Fatal("a stage over a dead mount whose daemon exited answered success")
	}
}

// A stage that fails because its daemon never mounted leaves no daemon running, since kubelet
// sends no unstage for a failed stage, and answers Unavailable so kubelet retries it.
func TestMounterFailedStageLeavesNoDaemon(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	m.Wait = 200 * time.Millisecond
	m.Command = func(_, _ uint32, _ string) *exec.Cmd { return exec.Command("sleep", "60") }
	m.Unreached = func() string { return "node 1 (dial tcp 10.0.0.1:7000: i/o timeout)" }
	n := &Node{Mounter: serve(t, m)}
	_, err := n.NodeStageVolume(context.Background(), &csi.NodeStageVolumeRequest{VolumeId: "7", StagingTargetPath: "/stage/a", VolumeCapability: rwx[0]})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("a stage whose daemon never mounted answered %v, want Unavailable", err)
	}
	if !strings.Contains(err.Error(), "10.0.0.1:7000") {
		t.Errorf("the failed stage says %q, and not which address of the cluster it could not reach", err)
	}
	m.mu.Lock()
	c := m.children["/stage/a"]
	m.mu.Unlock()
	if c != nil {
		_ = c.cmd.Process.Kill()
		t.Fatal("the failed stage's daemon still runs, and nothing will stop it")
	}
}

// A stage over dead mounts stacked at its path clears them, so the path holds only its daemon's
// mount, and an unstage clears every mount there.
func TestMounterClearsStackedMounts(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{"/stage/a": 2}}
	c := serve(t, f.mounter("sleep"))
	if err := c.Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if n := f.at("/stage/a"); n != 1 {
		t.Fatalf("after the stage the path holds %d mounts, want its daemon's alone", n)
	}
	f.mu.Lock()
	f.mounted["/stage/a"] += 2
	f.mu.Unlock()
	if err := c.Mount(context.Background(), 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if n := f.at("/stage/a"); n != 0 {
		t.Fatalf("after the unstage the path holds %d mounts", n)
	}
}

// A daemon that served and exits, as in a crash, is started again under the same node ID without
// its path being cleared, so it adopts the mount the holder kept; an unstage clears the path first,
// then stops the daemon with SIGTERM, has the holder release the path and starts no successor.
func TestMounterStartsAgainADaemonThatServedAndExits(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	c := serve(t, m)
	if err := c.Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	_ = m.child("/stage/a").cmd.Process.Kill()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if starts, _ := f.count(); starts == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the daemon that exited was not started again")
		}
	}
	if _, unmounts := f.count(); unmounts != 0 || f.nodes[0] != f.nodes[1] {
		t.Fatalf("the successor's start unmounted %d times, node IDs %v", unmounts, f.nodes)
	}
	ch := m.child("/stage/a")
	if err := c.Mount(context.Background(), 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if ws, ok := ch.cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("the unstage ended the daemon with %v, want SIGTERM", ch.cmd.ProcessState)
	}
	time.Sleep(50 * time.Millisecond)
	if starts, _ := f.count(); starts != 2 || f.at("/stage/a") != 0 || !slices.Contains(f.released, "/stage/a") {
		t.Fatalf("after the unstage: %d starts, %d mounts, released %v", starts, f.at("/stage/a"), f.released)
	}
}

// A restarted mounter starts the daemon of each volume its predecessor staged, without clearing
// the path, and a stage sent again finds it running; an unstaged volume is not started again.
func TestMounterRestoreStartsTheStagedDaemons(t *testing.T) {
	state := filepath.Join(t.TempDir(), "mounts.json")
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	m.State = state
	c := serve(t, m)
	for _, p := range []string{"/stage/a", "/stage/b"} {
		if err := c.Mount(context.Background(), 7, p); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Mount(context.Background(), 0, "/stage/b"); err != nil {
		t.Fatal(err)
	}
	old := m.child("/stage/a")
	m.mu.Lock()
	m.children = nil
	m.mu.Unlock()
	_ = old.cmd.Process.Kill()

	g := &fakeMounts{mounted: map[string]int{"/stage/a": 1, "/stage/b": 1}}
	n := g.mounter("sleep")
	n.State = state
	if err := n.Restore(); err != nil {
		t.Fatal(err)
	}
	nc := serve(t, n)
	if err := nc.Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if starts, unmounts := g.count(); starts != 1 || unmounts != 0 || n.child("/stage/b") != nil {
		t.Fatalf("the restored mounter started %d daemons and unmounted %d times; /stage/b's daemon %v", starts, unmounts, n.child("/stage/b"))
	}
	if err := nc.Mount(context.Background(), 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
}

// A mounter that dies during a stage leaves the path in State before its daemon served: kubelet
// takes the failed stage as final and sends no unstage for it, so a restored mounter must not start
// that daemon, which would serve, or restart every Again, for good.
func TestMounterRestoreStartsNoDaemonForAStageThatNeverServed(t *testing.T) {
	state := filepath.Join(t.TempDir(), "mounts.json")
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("/bin/sleep")
	m.State = state
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := serve(t, m).Mount(ctx, 7, "/stage/a"); err == nil {
		t.Fatal("a stage whose daemon never mounted succeeded")
	}
	old := m.child("/stage/a")
	m.mu.Lock()
	m.children = nil
	m.mu.Unlock()
	_ = old.cmd.Process.Kill()

	g := &fakeMounts{mounted: map[string]int{}}
	n := g.mounter("true")
	n.State = state
	if err := n.Restore(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if starts, _ := g.count(); starts != 0 {
		t.Fatalf("the restored mounter started a daemon %d times for a stage that never served", starts)
	}
}

// After a node's reboot State still names what was staged, but nothing is mounted or held: a
// restored mounter starts no daemon for a path the mount table no longer has, since kubelet stages
// again what its pods still need and may send no unstage for the rest.
func TestMounterRestoreStartsNoDaemonForAPathNoLongerMounted(t *testing.T) {
	state := filepath.Join(t.TempDir(), "mounts.json")
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	m.State = state
	if err := serve(t, m).Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	old := m.child("/stage/a")
	m.mu.Lock()
	m.children = nil
	m.mu.Unlock()
	_ = old.cmd.Process.Kill()

	g := &fakeMounts{mounted: map[string]int{}}
	n := g.mounter("true")
	n.State = state
	if err := n.Restore(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if starts, _ := g.count(); starts != 0 {
		t.Fatalf("the restored mounter started a daemon %d times for a path nothing mounts", starts)
	}
}

// A successor that cannot adopt exits at once; each one in a row waits twice as long as the one
// before it to start, so a mount that waits for its unstage does not start a daemon every Again.
func TestMounterBacksOffASuccessorThatExitsAtOnce(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	c := serve(t, m)
	if err := c.Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	sleep := m.Command
	m.Command = func(node, volume uint32, path string) *exec.Cmd {
		sleep(node, volume, path)
		return exec.Command("true")
	}
	m.mu.Unlock()
	_ = m.child("/stage/a").cmd.Process.Kill()
	time.Sleep(300 * time.Millisecond)
	starts, _ := f.count()
	if err := c.Mount(context.Background(), 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	if starts < 3 || starts > 8 {
		t.Fatalf("in 300 ms at Again 10 ms the successors started %d times, want them backing off", starts)
	}
}

// A daemon that serves for longer than the backoff's window and then exits has its successor
// started after Again, however long the failed successors before it waited: the backoff counts
// fast exits in a row, and a healthy daemon ends the row.
func TestMounterStartsAHealthyDaemonsSuccessorAfterAgain(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	m.Again = 100 * time.Millisecond
	c := serve(t, m)
	if err := c.Mount(context.Background(), 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	sleep := m.Command
	m.Command = func(node, volume uint32, path string) *exec.Cmd {
		cmd := sleep(node, volume, path)
		if starts, _ := f.count(); starts <= 4 {
			return exec.Command("true")
		}
		return cmd
	}
	m.mu.Unlock()
	_ = m.child("/stage/a").cmd.Process.Kill()
	waitStarts := func(n int, within time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(within); ; time.Sleep(10 * time.Millisecond) {
			if starts, _ := f.count(); starts >= n {
				return
			}
			if time.Now().After(deadline) {
				starts, _ := f.count()
				t.Fatalf("%d daemons started within %v, want %d", starts, within, n)
			}
		}
	}
	waitStarts(5, 10*time.Second)
	m.mu.Lock()
	healthy := m.children["/stage/a"]
	healthy.started = time.Now().Add(-2 * maxAgain)
	m.mu.Unlock()
	time.Sleep(50 * time.Millisecond)
	_ = healthy.cmd.Process.Kill()
	waitStarts(6, 500*time.Millisecond)
	if err := c.Mount(context.Background(), 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
}

// The mounter is ready once each staged mount's daemon said that the holder has its mount from it, not before, and not
// while a successor has not said so: a restart of the holder then would lose the mount.
func TestTheMounterIsReadyOnlyWhileEveryMountIsHeld(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	dir := t.TempDir()
	say := filepath.Join(dir, "say")
	command := m.Command
	m.Command = func(node, volume uint32, path string) *exec.Cmd {
		command(node, volume, path)
		// The daemon writes what the file say holds, once it is there, each time it changes.
		return exec.Command("sh", "-c", `last=; while :; do now=$(cat "$0" 2>/dev/null); [ "$now" = "$last" ] || eval "printf %s \"\$now\" >&$ROCK_SOLID_HELD_FD"; last=$now; sleep 0.02; done`, say)
	}
	c := serve(t, m)
	ctx := context.Background()
	if err := c.Ready(ctx); err != nil {
		t.Fatalf("with nothing staged: %v", err)
	}
	if err := c.Mount(ctx, 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	becomes := func(what string, ready bool) {
		t.Helper()
		var err error
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
			if err = c.Ready(ctx); (err == nil) == ready {
				if err != nil && !strings.Contains(err.Error(), "/stage/a") {
					t.Fatalf("%s: %v does not name the mount", what, err)
				}
				return
			}
		}
		t.Fatalf("%s: %v", what, err)
	}
	write := func(s string) {
		if err := os.WriteFile(say, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	becomes("mounted and not held", false)
	write("1")
	becomes("held", true)
	write("0")
	becomes("the holder restarts", false)
	write("1")
	becomes("held again", true)
	_ = os.Remove(say)
	first := m.child("/stage/a")
	_ = first.cmd.Process.Kill()
	<-first.done
	becomes("its daemon died and a successor has not taken the mount over", false)
	write("1")
	becomes("the successor took it over", true)
	if err := c.Mount(ctx, 0, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	becomes("nothing staged again", true)
}

// The node plugin is ready once its holder has every mount the mounter's state names.
func TestAHolderLacksTheStagedMountsItWasNotHanded(t *testing.T) {
	state := filepath.Join(t.TempDir(), "mounts.json")
	if got, err := Unheld(state, nil); err != nil || len(got) != 0 {
		t.Fatalf("no state yet: %v, %v", got, err)
	}
	if err := os.WriteFile(state, []byte(`{"/stage/a":7,"/stage//b/":8}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct {
		held []string
		want []string
	}{{nil, []string{"/stage//b/", "/stage/a"}}, {[]string{"/stage/b", "/other"}, []string{"/stage/a"}}, {[]string{"/stage/a", "/stage/b"}, nil}} {
		if got, err := Unheld(state, x.held); err != nil || !slices.Equal(got, x.want) {
			t.Errorf("held %q: lacks %q, %v, want %q", x.held, got, err, x.want)
		}
	}
	if err := os.WriteFile(state, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Unheld(state, nil); err == nil {
		t.Error("a state that does not decode is no answer")
	}
}

// Both client pods have the readiness probe that says when the other may restart, on files the pods share.
func TestTheChartsClientPodsProbeTheHandover(t *testing.T) {
	b, err := os.ReadFile("../../charts/rock-solid/templates/csi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []struct{ name, probe string }{
		{"-mounter", "[/rock-solid, csi, ready, -socket=/var/lib/rock-solid/mounter.sock]"},
		{"-csi-node", "[/rock-solid, csi, ready, -holder=/var/lib/rock-solid/holder.sock, -state=/var/lib/rock-solid/mounts.json]"},
	} {
		if !slices.ContainsFunc(strings.Split(string(b), "\n---\n"), func(doc string) bool {
			return strings.Contains(doc, "name: {{ .Release.Name }}"+x.name+"\n") && strings.Contains(doc, "readinessProbe:\n            exec: {command: "+x.probe+"}")
		}) {
			t.Errorf("the pods of %s have no readiness probe %s", x.name, x.probe)
		}
	}
}

// The chart's mounter shares the host's PID namespace, as mount(2) gives the mount the PID
// namespace of its caller: from a namespace of its own, the kernel stamps every application pod's
// request with PID 0, and the daemon can read no caller's groups or capabilities.
func TestTheChartsMounterMountsInTheHostsPIDNamespace(t *testing.T) {
	b, err := os.ReadFile("../../charts/rock-solid/templates/csi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for doc := range strings.SplitSeq(string(b), "\n---\n") {
		if strings.Contains(doc, "name: {{ .Release.Name }}-mounter\n") {
			for line := range strings.Lines(doc) {
				if strings.TrimSpace(line) == "hostPID: true" {
					return
				}
			}
			t.Fatal("the mounter's pod spec sets no hostPID: true")
		}
	}
	t.Fatal("the chart has no mounter DaemonSet")
}

// A daemon that died while its mount was held serves it no more: the mounter is not ready through the wait before its successor
// starts, up to maxAgain, as the holder alone has the mount then.
func TestTheMounterIsNotReadyBetweenADaemonAndItsSuccessor(t *testing.T) {
	f := &fakeMounts{mounted: map[string]int{}}
	m := f.mounter("sleep")
	m.Again = time.Hour
	command := m.Command
	m.Command = func(node, volume uint32, path string) *exec.Cmd {
		command(node, volume, path)
		return exec.Command("sh", "-c", `eval "printf 1 >&$ROCK_SOLID_HELD_FD"; exec sleep 60`)
	}
	c := serve(t, m)
	ctx := context.Background()
	if err := c.Mount(ctx, 7, "/stage/a"); err != nil {
		t.Fatal(err)
	}
	until := func(ready bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); (c.Ready(ctx) == nil) != ready; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("ready is not %v", ready)
			}
		}
	}
	until(true)
	d := m.child("/stage/a")
	_ = d.cmd.Process.Kill()
	<-d.done
	until(false)
}
