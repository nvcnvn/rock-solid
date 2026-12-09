package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A node action without -yes asks after its preview: n sends only the preview and says "not run" on
// stderr, y sends the action, and a stdin that is no terminal is refused, naming -yes.
func TestNodeActionAsksFirst(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := savedVoter(t, true)
	for _, c := range []struct {
		name  string
		stdin func(*testing.T) io.Reader
		code  int
		sent  []bool
		says  string
	}{
		{"n", func(*testing.T) io.Reader { return strings.NewReader("n\n") }, 1, []bool{true}, "rock-solid: not run"},
		{"y", func(*testing.T) io.Reader { return strings.NewReader("y\n") }, 0, []bool{true, false}, "refill committed"},
		{"no terminal", func(t *testing.T) io.Reader { return noTerminal(t) }, 1, []bool{true}, "-yes"},
	} {
		var sent []bool
		n := nodeAct{send: func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
			sent = append(sent, a.DryRun)
			return meta.AdminAnswer{Preview: &chunkstore.Delta{}}, nil
		}}
		var out, errs strings.Builder
		code := n.run([]string{"refill", "3", "-ctl", "1=127.0.0.1:1", "-from", dir, "-kubectl", "none"}, c.stdin(t), &out, &errs)
		if code != c.code || fmt.Sprint(sent) != fmt.Sprint(c.sent) || !strings.Contains(out.String()+errs.String(), c.says) {
			t.Errorf("%s: exit %d, sent %v (dry run each); want %d, %v, saying %q: %s%s", c.name, code, sent, c.code, c.sent, c.says, out.String(), errs.String())
		}
	}
}

// meta restore with no control plane named only verifies and lists, losing nothing: it asks nothing,
// so it runs from a script with no terminal and no -yes.
func TestMetaRestoreWithoutCtlAsksNothing(t *testing.T) {
	f := []byte(meta.ExportMagic)
	for _, b := range []meta.ExportBlock{{Kind: meta.ExportGroup, Group: 1, Index: 1, Ctl: true}, {Kind: meta.ExportGroupEnd}, {Kind: meta.ExportEnd, Count: 1, At: time.Now().UnixNano()}} {
		var err error
		if f, err = meta.AppendExportBlock(f, &b); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "x.rsx")
	if err := os.WriteFile(path, f, 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := restoreMeta(metaConfig{From: path, Restore: true}, noTerminal(t), &out); err != nil || strings.Contains(out.String(), "run it?") {
		t.Errorf("no -ctl: %v; it said:\n%s", err, out.String())
	}
}
