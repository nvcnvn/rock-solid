package csi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// MountRequest asks the node's daemon to mount a volume at a path, or, with Volume 0, to unmount
// the path.
type MountRequest struct {
	Volume uint32 `json:"volume"`
	Path   string `json:"path"`
}

// Mounter serves the node's mounts: each volume's mount is a client-role daemon of its own, its
// child, until a daemon serves several mounts.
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

	mu       sync.Mutex
	children map[string]*child
}

type child struct {
	volume uint32
	cmd    *exec.Cmd
	done   chan struct{}
	err    error
}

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

// mount starts volume's daemon at path unless it runs there, and waits until it serves. A new
// daemon first clears whatever an earlier one left mounted there, so the wait sees its own mount; a
// wait that fails stops the daemon and clears the path, since kubelet sends no unstage for a stage
// that failed.
func (m *Mounter) mount(ctx context.Context, volume uint32, path string) error {
	m.mu.Lock()
	if m.children == nil {
		m.children = map[string]*child{}
	}
	c := m.children[path]
	switch {
	case c != nil && c.volume != volume:
		m.mu.Unlock()
		return fmt.Errorf("%w: volume %d at %s", errBusy, c.volume, path)
	case c == nil:
		if err := m.clear(path); err != nil {
			m.mu.Unlock()
			return err
		}
		c = &child{volume: volume, cmd: m.Command(ClientNode(m.NodeName, volume), volume, path), done: make(chan struct{})}
		if err := c.cmd.Start(); err != nil {
			m.mu.Unlock()
			return err
		}
		m.children[path] = c
		go func() {
			c.err = c.cmd.Wait()
			close(c.done)
			m.mu.Lock()
			if m.children[path] == c {
				delete(m.children, path)
			}
			m.mu.Unlock()
		}()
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
	return nil
}

// unmount stops path's daemon and clears the path, which the daemon never does itself.
func (m *Mounter) unmount(path string) error {
	m.mu.Lock()
	c := m.children[path]
	delete(m.children, path)
	m.mu.Unlock()
	if c != nil {
		_ = c.cmd.Process.Kill()
		<-c.done
	}
	return m.clear(path)
}

// clear detaches every mount stacked at path.
func (m *Mounter) clear(path string) error {
	for range 64 {
		if !m.Mounted(path) {
			return nil
		}
		if err := m.Unmount(path); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s is still mounted after 64 unmounts", path)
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
