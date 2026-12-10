#!/bin/bash
# posix.sh [pjdfstest] [fsx] [eof] [xfstests] [sqlite] [sqlitefull]: the POSIX and fsx suites over real
# FUSE mounts, on Linux as root through sudo (the first four when none is named). One `rock-solid ctl` and one storage node over a
# file-backed disk; each mount is served by a client node of its own. The suites are fetched at
# their pinned commits into $RS_POSIX_SRC (default $HOME/.cache/rock-solid/posix) and built there;
# building needs autoconf, make, gcc and xfstests' libraries (.github/workflows/posix.yml installs
# them). Everything else lives in a fresh directory under $RS_POSIX_BASE (default $HOME/posix),
# unmounted and removed on exit; a failed run first keeps the cluster's state in $RS_POSIX_BASE/kept.*.
# FSX_OPS sets each fsx run's operations, FSX_SEED their first seed (default 1) and FSX_ARGS the
# one-client run's output flags (default -q). `eof` is scripts/posix-eof.c.
# `sqlite` runs SQLite's own Tcl suite as this user, RS_SQLITE_JOBS (4) test files at a time: `veryquick`
# from one node, then the test files that start a second process in rollback-journal mode, each second
# process on another node's mount; `sqlitefull` runs the `full` suite from one node on a sparse 32 GiB
# disk for its large sorts: all of it, its k-th of n shards (RS_SQLITE_SHARD=k/n), or the test files
# RS_SQLITE_FILES matches (testrunner's patterns). Its `testfixture` is built from the pinned release,
# which needs tcl-dev and unzip, and calls fsync, which SQLite's own test build skips; testrunner's
# database stays off the mount.
# The watchdog ends a run past RS_POSIX_MINUTES: by default 40, plus 110 for `sqlite` (about 20 on
# the box) and 320 for `sqlitefull`, which runs for hours.
#
# A failure the run accepts is listed in `expected` below with why: the pjdfstest cases pjdfstest
# itself marks `# TODO` on Linux, whose result the kernel decides, `eof`, an open question, and
# SQLite's, each naming its issue or the limit it meets. Any other failure, a `# TODO` included, or
# a listed one that passes, fails the run, unless its why starts "may pass", a race; an entry that is
# a glob passes when no case it names fails.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD

PJDFSTEST_URL=https://github.com/pjd/pjdfstest.git
PJDFSTEST_SHA=85a8aea9e685999ef0540392fd80535f873d7ff7
# GitHub's mirror first: git.kernel.org's outages failed the gate; a commit is the same wherever it comes from.
XFSTESTS_URL="https://github.com/kdave/xfstests.git https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git"
XFSTESTS_SHA=d07dca72d2455f4ba8c660ad4c008541ccccb707
SQLITE_URL=https://sqlite.org/2026/sqlite-src-3540100.zip
SQLITE_SHA3=877c6f4996ce7adb368686bce21638de9e3d91534832ad3d9d119037d1bc22ad

# expected: suite:case, then why its failure is accepted.
expected=()
for n in 650 654 665 666 671 672 686 690; do
	expected+=("pjdfstest:chown/00.t:$n pjdfstest's Linux TODO: Linux keeps a directory's SUID and SGID bits on chown")
done
for n in 1054 1058 1064 1069 1073 1079 1084 1088 1094 1099 1103 1109 1114 1118 1124 1129 1133 1139 1144; do
	expected+=("pjdfstest:chown/00.t:$n pjdfstest's Linux TODO: POSIX lets chown to -1 and -1 leave the times")
done
expected+=("eof may pass, a race: the roadmap's open question on an extending write after mapped writes past the end")
expected+=("pjdfstest:unlink/08.t:2 pjdfstest's Linux TODO: Linux's unlink of a directory fails with EISDIR, not EPERM")
# SQLite's: sqlite:<file>:<case> from one node (`sqlite`, `sqlitefull`), sqlite2:<file>:<case> with
# the second process on another node, <file>:job for a file that ended without its summary.
expected+=("sqlite:walthread.test:walthread-[34]* #126: in WAL mode, connections of one node read a state older than the last commit (walthread-3 fails each run, walthread-4 in some)")
for c in "lock2.test:lock2-1.[35678]" syscall.test:syscall-5.1.2 "savepoint.test:savepoint-14.1.[25]" savepoint.test:savepoint-15.1.2 "shared9.test:shared9-3.[2-6]" "pager1.test:pager1-1[.-]*"; do
	expected+=("sqlite2:$c locks widened across nodes: a writer's RESERVED byte and another node's SHARED range conflict, so a reader beside a writer gets SQLITE_BUSY (Widening, in cache-coherence.md)")
done
for c in "pager1.test:pager1-28.*" "exists.test:exists-wal-*" "superlock.test:superlock-5.1.*"; do
	expected+=("sqlite2:$c WAL across nodes, which works from one node at a time only (What is not free)")
done
expected+=("sqlite2:multiplex2.test:multiplex-1.1.4 #128: a lock on the multiplex VFS's first file leaves the other node's pages of its other chunk files stale")
expected+=("sqlite:backup_ioerr.test:job runs past the hour each test file gets (1,515 s on the box's ext4)")

# mount-helper is the `mount` xfstests calls (put first in its PATH): a fuse.rock-solid mount of
# rock-solid:<volume> starts a client node serving it, after stopping the one that served the
# mount point before; any other mount goes to mount(8).
if [ "${1:-}" = mount-helper ]; then
	shift
	case " $* " in *" -t fuse.rock-solid "*) ;; *) exec /usr/bin/mount "$@" ;; esac
	args=()
	while [ $# -gt 0 ]; do
		case $1 in -t | -o) shift 2 ;; *) args+=("$1") && shift ;; esac
	done
	[ ${#args[@]} = 2 ] || { echo "posix.sh mount-helper: want rock-solid:<volume> <dir>, got ${args[*]}" >&2; exit 1; }
	. "$RS_POSIX_WORK/env"
	mount_volume "${args[0]#rock-solid:}" "${args[1]}"
	exit
fi

suites=${*:-pjdfstest fsx eof xfstests}
for s in $suites; do
	case $s in pjdfstest | fsx | eof | xfstests | sqlite | sqlitefull) ;; *) echo "posix.sh: unknown suite $s" >&2 && exit 2 ;; esac
done
src=${RS_POSIX_SRC:-$HOME/.cache/rock-solid/posix}
base=${RS_POSIX_BASE:-$HOME/posix}
# sqlite_patch patches SQLite's tree $1; a change to it rebuilds testfixture, cached by its text.
sqlite_patch() {
	sed -i 's/ -DSQLITE_NO_SYNC=1//' "$1/main.mk"
	# A test file that hangs fails after an hour, so the files after it still run.
	sed -i 's/"bash run.sh"/"timeout 3600 bash run.sh"/' "$1/test/testrunner.tcl"
	# testrunner keeps its database and log at $RS_SQLITE_RUNNER.db and .log, off the mount: a full
	# disk failing its own COMMIT would stop it.
	sed -i 's/\[file normalize testrunner\.\(db\|log\)\]/[file normalize $::env(RS_SQLITE_RUNNER).\1]/' "$1/test/testrunner.tcl"
	# A test's second process runs $RS_SQLITE_SECOND when it is set.
	sed -i 's/\[info nameofexec\]/[expr {[info exists ::env(RS_SQLITE_SECOND)] ? $::env(RS_SQLITE_SECOND) : [info nameofexec]}]/' \
		"$1/test/lock_common.tcl" "$1/test/lock4.test" "$1/test/lock6.test"
	! grep -q NO_SYNC "$1/main.mk" && grep -q "timeout 3600" "$1/test/testrunner.tcl" &&
		[ "$(grep -c RS_SQLITE_RUNNER "$1/test/testrunner.tcl")" = 2 ] &&
		[ "$(grep -l RS_SQLITE_SECOND "$1/test/lock_common.tcl" "$1/test/lock4.test" "$1/test/lock6.test" | wc -l)" = 3 ]
}
sqlite=$src/sqlite-$(declare -f sqlite_patch | sha256sum | cut -c1-12)/$(basename "$SQLITE_URL" .zip)
ops=${FSX_OPS:-20000}
seed=${FSX_SEED:-1}

# fetch clones commit $3 into $src/$2 once, from the first of the URLs $1 that has it.
fetch() {
	local u
	[ -e "$src/$2/.fetched-$3" ] && return
	rm -rf "${src:?}/$2" && mkdir -p "$src/$2"
	git -C "$src/$2" init -q
	for u in $1; do git -C "$src/$2" fetch -q --depth 1 "$u" "$3" && break; done
	git -C "$src/$2" rev-parse -q --verify FETCH_HEAD >/dev/null || { echo "posix.sh: no URL of $1 has $2's commit $3" >&2; exit 1; }
	git -C "$src/$2" checkout -q FETCH_HEAD
	touch "$src/$2/.fetched-$3"
}
build() {
	mkdir -p "$src"
	case " $suites " in *" pjdfstest "*)
		fetch "$PJDFSTEST_URL" pjdfstest "$PJDFSTEST_SHA"
		[ -x "$src/pjdfstest/pjdfstest" ] || (cd "$src/pjdfstest" && autoreconf -ifs && ./configure -q && make -s pjdfstest) ;;
	esac
	case " $suites " in *" fsx "* | *" xfstests "*)
		fetch "$XFSTESTS_URL" xfstests "$XFSTESTS_SHA"
		[ -x "$src/xfstests/ltp/fsx" ] || make -C "$src/xfstests" -s -j"$(nproc)" >"$src/xfstests.build.log" 2>&1 ||
			{ tail -40 "$src/xfstests.build.log"; exit 1; } ;;
	esac
	case " $suites " in *" sqlite"*)
		[ -x "$sqlite/build/testfixture" ] || {
			local d=${sqlite%/*}
			rm -rf "$d" && mkdir -p "$d"
			curl -sfL -o "$d/src.zip" "$SQLITE_URL"
			[ "$(openssl dgst -sha3-256 -r "$d/src.zip" | cut -d' ' -f1)" = "$SQLITE_SHA3" ] ||
				{ echo "posix.sh: $SQLITE_URL is not the pinned release" >&2; exit 1; }
			unzip -q -d "$d" "$d/src.zip"
			sqlite_patch "$sqlite" || { echo "posix.sh: the SQLite tree no longer takes its patches" >&2; exit 1; }
			mkdir "$sqlite/build"
			(cd "$sqlite/build" && ../configure --with-tcl=/usr/lib/tcl8.6 && make -j"$(nproc)" testfixture) >"$src/sqlite.build.log" 2>&1 ||
				{ tail -40 "$src/sqlite.build.log"; exit 1; }
		} ;;
	esac
}

mkdir -p "$base"
work=$(mktemp -d "$base/run.XXXXXX")
chmod 755 "$work"
# keep saves what explains a failure to $kept, outside $work: the operator's views of the cluster,
# a support bundle of every node's facts, rings and recorder, then each daemon's goroutines, which
# SIGQUIT prints to its log as it ends, and the logs.
keep() {
	[ -e "$work/admins" ] && [ ! -e "$work/kept" ] || return 0
	. "$work/env"
	local kept
	kept=$(mktemp -d "$base/kept.XXXXXX")
	echo "$kept" >"$work/kept"
	echo "posix.sh: keeping the cluster's state in $kept"
	local nodes
	nodes=$(paste -s -d, "$work/admins")
	"$rs" status -nodes "$nodes" -kubectl none >"$kept/status.txt" 2>&1 || true
	"$rs" facts --diff -nodes "$nodes" -kubectl none >"$kept/facts-diff.txt" 2>&1 || true
	while read -r a; do "$rs" facts "$a" >"$kept/facts-${a##*:}.json" 2>&1 || true; done <"$work/admins"
	"$rs" support-bundle -nodes "$nodes" -kubectl none -no-redact -since 2h -o "$kept/bundle.tar.gz" >"$kept/bundle.txt" 2>&1 || true
	signal QUIT
	signal CONT
	sleep 2
	cp "$work"/*.log "$work"/*.out "$kept/" 2>/dev/null || true
	sudo chown -R "$(id -u)" "$kept"
}
# signal sends $1 to every daemon the run started.
signal() {
	for p in "$work"/pids/*; do [ -e "$p" ] && sudo kill -"$1" "$(cat "$p")" 2>/dev/null || true; done
}
# abort ends the FUSE connection of every mount under $work, so a request no daemon answers fails
# rather than holding its caller in the kernel.
abort() {
	awk -v w="$work/" 'index($5, w) == 1 {i = 7; while ($i != "-") i++; if ($(i + 1) ~ /^fuse/) {split($3, d, ":"); print d[2]}}' /proc/self/mountinfo |
		while read -r c; do echo 1 | sudo tee "/sys/fs/fuse/connections/$c/abort" >/dev/null || true; done
}
cleanup() {
	local rc=$?
	trap '' INT TERM
	if [ -e "$work/kept" ]; then
		wait "$watchdog" || true
	elif [ -n "$watchdog" ]; then
		# Its sleep outlives the subshell and holds what the run inherited, the heavy lock among them.
		pkill -P "$watchdog" 2>/dev/null || true
		kill "$watchdog" 2>/dev/null || true
	fi
	[ "$rc" = 0 ] || keep
	abort
	# What still works in the run's directories, such as a suite's test processes, ends with it.
	for p in /proc/[0-9]*; do
		case $(sudo readlink "$p/cwd" 2>/dev/null) in "$work"/*) sudo kill -KILL "${p#/proc/}" 2>/dev/null || true ;; esac
	done
	# A stopped daemon takes its SIGTERM only once continued, and one that ignores it ends by SIGKILL.
	signal TERM
	signal CONT
	sleep 2
	signal KILL
	awk -v w="$work/" 'index($5, w) == 1 {print $5}' /proc/self/mountinfo | sort -r | while read -r m; do sudo umount -l "$m" || true; done
	sudo rm -rf "$work"
}
watchdog= failed=()
trap cleanup EXIT
trap 'exit 130' INT TERM
# The watchdog ends a run past RS_POSIX_MINUTES: it keeps the cluster's state and aborts the mounts,
# so no call stays waiting on an unanswered request.
minutes=40
case " $suites " in *" sqlite "*) minutes=$((minutes + 110)) ;; esac
case " $suites " in *" sqlitefull "*) minutes=$((minutes + 320)) ;; esac
minutes=${RS_POSIX_MINUTES:-$minutes}
(sleep $((minutes * 60)) >/dev/null 2>&1 && echo "posix.sh: still running after $minutes minutes" && keep && abort && kill -TERM $$) &
watchdog=$!

build
go build -o "$work/rock-solid" ./cmd/rock-solid
port=$((10000 + RANDOM % 20000))
mkdir "$work/pids"
cat >"$work/env" <<EOF
rs=$work/rock-solid
work=$work
ctl=1=127.0.0.1:$port
storage=2=127.0.0.1:$((port + 2))
port=$port
# mount_volume serves volume \$1 at \$2 from a new client node, once the node serving \$2 before stopped.
mount_volume() {
	local key=\$(echo "\$2" | tr / _) id
	[ ! -e "\$work/pids/\$key" ] || { kill "\$(cat "\$work/pids/\$key")" 2>/dev/null || true; }
	id=\$(( \$(ls "\$work" | grep -c '^node-') + 10 ))
	echo 127.0.0.1:\$((port + 1000 + id)) >>"\$work/admins"
	setsid "\$rs" node -node \$id -admin 127.0.0.1:\$((port + 1000 + id)) -role client -ctl "\$ctl" -listen 127.0.0.1:\$((port + 2 * id)) -peers "\$storage" \\
		-mount "\$1:\$2" -recorder "\$work/recorder-\$id" >"\$work/node-\$id.log" 2>&1 </dev/null &
	echo \$! >"\$work/pids/\$key"
	for _ in \$(seq 60); do mountpoint -q "\$2" && return; sleep 1; done
	tail -30 "\$work/node-\$id.log" >&2
	return 1
}
EOF
. "$work/env"
disk=(fallocate -l 4G)
# Sparse, so it costs room only as the store writes it; a full run fills nearly all of it, which a
# hosted runner (about 87 GB free) holds.
case " $suites " in *" sqlitefull "*) disk=(truncate -s 32G) ;; esac
"${disk[@]}" "$work/dev"
printf '127.0.0.1:%d\n' $((port + 1001)) $((port + 1002)) >"$work/admins"
start() { sudo bash -c 'echo $$ >"$0" && exec "$@"' "$work/pids/$1" "${@:2}"; }
start ctl "$rs" ctl -node 1 -admin 127.0.0.1:$((port + 1001)) -voters "$ctl" -disk "$work/ctl-disk" -format -disk-bytes $((512 << 20)) -max-replay-bytes $((64 << 20)) -recorder "$work/recorder-1" >"$work/ctl.log" 2>&1 &
start storage "$rs" node -node 2 -admin 127.0.0.1:$((port + 1002)) -ctl "$ctl" -listen "${storage#2=}" -device "$work/dev" -recorder "$work/recorder-2" >"$work/node-2.log" 2>&1 &
until "$rs" pool 1 -ctl "$ctl" -replicas 1 -min-live 1 -failure-domain disk -pg-count 8 -timeout 5s >/dev/null; do sleep 1; done
# A volume's size caps its files' logical sizes, sparse or not: pjdfstest truncates a file to ~0.9 PiB
# (truncate/12.t) and writes past 2 GiB (open/25.t), so the volumes are 8 PiB over the 4 GiB disk.
for v in 1 2 3; do
	"$rs" volume create -pool 1 -size $((1 << 53)) -ctl "$ctl" -peers "$storage" -timeout 60s
done
smount() { sudo bash -c '. "$1/env"; mount_volume "$2" "$3"' _ "$work" "$@"; }

# case records one result: suite:case and whether it passed. An entry of `expected` names one case, or
# a glob of them.
case_result() {
	local listed= e
	for e in "${expected[@]}"; do [[ $1 != ${e%% *} ]] || listed=$e; done
	case $2${listed:+1} in
	fail) failed+=("$1") ;;
	pass1) [[ ${listed#* } == "may pass"* ]] && echo "passed, listed as $listed" || failed+=("$1 (listed as expected to fail, passed)") ;;
	fail1) echo "expected failure: $listed" ;;
	esac
}

run_pjdfstest() {
	echo "== pjdfstest"
	local mnt=$work/pjd out
	mkdir "$mnt"
	smount 1 "$mnt"
	sudo mkdir "$mnt/pjd"
	for t in $(cd "$src/pjdfstest/tests" && find . -name '*.t' | sort); do
		t=${t#./}
		out=$(cd "$mnt/pjd" && sudo sh "$src/pjdfstest/tests/$t" 2>&1) || true
		local plan n r k
		plan=$(sed -n 's/^1\.\.\([0-9]*\).*/\1/p' <<<"$out" | head -1)
		n=$(grep -cE '^(not )?ok [0-9]+' <<<"$out" || true)
		while read -r r k; do
			case_result "pjdfstest:$t:$k" "$r"
		done < <(sed -n 's/^ok \([0-9]*\).*/pass \1/p; s/^not ok \([0-9]*\).*/fail \1/p' <<<"$out")
		[ -n "$plan" ] && [ "$plan" = "$n" ] || case_result "pjdfstest:$t:plan" fail
		! grep -q '^not ok' <<<"$out" || grep -B2 '^not ok' <<<"$out" | sed "s|^|$t: |"
	done
	sudo umount "$mnt"
}

run_fsx() {
	local fsx=$src/xfstests/ltp/fsx a=$work/fsx-a b=$work/fsx-b pids=() i
	echo "== fsx, one client: -e 1, mapped reads and writes, $ops operations, seed $seed (FSX_SEED replays it)"
	mkdir "$a" "$b"
	smount 1 "$a"
	smount 1 "$b"
	sudo mkdir "$a/fsx"
	if sudo "$fsx" ${FSX_ARGS:--q} -e 1 -N "$ops" -S "$seed" -P "$work" "$a/fsx/one" >"$work/fsx-one.out" 2>&1; then
		case_result fsx:one pass
	else
		tail -60 "$work/fsx-one.out"
		case_result fsx:one fail
	fi
	echo "== fsx, four clients on two nodes, each its own file, closing and reopening: -e 1 -c 40"
	for i in 1 2 3 4; do
		local m=$a
		[ $((i % 2)) = 0 ] && m=$b
		sudo "$fsx" -q -e 1 -c 40 -N "$ops" -S $((seed + i)) -P "$work" "$m/fsx/many$i" >"$work/fsx-many$i.out" 2>&1 &
		pids+=($!)
	done
	for i in 1 2 3 4; do
		if wait "${pids[i - 1]}"; then
			case_result "fsx:many$i" pass
		else
			tail -60 "$work/fsx-many$i.out"
			case_result "fsx:many$i" fail
		fi
	done
	sudo umount "$a" "$b"
}

run_eof() {
	echo "== eof: an extending write after mapped writes past the end, the mapping held"
	local mnt=$work/eof
	gcc -O2 -Wall -o "$work/posix-eof" "$root/scripts/posix-eof.c"
	mkdir "$mnt"
	smount 1 "$mnt"
	sudo mkdir "$mnt/eof"
	local rc=0
	sudo "$work/posix-eof" "$mnt/eof" >"$work/eof.out" 2>&1 || rc=$?
	tail -20 "$work/eof.out"
	case $rc in
	0) case_result eof pass ;;
	1) case_result eof fail ;;
	*) echo "posix-eof exited $rc before it read every gap" >&2; exit 1 ;;
	esac
	sudo umount "$mnt"
}

run_xfstests() {
	echo "== xfstests generic/029 generic/030"
	mkdir -p "$work/bin" "$work/test" "$work/scratch"
	printf '#!/bin/sh\nRS_POSIX_WORK=%s exec %s mount-helper "$@"\n' "$work" "$root/scripts/posix.sh" >"$work/bin/mount"
	# xfstests' fuse type wants df to name the type fuse, where the kernel says fuse.<subtype>.
	printf '#!/bin/bash\nset -o pipefail\n/usr/bin/df "$@" | sed "s/ fuse\\.rock-solid / fuse /"\n' >"$work/bin/df"
	chmod +x "$work/bin/mount" "$work/bin/df"
	cat >"$src/xfstests/local.config" <<EOF
export FSTYP=fuse
export FUSE_SUBTYP=.rock-solid
export TEST_DEV=rock-solid:2
export TEST_DIR=$work/test
export SCRATCH_DEV=rock-solid:3
export SCRATCH_MNT=$work/scratch
export RESULT_BASE=$work/xfstests-results
EOF
	local t
	sudo env PATH="$work/bin:$PATH" bash -c 'cd "$1" && ./check generic/029 generic/030' _ "$src/xfstests" | tee "$work/xfstests.out" || true
	for t in generic/029 generic/030; do
		if grep -q "^Failures:.*$t\|^Not run:.*$t" "$work/xfstests.out" || ! grep -q "^Passed all\|^Ran:.*$t" "$work/xfstests.out"; then
			sudo cat "$work/xfstests-results/$t.out.bad" 2>/dev/null | head -60 || true
			case_result "xfstests:$t" fail
		else
			case_result "xfstests:$t" pass
		fi
	done
}

# sqlite_suite runs SQLite's testrunner in a new directory $1 with arguments $3..., then records each
# failed case of a test file it ran as $2:<file>:<case>, and $2:<file>:job when the file ended without
# its summary, and keeps each failed file's output in $work/sqlite-<dir>-failed.out. A run whose
# results cannot be read, or that ran no test file, fails as $2:results.
sqlite_suite() {
	local dir=$1 key=$2 name=${1##*/} r k f ran=" " fails=() e
	local out=$work/sqlite-$name.out runner=$work/testrunner-$name
	shift 2
	sudo install -d -o "$(id -u)" "$dir"
	# In the background, so that the watchdog's SIGTERM ends the wait at once.
	(cd "$dir" && RS_SQLITE_RUNNER=$runner exec "$sqlite/build/testfixture" "$sqlite/test/testrunner.tcl" --jobs "${RS_SQLITE_JOBS:-4}" "$@") >"$out" 2>&1 &
	wait $! || true
	tail -n 3 "$out"
	cat >"$work/sqlite-results.tcl" <<'EOF'
sqlite3 db [lindex $argv 0] -create 0
set log [open [lindex $argv 1] w]
db eval {SELECT displayname, state, output FROM jobs WHERE displaytype = 'tcl'} {
	set f [file tail [lindex $displayname end]]
	puts "ran $f"
	if {$state eq "done"} continue
	puts $log "== $displayname: $state\n$output"
	if {[regexp {!Failures on these tests:([^\n]*)} $output -> cases]} {
		foreach c $cases { puts "fail $f:$c" }
	} else {
		foreach {m c} [regexp -all -inline -line {^! (\S+) expected:} $output] { puts "fail $f:$c" }
		puts "fail $f:job"
	}
}
close $log
EOF
	"$sqlite/build/testfixture" "$work/sqlite-results.tcl" "$runner.db" "${out%.out}-failed.out" >"$work/sqlite-$name.results" ||
		{ cat "$work/sqlite-$name.results"; case_result "$key:results" fail; }
	while read -r r k; do
		case $r in
		ran) ran+="$k " ;;
		fail)
			case_result "$key:$k" fail
			fails+=("$key:$k")
			;;
		esac
	done <"$work/sqlite-$name.results"
	[ "$ran" != " " ] || { echo "posix.sh: testrunner ran no test file"; case_result "$key:results" fail; }
	for e in "${expected[@]}"; do
		k=${e%% *} f=${e#"$key":}
		f=${f%%:*}
		[ "${k#"$key":}" != "$k" ] && [[ $ran == *" $f "* ]] || continue
		for r in ${fails[@]+"${fails[@]}"}; do [[ $r != $k ]] || continue 2; done
		case_result "$k" pass
	done
}

# The test files that start a second process, through lock_common.tcl, lock4's or lock6's, with a
# database in rollback-journal mode in some of their cases. Left out: those whose every multi-process
# case runs WAL (busy2, external_reader, rowallock, the wal* files), and mmap1 and mmap4, whose
# processes read through mappings another node's writes never refresh (Mapped pages, in
# cache-coherence.md).
SQLITE_TWONODE="exists lock2 lock4 lock6 multiplex2 pager1 savepoint schema3 shared2 shared9 superlock syscall tkt-5d863f876e tkt-fc62af4523 unixexcl"

run_sqlite() {
	local a=$work/sqlite-a b=$work/sqlite-b f files=()
	mkdir "$a" "$b"
	smount 1 "$a"
	smount 1 "$b"
	echo "== sqlite veryquick, one node"
	sqlite_suite "$a/veryquick" sqlite veryquick
	echo "== sqlite files with a second process in rollback-journal mode, each second process on the other node"
	# Tier 1 keeps a directory's entry for its timeout, so a directory the test made again on A can
	# still be the old one on B for that long: the wrapper waits until B's is A's.
	cat >"$work/sqlite-second" <<EOF
#!/bin/sh
d=\$(pwd -P)
b="$b\${d#"$a"}"
for _ in \$(seq 50); do [ "\$(stat -c %i "\$b")" = "\$(stat -c %i "\$d")" ] && break; sleep 0.1; done
cd "\$b" && exec "$sqlite/build/testfixture" "\$@"
EOF
	chmod +x "$work/sqlite-second"
	for f in $SQLITE_TWONODE; do files+=("/$f.test"); done
	RS_SQLITE_SECOND=$work/sqlite-second sqlite_suite "$a/twonode" sqlite2 full "${files[@]}"
	sudo umount "$a" "$b"
}

# The test files of `full` that took 10 minutes or more each on the box's mount.
SQLITE_SLOW="backup_ioerr sortfault tempfault savepoint6 walcrash2 trans2 walthread walslow sort3 bigsort"

# run_sqlitefull runs `full`, or with RS_SQLITE_SHARD=k/n its k-th of n shards: the slow files dealt out
# in turn, then the others in testrunner's order.
run_sqlitefull() {
	local a=$work/sqlite-full files=() f i=0 k n
	if [ -n "${RS_SQLITE_SHARD:-}" ]; then
		k=${RS_SQLITE_SHARD%/*} n=${RS_SQLITE_SHARD#*/}
		for f in $SQLITE_SLOW; do [ $((i++ % n + 1)) != "$k" ] || files+=("/$f.test\$"); done
		(cd "$work" && RS_SQLITE_RUNNER=$work/dryrun exec "$sqlite/build/testfixture" "$sqlite/test/testrunner.tcl" --dryrun full >/dev/null)
		i=0
		while read -r f; do
			f=${f##*/}
			[[ " $SQLITE_SLOW " != *" ${f%.test} "* ]] || continue
			[ $((i++ % n + 1)) != "$k" ] || files+=("/$f\$")
		done < <(awk '/\.test$/ {print $NF}' "$work/dryrun.log")
		echo "== sqlite full, shard $k of $n: ${#files[@]} test files, one node"
	else
		echo "== sqlite full, one node"
	fi
	mkdir "$a"
	smount 1 "$a"
	# shellcheck disable=SC2086 # RS_SQLITE_FILES is a list of patterns.
	sqlite_suite "$a/full" sqlite full ${RS_SQLITE_FILES:-} ${files[@]+"${files[@]}"}
	sudo umount "$a"
}

# Each suite runs under set -e, so a step that fails, such as a mount that never came up, ends the run.
for s in $suites; do
	"run_$s"
	echo "   $s done at ${SECONDS} s"
done
if [ ${#failed[@]} -gt 0 ]; then
	printf 'FAILED: %s\n' "${failed[@]}"
	exit 1
fi
echo "== posix suites passed: $suites"
