From the coordinator, 2026-12-24 08:35.
1. The recall conformance check fails on your base, not through the change you look at: a trace did not record the undoing of a failed direct write (recall-mixed-0-2, recall-mixed-1, recall-mixed-11-3 among others find no step). Fixed in origin/cloud/base-stack-d (71aa2453abb09d4fc71026f3f75214bb2c45001a) = base-stack-c + one commit, "a trace names the undoing of a failed direct write, and the recall check ends there" (internal/fsclient/undo.go, internal/trace/file.go, tools/recalldata), placed under the two commits on names.
2. If you only check: run the conformance sweep on that tip; other results stand, as nothing the daemon does changed.
3. If you build: rebase onto it at your next convenient point; say in the report which base you ended on.
