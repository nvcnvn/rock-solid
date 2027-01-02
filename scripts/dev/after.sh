#!/bin/bash
# after.sh LOG|RUN-ID...: prints nothing until all of them have ended, then what each did: one call in the background, and one answer.
#   scripts/dev/boxrun.sh go test ./internal/a >/tmp/a.log 2>&1 &  ...  scripts/dev/after.sh /tmp/a.log /tmp/b.log 53291271066
# A log has ended once no process holds it open to write, whatever wrote it and however it died; one nobody has written yet is waited for, an
# hour at most (AFTER_START=SECONDS). A number is a run at GitHub, read from poll.py's file, so the wait costs no request.
# Of each it prints when it was last written and testsum.sh's summary, which fetches a run's log; of a round or a pregate its failures and last
# lines; of lint and mutants.py their verdicts; of a log with neither a test's nor a model's result its last lines. Exit 1 when one of them failed, or has no whole result.
set -uo pipefail
case ${1:-} in '' | -h | --help) sed -n '2,/^[^#]/{/^#/p;}' "$0"; exit ;; esac
here=$(cd "$(dirname "$0")" && pwd)
. "$here/ghrun.sh"

# written LOG: some process has it open to write; one that only reads it, as tail -f, does not count.
written() {
	local fd flags
	if [ ! -d /proc/self/fd ]; then grep -q '^a[uw]' <<<"$(lsof -Fa -- "$1" 2>/dev/null)"; return; fi
	while read -r fd; do
		flags=$(awk '$1 == "flags:" { print $2 }' "${fd/\/fd\///fdinfo/}" 2>/dev/null)
		[[ $flags != *[12] ]] || return 0
	done < <(find /proc/[0-9]*/fd -lname "$(readlink -f "$1")" 2>/dev/null)
	return 1
}
run() { [[ $1 =~ ^[0-9]+$ && ! -e $1 ]]; }
look=${AFTER_LOOK:-5}
for a in "$@"; do
	if run "$a"; then ghrun_wait "$a" >/dev/null; continue; fi
	until [ -e "$a" ] || ((SECONDS > ${AFTER_START:-3600})); do sleep "$look"; done
	# Two looks: between two commands that append to one log, nobody has it open.
	until ! written "$a" && sleep "$look" && ! written "$a"; do sleep "$look"; done
done
status=0
for a in "$@"; do
	if run "$a"; then echo "== run $a"
	elif [ ! -e "$a" ]; then echo "== $a: nobody wrote it"; status=1; continue
	else echo "== $a, last written $(date -r "$a" '+%m-%d %H:%M:%S')"; fi
	if ! run "$a" && grep -qE '^(round|pregate): ' "$a"; then
		grep -vE '[[:space:]]ok$|: group [0-9]+ passed$|^  ' "$a" | tail -n 15 | cut -c1-400
		if ! grep -qE '^wall [0-9]+ s;|^pregate: (nothing to run|no change from)|^round: (SEEDS_RANGE=.* failures |no change from|not recorded, and|.* reaches no seeded test)' "$a"; then
			echo "no ending: it failed or was cut off; last lines:"; tail -n 5 "$a" | cut -c1-400; status=1
		fi
		# A seed main's tip fails too is no failure of the change: its round passes.
		! grep -v "main's tip fails it too" "$a" | grep -E '^(FAIL|LOST) |[[:space:]](FAIL|LOST)([[:space:]]|$)|: not recorded' >/dev/null || status=1
		continue
	fi
	# lint and mutants.py have endings of their own; without one the run was cut off.
	if ! run "$a" && grep -qE '^lint: |^mutants: [0-9]|^unchanged: passes' "$a"; then
		grep -E '^mutants: [0-9]|  (KILLED|SURVIVED|HANGS|NOT BUILT|NO VERDICT)  |^lint: every check passed$' "$a" | cut -c1-400
		if ! grep -qE '^lint: every check passed$|^mutants: [0-9]' "$a"; then echo "no ending: it failed or was cut off; last lines:"; tail -n 15 "$a" | cut -c1-400; status=1; fi
		! grep -qE '^mutants: [0-9].*(SURVIVED|NOT BUILT|NO VERDICT)' "$a" || status=1
		continue
	fi
	out=$("$here/testsum.sh" "$a" 2>&1) || status=1
	printf '%s\n' "$out"
	run "$a" || ! grep -q '^WARN: \(no package result\|package(s) named with no result\)' <<<"$out" || { echo "last lines:"; tail -n 5 "$a" | cut -c1-400; }
done
exit $status
