#!/bin/bash
# cloud-setup.sh [--docker]: puts what a new cloud machine lacks in place, before work: the clone's whole history and the refs of main and the cloud/
# branches, the system tools (iproute2, shellcheck, GNU time, jq), Go's modules and the toolchain of go.mod, the TLA+ jar and lint's pinned tools;
# with --docker, a running dockerd. It needs root, takes under 5 minutes, and seconds when run again, as it does only what is missing. As an environment's setup
# script, which runs in the folder that holds the checkout and stops the session from starting when it fails:
#   if [ -d rock-solid ]; then rock-solid/scripts/dev/cloud-setup.sh || true; fi
# Every step runs though another failed; the last lines say what each took, and the exit is 1 if one failed. A step's output is shown when it fails.
set -uo pipefail
docker=
case ${1:-} in '') ;; --docker) docker=1 ;; *) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit 2 ;; esac
[ "$(uname)" = Linux ] && [ "$(id -u)" = 0 ] || { echo "cloud-setup: for a cloud session's machine: Linux, as root" >&2; exit 2; }
cd "$(dirname "$0")/../.." || exit
export HOME=${HOME:-/root}
t=$(mktemp -d)
trap 'rm -rf "$t"' EXIT

history() {
	[ "$(git rev-parse --is-shallow-repository)" = false ] || git fetch -q --unshallow origin || return
	git fetch -q origin '+refs/heads/main:refs/remotes/origin/main' '+refs/heads/cloud/*:refs/remotes/origin/cloud/*'
}
system() {
	local want=() p
	for p in ip:iproute2 jq:jq xz:xz-utils perl:perl java:openjdk-17-jre-headless; do
		command -v "${p%%:*}" >/dev/null || want+=("${p#*:}")
	done
	[ -x /usr/bin/time ] || want+=(time)
	[ -z "$docker" ] || command -v dockerd >/dev/null || want+=(docker.io)
	[ ${#want[@]} -gt 0 ] || return 0
	export DEBIAN_FRONTEND=noninteractive
	# One repository of the image that does not answer fails the update, though the others brought what is wanted.
	apt-get update -q || true
	apt-get install -qy --no-install-recommends "${want[@]}"
}
modules() {
	GOTOOLCHAIN=$(sed -n 's/^toolchain //p' go.mod) go mod download && go build ./... && (cd third_party/raft && go mod download)
}
# Ubuntu 24.04's shellcheck, 0.9.0, calls a function defined further down an error in scripts that later ones pass.
shellcheck_new() {
	local v=0.11.0 sum=8c3be12b05d5c177a04c29e3c78ce89ac86f1595681cab149b65b97c4e227198
	[ "$(shellcheck --version 2>/dev/null | sed -n 's/^version: //p')" != $v ] || return 0
	curl -fsSL --retry 3 -o "$t/sc.tar.xz" "https://github.com/koalaman/shellcheck/releases/download/v$v/shellcheck-v$v.linux.x86_64.tar.xz" &&
		echo "$sum  $t/sc.tar.xz" | sha256sum -c - && tar xJf "$t/sc.tar.xz" -C "$t" && install -m 755 "$t/shellcheck-v$v/shellcheck" /usr/local/bin/
}
jar() { scripts/models-fetch.sh; }
tools() { scripts/lint.sh --tools; }
dockerd_up() {
	docker info >/dev/null 2>&1 && return
	nohup setsid dockerd >/var/log/dockerd.log 2>&1 </dev/null &
	for _ in $(seq 30); do docker info >/dev/null 2>&1 && return; sleep 1; done
	tail -20 /var/log/dockerd.log
	return 1
}

# step NAME: one step in the background, its output and "exit seconds" in files of its name.
step() { { s=$SECONDS rc=0; "$1" >"$t/$1.log" 2>&1 || rc=$?; echo "$rc $((SECONDS - s))" >"$t/$1.rc"; } & }
step history; step system; step shellcheck_new; step jar
{ step modules; wait; step tools; wait; } & # the tools share the module and build caches with the modules' build
wait
[ -z "$docker" ] || { step dockerd_up; wait; }
bad=0
for n in history system shellcheck_new modules jar tools ${docker:+dockerd_up}; do
	read -r rc secs <"$t/$n.rc" || rc='?' secs='?'
	[ "$rc" = 0 ] || { bad=1; tail -20 "$t/$n.log" >&2; }
	printf 'cloud-setup: %-14s %4s s  %s\n' "$n" "$secs" "$([ "$rc" = 0 ] && echo ok || echo "FAILED, exit $rc")"
done
echo "cloud-setup: $SECONDS s; $(nproc) cpu, $(awk '$1 == "MemTotal:" { print int($2 / 1048576) }' /proc/meminfo) GB, $(df -Ph . | awk 'NR == 2 { print $4 }') disk free"
exit $bad
