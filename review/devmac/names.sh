#!/bin/bash
# A cloud branch deleted at GitHub and one below its name pushed: the fetch every ship makes, a Mac lane's too, fails until it is pruned.
. "$(dirname "$0")/bed.sh"
branch m; change m internal/m/a.go one; lane set m stage=review
session a origin/main; wrote x one; lane fetch cloud/a; git -C "$T/origin.git" update-ref -d refs/heads/cloud/a
c push -q origin HEAD:refs/heads/cloud/a/b
lane ship m --reviewed "$(tip m)" --on main; say
