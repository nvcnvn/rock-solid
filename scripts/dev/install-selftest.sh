#!/bin/bash
# install-selftest.sh: install.py in a scratch home, state folder and checkout, launchctl stubbed: it refuses while the checkout has not
# every script, then each old path runs the new one and is kept, only an agent that differs or is not loaded is (re)loaded, and the README's way
# back restores both.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
t=$(cd "$(mktemp -d)" && pwd -P)
trap 'rm -rf "$t"' EXIT
export HOME=$t/home RS_DEV_STATE=$t/state RS_DEV_HOSTS=$t/none
bad() { echo "install-selftest: $1" >&2; exit 1; }
mkdir -p "$t/bin" "$t/state/pipeline" "$t/home" "$t/repo/scripts"
# launchctl knows what is loaded, a file an agent, and while $t/die exists kills the install that calls it to load one.
mkdir "$t/loaded"
cat >"$t/bin/launchctl" <<S
#!/bin/sh
echo "\$*" >>$t/launchctl
case \$1 in
bootstrap) [ ! -e $t/die ] || { kill \$PPID; exit 1; }; cp "\$3" "$t/loaded/\$(basename "\$3" .plist)" ;;
bootout) rm "$t/loaded/\$(basename "\$2")" ;;
print) [ -e "$t/loaded/\$(basename "\$2")" ] ;;
esac
S
chmod +x "$t/bin/launchctl"
export PATH=$t/bin:$PATH
git init -q "$t/repo"
cp -R "$here" "$t/repo/scripts/dev"
install=$t/repo/scripts/dev/install.py
echo old >"$t/state/testsum.sh"
! "$install" wrappers >"$t/out" 2>&1 || bad "installed with no scripts/mac-runners.sh in the checkout"
[ "$(cat "$t/state/testsum.sh")" = old ] || bad "a refused install changed a script"
cp "$here/../mac-runners.sh" "$t/repo/scripts/"
"$install" wrappers >/dev/null
[ "$(cat "$t/state/scripts-old/testsum.sh")" = old ] || bad "the old script is not kept"
printf 'ok  \tx\t1s\n' >"$t/log"
"$t/state/testsum.sh" "$t/log" | grep '^packages: 1 ok' >/dev/null || bad "the old path does not run the new script"
python3 "$t/state/pipeline/preempt.py" --selftest | grep '^selftest ok' >/dev/null || bad "the old path does not run the new Python script"
"$install" wrappers >/dev/null
[ "$(cat "$t/state/scripts-old/testsum.sh")" = old ] || bad "a second install lost the old script"
"$install" agents health preempt >/dev/null
[ "$(grep -c '^bootstrap ' "$t/launchctl")" = 2 ] || bad "two new agents, not both loaded"
"$install" agents health preempt >"$t/out"
[ "$(grep -c ': the same$' "$t/out") $(grep -c '^bootstrap ' "$t/launchctl")" = "2 2" ] || bad "an unchanged agent reloaded"
# An install that ended between writing an agent's file and loading it leaves an agent that does not run, whether it had an older
# one or none: the next install loads it.
agents=$HOME/Library/LaunchAgents
printf '<plist version="1.0"><dict><key>Label</key><string>older</string></dict></plist>\n' >"$t/older"
cp "$t/older" "$agents/dev.rock-solid.rs-ci.plist"; cp "$t/older" "$t/loaded/dev.rock-solid.rs-ci"
for a in night-dispatch rs-ci; do
	touch "$t/die"
	! "$install" agents $a >/dev/null 2>&1 || bad "the interrupted install did not end early"
	rm "$t/die"
	"$install" agents $a >"$t/out"
	cmp -s "$agents/dev.rock-solid.$a.plist" "$t/loaded/dev.rock-solid.$a" || bad "the install after an interrupted one left $a unloaded: $(cat "$t/out")"
done
# The way back, as the README has it.
(cd "$t/repo" && sed -n '/^# The way back/,/^```/p' scripts/dev/README.md | sed '$d' >"$t/back" && [ -s "$t/back" ] && bash -e "$t/back") || bad "the README's way back failed"
[ "$(cat "$t/state/testsum.sh")" = old ] || bad "the way back does not restore the old path"
cmp -s "$t/older" "$agents/dev.rock-solid.rs-ci.plist" && cmp -s "$t/older" "$t/loaded/dev.rock-solid.rs-ci" || bad "the way back does not restore an agent"
echo "install-selftest: ok"
