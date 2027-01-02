#!/bin/bash
# testsum.sh <log>|<run id>...: counts what a go test / seeds.sh / models.sh log actually ran, so a green run that ran nothing shows.
# Prints packages ok/failed/without tests, tests passed/failed/skipped (with -v), the skipped names, filters that matched
# nothing, seeds run, TLC results; WARN lines for what looks wrong, such as a package boxrun's go test named (./path) with
# no ok, FAIL or ? line, as when the connection to the runner was lost, boxrun's own WARN lines, and a run that
# was cancelled, lost or out of memory, or ended at GitHub as anything but a success. Exit 1 if a
# WARN printed or something failed. Between the two, what failed (testfail.py): each test with the first lines it said, its panic's place in our code and its replay.
# A number is a run at GitHub that ended: its log is fetched once, into runs/hosted/<id>-<attempt>.log of the state folder, which it
# names, one job after another.
case ${1:-} in '' | -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
here=$(cd "$(dirname "$0")" && pwd)
logs=() ended=
for arg in "$@"; do
	[[ $arg =~ ^[0-9]+$ && ! -e $arg ]] || { logs+=("$arg"); continue; }
	. "$here/ghrun.sh"
	run=$(ghrun_ask run view "$arg" -R "$dev_repo" --json status,conclusion,attempt,displayTitle -q '[.status, .attempt, .conclusion, .displayTitle] | @tsv') || exit 2
	read -r status attempt conclusion _ <<<"$run"
	[ "$status" = completed ] || { echo "testsum: run $arg has not ended: scripts/dev/after.sh $arg waits for it" >&2; exit 2; }
	f=$dev_state/runs/hosted/$arg-$attempt.log
	if [ ! -s "$f" ]; then
		mkdir -p "${f%/*}"
		find "${f%/*}" -type f -mtime +14 -delete
		ghrun_ask run view "$arg" -R "$dev_repo" --log >"$f.$$" || { rm -f "$f.$$"; exit 2; }
		perl -ne 's/^([^\t]*)\t[^\t]*\t(\xEF\xBB\xBF)?[\dT:.-]*Z ?// and $1 ne $job and print "== job ", $job = $1, "\n"; print' "$f.$$" >"$f.new$$"
		rm "$f.$$"; mv "$f.new$$" "$f"
	fi
	echo "log of run $arg: $f"
	logs+=("$f")
	[ "$conclusion" = success ] || ended+="WARN: run $arg ended as $conclusion"$'\n'
done
fails=$(python3 "$here/testfail.py" "${logs[@]}")
fails=$fails ended=$ended awk '
/^boxrun: (.* )?(go test|scripts\/gate-test[.]sh) / { for (i = 2; i <= NF; i++) if ($i ~ /^\.\// && $i !~ /\.\.\./) { p = substr($i, 2); sub(/\/$/, "", p); if (p == "/third_party/raft") p = "/raft/v3"; named[p] = $i } }
# A run boxrun places again has its result from there on.
/^boxrun: OOM at |^(boxrun|tryrun): .*(result is unknown|its result unknown)|^##\[error\]The operation was canceled/ { if (!(FILENAME in cuts)) cuts[FILENAME] = $0 }
/^boxrun: .*placing (the run|it) again/ { delete cuts[FILENAME] }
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
	if (ENVIRON["fails"] != "") print ENVIRON["fails"]
	w = ENVIRON["fails"] != ""
	if (ENVIRON["ended"] != "") { printf "%s", ENVIRON["ended"]; w = 1 }
	for (f in cuts) { print "WARN: no full result: " cuts[f]; w = 1 }
	if (none) { printf "WARN: %d package(s) ran no tests (a -run filter matched nothing?):%s\n", none, nonepkg; w = 1 }
	if (bwarn != "") { printf "%s", bwarn; w = 1 }
	for (p in named) if (!index(seen, p " ")) missing = missing " " named[p]
	if (missing != "") { printf "WARN: package(s) named with no result (the run was cut off?):%s\n", missing; w = 1 }
	if (ok + failpkg + tlcok + tlcfail == 0) { print "WARN: no package result and no TLC result in the log"; w = 1 }
	if (skip) { print "WARN: tests skipped: check each skip is expected on this machine"; w = 1 }
	exit w
}' "${logs[@]}"
