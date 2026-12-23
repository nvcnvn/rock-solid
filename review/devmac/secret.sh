#!/bin/bash
# What publish refuses, on a Mac with a dev-hosts file.
. "$(dirname "$0")/bed.sh"
printf 'box dev@shed.example\nprivate secretword\nkey ~/.ssh/widget_key\n' >"$T/hosts"
try() { lane publish p; echo "$1: $(grep -E 'stopped|pushed' <<<"$out")$(grep -E '^  .*: (the|a|an|this) ' <<<"$out")"; w p reset -q --hard "$2"; }
branch p; change p a.go one; lane set p stage=building; g=$(tip p)
change p a.go "host shed.example"; try "a host" $g
change p a.go "a secretword"; change p a.go clean; try "a word a later commit removed" $g
change p a.go ok; w p commit -q --allow-empty -m "see secretword"; try "in a message" $g
echo x >"$T/wt/p/y"; w p add -A; GIT_AUTHOR_EMAIL=someone@gmail.com w p commit -qm y; try "an e-mail" $g
echo x >"$T/wt/p/widget_key"; w p add -A; w p commit -qm y; try "a file's name" $g
w p tag secret; w p commit -q --allow-empty -m clean; echo secretword >"$T/wt/p/left"; try "an uncommitted file (stays here)" $g
echo "what went to origin: $(git -C "$T/origin.git" for-each-ref --format='%(refname)' | xargs)"
