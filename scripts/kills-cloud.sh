#!/bin/bash
# kills-cloud.sh [rounds]: temporary, one pgbench-kills run on a throwaway Linux machine, as root there: installs
# PostgreSQL 18 (the distribution's, 16 or later, when apt.postgresql.org cannot be reached), makes the user rsrun, as
# PostgreSQL refuses root, and runs the suite as that user from a copy of HEAD, no failure excused.
set -euo pipefail
cd "$(dirname "$0")/.."
export DEBIAN_FRONTEND=noninteractive
apt-get update -q >/dev/null
apt-get install -yq sudo strace fuse3 xfsprogs git curl ca-certificates postgresql-common python3 >/dev/null
/usr/share/postgresql-common/pgdg/apt.postgresql.org.sh -y >/dev/null 2>&1 && apt-get install -yq postgresql-18 >/dev/null || apt-get install -yq postgresql >/dev/null
[ ! -e /dev/vmclock0 ] || chmod a+r /dev/vmclock0
echo "kills-cloud: $(git rev-parse --short HEAD), kernel $(uname -r), $(nproc) cpus, io_uring_disabled $(cat /proc/sys/kernel/io_uring_disabled 2>/dev/null || echo unknown), $(find /usr/lib/postgresql/*/bin -name initdb | sort -V | tail -1 | xargs -I{} {} --version)"
[ -c /dev/fuse ] || { echo "kills-cloud: no /dev/fuse" >&2; exit 2; }
id rsrun >/dev/null 2>&1 || useradd -m rsrun
echo 'rsrun ALL=(ALL) NOPASSWD: ALL' >/etc/sudoers.d/rsrun
rm -rf /home/rsrun/repo && mkdir /home/rsrun/repo
git archive HEAD | tar -x -C /home/rsrun/repo
sed -i '/^expected+=("[a-z]*-kills:/d' /home/rsrun/repo/scripts/posix.sh
chown -R rsrun: /home/rsrun/repo
gobin=$(dirname "$(readlink -f "$(command -v go)")")
exec sudo -u rsrun -H env PATH="$gobin:$PATH" KILLS_ROUNDS="${1:-2}" KILLS_STRACE="${KILLS_STRACE:-}" KILLS_KEEP=1 RS_POSIX_MINUTES=60 RS_POSIX_BASE=/home/rsrun/pk \
	bash -c 'cd ~/repo && exec scripts/posix.sh pgbench-kills'
