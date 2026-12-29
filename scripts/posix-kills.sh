#!/bin/bash
# posix-kills.sh: the suites fsstress-kills and pgbench-kills of scripts/posix.sh, which sources it; run them there.
# Each uses volume 1 on two mounts of two client nodes whose descriptors a holder keeps. A daemon is killed with
# kill -9 every few seconds and its successor must adopt the mount, which must then answer a create, an fsync and
# a read within 90 s. A `short` kill's successor starts within a second, a `lapse` kill's after 25 s, past the
# session's lease of 20 s, where calls may fail with EIO. A short kill loses no answered write, as the successor takes over
# its predecessor's buffers (docs/design/kept-buffers.md): one that does fails its phase. A lapse kill loses them. A round runs both, KILLS_SECONDS (60) of each, and
# KILLS_ROUNDS (1) rounds make a run; with 0 only the late-* cases run, in a minute, or six of pgbench-kills', whose losses each take a lapse. A phase none of whose kills met a
# call in flight, by the count of requests the kernel resent to the successors, or with too few kills, proves nothing
# and fails; one that is there for lost writes, with kills_lost set, fails instead when no kill lost one, and one that
# is there for kept ones, with kills_kept set, when no kill left any.
# KILLS_STRACE=1 keeps, with a failed round of pgbench-kills, the time of each write and fsync of the server's
# processes; a page's first 8 bytes are its LSN. What a page that posix-kills-stale.py proves to be a fault of PostgreSQL's
# explains fails no round and is counted, everything else does. KILLS_KEEP=1 keeps the logs of the rounds that pass too.

LAPSE=25

# kills_mounts mounts volume 1 at $work/kills-a and $work/kills-b, once a run.
kills_mounts() {
	local m
	[ ! -e "$work/kills-a" ] || return 0
	start holder "$rs" holder -socket "$work/holder.sock" >"$work/holder.log" 2>&1 &
	until [ -S "$work/holder.sock" ]; do sleep 0.2; done
	for m in a b; do
		mkdir "$work/kills-$m"
		smount 1 "$work/kills-$m" "$work/holder.sock"
	done
}

# running tells whether one of the processes $@ is there and no zombie; kill -0 may be refused for one that sudo runs.
running() {
	local p
	for p; do ! grep -qs '^State:[[:space:]]*[^ZX]' "/proc/$p/status" || return 0; done
	return 1
}
daemon_log() { echo "$work/node-$(cut -d' ' -f1 "$work/served/$(tr / _ <<<"$1")").log"; }
adoptions() { grep -c ' adopted at ' "$(daemon_log "$1")" || true; }

# kill_daemon kills the daemon that serves mount $1, one that is already gone failing the phase.
kill_daemon() {
	date -u '+%F %T.%3N UTC the daemon is killed' >>"$work/kills.log"
	sudo kill -KILL "$(cat "$work/pids/$(tr / _ <<<"$1")")" 2>/dev/null || { echo "the daemon of $1 was gone before its kill" >>"$work/kills.bad"; return 1; }
}

# next_daemon starts the successor of mount $1's killed daemon and waits until it adopted the mount and that answers. After
# a `lapse`, as $2 says, what the successor says it takes over is lost: it drops that once it learns that the session ended.
next_daemon() {
	local before p i met
	before=$(adoptions "$1")
	sudo bash -c '. "$1/env"; serve_mount "$2"' _ "$work" "$(tr / _ <<<"$1")"
	sudo sh -c 'echo alive >"$1" && sync -d "$1" && grep -q alive "$1" && rm "$1"' _ "$1/probe-${1##*/}" >>"$work/kills.probe" 2>&1 &
	p=$!
	for ((i = 0; i < 900; i++)); do running $p || break; sleep 0.1; done
	[ "$(adoptions "$1")" -gt "$before" ] || { echo "no successor adopted $1" >>"$work/kills.bad"; return 1; }
	! running $p || { echo "$1 answers no call 90 s after its adoption" >>"$work/kills.bad"; return 1; }
	wait $p || { echo "$1 failed a create, fsync or read after its adoption: $(tail -1 "$work/kills.probe")" >>"$work/kills.bad"; return 1; }
	met=$(grep ' adopted at ' "$(daemon_log "$1")" | tail -1 | sed -n 's/.*, resent requests: \([0-9]*\), open files whose writes the crash lost: \([0-9]*\), files whose unsaved writes it takes over: \([0-9]*\)$/\1 \2 \3/p')
	[ -n "$met" ] || { echo "the daemon's line of an adopted mount does not say what the kernel resent, the crash lost and the successor kept" >>"$work/kills.bad"; return 1; }
	[ "${2:-}" != lapse ] || met=$(awk '{print $1, $2 + $3, 0}' <<<"$met")
	echo "$met" >>"$work/kills.met"
}

# kills_that prints how many kills of the phase met a call in flight (1), lost an open file's unsaved writes (2) or left some
# to the successor (3).
kills_that() { awk -v c="$1" '$c > 0 {n++} END {print n + 0}' "$work/kills.met"; }
# kills_short tells whether the phase has fewer than $1 kills yet, or none that did what the phase is there for.
kills_short() { [ "$(wc -l <"$work/kills.met")" -lt "$1" ] || [ "$(kills_that $((1 + ${kills_lost:-0} + 2 * ${kills_kept:-0})))" = 0 ]; }

# kill_loop kills the daemon of mount $1 again and again for $3 s, `short` or `lapse` as $2 says. A phase whose load
# goes on until its kills end names the kills it needs as $4 and goes on for as long again while it is kills_short; the
# command $5..., given the time to give up at, waits for the moment to kill at.
kill_loop() {
	local mnt=$1 away=$2 end=$((SECONDS + $3)) last=$((SECONDS + 2 * $3)) need=${4:-}
	shift $(($# < 4 ? $# : 4))
	# The loops of two mounts would draw the same waits otherwise.
	RANDOM=$BASHPID
	while [ $SECONDS -lt $end ] || { [ -n "$need" ] && [ $SECONDS -lt $last ] && kills_short "$need"; }; do
		sleep $((2 + RANDOM % 4)).$((RANDOM % 10))
		[ $# = 0 ] || "$@" $last || return 0
		kill_daemon "$mnt" || return 0
		if [ "$away" = lapse ]; then sleep $LAPSE; else sleep 0.$((RANDOM % 10)); fi
		next_daemon "$mnt" "$away" || return 0
	done
}

kills_begin() { rm -f "$work"/kills.{bad,met,probe} && touch "$work"/kills.{bad,met,probe}; }
# kills_end records what the phase's kills did, as case $1:kills, which fails under $2 kills, and with ${3:-} `short`, as $1:lost, a kill
# that lost a write.
kills_end() {
	local all
	all=$(wc -l <"$work/kills.met")
	echo "   $1: $all kills adopted, $(kills_that 1) met a call in flight, $(awk '{n += $1} END {print n + 0}' "$work/kills.met") calls resent; $(kills_that 2) lost unsaved writes of an open file, $(kills_that 3) left some to the successor"
	[ "${3:-}" != short ] || [ "$(kills_that 2)" = 0 ] || case_result "$1:lost" fail "$(kills_that 2) kills lost answered writes, though the successor came within the lease"
	if [ -s "$work/kills.bad" ]; then
		case_result "$1:kills" fail "$(paste -s -d';' "$work/kills.bad")"
	elif [ "$all" -lt "$2" ]; then
		case_result "$1:kills" fail "$all kills, too few to show anything: want $2"
	elif kills_short 0; then
		case_result "$1:kills" fail "no kill $([ -n "${kills_lost:-}" ] && echo "lost a write" || { [ -n "${kills_kept:-}" ] && echo "left a write to the successor"; } || echo "met a call in flight")"
	else
		case_result "$1:kills" pass
	fi
}

# run_late runs posix-kills.py's cases $2... of suite $1, as $1:late-*: what a file operation promised, looked at from
# the other node after one kill at the moment that would break it. They need no luck. A kill file that is not empty asks for a lapse. One whose crash met nothing fails
# as $1:late-*:void, which is no loss.
run_late() {
	local suite=$1 p n=1 r k why key
	shift
	key=$(tr / _ <<<"$work/kills-a")
	echo "== $suite: file operations, each with a kill at the moment that would break it"
	kills_begin
	sudo python3 "$root/scripts/posix-kills.py" late "$work/kills-a/late" "$work/kills-b/late" "$work/late" "$work/pids/$key" "$work/pids/storage" \
		"$rs explain mount 1 -nodes $(paste -s -d, "$work/admins") -kubectl none" "$(daemon_log "$work/kills-a")" "$@" >"$work/late.out" 2>&1 &
	p=$!
	while running $p; do
		if [ -e "$work/late.killed$n" ]; then
			[ ! -s "$work/late.killed$n" ] || sleep $LAPSE
			next_daemon "$work/kills-a" || true
			sudo touch "$work/late.go$n"
			n=$((n + 1))
		fi
		sleep 0.1
	done
	wait $p || true
	sudo rm -f "$work"/late.{killed,go}*
	cat "$work/late.out" "$work/kills.bad"
	[ ! -s "$work/kills.bad" ] || case_result "$suite:late:kills" fail "$(paste -s -d';' "$work/kills.bad")"
	for k; do
		read -r r _ why < <(grep -E "^(pass|fail|void) $k " "$work/late.out" || echo "void $k it did not end")
		if [ "$r" = void ]; then case_result "$suite:$k:void" fail "$why"; else case_result "$suite:$k" "$r" "$why"; fi
	done
}

# walk prints the tree under $1: each file's path, type, size, mode, links and target, and each regular file's bytes.
walk() { sudo bash -c 'set -o pipefail; cd "$0" && find . -printf "%p %y %s %m %n %l\n" | sort && find . -type f -print0 | sort -z | xargs -0r md5sum' "$1" 2>&1; }

run_fsstress-kills() {
	local fsstress=$src/xfstests/ltp/fsstress a=$work/kills-a b=$work/kills-b round away key d m o i p s pids walks secs=${KILLS_SECONDS:-60}
	kills_mounts
	run_late fsstress-kills late-truncate late-rename late-twice
	for ((round = 1; round <= ${KILLS_ROUNDS:-1}; round++)); do
		for away in short lapse; do
			key=fsstress-kills:$away d=stress-$round-$away s=$((seed + round * 100)) pids=()
			echo "== fsstress, four processes on each of two mounts, daemons killed ($away), round $round, seed $s"
			kills_begin
			for m in a b; do
				sudo mkdir "$work/kills-$m/$d-$m"
				sudo "$fsstress" -v -d "$work/kills-$m/$d-$m" -p 4 -s $s -f sync=0 --duration=$((secs + 5)) >"$work/$d-$m.out" 2>"$work/$d-$m.err" &
				pids+=($!)
				s=$((s + 10))
			done
			kill_loop "$a" $away "$secs" &
			p=$!
			kill_loop "$b" $away "$secs" &
			wait $p $! || true
			for ((i = 0; i < 180; i++)); do running "${pids[@]}" || break; sleep 1; done
			kills_kept=$([ $away = lapse ] || echo 1) kills_end $key $(($([ $away = short ] && echo "$secs / 12" || echo 0) + 1)) $away
			for p in "${pids[@]}"; do
				! running "$p" || { case_result "$key:end" fail "a call of fsstress never returned" && return; }
				wait "$p" || case_result "$key:exit" fail "fsstress exited $?"
			done
			# fsstress's parent exits 0 whatever became of its processes; what they died of is on stderr. Past the lease
			# one may end by the EIO of its last chdir.
			[ $away = short ] || sed -i '/^Detected EIO, cannot clean up$/d' "$work/$d"-?.err
			if grep -h . "$work/$d"-?.err; then case_result "$key:stderr" fail "$(head -qn1 "$work/$d"-?.err | head -1)"; fi
			if python3 "$root/scripts/posix-kills.py" calls $away "$work/$d"-?.out; then case_result "$key:calls" pass; else case_result "$key:calls" fail; fi
			# A file that lost writes reads as EIO on its node until an fsync reported the loss; what it reads as then must
			# be the same everywhere. One file a sync: Ubuntu 26.04's ends at the first file that fails.
			for m in a b; do
				sudo find "$work/kills-$m/$d-$m" -type f -exec sync -d {} ';' >/dev/null 2>"$work/$d-$m.lost" || true
				echo "   $key: $(grep -c ': Input/output error$' "$work/$d-$m.lost" || true) files of mount $m report lost writes"
				! grep -v ': Input/output error$' "$work/$d-$m.lost" || case_result "$key:sync" fail "$(grep -v ': Input/output error$' "$work/$d-$m.lost" | head -1)"
			done
			for m in a b; do
				o=$([ $m = a ] && echo b || echo a) walks=$work/$d-$m.walk
				walk "$work/kills-$m/$d-$m" >"$walks-cached.out" || case_result "$key:walk" fail "a file of mount $m's tree could not be read"
				echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
				walk "$work/kills-$m/$d-$m" >"$walks-read.out" || case_result "$key:walk" fail "a file of mount $m's tree could not be read"
				walk "$work/kills-$o/$d-$m" >"$walks-other.out" || case_result "$key:walk" fail "a file of mount $m's tree could not be read on mount $o"
				echo "   $key: the tree of mount $m: $(grep -c '^\./.* f ' "$walks-read.out" || true) files"
				if cmp -s "$walks-read.out" "$walks-other.out" && cmp -s "$walks-read.out" "$walks-cached.out"; then
					case_result "$key:tree" pass
				else
					diff "$walks-cached.out" "$walks-read.out" | head -10 || true
					diff "$walks-read.out" "$walks-other.out" | head -10 || true
					case_result "$key:tree" fail "mount $m's tree differs: cached, read again (first diff) and on the other mount (second)"
				fi
				sudo rm -rf "$work/kills-$m/$d-$m" || case_result "$key:remove" fail
			done
		done
	done
}

pg_ready() { "$pgbin/pg_isready" -q -h "$work/pg" -U rs -t 5; }
pg_alive() { [ -s "$work/pg.pid" ] && running "$(cat "$work/pg.pid")"; }
# pg_up waits until the server answers on the data directory of mount $pgmnt, starting it when it is not running: a
# postmaster ends by itself when a kill fails its crash recovery. It gives up once the file $1, if named, is there.
pg_up() {
	local end=$((SECONDS + 150))
	until pg_ready; do
		[ $SECONDS -lt $end ] && [ -d "$work/pg" ] && [[ -z ${1:-} || ! -e $1 ]] || return 1
		if ! pg_alive; then
			setsid ${KILLS_STRACE:+strace -D -f --seccomp-bpf -ttt -T -yy -x -s 8 -A -o "$work/pg.strace" -e trace=pwrite64,pwritev,fsync,fdatasync} "$pgbin/postgres" -D "$pgmnt/pg/data" >>"$work/pg.log" 2>&1 </dev/null &
			echo $! >"$work/pg.pid"
			disown
		fi
		sleep 0.5
	done
}
# pg_kill kills every process of the server at once and waits until they are gone, their files closed.
pg_kill() {
	local p
	pg_alive || return 0
	p="$(cat "$work/pg.pid") $(pgrep -P "$(cat "$work/pg.pid")" | paste -s -d' ')"
	# shellcheck disable=SC2086 # a list of pids
	kill -KILL $p 2>/dev/null || true
	# shellcheck disable=SC2086
	for _ in $(seq 600); do running $p || return 0; sleep 0.1; done
	return 1
}

# pg_load runs pgbench until $work/pg.stop, each run's clients numbering their transactions from 1 and logging
# those they saw commit to seen.<run>.*, off the mount. With $1 it runs that many a second beside pg_marks.
pg_load() {
	local n marks=
	if [ -n "${1:-}" ]; then
		pg_marks &
		marks=$!
	fi
	while [ ! -e "$work/pg.stop" ]; do
		pg_up "$work/pg.stop" || { [ -e "$work/pg.stop" ] || echo "PostgreSQL did not come back" >>"$work/kills.bad"; return 0; }
		n=$(($(cat "$work/pg.run") + 1))
		echo $n >"$work/pg.run"
		"$pgbin/pgbench" -h "$work/pg" -U rs -n -f "$work/kills.sql" -s 10 -c 8 -j 2 -T 86400 -D run=$n -D seq=0 \
			${1:+-R "$1"} -l --log-prefix="$work/seen/seen.$n" postgres >>"$work/pgbench.log" 2>&1 || sleep 0.2
	done
	[ -z "$marks" ] || wait "$marks" || true
}
# pg_marks runs eight more clients, each updating the one row of a table of its own, which no crash loses a write to: the
# row stays in the server's memory and its table never grows. So they commit on while other files' losses are told, unless
# the crash caught the log itself, which is seldom at this rate.
pg_marks() {
	local n=0
	while [ ! -e "$work/pg.stop" ]; do
		n=$((n + 1))
		! pg_ready || "$pgbin/pgbench" -h "$work/pg" -U rs -n -f "$work/kills-marks.sql" -c 8 -j 2 -T 86400 -R 100 -D run=$n -D seq=0 \
			-l --log-prefix="$work/seen/marks.$n" postgres >>"$work/pgbench.log" 2>&1 || true
		sleep 0.2
	done
}

# pg_new makes a new database on mount $pgmnt, so that no round finds what an earlier one broke.
pg_new() {
	touch "$work/kills.log"
	sudo rm -rf "$pgmnt/pg" "$work/seen" "$work/wal" "$work/pg.strace"
	mkdir "$work/seen" "$work/wal"
	echo 0 >"$work/pg.run"
	sudo install -d -o "$(id -u)" "$pgmnt/pg"
	"$pgbin/initdb" -D "$pgmnt/pg/data" -A trust -U rs -k >>"$work/pg.log" 2>&1 || return 1
	# A small cache and checkpoints in quick succession have data files written and synced all the time, not only the log.
	cat >>"$pgmnt/pg/data/postgresql.conf" <<END
listen_addresses = ''
unix_socket_directories = '$work/pg'
fsync = on
shared_buffers = 16MB
min_wal_size = 32MB
max_wal_size = 64MB
checkpoint_timeout = 30s
checkpoint_warning = 0
# A line for each file a checkpoint synced.
log_min_messages = debug1
log_timezone = 'UTC'
# The log's segments are kept off the mount for posix-kills-trace.py, and recycled on it as without an archive.
archive_mode = on
archive_command = 'cp %p $work/wal/%f'
END
	pg_up && "$pgbin/pgbench" -h "$work/pg" -U rs -i -q -s 10 postgres >>"$work/pgbench.log" 2>&1 &&
		"$pgbin/psql" -h "$work/pg" -U rs -Xq -c 'CREATE TABLE seen (run int, client int, seq int, PRIMARY KEY (run, client, seq))' \
			-c 'DO $$ BEGIN FOR c IN 0..7 LOOP EXECUTE $q$CREATE TABLE mark_$q$ || c || $q$ AS SELECT 0 AS run, 0 AS seq$q$; END LOOP; END $$' postgres
}

pg_sql() { "$pgbin/psql" -h "$work/pg" -U rs -XAtq -F ' ' -v ON_ERROR_STOP=1 "$@" postgres; }

# pg_live prints, in one snapshot of the server still under load, the four sums and how many rows only one of the two
# tables that only grow has: a row gone here was lost while the server ran, one gone only after its recovery was not in
# its log any more.
pg_live() {
	local i
	echo unknown >"$work/pg-live.out"
	for ((i = 0; i < 30; i++)); do
		pg_sql -c "SELECT '   before the server is killed: balances', (SELECT sum(abalance) FROM pgbench_accounts), (SELECT sum(tbalance) FROM pgbench_tellers),
			(SELECT sum(bbalance) FROM pgbench_branches), (SELECT sum(delta) FROM pgbench_history), 'rows gone', ($gone_sql)" 2>"$work/pg-live.err" | tee "$work/pg-live.out" | grep . && return
		sleep 1
	done
	echo unknown >"$work/pg-live.out"
	echo "   before the server is killed: it answered no query for 30 s: $(tail -1 "$work/pg-live.err")"
}

# pg_committing waits, until the time $1, for the moment pgbench logged another commit of a server that still answers. A
# daemon's crash that lost a write fails every transaction on the file until a checkpoint's fsync reports it and
# PostgreSQL recovers, which left alone it does after half a minute; a kill meanwhile would test nothing. So a server
# without a commit for a second is asked for that checkpoint.
pg_committing() {
	local was i=0
	was=$(du -sb "$work/seen")
	while [ $SECONDS -lt "$1" ]; do
		sleep 0.1
		if [ "$(du -sb "$work/seen")" = "$was" ]; then
			[ $((++i % 10)) != 0 ] || pg_sql -c CHECKPOINT >/dev/null 2>&1 || true
			continue
		fi
		! pg_ready || return 0
		was=$(du -sb "$work/seen")
	done
	return 1
}
gone_sql="SELECT count(*) FROM seen s FULL JOIN pgbench_history h ON h.filler = concat_ws('/', s.run, s.client, s.seq)::char(22) WHERE s.run IS NULL OR h.tid IS NULL"

# pg_keep copies the logs of round $round of case $1 out of $work, which the next round and the run's end remove, and
# those of a failed one (`fail` as $2) with the server's whole log and its data directory, tracing each row that is gone.
pg_keep() {
	local to f
	to=$(mktemp -d "$base/kept.pg-$round-$1.XXXXXX")
	echo "   the round's files are kept in $to"
	cp -r "$work"/kills.{log,met} "$work"/pg*.{log,out} "$work/amcheck.out" "$work"/node-*.log "$work/seen" "$to/" || true
	[ "${2:-}" = fail ] || return 0
	pg_kill || true
	cp -r "$work/wal" "$pgmnt/pg/data" "$to/"
	for f in "$to"/data/pg_wal/0*; do [ -e "$to/wal/${f##*/}" ] || cp "$f" "$to/wal/"; done
	[ ! -e "$work/pg.strace" ] || mv "$work/pg.strace" "$to/"
	python3 "$root/scripts/posix-kills-trace.py" "$to" "$pgbin" || true
}

# pg_stale tells whether PostgreSQL filled a page of `seen` from its own memory in this round, and prints which.
pg_stale() {
	local f
	[ ! -e "$work/pg-stale.out" ] || { grep -q '^stale ' "$work/pg-stale.out"; return; }
	tail -n +"$(($1 + 1))" "$work/pg.log" >"$work/pg-round.log"
	rm -rf "$work/pg-wal"
	cp -r "$work/wal" "$work/pg-wal"
	for f in "$pgmnt"/pg/data/pg_wal/0*; do [ -e "$work/pg-wal/${f##*/}" ] || cp "$f" "$work/pg-wal/"; done
	python3 "$root/scripts/posix-kills-stale.py" "$work" "$work/pg-wal" "$pgbin" >"$work/pg-stale.out" || rm -f "$work/pg-stale.out"
	rm -rf "$work/pg-wal"
	sed -n 's/^stale seen \(.*\)/   page \1 of seen: PostgreSQL took it from its own memory after a failed read, holding rows of another table/p' "$work/pg-stale.out" | grep .
}

# pg_round loads a new database while the command $3... does the round's harm, kills the server, starts it on the other
# mount, whose node cached none of it, and checks there what pgbench saw commit, as case pgbench-kills:$1. The harm
# must kill the daemon $2 times; with kills_kept set no fsync and no read of the server may fail; with pg_rate set the load is that of pg_marks too. It fails only where the next round
# could not run either.
pg_round() {
	local key=pgbench-kills:$1 need=$2 load from counts rc=0
	shift 2
	echo "== pgbench, $key"
	kills_begin
	rm -f "$work"/pg.stop "$work"/pg-*.out "$work/amcheck.out"
	pg_kill || { case_result "$key:start" fail "the last round's server never went"; return 1; }
	pg_new || { tail -30 "$work/pg.log"; case_result "$key:start" fail; return 1; }
	from=$(wc -l <"$work/pg.log")
	pg_load "${pg_rate:-}" &
	load=$!
	"$@"
	pg_live
	touch "$work/pg.stop"
	# The loader may be starting the server at this moment, so it is killed until the loader ends.
	while running $load; do
		pg_kill || { case_result "$key:end" fail "a killed server's process never went"; return 1; }
		sleep 0.5
	done
	pg_kill
	[ "$need" = 0 ] || kills_end "$key" "$need" ${kills_kept:+short}
	echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
	pgmnt=$([ "$pgmnt" = "$work/kills-a" ] && echo "$work/kills-b" || echo "$work/kills-a")
	counts="count: $key round $round, kills $(wc -l <"$work/kills.met"), that lost writes $(kills_that 2), rows gone before the server's kill $(awk '{print $NF}' "$work/pg-live.out")"
	pg_up || { echo "$counts, the recovery failed"; grep -v " DEBUG: " "$work/pg.log" | tail -40; case_result "$key:recovery" fail "PostgreSQL did not recover"; return 0; }
	"$pgbin/psql" -h "$work/pg" -U rs -XAtq -F ' ' -v ON_ERROR_STOP=1 -f "$work/check.sql" postgres >"$work/pg-check.out" 2>"$work/pg-check.err" &&
		python3 "$root/scripts/posix-kills.py" commits "$work/pg-check.out" "$work/seen" $((${KILLS_SECONDS:-60} * 15)) | tee "$work/pg-commits.out" || rc=$?
	if [ $rc = 1 ] && pg_stale "$from"; then
		rc=0
		python3 "$root/scripts/posix-kills.py" commits "$work/pg-check.out" "$work/seen" $((${KILLS_SECONDS:-60} * 15)) "$work/pg-stale.out" | tee "$work/pg-commits.out" || rc=$?
	fi
	case $rc in
	0) case_result "$key:commits" pass ;;
	3) case_result "$key:few" fail "too few transactions to show anything" ;;
	*)
		cat "$work/pg-check.err"
		case_result "$key:commits" fail
		;;
	esac
	if "$pgbin/pg_amcheck" -h "$work/pg" -U rs --install-missing --heapallindexed --parent-check postgres >"$work/amcheck.out" 2>&1; then
		case_result "$key:amcheck" pass
	else
		head -20 "$work/amcheck.out"
		if pg_stale "$from" && python3 "$root/scripts/posix-kills.py" amcheck "$work/amcheck.out" "$work/pg-stale.out"; then
			case_result "$key:amcheck" pass
		else
			case_result "$key:amcheck" fail
		fi
	fi
	tail -n +"$((from + 1))" "$work/pg.log" >"$work/pg-round.log"
	echo "$counts, after recovery $(pg_sql -c "$gone_sql"), panics $(grep -c 'PANIC: ' "$work/pg-round.log" || true), recoveries that ended the server $(grep -c 'shutting down due to startup process failure' "$work/pg-round.log" || true), pages PostgreSQL left stale $(cat "$work/pg-stale.out" 2>/dev/null | grep -c '^stale ' || true)"
	[ -z "${kills_kept:-}" ] || ! grep -q 'PANIC: \|Input/output error' "$work/pg-round.log" || case_result "$key:errors" fail "$(grep -m1 'PANIC: \|Input/output error' "$work/pg-round.log" | cut -c1-200)"
	[ -z "${pg_rate:-}" ] || python3 "$root/scripts/posix-kills.py" windows "$work/pg-round.log" "$work/seen"
	echo "   $key: PostgreSQL panicked $(grep -c 'PANIC: ' "$work/pg-round.log" || true) times, failed $(grep -c 'could not read.*Input/output error' "$work/pg-round.log" || true) reads with EIO"
	grep -E 'PANIC: |Input/output error|failed to add tuple|invalid max offset' "$work/pg-round.log" | cut -c1-200 | head -12 || true
	# pg_keep copies the pages from the mount.
	pg_sql -c CHECKPOINT || true
	pg_kill
}

# pg_kept runs pg_round $2... with the load kills-$1.sql.
pg_kept() {
	local rc=0 before=${#failed[@]}
	ln -sf "kills-$1.sql" "$work/kills.sql"
	echo "== round $round, transactions that $1"
	shift
	pg_round "$@" || rc=1
	if [ "${#failed[@]}" != "$before" ]; then pg_keep "$1" fail; elif [ -n "${KILLS_KEEP:-}" ]; then pg_keep "$1"; fi
	return $rc
}

# kill_both kills the mount's daemon and the server with it, and brings the daemon back past its lease, again while no
# kill met a call in flight.
kill_both() {
	for _ in 1 2 3; do
		! kills_short 1 || kill_both_once
	done
}
kill_both_once() {
	local p
	sleep 5
	pg_committing $((SECONDS + 60)) || return 0
	kill_daemon "$pgmnt" || return 0
	pg_kill &
	p=$!
	sleep $LAPSE
	next_daemon "$pgmnt" || true
	wait $p || echo "a killed server's process never went" >>"$work/kills.bad"
}

run_pgbench-kills() {
	local round secs=${KILLS_SECONDS:-60} few=$((${KILLS_SECONDS:-60} / 20 + 1))
	pgbin=$(find /usr/lib/postgresql/*/bin -name initdb 2>/dev/null | sort -V | tail -1)
	pgbin=${pgbin%/initdb}
	[ -x "$pgbin/pg_amcheck" ] || { echo "posix.sh: pgbench-kills needs PostgreSQL 14 or later under /usr/lib/postgresql" >&2; exit 2; }
	kills_mounts
	pgmnt=$work/kills-a
	mkdir "$work/pg"
	cat >"$work/kills-update.sql" <<'END'
\set seq :seq + 1
\set aid random(1, 100000 * :scale)
\set tid random(1, 10 * :scale)
\set bid random(1, :scale)
\set delta random(-5000, 5000)
BEGIN;
UPDATE pgbench_accounts SET abalance = abalance + :delta WHERE aid = :aid;
UPDATE pgbench_tellers SET tbalance = tbalance + :delta WHERE tid = :tid;
UPDATE pgbench_branches SET bbalance = bbalance + :delta WHERE bid = :bid;
INSERT INTO pgbench_history (tid, bid, aid, delta, mtime, filler) VALUES (:tid, :bid, :aid, :delta, CURRENT_TIMESTAMP, ':run/:client_id/:seq');
INSERT INTO seen VALUES (:run, :client_id, :seq);
COMMIT;
END
	# Beside reads of a table no transaction writes, which turn the server's cache over, this load only appends: a file that
	# a kill cut short is then extended again by a transaction that reads none of it.
	cat >"$work/kills-insert.sql" <<'END'
\set seq :seq + 1
\set a random(1, 100000 * :scale)
\set b random(1, 100000 * :scale)
\set c random(1, 100000 * :scale)
\set d random(1, 100000 * :scale)
SELECT sum(abalance) FROM pgbench_accounts WHERE aid IN (:a, :b, :c, :d);
BEGIN;
INSERT INTO pgbench_history (tid, bid, aid, delta, mtime, filler) VALUES (1, 1, :a, 0, CURRENT_TIMESTAMP, ':run/:client_id/:seq');
INSERT INTO seen VALUES (:run, :client_id, :seq);
COMMIT;
END
	cat >"$work/kills-marks.sql" <<'END'
\set seq :seq + 1
UPDATE mark_:client_id SET run = :run, seq = :seq;
END
	cat >"$work/check.sql" <<'END'
SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off;
SELECT 'file', relname, pg_relation_filepath(oid) FROM pg_class WHERE relname ~ '^(pgbench_|seen)';
SELECT 'sums', (SELECT sum(abalance) FROM pgbench_accounts), (SELECT sum(tbalance) FROM pgbench_tellers),
	(SELECT sum(bbalance) FROM pgbench_branches), (SELECT coalesce(sum(delta), 0) FROM pgbench_history);
SELECT 'seen', run, client, seq FROM seen;
SELECT 'mark', right(tableoid::regclass::text, 1), run, seq FROM (SELECT tableoid, * FROM mark_0 UNION ALL SELECT tableoid, * FROM mark_1
	UNION ALL SELECT tableoid, * FROM mark_2 UNION ALL SELECT tableoid, * FROM mark_3 UNION ALL SELECT tableoid, * FROM mark_4
	UNION ALL SELECT tableoid, * FROM mark_5 UNION ALL SELECT tableoid, * FROM mark_6 UNION ALL SELECT tableoid, * FROM mark_7) m;
SELECT 'history', replace(trim(filler), '/', ' ') FROM pgbench_history;
END
	run_late pgbench-kills late-synced late-fsync late-dsync late-size late-held late-read late-read-open
	# A daemon phase can miss a bug that depends on the moment of the kill, so a round has three; the late cases miss none
	# of the known ways. In daemon-apart commits go on while the loss of another file is told, which takes a lapse.
	for ((round = 1; round <= ${KILLS_ROUNDS:-1}; round++)); do
		pg_kept update server 0 sleep $((secs / 4)) &&
			kills_kept=1 pg_kept update daemon-update "$few" kill_pg short "$secs" "$few" && kills_kept=1 pg_kept insert daemon-insert "$few" kill_pg short "$secs" "$few" &&
			kills_kept=1 pg_kept update daemon-update "$few" kill_pg short "$secs" "$few" && kills_lost=1 pg_rate=100 pg_kept update daemon-apart 1 kill_told lapse "$secs" 1 &&
			pg_kept update lapse 1 kill_pg lapse "$secs" 1 && pg_kept update both 1 kill_both || break
	done
}
# kill_pg runs kill_loop on the server's mount, each kill at a moment the server commits.
kill_pg() { kill_loop "$pgmnt" "$@" pg_committing; }
# kill_told has a checkpoint tell of what the last kill lost while pg_marks still commits, and kills a second or two
# after the server recovered, once pages it had to write out wait for the next checkpoint.
kill_told() { kill_loop "$pgmnt" "$@" pg_told; }
pg_told() {
	pg_sql -c CHECKPOINT >/dev/null 2>&1 || true
	pg_committing "$1" && sleep 1.$((RANDOM % 10))
}
