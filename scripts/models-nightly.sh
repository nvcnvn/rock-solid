#!/bin/bash
# What models.yml runs beside scripts/models.sh sim, from the root of the tree to check:
#   scripts/models-nightly.sh plan [GLOB...]   prints models= and deep=, JSON lists: every model, and every deep
#                                              configuration or those the globs under models/ name, each matching one
#   scripts/models-nightly.sh key CONFIG       prints key=, the cache key of CONFIG's deep pass: a hash of the files its
#                                              check reads (models.sh deps) and of models.sh, its TLC pin and flags
#   scripts/models-nightly.sh deep CONFIG      checks CONFIG (scripts/models.sh deep), its output in deep.log, and writes
#                                              its result line to deep-passed/result, which only a pass leaves
# GITHUB_STEP_SUMMARY, if set, gets the result line too.
set -euo pipefail
usage="usage: $0 plan [GLOB...] | key CONFIG | deep CONFIG"
mode=${1:?$usage}
shift
case $mode in
plan)
	list() { jq -Rnc '[inputs]'; }
	cd models
	if [ $# = 0 ]; then
		deep=$(ls -- */deep*.cfg)
	else
		# Unquoted: each argument may be a glob, and each must match.
		# shellcheck disable=SC2068
		deep=$(ls -d -- ${@#models/} | sort -u)
		if bad=$(grep -Evx '[A-Za-z0-9_-]+/deep[A-Za-z0-9._-]*\.cfg' <<<"$deep"); then
			echo "::error::not deep configurations: $bad" >&2
			exit 1
		fi
	fi
	printf 'models=%s\ndeep=%s\n' "$(ls | list)" "$(list <<<"$deep")"
	;;
key)
	config=${1:?$usage}
	files=$(scripts/models.sh deps "$config")
	# shellcheck disable=SC2086 # A path in models/ has no space.
	sum=$(cat $files scripts/models.sh | sha256sum)
	echo "key=deep-${config/\//-}-${sum%% *}"
	;;
deep)
	rm -rf deep-passed
	scripts/models.sh deep "${1:?$usage}" | tee deep.log
	mkdir deep-passed
	grep '^ok ' deep.log >deep-passed/result
	tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}" <deep-passed/result
	;;
*) echo "$usage" >&2; exit 2 ;;
esac
