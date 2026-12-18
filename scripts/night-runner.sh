#!/bin/bash
# Sets up a lent Ubuntu machine as the night lane's GitHub runner (sweep-night.yml): a user of its
# own with no sudo, the runner registered with the label `night`, and a service that runs it only
# from 19:00 to 07:00 local time on weekdays and all weekend, capped below the machine's memory and CPUs. Run once, as root, with
# a registration token from the repository's Settings → Actions → Runners → New self-hosted runner:
#   sudo scripts/night-runner.sh <token> [memory-max, default 11G]
# Start it by day too with `sudo systemctl start rs-night-runner`: the Mac dispatches a run within
# 10 minutes of it coming online idle, and it runs until 07:00 on the next weekday. Stop it any time with `sudo systemctl stop rs-night-runner`; the part
# it held is not recorded and the next run sweeps it again. Remove: stop it, `sudo -u rsnight ~rsnight/runner/config.sh remove --token <t>`,
# then `sudo systemctl disable --now rs-night-start.timer rs-night-stop.timer` and `sudo userdel -r rsnight`.
set -euo pipefail
token=${1:?usage: night-runner.sh <registration-token> [memory-max]}
mem=${2:-11G}
[ "$(id -u)" = 0 ] || { echo "run as root (sudo)" >&2; exit 1; }
apt-get install -y -q git build-essential curl jq >/dev/null
id rsnight >/dev/null 2>&1 || useradd -m -s /bin/bash rsnight
dir=/home/rsnight/runner
if [ ! -x $dir/run.sh ]; then
	ver=$(curl -fsSL https://api.github.com/repos/actions/runner/releases/latest | jq -r .tag_name | tr -d v)
	sudo -u rsnight mkdir -p $dir
	curl -fsSL "https://github.com/actions/runner/releases/download/v$ver/actions-runner-linux-x64-$ver.tar.gz" |
		sudo -u rsnight tar -xz -C $dir
	$dir/bin/installdependencies.sh >/dev/null
fi
sudo -u rsnight $dir/config.sh --unattended --replace --url https://github.com/nvcnvn/rock-solid --token "$token" \
	--labels night --name "$(hostname)-night" --work _work
cpus=$(( ($(nproc) - 2) * 100 ))
cat >/etc/systemd/system/rs-night-runner.service <<UNIT
[Unit]
Description=rock-solid night sweep runner
[Service]
User=rsnight
WorkingDirectory=$dir
ExecStart=$dir/run.sh
KillSignal=SIGINT
TimeoutStopSec=60
Nice=10
MemoryMax=$mem
CPUQuota=$cpus%
UNIT
cat >/etc/systemd/system/rs-night-start.service <<UNIT
[Service]
Type=oneshot
ExecStart=/bin/systemctl start rs-night-runner.service
UNIT
cat >/etc/systemd/system/rs-night-stop.service <<UNIT
[Service]
Type=oneshot
ExecStart=/bin/systemctl stop rs-night-runner.service
UNIT
# Hourly through the night rather than once with Persistent=, so a machine woken by day stays clear.
cat >/etc/systemd/system/rs-night-start.timer <<UNIT
[Timer]
OnCalendar=Mon..Fri *-*-* 19..23,00..06:00:00
OnCalendar=Sat,Sun *-*-* *:00:00
[Install]
WantedBy=timers.target
UNIT
cat >/etc/systemd/system/rs-night-stop.timer <<UNIT
[Timer]
OnCalendar=Mon..Fri *-*-* 07:00:00
[Install]
WantedBy=timers.target
UNIT
systemctl daemon-reload
systemctl enable --now rs-night-start.timer rs-night-stop.timer
echo "registered $(hostname)-night; it runs 19:00-07:00 on weekdays and all weekend, capped at $mem and $((cpus / 100)) CPUs"
