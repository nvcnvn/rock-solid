#!/bin/bash
# zz-trace.sh model/cfg: TLC without a limit; prints the result and each trace state's action line.
jar=${XDG_CACHE_HOME:-$HOME/.cache}/rock-solid/tla2tools-1.7.4.jar
[ -f "$jar" ] || scripts/models.sh fetch
m=${1%%/*}; c=${1#*/}
mod=$(sed -n 's/^\\\* module: *//p' models/$m/$c | head -1)
cd models/$m
java -Xmx4g -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers ${WORKERS:-4} -metadir /tmp/zztr-meta -config $c ${mod:-$m}.tla > /tmp/zztr.out 2>&1
rm -rf /tmp/zztr-meta
grep -E 'is violated|distinct states found|No error' /tmp/zztr.out | tail -3
grep -E '^[0-9]+: <|^State [0-9]+:' /tmp/zztr.out
awk '/^State 1:/{on=1} on && /plan = /{print; exit}' /tmp/zztr.out
