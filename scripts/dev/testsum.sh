#!/bin/bash
# testsum.sh <log>...: counts what a go test / seeds.sh / models.sh log actually ran, so a green run that ran nothing shows.
# Prints packages ok/failed/without tests, tests passed/failed/skipped (with -v), the skipped names, filters that matched
# nothing, seeds run, TLC results; WARN lines for what looks wrong, such as a package boxrun's go test named (./path) with
# no ok, FAIL or ? line, as when the connection to the runner was lost, and boxrun's own WARN lines. Exit 1 if a
# WARN printed.
awk '
/^boxrun: (.* )?(go test|scripts\/gate-test[.]sh) / { for (i = 2; i <= NF; i++) if ($i ~ /^\.\// && $i !~ /\.\.\./) { p = substr($i, 2); sub(/\/$/, "", p); if (p == "/third_party/raft") p = "/raft/v3"; named[p] = $i } }
/^boxrun: WARN: / { bwarn = bwarn "WARN: " substr($0, 15) "\n" }
/^(ok|FAIL|\?)[ \t]+[a-z]/ { seen = seen " " $2 " " }
/^ok[ \t]/ { ok++; if (/\[no tests to run\]/) { none++; nonepkg = nonepkg " " $2 } }
/^FAIL[ \t]+[a-z]/ { failpkg++ }
/^\?[ \t]/ && /\[no test files\]/ { nofiles++ }
/^[ \t]*--- PASS/ { pass++ }
/^[ \t]*--- FAIL/ { fail++ }
/^[ \t]*--- SKIP/ { skip++; if (skips < 8) { skips++; skipnames = skipnames " " $3 } }
/testing: warning: no tests to run/ { none++ }
/[Ss]eeds? [0-9]+(\.\.|-)[0-9]+/ { seedlines++ }
/Model checking completed. No error has been found/ { tlcok++ }
/Error: (Invariant|Temporal properties|The behavior)/ { tlcfail++ }
/[0-9,]+ distinct states found/ { states++ }
END {
	printf "packages: %d ok, %d failed, %d no test files\n", ok, failpkg, nofiles
	if (pass + fail + skip) printf "tests (-v): %d passed, %d failed, %d skipped%s\n", pass, fail, skip, (skips ? " —" skipnames : "")
	if (seedlines) printf "seed lines: %d\n", seedlines
	if (tlcok + tlcfail + states) printf "TLC: %d completed clean, %d violations, %d state counts\n", tlcok, tlcfail, states
	w = 0
	if (none) { printf "WARN: %d package(s) ran no tests (a -run filter matched nothing?):%s\n", none, nonepkg; w = 1 }
	if (bwarn != "") { printf "%s", bwarn; w = 1 }
	for (p in named) if (!index(seen, p " ")) missing = missing " " named[p]
	if (missing != "") { printf "WARN: package(s) named with no result (the run was cut off?):%s\n", missing; w = 1 }
	if (ok + failpkg + tlcok + tlcfail == 0) { print "WARN: no package result and no TLC result in the log"; w = 1 }
	if (skip) { print "WARN: tests skipped: check each skip is expected on this machine"; w = 1 }
	exit w
}' "$@"
