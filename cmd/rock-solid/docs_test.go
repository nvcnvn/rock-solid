package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nvcnvn/rock-solid/internal/chunkstore"
)

var update = flag.Bool("update", false, "rewrite docs/operator/reference/cli.md and the outputs of the runnable examples in docs/operator")

const (
	operatorDocs = "../../docs/operator"
	cliPage      = operatorDocs + "/reference/cli.md"
	// fixtures holds the saved answers a runnable example reads, one directory each, which
	// internal/node's TestOperatorFixture writes.
	fixtures = "testdata/operator"
)

// cliCommand is a command and the flags its parser defines.
type cliCommand struct {
	command
	flags []*flag.Flag
}

func (c *cliCommand) flag(name string) *flag.Flag {
	i := slices.IndexFunc(c.flags, func(f *flag.Flag) bool { return f.Name == name })
	if i < 0 {
		return nil
	}
	return c.flags[i]
}

// cliTree is every command with the flags its parser defines, read by running it with -h and
// keeping each flag set it makes.
func cliTree(t *testing.T) []*cliCommand {
	defer func(f func(string, flag.ErrorHandling) *flag.FlagSet) { newFlagSet = f }(newFlagSet)
	var made []*flag.FlagSet
	newFlagSet = func(name string, h flag.ErrorHandling) *flag.FlagSet {
		fs := flag.NewFlagSet(name, h)
		fs.SetOutput(io.Discard)
		made = append(made, fs)
		return fs
	}
	var tree []*cliCommand
	for _, c := range commands {
		made = nil
		if p, _, _ := dispatch(append(strings.Fields(c.path), "-h"), strings.NewReader(""), io.Discard, io.Discard); p != nil {
			t.Fatalf("rock-solid %s -h started a daemon", c.path)
		}
		if len(made) == 0 {
			t.Errorf("rock-solid %s -h reaches no flag set: the command is gone or renamed", c.path)
		}
		cc := &cliCommand{command: c}
		for _, fs := range made {
			fs.VisitAll(func(f *flag.Flag) {
				if cc.flag(f.Name) == nil {
					cc.flags = append(cc.flags, f)
				}
			})
		}
		slices.SortFunc(cc.flags, func(a, b *flag.Flag) int { return strings.Compare(a.Name, b.Name) })
		tree = append(tree, cc)
	}
	return tree
}

// The command line reference is generated from the commands' own flag sets, and every subcommand
// the parsers know is in the commands table.
func TestCLIReference(t *testing.T) {
	tree := cliTree(t)
	var paths []string
	for _, c := range tree {
		paths = append(paths, c.path)
	}
	for _, sub := range []struct {
		word string
		ops  []string
	}{{"disk", keys(diskOps)}, {"pg", keys(pgOps)}, {"node", keys(nodeActions)}} {
		for _, op := range sub.ops {
			if !slices.Contains(paths, sub.word+" "+op) {
				t.Errorf("rock-solid %s %s is not in the commands table", sub.word, op)
			}
		}
	}
	compareOrUpdate(t, cliPage, renderCLI(tree))
}

func keys[V any](m map[string]V) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// renderCLI is the reference page: a section per flag set, each with the commands that share it.
func renderCLI(tree []*cliCommand) []byte {
	var b bytes.Buffer
	b.WriteString("# Command line\n\n<!-- Generated from cmd/rock-solid by TestCLIReference: edit the commands and their flags there, then\n     go test ./cmd/rock-solid -run TestCLIReference -update -->\n\n")
	b.WriteString("Every command, the flags its parser takes and their defaults. `rock-solid` alone lists the commands, and\n`rock-solid <command> -h` its flags. Commands under one heading share a parser: each takes only the flags\nits own usage names, and refuses the others. A command line that does not parse, an unknown command\nincluded, exits 64 (`EX_USAGE`), a code no command gives for anything else ([Health states](health.md)).\n")
	var groups [][]*cliCommand
	sig := func(c *cliCommand) string {
		var n []string
		for _, f := range c.flags {
			n = append(n, f.Name)
		}
		return strings.Fields(c.path)[0] + ":" + strings.Join(n, ",")
	}
	for _, c := range tree {
		i := slices.IndexFunc(groups, func(g []*cliCommand) bool { return sig(g[0]) == sig(c) })
		if i < 0 {
			groups = append(groups, []*cliCommand{c})
			continue
		}
		groups[i] = append(groups[i], c)
	}
	for _, g := range groups {
		var names []string
		for _, c := range g {
			names = append(names, c.path)
		}
		fmt.Fprintf(&b, "\n## %s\n\n", strings.Join(names, ", "))
		for _, c := range g {
			fmt.Fprintf(&b, "- `rock-solid %s`: %s\n", strings.TrimSpace(c.path+" "+c.args), c.help)
		}
		b.WriteString("\n| Flag | Default | Meaning |\n| --- | --- | --- |\n")
		for _, f := range g[0].flags {
			def := f.DefValue
			if def == "" || def == "0" || def == "false" || def == "0s" || def == "[]" {
				def = ""
			} else {
				def = "`" + def + "`"
			}
			fmt.Fprintf(&b, "| `-%s` | %s | %s |\n", f.Name, def, strings.ReplaceAll(f.Usage, "|", `\|`))
		}
	}
	return b.Bytes()
}

func compareOrUpdate(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil && !*update {
		t.Fatal(err)
	}
	switch {
	case bytes.Equal(got, want):
	case *update:
		if err := os.WriteFile(path, want, 0o644); err != nil {
			t.Fatal(err)
		}
	default:
		t.Errorf("%s differs from what the code gives; go test ./cmd/rock-solid -run '%s' -update rewrites it:\n%s", path, t.Name(), firstDiff(got, want))
	}
}

func firstDiff(got, want []byte) string {
	g, w := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(g), len(w)) {
		var a, b string
		if i < len(g) {
			a = g[i]
		}
		if i < len(w) {
			b = w[i]
		}
		if a != b {
			return fmt.Sprintf("line %d\n  page: %s\n  code: %s", i+1, a, b)
		}
	}
	return ""
}

var runMark = regexp.MustCompile(`^<!-- run: ([a-z0-9-]+) -->$`)

// Every rock-solid command in docs/operator's console and shell blocks names a command and flags
// that exist, and a block marked <!-- run: <fixture> --> prints what the page shows when run against
// that fixture's saved answers.
func TestOperatorDocs(t *testing.T) {
	tree := cliTree(t)
	values := chartValues(t)
	pages, err := filepath.Glob(operatorDocs + "/*.md")
	if err != nil {
		t.Fatal(err)
	}
	more, _ := filepath.Glob(operatorDocs + "/*/*.md")
	pages = append(pages, more...)
	if len(pages) == 0 {
		t.Fatal("no pages in " + operatorDocs)
	}
	for _, p := range pages {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		compareOrUpdate(t, p, checkPage(t, tree, values, filepath.Base(p), b))
	}
}

// checkPage checks page's commands and chart values, in its blocks and in the inline code of its prose,
// and returns it with each runnable block's output as it runs now.
func checkPage(t *testing.T, tree []*cliCommand, values map[string]bool, page string, b []byte) []byte {
	lines := strings.Split(string(b), "\n")
	var out []string
	para, paraAt := "", 0
	flush := func() {
		checkProse(t, tree, values, fmt.Sprintf("%s:%d", page, paraAt), para)
		para = ""
	}
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		out = append(out, l)
		lang, ok := strings.CutPrefix(strings.TrimSpace(l), "```")
		if !ok || lang == "" {
			if strings.TrimSpace(l) == "" {
				flush()
			} else {
				if para == "" {
					paraAt = i + 1
				}
				para += " " + strings.TrimSpace(l)
			}
			continue
		}
		flush()
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "```" {
			end++
		}
		indent := l[:len(l)-len(strings.TrimLeft(l, " "))]
		var block []string
		for _, b := range lines[i+1 : min(end, len(lines))] {
			block = append(block, strings.TrimPrefix(b, indent))
		}
		fixture := ""
		if i > 0 {
			if m := runMark.FindStringSubmatch(strings.TrimSpace(lines[i-1])); m != nil {
				fixture = m[1]
			}
		}
		where := fmt.Sprintf("%s:%d", page, i+1)
		if lang == "console" {
			block = consoleBlock(t, tree, where, block, fixture)
		} else if lang == "sh" || lang == "bash" || lang == "shell" {
			for _, cmd := range joinContinued(block) {
				checkLine(t, tree, where, cmd)
			}
		} else if lang == "yaml" && len(block) > 0 && block[0] == "# rock-solid.yaml" {
			for _, k := range yamlKeys(block) {
				if !values[k] {
					t.Errorf("%s: %s is no value of the chart (charts/rock-solid/values.yaml)", where, k)
				}
			}
		}
		for _, b := range block {
			if b != "" {
				b = indent + b
			}
			out = append(out, b)
		}
		if fixture != "" && lang != "console" {
			t.Errorf("%s: a run mark on a %s block, not console", where, lang)
		}
		i = end - 1
	}
	flush()
	return []byte(strings.Join(out, "\n"))
}

var (
	inlineCommand = regexp.MustCompile("`(rock-solid[^`]*)`")
	inlineValue   = regexp.MustCompile("`([a-z][A-Za-z]*(?:\\.(?:[A-Za-z]+|\\*))+)`")
)

// checkProse checks the rock-solid commands in a paragraph's inline code, but for a synopsis such as
// `rock-solid <command> -h`, and each dotted name whose first part is a chart value's.
func checkProse(t *testing.T, tree []*cliCommand, values map[string]bool, where, para string) {
	for _, m := range inlineCommand.FindAllStringSubmatch(para, -1) {
		if w := shellWords(m[1]); len(w) > 1 && !strings.HasPrefix(w[1], "<") {
			checkLine(t, tree, where, m[1])
		}
	}
	for _, m := range inlineValue.FindAllStringSubmatch(para, -1) {
		key, ok := strings.CutSuffix(m[1], ".*")
		if !values[strings.Split(key, ".")[0]] {
			continue
		}
		if !values[key] || ok && !slices.ContainsFunc(keys(values), func(k string) bool { return strings.HasPrefix(k, key+".") }) {
			t.Errorf("%s: `%s` is no value of the chart (charts/rock-solid/values.yaml)", where, m[1])
		}
	}
}

// chartValues are the chart's values, each by its dotted path.
func chartValues(t *testing.T) map[string]bool {
	b, err := os.ReadFile("../../charts/rock-solid/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]bool{}
	for _, k := range yamlKeys(strings.Split(string(b), "\n")) {
		values[k] = true
	}
	return values
}

var yamlKey = regexp.MustCompile(`^( *)([A-Za-z][A-Za-z0-9]*):(?: |$)`)

// yamlKeys are the dotted paths of a YAML document's mapping keys, its lists' items left out.
func yamlKeys(lines []string) []string {
	type level struct {
		indent int
		key    string
	}
	var stack []level
	var paths []string
	for _, l := range lines {
		m := yamlKey.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= len(m[1]) {
			stack = stack[:len(stack)-1]
		}
		stack = append(stack, level{len(m[1]), m[2]})
		var path []string
		for _, s := range stack {
			path = append(path, s.key)
		}
		paths = append(paths, strings.Join(path, "."))
	}
	return paths
}

// The pool settings table in reference/config.md names every flag the pool command takes and no
// other, with the defaults a pool resolves to.
func TestOperatorPoolSettings(t *testing.T) {
	fs := flag.NewFlagSet("pool", flag.ContinueOnError)
	poolFlags(fs)
	var want []string
	fs.VisitAll(func(f *flag.Flag) {
		want = append(want, f.Name)
		if !strings.Contains(f.Usage, ": ") {
			t.Errorf("-%s's help %q gives no meaning (opsdocs)", f.Name, f.Usage)
		}
	})
	p, err := chunkstore.NewPool(chunkstore.PoolSpec{}, 3)
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[string]string{"replicas": strconv.Itoa(p.Replicas), "failure-domain": p.FailureDomain,
		"max-per-domain": strconv.Itoa(p.MaxPerDomain), "overcommit": strconv.FormatBool(p.Overcommit)}
	b, err := os.ReadFile(operatorDocs + "/reference/config.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(b), "## Pool settings")
	section, _, _ = strings.Cut(section, "\n## ")
	var got []string
	for _, l := range strings.Split(section, "\n") {
		cells := strings.Split(l, "|")
		if len(cells) < 5 || !strings.HasPrefix(l, "| ") {
			continue
		}
		for _, m := range regexp.MustCompile("`-([a-z-]+)`").FindAllStringSubmatch(cells[2], -1) {
			got = append(got, m[1])
			if d, ok := defaults[m[1]]; ok && strings.Trim(cells[3], "` ") != d {
				t.Errorf("config.md gives -%s's default as %q; a pool resolves it to %q", m[1], strings.TrimSpace(cells[3]), d)
			}
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("config.md's pool settings name flags %q; the pool command takes %q", got, want)
	}
}

// consoleBlock checks each $ line's commands and, with a fixture, runs each and gives its output in
// place of the page's.
func consoleBlock(t *testing.T, tree []*cliCommand, where string, block []string, fixture string) []string {
	var out []string
	for j := 0; j < len(block); j++ {
		l := block[j]
		cmd, ok := strings.CutPrefix(l, "$ ")
		if !ok {
			if fixture == "" {
				out = append(out, l)
			}
			continue
		}
		out = append(out, l)
		for strings.HasSuffix(cmd, `\`) && j+1 < len(block) {
			j++
			out = append(out, block[j])
			cmd = strings.TrimSuffix(cmd, `\`) + " " + strings.TrimSpace(block[j])
		}
		args := checkLine(t, tree, where, cmd)
		if fixture == "" {
			continue
		}
		if args == nil {
			t.Errorf("%s: %q runs no rock-solid command to run against %s", where, cmd, fixture)
			continue
		}
		var stdout bytes.Buffer
		args = append(args, "--from", filepath.Join(fixtures, fixture), "--kubectl", "none")
		if p, _, err := dispatch(args, strings.NewReader(""), &stdout, &stdout); p != nil || err != nil {
			t.Fatalf("%s: rock-solid %q started a daemon or failed to: %v", where, args, err)
		}
		out = append(out, strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")...)
	}
	return out
}

func joinContinued(block []string) []string {
	var cmds []string
	cur := ""
	for _, l := range block {
		cur += strings.TrimSpace(l)
		if strings.HasSuffix(cur, `\`) {
			cur = strings.TrimSuffix(cur, `\`) + " "
			continue
		}
		cmds = append(cmds, cur)
		cur = ""
	}
	return append(cmds, cur)
}

var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// commandWords are the words after which a word is in command position.
var commandWords = []string{"sudo", "until", "while", "if", "then", "do", "else", "&&", "||", ";", "|", "time", "exec", "!"}

// checkLine checks every rock-solid command in a shell line and returns the last one's arguments,
// nil for none.
func checkLine(t *testing.T, tree []*cliCommand, where, line string) []string {
	words := shellWords(line)
	var last []string
	for i, w := range words {
		if w == "#" || strings.HasPrefix(w, "#") {
			break
		}
		if w != "rock-solid" || i > 0 && !slices.Contains(commandWords, words[i-1]) && !assignment.MatchString(words[i-1]) {
			continue
		}
		args := words[i+1:]
		if k := slices.IndexFunc(args, func(a string) bool {
			return slices.Contains([]string{"&&", "||", ";", "|", "do", "then"}, a) || strings.HasPrefix(a, ">") || strings.HasPrefix(a, "2>") || a == "&" || strings.HasPrefix(a, "#")
		}); k >= 0 {
			args = args[:k]
		}
		if err := checkArgs(tree, args); err != nil {
			t.Errorf("%s: rock-solid %s: %v", where, strings.Join(args, " "), err)
		}
		last = slices.Clip(args)
	}
	return last
}

// checkArgs finds the command args name and checks each flag against its parser's.
func checkArgs(tree []*cliCommand, args []string) error {
	var c *cliCommand
	n := 0
	for k := min(len(args), 2); k > 0 && c == nil; k-- {
		path := strings.Join(args[:k], " ")
		if i := slices.IndexFunc(tree, func(c *cliCommand) bool { return c.path == path }); i >= 0 {
			c, n = tree[i], k
		}
	}
	if c == nil {
		return fmt.Errorf("no such command")
	}
	for j := n; j < len(args); j++ {
		a := args[j]
		if a == "--" {
			break
		}
		if len(a) < 2 || a[0] != '-' || a[1] >= '0' && a[1] <= '9' {
			continue
		}
		name, _, valued := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name == "h" || name == "help" {
			continue
		}
		f := c.flag(name)
		if f == nil {
			return fmt.Errorf("%s has no flag -%s", c.path, name)
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !valued && !(ok && b.IsBoolFlag()) {
			j++
		}
	}
	return nil
}

// shellWords splits a line as a shell would, quotes kept out of the words, variables left as written.
func shellWords(line string) []string {
	var words []string
	var cur strings.Builder
	in, quote := false, rune(0)
	for _, r := range line {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote != 0:
			cur.WriteRune(r)
		case r == '\'' || r == '"':
			quote, in = r, true
		case r == ' ' || r == '\t':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		case r == ';' && in:
			words = append(words, cur.String(), ";")
			cur.Reset()
			in = false
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if in {
		words = append(words, cur.String())
	}
	return words
}
