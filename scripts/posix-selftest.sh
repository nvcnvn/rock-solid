#!/bin/bash
# posix-selftest.sh: scripts/posix.sh must fail a run whose suites did not really run on a mount.
# Needs what posix.sh needs (Linux, root through sudo, /dev/fuse) but no suite sources: each case
# gives posix.sh a stub pjdfstest. Takes a few minutes.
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

[ "$failed" = 0 ] && echo "posix-selftest: posix.sh failed every run"
exit "$failed"
