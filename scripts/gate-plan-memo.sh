# shellcheck shell=bash
# gate-plan-memo.sh: for the tests that plan many times, which name it in BASH_ENV: gate-plan.sh then takes the answer of a models.sh deps from the
# folder DEPS_MEMO when it was asked before with the same models.sh, configuration and modules, all that deps reads. Its 135 of them are 10 of
# a plan's 12 seconds. The trees that a plan unpacks are in folders it makes, hence mkdir.
deps_memo() { # deps_memo TREE deps CONFIG
	local key tmp
	key=$DEPS_MEMO/$(cd "$1" && { echo "${@:2}"; grep -H '' scripts/models.sh "models/$3" models/"${3%%/*}"/*.tla; } | sha256sum | cut -d' ' -f1)
	if [ ! -e "$key" ]; then
		tmp=$(mktemp "$DEPS_MEMO/new.XXXXXX")
		command "$1/scripts/models.sh" "${@:2}" >"$tmp" || return
		mv "$tmp" "$key"
	fi
	cat "$key"
}
function ./scripts/models.sh { deps_memo . "$@"; }
mkdir() {
	command mkdir "$@" || return
	[[ ! ${!#} =~ ^/[A-Za-z0-9._/-]+$ ]] || eval "function ${!#}/scripts/models.sh { deps_memo '${!#}' \"\$@\"; }"
}
