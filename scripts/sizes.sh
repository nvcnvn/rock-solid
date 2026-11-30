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
docs/glossary.md 84623
internal/chunkstore/store.go 2984
internal/fsclient/run_test.go 2294
internal/chunkstore/replica.go 2168
internal/disklog/groupcommit.go 2052
internal/fsclient/fsclient_test.go 1547
internal/disklog/recovery.go 1508
internal/meta/sessions_test.go 1499
internal/loop/looptest/node_metas_test.go 1393
internal/meta/ctlhost_test.go 1332
internal/chunkstore/invariants_test.go 1267
internal/chunkstore/index.go 1251
internal/raftshard/host.go 1248
internal/disklog/recovery_test.go 1248
internal/loop/looptest/round_test.go 1216
internal/raftshard/shard.go 1179
internal/meta/fs_test.go 1179
internal/chunkstore/raft_test.go 1163
tools/tracedata/main.go 1142
internal/chunkstore/refill_leaving_test.go 1066
internal/meta/grants_test.go 1053
internal/meta/members_test.go 1038
internal/chunkstore/replica_recover_test.go 1020
internal/chunkstore/replica_faults_test.go 1019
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
