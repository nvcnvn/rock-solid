package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/core"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// A clock set back a day and the next night's run at the same second of the same date: the verified export
// already there under that name is not written over, the run says what to do, and one a second later goes through.
func TestAnExportIsNeverWrittenOver(t *testing.T) {
	t.Parallel()
	dir := testDir(t)
	base := freeBase(t, 3)
	pc, _ := runCtlOn(t, dir, base, true)
	dev := filepath.Join(dir, "meta-dev")
	device(t, dev, false)
	var out output
	startNode(t, fmt.Sprintf("-node 2 -ctl 1=127.0.0.1:%d -group %d -listen 127.0.0.1:%d -device %s", base, ctlGroup, base+1, dev), &out)
	if !settles(pc, func() bool {
		return onCtl(t, pc, func(_ *core.Context, c *meta.Control) bool { return hosts(c, 2, 1, 1) })
	}) {
		t.Fatalf("the node never hosted the first data group's voter; the node said:\n%s", out.String())
	}
	to := filepath.Join(dir, "exports")
	if err := os.Mkdir(to, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseMeta([]string{"meta", "export", "-to", to, "-ctl", fmt.Sprintf("1=127.0.0.1:%d", base), "-group", fmt.Sprint(ctlGroup),
		"-peers", fmt.Sprintf("2=127.0.0.1:%d", base+1)})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 23, 3, 17, 1, 0, time.UTC)
	path := filepath.Join(to, "20261223T031701Z.rsx")
	var said bytes.Buffer
	if ok, err := exportMeta(cfg, at, &said); err != nil || !ok {
		t.Fatalf("export: verified %v, %v:\n%s", ok, err, said.String())
	}
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exportMeta(cfg, at.Add(400*time.Millisecond), &said); err == nil || !strings.Contains(err.Error(), "is not written over: run the export again") {
		t.Fatalf("the run whose name was taken said %v", err)
	}
	if now, err := os.ReadFile(path); err != nil || !bytes.Equal(now, good) {
		t.Fatalf("the verified export was written over (%v)", err)
	}
	if left, _ := filepath.Glob(filepath.Join(to, "*.tmp")); len(left) != 0 {
		t.Fatalf("the refused run left %v", left)
	}
	if ok, err := exportMeta(cfg, at.Add(time.Second), &said); err != nil || !ok {
		t.Fatalf("the run a second later: verified %v, %v:\n%s", ok, err, said.String())
	}
}
