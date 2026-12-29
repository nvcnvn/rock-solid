#!/bin/bash
# cfg-constants.sh [models directory]: refuses a TLC configuration that leaves a constant of its module unset, one declared
# by a module it extends counted: TLC stops there before it checks anything, and only a run of that configuration says so.
# So a constant added to a module names here every configuration it breaks, those of the modules that extend it too.
# A configuration's module is the one its "\* module:" line names, else its directory's. It reads text alone, in a second.
set -euo pipefail
[ $# -le 1 ] || { sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit 2; }
cd "${1:-$(dirname "$0")/../models}"
shopt -s nullglob
specs=(*/*.tla) cfgs=(*/*.cfg)
[ ${#specs[@]} -gt 0 ] && [ ${#cfgs[@]} -gt 0 ] || { echo "cfg-constants: no specs or no configurations under $PWD" >&2; exit 1; }
awk '
# finish takes the file read last: its text without comments, a space around each comma, = and <-.
function finish(   n, t, i, on) {
	if (file == "") return
	while (match(text, /\(\*([^*]|\*+[^*)])*\*+\)/)) text = substr(text, 1, RSTART - 1) " " substr(text, RSTART + RLENGTH)
	if (cfg) {
		gsub(/<-/, " = ", text); gsub(/=/, " = ", text)
		n = split(text, t, /[ \t\n]+/)
		for (i = 2; i <= n; i++) if (t[i] == "=") set[file, t[i - 1]]
		return
	}
	modules[file]
	gsub(/\([ \t_,]*\)/, "", text); gsub(/,/, " , ", text)
	n = split(text, t, /[ \t\n]+/)
	# A list goes on for as long as a comma follows its last name.
	for (i = 1; i <= n; i++) {
		if (t[i] ~ /^(CONSTANTS?|EXTENDS)$/) { on = t[i]; i++ } else if (on != "" && t[i] == ",") i++; else { on = ""; continue }
		if (on == "EXTENDS") extends[file] = extends[file] " " t[i]; else declares[file] = declares[file] " " t[i]
	}
}
FNR == 1 { finish(); file = FILENAME; cfg = file ~ /\.cfg$/; text = ""; if (cfg) { cfgs[++ncfg] = file; dir = file; sub(/\/.*/, "", dir); of[file] = dir } }
cfg && /^\\\* module:/ && !(file in named) { named[file]; m = $0; sub(/^\\\* module:[ \t]*/, "", m); sub(/[ \t]+$/, "", m); of[file] = m }
{ sub(/\\\*.*/, ""); text = text $0 "\n" }
END {
	finish()
	for (c = 1; c <= ncfg; c++) {
		f = cfgs[c]; dir = f; sub(/\/.*/, "/", dir)
		split("", done); todo = of[f]; missing = ""
		if (!((dir todo ".tla") in modules)) { print "cfg-constants: models/" f ": no module " todo; bad = 1; continue }
		while (todo != "") {
			k = split(todo, q, " "); todo = ""
			for (i = 1; i <= k; i++) {
				if (q[i] in done) continue
				done[q[i]]; m = dir q[i] ".tla"
				todo = todo " " extends[m]
				d = split(declares[m], names, " ")
				for (j = 1; j <= d; j++) if (!((f, names[j]) in set)) missing = missing " " names[j] " (" q[i] ".tla)"
			}
		}
		if (missing != "") { print "cfg-constants: models/" f " leaves unset:" missing; bad = 1 }
	}
	exit bad
}' "${specs[@]}" "${cfgs[@]}" >&2
