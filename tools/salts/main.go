// Command salts runs the seeded tests of the packages it is given on other schedules and lists those that
// fail on some; scripts/salts.sh is how to run it and says what it prints.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type unit struct {
	pkg, test string
	salt      int
}

type result struct {
	unit
	failure
	took time.Duration
}

func main() {
	first := flag.Int("first", 1, "the first salt")
	salts := flag.Int("salts", 20, "salts each test runs at")
	jobs := flag.Int("jobs", 4, "tests run at once, each in a process of its own")
	timeout := flag.Duration("timeout", 20*time.Minute, "the most one test takes at one salt")
	within := flag.Duration("within", 0, "start no salt after this long; 0 for no limit")
	only := flag.String("run", "", "only the tests this expression matches")
	list := flag.Bool("list", false, "print the tests and run none")
	out := flag.String("out", "", "the folder of the failed runs' output")
	flag.Parse()
	if err := run(flag.Args(), *first, *salts, *jobs, *timeout, *within, *only, *list, *out); err != nil {
		fmt.Fprintln(os.Stderr, "salts:", err)
		os.Exit(1)
	}
}

func run(pkgs []string, first, salts, jobs int, timeout, within time.Duration, only string, list bool, out string) error {
	want, err := regexp.Compile(only)
	if err != nil {
		return err
	}
	var tests []unit
	for _, p := range pkgs {
		p = "./" + strings.TrimSuffix(strings.TrimPrefix(p, "./"), "/")
		names, err := saltedTests(p)
		if err != nil {
			return err
		}
		for _, n := range names {
			if want.MatchString(n) {
				tests = append(tests, unit{pkg: p, test: n})
			}
		}
	}
	if len(tests) == 0 {
		return errors.New("no test of these packages takes a salt")
	}
	if list {
		for _, u := range tests {
			fmt.Println(u.pkg, u.test)
		}
		return nil
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	bins, err := os.MkdirTemp("", "salts")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(bins) }()
	bin := map[string]string{}
	for _, u := range slices.Clone(tests) {
		if bin[u.pkg] != "" {
			continue
		}
		bin[u.pkg] = filepath.Join(bins, strings.ReplaceAll(u.pkg[2:], "/", "-")+".test")
		if b, err := exec.Command("go", "test", "-c", "-o", bin[u.pkg], u.pkg).CombinedOutput(); err != nil {
			return fmt.Errorf("%s: %w\n%s", u.pkg, err, b)
		}
		if exec.Command(bin[u.pkg], "-test.run", "^$", "-seeds.salt", "1").Run() != nil {
			fmt.Fprintf(os.Stderr, "%s: its tests import no internal/sim/seeds, so no salt reaches them: not run\n", u.pkg)
			tests = slices.DeleteFunc(tests, func(t unit) bool { return t.pkg == u.pkg })
		}
	}
	start := time.Now()
	work, results := make(chan unit), make(chan result)
	var wg sync.WaitGroup
	for range jobs {
		wg.Go(func() {
			for u := range work {
				results <- one(u, bin[u.pkg], timeout, out)
			}
		})
	}
	ran := 0
	go func() {
		for s := first; s < first+salts && (ran == 0 || within == 0 || time.Since(start) < within); s++ {
			for _, u := range tests {
				u.salt = s
				work <- u
			}
			ran++
		}
		close(work)
		wg.Wait()
		close(results)
	}()
	var all []result
	for r := range results {
		all = append(all, r)
		if r.kind != "" {
			fmt.Fprintf(os.Stderr, "%s %s at salt %d: %s: %s\n", r.pkg, r.test, r.salt, r.kind, r.line)
		}
	}
	fmt.Print(table(all, first, ran, salts, time.Since(start)))
	return os.WriteFile(filepath.Join(out, "times"), []byte(times(all)), 0o644)
}

// one runs u in a process of its own, in its package's folder, and keeps the output of a run that failed.
func one(u unit, bin string, timeout time.Duration, out string) result {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	c := exec.CommandContext(ctx, bin, "-test.run", "^"+u.test+"$", "-test.timeout", "0", "-seeds.salt", fmt.Sprint(u.salt))
	c.Dir = u.pkg
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	start := time.Now()
	err := c.Run()
	r := result{unit: u, took: time.Since(start)}
	switch {
	case ctx.Err() != nil:
		r.failure = failure{kind: late, line: fmt.Sprintf("no end within %v", timeout)}
	case err != nil:
		r.failure = judge(b.String())
	default:
		return r
	}
	name := fmt.Sprintf("%s-%s-%d.log", strings.ReplaceAll(u.pkg[2:], "/", "-"), u.test, u.salt)
	if err := os.WriteFile(filepath.Join(out, name), b.Bytes(), 0o644); err != nil {
		r.line += " (output not kept: " + err.Error() + ")"
	}
	return r
}
