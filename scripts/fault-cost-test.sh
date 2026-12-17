#!/bin/bash
# Plants each result scripts/fault-cost.sh must tell apart, in measured tables and in the commits of a throwaway repository.
set -euo pipefail
unset MODEL_GATE_BASE CI
repo=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/r/scripts" "$tmp/r/docs/operator/reference"
cd "$tmp/r"
git init -q -b main .
git config user.name test
git config user.email test@example.com
cp "$repo/scripts/fault-cost.sh" scripts
cp "$repo/docs/operator/reference/config.md" docs/operator/reference

# table ROW...: a table of the rows given, their columns split by spaces.
table() { printf '%s\n' "scenario stopped_s down_marks lost" "$@" | tr ' ' '\t'; }
{ echo "# a comment"; table "margin 1.3 1 0" "margin:reboot 1 1 0" "reboot 5.0 1 0" "hang 8.0 2 0"; } >scripts/fault-cost.tsv
printf 'path\tsteps\tdurable_steps\nepoch/pathcost-write\t6\t3\n' >scripts/path-cost.tsv
git add -A
git commit -q -m base
base=$(git rev-parse HEAD)

# expect WANT NAME MESSAGE COMMAND...: COMMAND's exit status is WANT and its output holds MESSAGE.
expect() {
	local want=$1 name=$2 message=$3 got=0 out
	shift 3
	out=$(MODEL_GATE_BASE=$base "$@" 2>&1) || got=$?
	if [ "$got" != "$want" ] || ! grep -q -F -- "$message" <<<"$out"; then
		echo "fault-cost-test: $name: exit $got, want $want and \"$message\": $out" >&2
		exit 1
	fi
}
# measured WANT NAME MESSAGE ROW...: the comparison of a measured table, without and with --update.
measured() {
	table "${@:4}" >"$tmp/m"
	expect "$1" "$2" "$3" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m"
}
measured 0 "the baseline's numbers" "" "reboot 5.0 1 0" "hang 8.0 2 0"
measured 0 "numbers within the margin" "" "reboot 6.0 2 0" "hang 6.7 1 0"
measured 1 "a number past its row's margin" "worse: reboot: stopped_s 5.0 to 6.1" "reboot 6.1 2 0" "hang 9.3 2 0"
measured 1 "a worse number" "worse: hang: stopped_s 8.0 to 53.8" "reboot 5.0 1 0" "hang 53.8 2 0"
measured 1 "a better number not recorded" "better: hang: stopped_s 8.0 to 3.0" "reboot 5.0 1 0" "hang 3.0 2 0"
measured 1 "a lost write" "hang: 1 acknowledged writes lost" "reboot 5.0 1 0" "hang 8.0 2 1"
expect 1 "a lost write, updated" "no trade-off" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m" --update
measured 1 "a scenario gone" "gone: hang" "reboot 5.0 1 0"
measured 1 "a scenario with no row" "new: cut" "reboot 5.0 1 0" "hang 8.0 2 0" "cut 1.0 1 0"
printf 'scenario\tstopped_s\tlost\nreboot\t5.0\t0\n' >"$tmp/m"
expect 1 "a column not measured" "the column down_marks is gone" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m"
printf 'scenario\tstopped_s\tdown_marks\tshort_s\tlost\nreboot\t5.0\t1\t3\t0\n' >"$tmp/m"
expect 1 "a column the baseline lacks" "columns are not" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m"
table "margin 1.3 1 0" "margin:reboot 1 1 0" "margin:hang 0.1 1 0" "reboot 5.0 1 0" "hang 8.0 2 0" >"$tmp/tight"
table "reboot 5.9 1 0" "hang 8.2 2 0" >"$tmp/m"
expect 1 "a number past its row's own margin" "worse: hang: stopped_s 8.0 to 8.2" scripts/fault-cost.sh --compare "$tmp/tight" "$tmp/m"
git diff --quiet || { echo "fault-cost-test: a comparison wrote the baseline" >&2; exit 1; }
table "reboot 5.5 1 0" "hang 53.8 2 0" >"$tmp/m"
expect 0 "an update" "updated" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m" --update
[ "$(sed 1d scripts/fault-cost.tsv)" = "$(table "margin 1.3 1 0" "margin:reboot 1 1 0" "reboot 5.0 1 0" "hang 53.8 2 0")" ] ||
	{ echo "fault-cost-test: --update wrote more than the row out of margin: $(cat scripts/fault-cost.tsv)" >&2; exit 1; }
git checkout -q -f .

# committed WANT NAME MESSAGE SED BODY: a commit that edits the baselines by SED, with BODY.
committed() {
	sed -i.bak "$4" scripts/fault-cost.tsv scripts/path-cost.tsv
	rm -f scripts/*.bak
	git commit -q -a --allow-empty -m "subject" ${5:+-m "$5"}
	expect "$1" "$2" "$3" scripts/fault-cost.sh --commits
	git checkout -q -f --detach "$base"
}
tab=$'\t'
worse="s/^hang${tab}8.0/hang${tab}53.8/"
committed 0 "no change" "" ""
committed 1 "a worse baseline with no line" "hang: stopped_s 8.0 to 53.8 with no body line" "$worse"
committed 0 "a worse baseline with a setting" "accepted, for the reviewer to judge: stopped_s 8.0 to 53.8 on hang: overcommit, default true" "$worse" "Trade-off: hang: overcommit, default true, writes wait for two whole copies"
committed 0 "a default holding a comma" "accepted" "$worse" "Trade-off: hang: min_live, default copies, at most 2, writes wait for two whole copies"
committed 0 "a worse baseline with no setting and a reason" "accepted" "$worse" "Trade-off: hang: none, the hang is rarer than what this fixes"
committed 1 "a line naming no row" "does not read" "$worse" "Trade-off: none, the hang is rarer than what this fixes"
committed 1 "a line for another row" 'names the row "reboot"' "$worse" "Trade-off: reboot: none, the hang is rarer than what this fixes"
committed 1 "a line for one of two rows" "reboot: stopped_s 5.0 to 9.0 with no body line" "$worse; s/^reboot${tab}5.0/reboot${tab}9.0/" "Trade-off: hang: none, the hang is rarer than what this fixes"
committed 0 "a line for two rows" "accepted" "$worse; s/^reboot${tab}5.0/reboot${tab}9.0/" "Trade-off: hang reboot: none, the hang is rarer than what this fixes"
committed 1 "an unknown setting" "names \"no_such_setting\"" "$worse" "Trade-off: hang: no_such_setting, default 2, writes wait for two whole copies"
committed 1 "a table's heading" "names \"Setting\"" "$worse" "Trade-off: hang: Setting, default Default, writes wait for two whole copies"
committed 1 "a setting whose default config.md does not give" 'names "voters"' "$worse" "Trade-off: hang: voters, default 3, writes wait for two whole copies"
committed 1 "a wrong default" 'as docs/operator/reference/config.md has it, "default true"' "$worse" "Trade-off: hang: overcommit, default false, writes wait for two whole copies"
committed 1 "a setting with no default" "default copies, at most 2" "$worse" "Trade-off: hang: min_live, writes wait for two whole copies"
committed 1 "a reason under five words" "no reason of five words" "$worse" "Trade-off: hang: none, it is rare"
committed 0 "a better baseline" "" "s/^hang${tab}8.0/hang${tab}3.0/"
committed 0 "a better row whose other number moved within its margin" "" "s/^hang${tab}8.0${tab}2/hang${tab}3.0${tab}2.1/"
committed 1 "a number raised within its margin, none better" "hang: down_marks 2 to 2.5" "s/^hang${tab}8.0${tab}2/hang${tab}8.0${tab}2.5/"
committed 1 "a lost write with a line" "no trade-off covers it" "s/^hang${tab}8.0${tab}2${tab}0/hang${tab}8.0${tab}2${tab}1/" "Trade-off: hang: none, the hang is rarer than what this fixes"
committed 1 "a wider margin" "margin: stopped_s 1.3 to 9" "s/^margin${tab}1.3/margin${tab}9/"
committed 1 "a margin of its own for a row" "margin:hang: no row in the baseline" "s/^hang/margin:hang${tab}9${tab}9${tab}0\\
hang/"
committed 1 "a scenario dropped" "hang: row removed" "/^hang/d"
committed 1 "a longer path" "epoch/pathcost-write: steps 6 to 7" "s/write${tab}6/write${tab}7/"
committed 1 "one more step that writes durably" "epoch/pathcost-write: durable_steps 3 to 4" "s/write${tab}6${tab}3/write${tab}6${tab}4/"
committed 1 "a cell that is no number" 'hang: stopped_s is "NaN"' "s/^hang${tab}8.0/hang${tab}NaN/" "Trade-off: hang: none, the hang is rarer than what this fixes"
committed 1 "a cell left out" "cells under" "s/^hang${tab}8.0/hang/" "Trade-off: hang: none, the hang is rarer than what this fixes"

git checkout -q -B side "$base"
sed -i.bak "$worse" scripts/fault-cost.tsv && rm scripts/*.bak
git commit -q -a -m side -m "Trade-off: hang: none, the hang is rarer than what this fixes"
git checkout -q --detach "$base"
git commit -q --allow-empty -m ours
git merge -q --no-edit --no-ff side
expect 0 "a merge of a stated trade-off" "" scripts/fault-cost.sh --commits

# What no line covers, or a change to the measure hides.
git checkout -q -f --detach "$base"
measured 1 "a scenario that ran no seed" "reboot: down_marks is \"NaN\"" "reboot 5.0 NaN 0" "hang 8.0 2 0"
table >"$tmp/m"
expect 1 "an empty table" "no row" scripts/fault-cost.sh --compare scripts/fault-cost.tsv "$tmp/m"
table "margin 1.3 1 0" "margin:reboot 1 1 0" "reboot 5.0 1 0" "hang 8.0 2 0" | cut -f1,3,4 >scripts/fault-cost.tsv
git commit -q -a -m "drop stopped_s"
expect 1 "a column dropped" "the column stopped_s is gone" scripts/fault-cost.sh --commits
git checkout -q -f --detach "$base"
table "margin 1.3 1 0" "margin:reboot 1 1 0" "reboot 5.0 1 9" "hang 8.0 2 9" | sed '1s/lost/unread/' >scripts/fault-cost.tsv
git commit -q -a -m "rename lost" -m "Trade-off: reboot hang: none, a much clearer name for it"
expect 1 "the lost column renamed" "the column lost is gone" scripts/fault-cost.sh --commits
git checkout -q -f --detach "$base"
mkdir -p internal/node
echo "dur: 150" >internal/node/nodes_faultcost_test.go
echo "durable: log" >models-epoch.cfg
mkdir -p models/epoch && mv models-epoch.cfg models/epoch/pathcost-write.cfg
git add -A
git commit -q -m "the harness"
base=$(git rev-parse HEAD)
shorter="s/^hang${tab}8.0/hang${tab}0.0/"
echo "dur: 1" >internal/node/nodes_faultcost_test.go
committed 1 "a scenario shortened until it costs nothing" "hang: stopped_s 8.0 to 0.0 with no body line" "$shorter"
echo "dur: 1" >internal/node/nodes_faultcost_test.go
committed 0 "a scenario shortened, with its line" "accepted" "$shorter" "Trade-off: hang: none, the shorter run shows the same stop"
echo "dur: 1" >internal/node/nodes_faultcost_test.go
git commit -q -a -m "shorten it first"
committed 1 "a scenario shortened in the commit before" "hang: stopped_s 8.0 to 0.0 with no body line" "$shorter"
echo "durable: nothing" >models/epoch/pathcost-write.cfg
committed 1 "a path's header eased" "durable_steps 3 to 0 with no body line" "s/write${tab}6${tab}3/write${tab}6${tab}0/"
