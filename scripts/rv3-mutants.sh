#!/bin/bash
# Review only: each mutant of the reviewed changes against the branch's committed tests.
set -uo pipefail
cd "$(dirname "$0")/.."
git checkout -q eecfe3ad4 -- internal/chunkstore && rm -f internal/chunkstore/review3_*
T='Relog|Held|Undecided|Room|Full|PeeringHears|OnlyFreesRoom|Copy|Refused|Deleted'
run() { # name file old new
	cp "$2" /tmp/orig.go
	python3 - "$2" "$3" "$4" <<'P' || { echo "MUTANT $1: does not apply"; return; }
import sys
p,a,b=sys.argv[1:]; s=open(p).read()
if s.count(a)!=1: sys.exit(1)
open(p,'w').write(s.replace(a,b))
P
	if go test -p 1 -parallel 3 -count=1 -timeout 12m -run "$T" ./internal/chunkstore >/tmp/m.log 2>&1; then echo "MUTANT $1: SURVIVED"; else
		echo "MUTANT $1: killed by $(grep -E '^--- FAIL|^panic:|build failed|does not settle|did not settle' /tmp/m.log | cut -c1-90 | sort -u | head -6 | paste -sd';' -)"; fi
	cp /tmp/orig.go "$2"
}
C=internal/chunkstore
echo "tests: $(go test -list "$T" ./internal/chunkstore | grep -c ^Test)"
run baseline $C/relog.go 'const relogIOBit = 1 << 61' 'const relogIOBit = 1 << 61 // same'
run age-segment $C/relog.go 'core.BlockSize/4))' 'core.BlockSize))'
run age-half $C/relog.go 'core.BlockSize/4))' 'core.BlockSize/2))'
run age-eighth $C/relog.go 'core.BlockSize/4))' 'core.BlockSize/8))'
run age-none $C/relog.go 'max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize/4)' 'held'
run age-ignores-held $C/relog.go 'max(held, uint64(s.sb.SegmentBlocks)*core.BlockSize/4)' 'uint64(s.sb.SegmentBlocks)*core.BlockSize/4'
run no-wait $C/live.go 's.cl.relog.lsn != 0 && !s.cl.relog.sent' 'false'
run wait-when-sent $C/live.go 's.cl.relog.lsn != 0 && !s.cl.relog.sent' 's.cl.relog.lsn != 0'
run wait-only-when-sent $C/live.go 's.cl.relog.lsn != 0 && !s.cl.relog.sent' 's.cl.relog.lsn != 0 && s.cl.relog.sent'
run lsn-kept-after-failure $C/relog.go 'rl.slot, rl.lsn, rl.sent = 0, 0, false' 'rl.slot, rl.sent = 0, false'
run walk-unbounded $C/store_peer.go ' || n == emptyWalk' ''
run walk-15 $C/store_peer.go 'const emptyWalk = 16' 'const emptyWalk = 15'
run walk-off-by-one $C/store_peer.go 'n == emptyWalk' 'n == emptyWalk+1'
run refused-none-counts $C/recover.go 'if n == 0 {
		return
	}
	c, at' 'c, at'
