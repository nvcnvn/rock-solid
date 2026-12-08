package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// exporter serves the collector's last verdicts on /metrics, read every interval in the background
// as `status --watch` reads, so the control plane's time without a leader counts across reads; saved
// answers too wait the interval, each read taking the next directory.
type exporter struct {
	c        collector
	interval time.Duration
	mu       sync.Mutex
	last     *ops.Status
	at       time.Time
	// dir is the saved answers last read over --from, its dir "" over a cluster.
	dir savedDir
}

func (e *exporter) run() {
	for {
		st := e.c.collect()
		e.mu.Lock()
		e.last, e.at, e.dir = st, e.c.now(), e.c.fromDir
		e.mu.Unlock()
		time.Sleep(e.interval)
	}
}

// ServeHTTP answers with the last verdicts and their read's age, or 503 while none is younger than three intervals: a
// collector that stopped reading must leave the series absent, which the chart alerts on, rather
// than repeat an old state.
func (e *exporter) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	e.mu.Lock()
	st, at := e.last, e.at
	e.mu.Unlock()
	if st == nil || e.c.now().Sub(at) > 3*e.interval {
		http.Error(w, "no read of the cluster within three intervals", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, st.Metrics())
	fmt.Fprintf(w, "# HELP rock_solid_exporter_last_read_age_seconds How old the read these verdicts come from is.\n# TYPE rock_solid_exporter_last_read_age_seconds gauge\nrock_solid_exporter_last_read_age_seconds %g\n", e.c.now().Sub(at).Seconds())
}

// runExporter is `rock-solid exporter`: the collector as a process, its verdicts on /metrics.
func runExporter(args []string, stderr io.Writer) int {
	var e exporter
	fs := newFlagSet("exporter", flag.ContinueOnError)
	fs.SetOutput(stderr)
	e.c.flags(fs)
	listen := fs.String("listen", ":9410", "the address /metrics is served on")
	fs.DurationVar(&e.interval, "interval", 15*time.Second, "how often to read the cluster")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || e.interval <= 0 {
		if err == nil {
			fmt.Fprintln(stderr, "usage: rock-solid exporter [--listen addr] [--interval d] [flags]")
		}
		return ops.ExitUsage
	}
	go e.run()
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", &e)
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	err := srv.ListenAndServe()
	if !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(stderr, "rock-solid exporter:", err)
	}
	return 1
}
