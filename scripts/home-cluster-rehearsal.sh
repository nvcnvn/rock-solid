#!/bin/bash
# home-cluster-rehearsal.sh <home-cluster.sh's arguments>: home-cluster.sh as it runs across machines, ssh,
# tunnels and all, on one Linux machine: h1 to h3 are network namespaces, each with an sshd of this user's and a
# home folder of its own, and the script runs in a fourth. Needs sudo without a password and /usr/sbin/sshd.
#   scripts/home-cluster-rehearsal.sh run short --minutes 3
# Everything is under a temporary folder and in namespaces named rs-hr<pid>-*, removed on exit.
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d "$HOME/rs-rehearsal.XXXX")
ns=rs-hr$$
pids=()
cleanup() {
	for p in ${pids[@]+"${pids[@]}"}; do kill "$p" 2>/dev/null || true; done
	for n in 1 2 3 hub; do sudo ip netns del $ns-$n 2>/dev/null || true; done
	rm -rf "$HOME/rs-rehearsal-logs" && mkdir "$HOME/rs-rehearsal-logs"
	cp -r "$work"/base/run.*/{verdict.txt,run.log,*.log,history.json} "$HOME/rs-rehearsal-logs" 2>/dev/null || true
	# A failed run's folders hold files of root's.
	sudo rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM
go mod download # the script's namespace reaches no network
ssh-keygen -q -t ed25519 -N '' -f "$work/key"
ssh-keygen -q -t ed25519 -N '' -f "$work/hostkey"
sudo ip netns add $ns-hub
sudo ip -n $ns-hub link set lo up
sudo ip -n $ns-hub link add br0 type bridge
sudo ip -n $ns-hub addr add 10.77.2.254/24 dev br0
sudo ip -n $ns-hub link set br0 up
echo "key $work/key" >"$work/hosts"
in() { sudo nsenter --net=/run/netns/$ns-"$1" sudo -u "$(id -un)" --preserve-env=PATH,HOME,RS_DEV_MACHINES,RS_DEV_HOSTS,RS_HOME_BASE,RS_HOME_HOSTS,RS_DEV_STATE "${@:2}"; }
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
		SetEnv HOME=$work/h$i
	S
	echo "h$i $(id -un)@10.77.2.$i" >>"$work/hosts"
	echo "h$i lent 2 3 - - -p 2222 -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR" >>"$work/machines"
	in $i /usr/sbin/sshd -D -e -f "$work/sshd$i" >"$work/sshd$i.log" 2>&1 &
	pids+=($!)
done
export RS_DEV_MACHINES=$work/machines RS_DEV_HOSTS=$work/hosts RS_HOME_BASE=$work/base RS_HOME_HOSTS="h1 h2 h3" RS_DEV_STATE=$work/state
sleep 1
rc=0
in hub scripts/home-cluster.sh "$@" || rc=$?
for i in 1 2 3; do
	[ "$rc" != 0 ] || [ ! -e "$work/h$i/rs-home-cluster" ] || { echo "rehearsal: h$i was left with its folder" >&2; rc=1; }
done
[ "$rc" = 0 ] || tail -5 "$work"/base/run.*/{tunnel,link}-*.log "$work"/sshd?.log 2>/dev/null || true
exit $rc
