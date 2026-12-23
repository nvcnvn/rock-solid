#!/bin/bash
# posix-kills.sh: the suites fsstress-kills and pgbench-kills of scripts/posix.sh, which sources it; run them there.
# Each uses volume 1 on two mounts of two client nodes whose descriptors a holder keeps. A daemon is killed with
# kill -9 every few seconds and its successor must adopt the mount, which must then answer a create, an fsync and
# a read within 90 s. A `short` kill's successor starts within a second, a `lapse` kill's after 25 s, past the
# session's lease of 20 s, where calls may fail with EIO. A round runs both, KILLS_SECONDS (60) of each, and
# KILLS_ROUNDS (1) rounds make a run. A phase none of whose kills met a call in flight, by the count of requests
# the kernel resent to the successors, proves nothing and fails.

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

# next_daemon starts the successor of mount $1's killed daemon and waits until it adopted the mount and that answers.
next_daemon() {
	local before p i
	before=$(adoptions "$1")
	sudo bash -c '. "$1/env"; serve_mount "$2"' _ "$work" "$(tr / _ <<<"$1")"
	sudo sh -c 'echo alive >"$1" && sync "$1" && grep -q alive "$1" && rm "$1"' _ "$1/probe-${1##*/}" >>"$work/kills.probe" 2>&1 &
	p=$!
	for ((i = 0; i < 900; i++)); do running $p || break; sleep 0.1; done
	[ "$(adoptions "$1")" -gt "$before" ] || { echo "no successor adopted $1" >>"$work/kills.bad"; return 1; }
	! running $p || { echo "$1 answers no call 90 s after its adoption" >>"$work/kills.bad"; return 1; }
	wait $p || { echo "$1 failed a create, fsync or read after its adoption: $(tail -1 "$work/kills.probe")" >>"$work/kills.bad"; return 1; }
	grep ' adopted at ' "$(daemon_log "$1")" | tail -1 | sed 's/.*, \([0-9]*\) requests resent, \([0-9]*\) open files.*/\1 \2/' >>"$work/kills.met"
}

# kill_loop kills the daemon of mount $1 again and again for $3 s, `short` or `lapse` as $2 says.
kill_loop() {
	local end=$((SECONDS + $3))
	# The loops of two mounts would draw the same waits otherwise.
	RANDOM=$BASHPID
	while [ $SECONDS -lt $end ]; do
		sleep $((2 + RANDOM % 4)).$((RANDOM % 10))
		kill_daemon "$1" || return 0
		if [ "$2" = lapse ]; then sleep $LAPSE; else sleep 0.$((RANDOM % 10)); fi
		next_daemon "$1" || return 0
	done
}

kills_begin() { rm -f "$work"/kills.{bad,met,probe} && touch "$work"/kills.{bad,met,probe}; }
# kills_end records what the phase's kills did, as case $1:kills.
kills_end() {
	local all met
	all=$(wc -l <"$work/kills.met") met=$(grep -cv '^0 ' "$work/kills.met" || true)
	echo "   $1: $all kills adopted, $met met a call in flight, $(awk '{n += $1} END {print n + 0}' "$work/kills.met") calls resent; $(awk '$2 > 0 {n++} END {print n + 0}' "$work/kills.met") lost unsaved writes of an open file"
	if [ -s "$work/kills.bad" ]; then
		case_result "$1:kills" fail "$(paste -s -d';' "$work/kills.bad")"
	elif [ "$met" = 0 ]; then
		case_result "$1:kills" fail "no kill met a call in flight"
	else
		case_result "$1:kills" pass
	fi
}

# walk prints the tree under $1: each file's path, type, size, mode, links and target, and each regular file's bytes.
walk() { sudo bash -c 'cd "$0" && find . -printf "%p %y %s %m %n %l\n" | sort && find . -type f -print0 | sort -z | xargs -0r md5sum' "$1" 2>&1; }

run_fsstress-kills() {
	local fsstress=$src/xfstests/ltp/fsstress a=$work/kills-a b=$work/kills-b round away key d m o i p s pids walks secs=${KILLS_SECONDS:-60}
	kills_mounts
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
			kills_end $key
			for p in "${pids[@]}"; do
				! running "$p" || { case_result "$key:end" fail "a call of fsstress never returned" && return; }
				wait "$p" || case_result "$key:exit" fail "fsstress exited $?"
			done
			# fsstress's parent exits 0 whatever became of its processes; what they died of is on stderr. Past the lease
			# one may end by the EIO of its last chdir.
			[ $away = short ] || sed -i '/^Detected EIO, cannot clean up$/d' "$work/$d"-?.err
			if grep -h . "$work/$d"-?.err; then case_result "$key:stderr" fail "$(head -qn1 "$work/$d"-?.err | head -1)"; fi
			if python3 "$root/scripts/posix-kills.py" calls $away "$work/$d"-?.out; then case_result "$key:calls" pass; else case_result "$key:calls" fail; fi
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

pg_ready() { "$pgbin/pg_isready" -q -h "$work/pg" -t 5; }
pg_alive() { [ -s "$work/pg.pid" ] && running "$(cat "$work/pg.pid")"; }
# pg_up waits until the server answers on the data directory of mount $pgmnt, starting it when it is not running: a
# postmaster ends by itself when a kill fails its crash recovery.
pg_up() {
	local end=$((SECONDS + 150))
	until pg_ready; do
		[ $SECONDS -lt $end ] && [ -d "$work/pg" ] || return 1
		if ! pg_alive; then
			setsid "$pgbin/postgres" -D "$pgmnt/pg/data" >>"$work/pg.log" 2>&1 </dev/null &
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
# those they saw commit to seen.<run>.*, off the mount.
pg_load() {
	local n
	while [ ! -e "$work/pg.stop" ]; do
		pg_up || { echo "PostgreSQL did not come back" >>"$work/kills.bad"; return 0; }
		n=$(($(cat "$work/pg.run") + 1))
		echo $n >"$work/pg.run"
		"$pgbin/pgbench" -h "$work/pg" -U rs -n -f "$work/kills.sql" -s 10 -c 8 -j 2 -T 86400 -D run=$n -D seq=0 \
			-l --log-prefix="$work/seen/seen.$n" postgres >>"$work/pgbench.log" 2>&1 || true
	done
}

# pg_new makes a new database on mount $pgmnt, so that no round finds what an earlier one broke.
pg_new() {
	touch "$work/kills.log"
	sudo rm -rf "$pgmnt/pg" "$work/seen" "$work/wal"
	mkdir "$work/seen" "$work/wal"
	echo 0 >"$work/pg.run"
	sudo install -d -o "$(id -u)" "$pgmnt/pg"
	"$pgbin/initdb" -D "$pgmnt/pg/data" -A trust -U rs -k >>"$work/pg.log" 2>&1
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
# The log's segments are kept off the mount for pg_trace, and recycled on it as without an archive.
archive_mode = on
archive_command = 'cp %p $work/wal/%f'
END
	pg_up && "$pgbin/pgbench" -h "$work/pg" -U rs -i -q -s 10 postgres >>"$work/pgbench.log" 2>&1 &&
		"$pgbin/psql" -h "$work/pg" -U rs -Xq -c 'CREATE TABLE seen (run int, client int, seq int, PRIMARY KEY (run, client, seq))' postgres
}

# run_late runs posix-kills.py's cases of a file opened after a crash that lost a write to it, which is how
# PostgreSQL's checkpointer syncs, as pgbench-kills:late-*.
run_late() {
	local p n r k why key
	key=$(tr / _ <<<"$work/kills-a")
	echo "== pgbench-kills: a file opened after a crash that lost a write to it"
	kills_begin
	sudo python3 "$root/scripts/posix-kills.py" late "$work/kills-a/late" "$work/kills-b/late" "$work/late" "$work/pids/$key" \
		"$rs explain mount 1 -nodes $(paste -s -d, "$work/admins") -kubectl none" >"$work/late.out" 2>&1 &
	p=$!
	for n in 1 2 3 4 5; do
		until [ -e "$work/late.killed$n" ] || ! running $p; do sleep 0.1; done
		running $p || break
		next_daemon "$work/kills-a" || true
		sudo touch "$work/late.go$n"
	done
	wait $p || true
	cat "$work/late.out" "$work/kills.bad"
	for k in late-fsync late-dsync late-read late-read-open; do
		read -r r _ why < <(grep -E "^(pass|fail) $k " "$work/late.out" || echo "fail $k it did not end")
		case_result "pgbench-kills:$k" "$r" "$why"
	done
}

pg_sql() { "$pgbin/psql" -h "$work/pg" -U rs -XAtq -F ' ' -v ON_ERROR_STOP=1 "$@" postgres; }

# pg_live prints, in one snapshot of the server still under load, the four sums and the rows gone from the history: a
# row gone here was lost while the server ran, one gone only after its recovery was not in its log any more.
pg_live() {
	local i
	echo unknown >"$work/pg-live.out"
	for ((i = 0; i < 30; i++)); do
		pg_sql -c "SELECT '   before the server is killed: balances', (SELECT sum(abalance) FROM pgbench_accounts), (SELECT sum(tbalance) FROM pgbench_tellers),
			(SELECT sum(bbalance) FROM pgbench_branches), (SELECT sum(delta) FROM pgbench_history), 'history rows gone', ($gone_sql)" 2>"$work/pg-live.err" | tee "$work/pg-live.out" | grep . && return
		sleep 1
	done
	echo unknown >"$work/pg-live.out"
	echo "   before the server is killed: it answered no query for 30 s: $(tail -1 "$work/pg-live.err")"
}
gone_sql="SELECT count(*) FROM seen s WHERE NOT EXISTS (SELECT 1 FROM pgbench_history h WHERE h.filler = concat_ws('/', s.run, s.client, s.seq)::char(22))"

# pg_keep copies the recovered server's data directory, the whole log and what the clients saw commit out of $work, which
# the next round and the run's end remove. The server may be down: its recovery failed.
pg_keep() {
	local lost
	lost=$(mktemp -d "$base/lost.XXXXXX")
	echo "   the failed round's files are kept in $lost"
	cp "$work/pg-check.out" "$work/pg-check.err" "$lost/" 2>/dev/null || true
	cp -r "$work/wal" "$work/seen" "$lost/"
	pg_sql -c CHECKPOINT || true
	sudo cp -r "$pgmnt/pg/data" "$lost/" && sudo chown -R "$(id -u)" "$lost/data"
}

# pg_logs copies the logs of round $1, passed or failed, out of $work, with what the clients saw commit and when.
pg_logs() {
	local to
	to=$(mktemp -d "$base/logs-$round-$1.XXXXXX")
	cp -r "$work"/kills.{log,met,bad,probe} "$work"/pg*.{log,out} "$work"/node-*.log "$work"/{late,amcheck}.out "$work/seen" "$to/" 2>/dev/null || true
}
pg_logged() {
	local rc=0
	pg_round "$@" || rc=1
	pg_logs "$1"
	return $rc
}

# pg_trace shows for three rows gone from the history where the server's log put each and what its page holds now: a page
# whose LSN is past the row's was written again without it. Then the later records of that page: a full image of it that
# lacks the row, before the next checkpoint, was made from the page as it was before the lost write, and a recovery puts
# that image over the row.
pg_trace() {
	local row xid file rec blk rel img first
	pg_sql -c 'CREATE EXTENSION IF NOT EXISTS pageinspect'
	cp -n "$pgmnt"/pg/data/pg_wal/0* "$work/wal/" || true
	first=$(cd "$work/wal" && printf '%s\n' 0* | grep -xE '[0-9A-F]{24}' | head -1)
	# A segment named alone would be read by itself; a position is read from to the log's end.
	first=${first:8:8}/${first:22:2}000000
	file=$(pg_sql -c "SELECT pg_relation_filenode('pgbench_history')")
	pg_sql -c "SELECT concat_ws('/', s.run, s.client, s.seq), s.xmin${gone_sql#*count(\*)} ORDER BY s.xmin::text::bigint LIMIT 3" | while read -r row xid; do
		rec=$("$pgbin/pg_waldump" -p "$work/wal" -x "$xid" -s "$first" 2>/dev/null | grep "/$file " | head -1 || true)
		blk=$(sed -n 's/.* blk \([0-9]*\).*/\1/p' <<<"$rec")
		echo "   $row, transaction $xid, in the log: ${rec:-no record}"
		[ -z "$blk" ] || pg_sql -c "SELECT '   its page now: lsn', lsn, 'lower', lower, 'items', (SELECT count(*) FROM heap_page_items(get_raw_page('pgbench_history', $blk))) FROM page_header(get_raw_page('pgbench_history', $blk))"
		[ -n "$blk" ] || continue
		rel=$(sed -n 's/.* rel \([0-9/]*\).*/\1/p' <<<"$rec")
		rm -rf "$work/images"
		"$pgbin/pg_waldump" -p "$work/wal" -R "$rel" -B "$blk" --save-fullpage="$work/images" -s "$first" 2>/dev/null | grep -F -A 12 "$(grep -o 'lsn: [^,]*' <<<"$rec")" | cut -c1-200 | sed 's/^/     /' || true
		for img in "$work/images"/*; do
			[ ! -e "$img" ] || echo "     image ${img##*/}: $(grep -qaF "$(printf '%-22s' "$row")" "$img" && echo "holds the row" || echo "without the row")"
		done
	done
}

# pg_round loads a new database while the command $2... does the round's harm, kills the server, starts it on the other
# mount, whose node cached none of it, and checks there what pgbench saw commit, as case pgbench-kills:$1.
pg_round() {
	local key=pgbench-kills:$1 load from counts
	shift
	echo "== pgbench, $key"
	kills_begin
	rm -f "$work/pg.stop"
	pg_new || { tail -30 "$work/pg.log"; case_result "$key:start" fail && return 1; }
	from=$(wc -l <"$work/pg.log")
	pg_load &
	load=$!
	"$@"
	pg_live
	touch "$work/pg.stop"
	# The loader may be starting the server at this moment, so it is killed until the loader ends.
	while running $load; do
		pg_kill || { case_result "$key:end" fail "a killed server's process never went" && return 1; }
		sleep 0.5
	done
	pg_kill
	[ "$1" = sleep ] || kills_end "$key"
	echo 3 | sudo tee /proc/sys/vm/drop_caches >/dev/null
	pgmnt=$([ "$pgmnt" = "$work/kills-a" ] && echo "$work/kills-b" || echo "$work/kills-a")
	counts="count: $key round $round, kills $(wc -l <"$work/kills.met"), that lost writes $(awk '$2 > 0 {n++} END {print n + 0}' "$work/kills.met"), rows gone before the server's kill $(awk '{print $NF}' "$work/pg-live.out")"
	pg_up || { echo "$counts, the recovery failed"; grep -v " DEBUG: " "$work/pg.log" | tail -40; pg_keep || true; case_result "$key:recovery" fail "PostgreSQL did not recover" && return 1; }
	if "$pgbin/psql" -h "$work/pg" -U rs -XAtq -F ' ' -v ON_ERROR_STOP=1 -f "$work/check.sql" postgres >"$work/pg-check.out" 2>"$work/pg-check.err" &&
		python3 "$root/scripts/posix-kills.py" commits "$work/pg-check.out" "$work/seen" "$work/pg.log" "$work/kills.log"; then
		case_result "$key:commits" pass
	else
		cat "$work/pg-check.err"
		pg_keep || true
		pg_trace || true
		case_result "$key:commits" fail
	fi
	if "$pgbin/pg_amcheck" -h "$work/pg" -U rs --install-missing --heapallindexed --parent-check postgres >"$work/amcheck.out" 2>&1; then
		case_result "$key:amcheck" pass
	else
		head -20 "$work/amcheck.out"
		pg_keep || true
		case_result "$key:amcheck" fail
	fi
	tail -n +"$((from + 1))" "$work/pg.log" >"$work/pg-round.log"
	echo "$counts, after recovery $(pg_sql -c "$gone_sql"), panics $(grep -c 'PANIC: ' "$work/pg-round.log" || true)"
	echo "   $key: PostgreSQL panicked $(grep -c 'PANIC: ' "$work/pg-round.log" || true) times, failed $(grep -c 'could not read.*Input/output error' "$work/pg-round.log" || true) reads with EIO"
	grep -E 'PANIC: |Input/output error|failed to add tuple|invalid max offset' "$work/pg-round.log" | cut -c1-200 | head -12 || true
	pg_kill
}

# kill_both kills the mount's daemon and the server with it, and brings the daemon back past its lease.
kill_both() {
	local p
	sleep 10
	kill_daemon "$pgmnt" || return 0
	pg_kill &
	p=$!
	sleep $LAPSE
	next_daemon "$pgmnt" || true
	wait $p || echo "a killed server's process never went" >>"$work/kills.bad"
}

run_pgbench-kills() {
	local round secs=${KILLS_SECONDS:-60}
	pgbin=$(find /usr/lib/postgresql/*/bin -name initdb 2>/dev/null | sort -V | tail -1)
	pgbin=${pgbin%/initdb}
	[ -x "$pgbin/pg_amcheck" ] || { echo "posix.sh: pgbench-kills needs PostgreSQL 14 or later under /usr/lib/postgresql" >&2; exit 2; }
	kills_mounts
	pgmnt=$work/kills-a
	mkdir "$work/pg"
	cat >"$work/kills.sql" <<'END'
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
	# KILLS_LOAD=insert only appends, beside reads of a table no transaction writes, which turn the server's cache over: a
	# file that a kill cut short is then extended again by a transaction that reads none of it.
	[ "${KILLS_LOAD:-}" != insert ] || cat >"$work/kills.sql" <<'END'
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
	cat >"$work/check.sql" <<'END'
SET enable_indexscan = off; SET enable_indexonlyscan = off; SET enable_bitmapscan = off;
SELECT 'sums', (SELECT sum(abalance) FROM pgbench_accounts), (SELECT sum(tbalance) FROM pgbench_tellers),
	(SELECT sum(bbalance) FROM pgbench_branches), (SELECT coalesce(sum(delta), 0) FROM pgbench_history);
SELECT 'seen', run, client, seq FROM seen;
SELECT 'history', replace(trim(filler), '/', ' ') FROM pgbench_history;
SELECT 'file', relname, pg_relation_filepath(oid) FROM pg_class WHERE relname ~ '^(pgbench_|seen)';
END
	run_late
	for ((round = 1; round <= ${KILLS_ROUNDS:-1}; round++)); do
		pg_logged server sleep $((secs / 4)) && pg_logged server sleep $((secs / 4)) &&
			pg_logged daemon kill_loop_here short "$secs" && pg_logged lapse kill_loop_here lapse "$secs" && pg_logged both kill_both || break
	done
}
kill_loop_here() { kill_loop "$pgmnt" "$@"; }
