package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/ops"
)

// A walk killed, or whose progress write fails, before or after any one of its steps, is followed by one that ends its mark and
// restarts every node left; a refusal while the killed node comes back clears by itself.
func TestAWalkCutAtAnyStepIsFinishedByTheNext(t *testing.T) {
	for _, how := range []string{"killed before", "killed after", "write fails"} {
		for cut := 1; ; cut++ {
			c := newUpgradeCluster(t, uint64(cut))
			w, n, hit := c.walk(), 0, false
			step := func(do func() error) error {
				if n++; n != cut {
					return do()
				}
				hit = true
				if how == "killed after" {
					_ = do()
				}
				panic("cut")
			}
			update, mark, restart := w.update, w.mark, w.restart
			w.update = func(f func(*upgradeState)) error {
				if how == "write fails" {
					if n++; n == cut {
						hit = true
						return errors.New("no space left on device")
					}
					return update(f)
				}
				return step(func() error { return update(f) })
			}
			if how != "write fails" {
				w.mark = func(node uint32, end bool) error { return step(func() error { return mark(node, end) }) }
				w.restart = func(x ops.NodeStatus) error { return step(func() error { return restart(x) }) }
			}
			func() {
				defer func() {
					if r := recover(); r != nil && r != "cut" {
						panic(r)
					}
				}()
				_ = w.run()
			}()
			if !hit {
				break
			}
			c.hashing = 0
			var err error
			for range 10 {
				next := c.walk()
				next.resume = true
				if err = next.run(); err == nil {
					break
				}
			}
			seen := slices.Compact(slices.Sorted(slices.Values(c.restarted)))
			if err != nil || c.marked != 0 || !slices.Equal(seen, []uint32{1, 2, 3, 4}) || c.state.Marked != 0 {
				t.Errorf("%s step %d: %v, restarted %v, node %d marked, state %+v", how, cut, err, c.restarted, c.marked, c.state)
			}
		}
	}
}

// Without the leader's read the audit log is a voter's, which may lag an operator's newer mark.
func TestAVotersOldAuditLogEndsNoMark(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	c.state, c.marked = upgradeState{Marked: 3, MarkedAt: 7, Walking: true}, 3
	c.audit = []ops.AuditRecord{{At: 7, Command: "upgrade", Args: "maintenance node-3"}}
	w := c.walk()
	read := w.read
	w.read = func() (*ops.Status, map[uint32]uint64) {
		st, runs := read()
		st.Map.From, st.State, st.Name = "voter", ops.Degraded, "Degraded"
		return st, runs
	}
	if err := w.run(); err == nil || c.marked != 3 || c.state.Marked != 3 {
		t.Fatalf("%v, node %d marked, restarted %v", err, c.marked, c.restarted)
	}
}

// The progress file: a full disk or a crash in the middle of a write keeps the old state, and a file of the build before reads.
func TestUpgradeProgressSurvivesAFailedWrite(t *testing.T) {
	f := upgradeFiles{path: filepath.Join(t.TempDir(), "c.upgrade.json")}
	if err := os.WriteFile(f.path, []byte(`{"done":[2],"marked":3,"paused":false,"walking":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.path+".tmp", 0o755); err != nil {
		t.Fatal(err)
	}
	pause := func(s *upgradeState) { s.Paused = true }
	if err := f.update(pause); err == nil || f.state().Paused {
		t.Fatalf("a write that failed: %v, %+v", err, f.state())
	}
	if err := os.Remove(f.path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.path+".tmp", []byte(`{"do`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := f.update(pause); err != nil || fmt.Sprint(f.state()) != fmt.Sprint(upgradeState{Done: []uint32{2}, Marked: 3, Paused: true, Walking: true}) {
		t.Fatalf("%v, %+v", err, f.state())
	}
}

// A pause that lands between a walk's read of its progress and its first write stops it before its first node.
func TestAPauseAsAWalkStartsStopsIt(t *testing.T) {
	c := newUpgradeCluster(t, 1)
	w := c.walk()
	update, first := w.update, true
	w.update = func(f func(*upgradeState)) error {
		c.state.Paused, first = c.state.Paused || first, false
		return update(f)
	}
	if err := w.run(); !errors.Is(err, errPaused) || len(c.restarted) != 0 {
		t.Fatalf("%v, restarted %v", err, c.restarted)
	}
}
