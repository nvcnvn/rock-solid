#!/bin/bash
# rs-ci.sh: the Mac's Lima VM rs-ci (rs-ci.yaml, Linux arm64, 10 cpu / 20 GiB), home of the Mac's two GitHub
# runners (label rs-mac, systemd services there) and boxrun.sh's rs-ci target. It runs on demand.
#   install  create the VM and load two launchd agents: dev.rock-solid.rs-ci runs tick every minute;
#            dev.rock-solid.rs-ci-res answers on the Mac's 127.0.0.1:7417, which the VM reaches as
#            host.lima.internal, so a job there books its cpu in the Mac's ledger (mac-res)
#   tick     while the VM is down, every 3 minutes: start it when a queued job wants rs-mac, else offer it to
#            gates (mac-runners.sh beat 20) while the ledger has room to start it; while it runs, keep the
#            heartbeat (mac-runners.sh up) that offers its runners; stop it after 30 minutes with no runner job,
#            no boxrun run in it and no job queued for rs-mac
#   up       start the VM unless it runs, and return once it takes ssh (boxrun.sh calls it); the start books
#            1 cpu and 20 GB in the resource ledger only once they fit (res --now, retried every 10 s while the
#            caller lives, at most 5 minutes), held until the VM stops (memory a guest has touched stays held)
#   down     wait until no runner job runs, then stop the VM
#   runners  install mac-res in the VM and register the runners there as systemd services, each capped at what
#            its job books, 4 cpu (CPUQuota) and 7 GiB (MemoryMax) (idempotent)
#   status   the VM, its runner services and the ledger's view
#   vm, book: run by up and by the res agent
# macOS asks about a file on an external drive for a launchd job's own program: /bin/bash may open it, python (res) hangs in
# open() on a prompt nobody sees, and launchd itself may not, so Lima's limactl autostart, whose job's working
# directory is there, fails (EX_CONFIG). Every job here runs /bin/bash and logs to ~/Library/Logs; bash still needs
# the user's one-time Allow (a prompt, or Privacy & Security > Files and Folders) before tick can reach the VM.
set -euo pipefail
H=$(cd "$(dirname "$0")" && pwd)
. "$H/env.sh"
vm=rs-ci port=7417 label=dev.rock-solid.rs-ci repo=$dev_repo
agents=$HOME/Library/LaunchAgents log=$HOME/Library/Logs/rs-ci.log
state=$HOME/.cache/rock-solid
ver=2.338.2
inside() { limactl shell --workdir / "$vm" "$@"; }
# probe: inside for a short question, under a time limit: a limactl shell that hung before it reached the guest (2026-12-17) held one
# tick for hours, and launchd starts no other while one runs.
probe() { dev_limit "${PROBE_SECONDS:-60}" limactl shell --workdir / "$vm" "$@"; }
plist() { # label, then ProgramArguments; any further plist keys on stdin
	printf '<?xml version="1.0" encoding="UTF-8"?>\n<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">\n<plist version="1.0"><dict>\n'
	printf '<key>Label</key><string>%s</string>\n<key>ProgramArguments</key><array>' "$1"
	shift
	printf '<string>%s</string>' "$@"
	printf '</array>\n<key>EnvironmentVariables</key><dict><key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>\n'
	cat
	printf '</dict></plist>\n'
}
running() { pgrep -qf "limactl hostagent .*[ /]$vm\$"; }
ready() { [ -e "$state/rs-ci.ready" ] && running; }
# idle: no runner job and no boxrun run in the VM; any failure to tell counts as busy (pgrep's 1 is "none").
idle() {
	local rc=0
	probe pgrep -x Runner.Worker >/dev/null || rc=$?
	[ $rc = 1 ] || return 1
	rc=0
	probe pgrep -f 'runs/res run' >/dev/null || rc=$?
	[ $rc = 1 ]
}
heartbeat=$state/mac-runners-heartbeat.pid
# stop: the heartbeat first (a pass in flight ends within seconds), so nothing sets MAC_RUNNERS after its delete;
# then the services, so no job is handed to a runner the VM's stop would kill. A job handed out meanwhile (gates
# planned before the delete) keeps the VM up: idle again.
stop() {
	idle || return 1
	kill "$(cat "$heartbeat" 2>/dev/null)" 2>/dev/null && sleep 3
	rm -f "$heartbeat"
	gh variable delete MAC_RUNNERS --repo $repo 2>/dev/null || true
	idle || return 1
	inside sudo systemctl stop 'actions.runner.*' || true
	limactl stop "$vm"
}
# rs_mac_wanted: whether a job of any run, queued or in progress, waits for an rs-mac runner.
rs_mac_wanted() {
	local id
	for id in $(for s in queued in_progress; do gh run list --repo $repo --status $s --limit 20 --json databaseId -q '.[].databaseId'; done | sort -u); do
		[ -z "$(gh api "repos/$repo/actions/runs/$id/jobs?per_page=100" \
			-q '.jobs[] | select(.status == "queued" and any(.labels[]; . == "rs-mac")) | .id')" ] || return 0
	done
	return 1
}
case ${1:-} in
install)
	mkdir -p "$state"
	grep -qx "$vm" <<<"$(limactl list -q)" || limactl create --tty=false --name "$vm" "$H/rs-ci.yaml"
	plist $label /bin/bash "$H/rs-ci.sh" tick >"$agents/$label.plist" <<EOF
<key>RunAtLoad</key><true/><key>StartInterval</key><integer>60</integer><key>AbandonProcessGroup</key><true/>
<key>ProcessType</key><string>Background</string>
<key>StandardOutPath</key><string>$log</string><key>StandardErrorPath</key><string>$log</string>
EOF
	plist $label-res /bin/bash "$H/rs-ci.sh" book >"$agents/$label-res.plist" <<EOF
<key>Sockets</key><dict><key>Listeners</key><dict><key>SockNodeName</key><string>127.0.0.1</string><key>SockServiceName</key><string>$port</string></dict></dict>
<key>inetdCompatibility</key><dict><key>Wait</key><false/></dict>
EOF
	for l in $label $label-res; do
		launchctl bootout "gui/$(id -u)/$l" 2>/dev/null || true
		# A job booted out a moment ago may still be exiting: bootstrap fails with EIO until it has.
		launchctl bootstrap "gui/$(id -u)" "$agents/$l.plist" || { sleep 5; launchctl bootstrap "gui/$(id -u)" "$agents/$l.plist"; }
	done ;;
tick)
	busy=$state/rs-ci.busy
	if ! running; then
		pgrep -qf "rs-ci.sh (vm|up)" && exit 0
		# GitHub's API at most every 3 minutes: a pass costs 2 calls and one per active run, of 5,000 an hour.
		[ -z "$(find "$state/rs-ci.polled" -mmin -3 2>/dev/null)" ] || exit 0
		touch "$state/rs-ci.polled"
		if rs_mac_wanted; then
			echo "rs-ci: $(date): a queued job wants rs-mac; starting"
			exec "$0" up
		fi
		"$H/../mac-runners.sh" beat 20 </dev/null >/dev/null 2>&1 || true
		exit 0
	fi
	# The heartbeat (mac-runners.sh) offers the runners to gates while they live; it ends when the VM stops.
	if ready && ! kill -0 "$(cat "$heartbeat" 2>/dev/null)" 2>/dev/null; then "$H/../mac-runners.sh" up </dev/null || true; fi
	idle || { touch "$busy"; exit 0; }
	[ -z "$(find "$busy" -mmin -30 2>/dev/null)" ] || exit 0
	echo "rs-ci: $(date): idle 30 minutes; stopping"
	stop || echo "rs-ci: busy again; staying up" ;;
up)
	mkdir -p "$state"
	touch "$state/rs-ci.busy"
	caller=$PPID
	for _ in $(seq 30); do
		ready && exit 0
		# --now leaves no waiter in the ledger once this loop ends: a refusal's want lapses with its caller.
		if ! running && ! pgrep -qf "rs-ci.sh vm"; then
			nohup "$HOME/.claude/bin/res" run --now --cpu 1 --mem 20 --name "rock-solid: lima rs-ci" -- "$H/rs-ci.sh" vm >>"$log" 2>&1 &
		fi
		sleep 10
		[ "$caller" = 1 ] || kill -0 "$caller" 2>/dev/null || exit 1
	done
	echo "rs-ci: not up after 5 minutes (no room in the ledger? res ls)" >&2
	exit 1 ;;
vm)
	# One vm at a time (two up callers in one instant each start one), and only it stops the VM, once no runner job or
	# boxrun run is in it, whatever ended it (a failed start, a signal); a guest that ssh no longer reaches is stopped at once.
	shlock -f "$state/rs-ci.vm.lock" -p $$ || { echo "rs-ci: $(date): another vm process holds $vm"; exit 0; }
	trap 'rm -f "$state/rs-ci.ready"
		until ! running || stop; do
			! dev_gone probe true || { limactl stop "$vm" || true; break; }
			echo "rs-ci: $(date): a runner job or boxrun run is running, or limactl gives no answer; stopping once idle"; sleep 30
		done
		rm -f "$state/rs-ci.vm.lock"' EXIT
	trap exit TERM INT HUP
	limactl start --tty=false "$vm"
	touch "$state/rs-ci.ready"
	echo "rs-ci: up $(date)"
	while running; do sleep 30 & wait $!; done ;;
down)
	until stop; do echo "rs-ci: a runner job or boxrun run is running; waiting" >&2; sleep 30; done ;;
book)
	# One request a connection: "cpu minutes name"; "go" once it holds, released when the VM side closes. --first,
	# as a gate waits on the job and agents' runs queued before it can hold it for an hour.
	read -r cpu minutes name
	[[ $cpu =~ ^[0-9]+$ && $minutes =~ ^[0-9]+$ ]] || exit 1
	m=()
	[ "$minutes" = 0 ] || m=(--minutes "$minutes")
	exec "$HOME/.claude/bin/res" run --first --cpu "$cpu" --mem 0 "${m[@]}" --name "$(tr -cd 'A-Za-z0-9 :._/-' <<<"$name")" -- \
		sh -c 'echo go; exec cat >/dev/null' 2>/dev/null ;;
runners)
	inside sudo tee /usr/local/bin/mac-res >/dev/null <<'EOF'
#!/bin/bash
# mac-res CPU MINUTES NAME -- command...: runs the command with CPU cpu booked in the Mac's resource ledger
# (rs-ci.sh book on the Mac), waiting until they fit; MINUTES 0 says nothing of its length. The VM's memory
# is booked there already. When the Mac does not answer, the command runs unbooked.
cpu=$1 minutes=$2 name=$3
shift 4
export GOMAXPROCS=$cpu GOFLAGS="-p=$cpu${GOFLAGS:+ $GOFLAGS}"
if exec 3<>/dev/tcp/host.lima.internal/7417; then
	echo "$cpu $minutes $name" >&3
	read -r ok <&3 || echo "mac-res: the Mac's ledger closed the booking; running unbooked" >&2
else
	echo "mac-res: the Mac's ledger is unreachable; running unbooked" >&2
fi
"$@" 3>&-
EOF
	inside sudo chmod +x /usr/local/bin/mac-res
	for n in 1 2; do
		d=actions-runner-ci-$n
		inside bash -c "test -e ~/$d/.runner" && continue
		token=$(gh api -X POST repos/$repo/actions/runners/registration-token -q .token)
		inside bash -s <<EOF
set -euxo pipefail
mkdir -p ~/$d && cd ~/$d
[ -x config.sh ] || curl -fsSL https://github.com/actions/runner/releases/download/v$ver/actions-runner-linux-arm64-$ver.tar.gz | tar -xz
./config.sh --unattended --url https://github.com/$repo --token $token --name rs-ci-$n \
	--labels rs-mac,rs-ci --work _work --replace
printf 'RS_WRAP=/usr/local/bin/mac-res 4 15 rock-solid-gh-runner-$n --\n' >>.env
sudo ./svc.sh install \$(id -un)
sudo ./svc.sh start
EOF
	done
	for n in 1 2; do inside sudo systemctl set-property "actions.runner.${repo/\//-}.rs-ci-$n.service" CPUQuota=400% MemoryMax=7G; done ;;
status)
	limactl list "$vm"
	! running || inside systemctl --no-pager --plain list-units 'actions.runner.*' 2>/dev/null || true
	"$HOME/.claude/bin/res" ls | grep -F 'rs-ci' || true ;;
*) echo "usage: $0 install|tick|up|down|runners|status" >&2; exit 2 ;;
esac
