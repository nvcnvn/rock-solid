package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
	"github.com/nvcnvn/rock-solid/internal/meta"
)

// noTerminal is a stdin that is a file but no terminal, as a script's pipe is.
func noTerminal(t *testing.T) *os.File {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close(); _ = w.Close() })
	return r
}

// disk lost and pg give-up say what they give up and ask first: anything but y sends nothing, -yes
// skips the question, and a stdin that is no terminal is refused, naming -yes.
func TestDiskLostAndGiveUpAskFirst(t *testing.T) {
	for _, c := range []struct {
		name, args string
		stdin      func(*testing.T) *os.File
		input      string
		code       int
		says       []string
		sent       []meta.AdminOp
	}{
		{name: "lost, no", args: "disk lost 4", input: "n\n", code: 1,
			says: []string{"disk 4 is declared lost for good", "a chunk only it held stays unfound", "run it? [y/N] ", "rock-solid: not run"}},
		{name: "lost, empty answer", args: "disk lost 4", input: "", code: 1, says: []string{"rock-solid: not run"}},
		{name: "lost, yes", args: "disk lost 4", input: "Yes\n", code: 0, says: []string{"run it? [y/N] ", "disk 4 declared lost"}, sent: []meta.AdminOp{meta.AdminLost}},
		{name: "lost, -yes", args: "disk lost 4 -yes", code: 0, says: []string{"disk 4 is declared lost for good", "disk 4 declared lost"}, sent: []meta.AdminOp{meta.AdminLost}},
		{name: "lost, no terminal", args: "disk lost 4", stdin: noTerminal, code: 1, says: []string{"no terminal to confirm on; run it with -yes"}},
		{name: "give-up, no", args: "pg give-up 1 3", input: "n\n", code: 1,
			says: []string{"PG 1.3 interval 7 is given up.\n- Its primary reports 2 chunks unfound. Each goes back to the newest version a disk left holds", "kept from disk 6, the PG's primary. Where that disk does not hold the version, it is kept from another member", "may mix old and new blocks", "run it? [y/N] ", "rock-solid: not run"}, sent: []meta.AdminOp{meta.AdminPG}},
		{name: "give-up, y", args: "pg give-up 1 3", input: "y\n", code: 0, says: []string{"PG 1.3 interval 7 given up, 0 chunks reverted"}, sent: []meta.AdminOp{meta.AdminPG, meta.AdminGiveUp}},
		{name: "give-up, no terminal", args: "pg give-up 1 3", stdin: noTerminal, code: 1, says: []string{"-yes"}, sent: []meta.AdminOp{meta.AdminPG}},
		{name: "give-up of members past a lost record", args: "pg give-up 1 4", input: "n\n", code: 1,
			says: []string{"PG 1.4 interval 7 is given up.\n- Afterwards a chunk may read old data, or zeros, with no error", "cannot say what the PG keeps: disk 2, disk 5. Either a record of their own log is unreadable, or a storage machine was paused through a metadata restore", "A write that no client was ever told was safe, and that the PG had dropped, may show again.\n- A second pg give-up may be needed"}, sent: []meta.AdminOp{meta.AdminPG}},
		{name: "drain asks nothing", args: "disk drain 4", stdin: noTerminal, code: 0, says: []string{"disk 4 draining"}, sent: []meta.AdminOp{meta.AdminDrain}},
		{name: "undrain", args: "disk undrain 4", stdin: noTerminal, code: 0, says: []string{"disk 4: flicker count reset from 7 to 0"}, sent: []meta.AdminOp{meta.AdminUndrain}},
		{name: "undrain, dry run", args: "disk undrain 4 -dry-run", stdin: noTerminal, code: 0, says: []string{"dry run: disk 4: flicker count reset from 7 to 0"}, sent: []meta.AdminOp{meta.AdminUndrain}},
	} {
		var sent []meta.AdminOp
		send := func(_ adminConfig, a *meta.Admin) (meta.AdminAnswer, error) {
			sent = append(sent, a.Op)
			if a.Op == meta.AdminPG && a.PG == 4 {
				return meta.AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: 7, Hear: []uint32{2, 5}}}, nil
			}
			if a.Op == meta.AdminPG {
				return meta.AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: 7, Hear: []uint32{6}}, Unfound: 2}, nil
			}
			if a.Op == meta.AdminUndrain {
				return meta.AdminAnswer{Did: "disk 4: flicker count reset from 7 to 0"}, nil
			}
			return meta.AdminAnswer{GiveUp: chunkstore.GiveUp{Interval: a.Interval}}, nil
		}
		var stdin io.Reader = strings.NewReader(c.input)
		if c.stdin != nil {
			stdin = c.stdin(t)
		}
		var out bytes.Buffer
		code := adminWith(send, append(strings.Fields(c.args), "-ctl", "1=127.0.0.1:1"), stdin, &out, &out)
		if code != c.code || !slices.Equal(sent, c.sent) {
			t.Errorf("%s: exit %d, sent %v; want %d, %v; it said:\n%s", c.name, code, sent, c.code, c.sent, out.String())
		}
		for _, s := range c.says {
			if !strings.Contains(out.String(), s) {
				t.Errorf("%s: it did not say %q:\n%s", c.name, s, out.String())
			}
		}
		if c.code == 0 && c.input == "" && c.stdin == nil && strings.Contains(out.String(), "run it?") {
			t.Errorf("%s: -yes still asked:\n%s", c.name, out.String())
		}
	}
}

// meta restore says what it loses, from the export's own time, and asks before it sends the
// control plane anything; with no terminal and no -yes it refuses, naming -yes.
func TestMetaRestoreAsksFirst(t *testing.T) {
	at := time.Date(2026, 12, 5, 3, 17, 0, 0, time.UTC)
	f := []byte(meta.ExportMagic)
	for _, b := range []meta.ExportBlock{{Kind: meta.ExportGroup, Group: 1, Index: 1, Ctl: true}, {Kind: meta.ExportGroupEnd}, {Kind: meta.ExportEnd, Count: 1, At: at.UnixNano()}} {
		var err error
		if f, err = meta.AppendExportBlock(f, &b); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(t.TempDir(), "20261205T031700Z.rsx")
	if err := os.WriteFile(path, f, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseMeta([]string{"meta", "restore", "-from", path, "-ctl", "1=127.0.0.1:1", "-peers", "2=127.0.0.1:1", "-timeout", "1ms"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := restoreMeta(cfg, strings.NewReader("n\n"), &out); !errors.Is(err, errNotRun) ||
		!strings.Contains(out.String(), "replaced by the export's, written 2026-12-05T03:17:00Z: a metadata change since is lost") || !strings.HasSuffix(out.String(), "run it? [y/N] ") {
		t.Errorf("answered n: %v; it said:\n%s", err, out.String())
	}
	out.Reset()
	if err := restoreMeta(cfg, noTerminal(t), &out); err == nil || !strings.Contains(err.Error(), "-yes") || strings.Contains(out.String(), "run it?") {
		t.Errorf("no terminal: %v; it said:\n%s", err, out.String())
	}
}
