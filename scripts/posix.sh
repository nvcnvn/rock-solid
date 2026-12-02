#!/bin/bash
# posix.sh [pjdfstest] [fsx] [eof] [xfstests]: the POSIX and fsx suites over real FUSE mounts, on Linux
# as root through sudo (all of them when none is named). One `rock-solid ctl` and one storage node over a
# file-backed disk; each mount is served by a client node of its own. The suites are fetched at
# their pinned commits into $RS_POSIX_SRC (default $HOME/.cache/rock-solid/posix) and built there;
# building needs autoconf, make, gcc and xfstests' libraries (.github/workflows/posix.yml installs
# them). Everything else lives in a fresh directory under $RS_POSIX_BASE (default $HOME/posix),
# unmounted and removed on exit; a failed run first keeps the cluster's state in $RS_POSIX_BASE/kept.*.
# FSX_OPS sets each fsx run's operations, FSX_SEED their first seed (default 1) and FSX_ARGS the
# one-client run's output flags (default -q). `eof` is scripts/posix-eof.c.
#
# A failure the run accepts is listed in `expected` below with why: the pjdfstest cases pjdfstest
# itself marks `# TODO` on Linux, whose result the kernel decides, and `eof`, an open question. Any
# other failure, a `# TODO` included, or a listed one that passes, fails the run.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD

PJDFSTEST_URL=https://github.com/pjd/pjdfstest.git
PJDFSTEST_SHA=85a8aea9e685999ef0540392fd80535f873d7ff7
XFSTESTS_URL=https://git.kernel.org/pub/scm/fs/xfs/xfstests-dev.git
XFSTESTS_SHA=d07dca72d2455f4ba8c660ad4c008541ccccb707

# expected: suite:case, then why its failure is accepted.
expected=()
for n in 650 654 665 666 671 672 686 690; do
	expected+=("pjdfstest:chown/00.t:$n pjdfstest's Linux TODO: Linux keeps a directory's SUID and SGID bits on chown")
done
for n in 1054 1058 1064 1069 1073 1079 1084 1088 1094 1099 1103 1109 1114 1118 1124 1129 1133 1139 1144; do
	expected+=("pjdfstest:chown/00.t:$n pjdfstest's Linux TODO: POSIX lets chown to -1 and -1 leave the times")
done
expected+=("eof the roadmap's open question on an extending write after mapped writes past the end")
expected+=("pjdfstest:unlink/08.t:2 pjdfstest's Linux TODO: Linux's unlink of a directory fails with EISDIR, not EPERM")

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
	case $s in pjdfstest | fsx | eof | xfstests) ;; *) echo "posix.sh: unknown suite $s" >&2 && exit 2 ;; esac
done
src=${RS_POSIX_SRC:-$HOME/.cache/rock-solid/posix}
base=${RS_POSIX_BASE:-$HOME/posix}
ops=${FSX_OPS:-20000}
seed=${FSX_SEED:-1}

# fetch clones $1 at commit $3 into $src/$2 once.
fetch() {
	[ -e "$src/$2/.fetched-$3" ] && return
	rm -rf "${src:?}/$2" && mkdir -p "$src/$2"
	git -C "$src/$2" init -q
	git -C "$src/$2" fetch -q --depth 1 "$1" "$3"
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
# The watchdog ends a run past RS_POSIX_MINUTES (default 40): it keeps the cluster's state and
# aborts the mounts, so no call stays waiting on an unanswered request.
minutes=${RS_POSIX_MINUTES:-40}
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
fallocate -l 4G "$work/dev"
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

# case records one result: suite:case and whether it passed.
case_result() {
	local listed= e
	for e in "${expected[@]}"; do [ "${e%% *}" != "$1" ] || listed=$e; done
	case $2${listed:+1} in
	fail) failed+=("$1") ;;
	pass1) failed+=("$1 (listed as expected to fail, passed)") ;;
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
