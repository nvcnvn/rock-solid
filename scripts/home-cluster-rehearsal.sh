#!/bin/bash
# home-cluster-rehearsal.sh <home-cluster.sh's arguments>: home-cluster.sh as it runs across machines, ssh,
# tunnels and all, on one Linux machine: h1 to h3 are network namespaces, each with an sshd of this user's and a
# home folder of its own, and the script runs in a fourth. Needs sudo without a password and /usr/sbin/sshd.
#   scripts/home-cluster-rehearsal.sh run short --minutes 3
#   RS_LOSE=60 scripts/home-cluster-rehearsal.sh run night --minutes 8   kills the script with -9 after 60 s of load, as if the
#       Mac were gone: each machine must end everything by itself, its loads waiting for a mount that no longer answers
# h1 to h3 are run as laptops are, without root: a scope of the user's own systemd and a mount in a user namespace. For
# that it allows user namespaces and lets the user's systemd linger while it runs, and puts both back.
# Everything is under a temporary folder and in namespaces named rs-hr<pid>-*, removed on exit.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d "$HOME/rs-rehearsal.XXXX")
ns=rs-hr$$
pids=()
knob=/proc/sys/kernel/apparmor_restrict_unprivileged_userns
was=$(cat $knob 2>/dev/null || true)
linger=$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || echo no)
cleanup() {
	[ -z "$was" ] || echo "$was" | sudo tee $knob >/dev/null
	[ "$linger" = yes ] || sudo loginctl disable-linger "$(id -un)" || true
	for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null || true; done
	for n in 1 2 3 hub; do sudo ip netns del $ns-$n 2>/dev/null || true; done
	# A failed run's folders hold files of root's.
	sudo rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
[ -z "$was" ] || echo 0 | sudo tee $knob >/dev/null
sudo loginctl enable-linger "$(id -un)"
go mod download # the script's namespace reaches no network
ssh-keygen -q -t ed25519 -N '' -f "$work/key"
ssh-keygen -q -t ed25519 -N '' -f "$work/hostkey"
sudo ip netns add $ns-hub
sudo ip -n $ns-hub link set lo up
sudo ip -n $ns-hub link add br0 type bridge
sudo ip -n $ns-hub addr add 10.77.2.254/24 dev br0
sudo ip -n $ns-hub link set br0 up
echo "key $work/key" >"$work/hosts"
inside() {
	sudo nsenter --net=/run/netns/$ns-"$1" sudo -u "$(id -un)" env PATH="$PATH" HOME="$HOME" RS_DEV_MACHINES="$work/machines" RS_DEV_HOSTS="$work/hosts" \
		RS_HOME_BASE="$work/base" RS_HOME_HOSTS="h1 h2 h3" RS_DEV_STATE="$work/state" RS_HOME_PRINT="${GITHUB_ACTIONS:-}" RS_HOME_DEAD_MAN="${RS_LOSE:+60}" "${@:2}"
}
for i in 1 2 3; do
	sudo ip netns add $ns-$i
	sudo ip -n $ns-$i link set lo up
	sudo ip -n $ns-hub link add p$i type veth peer name eth0 netns $ns-$i
	sudo ip -n $ns-hub link set p$i master br0 up
	sudo ip -n $ns-$i addr add 10.77.2.$i/24 dev eth0
	sudo ip -n $ns-$i link set eth0 up
	mkdir "$work/h$i"
	cat >"$work/sshd$i" <<-S
		ListenAddress 10.77.2.$i:2222
		HostKey $work/hostkey
		AuthorizedKeysFile $work/key.pub
		StrictModes no
		UsePAM no
		PidFile none
		SetEnv HOME=$work/h$i XDG_RUNTIME_DIR=/run/user/$(id -u)
	S
	echo "h$i $(id -un)@10.77.2.$i" >>"$work/hosts"
	echo "h$i lent 2 3 - - -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR" >>"$work/machines"
	inside $i /usr/sbin/sshd -D -e -f "$work/sshd$i" >"$work/sshd$i.log" 2>&1 &
	pids+=($!)
done
sleep 1
case " $* " in *" --by "*) ;; *) set -- "$@" --by "$(date -d '+5 hours' +%H:%M)" ;; esac
rc=0
state() { python3 -c 'import json, sys; print(json.load(open(sys.argv[1]))[sys.argv[2]])' "$work"/base/run.*/state.json "$1" 2>/dev/null; }
alive() { find /sys/fs/cgroup -type d -name "rs-home-$(state ns | cut -c6-)-*.scope" -exec cat {}/cgroup.procs \; 2>/dev/null; }
if [ -z "${RS_LOSE:-}" ]; then
	inside hub scripts/home-cluster.sh "$@" || rc=$?
else
	inside hub scripts/home-cluster.sh "$@" &
	run=$!
	until [ "$(state phase)" = running ]; do kill -0 $run || exit 1; sleep 2; done
	sleep "$RS_LOSE"
	kill -9 "$(state pid)"
	echo "rehearsal: the script is killed; $(alive | wc -l) processes run on the three machines"
	sleep 45
	echo "rehearsal: 45 s later, those that a signal cannot wake (D) or that wait:"
	ps -o pid,stat,wchan:28,args -p "$(alive | paste -sd,)" | cut -c1-150 || true
	for ((t = 45; t < 240; t += 5)); do [ -n "$(alive)" ] || break; sleep 5; done
	if [ -n "$(alive)" ]; then
		echo "rehearsal: still there after $t s:"
		ps -o pid,stat,wchan:28,args -p "$(alive | paste -sd,)"
		rc=1
	else
		echo "rehearsal: after $t s nothing runs on any machine; $(grep -h . "$work"/h?/rs-home-cluster/ended | sort | uniq -c)"
	fi
	inside hub scripts/home-cluster.sh down || rc=$?
fi
for i in 1 2 3; do
	[ "$rc" != 0 ] || [ ! -e "$work/h$i/rs-home-cluster" ] || { echo "rehearsal: h$i was left with its folder" >&2; rc=1; }
done
[ -z "${RS_SHOW:-}" ] || tail -n 70 "$work"/base/run.*/{during*,history.json,expected.log} 2>/dev/null || true # a run on another machine leaves only its output
[ "$rc" = 0 ] || tail -n 15 "$work"/base/run.*/{tunnel,link}-*.log "$work"/base/run.*/h?/logs/{agent,client,storage}.log "$work"/sshd?.log 2>/dev/null || true
exit $rc
