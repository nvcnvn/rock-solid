#!/bin/bash
# gate-plan.sh: prints the gate's model jobs, the JSON matrix of gate.yml's models job, for the ci and
# negative configurations with no pass cached under the hash of the modules their check reads, the configuration
# and models.sh. Only passes saved by a run on main, gate/** or try/** count; RECHECK=true ignores them all.
# It fails when a key cannot be computed, or when the planned and cached configurations are not every one of models/.
# Reads EVENT, MAC_RUNNERS, RECHECK, GH_REPO, CODE, CONFORM and SEEDS, the --seeds plan's jobs, of which it takes the runner and secs; appends what it decided to
# GITHUB_STEP_SUMMARY.
# STAGE=1 or 2 plans one of the gate's two stages (docs/design/automation.md, "The gate's two stages"), unset the whole
# list. --seeds, --conform and the models' plan each put a unit of work in one. STAGE=2 leaves out the
# configurations of DONE, stage 1's plan, whose passes the cache may not show yet, or on a pull request ever.
# gate-plan.sh --conform prints the JSON matrix of the gate's conformance jobs (conform.yml's traces), [] unless CONFORM=true.
# gate-plan.sh --self-hosted prints instead how many rs-mac and sys2 runners take a job now by the same
# rules ("rs-mac 1 sys2 0"), for tryrun.sh, which sets SYS2_ONLINE=yes where systemctl can't tell and GH_SNAPSHOT, the file of
# scripts/dev/poll.py, to read the runs under way from rather than ask GitHub.
# gate-plan.sh --earlier prints the push gate runs in progress or queued, started before this one (GITHUB_RUN_ID),
# that have a configuration at one of this tree's cache keys; gate-plan.sh --wait ID... returns once none
# of those runs has its plan or a model job left, or after an hour, so this run's plan finds their
# passes cached rather than check them again.
# gate-plan.sh --seeds prints the JSON matrix of gate.yml's seeds job: each test of scripts/seeds.sh's
# list split into parts of about 120 s by its seconds, SEED_TIMES's row (the branch seed-times, gates'
# measures) else scripts/seed-times.tsv's (600 s unlisted), the time one process takes over all its seeds on
# a hosted runner; longest first, each part to the runner that would end it first: each rs-mac runner the
# plan counts as a hosted one's 4 processes at twice their speed, under the speed a well Mac runs at, so its
# parts end with the hosted ones' (a slower Mac, which its free cpu does not show, ends them later); sys2 at
# a hosted one's speed; each behind the jobs other runs have queued or running on its label, 300 s
# each over that label's runners, and as many hosted
# ones as take about 600 s each, at most the account's (HOSTED_JOBS, else scripts/dev/hosted-jobs) less the gate's test jobs and, with CONFORM=true, its
# conform jobs. A hosted job starts behind the hosted jobs other runs have queued or running, 300 s
# each over the account's runners less the nightly models' jobs, while the self-hosted runners take parts the
# whole time, so a backed-up account gives them more: a hosted runner's parts are one job, and a
# self-hosted one's are jobs of at most 900 s it takes in turn. Each job carries its planned seconds, and starts the
# units of the packages the change touches, or whose tests import a package it touches, before the rest.
# Only the tests of the packages reached() keeps for the change in CHANGED_FILE; [] when none is reached.
# Each runs the range the sweep's ledger at LEDGER (tools/sweep regress) says main passed last for it, as
# units carrying it as a fourth word; range 0, each test's own seeds, with no ledger.
# No random seeds: the same commit against the same main and ledger gives the same answer. scripts/dev/round.sh runs those before the gate.
# gate-plan.sh --seeds 1 2 prints such a matrix for each stage it names, a line each, from the one list of parts. Stage 1
# has those of the packages whose own files the change touches (a file in their directory or under their testdata), in hosted jobs of about 300 s.
# gate-plan.sh --tests prints the JSON matrix of gate.yml's test jobs: those of testjobs's list holding a package
# reached() keeps for the change in CHANGED_FILE (all of them with none given), and rest when scripts/raft-tests.sh,
# which rest's job runs, changes. gate-plan.sh --rest prints rest's packages, go list's but the named jobs'.
# gate-plan.sh --unseen fails when a Go file or a script reads outside its package in a way reached() can't follow (reads), and names it.
# KEPT, a file of scripts/gate-keep.sh --find, has units that passed at a commit from which only test files differ: --tests, --seeds and --conform
# leave those out and write the lines of what they left out to KEPT.out.
# gate-plan.sh --seeds-passed ID prints the seeded tests of which gate run ID's passed seeds jobs ran every seed of their own count,
# "package<TAB>test<TAB>job|job...".
# gate-plan.sh --passes LOG COMMAND... prints the JSON matrix of try.yml's passes job: the configurations LOG, the
# output of COMMAND, says passed ("ok   model/cfg: "), in jobs of at most 16, each with its key as the gate's plan
# computes it on this tree; [] unless COMMAND, after env and its VAR=VALUE words, is scripts/models.sh in ci mode
# with a CI_LIMIT, as its words or the environment set it (models.sh's 600 s with none), from 1 to the gate's 2000 s,
# and the gate's WORKERS and HEAP (models.sh's 4 and 4g), so a pass holds the budget at the gate's resources.
# gate-plan.sh --seed-times ID prints SEED_TIMES (default scripts/seed-times.tsv) refreshed from gate run ID's
# seeds jobs that have ended but the Mac's, whose speed varies too much to time a hosted runner by, in C's
# collation: each test's seconds over its own count, from all its parts there, rounded up; a test
# with no part there, or under 1 s of them, keeps its row, and a row that is not a whole number is dropped.
# gate-plan.sh --measured prints the seed-times.tsv of the newest seed-times artifact of a run pushed to a gate/ branch
# of this repository (the gate job uploads it, read by SEED_TIMES), nothing when there is none, and fails when
# GitHub does.
# gate-plan.sh --seed-report ID prints a Markdown table of gate run ID's seeded tests: each one's row, the seconds
# its parts took, and how many times its row's estimate they took off the Mac, scaled to all its parts, with FLAG past
# 1.5; "-" where every part ran on the Mac.
#
# Longest first, packed into jobs of at most 16 configurations and 300 s by their seconds in
# scripts/model-times.tsv, an unlisted one counted as 600 s, so a long check never starts last. Each
# job then goes to the runner that would end it first, as if every runner took its jobs in turn: the
# account's hosted ones, as many of them busy for about 900 s as the gate has other hosted jobs (its
# test jobs unless CODE=false, its conform jobs with CONFORM=true and SEEDS's hosted seeds jobs), the
# self-hosted ones busy for the seconds of SEEDS's jobs there, one gone for each hosted job of the
# nightly models workflow, one busy for 600 s for each hosted job other runs but a sweep (this plan's
# workflow step has just cancelled it) have running, as a try job holds its runner, and all of them
# behind the hosted jobs those runs have queued, 300 s each; while the Mac's are up (MAC_RUNNERS, set and kept fresh by scripts/mac-runners.sh) each of them at twice a
# hosted one's speed; and the SYS-2's sys2 at a hosted one's, given only jobs of at most 600 s so a busy
# box keeps them under CI_LIMIT. A self-hosted runner starts behind the jobs other runs have queued or
# running there, 300 s each. On a pull request, or when a GitHub call fails, a class of self-hosted
# runner gets nothing, and --earlier and --wait end, so a failure only makes the gate slower
# (docs/design/testing-clusters.md).
set -euo pipefail
cd "$(dirname "$0")/.."
hostedjobs=${HOSTED_JOBS:-$(cat scripts/dev/hosted-jobs)}
summary=${GITHUB_STEP_SUMMARY:-/dev/null}
trees=$(mktemp -d)
trap 'rm -rf "$trees"' EXIT
# seedtimes: the seconds the seeds plan reads, SEED_TIMES's measured rows over scripts/seed-times.tsv's, which holds a
# new test's first, in the file $times names; a row whose seconds are not a whole number is left out.
times=$trees/seed-times.tsv
seedtimes() {
	local st=${SEED_TIMES:-/dev/null}
	[ -r "$st" ] || st=/dev/null
	awk -F'\t' -v OFS='\t' '$3 ~ /^[0-9]+$/ { r[$1 OFS $2] = $3 } END { for (t in r) print t, r[t] }' scripts/seed-times.tsv "$st" >"$times"
}

# specs DIR CONFIG: the modules CONFIG's check reads (the models.sh deps of the tree at DIR), or every module of its
# model where deps fails or names a file that is not there.
specs() {
	local files LC_ALL=C
	# shellcheck disable=SC2086 # A path in models/ has no space.
	if files=$(LC_ALL=C "$1/scripts/models.sh" deps "$2" 2>/dev/null) && files=$(grep '\.tla$' <<<"$files") &&
		(cd "$1" && cat $files) >/dev/null 2>&1; then
		echo "$files"
	else
		(cd "$1" && printf '%s\n' models/"${2%%/*}"/*.tla)
	fi
}

# keys DIR [whole]: each ci and negative configuration of the tree at DIR, a tab and its cache key, a hash of
# every input of its result: the modules its check reads (with whole, every module of its model, as the keys up to
# 2026-12-17 were), the configuration and models.sh, which pins TLC and decides what passes. deps reads no more of a
# configuration than its "\* module:" line, so neighbours with the same one share a list. In C's collation, as on the
# runners, so a Mac computes the same keys.
keys() {
	local c cs files group='' last='' LC_ALL=C
	cs=$(cd "$1/models" && ls -- */ci*.cfg */neg-*.cfg) || return
	# One awk reads the module lines and one perl hashes, as a grep, a cat and a sha256sum per configuration spent most
	# of a plan in forks.
	# shellcheck disable=SC2086 # A path in models/ has no space.
	(cd "$1/models" && awk 'BEGIN { for (i = 1; i < ARGC; i++) { m = ""; while ((getline l <ARGV[i]) > 0) if (l ~ /^\\\* module:/) m = m " " l
		close(ARGV[i]); print ARGV[i] "\t" m } }' $cs) |
	while IFS=$'\t' read -r c m; do
		group="${c%%/*} ${2:-$m}"
		if [ "$group" != "$last" ]; then
			if [ "${2:-}" = whole ]; then
				files=$(cd "$1" && printf '%s\n' models/"${c%%/*}"/*.tla) || return
			else
				files=$(specs "$1" "$c") || return
			fi
			last=$group
		fi
		printf '%s\t%s\n' "$c" "${files//$'\n'/ }"
	done | (cd "$1" && perl -MDigest::SHA -ne 'chomp; my ($c, $f) = split /\t/; my $d = Digest::SHA->new(256);
		for my $p (split(/ /, $f), "models/$c", "scripts/models.sh") { open(my $h, "<", $p) or die "gate-plan: $p: $!\n"; $d->addfile($h) }
		(my $n = $c) =~ s{/}{-}; print "$c\tmodels-ci-$n-", $d->hexdigest, "\n"')
}

# The scripts that name source files or walk the tree. Lint alone runs model-gate, private-check, sizes and tidy, and is never left out; release and rwx-bench
# run in no gate; seeds.sh looks for a test only to name it in an error; this script reads them for the plan; the others name such files and open none.
readers='scripts/fault-cost.sh
scripts/gate-keep.sh
scripts/gate-plan.sh
scripts/gate-test.sh
scripts/lint.sh
scripts/mac-runners.sh
scripts/model-gate.sh
scripts/private-check.sh
scripts/release.sh
scripts/rwx-bench.sh
scripts/seeds.sh
scripts/sizes.sh
scripts/tidy.sh'
# reads DIRS: what each package of DIRS reads outside itself, "dir<TAB>path from the root": a path its files name by a "../" literal or a filepath.Join
# of ".." elements. "dir<TAB>*<TAB>file:line: form<TAB>line" is a read this can't follow, so the package counts as reading everything, and so does each that
# imports it, unless @excused has the line; --unseen, which lint runs, prints those.
reads() {
	# shellcheck disable=SC2086
	perl - $1 <<'P'
# A file, a line in it, and what that reads.
my @excused = (
	[qr{^internal/ops/audit_test\.go$}, qr{WalkDir\("\.\./\.\."|path != "\.\./\.\."}, "every _test.go file, which reached() knows of the root"],
	[qr{^internal/sim/seeds/liveness_test\.go$}, qr{parsePkg\(t, "\.\./\.\./\.\./"\+dir\)|packages\.Load\(.*, dir\)$}, "the seeded packages, which reached() knows of the root"],
	[qr{^cmd/rock-solid/bundle\.go$}, qr{os\.Getwd\(\)|exec\.Command\("go", "test", .*TestReplayBuildsScenario}, "debug replay's go test of internal/chunkstore, which no test runs"],
	[qr{^cmd/rock-solid/\w+_test\.go$}, qr{"/mnt/x/\.\./v1"|"/recorder/\.\./facts"|\\?"\.\./x/\\?"}, "nothing: a path of a mount, a URL or a bundle"],
	[qr{^internal/fsclient/}, qr{^(?!.*\b(?:filepath|path|os|fs)\.).*"\.\."}, "nothing: the parent's name, listed or looked up"],
	[qr{^tools/docsplit/}, qr{\]\((?:\.\./)+docs/|"git", "ls-files"}, "the tree, when run by hand; its tests read links in pages of their own"],
	[qr{^tools/(?:fleet|gomut)/main\.go$}, qr{exec\.Command(?:Context)?\((?:\w+(?:\.\w+)?, )?"(?:go|git)"|_test\\?\.go}, "the tree, when run by hand; its tests, a tree of their own"],
	[qr{^tools/salts/}, qr{Chdir\("\.\./\.\."\)|"internal/sim\.|packages\.Load\(|exec\.Command\("go", "test"}, "the tree, when run by hand; its test, that one named test of internal/loop/nettest is found"],
	[qr{^tools/sansio/}, qr{_test\.go|"(?:internal|cmd)/}, "the files go vet names, in lint"],
	[qr{^tools/sweep/}, qr{"\.\."|\.\./replay-}, "nothing: a range of times, and a command in an issue"],
);
for my $d (@ARGV) {
	for my $f (glob "$d/*.go") {
		open my $h, "<", $f or die "$f: $!"; my $s = do { local $/; <$h> };
		my @lines = split /\n/, $s;
		my $test = $f =~ /_test\.go$/; my $own = $test || $s =~ /^package main\b/m;
		while ($s =~ m{//[^\n]*|/\*.*?\*/|'(?:\\.|[^'\\\n])+'|filepath\.Join\(("\.\."(?:, "\.\.")*, "[^"]+")|("(?:\\.|[^"\\\n])*"|`[^`]*`)|\b(Getwd|runtime\.Caller|filepath\.Abs(?=\("\.?"\))|packages\.Load|build\.Import|WalkDir|filepath\.Walk|DirFS)\b}gs) {
			my ($join, $str, $call, $end) = ($1, $2, $3, $+[0]);
			my $before = substr $s, 0, $-[0]; my $n = $before =~ tr/\n//;
			my ($form, $p);
			if ($call) { $form = $call if $call !~ /Walk|DirFS/ || $d =~ m{^tools/} && !$test }
			elsif ($join) { ($p = $join) =~ s{", "}{/}g; $p =~ tr/"//d }
			elsif ($str) {
				my $v = substr $str, 1, -1;
				if ($str =~ m{^"\.\./}) { $p = $v }
				elsif ($v =~ m{(?:^|[^\w.])\.\./|/\.\.(?:[^\w.]|$)|^\.\.$|\bcd \.\.} || $v eq "PWD" || !$test && $v =~ m{_test\\?\.go} || !$test && $d =~ m{^tools/} && $v =~ m{^(?:internal|cmd)/}
					|| $v =~ /^(?:go|git)$|\b(?:go|git) [a-z]/ && $before =~ /exec\.Command(?:[^\n]|[,(]\n)*$/) { $form = $str }
			}
			if (defined $p) {
				my @o = split m{/}, $d;
				for (split m{/}, $p) { if ($_ eq "..") { pop @o } elsif ($_ ne "." && $_ ne "") { push @o, $_ } }
				print "$d\t", join("/", @o), "\n";
				# The root is more than reached() makes of it, a helper's path starts at the test that calls it, and a name cut short is another's.
				$form = $p if !@o || !$own || $p !~ m{/$} && substr($s, $end) =~ /^\s*\+/;
			}
			next if !defined $form || grep { $f =~ $_->[0] && $lines[$n] =~ $_->[1] } @excused;
			$form =~ s/\s+/ /g; (my $l = $lines[$n]) =~ s/\s+/ /g;
			print "$d\t*\t$f:", $n + 1, ": $form\t$l\n";
		}
	}
}
P
}

# reached: the packages with tests (their directories) that the change in CHANGED_FILE (one path a line) can reach,
# or "all". A package is reached when its test binary, built for Linux (go list -test -deps), holds a package whose
# files changed: a .go file in its directory, a file under its testdata, or one it embeds; when its own _test.go
# file or a file its tests embed changed, which no other test binary holds; or when a
# changed path is under one its own files name (reads), a glob by its
# directory (cmd/rock-solid's tests read docs/operator and blogs, internal/ops's docs/design); one naming the
# repository's root reads the seeded packages' .go files, as internal/sim/seeds's tests parse them, and every _test.go
# file, as internal/ops's do; and when it holds a package with a read that can't be followed. A line of
# scripts/seeds.sh's list that the change adds or removes, in SEEDS_DIFF (git diff -U0 of scripts/seeds.sh), reaches
# its own package. Every package is reached when the change touches go.mod or go.sum, gate.yml, gate-changes.sh, gate-test.sh, test-times.tsv, gate-keep.sh or this script, a line
# of seeds.sh off its list or seeds.sh with no SEEDS_DIFF, a .go file outside every package, a file under internal/,
# cmd/, tools/ or third_party/ that no package embeds or keeps in its testdata, or any other path not under docs/,
# blogs/, models/, scripts/, charts/ or .github/ and not a root .md file (go.work, a name git quotes); when a seeded
# package has no test binary; and when CHANGED_FILE is unset or empty or go list fails.
reached() {
	local changed list reads lists seeded own=
	changed=$(cat "${CHANGED_FILE:-/dev/null}" 2>/dev/null) || true
	if [ -z "$changed" ] || grep -qxE 'go\.(mod|sum)|scripts/(gate-(plan|changes|test|keep)\.sh|test-times\.tsv)|\.github/workflows/gate\.yml' <<<"$changed"; then
		echo all
		return
	fi
	list=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh)
	seeded=$(awk 'NF == 3 { print $1 }' <<<"$list" | sort -u)
	if grep -qx scripts/seeds.sh <<<"$changed"; then
		own=$(grep -v -e '^+++ ' -e '^--- ' "${SEEDS_DIFF:-/dev/null}" 2>/dev/null | grep '^[-+]' |
			list=$list awk 'BEGIN { n = split(ENVIRON["list"], l, "\n"); for (i = 1; i <= n; i++) on[l[i]] = 1 }
				/^[-+][^ \t]+ Test[^ \t]* [0-9]+$/ && (/^-/ || substr($0, 2) in on) { print substr($1, 2); next } { print "ALL" }')
		if [ -z "$own" ] || grep -qx ALL <<<"$own"; then
			echo all
			return
		fi
	fi
	lists=$(GOOS=linux go list -json -deps -test ./...) || { echo all; return; }
	reads=$(jq -r --arg root "$PWD/" 'select((.Dir // "" | startswith($root)) and (.ImportPath | test(" |\\.test$") | not)) | .Dir | ltrimstr($root)' <<<"$lists" | sort -u) &&
		reads=$(reads "$reads" | jq -Rn '[inputs | split("\t") | {dir: .[0], path: .[1]}]') || { echo all; return; }
	jq -rn --arg mod "$(go list -m)/" --arg root "$PWD/" --arg changed "$changed" --arg seeded "$seeded" --arg own "$own" --argjson reads "$reads" '
		[inputs] as $all
		| [$all[] | select((.Dir // "" | startswith($root)) and (.ImportPath | test(" |\\.test$") | not))
			| {dir: (.Dir | ltrimstr($root)), ip: .ImportPath, emb: (.EmbedFiles // []), temb: ((.TestEmbedFiles // []) + (.XTestEmbedFiles // []))}] as $pkgs
		| ($pkgs | map({key: .dir, value: .ip}) | from_entries) as $bydir
		| [$changed | split("\n")[] | select(. != "") | . as $f
			| test("^(docs|blogs|models|scripts|charts|\\.github)/|^[^/]*\\.md$") as $inert
			| (if test("/testdata/") then sub("/testdata/.*"; "") else (split("/") | .[:-1] | join("/")) end) as $d
			| if test("/testdata/") then ($bydir[$d] // (if $inert then empty else "ALL" end))
			  elif endswith("_test.go") then ($bydir[$d] | if . == null then "ALL" else . + " [test]" end)
			  elif endswith(".go") then ($bydir[$d] // "ALL")
			  elif test("^(internal|cmd|tools|third_party)/") then ([$pkgs[] | select(.dir + "/" + .emb[] == $f) | .ip] + [$pkgs[] | select(.dir + "/" + .temb[] == $f) | .ip + " [test]"]
				| if . == [] then "ALL" else .[] end)
			  elif $inert then empty
			  else "ALL" end] as $direct
		| [$all[] | select(.ImportPath | endswith(".test")) | {key: (.ImportPath | rtrimstr(".test")), value: [.Deps[] | sub(" .*"; "")]}]
		| group_by(.key) | map({key: .[0].key, value: (map(.value[]) + [.[0].key])}) | from_entries as $deps
		| ($own | split("\n") | map(select(. != ""))) as $owns
		| [$reads[] | select(.path == "*") | $mod + .dir] as $blind
		| if any($direct[]; . == "ALL") or any($seeded | split("\n")[] | select(. != ""); $deps[$mod + .] == null) then "all"
		  else ($changed | split("\n") | map(select(. != ""))) as $files
			| $deps | keys[] | select(startswith($mod)) | ltrimstr($mod) | . as $s
			| select(any($deps[$mod + $s][]; . as $d | any($direct[]; . == $d))
				or any($direct[]; . == $mod + $s + " [test]")
				or any($owns[]; . == $s)
				or any($deps[$mod + $s][]; . as $d | any($blind[]; . == $d))
				or any($reads[] | select(.dir == $s) | .path | sub("/[^/]*[*?%\\[].*$"; ""); . as $r
					| if $r == "" then any($files[]; endswith("_test.go") or endswith(".go") and ((split("/") | .[:-1] | join("/")) as $d | $seeded | split("\n") | any(. == $d)))
					  else any($files[]; . == $r or startswith($r + "/")) end))
		  end' <<<"$lists"
}

# The gate's test jobs, each to end within 15 minutes of a hosted runner: the slowest packages alone, those too long for that
# in parts (scripts/gate-test.sh), which must be all of 1/n to n/n, and the rest together.
testjobs='./internal/chunkstore#1/3
./internal/chunkstore#2/3
./internal/chunkstore#3/3
./cmd/rock-solid
./internal/fsclient#1/2
./internal/fsclient#2/2
./internal/disklog
./internal/node
rest'

# The gate's conformance jobs, "stage mode part": conform-part.sh's.
conformjobs='1 sweep scripted
1 sweep 0-6
1 sweep 7-13
1 sweep 14-20
1 sweep 21-27
1 sweep 28-33
1 sweep 34-39
2 plants slow
2 plants rest1
2 plants rest2
2 plants resend'
# A configuration of at most this many seconds in scripts/model-times.tsv is checked in stage 1.
quick=120

# drop KIND: its input, a unit of that kind a line, less those KEPT has, whose lines go to KEPT.out.
drop() {
	if [ -z "${KEPT:-}" ]; then cat; return; fi
	awk -F'\t' -v kind="$1" -v out="$KEPT.out" 'FILENAME == ARGV[1] { if ($1 == kind) kept[$2] = $0; next } $0 in kept { print kept[$0] >>out; next } { print }' "$KEPT" -
}
conformlist() { grep "^${STAGE:-}" <<<"$conformjobs" | cut -d' ' -f2- | drop conform; }

# gatejobs: how many hosted jobs the gate, or its stage STAGE, runs beside its model and seeds jobs: its test jobs, all in
# stage 2 (TESTS, the --tests plan, else all of them) unless CODE=false, and with CONFORM=true its conform jobs.
gatejobs() {
	local n=0
	[ "${CODE:-}" = false ] || [ "${STAGE:-}" = 1 ] || n=$(if [ -n "${TESTS:-}" ]; then jq length <<<"$TESTS"; else grep -c . <<<"$testjobs"; fi)
	[ "${CONFORM:-}" != true ] || n=$((n + $(conformlist | grep -c . || true)))
	echo "$n"
}

# seedlog ID [CONCLUSION]: the log lines of run ID's seeds jobs that have ended, or ended so, "job<TAB>-<TAB>line" as gh run view --log prints
# them, read job by job through the jobs API, 8 at a time: gh run view refuses a run in progress. A job whose log
# can't be read is left out. A newer gh refuses a log's escape sequences without --allow-escape-sequences, an older
# one has no such flag.
seedlog() {
	local d esc=
	d=$(mktemp -d "$trees/log.XXXXXX")
	case $(gh api --help 2>&1) in *--allow-escape-sequences*) esc=--allow-escape-sequences ;; esac
	gh api --paginate "repos/$GH_REPO/actions/runs/$1/jobs?per_page=100" \
		-q '.jobs[] | select(.status == "completed" and (.name | startswith("seeds ("))'"${2:+ and .conclusion == \"$2\"}"') | "\(.id) \(.name)"' |
		xargs -P 8 -I{} sh -c 'id=${1%% *}; gh api $2 "repos/$GH_REPO/actions/jobs/$id/logs" | awk -v n="${1#* }" "{ print n \"\t-\t\" \$0 }" >"$0/$id" || rm -f "$0/$id"' \
			"$d" {} "$esc" || true
	cat "$d"/* 2>/dev/null || true
}

case ${1:-} in
--passes)
	log=$2 limit=${CI_LIMIT:-600} workers=${WORKERS:-4} heap=${HEAP:-4g}
	shift 2
	while [ "${1:-}" = env ] || [[ ${1:-} == [A-Za-z_]*=* ]]; do
		case $1 in
		CI_LIMIT=*) limit=${1#*=} ;;
		WORKERS=*) workers=${1#*=} ;;
		HEAP=*) heap=${1#*=} ;;
		esac
		shift
	done
	# models.sh hands CI_LIMIT to perl's alarm, which reads it in decimal and takes 0 as no limit; bash reads a leading 0 as octal.
	if [ "${1:-}" != scripts/models.sh ] || [[ ${2:-ci} != ci ]] || ! [[ $limit =~ ^[1-9][0-9]*$ ]] || ((10#$limit > 2000)) ||
		[ "$workers" != 4 ] || [ "$heap" != 4g ]; then
		echo '[]'
		exit 0
	fi
	all=$(keys .)
	sed -n 's/^ok   \([^ :]*\): .*/\1\t&/p' "$log" | awk -F'\t' -v OFS='\t' 'NR == FNR { k[$1] = $2; next } $1 in k { print k[$1], $2 }' <(echo "$all") - |
		jq -Rnc '[inputs | split("\t") | {key: .[0], line: .[1]}] | unique_by(.key) | if length == 0 then [] else [range(0; length; 16) as $i | .[$i:$i+16] | {keys: map(.key), lines: map(.line)}] end'
	exit 0
	;;
--tests)
	keep=$(reached)
	echo "packages with tests the change reaches: $(paste -s -d ' ' - <<<"$keep")" >>"$summary"
	while read -r job; do
		if [ "$keep" = all ]; then
			echo "$job"
		elif [ "$job" = rest ]; then
			named=$(tr ' ' '\n' <<<"$testjobs" | grep -vx rest | sed 's|^\./||; s/#.*//')
			if grep -vxF "$named" <<<"$keep" | grep -q . || grep -qx scripts/raft-tests.sh "${CHANGED_FILE:-/dev/null}"; then echo rest; fi
		else
			for p in $job; do
				if p=${p#./} && grep -qx "${p%#*}" <<<"$keep"; then echo "$job"; break; fi
			done
		fi
	done <<<"$testjobs" | drop test | jq -Rnc '[inputs]'
	exit 0
	;;
--conform)
	[ "${CONFORM:-}" = true ] || { echo '[]'; exit 0; }
	conformlist | jq -Rnc '[inputs | split(" ") | {mode: .[0], part: .[1]}]'
	exit 0
	;;
--unseen)
	bad=$(reads "$(GOOS=linux go list -f '{{.Dir}}' ./... | sed "s|^$PWD/||")" | awk -F'\t' '$2 == "*" { print "  " $3 "\n      " $4 }')
	[ -z "$bad" ] || printf 'a read outside its package that the gate'"'"'s plan cannot follow, so that a change of what it reads could leave its job out:\n%s\nname the path by one "../" literal in a file of the package that reads it; else say in @excused of scripts/gate-plan.sh what the line reads\n' "$bad" >&2
	# A script is run from the root, where nothing tells its reads from its other words. Those of scripts/dev and the tests of scripts run on an agent's machine and in lint.
	got=$(git grep --untracked -lE '_test\\?\[?\.\]?go|[*]\.go|git grep|git ls-files|grep -[a-zA-Z]*r' -- 'scripts/*.sh' 'scripts/*.py' ':!scripts/dev' ':!scripts/*-test.sh' | grep -vxF "$readers" || true)
	[ -z "$got" ] || printf 'a script that reads or names the source files: no job that the gate may leave out runs it over another package'"'"'s; say so in $readers of scripts/gate-plan.sh:\n%s\n' "$got" >&2
	[ -z "$bad$got" ] || exit 1
	exit 0
	;;
--rest)
	go list ./... | grep -vxF "$(go list $(grep -vx rest <<<"$testjobs" | sed 's/#[^ ]*//g'))"
	exit 0
	;;
--measured)
	id=$(gh api "repos/$GH_REPO/actions/artifacts?name=seed-times&per_page=100" -q '[.artifacts[] | select((.expired | not)
		and .workflow_run.head_repository_id == .workflow_run.repository_id and (.workflow_run.head_branch | startswith("gate/")))] | max_by(.id) | .workflow_run.id // empty')
	[ -n "$id" ] || exit 0
	gh run download "$id" -n seed-times -D "$trees/measured"
	cat "$trees/measured/seed-times.tsv"
	exit 0
	;;
--seeds-passed)
	seedlog "$2" success | awk -F'\t' -v OFS='\t' 'FILENAME == ARGV[1] { if (split($0, l, " ") == 3) own[l[1] OFS l[2]] = l[3]; next }
		(m = split($3, w, " ")) >= 12 && w[2] == "ok" && w[5] == "part" && w[7] == "of" && w[9] == "seeds" && w[m] == "s" {
			t = w[3] OFS substr(w[4], 1, length(w[4]) - 1); if (!(t in own) || w[8] != own[t]) next
			split(w[6], k, "/"); if (k[1] !~ /^[0-9]+$/ || k[1] + 0 >= k[2] + 0 || (t, k[1], k[2]) in had) next
			had[t, k[1], k[2]]; n[t OFS k[2]]++; of[t OFS k[2]] = k[2]; if (index("|" jobs[t OFS k[2]] "|", "|" $1 "|") == 0) jobs[t OFS k[2]] = jobs[t OFS k[2]] (n[t OFS k[2]] > 1 ? "|" : "") $1 }
		END { for (i in n) if (n[i] == of[i]) { split(i, w, OFS); if (!(w[1] OFS w[2] in out)) print w[1], w[2], jobs[i]; out[w[1] OFS w[2]] } }' \
		<(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) - | LC_ALL=C sort
	exit 0
	;;
--seed-times)
	seedlog "$2" | awk -F'\t' -v OFS='\t' 'FILENAME == ARGV[1] { if ($3 ~ /^[0-9]+$/) old[$1 OFS $2] = $3; next }
		FILENAME == ARGV[2] { if (split($0, l, " ") == 3) own[l[1] OFS l[2]] = l[3]; next }
		$1 ~ /^seeds \(/ && $1 !~ /rs-mac/ && (m = split($3, w, " ")) >= 12 && w[2] == "ok" && w[5] == "part" && w[m - 2] == "in" {
			t = w[3] OFS substr(w[4], 1, length(w[4]) - 1); split(w[6], k, "/"); s[t] += w[m - 1]; seeds[t] += w[8] / k[2] }
		END { for (t in s) if (s[t] >= 1 && own[t]) { r = own[t] * s[t] / seeds[t]; old[t] = r > int(r) ? int(r) + 1 : r }
			for (t in old) print t, old[t] }' "${SEED_TIMES:-scripts/seed-times.tsv}" <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) - | LC_ALL=C sort
	exit 0
	;;
--seed-report)
	seedtimes
	echo "| test | row s | seeds s | x row | |"
	echo "|---|---:|---:|---:|---|"
	seedlog "$2" | awk -F'\t' 'FNR == 1 { file++ } file == 2 {
			if ($1 !~ /^seeds \(/ || (m = split($3, w, " ")) < 12 || w[2] != "ok" || w[m] != "s" || w[5] != "part") next
			t = w[3] " " substr(w[4], 1, length(w[4]) - 1); split(w[6], k, "/"); secs[t] += w[m - 1]
			if ($1 !~ /rs-mac/) { off[t] += w[m - 1]; parts[t]++; of[t] = k[2] }
			next }
		{ row[$1 " " $2] = $3 }
		END { for (t in secs) { x = parts[t] && row[t] > 0 ? off[t] * of[t] / parts[t] / row[t] : -1
				printf "| %s | %s | %s | %s | %s |\n", t, (t in row ? row[t] : "-"), int(secs[t]), (x < 0 ? "-" : sprintf("%.1f", x)), (x > 1.5 ? "FLAG" : "") } }' \
		"$times" - | sort -t'|' -k5,5nr
	exit 0
	;;
--earlier)
	[ "${EVENT:-}" != pull_request ] && [ "${RECHECK:-}" != true ] || exit 0
	mine=$(keys . | cut -f2)
	for status in in_progress queued; do
		gh run list --workflow gate.yml --status $status --limit 100 --json databaseId,event,headSha \
			-q '.[] | select(.event != "pull_request") | "\(.databaseId) \(.headSha)"' || echo "gate-plan --earlier: no $status gate runs listed" >&2
	done | while read -r id sha; do
		((id < ${GITHUB_RUN_ID:-0})) && { git cat-file -e "$sha^{commit}" 2>/dev/null || git fetch -q origin "$sha"; } &&
			mkdir "$trees/$id" && git archive "$sha" models scripts/models.sh 2>/dev/null | { tar -x -C "$trees/$id" && cat >/dev/null; } &&
			keys "$trees/$id" | cut -f2 | grep -xFf <(echo "$mine") >/dev/null && echo "$id"
	done | paste -s -d ' ' - || true
	exit 0
	;;
--wait)
	shift
	for _ in $(seq 20); do
		left=
		for id in "$@"; do
			n=$(gh api --paginate "repos/$GH_REPO/actions/runs/$id/jobs?per_page=100" | jq -s '[.[].jobs[]]
				| if any(.[]; .name == "plan") then [.[] | select((.name == "plan" or (.name | startswith("models"))) and .status != "completed")] | length else 1 end') || n=0
			((n == 0)) || left+=" $id"
		done
		echo "earlier gate runs still checking:${left:- none}"
		[ -n "$left" ] || exit 0
		sleep "${WAIT_SECS:-180}"
	done
	exit 0
	;;
esac

passed= api=up
[ "${RECHECK:-}" = true ] || [ "${1:-}" = --self-hosted ] || [ "${1:-}" = --seeds ] || passed=$(gh cache list --key models-ci- --limit 10000 --json key,ref \
	-q '.[] | select(.ref == "refs/heads/main" or (.ref | test("^refs/heads/(gate|try)/"))) | .key') || passed= api=down
# A pass saved under a whole-model key counts under the key its configuration has at the last commit with such keys
# (docs/tech-debts.md, "Model passes under whole-model keys").
whole=${WHOLE_KEYS:-1181121a3531aa5ec2ec2da91b9545a3308ef4cf}
if [ -n "$passed" ]; then
	if { git cat-file -e "$whole^{commit}" 2>/dev/null || git fetch -q --depth 1 origin "$whole"; } && mkdir "$trees/whole" &&
		git archive "$whole" models scripts/models.sh | { tar -x -C "$trees/whole" && cat >/dev/null; } &&
		carried=$(paste <(keys "$trees/whole" | cut -f2) <(keys "$trees/whole" whole | cut -f2) | awk 'NR == FNR { p[$0]; next } $2 in p { print $1 }' <(echo "$passed") -); then
		passed+=$'\n'$carried
	else
		echo "gate-plan: no tree of $whole, so passes saved under whole-model keys are not counted" >&2
	fi
fi

# sys2 is also the conform and conform-explore runner: it takes nothing while a run of either is queued or
# running, nor in the hour before either's cron, as one starting after this plan could hold its jobs for hours.
mac=0 sys2=0 busy=
# jobs_of <run> <jq filter of a job>
jobs_of() {
	if [ -n "${GH_SNAPSHOT:-}" ]; then jq -r --arg id "$1" '.jobs[$id] // [] | .[] | '"$2" "$GH_SNAPSHOT"
	else gh api --paginate "repos/$GH_REPO/actions/runs/$1/jobs?per_page=100" -q ".jobs[] | $2"; fi
}
if [ "${EVENT:-}" != pull_request ] && [ $api = up ]; then
	mac=0
	# MAC_RUNNERS is "N@epoch:F", the Mac's runner count, the heartbeat scripts/mac-runners.sh refreshes every
	# 2 minutes while their listeners live, and the cpu its ledger has free of all but the runners' and the
	# fleet's jobs: a Mac asleep or gone 10 minutes gets no job, which would wait 24 h, and a runner's job books
	# 4 cpu there, so the plan counts one runner per 4 free, as agents' runs holding the cores would hold a job
	# planned for an idle Mac. With no ":F" every runner counts.
	at=${MAC_RUNNERS:-} at=${at#*@}
	[[ ${MAC_RUNNERS:-} == *@* ]] && (($(date -u +%s) - ${at%:*} < 600)) && mac=${MAC_RUNNERS%%@*}
	[[ $at != *:* ]] || mac=$((mac < ${at#*:} / 4 ? mac : ${at#*:} / 4))
	if [ "${SYS2_ONLINE:-}" = yes ] || systemctl is-active --quiet "actions.runner.${GH_REPO/\//-}.sys2" 2>/dev/null; then sys2=1; fi
	# A cron's day of week is * or a list of days, 0 or 7 Sunday.
	now=$(date -u +%H%M) dow=$(date -u +%w)
	while read -r cm ch cd; do
		[ "$cd" != '*' ] || cd=0,1,2,3,4,5,6
		for d in ${cd//,/ }; do
			(((d * 1440 + ch * 60 + cm - dow * 1440 - 10#${now:0:2} * 60 - 10#${now:2} + 10080) % 10080 >= 60)) || sys2=0
		done
	done < <(sed -nE 's/^ *- cron: "([0-9]+) ([0-9]+) [^ ]+ [^ ]+ ([^ "]+)".*/\1 \2 \3/p' .github/workflows/conform.yml .github/workflows/conform-explore.yml 2>/dev/null)
	for w in conform.yml conform-explore.yml; do
		if [ -n "${GH_SNAPSHOT:-}" ]; then runs=$(jq -r --arg w "/$w" '.runs[] | select((.path | endswith($w)) and .status != "completed") | .status' "$GH_SNAPSHOT") || sys2=0
		else runs=$(gh run list --workflow $w --limit 20 --json status -q '.[] | select(.status != "completed") | .status') || sys2=0; fi
		[ -z "${runs:-}" ] || sys2=0
	done
	# The plan runs on the box, where a sys2 job shares work.slice's 10 threads at Nice 19 with the soak, boxrun's
	# runs and the fleet, none of which yields to it: sys2 counts only while the 1-minute load is at most 6, beside
	# which its four processes still ran seeds faster than a hosted runner's (testing-clusters.md, "Where model jobs run").
	# SYS2_LOAD, for tests, stands in for the load; no /proc/loadavg (tryrun on the Mac) leaves sys2 as it is.
	load=${SYS2_LOAD-$(cut -d' ' -f1 /proc/loadavg 2>/dev/null || true)}
	if [ -n "$load" ] && awk -v l="$load" 'BEGIN { exit !(l > 6) }'; then sys2=0; fi
	me=${GITHUB_RUN_ID:-0}
	q='.[] | [.databaseId, .workflowName] | @tsv'
	if [ -n "${GH_SNAPSHOT:-}" ]; then
		others=$(jq -r '[.runs[] | select(.status != "completed") | {databaseId: .id, workflowName: (.path | split("/")[-1] | rtrimstr(".yml"))}] | '"$q" "$GH_SNAPSHOT") || mac=0 sys2=0 others=
	else
		others=$(gh run list --status queued --limit 100 --json databaseId,workflowName -q "$q" &&
			gh run list --status in_progress --limit 100 --json databaseId,workflowName -q "$q") || mac=0 sys2=0 others=
	fi
	while IFS=$'\t' read -r id workflow; do
		[ -n "$id" ] && [ "$id" != "$me" ] && [ "$workflow" != sweep ] || continue
		# A models job holds its runner for hours, and its queued hosted ones but plan wait on its max-parallel, not for a runner.
		sel='select(.status != "completed")'
		[ "$workflow" != models ] || sel='select(.status == "in_progress" or (.status != "completed" and (.name == "plan" or any(.labels[]; . == "self-hosted"))))'
		labels=$(jobs_of "$id" "$sel"'
			| if any(.labels[]; . == "self-hosted") then .labels[] | select(. == "rs-mac" or . == "sys2")
			  else "hosted", (if .status == "in_progress" then "running" else "queued" end) end') ||
			{ mac=0 sys2=0; break; }
		[ "$workflow" != models ] || labels=$(sed -e 's/^hosted$/nightly/' -e '/^running$/d' <<<"$labels")
		busy+=$labels$'\n'
	done <<<"$others"
fi
if [ "${1:-}" = --self-hosted ]; then
	m=$((mac - $(grep -cx rs-mac <<<"$busy" || true))) s=$((sys2 - $(grep -cx sys2 <<<"$busy" || true)))
	echo "rs-mac $((m > 0 ? m : 0)) sys2 $((s > 0 ? s : 0))"
	exit 0
fi
if [ "${1:-}" = --seeds ]; then
	shift
	h=$(grep -cx hosted <<<"$busy" || true) n=$(grep -cx nightly <<<"$busy" || true) q=$(grep -cx queued <<<"$busy" || true)
	# Running hosted jobs delay ours only while no runner is free, which a queued one shows.
	wait=$((q > 0 ? h * 300 / (n < hostedjobs ? hostedjobs - n : 1) : 0))
	# pack: the jobs for the list of parts on stdin.
	pack() {
		jq -c --argjson hostedjobs "$hostedjobs" --argjson mac "$mac" --argjson sys2 "$sys2" --argjson fixed "$(gatejobs)" --argjson wait "$wait" --argjson each "$([ "${STAGE:-}" = 1 ] && echo 300 || echo 600)" --arg stage "${STAGE:-}" \
			--argjson bm "$(grep -cx rs-mac <<<"$busy" || true)" --argjson bs "$(grep -cx sys2 <<<"$busy" || true)" "$packjq"
	}
	packjq='[.[] | split(" ") | select($stage == "" or .[0] == $stage)
			| {unit: (.[3:] | join(" ")), secs: (.[1] | tonumber), near: (.[2] == "1")}]
		| sort_by(-.secs) as $units
		| ([$units[].secs] | add // 0) as $total
		| 8 as $macrate
		| (if $mac > 0 then $bm * 300 / $mac else 0 end) as $dm | ($bs * 300) as $ds
		| ([1, ([(($total - $mac * $macrate * ([0, $each + $wait - $dm] | max) - $sys2 * 4 * ([0, $each + $wait - $ds] | max)) / (4 * $each) | ceil), $hostedjobs - $fixed] | min)] | max) as $hosted
		| reduce $units[] as $u ([range($mac) | {runner: "rs-mac", rate: $macrate, load: ($dm * $macrate), units: []}] + [range($sys2) | {runner: "sys2", rate: 4, load: ($ds * 4), units: []}]
				+ [range($hosted) | {runner: "hosted", rate: 4, load: ($wait * 4), units: []}];
			(to_entries | min_by((.value.load + $u.secs) / .value.rate) | .key) as $i
			| .[$i].load += $u.secs | .[$i].units += [$u])
		| map(. as $r | reduce (.units | sort_by([(.near | not), -.secs]))[] as $u ([];
				if length > 0 and ($r.runner == "hosted" or .[-1].load + $u.secs <= $r.rate * 900) then .[-1].load += $u.secs | .[-1].units += [$u.unit]
				else . + [{load: $u.secs, units: [$u.unit]}] end)
			| to_entries[] | {k: .key, runner: $r.runner, secs: (.value.load / $r.rate | floor), units: (.value.units | join("\n"))})
		| sort_by(.k) | to_entries
		| map({name: "\(if $stage == "" then "" else $stage + "." end)\(.key + 1)\(if .value.runner == "hosted" then "" else " \(.value.runner)" end)"} + (.value | del(.k)))'
	seedtimes
	# A self-hosted job is planned at most 900 s, the --minutes 15 a Mac runner's RS_WRAP books in the Mac's ledger:
	# its 60-minute timeout also covers its wait there (12-08: up to 11.5 minutes), and 12-08's ran up to 2.25 times
	# their plan. A runner given more takes its jobs one after another.
	keep=$(reached | grep -xF "$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print $1 }'; echo all)" | paste -s -d ' ' -) || true
	echo "seeded packages the change reaches: ${keep:-none}" >>"$summary"
	[ -n "$keep" ] || { for s in "${@:-}"; do echo '[]'; done; exit 0; }
	regress=$([ -z "${LEDGER:-}" ] || go run ./tools/sweep regress "$LEDGER") || regress=
	cur=$(head -n 1 <<<"$regress")
	echo "regression range ${cur:-0}$(awk 'NR > 1 { printf "%s %s %s", (NR == 2 ? "; held back by a failure on main:" : ","), $1, $2 }' <<<"$regress")" >>"$summary"
	touched=$(awk 'NR == FNR { d = $0; if (!sub("/testdata/.*", "", d)) sub("/[^/]*$", "", d); dirs[d] = 1; next }
		NF == 3 && $1 in dirs { print $1 }' "${CHANGED_FILE:-/dev/null}" <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) | sort -u)
	# The seeded packages the change touches or whose tests import a package it touches, where its failures most likely are:
	# their units start first in each job, so a failure ends the gate minutes after it starts, not at its end. Longest first
	# within each kind keeps the job's end where it was.
	mod=$(go list -m 2>/dev/null || true)/
	near=$(GOOS=linux go list -f '{{.ImportPath}}{{range .Imports}} {{.}}{{end}}{{range .TestImports}} {{.}}{{end}}{{range .XTestImports}} {{.}}{{end}}' \
		$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk 'NF == 3 { print "./" $1 }' | sort -u) 2>/dev/null |
		awk -v mod="$mod" 'NR == FNR { d = $0; if (!sub("/testdata/.*", "", d)) sub("/[^/]*$", "", d); dirs[mod d] = 1; next }
			{ for (i = 1; i <= NF; i++) if ($i in dirs) { print substr($1, length(mod) + 1); next } }' "${CHANGED_FILE:-/dev/null}" - | paste -s -d ' ' -) || near=
	echo "seeded packages whose units start first in their jobs: ${near:-none}" >>"$summary"
	echo "seeded packages the change touches, whose units are stage 1's: $(paste -s -d ' ' - <<<"${touched:-none}")" >>"$summary"
	unitsjq='[inputs | split(" ") | {pkg: .[0], test: .[1], n: (.[2] | tonumber), secs: (.[3] | tonumber), tail: (.[4:] | map(" " + .) | add // "")}
			| ([.n, ([1, (.secs / 120 | ceil)] | max)] | min) as $k | . as $t | range($k)
			| "\(if $touched | contains(" \($t.pkg) ") then 1 else 2 end) \($t.secs / $k) \(if $near | contains(" \($t.pkg) ") then 1 else 0 end) \($t.pkg) \($t.test) \(.)/\($k)\($t.tail)"]'
	# A test KEPT has leaves the list, whose count comes from seeds.sh again.
	tests=$(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh | awk -v keep=" $keep " 'NF == 3 && (keep == " all " || index(keep, " " $1 " ")) { print $1, $2 }' | drop seeds |
		awk 'FILENAME == ARGV[1] { on[$0]; next } NF == 3 && ($1 " " $2) in on' - <(sed -n '/^tests="$/,/^"$/p' scripts/seeds.sh) | while read -r pkg test n; do
		secs=$(awk -v p="$pkg" -v t="$test" '$1 == p && $2 == t { print $3 }' "$times")
		secs=${secs:-600}
		r=$(awk -v t="$test" -v r="${cur:-0}" 'NR > 1 && $1 == t { r = $2 } END { print r }' <<<"$regress")
		[ "$r" = 0 ] && r= || r=" $r"
		printf '%s %s %s %s%s\n' "$pkg" "$test" "$n" "$secs" "$r"
	done)
	parts=$(jq -Rnc --arg near " $near " --arg touched " $(paste -s -d ' ' - <<<"$touched") " "$unitsjq" <<<"$tests")
	for s in "${@:-}"; do STAGE=$s pack <<<"$parts"; done
	exit 0
fi
echo "self-hosted: $mac rs-mac, $sys2 sys2; other runs' jobs: $(grep -cx hosted <<<"$busy" || true) hosted ($(grep -cx running <<<"$busy" || true) running, $(grep -cx queued <<<"$busy" || true) queued) and $(grep -cx nightly <<<"$busy" || true) nightly models ones, $(grep -cx rs-mac <<<"$busy" || true) rs-mac, $(grep -cx sys2 <<<"$busy" || true) sys2" >>"$summary"

# Not read from a process substitution, whose failure set -e ignores: an empty plan skips the models job.
all=$(keys .)
todo=$(awk -F'\t' -v OFS='\t' -v summary="$summary" -v stage="${STAGE:-}" -v quick=$quick 'FILENAME == ARGV[1] { p[$0]; next } FILENAME == ARGV[2] { secs[$1] = $2; next }
	FILENAME == ARGV[3] { done[$0]; next } $2 in done { next }
	$2 in p { print "skip " $1 ": a pass is cached" >>summary; next } stage == 1 && !($1 in secs && secs[$1] <= quick) { next } { print $1, $2, secs[$1] }' \
	<(echo "$passed") scripts/model-times.tsv <(jq -r '.[].keys | fromjson[]' <<<"${DONE:-[]}") <(echo "$all"))
# Counted apart from the list above, so one it drops for no reason fails the plan; stage 1 leaves the rest to stage 2's plan.
if [ "${STAGE:-}" = 1 ]; then skipped=$(($(grep -c . <<<"$all") - $(grep -c . <<<"$todo" || true)))
else skipped=$(cut -f2 <<<"$all" | grep -cxFf <(echo "$passed"; jq -r '.[].keys | fromjson[]' <<<"${DONE:-[]}") || true); fi
echo "$(grep -c . <<<"$todo" || true) configurations to check, $skipped $([ "${STAGE:-}" = 1 ] && echo "skipped or left to stage 2" || echo skipped)" >>"$summary"
seeds=${SEEDS:-[]}
other=$(($(gatejobs) + $(jq '[.[] | select(.runner == "hosted")] | length' <<<"$seeds")))
seedsmac=$(jq '[.[] | select(.runner == "rs-mac") | .secs] | add // 0' <<<"$seeds")
seedssys2=$(jq '[.[] | select(.runner == "sys2") | .secs] | add // 0' <<<"$seeds")

jobs=$(printf '%s' "$todo" | jq -Rnc '[inputs | split("\t") | {config: .[0], key: .[1], secs: (.[2] // "" | if . == "" then 600 else tonumber end)}]
	| sort_by(-.secs) as $all
	| def pack($most): reduce $all[] as $c ([];
		(map(.secs + $c.secs <= $most and (.configs | length) < 16) | index(true)) as $i
		| if $i == null then . + [{secs: $c.secs, configs: [$c.config], keys: [$c.key]}]
		  else .[$i].secs += $c.secs | .[$i].configs += [$c.config] | .[$i].keys += [$c.key] end);
	  # GitHub starts none of a matrix of more than 256 jobs, and says so nowhere.
	  first((300, 600, 1200, 1800) as $most | pack($most) | select(length <= 256 or $most == 1800))
	| reduce .[] as $j ({out: [], slots: (
		  [range($hostedjobs) | {runner: "hosted", speed: 1, max: 1e9, free: ((if . < $other then 900 else 0 end) + (if . >= $hostedjobs - $busy.nightly then 3600 elif . >= $hostedjobs - $busy.nightly - $busy.running then 600 else 0 end)
			+ ($busy.hosted - $busy.running) * 300 / $hostedjobs)}]
		  + [range($mac) | {runner: "rs-mac", speed: 2, max: 1e9, free: (($seedsmac + $busy.mac * 300 / 2) / $mac)}]
		  + [range($sys2) | {runner: "sys2", speed: 1, max: 600, free: ($seedssys2 + $busy.sys2 * 300)}])};
		(.slots | to_entries | map(select(.value.max >= $j.secs)) | min_by(.value.free + $j.secs / .value.speed) | .key) as $i
		| .slots[$i].free += $j.secs / .slots[$i].speed
		| .out += [{name: ($j.configs[0] + (if ($j.configs | length) > 1 then " and \($j.configs | length - 1) more" else "" end)),
			configs: ($j.configs | join(" ")), keys: ($j.keys | tojson), runner: .slots[$i].runner}])
	| .out' \
	--argjson hostedjobs "$hostedjobs" --argjson other "$other" --argjson seedsmac "$seedsmac" --argjson seedssys2 "$seedssys2" --argjson mac "$mac" --argjson sys2 "$sys2" \
	--argjson busy "{\"hosted\": $(grep -cx hosted <<<"$busy" || true), \"running\": $(grep -cx running <<<"$busy" || true), \"nightly\": $(grep -cx nightly <<<"$busy" || true), \"mac\": $(grep -cx rs-mac <<<"$busy" || true), \"sys2\": $(grep -cx sys2 <<<"$busy" || true)}")
n=$(cd models && ls -- */ci*.cfg */neg-*.cfg | grep -c .)
[ $(($(jq '[.[].configs | split(" ")[]] | length' <<<"$jobs") + skipped)) -eq "$n" ] ||
	{ echo "gate-plan: planned and cached configurations are not the $n of models/" >&2; exit 1; }
jq -r 'group_by(.runner) | map("\(.[0].runner): \(length) jobs") | join(", ")' <<<"$jobs" >>"$summary"
echo "$jobs"
