#!/bin/bash
# Prints the hosted sweep's share for recent changes at HEAD (scripts/sweep-next.sh): "<scale> <test>..." for the
# seeded tests of the packages whose own files (a file in the directory or under its testdata) changed in the last
# FOLLOW_HOURS (default 24) hours of HEAD's history, newest change first, each package that still fits in a third of
# the list's seconds (scripts/seed-times.tsv, 600 for a test unlisted, 1 for one listed at 0), and scale, the list's
# seconds over theirs, rounded, so that half a run's parts running them scale times over take as long as the other
# half running the list once. Nothing when no package fits.
set -euo pipefail
cd "$(dirname "$0")/.."
awk 'FILENAME == ARGV[1] { s[$1 " " $2] = $3; next }
	FILENAME == ARGV[2] { if (NF == 3) { t = ($1 " " $2) in s ? s[$1 " " $2] : 600; t = t > 0 ? t : 1; ps[$1] += t; tests[$1] = tests[$1] " " $2; w += t } next }
	{ d = $0; if (!sub("/testdata/.*", "", d)) sub("/[^/]*$", "", d) }
	(d in ps) && !(d in seen) { seen[d] = 1; if (c + ps[d] <= w / 3) { c += ps[d]; out = out tests[d] } }
	END { if (c) print int(w / c + 0.5) out }' \
	scripts/seed-times.tsv <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) \
	<(git log --since="${FOLLOW_HOURS:-24} hours ago" --format= --name-only HEAD)
