// Command docsplit splits docs/design.md into docs/design/ and docs/build-checklist.md into
// docs/checklist/, one file per topic, and rewrites every link to them in the repository to the
// file that now holds the anchor. Anchors keep their names. Its output depends on the two files
// alone, so a branch made before the split rebases by running it over each of its own commits
// (see scripts/docsplit).
//
//	docsplit    (from the repository root, over the single-file layout)
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// limit is the size above which lint refuses a Markdown file (scripts/sizes.sh); docsplit only warns.
const limit = 60 << 10

// piece starts a new file at the first line, after the previous piece's, that begins with at.
type piece struct {
	at, file string
	// title heads a file that does not open with its only top heading.
	title string
}

type doc struct {
	src, dir string
	pieces   []piece
}

var design = doc{"docs/design.md", "docs/design", []piece{
	{"", "README.md", ""},
	{"## Goals", "overview.md", "Overview"},
	{"## Data layer: ChunkStore", "chunkstore.md", ""},
	{"### Epoch changes and failure detection", "epochs.md", ""},
	{"### Wire messages", "wire-messages.md", ""},
	{"### On-disk format", "on-disk-format.md", ""},
	{"- **The LSM tree**", "lsm-tree.md", "The LSM tree"},
	{"- **Versions share blocks.**", "log-cleaning.md", "Log space and cleaning"},
	{"### Pools and redundancy", "pools.md", ""},
	{"### Volume size and capacity", "capacity.md", ""},
	{"### Freeing space", "freeing-space.md", ""},
	{"## Metadata layer: MetaStore", "metastore.md", ""},
	{"**Sharding (multi-Raft).**", "metastore-sharding.md", "MetaStore sharding and hosts"},
	{"**`ctl/` keys and commits.**", "metastore-keys.md", "MetaStore keys and transactions"},
	{"**Storage.**", "metastore-raft.md", "MetaStore storage and Raft"},
	{"## File frontend: RWX filesystem", "file-frontend.md", ""},
	{"### Cache coherence tiers", "cache-coherence.md", ""},
	{"### Sessions and fencing", "sessions.md", ""},
	{"### Kubernetes integration for RWX", "file-frontend-ops.md", "Kubernetes, restarts and costs of the file frontend"},
	{"## Block frontend", "block-and-snapshots.md", "Block frontend, snapshots and S3"},
	{"## Operating the cluster", "operating.md", ""},
	{"### The auditor", "operator-tools.md", "Operator tools"},
	{"## Modularity: sans-IO core, pluggable drivers", "modularity.md", ""},
	{"## Testing strategy", "testing.md", ""},
	{"**2. Protocol models.**", "protocol-models.md", "Protocol models"},
	{"**3. Consistency checking.**", "testing-clusters.md", "Consistency checks, real clusters and CI"},
	{"## Alternatives considered", "alternatives.md", ""},
	{"| Wire frame |", "alternatives-runtime.md", "Alternatives considered: runtime, disks and leases"},
	{"| Metadata keys and inode IDs |", "alternatives-storage.md", "Alternatives considered: keys, log and operations"},
	{"## Roadmap and open questions", "roadmap.md", ""},
	{"## Learning project", "learning-project.md", ""},
	{"## Appendix: ", "spikes.md", "Spikes and studies"},
}}

var checklist = doc{"docs/build-checklist.md", "docs/checklist", []piece{
	{"", "README.md", ""},
	{"## Phase 1: ", "phase-1.md", ""},
	{"**Simulator** (", "phase-1-simulator.md", "Phase 1: the simulator"},
	{"## Phase 2: ", "phase-2.md", ""},
	{"## Phase 3: ", "phase-3.md", ""},
	{"## Phase 4: ", "phase-4.md", ""},
	{"- [x] **Key encoding**", "phase-4-control-plane.md", "Phase 4: keys and the control plane"},
	{"## Phase 5: ", "phase-5.md", ""},
	{"## Phase 6: ", "phase-6.md", ""},
	{"**Operating the cluster**", "phase-6-operating.md", "Phase 6: operating the cluster"},
}}

// out is a file docsplit writes; its links are still relative to from, the directory of the text it came from.
type out struct {
	path, from string
	lines      []string
}

var (
	reHeading = regexp.MustCompile(`^(#{1,6}) (.*)$`)
	reLink    = regexp.MustCompile(`\]\(([^)\s]+)\)`)
	reMdLink  = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	reAnchor  = regexp.MustCompile(`(^|[^A-Za-z0-9_/-]|docs/)(design|build-checklist)\.md#([A-Za-z0-9_-]+)`)
	reBare    = regexp.MustCompile(`\]\(((?:\.\./)*(?:docs/)?)(design|build-checklist)\.md\)`)
	reID      = regexp.MustCompile(`<a id="([^"]+)"></a>`)
	reLead    = regexp.MustCompile(`^\s*(?:- (?:\[[ x]\] )?)?\*\*(.+?)\*\*`)
	reOpening = regexp.MustCompile(`^\*\*(.+?)\*\*`)
)

// lead is a bold paragraph lead in a piece cut from the middle of a section.
type lead struct{ text, file, anchor string }

// cont is a piece cut from the middle of a section, with its text as leadKey sees it.
type cont struct{ file, anchor, text string }

var (
	// leads lists, by document and section anchor, the leads of the pieces cut from that section, so a
	// link to the section whose text names one of them goes to its piece instead.
	leads = map[string][]lead{}
	// conts lists, by document and section anchor, the pieces cut from that section after its first.
	conts = map[string][]cont{}
	// texts holds each written file's text as leadKey sees it.
	texts = map[string]string{}
	// unplaced lists the links into a cut section whose text none of its pieces holds.
	unplaced []string
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "docsplit:", err)
		os.Exit(1)
	}
}

func run() error {
	if _, err := os.Stat(design.src); err != nil {
		return fmt.Errorf("%s: %v (already split?)", design.src, err)
	}
	anchors := map[string]map[string]string{}
	var outs []*out
	for _, d := range []doc{design, checklist} {
		if _, err := os.Stat(d.dir); err == nil {
			return fmt.Errorf("%s already exists", d.dir)
		}
		data, err := os.ReadFile(d.src)
		if err != nil {
			return err
		}
		o, a, err := split(d, strings.Split(strings.TrimRight(string(data), "\n"), "\n"))
		if err != nil {
			return err
		}
		anchors[d.src] = a
		outs = append(outs, o...)
	}

	var errs []string
	have := map[string]map[string]bool{}
	for _, o := range outs {
		have[o.path] = anchorSet(o.lines)
	}
	for _, o := range outs {
		relinkOut(o, anchors, &errs)
	}
	files, err := exec.Command("git", "ls-files").Output()
	if err != nil {
		return err
	}
	changed := map[string][]byte{}
	for _, f := range strings.Split(strings.TrimSpace(string(files)), "\n") {
		if f == design.src || f == checklist.src || strings.HasPrefix(f, "third_party/") || strings.HasPrefix(f, "tools/docsplit/") {
			continue
		}
		if fi, err := os.Lstat(f); err != nil || !fi.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		if bytes.IndexByte(b, 0) >= 0 {
			continue
		}
		if nb := relinkText(f, string(b), anchors, func(e string) { errs = append(errs, f+": "+e) }); nb != string(b) {
			changed[f] = []byte(nb)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("unresolved links:\n  %s", strings.Join(errs, "\n  "))
	}

	for _, o := range outs {
		if err := os.MkdirAll(path.Dir(o.path), 0o755); err != nil {
			return err
		}
		text := strings.Join(o.lines, "\n") + "\n"
		if len(text) > limit {
			fmt.Fprintf(os.Stderr, "docsplit: warning: %s is %d bytes, over the %d-byte limit\n", o.path, len(text), limit)
		}
		if err := os.WriteFile(o.path, []byte(text), 0o644); err != nil {
			return err
		}
	}
	for f, b := range changed {
		if err := os.WriteFile(f, b, 0o644); err != nil {
			return err
		}
	}
	for _, d := range []doc{design, checklist} {
		if err := os.Remove(d.src); err != nil {
			return err
		}
	}

	for _, o := range outs {
		checkLinks(o.path, o.lines, &errs)
	}
	for f, b := range changed {
		if strings.HasSuffix(f, ".md") {
			checkLinks(f, strings.Split(string(b), "\n"), &errs)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("links that do not resolve after the split:\n  %s", strings.Join(errs, "\n  "))
	}
	if len(unplaced) > 0 {
		fmt.Fprintf(os.Stderr, "docsplit: %d links into a cut section name text none of its files holds; each goes to the section's first file:\n  %s\n",
			len(unplaced), strings.Join(unplaced, "\n  "))
	}
	return nil
}

// split cuts one document into its files and maps each of its anchors to the file that holds it.
func split(d doc, lines []string) ([]*out, map[string]string, error) {
	cut := make([]int, len(d.pieces))
	p, fence := 0, false
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if !fence && p+1 < len(d.pieces) && strings.HasPrefix(l, d.pieces[p+1].at) {
			p++
			cut[p] = i
		}
	}
	if p != len(d.pieces)-1 {
		return nil, nil, fmt.Errorf("%s: no line after %q begins with %q", d.src, d.pieces[p].at, d.pieces[p+1].at)
	}

	anchors := map[string]string{}
	titles := map[string]string{}
	for _, h := range headings(lines, nil) {
		titles[h[0]] = h[1]
	}
	var outs []*out
	var spikes []string
	section := ""
	for k, pc := range d.pieces {
		end := len(lines)
		if k+1 < len(cut) {
			end = cut[k+1]
		}
		body := lines[cut[k]:end]
		file := path.Join(d.dir, pc.file)
		parent := section
		texts[file] = leadKey(strings.Join(body, "\n"))
		mid := pc.title != "" && !reHeading.MatchString(body[0])
		if mid {
			key := d.src + "#" + parent
			conts[key] = append(conts[key], cont{file, slug(pc.title), texts[file]})
			if !strings.HasPrefix(body[0], "|") {
				for _, l := range body {
					if m := reLead.FindStringSubmatch(l); m != nil && !reHeading.MatchString(l) {
						leads[key] = append(leads[key], lead{leadKey(m[1]), file, slug(pc.title)})
					}
				}
			}
		}
		for _, a := range headingAnchors(body, nil) {
			anchors[a] = file
			section = a
		}
		if pc.file == "spikes.md" && d.src == design.src {
			spikes = body
			continue
		}
		if strings.HasPrefix(body[0], "|") {
			s := cut[k]
			for s > 0 && strings.HasPrefix(lines[s-1], "|") {
				s--
			}
			body = append([]string{lines[s], lines[s+1]}, body...)
		}
		o, err := titled(file, pc, body)
		if err != nil {
			return nil, nil, err
		}
		if mid {
			o.lines = append(o.lines[:2:2], append([]string{fmt.Sprintf("Continues [%s](%s#%s).", titles[parent], path.Base(d.src), parent), ""}, o.lines[2:]...)...)
		}
		outs = append(outs, o)
	}
	old := headingAnchors(lines, nil)
	if len(old) != len(anchors) {
		return nil, nil, fmt.Errorf("%s: a heading is repeated, so its anchor would change", d.src)
	}
	if spikes != nil {
		so, extra, err := spikeTable(spikes, anchors)
		if err != nil {
			return nil, nil, err
		}
		outs = append(outs, so)
		outs = append(outs, extra...)
	}
	outs[0].lines = append(outs[0].lines, index(d, outs)...)
	for _, o := range outs {
		set := anchorSet(o.lines)
		for a, f := range anchors {
			if f == o.path && !set[a] {
				return nil, nil, fmt.Errorf("%s: anchor %s is lost in %s", d.src, a, o.path)
			}
		}
	}
	return outs, anchors, nil
}

// titled makes a piece a file with one top heading: its own, promoted, or the piece's title.
func titled(file string, pc piece, body []string) (*out, error) {
	for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
		body = body[:len(body)-1]
	}
	levels := headingLevels(body)
	shift, title := 0, []string(nil)
	if m := reHeading.FindStringSubmatch(body[0]); m != nil && pc.title == "" {
		first := len(m[1])
		for _, l := range levels[1:] {
			if l <= first {
				return nil, fmt.Errorf("%s: piece %q holds several top headings and needs a title", file, pc.at)
			}
		}
		shift = first - 1
	} else {
		if pc.title == "" {
			return nil, fmt.Errorf("%s: piece %q does not open with a heading and needs a title", file, pc.at)
		}
		lowest := 7
		for _, l := range levels {
			lowest = min(lowest, l)
		}
		if lowest < 7 {
			shift = lowest - 2
		}
		title = []string{"# " + pc.title, ""}
	}
	res := title
	fence := false
	for _, l := range body {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if !fence && shift > 0 && reHeading.MatchString(l) {
			l = l[shift:]
		}
		res = append(res, l)
	}
	return &out{file, "docs", res}, nil
}

// spikeTable turns the spike appendices into one table of what each decided. The spike or study's
// README is its record; an appendix whose record has none becomes that README.
func spikeTable(lines []string, anchors map[string]string) (*out, []*out, error) {
	o := &out{path.Join(design.dir, "spikes.md"), "docs", []string{
		"# Spikes and studies",
		"",
		"Each spike and study answered one design question. Its README holds the question, the setup and the results; this table keeps what it decided and the sections it shaped.",
		"",
		"| Spike | Shaped | What it decided |",
		"| --- | --- | --- |",
	}}
	var extra []*out
	var starts []int
	for i, l := range lines {
		if strings.HasPrefix(l, "## Appendix: ") {
			starts = append(starts, i)
		}
	}
	for k, s := range starts {
		end := len(lines)
		if k+1 < len(starts) {
			end = starts[k+1]
		}
		a := lines[s:end]
		name := strings.TrimPrefix(a[0], "## Appendix: ")
		name = strings.ToUpper(name[:1]) + name[1:]
		anchor := slug(strings.TrimPrefix(a[0], "## "))
		anchors[anchor] = o.path
		var record, shaped string
		var decided []string
		in := false
		for _, l := range a[1:] {
			if record == "" {
				for _, m := range reLink.FindAllStringSubmatch(l, -1) {
					if strings.HasPrefix(m[1], "../spikes/") || strings.HasPrefix(m[1], "../studies/") {
						record = m[1]
						break
					}
				}
			}
			switch {
			case strings.HasPrefix(l, "**What it decided**"):
				shaped = strings.TrimSpace(strings.TrimPrefix(l, "**What it decided**"))
				shaped = strings.TrimSuffix(strings.TrimPrefix(shaped, "("), ")")
				in = true
			case in && strings.HasPrefix(l, "- "):
				decided = append(decided, strings.TrimPrefix(l, "- "))
			case in && strings.TrimSpace(l) != "":
				return nil, nil, fmt.Errorf("appendix %q: unexpected line after its decisions: %.60s", name, l)
			}
		}
		if record == "" || len(decided) == 0 {
			return nil, nil, fmt.Errorf("appendix %q names no spike or study, or no decision", name)
		}
		dir := path.Clean(path.Join("docs", record))
		if !strings.HasSuffix(dir, ".md") {
			readme := path.Join(dir, "README.md")
			if _, err := os.Stat(readme); err != nil {
				body := append([]string{"# " + name}, a[1:]...)
				for len(body) > 0 && strings.TrimSpace(body[len(body)-1]) == "" {
					body = body[:len(body)-1]
				}
				extra = append(extra, &out{readme, "docs", body})
			}
			record = strings.TrimSuffix(record, "/") + "/README.md"
		}
		cell := strings.ReplaceAll(strings.Join(decided, "<br>"), "|", `\|`)
		o.lines = append(o.lines, fmt.Sprintf(`| <a id="%s"></a>[%s](%s) | %s | %s |`, anchor, name, record, strings.ReplaceAll(shaped, "|", `\|`), cell))
	}
	return o, extra, nil
}

// index lists a document's files in reading order with their sections and the bold leads that open
// paragraphs, in links relative to docs/.
func index(d doc, outs []*out) []string {
	res := []string{"", "## Map", "", "The files in reading order, each with its sections:", ""}
	for _, o := range outs[1:] {
		if !strings.HasPrefix(o.path, d.dir+"/") {
			continue
		}
		rel := strings.TrimPrefix(o.path, "docs/")
		res = append(res, fmt.Sprintf("- [%s](%s)", headingText(o.lines[0]), rel))
		seen := map[string]int{}
		fence := false
		line, sep := -1, ""
		for _, l := range o.lines {
			if strings.HasPrefix(strings.TrimSpace(l), "```") {
				fence = !fence
			}
			if fence {
				continue
			}
			if m := reOpening.FindStringSubmatch(l); m != nil {
				if line < 0 {
					res = append(res, "  - ")
					line, sep = len(res)-1, ""
				}
				res[line] += sep + strings.TrimRight(m[1], ".:")
				sep = " · "
				continue
			}
			m := reHeading.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			a := dedup(slug(m[2]), seen)
			if len(m[1]) == 2 {
				res = append(res, fmt.Sprintf("  - [%s](%s#%s)", headingText(l), rel, a))
				line, sep = len(res)-1, ": "
			}
		}
	}
	return res
}

// relinkOut points each link of a moved file at its target from the file's new place.
func relinkOut(o *out, anchors map[string]map[string]string, errs *[]string) {
	self := map[string]string{"docs/design.md": design.src, "docs/build-checklist.md": checklist.src}
	fence := false
	for i, l := range o.lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if fence {
			continue
		}
		o.lines[i] = replaceLinks(l, func(text, s string) string {
			target := s[2 : len(s)-1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				return s
			}
			p, frag, hasFrag := strings.Cut(target, "#")
			var dest string
			switch {
			case p == "":
				dest = sourceOf(o.path)
			default:
				dest = path.Clean(path.Join(o.from, p))
			}
			if src, ok := self[dest]; ok {
				if !hasFrag {
					dest = path.Join(strings.TrimSuffix(src, path.Base(src)), dirOf(src), "README.md")
				} else if f, a, ok := resolve(o.path, anchors, src, frag, text); ok {
					dest, frag = f, a
				} else {
					*errs = append(*errs, fmt.Sprintf("%s: no anchor %s in %s", o.path, frag, src))
					return s
				}
				if dest == o.path && hasFrag {
					return "](#" + frag + ")"
				}
			}
			r := relPath(path.Dir(o.path), dest)
			if strings.HasSuffix(p, "/") && !strings.HasSuffix(r, "/") {
				r += "/"
			}
			if hasFrag {
				r += "#" + frag
			}
			return "](" + r + ")"
		})
	}
}

// relinkText rewrites references to the two old files in any other file's text.
func relinkText(from, text string, anchors map[string]map[string]string, bad func(string)) string {
	var b strings.Builder
	last := 0
	for _, m := range reAnchor.FindAllStringSubmatchIndex(text, -1) {
		src := design.src
		if text[m[4]:m[5]] == "build-checklist" {
			src = checklist.src
		}
		anchor := text[m[6]:m[7]]
		f, a, ok := resolve(from, anchors, src, anchor, linkText(text, m[4]))
		if !ok {
			bad(fmt.Sprintf("no anchor %s in %s", anchor, src))
			continue
		}
		b.WriteString(text[last:m[4]])
		b.WriteString(strings.TrimPrefix(f, "docs/") + "#" + a)
		last = m[1]
	}
	text = b.String() + text[last:]
	return reBare.ReplaceAllStringFunc(text, func(s string) string {
		m := reBare.FindStringSubmatch(s)
		return "](" + m[1] + dirOf(m[2]+".md") + "/README.md)"
	})
}

// resolve finds the file holding an anchor of an old document, or, for a section cut into several
// files, the piece whose lead begins with the link's text, else the one piece with a lead that
// mentions it, else the one piece other than the linking file that mentions it. A link from file
// that no piece places stays on the anchor and is listed in unplaced.
func resolve(from string, anchors map[string]map[string]string, src, anchor, text string) (string, string, bool) {
	f, ok := anchors[src][anchor]
	if !ok {
		return "", "", false
	}
	key := src + "#" + anchor
	t := leadKey(text)
	if len(t) < 4 || len(conts[key]) == 0 {
		return f, anchor, true
	}
	for _, l := range leads[key] {
		if rest, ok := strings.CutPrefix(l.text, t); ok && !startsWord(rest) {
			return l.file, l.anchor, true
		}
	}
	if mentions(texts[f], t) {
		return f, anchor, true
	}
	var inLead, in []cont
	for _, l := range leads[key] {
		if mentions(l.text, t) && (len(inLead) == 0 || inLead[len(inLead)-1].file != l.file) {
			inLead = append(inLead, cont{l.file, l.anchor, ""})
		}
	}
	for _, c := range conts[key] {
		if c.file != from && mentions(c.text, t) {
			in = append(in, c)
		}
	}
	switch {
	case len(inLead) == 1:
		return inLead[0].file, inLead[0].anchor, true
	case len(in) == 1:
		return in[0].file, in[0].anchor, true
	}
	unplaced = append(unplaced, fmt.Sprintf("%s: [%s](%s#%s), in %d of its pieces", from, text, strings.TrimPrefix(f, "docs/"), anchor, len(in)))
	return f, anchor, true
}

// mentions reports whether s holds t at the start of a word ("halt" in "halts", not in "asphalt").
func mentions(s, t string) bool {
	for i := 0; ; {
		j := strings.Index(s[i:], t)
		if j < 0 {
			return false
		}
		j += i
		if j == 0 || !isWord(s[j-1]) {
			return true
		}
		i = j + 1
	}
}

func startsWord(s string) bool { return s != "" && isWord(s[0]) }

func isWord(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

func leadKey(s string) string {
	s = strings.ToLower(strings.NewReplacer("`", "", "*", "").Replace(s))
	return strings.TrimRight(strings.TrimSpace(s), ".:")
}

// replaceLinks replaces each "](target)" of a line by f(link text, match).
func replaceLinks(l string, f func(text, s string) string) string {
	var b strings.Builder
	last := 0
	for _, m := range reLink.FindAllStringIndex(l, -1) {
		b.WriteString(l[last:m[0]])
		b.WriteString(f(linkText(l, m[0]+2), l[m[0]:m[1]]))
		last = m[1]
	}
	return b.String() + l[last:]
}

// linkText is the text of the Markdown link whose target starts at i, or "" when none does.
func linkText(s string, i int) string {
	j := i
	for j > 0 && strings.IndexByte(" \t\n()[]", s[j-1]) < 0 {
		j--
	}
	if j < 2 || s[j-2:j] != "](" {
		return ""
	}
	k := strings.LastIndexByte(s[:j-2], '[')
	if k < 0 || strings.IndexByte(s[k:j-2], '\n') >= 0 {
		return ""
	}
	return s[k+1 : j-2]
}

// checkLinks reports each relative link of a Markdown file whose file or anchor is missing.
func checkLinks(file string, lines []string, errs *[]string) {
	fence := false
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if fence {
			continue
		}
		for _, m := range reLink.FindAllStringSubmatch(l, -1) {
			target := m[1]
			if strings.Contains(target, "://") || strings.HasPrefix(target, "mailto:") {
				continue
			}
			p, frag, _ := strings.Cut(target, "#")
			if !strings.HasPrefix(file, "docs/design/") && !strings.HasPrefix(file, "docs/checklist/") &&
				!strings.Contains(p, "docs/design/") && !strings.Contains(p, "docs/checklist/") &&
				!strings.HasPrefix(p, "design/") && !strings.HasPrefix(p, "checklist/") {
				continue
			}
			dest := file
			if p != "" {
				dest = path.Clean(path.Join(path.Dir(file), p))
			}
			fi, err := os.Stat(dest)
			if err != nil {
				*errs = append(*errs, fmt.Sprintf("%s: %s: no such file", file, target))
				continue
			}
			if frag == "" || fi.IsDir() || !strings.HasSuffix(dest, ".md") {
				continue
			}
			b, err := os.ReadFile(dest)
			if err != nil || !anchorSet(strings.Split(string(b), "\n"))[frag] {
				*errs = append(*errs, fmt.Sprintf("%s: %s: no such anchor", file, target))
			}
		}
	}
}

func sourceOf(p string) string {
	if strings.HasPrefix(p, checklist.dir+"/") {
		return "docs/build-checklist.md"
	}
	return "docs/design.md"
}

// dirOf names the directory an old file's pieces go to: design.md to design, build-checklist.md to checklist.
func dirOf(file string) string {
	if strings.HasSuffix(file, "build-checklist.md") {
		return "checklist"
	}
	return "design"
}

func relPath(from, to string) string {
	r, err := filepath.Rel(from, to)
	if err != nil {
		panic(err)
	}
	return filepath.ToSlash(r)
}

func headingLevels(lines []string) []int {
	var res []int
	fence := false
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if m := reHeading.FindStringSubmatch(l); m != nil && !fence {
			res = append(res, len(m[1]))
		}
	}
	return res
}

// headingAnchors lists the anchors GitHub gives the headings of lines, counting repeats in seen.
func headingAnchors(lines []string, seen map[string]int) []string {
	var res []string
	for _, h := range headings(lines, seen) {
		res = append(res, h[0])
	}
	return res
}

// headings lists the anchor and the text of each heading of lines, counting repeats in seen.
func headings(lines []string, seen map[string]int) [][2]string {
	if seen == nil {
		seen = map[string]int{}
	}
	var res [][2]string
	fence := false
	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			fence = !fence
		}
		if m := reHeading.FindStringSubmatch(l); m != nil && !fence {
			res = append(res, [2]string{dedup(slug(m[2]), seen), m[2]})
		}
	}
	return res
}

func anchorSet(lines []string) map[string]bool {
	set := map[string]bool{}
	for _, a := range headingAnchors(lines, nil) {
		set[a] = true
	}
	for _, l := range lines {
		for _, m := range reID.FindAllStringSubmatch(l, -1) {
			set[m[1]] = true
		}
	}
	return set
}

func dedup(a string, seen map[string]int) string {
	n := seen[a]
	seen[a]++
	if n > 0 {
		return fmt.Sprintf("%s-%d", a, n)
	}
	return a
}

func headingText(l string) string {
	m := reHeading.FindStringSubmatch(l)
	if m == nil {
		return l
	}
	return m[2]
}

// slug is GitHub's anchor for a heading: its text in lower case, spaces as hyphens, and
// everything but letters, digits, marks, hyphens and underscores dropped.
func slug(h string) string {
	h = reMdLink.ReplaceAllString(h, "$1")
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		switch {
		case r == ' ':
			b.WriteByte('-')
		case r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.M, r):
			b.WriteRune(r)
		}
	}
	return b.String()
}
