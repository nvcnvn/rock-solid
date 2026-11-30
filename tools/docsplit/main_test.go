package main

import (
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	for h, want := range map[string]string{
		"Metadata layer: MetaStore":                    "metadata-layer-metastore",
		"S3 frontend (later)":                          "s3-frontend-later",
		"Appendix: io_uring registered buffers spike":  "appendix-io_uring-registered-buffers-spike",
		"Version pin: Go toolchain 1.27.4 and `lint`":  "version-pin-go-toolchain-1274-and-lint",
		"Modularity: sans-IO core, pluggable drivers":  "modularity-sans-io-core-pluggable-drivers",
		"See [the glossary](glossary.md) for terms":    "see-the-glossary-for-terms",
		"Appendix: LSM study: durability spike":        "appendix-lsm-study-durability-spike",
		"Phase 4: embedded MetaStore":                  "phase-4-embedded-metastore",
		"Workaround: `go test -p 3` in CI":             "workaround-go-test--p-3-in-ci",
		"Écrire au café":                               "écrire-au-café",
		"Alternatives considered: runtime, disks, etc": "alternatives-considered-runtime-disks-etc",
	} {
		if got := slug(h); got != want {
			t.Errorf("slug(%q) = %q, want %q", h, got, want)
		}
	}
}

func TestRelinkText(t *testing.T) {
	anchors := map[string]map[string]string{
		design.src:    {"goals": "docs/design/overview.md"},
		checklist.src: {"phase-5-default-drivers": "docs/checklist/phase-5.md"},
	}
	key := design.src + "#goals"
	leads[key] = []lead{{"key layout: the goal", "docs/design/keys.md", "keys"}, {"large values are split", "docs/design/keys.md", "keys"}, {"on shared words", "docs/design/raft.md", "raft"}}
	conts[key] = []cont{{"docs/design/keys.md", "keys", "leader leases, shared words"}, {"docs/design/raft.md", "raft", "shared words"}, {"docs/design/other.md", "other", "failover, shared words"}}
	texts["docs/design/overview.md"] = "goals, and a lead in overview"
	defer func() {
		delete(leads, key)
		delete(conts, key)
		delete(texts, "docs/design/overview.md")
		unplaced = nil
	}()
	var bad []string
	in := strings.Join([]string{
		"[Key layout](../docs/design.md#goals), [`key` layout](design.md#goals), [Key lay](design.md#goals), [Key word](design.md#goals)",
		"[Large values](design.md#goals), [Leader leases](design.md#goals), [lead](design.md#goals), [shared words](design.md#goals), [failover](design.md#goals)",
		"[g](../../docs/design.md#goals) and docs/design.md#goals and (design.md#goals)",
		"[p](../docs/build-checklist.md#phase-5-default-drivers)",
		"[d](../docs/design.md) [c](build-checklist.md) third_party/raft/design.md#goals mydesign.md#goals",
		"in docs/design.md, prose stays",
		"[x](design.md#nowhere)",
	}, "\n")
	want := strings.Join([]string{
		"[Key layout](../docs/design/keys.md#keys), [`key` layout](design/keys.md#keys), [Key lay](design/keys.md#keys), [Key word](design/overview.md#goals)",
		"[Large values](design/keys.md#keys), [Leader leases](design/keys.md#keys), [lead](design/overview.md#goals), [shared words](design/raft.md#raft), [failover](design/other.md#other)",
		"[g](../../docs/design/overview.md#goals) and docs/design/overview.md#goals and (design/overview.md#goals)",
		"[p](../docs/checklist/phase-5.md#phase-5-default-drivers)",
		"[d](../docs/design/README.md) [c](checklist/README.md) third_party/raft/design.md#goals mydesign.md#goals",
		"in docs/design.md, prose stays",
		"[x](design.md#nowhere)",
	}, "\n")
	if got := relinkText("x.md", in, anchors, func(e string) { bad = append(bad, e) }); got != want {
		t.Errorf("relinkText:\n%s\nwant\n%s", got, want)
	}
	if len(bad) != 1 || !strings.Contains(bad[0], "nowhere") {
		t.Errorf("unresolved = %q, want the one to #nowhere", bad)
	}
	if len(unplaced) != 1 || !strings.Contains(unplaced[0], "[Key word]") {
		t.Errorf("unplaced = %q, want Key word", unplaced)
	}
}

func TestSplit(t *testing.T) {
	d := doc{design.src, design.dir, []piece{
		{"", "README.md", ""},
		{"## One", "one.md", ""},
		{"**Cutting.**", "cut.md", "Cut here"},
		{"| b |", "table.md", "The table, continued"},
	}}
	lines := strings.Split(strings.Join([]string{
		"# X", "", "Intro, see [one](#one), [cutting](#sub) and [ticked](#sub).",
		"## One", "", "Text.", "### Sub", "", "```", "## not a heading", "```", "",
		"**Cutting.** More, see [sub](#sub).", "- [x] **Ticked item.** Done.", "#### Deep", "", "| k | v |", "| --- | --- |", "| a | 1 |", "| b | 2 |",
	}, "\n"), "\n")
	outs, anchors, err := split(d, lines)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, o := range outs {
		relinkOut(o, map[string]map[string]string{design.src: anchors}, new([]string))
		got[o.path] = strings.Join(o.lines, "\n")
	}
	want := map[string]string{
		"docs/design/README.md": "# X\n\nIntro, see [one](one.md#one), [cutting](cut.md#cut-here) and [ticked](cut.md#cut-here).\n\n## Map\n\nThe files in reading order, each with its sections:\n\n" +
			"- [One](one.md)\n  - [Sub](one.md#sub)\n- [Cut here](cut.md)\n  - Cutting\n  - [Deep](cut.md#deep)\n- [The table, continued](table.md)",
		"docs/design/one.md": "# One\n\nText.\n## Sub\n\n```\n## not a heading\n```",
		"docs/design/cut.md": "# Cut here\n\nContinues [Sub](one.md#sub).\n\n**Cutting.** More, see [sub](one.md#sub).\n- [x] **Ticked item.** Done.\n## Deep\n\n" +
			"| k | v |\n| --- | --- |\n| a | 1 |",
		"docs/design/table.md": "# The table, continued\n\nContinues [Deep](cut.md#deep).\n\n| k | v |\n| --- | --- |\n| b | 2 |",
	}
	for p, w := range want {
		if got[p] != w {
			t.Errorf("%s:\n%s\nwant\n%s", p, got[p], w)
		}
	}
	if anchors["sub"] != "docs/design/one.md" || anchors["deep"] != "docs/design/cut.md" || anchors["x"] != "docs/design/README.md" {
		t.Errorf("anchors = %v", anchors)
	}
	d.pieces = append(d.pieces, piece{"## Missing", "m.md", ""})
	if _, _, err := split(d, lines); err == nil {
		t.Error("split found a marker that is not there")
	}
}
