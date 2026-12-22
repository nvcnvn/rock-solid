#!/bin/bash
# posix-selftest.sh: scripts/posix.sh must fail a run whose suites did not really run on a mount, and
# pass eof's either way.
# Needs what posix.sh needs (Linux, root through sudo, /dev/fuse) but no suite sources: each case
# gives posix.sh a stub pjdfstest, but for the SQLite case, which builds SQLite into posix.sh's usual
# cache once (tcl-dev and unzip). Takes a few minutes.
set -euo pipefail
cd "$(dirname "$0")/.."
root=$PWD
t=$(mktemp -d)
trap 'sudo rm -rf "$t"' EXIT
sha=$(sed -n 's/^PJDFSTEST_SHA=//p' scripts/posix.sh)

# stub $1: a pjdfstest tree whose only test is the shell script on stdin.
stub() {
	rm -rf "$t/src" && mkdir -p "$t/src/pjdfstest/tests/x"
	touch "$t/src/pjdfstest/.fetched-$sha"
	printf '#!/bin/sh\n' >"$t/src/pjdfstest/pjdfstest" && chmod +x "$t/src/pjdfstest/pjdfstest"
	cat >"$t/src/pjdfstest/tests/x/00.t"
}

# run $1 posix.sh in tree $2 on suite $3 and require it to fail.
run() {
	local rc=0
	(cd "$2" && RS_POSIX_SRC=$t/src RS_POSIX_BASE=$t/base RS_POSIX_MINUTES=15 scripts/posix.sh "${3:-pjdfstest}") || rc=$?
	[ "$rc" != 0 ] || { echo "posix-selftest FAIL: $1: posix.sh passed" >&2; failed=1; }
}

failed=0
mkdir "$t/base"

# The daemon never mounts, so every test would run on the runner's own disk.
stub <<'EOF'
echo 1..1
echo ok 1
EOF
mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
sed -i 's|^func (m \*mount) attach(ctx \*core.Context) error {|&\n\treturn errors.New("planted: mount refused")|' "$t/repo/cmd/rock-solid/mount_linux.go"
run "a mount that never comes up" "$t/repo"

# A test that dies before it prints a plan.
stub <<'EOF'
exit 1
EOF
run "a test that printed nothing" "$root"

# A suite name posix.sh has no function for.
run "an unknown suite" "$root" nosuchsuite

# A run that passes closes its output when it ends, not when its watchdog's sleep would have run
# out: a caller reading the pipe (boxrun's ssh, tee, $(...)) waits for that.
stub <<'EOF2'
echo 1..1
echo ok 1
EOF2
start=$SECONDS
(cd "$root" && RS_POSIX_SRC=$t/src RS_POSIX_BASE=$t/base RS_POSIX_MINUTES=4 scripts/posix.sh pjdfstest | cat >/dev/null)
[ $((SECONDS - start)) -lt 200 ] || { echo "posix-selftest FAIL: a passing run held its output open for $((SECONDS - start)) s" >&2; failed=1; }

# A run past its time limit with a stopped client node ends that node too.
stub <<EOF
m=\$(dirname "\$PWD")
p=\$(cat "\$(dirname "\$m")/pids/\$(echo "\$m" | tr / _)")
echo "\$p" >"$t/stopped"
kill -STOP "\$p"
touch x
EOF
(cd "$root" && RS_POSIX_SRC=$t/src RS_POSIX_BASE=$t/base RS_POSIX_MINUTES=1 scripts/posix.sh pjdfstest) || true
p=$(cat "$t/stopped")
if sudo kill -0 "$p" 2>/dev/null; then
	echo "posix-selftest FAIL: the stopped node $p outlived the run" >&2
	failed=1
	sudo kill -KILL "$p"
fi

# posix-eof dies on an error of its own (exit 2) before it reads a gap: not the listed failure.
rm -rf "$t/repo" && mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
sed -i 's|^\tint n = 0;|&\n\tdie("planted: mmap");|' "$t/repo/scripts/posix-eof.c"
run "an eof run that never read a gap" "$t/repo" eof

# eof, listed "may pass", passes the run whether posix-eof finds a gap holding mapped bytes (exit 1) or not (0).
for rc in 0 1; do
	rm -rf "$t/repo" && mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
	sed -i "s|^\tint n = 0;|&\n\treturn $rc;|" "$t/repo/scripts/posix-eof.c"
	(cd "$t/repo" && RS_POSIX_SRC=$t/src RS_POSIX_BASE=$t/base RS_POSIX_MINUTES=15 scripts/posix.sh eof) ||
		{ echo "posix-selftest FAIL: an eof run whose posix-eof exits $rc: posix.sh failed" >&2; failed=1; }
done

# A tool posix-tools.py cannot find fails the run.
rm -rf "$t/repo" && mkdir "$t/repo" && git archive HEAD | tar -x -C "$t/repo"
sed -i 's|"rsync", "-t"|"nosuchtool", "-t"|' "$t/repo/scripts/posix-tools.py"
run "a tools run with a tool missing" "$t/repo" tools

# fetch takes the pinned commit from the next URL when one fails, as git.kernel.org did on 12-09.
(
	src=$t/fetch
	eval "$(sed -n '/^fetch() {/,/^}/p' scripts/posix.sh)"
	xsha=$(sed -n 's/^XFSTESTS_SHA=//p' scripts/posix.sh)
	fetch "file://$t/nosuchrepo $(sed -n 's/^XFSTESTS_URL="\([^ ]*\) .*/\1/p' scripts/posix.sh)" xfstests "$xsha" 2>/dev/null
	[ "$(git -C "$src/xfstests" rev-parse HEAD)" = "$xsha" ]
) || { echo "posix-selftest FAIL: fetch did not fall back to the next URL" >&2; failed=1; }

# A SQLite run whose testrunner ran no test file.
rc=0
(cd "$root" && RS_POSIX_BASE=$t/base RS_POSIX_MINUTES=15 RS_SQLITE_FILES=nosuchtestfile scripts/posix.sh sqlitefull) || rc=$?
[ "$rc" != 0 ] || { echo "posix-selftest FAIL: a SQLite run of no test file: posix.sh passed" >&2; failed=1; }

[ "$failed" = 0 ] && echo "posix-selftest: posix.sh failed every run"
exit "$failed"
