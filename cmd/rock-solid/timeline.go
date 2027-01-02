package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
	"github.com/nvcnvn/rock-solid/internal/trace"
)

// timelineWindows are the windows the timeline offers, each ending at the newest read.
var timelineWindows = map[string]time.Duration{"1h": time.Hour, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour}

// timeline serves the timeline document of the window ?window= names: over a cluster it reads
// each read node's recorder files of the window and Kubernetes' events then, over saved answers
// the recorder files and events saved with them.
func (u *ui) timeline(w http.ResponseWriter, r *http.Request) {
	window := r.URL.Query().Get("window")
	d, ok := timelineWindows[window]
	if !ok {
		http.Error(w, "the window is 1h, 24h or 7d", http.StatusBadRequest)
		return
	}
	u.poll.mu.Lock()
	st, at, saved := u.poll.last, u.poll.at, u.poll.dir
	u.poll.mu.Unlock()
	if st == nil {
		http.Error(w, "no read of the cluster yet", http.StatusServiceUnavailable)
		return
	}
	u.reads.mu.Lock()
	rd := u.reads.of[window]
	if rd != nil {
		u.reads.mu.Unlock()
	} else {
		rd = &timelineRead{done: make(chan struct{})}
		if u.reads.of == nil {
			u.reads.of = map[string]*timelineRead{}
		}
		u.reads.of[window] = rd
		u.reads.mu.Unlock()
		defer func() {
			u.reads.mu.Lock()
			delete(u.reads.of, window)
			u.reads.mu.Unlock()
			close(rd.done)
		}()
		in := ops.TimelineInput{Window: window, From: at.Add(-d), Until: at}
		if saved.dir != "" {
			savedTimeline(saved, st, &in)
		} else {
			u.poll.c.liveTimeline(st, &in)
		}
		b, _ := json.MarshalIndent(st.Timeline(in), "", "  ")
		rd.body = append(b, '\n')
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rd.body)
		return
	}
	select {
	case <-rd.done:
		if rd.body == nil {
			http.Error(w, "the timeline's read failed", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(rd.body)
	case <-r.Context().Done():
	}
}

// timelineReads are the timeline documents being read, one per window, each answering every
// request for its window that comes while it is read.
type timelineReads struct {
	mu sync.Mutex
	of map[string]*timelineRead
}

// timelineRead is a timeline document being read: done closes once body holds it.
type timelineRead struct {
	done chan struct{}
	body []byte
}

// timelineDeadline is how long a timeline's read of the nodes' recorder files may take, the nodes
// read at once.
var timelineDeadline = 30 * time.Second

// liveTimeline reads into in each read node's recorder files that overlap in's window, newest
// first up to ops.MaxRecorderRead a node, and Kubernetes' events.
func (c *collector) liveTimeline(st *ops.Status, in *ops.TimelineInput) {
	ctx, cancel := context.WithTimeout(context.Background(), timelineDeadline)
	defer cancel()
	reads := make([]ops.RecorderRead, len(st.Nodes))
	placed := make([][]trace.Placed, len(st.Nodes))
	var wg sync.WaitGroup
	for i, n := range st.Nodes {
		if n.Node != 0 && n.Read && n.Recorder.Dir != "" {
			wg.Go(func() { reads[i], placed[i] = recorderTimeline(ctx, n.Addr, n.Node, in.From) })
		}
	}
	wg.Wait()
	for i := range reads {
		if reads[i].Node != 0 {
			in.Recorders, in.Placed = append(in.Recorders, reads[i]), append(in.Placed, placed[i]...)
		}
	}
	if c.kubectl == "none" {
		in.KubeErr = "Not on Kubernetes, so no Kubernetes event shows."
		return
	}
	b, err := c.kubeGet("events", "-A")
	if err == nil {
		in.Kube, err = ops.DecodeEvents(b)
	}
	if err != nil {
		in.KubeErr = "Kubernetes' events were not read (kubectl get events: " + kubectlErr(err) + ")."
	}
}

// recorderTimeline is node's recorder files at addr that end after from, newest first, as far
// back as ops.MaxRecorderRead bytes reach, the oldest read from its first clock line past the
// cut, placed on the wall clock; ctx bounds the read, a file that fails after newer ones were
// read cuts it there, and one the node deleted since it listed it is passed over.
func recorderTimeline(ctx context.Context, addr string, node uint32, from time.Time) (ops.RecorderRead, []trace.Placed) {
	rd := ops.RecorderRead{Node: node}
	why := func(err error) string {
		var ue *url.Error
		switch {
		case ctx.Err() != nil:
			return "they took past the " + timelineDeadline.String() + " the timeline gives a read"
		case errors.As(err, &ue):
			return "the node stopped answering"
		}
		return err.Error()
	}
	since := func(at time.Time) {
		if rd.Since.IsZero() || at.Before(rd.Since) {
			rd.Since = at
		}
	}
	list, _, err := fetch(ctx, addr, "/recorder", 1<<20)
	var all []recFile
	if err == nil {
		err = json.Unmarshal(list, &all)
	}
	if err != nil {
		rd.Err = why(err)
		return rd, nil
	}
	var traces []recFile
	for _, f := range all {
		if strings.HasSuffix(f.Name, traceSuffix) {
			traces = append(traces, f)
		}
	}
	files := map[string][]byte{}
	left := int64(ops.MaxRecorderRead)
	for _, f := range slices.Backward(traces) {
		if f.Until.Before(from) {
			continue
		}
		if left == 0 {
			rd.Cut = true
			break
		}
		b, cut, err := fetch(ctx, addr, "/recorder/"+f.Name, left)
		if errors.Is(err, errGone) {
			continue
		}
		if err != nil && len(files) == 0 {
			rd.Err = why(err)
			return rd, nil
		}
		if err != nil {
			rd.Cut, rd.CutBy = true, why(err)
			break
		}
		left -= int64(len(b))
		if cut {
			if b, at := fromClock(b); b != nil {
				files[f.Name] = b
				since(at)
			}
			rd.Cut = true
			break
		}
		files[f.Name] = b
		since(f.From)
	}
	if !rd.Cut {
		for _, f := range traces {
			since(f.From)
		}
	}
	p, err := placeRecords(node, files)
	if err != nil {
		rd.Err = err.Error()
	}
	return rd, p
}

// errGone is fetch's error for a path the node does not hold.
var errGone = errors.New("not found")

// fetch is at most the last n bytes of addr's answer to GET path within ctx, asked for by a range
// request, and whether they start past the answer's start; an answer past n bytes is an error.
func fetch(ctx context.Context, addr, path string, n int64) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ops.AdminURL(addr, path), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Range", "bytes=-"+strconv.FormatInt(n, 10))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusRequestedRangeNotSatisfiable:
		return nil, false, nil
	case http.StatusNotFound:
		return nil, false, errGone
	case http.StatusOK, http.StatusPartialContent:
	default:
		return nil, false, fmt.Errorf("%s%s answered %s", addr, path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, n+1))
	if err == nil && int64(len(b)) > n {
		err = fmt.Errorf("%s%s answered past the %d bytes asked for", addr, path, n)
	}
	return b, resp.StatusCode == http.StatusPartialContent && !strings.HasPrefix(resp.Header.Get("Content-Range"), "bytes 0-"), err
}

// fromClock is b, read from past a file's start, from its first whole clock line on, as a node's
// records are placed by the clock line before them, and that line's wall time; nil and the zero
// time if b holds none.
func fromClock(b []byte) ([]byte, time.Time) {
	_, b, _ = bytes.Cut(b, []byte{'\n'})
	for len(b) > 0 {
		l, rest, ok := bytes.Cut(b, []byte{'\n'})
		if !ok {
			break
		}
		if r, err := trace.Parse(l); (err == nil || errors.Is(err, trace.ErrExtraFields)) && r.Name == trace.OutClock {
			return b, time.UnixMicro(int64(r.Fields[2])).UTC()
		}
		b = rest
	}
	return nil, time.Time{}
}

// placeRecords is a node's recorder trace files, by name, placed on the wall clock as one text,
// torn last lines left out; an error names the file and line.
func placeRecords(node uint32, files map[string][]byte) ([]trace.Placed, error) {
	var text []byte
	var names []string
	var starts []int
	for _, name := range slices.Sorted(maps.Keys(files)) {
		names, starts = append(names, name), append(starts, strings.Count(string(text), "\n")+1)
		text = append(text, whole(files[name])...)
	}
	p, err := trace.Merge([]trace.Recording{{Node: node, Text: text}})
	if err != nil {
		return nil, fmt.Errorf("%s", fileLine(err.Error(), names, starts))
	}
	return p, nil
}

// savedTimeline reads into in the recorder trace files and Kubernetes' events saved in d, laid out
// as a support bundle lays them out: nodes/<id>/recorder/*.trace and kube/Event.json.
func savedTimeline(d savedDir, st *ops.Status, in *ops.TimelineInput) {
	files := map[string][]byte{}
	var err error
	if d.files != nil {
		for name, b := range d.files {
			if timelineFile(name) {
				files[name] = b
			}
		}
	} else {
		files, err = readDirFiles(d.dir, timelineFile)
	}
	if err != nil {
		in.KubeErr = "The saved answers' files were not read: " + err.Error()
		return
	}
	byNode := map[uint32]map[string][]byte{}
	for name, b := range files {
		var id uint32
		if _, err := fmt.Sscanf(name, "nodes/%d/", &id); err == nil {
			if byNode[id] == nil {
				byNode[id] = map[string][]byte{}
			}
			byNode[id][path.Base(name)] = b
		}
	}
	for _, n := range st.Nodes {
		rd := ops.RecorderRead{Node: n.Node}
		fs, ok := byNode[n.Node]
		switch {
		case n.Node == 0:
			continue
		case !ok:
			rd.Err = "the saved answers hold none of its recorder files."
		default:
			for name := range fs {
				if at, err := stemFrom(strings.TrimSuffix(name, traceSuffix)); err == nil && (rd.Since.IsZero() || at.Before(rd.Since)) {
					rd.Since = at
				}
			}
			p, err := placeRecords(n.Node, fs)
			if err != nil {
				rd.Err = err.Error()
			}
			in.Placed = append(in.Placed, p...)
		}
		in.Recorders = append(in.Recorders, rd)
	}
	b, ok := files["kube/Event.json"]
	if !ok {
		in.KubeErr = "The saved answers hold no Kubernetes events (kube/Event.json)."
		return
	}
	if in.Kube, err = ops.DecodeEvents(b); err != nil {
		in.KubeErr = "The saved Kubernetes events were not read: " + err.Error()
	}
	var man ops.BundleManifest
	if mb, err := d.read("manifest.json"); err == nil && json.Unmarshal(mb, &man) == nil && man.Redacted {
		for i := range in.Kube {
			if in.Kube[i].Message != "" {
				in.Kube[i].Message = "Kubernetes' message is redacted in the bundle."
			}
		}
	}
}

// timelineFile reports whether the timeline reads the file at name, slash-separated, of saved
// answers: a node's recorder trace file, nodes/<id>/recorder/<stem>.trace, or Kubernetes' events,
// kube/Event.json.
func timelineFile(name string) bool {
	stem, ok := strings.CutSuffix(path.Base(name), traceSuffix)
	_, err := stemFrom(stem)
	return name == "kube/Event.json" || ok && err == nil && strings.HasPrefix(name, "nodes/") && path.Base(path.Dir(name)) == "recorder"
}

// readDirFiles is the files under dir whose slash-separated paths keep keeps, by those paths.
func readDirFiles(dir string, keep func(name string) bool) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := fs.WalkDir(os.DirFS(dir), ".", func(p string, e fs.DirEntry, err error) error {
		if err == nil && !e.IsDir() && keep(p) {
			files[p], err = os.ReadFile(filepath.Join(dir, p))
		}
		return err
	})
	return files, err
}
