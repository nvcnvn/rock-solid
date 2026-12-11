package csi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"syscall"
	"time"
)

// MountRequest asks the node's daemon to mount a volume at a path, or, with Volume 0, to unmount
// the path.
type MountRequest struct {
	Volume uint32 `json:"volume"`
	Path   string `json:"path"`
}

// Mounter serves the node's mounts: each volume's mount is a client-role daemon of its own, its
// child, until a daemon serves several mounts. Each daemon hands its /dev/fuse descriptor to the
// node plugin's descriptor holder, so a mount outlives its daemon and the mounter: a daemon that
// served and exits is started again, and a restarted mounter starts again the daemons its State
// names, each adopting its mount from the holder.
type Mounter struct {
	// Command is the child that mounts volume at path as node.
	Command func(node, volume uint32, path string) *exec.Cmd
	// Mounted reports whether path is a mount of the filesystem; Unmount undoes one.
	Mounted func(path string) bool
	Unmount func(path string) error
	// NodeName names this Kubernetes node, which each child's node ID is drawn from.
	NodeName string
	// Wait is how long a child may take to mount, under kubelet's two-minute NodeStage timeout so
	// a slow stage is cleaned up here rather than left to a cancelled request.
	Wait time.Duration
	// Release has the descriptor holder close what it holds for path; nil for no holder.
	Release func(path string) error
	// State is the file that names the staged volumes; "" keeps none.
	State string
	// Again is how long after a daemon that served exits its successor starts, doubled for each
	// successor in a row that exits soon.
	Again time.Duration

	mu       sync.Mutex
	children map[string]*child
}

type child struct {
	volume uint32
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
	// served is set once the daemon's mount served, after which its exit starts a successor.
	served bool
	// again is how long after its exit its successor starts: Again, doubled up to maxAgain for
	// each daemon in a row that exits within maxAgain, as one that cannot adopt does.
	again   time.Duration
	started time.Time
}

// maxAgain caps the wait before a successor starts.
const maxAgain = time.Minute

// stopWait is how long an unstage waits for a daemon's exit on SIGTERM before it kills it.
const stopWait = 10 * time.Second

// The node IDs children draw from: past any storage node's, below the command line's.
const (
	firstClientNode = 1 << 24
	clientNodes     = 1<<31 - firstClientNode
)

// ClientNode is the node ID of node name's mount of volume, the same at every mount so a later
// daemon can resume its session.
func ClientNode(name string, volume uint32) uint32 {
	h := fnv.New64a()
	_, _ = fmt.Fprintf(h, "%s/%d", name, volume)
	return firstClientNode + uint32(h.Sum64()%clientNodes)
}

// ServeHTTP answers POST /mount with a MountRequest: 204 once the mount serves, 409 if its path
// holds another volume's mount, 503 if the daemon did not mount it in time, 500 if it could not.
func (m *Mounter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req MountRequest
	if r.Method != http.MethodPost || r.URL.Path != "/mount" {
		http.Error(w, "POST /mount only", http.StatusNotFound)
		return
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Path == "" {
		http.Error(w, fmt.Sprintf("a mount request needs a path: %v", err), http.StatusBadRequest)
		return
	}
	var err error
	if req.Volume == 0 {
		err = m.unmount(req.Path)
	} else {
		err = m.mount(r.Context(), req.Volume, req.Path)
	}
	switch {
	case errors.Is(err, errBusy):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errSlow):
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

var (
	errBusy = errors.New("another volume is mounted there")
	errSlow = errors.New("the daemon did not mount in time")
)

// Restore starts the daemon of every volume State names as staged and still mounted, without
// clearing its path: each adopts the mount the holder kept from its predecessor. A path no longer
// mounted, as after a reboot, is dropped and what the holder kept of it released: kubelet stages
// again what its pods still need.
func (m *Mounter) Restore() error {
	b, err := os.ReadFile(m.State)
	if m.State == "" || errors.Is(err, os.ErrNotExist) {
		return nil
	}
	staged := map[string]uint32{}
	if err == nil {
		err = json.Unmarshal(b, &staged)
	}
	if err != nil {
		return fmt.Errorf("mounter state %s: %w", m.State, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for path, volume := range staged {
		if !m.Mounted(path) {
			log.Printf("mounter: volume %d at %s is no longer mounted, so it is not started again (release: %v)", volume, path, m.release(path))
			continue
		}
		if _, err := m.start(volume, path, true, m.Again); err != nil {
			log.Printf("mounter: volume %d at %s not started again: %v", volume, path, err)
		}
	}
	m.save()
	return nil
}

// start starts volume's daemon at path, in m.mu, whose successor waits again after it exits; a
// served daemon is named in State.
func (m *Mounter) start(volume uint32, path string, served bool, again time.Duration) (*child, error) {
	if m.children == nil {
		m.children = map[string]*child{}
	}
	c := &child{volume: volume, cmd: m.Command(ClientNode(m.NodeName, volume), volume, path), done: make(chan struct{}), served: served, again: again, started: time.Now()}
	if err := startDaemon(c.cmd); err != nil {
		return nil, err
	}
	m.children[path] = c
	m.save()
	go func() {
		c.err = c.cmd.Wait()
		close(c.done)
		m.mu.Lock()
		defer m.mu.Unlock()
		switch {
		case m.children[path] != c:
		case !c.served:
			delete(m.children, path)
			m.save()
		default:
			if time.Since(c.started) >= maxAgain {
				c.again = m.Again
			}
			log.Printf("mounter: volume %d's daemon at %s exited (%v), so a successor adopts its mount in %v", volume, path, c.err, c.again)
			time.AfterFunc(c.again, func() { m.again(c, path) })
		}
	}()
	return c, nil
}

// again starts the successor of c, the daemon at path that exited, unless an unstage ended it.
func (m *Mounter) again(c *child, path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.children[path] != c {
		return
	}
	again := min(2*c.again, maxAgain)
	if _, err := m.start(c.volume, path, true, again); err != nil {
		log.Printf("mounter: volume %d at %s: %v", c.volume, path, err)
		c.again = again
		time.AfterFunc(again, func() { m.again(c, path) })
	}
}

// save writes the staged volumes to State, in m.mu.
func (m *Mounter) save() {
	if m.State == "" {
		return
	}
	staged := make(map[string]uint32, len(m.children))
	for path, c := range m.children {
		if c.served {
			staged[path] = c.volume
		}
	}
	b, _ := json.Marshal(staged)
	tmp := m.State + ".tmp"
	err := os.WriteFile(tmp, b, 0o600)
	if err == nil {
		err = os.Rename(tmp, m.State)
	}
	if err != nil {
		log.Printf("mounter: a restart will not know what is staged: %v", err)
	}
}

// mount starts volume's daemon at path unless it runs there, and waits until it serves. A new
// daemon first clears whatever an earlier one left mounted or held there, so the wait sees its own
// mount; a wait that fails stops the daemon and clears the path, since kubelet sends no unstage
// for a stage that failed.
func (m *Mounter) mount(ctx context.Context, volume uint32, path string) error {
	m.mu.Lock()
	c := m.children[path]
	switch {
	case c != nil && c.volume != volume:
		m.mu.Unlock()
		return fmt.Errorf("%w: volume %d at %s", errBusy, c.volume, path)
	case c == nil:
		err := m.clear(path)
		if err == nil {
			c, err = m.start(volume, path, false, m.Again)
		}
		if err != nil {
			m.mu.Unlock()
			return err
		}
	}
	m.mu.Unlock()
	deadline := time.NewTimer(m.Wait)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for !m.Mounted(path) {
		select {
		case <-c.done:
			return errors.Join(fmt.Errorf("volume %d's daemon exited before it mounted %s: %v", volume, path, c.err), m.unmount(path))
		case <-deadline.C:
			return errors.Join(fmt.Errorf("%w: volume %d at %s after %v", errSlow, volume, path, m.Wait), m.unmount(path))
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
	m.mu.Lock()
	c.served = true
	m.save()
	m.mu.Unlock()
	return nil
}

// unmount clears the path, which the daemon never does itself, then stops path's daemon: SIGTERM,
// and SIGKILL if it has not exited in stopWait.
func (m *Mounter) unmount(path string) error {
	m.mu.Lock()
	c := m.children[path]
	delete(m.children, path)
	m.save()
	m.mu.Unlock()
	err := m.clear(path)
	if c != nil {
		_ = c.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-c.done:
		case <-time.After(stopWait):
			_ = c.cmd.Process.Kill()
			<-c.done
		}
	}
	return errors.Join(err, m.release(path))
}

// clear detaches every mount stacked at path and has the holder close what it kept of them.
func (m *Mounter) clear(path string) error {
	for range 64 {
		if !m.Mounted(path) {
			return m.release(path)
		}
		if err := m.Unmount(path); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s is still mounted after 64 unmounts", path)
}

func (m *Mounter) release(path string) error {
	if m.Release == nil {
		return nil
	}
	return m.Release(path)
}

// MountClient asks a Mounter over its Unix socket.
type MountClient struct {
	c http.Client
}

// NewMountClient is a client of the Mounter at socket.
func NewMountClient(socket string) *MountClient {
	var d net.Dialer
	return &MountClient{c: http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return d.DialContext(ctx, "unix", socket)
	}}}}
}

// Mount asks for volume at path, or, with volume 0, for path's unmount.
func (c *MountClient) Mount(ctx context.Context, volume uint32, path string) error {
	body, _ := json.Marshal(MountRequest{Volume: volume, Path: path})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://mounter/mount", bytes.NewReader(body))
	if err != nil {
		return err
	}
	r, err := c.c.Do(req)
	if err != nil {
		return err
	}
	defer r.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	switch r.StatusCode {
	case http.StatusNoContent:
		return nil
	case http.StatusServiceUnavailable:
		return fmt.Errorf("mounter: %w%s", errSlow, bytes.TrimPrefix(bytes.TrimSpace(msg), []byte(errSlow.Error())))
	}
	return fmt.Errorf("mounter: %s: %s", strconv.Itoa(r.StatusCode), bytes.TrimSpace(msg))
}
