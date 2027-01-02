#!/bin/bash
# fn.sh [-l|-c] NAME... [PATH...]: the Go functions, methods, types, constants and variables of these names, each whole with its doc comment and its
# file:line, from the worktree as it is. -l prints only the places, -c instead every line that uses the name, with the function it is in.
#   scripts/dev/fn.sh heldAbove Store.Step        scripts/dev/fn.sh -c leftOff internal/chunkstore
# A method is NAME or TYPE.NAME; an argument with a / or that ends in .go keeps to that folder or file. Past 8 places of a name only the places are printed.
set -uo pipefail
mode=body
case ${1:-} in '' | -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; -l) mode=places; shift ;; -c) mode=uses; shift ;; esac
names=() paths=()
for a in "$@"; do
	case $a in */* | *.go) paths+=("${a%/}") ;; *) names+=("$a") ;; esac
done
[ ${#names[@]} -gt 0 ] || { echo "fn: no name" >&2; exit 2; }
[ ${#paths[@]} -gt 0 ] || { cd "$(git rev-parse --show-toplevel)" || exit 2; paths=(. ':!spikes' ':!studies'); }
rc=0
for name in "${names[@]}"; do
	files=()
	while IFS= read -r f; do case $f in *.go) files+=("$f") ;; esac; done < <(git grep -lw --untracked -F -e "${name##*.}" -- "${paths[@]}")
	out=
	[ ${#files[@]} = 0 ] || out=$(awk -v name="${name##*.}" -v type="$([[ $name != *.* ]] || echo "${name%.*}")" -v mode="$mode" '
	# after s: whether a raw string is open at the end of line s; a backtick within a string, a rune or a comment opens none.
	function after(s, open,   i, c, q) {
		if (!index(s, "`")) return open
		for (i = 1; i <= length(s); i++) {
			c = substr(s, i, 1)
			if (open) { if (c == "`") open = 0 }
			else if (q != "") { if (c == "\\") i++; else if (c == q) q = "" }
			else if (c == "`") open = 1
			else if (c == "\"" || c == "\047") q = c
			else if (c == "/" && substr(s, i + 1, 1) == "/") break
		}
		return open
	}
	function emit(whole) { n++; place[n] = FILENAME ":" at ": " head; text[n] = whole }
	FNR == 1 { doc = ""; fn = ""; raw = group = on = 0 }
	{ quoted = raw; raw = after($0, raw) }
	# A file is gofmt-ed: what stands at the left edge ends with a } there, unless it is in a raw string.
	on { body = body "\n" $0; if (!quoted && /^[})]/ && !/^\).*{$/) { on = 0; emit(body) } ; next_doc = 1 }
	!quoted && /^func / {
		fn = $0; sub(/^func (\([^)]*\) )?/, "", fn); sub(/[^A-Za-z0-9_].*/, "", fn)
		recv = ""; if (/^func \(/) { recv = $0; sub(/^func \(/, "", recv); sub(/\).*/, "", recv); sub(/^.* /, "", recv); gsub(/^\*|\[.*/, "", recv) }
		def = fn == name && (type == "" || recv == type)
		full = (recv == "" ? "" : recv ".") fn
	}
	!quoted && /^(type|var|const) / { group = $2 == "("; def = $2 ~ ("^" name "([^A-Za-z0-9_]|$)") && type == ""; full = "" }
	!quoted && /^\)/ { group = 0 }
	!quoted && group && type == "" && $0 ~ ("^\t" name "([^A-Za-z0-9_]|$)") { head = $0; sub(/^\t/, "", head); at = FNR; if (mode != "uses") { if (/[{(]$/) { inner = 1; body = doc $0 } else emit(doc $0) } defined = FNR }
	inner && FNR != at { body = body "\n" $0; if (/^\t[})]/) { inner = 0; emit(body) } }
	!quoted && /^(func|type|var|const) / && def {
		at = FNR; head = $0; defined = FNR
		if (/[{(]$/ || raw) { on = 1; body = doc $0 } else emit(doc $0)
		def = 0
	}
	mode == "uses" && FNR != defined && !/^[ \t]*\/\// && $0 ~ ("(^|[^A-Za-z0-9_])" name "([^A-Za-z0-9_]|$)") { l = $0; sub(/^[ \t]+/, "", l); print FILENAME ":" FNR ": " (full == "" ? "" : "in " full ": ") substr(l, 1, 200) }
	/^}/ && !quoted { full = "" }
	/^\t?\/\// && !quoted { doc = doc $0 "\n"; next }
	{ doc = "" }
	END { for (i = 1; i <= n && mode != "uses"; i++) if (mode == "places" || n > 8) print place[i]; else printf "%s\n%s\n\n", place[i], text[i]
		if (n > 8 && mode == "body") print "fn: " n " places: name a TYPE." name " or a folder" }' "${files[@]}")
	if [ -n "$out" ]; then printf '%s\n' "$out"; else echo "fn: nothing named $name$([ $mode != uses ] || echo " is used")" >&2; rc=1; fi
done
exit $rc
