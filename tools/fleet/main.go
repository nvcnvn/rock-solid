// Command fleet keeps the idle cores of every machine we have running the seed sweep's fleet lane
// (docs/design/testing-fleet.md). One loop on the Mac reads the list of machines, asks each host every
// minute how many cores sit idle, and starts there a chunk of at most about 15 minutes sized to them:
// a part of a sweep range (tools/sweep next -fleet) run by scripts/fleet-chunk.sh in a worktree of
// the commit swept. A finished chunk is fetched and recorded from the Mac (scripts/sweep-record.sh),
// so hosts hold no GitHub token; a chunk killed early is not recorded, and its units are swept again.
// The loop also triages each new sweep issue on the Mac (scripts/triage.sh), one at a time. A queued
// mutation run, of a spec or of a Go package, is cut into slices (scripts/mutate-part.sh,
// scripts/gomut-part.sh) that Linux hosts run between their sweep chunks, and its report is written
// on the Mac once every slice has run.
//
//	fleet run [-dir d] [-repo r] [-ref origin/main] [-minutes 15] [-dry-run] [-once]
//	fleet status [-dir d]
//	fleet record [-dir d] [-repo r] [-dry-run] <chunk-id>   records a finished chunk kept in d/out
//	fleet mutate [-dir d] [-repo r] [-ref origin/main] [-sites re] <model or package dir> [cfg or test...]   queues a mutation run
//
// The directory (default ~/.cache/rock-solid/fleet) holds state.json, the
// chunks' log chunks.tsv, worktrees in wt/, fetched chunks in out/ and mutation runs in mutate/.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type chunk struct {
	ID, Commit, Out                         string
	Range, Units, SeedsRange, Shard, Shards int
	Jobs                                    int
	MemGB                                   float64
	Started                                 time.Time
	Mut                                     *mutPart `json:",omitempty"`
}

type hostState struct {
	Chunk  *chunk
	Probed time.Time
	Arch   string
	Idle   int
	Note   string
	// Swept is whether the host's last chunk swept seeds; a mutation slice runs only after one.
	Swept bool
	// Held is the mutation slice the host was cut short in, which it takes again first.
	Held *mutPart `json:",omitempty"`
}

type fleet struct {
	dir, repo, ref string
	dryRun         bool
	minutes        float64
	hosts          []host
	state          map[string]*hostState
	commit         string
	// mu guards each hostState's Chunk, which the yield loop reads while a pass records or starts.
	mu sync.Mutex
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "fleet:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: fleet run|status|record|mutate")
	}
	home, _ := os.UserHomeDir()
	fl := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f := &fleet{}
	fl.StringVar(&f.dir, "dir", filepath.Join(home, ".cache/rock-solid/fleet"), "the fleet's directory")
	fl.StringVar(&f.repo, "repo", ".", "the checkout whose origin the fleet sweeps and whose scripts/dev/machines lists the hosts")
	fl.StringVar(&f.ref, "ref", "origin/main", "the commit swept, fetched from origin when it is origin/main")
	fl.BoolVar(&f.dryRun, "dry-run", false, "record no ledger row and open no issue: print them")
	fl.Float64Var(&f.minutes, "minutes", 15, "the CPU minutes per core a chunk is sized to")
	once := fl.Bool("once", false, "one pass over the hosts, then exit")
	sites := fl.String("sites", "", "a Go mutation run's sites: a regexp on file.go:Func")
	if err := fl.Parse(args[1:]); err != nil {
		return err
	}
	if err := f.load(); err != nil {
		return err
	}
	switch args[0] {
	case "run":
		// One loop per repository, whatever its directory: two would pick the same units.
		common, err := f.git(context.Background(), f.repo, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if err != nil {
			return err
		}
		lock, err := os.OpenFile(filepath.Join(strings.TrimSpace(string(common)), "fleet.lock"), os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return err
		}
		defer lock.Close()
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			return fmt.Errorf("another fleet loop runs on %s: %v", f.repo, err)
		}
		if !mutMinutesOK(f.minutes) {
			logf("no mutation slice starts: a slice of %g minutes cannot finish a TLC run of %d s", f.minutes, mutLimit)
		}
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer stop()
		if !*once {
			go f.triageLoop(ctx)
			go func() {
				for {
					select {
					case <-ctx.Done():
						return
					case <-time.After(30 * time.Second):
						f.yieldAll(ctx)
					}
				}
			}()
		}
		for {
			f.pass(ctx)
			if *once {
				return nil
			}
			select {
			case <-ctx.Done():
				f.giveBack()
				return nil
			case <-time.After(time.Minute):
			}
		}
	case "status":
		return f.status(os.Stdout, time.Now())
	case "mutate":
		if fl.NArg() < 1 {
			return errors.New("usage: fleet mutate [-ref r] [-sites re] <model or package dir> [cfg or test...]")
		}
		return f.queueMut(context.Background(), fl.Arg(0), fl.Args()[1:], *sites)
	case "record":
		if fl.NArg() != 1 {
			return errors.New("usage: fleet record [-dry-run] <chunk-id>")
		}
		var c chunk
		b, err := os.ReadFile(filepath.Join(f.dir, "out", fl.Arg(0), "chunk.json"))
		if err == nil {
			err = json.Unmarshal(b, &c)
		}
		if err != nil {
			return err
		}
		return f.record(context.Background(), &c, filepath.Join(f.dir, "out", c.ID))
	}
	return fmt.Errorf("unknown command %q", args[0])
}

func (f *fleet) load() error {
	list := exec.Command(filepath.Join(f.repo, "scripts/dev/env.sh"), "fleet")
	list.Stderr = os.Stderr
	b, err := list.Output()
	if err != nil {
		return fmt.Errorf("the list of machines: %v", err)
	}
	if f.hosts, err = parseHosts(bytes.NewReader(b)); err != nil {
		return err
	}
	f.state = map[string]*hostState{}
	if b, err := os.ReadFile(filepath.Join(f.dir, "state.json")); err == nil {
		if err := json.Unmarshal(b, &f.state); err != nil {
			return err
		}
	}
	for _, h := range f.hosts {
		if f.state[h.name] == nil {
			f.state[h.name] = &hostState{}
		}
	}
	if f.repo, err = filepath.Abs(f.repo); err != nil {
		return err
	}
	return nil
}

func (f *fleet) save() {
	b, _ := json.MarshalIndent(f.state, "", " ")
	tmp := filepath.Join(f.dir, "state.json.tmp")
	err := os.WriteFile(tmp, b, 0o644)
	if err == nil {
		err = os.Rename(tmp, filepath.Join(f.dir, "state.json"))
	}
	if err != nil {
		logf("state.json: %v", err)
	}
}

func logf(format string, a ...any) {
	fmt.Printf("%s %s\n", time.Now().Format("2006-01-02 15:04:05"), fmt.Sprintf(format, a...))
}

// pass probes every host once: it ends every chunk that must yield, then records a chunk that ended
// and starts one where cores sit idle.
func (f *fleet) pass(ctx context.Context) {
	f.commit = ""
	probes := f.yieldAll(ctx)
	for _, h := range f.hosts {
		if ctx.Err() != nil {
			return
		}
		st := f.state[h.name]
		if err := f.step(ctx, h, st, probes[h.name]); err != nil {
			st.Note = err.Error()
			logf("%s: %v", h.name, err)
		}
		f.save()
	}
}

type probed struct {
	p       probe
	err     error
	yielded string
}

// yieldAll probes every host at once and ends each running chunk that must yield, so a host's owner
// never waits on another host's record or start, nor on an unreachable host.
func (f *fleet) yieldAll(ctx context.Context) map[string]probed {
	f.mu.Lock()
	chunks := map[string]chunk{}
	for name, st := range f.state {
		if st.Chunk != nil {
			chunks[name] = *st.Chunk
		}
	}
	f.mu.Unlock()
	var mu sync.Mutex
	var wg sync.WaitGroup
	res := map[string]probed{}
	for _, h := range f.hosts {
		wg.Go(func() {
			c, running := chunks[h.name]
			var r probed
			var b []byte
			b, r.err = h.sh(ctx, time.Minute, probeScript(c.Out), nil)
			if r.err == nil {
				r.p, r.err = parseProbe(string(b))
			}
			if r.err == nil && running && r.p.exit == "" && r.p.alive {
				r.yielded = yield(h, r.p, time.Now())
				if r.yielded == "" && c.Mut != nil && time.Since(c.Started) > time.Duration(f.minutes*float64(time.Minute)) {
					r.yielded = fmt.Sprintf("its %g minutes are up", f.minutes)
				}
				if r.yielded != "" {
					logf("%s: ending chunk %s: %s", h.name, c.ID, r.yielded)
					if _, err := h.sh(ctx, time.Minute, killScript(c.Out), nil); err != nil {
						logf("%s: ending chunk %s: %v", h.name, c.ID, err)
					}
				}
			}
			mu.Lock()
			res[h.name] = r
			mu.Unlock()
		})
	}
	wg.Wait()
	return res
}

func killScript(out string) string {
	return fmt.Sprintf(`for f in %[1]s/pid %[1]s/outer; do kill -TERM -$(cat $f) 2>/dev/null; done; true`, out)
}

func (f *fleet) step(ctx context.Context, h host, st *hostState, r probed) error {
	if r.err != nil {
		return fmt.Errorf("unreachable: %v", r.err)
	}
	p, now := r.p, time.Now()
	st.Probed, st.Arch, st.Note = now, p.arch, ""
	if c := st.Chunk; c != nil {
		st.Idle = 0
		if r.yielded != "" {
			st.Note = "ending its chunk: " + r.yielded
			return nil
		}
		if p.exit != "" || !p.alive {
			return f.finish(ctx, h, st, p)
		}
		return nil
	}
	cores, mem, why := idle(h, p, now)
	st.Idle, st.Note = cores, why
	if why != "" {
		return nil
	}
	if h.ssh != nil && st.Swept {
		if started, err := f.startMut(ctx, h, st, cores, mem); started || err != nil {
			return err
		}
	}
	if n := jobs(cores, mem); n < 1 {
		st.Note = fmt.Sprintf("%.1f GB free is too little", mem)
		return nil
	}
	return f.start(ctx, h, st, cores, mem)
}

func probeScript(out string) string {
	return `if [ -r /proc/loadavg ]; then
	echo nproc $(nproc); echo load $(cut -d' ' -f1 /proc/loadavg)
	awk '/MemAvailable/ { print "mem", $2 / 1048576 }' /proc/meminfo
	l=~/.cache/rock-solid/heavy.lock
	[ ! -e $l ] || flock -n $l true || echo lock
else
	~/.claude/bin/res ls | sed 's/^ */res /'
fi
echo arch $(uname -m)
out=` + out + `
if [ -n "$out" ]; then
	[ ! -f $out/exit ] || echo exit $(cat $out/exit)
	[ ! -f $out/meta ] || echo meta
	! kill -0 $(cat $out/outer 2>/dev/null) 2>/dev/null || echo alive
fi`
}

// bound makes ctx's end kill cmd's whole process group and stop waiting on its output soon after, so
// a git, gh or ssh that its children keep alive cannot outlast its time limit.
func bound(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// sh runs script on h, by ssh or here, with stdin if not nil, and returns its output.
func (h host) sh(ctx context.Context, timeout time.Duration, script string, stdin io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if h.ssh == nil {
		cmd = exec.CommandContext(ctx, "sh", "-c", script)
	} else {
		args := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15"}, h.ssh[1:]...)
		cmd = exec.CommandContext(ctx, h.ssh[0], append(args, script)...)
	}
	bound(cmd)
	cmd.Stdin = stdin
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return b, fmt.Errorf("%v: %s", err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

// git runs git in dir, within 3 minutes unless ctx ends sooner or later.
func (f *fleet) git(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
	}
	cmd := bound(exec.CommandContext(ctx, "git", args...))
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(), f.gitEnv()...), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		return b, fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return b, nil
}

// gitEnv reaches GitHub with the key FLEET_SSH_KEY names, if any, so a locked key agent does not stop
// the fleet, and notices a stalled connection.
func (f *fleet) gitEnv() []string {
	ssh := "ssh -o ServerAliveInterval=15"
	if k := os.Getenv("FLEET_SSH_KEY"); k != "" {
		ssh += " -i " + k + " -o IdentitiesOnly=yes"
	}
	return []string{"GIT_SSH_COMMAND=" + ssh}
}

// worktree is the Mac's worktree of commit, where the fleet runs tools/sweep and records chunks.
func (f *fleet) worktree(ctx context.Context, commit string) (string, error) {
	wt := filepath.Join(f.dir, "wt", commit[:12])
	if _, err := os.Stat(wt); err == nil {
		return wt, nil
	}
	_, err := f.git(ctx, f.repo, nil, "worktree", "add", "-q", "--detach", wt, commit)
	return wt, err
}

// head resolves the commit swept, once a pass, and drops the Mac's worktrees of other commits that
// no running chunk uses.
func (f *fleet) head(ctx context.Context) (string, error) {
	if f.commit != "" {
		return f.commit, nil
	}
	if f.ref == "origin/main" {
		if _, err := f.git(ctx, f.repo, nil, "fetch", "-q", "origin", "main"); err != nil {
			return "", err
		}
	}
	b, err := f.git(ctx, f.repo, nil, "rev-parse", f.ref+"^{commit}")
	if err != nil {
		return "", err
	}
	f.commit = strings.TrimSpace(string(b))
	keep := map[string]bool{f.commit[:12]: true}
	for _, st := range f.state {
		if st.Chunk != nil {
			keep[st.Chunk.Commit[:12]] = true
		}
	}
	old, _ := filepath.Glob(filepath.Join(f.dir, "wt", "*"))
	for _, wt := range old {
		if !keep[filepath.Base(wt)] {
			f.git(ctx, f.repo, nil, "worktree", "remove", "--force", wt)
		}
	}
	return f.commit, nil
}

// start picks the next chunk for cores and starts it on h, detached.
func (f *fleet) start(ctx context.Context, h host, st *hostState, cores int, mem float64) error {
	commit, err := f.head(ctx)
	if err != nil {
		return err
	}
	wt, err := f.worktree(ctx, commit)
	if err != nil {
		return err
	}
	if _, err := f.git(ctx, wt, nil, "fetch", "-q", "origin", "sweep-ledger"); err != nil {
		return err
	}
	ledger, err := f.git(ctx, wt, nil, "show", "FETCH_HEAD:ledger.tsv")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(wt, "fleet-ledger.tsv"), ledger, 0o644); err != nil {
		return err
	}
	var busy []string
	for _, s := range f.state {
		if s.Chunk != nil {
			busy = append(busy, fmt.Sprintf("%d:%d", s.Chunk.Range, s.Chunk.Units))
		}
	}
	n := jobs(cores, mem)
	goCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	cmd := bound(exec.CommandContext(goCtx, "go", "run", "./tools/sweep", "next", "-fleet", "-cores", strconv.Itoa(n),
		"-minutes", fmt.Sprint(f.minutes), "-busy", strings.Join(busy, ","), "fleet-ledger.tsv"))
	cmd.Dir = wt
	b, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("sweep next -fleet: %v", err)
	}
	c := &chunk{Commit: commit, Jobs: n, MemGB: float64(n) * 1.5, Started: time.Now()}
	if _, err := fmt.Sscan(string(b), &c.Range, &c.Units, &c.SeedsRange, &c.Shard, &c.Shards); err != nil {
		return fmt.Errorf("sweep next -fleet said %q: %v", b, err)
	}
	c.ID = fmt.Sprintf("%s-%d-%d", h.name, c.Range, c.Started.Unix())
	if err := f.launch(ctx, h, st, c, ""); err != nil {
		return err
	}
	st.Swept = true
	logf("%s: started chunk %s: range %d, %d units (seeds range %d part %d/%d) at %s on %d cores", h.name, c.ID,
		c.Range, c.Units, c.SeedsRange, c.Shard, c.Shards, commit[:12], c.Jobs)
	return nil
}

// launch starts chunk c on h, detached, in a worktree of its commit there: scripts/fleet-chunk.sh
// runs the sweep's part of c, or command if not empty, under the host's cap or the Mac's resource
// ledger.
func (f *fleet) launch(ctx context.Context, h host, st *hostState, c *chunk, command string) error {
	hostWT := filepath.Join(f.dir, "wt", c.Commit[:12])
	c.Out = filepath.Join(f.dir, "out", c.ID)
	if h.ssh != nil {
		hostWT = "~/runs/fleet-wt-" + c.Commit[:12]
		c.Out = "~/runs/fleet-out/" + c.ID
		if err := f.push(ctx, h, c.Commit); err != nil {
			return err
		}
	}
	launch := fmt.Sprintf(`set -e; . ~/.profile >/dev/null 2>&1 || true; mkdir -p %[2]s; cd %[1]s
set -m; nohup scripts/fleet-chunk.sh %[2]s %[3]d %[4]d %[5]d %[6]d %[7]g %[8]s >%[2]s/log 2>&1 </dev/null &
echo $! >%[2]s/outer`, hostWT, c.Out, c.SeedsRange, c.Shard, c.Shards, c.Jobs, c.MemGB, command)
	if _, err := h.sh(ctx, time.Minute, launch, nil); err != nil {
		return fmt.Errorf("starting chunk %s: %v", c.ID, err)
	}
	f.mu.Lock()
	st.Chunk, st.Note = c, ""
	f.mu.Unlock()
	return nil
}

// push sends the commit to h's clone, ~/rock-solid (made empty if missing), and leaves it there the
// one fleet worktree.
func (f *fleet) push(ctx context.Context, h host, commit string) error {
	if _, err := h.sh(ctx, time.Minute, `[ -d ~/rock-solid/.git ] || git init -q ~/rock-solid`, nil); err != nil {
		return err
	}
	dest := h.ssh[len(h.ssh)-1]
	sshCmd := strings.Join(append(h.ssh[:len(h.ssh)-1:len(h.ssh)-1], "-o", "BatchMode=yes", "-o", "ServerAliveInterval=15"), " ")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if _, err := f.git(ctx, f.repo, []string{"GIT_SSH_COMMAND=" + sshCmd}, "push", "-q", dest+":rock-solid",
		"+"+commit+":refs/fleet/"+commit); err != nil {
		return err
	}
	wt := "~/runs/fleet-wt-" + commit[:12]
	_, err := h.sh(ctx, time.Minute, fmt.Sprintf(`set -e; mkdir -p ~/runs/fleet-out; cd ~/rock-solid
for d in ~/runs/fleet-wt-*; do [ ! -d "$d" ] || [ "$d" = %[1]s ] || git worktree remove --force "$d"; done
[ -d %[1]s ] || git worktree add -q --detach %[1]s %[2]s`, wt, commit), nil)
	return err
}

// finish fetches a chunk that ended and records it if it finished its seeds; one killed early leaves
// no row, so its units are swept again.
func (f *fleet) finish(ctx context.Context, h host, st *hostState, p probe) error {
	c := st.Chunk
	local := filepath.Join(f.dir, "out", c.ID)
	result := "killed"
	defer func() {
		f.mu.Lock()
		st.Chunk = nil
		f.mu.Unlock()
		secs := int(time.Since(c.Started).Seconds())
		if meta, err := os.ReadFile(filepath.Join(local, "meta")); err == nil {
			fmt.Sscan(string(meta), &secs)
		}
		f.logChunk(h.name, c, result, secs)
	}()
	if !p.meta {
		logf("%s: chunk %s ended unfinished (exit %q)", h.name, c.ID, p.exit)
		if c.Mut != nil {
			st.Held = c.Mut
		}
		_, err := h.sh(ctx, time.Minute, "rm -rf "+c.Out, nil)
		return err
	}
	if h.ssh != nil {
		if err := os.MkdirAll(local, 0o755); err != nil {
			return err
		}
		tgz, err := h.sh(ctx, 5*time.Minute, "tar -C "+c.Out+" -cf - .", nil)
		if err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, "tar", "-C", local, "-xf", "-")
		cmd.Stdin = bytes.NewReader(tgz)
		if b, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("untar chunk %s: %v: %s", c.ID, err, b)
		}
		h.sh(ctx, time.Minute, "rm -rf "+c.Out, nil)
	}
	b, _ := json.Marshal(c)
	if err := os.WriteFile(filepath.Join(local, "chunk.json"), b, 0o644); err != nil {
		return err
	}
	if c.Mut != nil {
		var err error
		result, err = f.finishMut(h.name, c, local)
		return err
	}
	result = "lost"
	if err := f.record(ctx, c, local); err != nil {
		return fmt.Errorf("recording chunk %s (kept in %s; `fleet record %s` retries): %v", c.ID, local, c.ID, err)
	}
	result = "ok"
	if meta, _ := os.ReadFile(filepath.Join(local, "meta")); len(strings.Fields(string(meta))) == 3 && strings.Fields(string(meta))[2] != "0" {
		result = "fail"
		return nil
	}
	return os.RemoveAll(local)
}

// record appends the chunk's ledger row and opens its issues by scripts/sweep-record.sh in the
// worktree of its commit.
func (f *fleet) record(ctx context.Context, c *chunk, dir string) error {
	wt, err := f.worktree(ctx, c.Commit)
	if err != nil {
		return err
	}
	flags := "-units " + strconv.Itoa(c.Units)
	if f.dryRun {
		flags += " -dry-run"
	}
	f.git(ctx, wt, nil, "worktree", "remove", "--force", "ledger")
	defer f.git(ctx, wt, nil, "worktree", "remove", "--force", "ledger")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := bound(exec.CommandContext(ctx, "scripts/sweep-record.sh", strconv.Itoa(c.Range), "1", dir))
	cmd.Dir = wt
	email, _ := f.git(ctx, wt, nil, "config", "user.email")
	cmd.Env = append(append(os.Environ(), f.gitEnv()...), "GITHUB_SHA="+c.Commit, "SWEEP_FLAGS="+flags,
		"SWEEP_RUN=the fleet's chunk "+c.ID)
	for _, who := range []string{"AUTHOR", "COMMITTER"} {
		cmd.Env = append(cmd.Env, "GIT_"+who+"_NAME=rock-solid fleet", "GIT_"+who+"_EMAIL="+strings.TrimSpace(string(email)))
	}
	out, err := cmd.CombinedOutput()
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		logf("record %s: %s", c.ID, l)
	}
	return err
}

const chunkLogHeader = "end\thost\tcommit\trange\tunits\tjobs\tseconds\tresult"

// triageLoop runs scripts/triage.sh on each open issue labelled needs-triage, one at a time, at
// start and every 10 minutes, from a worktree of its own at the ref swept; the script reserves its
// replay and TLC runs through res and limits each once res grants it, so a wait there counts against no
// limit. An issue whose triage failed waits for the loop's restart.
func (f *fleet) triageLoop(ctx context.Context) {
	tried := map[string]bool{}
	wt := filepath.Join(f.dir, "triage")
	for {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		cmd := bound(exec.CommandContext(lctx, "gh", "issue", "list", "--label", "needs-triage", "--state", "open",
			"--json", "number", "-q", ".[].number"))
		cmd.Dir = f.repo
		out, err := cmd.Output()
		cancel()
		if err != nil {
			logf("triage: gh issue list: %v", err)
		}
		for _, n := range strings.Fields(string(out)) {
			if tried[n] || ctx.Err() != nil {
				continue
			}
			tried[n] = true
			if _, err = os.Stat(wt); err != nil {
				_, err = f.git(ctx, f.repo, nil, "worktree", "add", "-q", "--detach", wt, f.ref)
			} else {
				_, err = f.git(ctx, wt, nil, "checkout", "-q", "--detach", f.ref)
			}
			if err != nil {
				logf("triage #%s: %v", n, err)
				continue
			}
			args := []string{n}
			if f.dryRun {
				args = []string{"-dry-run", n}
			}
			cmd := bound(exec.CommandContext(ctx, "scripts/triage.sh", args...))
			// The script's trap removes its worktree and work directory on a TERM, not on bound's KILL.
			cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
			cmd.WaitDelay = time.Minute
			cmd.Dir = wt
			cmd.Env = append(os.Environ(), f.gitEnv()...)
			b, err := cmd.CombinedOutput()
			for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
				logf("triage #%s: %s", n, l)
			}
			if err != nil {
				logf("triage #%s: %v", n, err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
	}
}

// logChunk logs a chunk that ended: its seconds are its seeds' run, not a wait in res before it, once
// it finished.
func (f *fleet) logChunk(name string, c *chunk, result string, secs int) {
	path := filepath.Join(f.dir, "chunks.tsv")
	line := fmt.Sprintf("%s\t%s\t%s\t%d\t%d\t%d\t%d\t%s\n", time.Now().UTC().Format(time.RFC3339), name, c.Commit[:12],
		c.Range, c.Units, c.Jobs, secs, result)
	if _, err := os.Stat(path); err != nil {
		line = chunkLogHeader + "\n" + line
	}
	lf, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		logf("chunks.tsv: %v", err)
		return
	}
	defer lf.Close()
	lf.WriteString(line)
}

// giveBack ends every running chunk when the loop stops; they are not recorded.
func (f *fleet) giveBack() {
	ctx := context.Background()
	for _, h := range f.hosts {
		if c := f.state[h.name].Chunk; c != nil {
			logf("%s: ending chunk %s: the fleet stops", h.name, c.ID)
			h.sh(ctx, time.Minute, fmt.Sprintf(`for f in %[1]s/pid %[1]s/outer; do kill -TERM -$(cat $f) 2>/dev/null; done; rm -rf %[1]s`, c.Out), nil)
			f.logChunk(h.name, c, "stopped", int(time.Since(c.Started).Seconds()))
			f.mu.Lock()
			f.state[h.name].Chunk = nil
			if c.Mut != nil {
				f.state[h.name].Held = c.Mut
			}
			f.mu.Unlock()
		}
	}
	f.save()
}

// seedHours sums, per host, the CPU hours of recorded chunks that ended since each of from.
func seedHours(r io.Reader, from ...time.Time) (map[string][]float64, error) {
	hours := map[string][]float64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		fl := strings.Split(sc.Text(), "\t")
		if len(fl) != 8 || fl[0] == "end" || (fl[7] != "ok" && fl[7] != "fail") {
			continue
		}
		end, err := time.Parse(time.RFC3339, fl[0])
		if err != nil {
			return nil, err
		}
		jobs, _ := strconv.Atoi(fl[5])
		secs, _ := strconv.Atoi(fl[6])
		if hours[fl[1]] == nil {
			hours[fl[1]] = make([]float64, len(from))
		}
		for i, t := range from {
			if !end.Before(t) {
				hours[fl[1]][i] += float64(jobs*secs) / 3600
			}
		}
	}
	return hours, sc.Err()
}

func (f *fleet) status(w io.Writer, now time.Time) error {
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	week := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
	var hours map[string][]float64
	if lf, err := os.Open(filepath.Join(f.dir, "chunks.tsv")); err == nil {
		defer lf.Close()
		if hours, err = seedHours(lf, day, week); err != nil {
			return err
		}
	}
	if b, err := os.ReadFile(filepath.Join(f.dir, "pid")); err != nil {
		fmt.Fprintln(w, "the loop is not running (scripts/fleet.sh start)")
	} else if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); syscall.Kill(pid, 0) != nil {
		fmt.Fprintln(w, "the loop is not running (scripts/fleet.sh start); its pid file is stale")
	}
	fmt.Fprintf(w, "%-8s %-7s %5s %4s  %-44s %-6s %10s %9s  %s\n", "host", "arch", "cores", "idle", "runs", "since", "seed-h day", "week", "note")
	for _, h := range f.hosts {
		st := f.state[h.name]
		runs, since := "-", "-"
		if c := st.Chunk; c != nil && c.Mut != nil {
			runs = fmt.Sprintf("mutate %s part %d/%d on %d cores at %s", c.Mut.Model, c.Mut.Part, c.Mut.Parts, c.Jobs, c.Commit[:8])
			since = c.Started.Format("15:04")
		} else if c != nil {
			runs = fmt.Sprintf("range %d+%du on %d cores at %s", c.Range, c.Units, c.Jobs, c.Commit[:8])
			since = c.Started.Format("15:04")
		}
		note := st.Note
		if st.Probed.IsZero() {
			note = "never probed"
		} else if age := now.Sub(st.Probed); age > 3*time.Minute {
			note = fmt.Sprintf("probed %s ago; %s", age.Round(time.Minute), note)
		}
		hs := hours[h.name]
		if hs == nil {
			hs = []float64{0, 0}
		}
		fmt.Fprintf(w, "%-8s %-7s %5d %4d  %-44s %-6s %10.1f %9.1f  %s\n", h.name, st.Arch, h.cores, st.Idle, runs, since, hs[0], hs[1], note)
	}
	return f.mutStatus(w)
}
