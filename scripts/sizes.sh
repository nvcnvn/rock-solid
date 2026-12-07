#!/bin/bash
# Holds every tracked file to what a reader takes in whole: Markdown to 60 KiB, Go to 1,000 lines,
# tests included. third_party/, spikes/, studies/ and generated Go are exempt. A file over its
# limit when the rule came in is listed below with its size then: it may not grow, and once it is
# under the limit its line goes. Add no line: split the file instead (docs/tech-debts.md, "Files
# over the size limit").
set -euo pipefail
cd "$(dirname "$0")/.."

md_limit=61440
go_limit=1000
# path, then bytes for Markdown or lines for Go
allowed='
docs/glossary.md 84402
internal/chunkstore/store.go 2729
internal/chunkstore/replica.go 2021
internal/disklog/groupcommit.go 2026
internal/disklog/recovery.go 1508
internal/meta/sessions_test.go 1458
internal/loop/looptest/node_metas_test.go 1301
internal/meta/ctlhost_test.go 1311
internal/chunkstore/index.go 1247
internal/raftshard/host.go 1247
internal/loop/looptest/round_test.go 1149
internal/raftshard/shard.go 1046
internal/meta/members_test.go 1038
'

list() {
	git ls-files -z "$@" ':!:third_party/**' ':!:spikes/**' ':!:studies/**'
}

# path, size, unit and limit of each tracked file the rule covers, tab-separated
problems=$({
	list '*.md' | while IFS= read -r -d '' f; do
		[ -f "$f" ] || continue
		printf '%s\t%s\tbytes\t%s\n' "$f" "$(wc -c <"$f" | tr -d ' ')" $md_limit
	done
	list '*.go' | while IFS= read -r -d '' f; do
		[ -f "$f" ] || continue
		! grep -q -m 1 -E '^// Code generated .* DO NOT EDIT\.$' "$f" || continue
		printf '%s\t%s\tlines\t%s\n' "$f" "$(wc -l <"$f" | tr -d ' ')" $go_limit
	done
} | ALLOWED=$allowed awk -F '\t' '
BEGIN {
	n = split(ENVIRON["ALLOWED"], row, "\n")
	for (i = 1; i <= n; i++)
		if (split(row[i], p, " ") == 2) max[p[1]] = p[2]
}
{
	f = $1; size = $2; unit = $3; limit = $4; seen[f] = 1
	if (!(f in max)) {
		if (size > limit) print f " is " size " " unit ", over the limit of " limit ": split it"
	} else if (size <= limit) {
		print f " is within its limit now: remove its line from the allowlist in scripts/sizes.sh"
	} else if (size > max[f]) {
		print f " grew to " size " " unit ", past the " max[f] " it was allowed: split it, or cut what was added"
	} else if (size < max[f]) {
		print f " shrank to " size " " unit ": lower its line in the allowlist in scripts/sizes.sh to " size
	}
}
END {
	for (f in max)
		if (!(f in seen)) print f " is gone: remove its line from the allowlist in scripts/sizes.sh"
}')
if [ -n "$problems" ]; then
	echo "$problems" | sed 's/^/sizes: /' >&2
	exit 1
fi
