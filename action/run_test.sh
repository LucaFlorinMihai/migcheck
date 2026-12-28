#!/usr/bin/env bash
# Tests action/run.sh in temporary git repositories, with a fake migcheck and a
# fake gh in PATH. Needs only bash, git, coreutils and iconv.
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/run.sh
tmp=$(mktemp -d)
trap 'cd /; rm -rf "$tmp"' EXIT

# Nothing of the user's git setup is read or written.
export HOME="$tmp/home" GIT_CONFIG_GLOBAL="$tmp/home/.gitconfig" GIT_CONFIG_NOSYSTEM=1
export GIT_AUTHOR_NAME=test GIT_AUTHOR_EMAIL=test@example.com
export GIT_COMMITTER_NAME=test GIT_COMMITTER_EMAIL=test@example.com
mkdir -p "$HOME" "$tmp/bin" "$tmp/runner"
printf '[init]\n\tdefaultBranch = main\n' >"$GIT_CONFIG_GLOBAL"

# The fake migcheck keeps its arguments, environment and schema. A line in the
# migration picks its result.
cat >"$tmp/bin/migcheck" <<'FAKE'
#!/usr/bin/env bash
n=1
while [ -e "$FAKE_LOG/$n.args" ]; do n=$((n + 1)); done
printf '%s\n' "$@" >"$FAKE_LOG/$n.args"
env >"$FAKE_LOG/$n.env"
file=$2 prev=
for arg in "$@"; do
	if [ "$prev" = --schema ]; then cp "$arg" "$FAKE_LOG/$n.schema"; fi
	prev=$arg
done
name=${file##*/}
echo "::warning::from the migration"
echo "progress for $name" >&2
content=$(tr -d '\000' <"$file")
case $content in
*FAKE:blocks*) printf '## BLOCKS `%s`\n' "$name"; exit 1 ;;
*FAKE:error*)
	printf 'migcheck: load the schema: ```\nsyntax error near ````\n' >&2
	exit 2 ;;
*FAKE:crash*) echo 'panic: boom' >&2; exit 3 ;;
*FAKE:sleep*)
	# Like migcheck, it needs a moment to remove its container when stopped.
	sleep 60 &
	nap=$!
	trap 'kill $nap; echo "::error::said while stopping" >&2; sleep 2; : >"$FAKE_LOG/cleaned"; exit 2' TERM
	: >"$FAKE_LOG/sleeping"
	wait $nap ;;
*FAKE:long*)
	printf '## OK `%s`\n' "$name"
	for ((i = 0; i < 7000; i++)); do echo "line $i é"; done ;;
*) printf '## OK `%s`\n' "$name" ;;
esac
FAKE

# The fake gh keeps its calls and holds the comments of the pull request, one
# directory each. It answers by the kind of call; in place of jq it applies the
# parts of the filter that run.sh relies on.
cat >"$tmp/bin/gh" <<'FAKE'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"$FAKE_LOG/gh.calls"
printf '%s\n' "${GH_TOKEN-}" >>"$FAKE_LOG/gh.tokens"
if [ -n "${FAKE_GH_FAIL-}" ]; then echo 'HTTP 403' >&2; exit 1; fi

# list MINE prints the IDs of the comments that start with the marker of the
# filter, with MINE=1 only those of the token's user.
list() {
	local marker=${filter#*'startswith("'} comment
	marker=${marker%%'")'*}
	for comment in "$FAKE_SERVER"/*; do
		[ -d "$comment" ] || continue
		[[ $(<"$comment/body") == "$marker"* ]] || continue
		if [ "$1" = 1 ] && [ "$(<"$comment/author")" != me ]; then continue; fi
		echo "${comment##*/}"
	done
}
filter= path= prev=
for arg in "$@"; do
	if [ "$prev" = --jq ]; then filter=$arg; fi
	if [[ $arg == repos/* ]]; then path=$arg; fi
	prev=$arg
done

case $* in
*'--method POST '*)
	n=5000000001
	while [ -e "$FAKE_SERVER/$n" ]; do n=$((n + 1)); done
	mkdir -p "$FAKE_SERVER/$n"
	echo me >"$FAKE_SERVER/$n/author"
	cat >"$FAKE_LOG/gh.body"
	cp "$FAKE_LOG/gh.body" "$FAKE_SERVER/$n/body" ;;
*'--method PATCH '*)
	cat >"$FAKE_LOG/gh.body"
	cp "$FAKE_LOG/gh.body" "$FAKE_SERVER/${path##*/}/body" ;;
'api graphql '*)
	if [[ $filter == *.viewerDidAuthor* ]]; then list 1; else list 0; fi ;;
*/pulls/*)
	if [ -n "${FAKE_HEAD_FAIL-}" ]; then echo 'HTTP 502' >&2; exit 1; fi
	echo "${FAKE_HEAD-$MIGCHECK_HEAD_SHA}" ;;
*) list 0 ;;
esac
FAKE
chmod +x "$tmp/bin/migcheck" "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH"

check=
fail() {
	printf 'FAIL: %s: %s\n' "$check" "$1" >&2
	if [ -f "$tmp/out" ]; then
		echo '--- output of run.sh ---' >&2
		cat "$tmp/out" >&2
	fi
	exit 1
}
trap 'fail "command failed at line $LINENO"' ERR
set -E

equal() { [ "$1" = "$2" ] || fail "$3: got '$1', want '$2'"; }
has() { [[ $(<"$1") == *"$2"* ]] || fail "${1##*/} lacks '$2'"; }
lacks() { [[ $(<"$1") != *"$2"* ]] || fail "${1##*/} has '$2'"; }
bytes() { od -An -c "$1"; }
same() { [ "$(bytes "$1")" = "$(bytes "$2")" ] || fail "${1##*/} differs from ${2##*/}: $(bytes "$1")"; }

# put writes a file of the repository; the text is a printf format.
put() {
	mkdir -p "$(dirname "$repo/$1")"
	printf -- "$2" >"$repo/$1"
}
commit() {
	git -C "$repo" add -A
	git -C "$repo" commit -qm "$1"
}

# new_repo starts a check: a base commit on main and an empty branch pr.
new_repo() {
	check=$1
	repo=$tmp/repos/${check//[^a-z0-9]/_}
	rm -rf "$tmp/server"
	git init -q -b main "$repo"
	put db/schema.sql 'CREATE TABLE t (id int); -- base'
	put migrations/1_init.sql 'CREATE TABLE t (id int);\n'
	commit base
	base_sha=$(git -C "$repo" rev-parse HEAD)
	git -C "$repo" checkout -qb pr
}

# merge_checkout leaves what actions/checkout leaves for a pull request: a merge
# of the head into the base branch.
merge_checkout() {
	head_sha=$(git -C "$repo" rev-parse pr)
	git -C "$repo" checkout -q --detach main
	git -C "$repo" merge -q --no-ff -m merge pr
}

# start runs a script in $repo in the background. The arguments are NAME=value
# settings that replace the ones below, then the command.
start() {
	log=$tmp/log
	rm -rf "$log"
	mkdir -p "$log" "$tmp/server"
	: >"$tmp/summary"
	# A background job ignores SIGINT, and bash cannot trap an ignored signal.
	(cd "$repo" && exec env --default-signal=INT \
		FAKE_LOG="$log" FAKE_SERVER="$tmp/server" \
		GITHUB_EVENT_NAME=pull_request GITHUB_REPOSITORY=acme/shop \
		GITHUB_STEP_SUMMARY="$tmp/summary" RUNNER_TEMP="$tmp/runner" \
		MIGCHECK_BASE_SHA="$base_sha" MIGCHECK_HEAD_SHA="$head_sha" \
		MIGCHECK_HEAD_REPO=acme/shop MIGCHECK_PR=7 MIGCHECK_TOKEN=secret-token \
		MIGCHECK_MIGRATIONS='migrations/*.sql' MIGCHECK_SCHEMA=db/schema.sql \
		MIGCHECK_ROWS= MIGCHECK_SEED= MIGCHECK_TX= MIGCHECK_MAX_BLOCK= MIGCHECK_PG= \
		"$@") >"$tmp/out" 2>&1 &
	started=$!
}
finish_run() {
	code=0
	wait "$started" || code=$?
}

# run runs run.sh and waits for it. The arguments are settings, as for start.
run() {
	start "$@" bash "$script"
	finish_run
}

# marked checks the first two lines of a report: the marker, then the commit and
# the pattern.
marked() {
	local lines
	mapfile -t lines <"$1"
	[[ ${lines[0]} =~ ^'<!-- migcheck '[0-9]+' -->'$ ]] || fail "first line of ${1##*/}: ${lines[0]}"
	equal "${lines[1]}" "Commit \`${head_sha:0:7}\`, migrations \`${2-migrations/*.sql}\`." "second line of ${1##*/}"
}

# comment ID AUTHOR puts a comment with the marker of the last report on the
# fake pull request.
comment() {
	mkdir -p "$tmp/server/$1"
	echo "$2" >"$tmp/server/$1/author"
	printf '%s\nan old report\n' "$marker" >"$tmp/server/$1/body"
}
last_marker() { head -n 1 "$tmp/summary"; }

runs() {
	local n=0
	while [ -e "$log/$((n + 1)).args" ]; do n=$((n + 1)); done
	echo "$n"
}
ran() {
	local args
	mapfile -t args <"$log/$1.args"
	echo "${args[1]}"
}
# arguments prints those of the first run from number $1 on, with X for the path
# of the joined schema.
arguments() {
	local args i
	mapfile -t args <"$log/1.args"
	for ((i = 1; i < ${#args[@]}; i++)); do
		if [ "${args[i - 1]}" = --schema ]; then args[i]=X; fi
	done
	echo "${args[*]:$1}"
}

new_repo "only added migrations, also with spaces"
put 'migrations/2 add column.sql' 'ALTER TABLE t ADD a int;\n'
put migrations/1_init.sql 'CREATE TABLE t (id bigint);\n'
put migrations/sub/3_nested.sql 'SELECT 1;\n'
put other/4_other.sql 'SELECT 1;\n'
commit pr
merge_checkout
run
equal "$code" 0 'exit code'
equal "$(runs)" 1 'runs of migcheck'
equal "$(ran 1)" './migrations/2 add column.sql' 'migration'
equal "$(arguments 0)" \
	'run ./migrations/2 add column.sql --schema X --format markdown' 'arguments without optional inputs'

new_repo "optional inputs"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
run MIGCHECK_ROWS=$'orders=5\r\n\n  public.t=10  \n' MIGCHECK_SEED=db/seed.sql \
	MIGCHECK_TX=none MIGCHECK_MAX_BLOCK=2s MIGCHECK_PG=16
equal "$code" 0 'exit code'
equal "$(arguments 2)" \
	'--schema X --seed db/seed.sql --rows orders=5 --rows public.t=10 --tx none --max-block 2s --pg 16 --format markdown' 'arguments'

new_repo "schema from the base commit"
put db/schema.sql 'CREATE TABLE changed_by_the_pr (id int);\n'
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
run
printf 'CREATE TABLE t (id int); -- base' >"$tmp/want"
same "$log/1.schema" "$tmp/want"

new_repo "earlier migrations join the schema, 9 before 10"
put migrations/10_b.sql 'SELECT 10;\n'
put migrations/9_a.sql 'SELECT 9; -- no newline'
put migrations/11_c.sql 'SELECT 11;\n'
commit pr
merge_checkout
run
equal "$(ran 1) $(ran 2) $(ran 3)" './migrations/9_a.sql ./migrations/10_b.sql ./migrations/11_c.sql' 'order'
printf 'CREATE TABLE t (id int); -- base\n;\nRESET search_path;\nSELECT 9; -- no newline' >"$tmp/want"
same "$log/2.schema" "$tmp/want"
printf '\n;\nRESET search_path;\nSELECT 10;\n' >>"$tmp/want"
same "$log/3.schema" "$tmp/want"

new_repo "UTF-16 and byte order marks become UTF-8"
utf16() { printf '\377\376'; printf "$1" | iconv -f UTF-8 -t UTF-16LE; }
git -C "$repo" checkout -q main
utf16 'CREATE TABLE café (id int);\r\n' >"$repo/db/schema.sql"
commit 'utf-16 schema'
git -C "$repo" checkout -q -B pr
utf16 'SELECT 1;\r\n' >"$repo/migrations/2_a.sql"
put migrations/3_b.sql '\357\273\277SELECT 2;\n'
put migrations/4_c.sql 'SELECT 3;\n'
commit pr
merge_checkout
run
equal "$code" 0 'exit code'
printf 'CREATE TABLE café (id int);\r\n' >"$tmp/want"
same "$log/1.schema" "$tmp/want"
printf '\n;\nRESET search_path;\nSELECT 1;\r\n\n;\nRESET search_path;\nSELECT 2;\n' >>"$tmp/want"
same "$log/3.schema" "$tmp/want"

new_repo "renamed and similar files are still checked"
rm "$repo/migrations/1_init.sql"
put migrations/2_init.sql 'CREATE TABLE t (id int);\n'
commit pr
merge_checkout
run
equal "$(runs)" 1 'runs of migcheck'
equal "$(ran 1)" './migrations/2_init.sql' 'migration'

# The base branch gets a migration and a schema change after the pull request
# branched off.
move_base() {
	put migrations/2_mine.sql 'SELECT 1;\n'
	commit pr
	git -C "$repo" checkout -q main
	put migrations/3_theirs.sql 'SELECT 2;\n'
	put db/schema.sql 'CREATE TABLE newer (id int);\n'
	commit theirs
}

new_repo "base moved on, merge checkout"
move_base
merge_checkout
run # the event still has the old base SHA
equal "$(runs)" 1 'runs of migcheck'
equal "$(ran 1)" './migrations/2_mine.sql' 'migration'
has "$log/1.schema" newer

new_repo "base moved on, head checkout"
move_base
head_sha=$(git -C "$repo" rev-parse pr)
git -C "$repo" checkout -q pr
run MIGCHECK_BASE_SHA="$(git -C "$repo" rev-parse main)"
equal "$code" 0 'exit code'
equal "$(runs)" 1 'runs of migcheck'
equal "$(ran 1)" './migrations/2_mine.sql' 'migration'
has "$log/1.schema" '-- base'

new_repo "shallow checkout"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
full=$repo
git -C "$full" branch -f merged HEAD
repo=$tmp/repos/depth1
git clone -q --depth 1 --branch merged "file://$full" "$repo"
run
equal "$code" 2 'exit code'
equal "$(runs)" 0 'runs of migcheck'
has "$tmp/out" 'fetch-depth: 0'
has "$tmp/summary" 'fetch-depth: 0'
marked "$tmp/summary"
repo=$tmp/repos/depth2
git clone -q --depth 2 --branch merged "file://$full" "$repo"
run
equal "$code" 0 'exit code with depth 2'
equal "$(runs)" 1 'runs of migcheck with depth 2'

new_repo "other events"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
for event in push pull_request_target; do
	run GITHUB_EVENT_NAME=$event
	equal "$code" 2 "exit code for $event"
	equal "$(runs)" 0 "runs of migcheck for $event"
	[ ! -e "$log/gh.calls" ] || fail "gh called for $event"
	has "$tmp/summary" 'pull_request'
done
has "$tmp/summary" 'unsafe'

new_repo "schema missing in the base commit"
put db/new.sql 'CREATE TABLE t (id int);\n'
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
run MIGCHECK_SCHEMA=db/new.sql
equal "$code" 2 'exit code'
equal "$(runs)" 0 'runs of migcheck'
has "$tmp/summary" 'db/new.sql'
has "$tmp/summary" 'base commit'
has "$log/gh.body" 'base commit'
marked "$log/gh.body"

new_repo "highest exit code, report written and posted"
put migrations/2_ok.sql 'SELECT 1;\n'
put migrations/3_blocks.sql '-- FAKE:blocks\n'
commit pr
merge_checkout
run
equal "$code" 1 'exit code'
has "$tmp/summary" '## OK `2_ok.sql`'
has "$tmp/summary" '## BLOCKS `3_blocks.sql`'
marked "$tmp/summary"
same "$log/gh.body" "$tmp/summary"
has "$log/gh.calls" 'api graphql --paginate'
has "$log/gh.calls" 'comments(first: 100, after: $endCursor)'
has "$log/gh.calls" 'pageInfo { hasNextPage endCursor }'
has "$log/gh.calls" '-F number=7'
has "$log/gh.calls" 'select(.viewerDidAuthor and'
has "$log/gh.calls" '.fullDatabaseId'
lacks "$log/gh.calls" databaseId' '
has "$log/gh.calls" 'repos/acme/shop/pulls/7 --jq .head.sha'
has "$log/gh.calls" '--method POST repos/acme/shop/issues/7/comments'
lacks "$log/gh.calls" PATCH
equal "$(sort -u "$log/gh.tokens")" secret-token 'token of gh'
lacks "$log/1.env" secret-token

new_repo "output of migcheck cannot command the runner"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
run
token= inside= quoted=0
while IFS= read -r line; do
	case $line in
	'::stop-commands::'*) token=${line#::stop-commands::} inside=1 ;;
	"::$token::") inside= ;;
	*'from the migration'* | *'progress for'*)
		[ -n "$inside" ] || fail "'$line' is outside stop-commands"
		quoted=$((quoted + 1)) ;;
	esac
done <"$tmp/out"
[ ${#token} -ge 16 ] || fail "token '$token' is short"
[ -z "$inside" ] || fail 'commands are not resumed'
[ "$quoted" -ge 2 ] || fail 'the output of migcheck is not in the log'
has "$tmp/out" 'progress for 2_a.sql'

new_repo "error report"
put migrations/2_error.sql '-- FAKE:error\n'
put migrations/3_blocks.sql '-- FAKE:blocks\n'
put migrations/4_crash.sql '-- FAKE:crash\n'
commit pr
merge_checkout
run
equal "$code" 2 'exit code'
equal "$(runs)" 3 'runs of migcheck'
# The fence is longer than the four backticks of the message.
printf '%s\n' '`````' 'migrations/2_error.sql' 'migcheck: load the schema: ```' 'syntax error near ````' '`````' >"$tmp/want"
fenced=
while IFS= read -r line; do
	if [ "$line" = '`````' ]; then
		echo "$line"
		if [ -n "$fenced" ]; then break; fi
		fenced=1
	elif [ -n "$fenced" ]; then
		echo "$line"
	fi
done <"$tmp/summary" >"$tmp/got"
same "$tmp/got" "$tmp/want"
lacks "$tmp/summary" 'progress for 2_error'
has "$tmp/summary" '## BLOCKS `3_blocks.sql`'
has "$tmp/summary" 'panic: boom'
has "$tmp/summary" 'exit code 3'
same "$log/gh.body" "$tmp/summary"

# A green job without a report would read as "nothing blocks".
new_repo "a summary that cannot be written"
put migrations/2_ok.sql 'SELECT 1;\n'
commit pr
merge_checkout
run GITHUB_STEP_SUMMARY="$tmp/missing/summary"
equal "$code" 2 'exit code'
equal "$(grep -c -e '--method POST ' "$log/gh.calls")" 1 'comments'
marked "$log/gh.body"
has "$log/gh.body" '## OK `2_ok.sql`'
has "$log/gh.body" 'migcheck could not run'

new_repo "no new migrations and a summary that cannot be written"
put other/2_other.sql 'SELECT 1;\n'
commit pr
merge_checkout
run GITHUB_STEP_SUMMARY="$tmp/missing/summary"
equal "$code" 2 'exit code'
marked "$log/gh.body"
has "$log/gh.body" 'migcheck could not run'

new_repo "comment is updated, not repeated"
put migrations/2_blocks.sql '-- FAKE:blocks\n'
commit pr
merge_checkout
run
marker=$(last_marker)
rm -rf "$tmp/server"
comment 5000000041 me
run
equal "$code" 1 'exit code'
has "$log/gh.calls" '--method PATCH repos/acme/shop/issues/comments/5000000041 '
lacks "$log/gh.calls" POST
has "$log/gh.body" '## BLOCKS'

check="API failure keeps the exit code"
run FAKE_GH_FAIL=1
equal "$code" 1 'exit code'
has "$tmp/out" '::warning::'
has "$tmp/summary" '## BLOCKS'

check="fork"
run MIGCHECK_HEAD_REPO=someone/shop
equal "$code" 1 'exit code'
[ ! -e "$log/gh.calls" ] || fail 'gh called for a fork'
has "$tmp/out" '::notice::'
has "$tmp/summary" '## BLOCKS'

new_repo "a file that cannot be converted keeps the results so far"
put migrations/2_blocks.sql '-- FAKE:blocks\n'
put migrations/3_bad.sql '\377\376A'
commit pr
merge_checkout
run
equal "$code" 2 'exit code'
has "$tmp/summary" '## BLOCKS `2_blocks.sql`'
has "$tmp/summary" "cannot convert './migrations/3_bad.sql' to UTF-8"
marked "$tmp/summary"

new_repo "long report"
put migrations/2_long.sql '-- FAKE:long\n'
commit pr
merge_checkout
run
equal "$code" 0 'exit code'
[ "$(wc -c <"$tmp/summary")" -gt 65536 ] || fail 'the summary is cut'
[ "$(wc -c <"$log/gh.body")" -le 65536 ] || fail 'the comment is too long'
marked "$log/gh.body"
has "$log/gh.body" 'job summary'
iconv -f UTF-8 -t UTF-8 "$log/gh.body" >/dev/null || fail 'the comment is not UTF-8'

new_repo "no new migrations"
put migrations/1_init.sql 'CREATE TABLE t (id bigint);\n'
commit pr
merge_checkout
run
equal "$code" 0 'exit code'
equal "$(runs)" 0 'runs of migcheck'
lacks "$log/gh.calls" '--method'
lacks "$tmp/out" '::warning::'

check="no new migrations, old comment"
marked "$tmp/summary"
marker=$(last_marker)
comment 41 me
run
equal "$code" 0 'exit code'
has "$log/gh.calls" '--method PATCH repos/acme/shop/issues/comments/41 '
has "$log/gh.body" 'adds no new migrations'
has "$tmp/summary" 'This pull request adds no new migrations.'
marked "$log/gh.body"

new_repo "base branch checked out"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
head_sha=$(git -C "$repo" rev-parse pr)
git -C "$repo" checkout -q main
run
equal "$code" 2 'exit code'
equal "$(runs)" 0 'runs of migcheck'
lacks "$tmp/summary" 'adds no new migrations'
has "$tmp/summary" 'default "ref"'
has "$tmp/summary" 'fetch-depth: 0'
marked "$log/gh.body"

# The step of action.yml, run the way the runner runs it, gets the signals of a
# cancelled job: SIGINT, then SIGTERM.
new_repo "stopped by a signal"
put migrations/2_blocks.sql '-- FAKE:blocks\n'
put migrations/3_sleep.sql '-- FAKE:sleep\n'
commit pr
merge_checkout
action=${script%/action/run.sh}
step=
while IFS= read -r line; do
	if [[ $line == *'run: MIGCHECK_BIN='* ]]; then step=${line#*run: }; fi
done <"$action/action.yml"
[ -n "$step" ] || fail 'no step in action.yml'
echo "$step" >"$tmp/step.sh"
mkdir -p "$tmp/runner/migcheck-bin"
cp "$tmp/bin/migcheck" "$tmp/runner/migcheck-bin/migcheck"
for signals in 'INT TERM' TERM; do
	check="stopped by $signals"
	rm -rf "$tmp/server"
	start GITHUB_ACTION_PATH="$action" bash --noprofile --norc -eo pipefail "$tmp/step.sh"
	for ((i = 0; i < 300; i++)); do
		[ -e "$log/sleeping" ] && break
		sleep 0.1
	done
	[ -e "$log/sleeping" ] || fail 'migcheck did not start'
	for signal in $signals; do
		kill -"$signal" "$started"
		sleep 1
	done
	finish_run
	equal "$code" 2 'exit code'
	[ -e "$log/cleaned" ] || fail 'the script did not stop migcheck and wait for it'
	has "$tmp/summary" '## BLOCKS `2_blocks.sql`'
	has "$tmp/summary" 'cancelled or timed out'
	marked "$tmp/summary"
	same "$log/gh.body" "$tmp/summary"
	out=$(<"$tmp/out")
	token=${out##*'::stop-commands::'}
	token=${token%%$'\n'*}
	has "$tmp/out" "::$token::"
	[[ ${out##*"::$token::"} != *'said while stopping'* ]] || fail 'output of migcheck after commands are on again'
	equal "$(echo "$tmp/runner"/migcheck.*)" "$tmp/runner/migcheck.*" 'work folders left'
done

new_repo "a newer head on the pull request"
put migrations/2_blocks.sql '-- FAKE:blocks\n'
commit pr
merge_checkout
run FAKE_HEAD=0123456789012345678901234567890123456789
equal "$code" 1 'exit code'
lacks "$log/gh.calls" '--method'
has "$tmp/out" '::notice::'
has "$tmp/summary" '## BLOCKS'
run FAKE_HEAD_FAIL=1
equal "$code" 1 'exit code'
lacks "$log/gh.calls" '--method'
has "$tmp/out" '::warning::'

new_repo "a comment by someone else with our marker"
put migrations/2_blocks.sql '-- FAKE:blocks\n'
commit pr
merge_checkout
run
marker=$(last_marker)
rm -rf "$tmp/server"
comment 900 stranger
run
has "$log/gh.calls" '--method POST '
lacks "$log/gh.calls" PATCH
run
has "$log/gh.calls" '--method PATCH repos/acme/shop/issues/comments/5000000001 '

new_repo "two uses on one pull request"
git -C "$repo" checkout -q main
put other/1.sql 'SELECT 1;\n'
commit other
git -C "$repo" checkout -q -B pr
put migrations/2_blocks.sql '-- FAKE:blocks\n'
commit pr
merge_checkout
run
marker=$(last_marker)
run MIGCHECK_MIGRATIONS='other/*.sql'
equal "$code" 0 'exit code'
lacks "$log/gh.calls" '--method'
[ "$(last_marker)" != "$marker" ] || fail 'the same marker for other migrations'
run MIGCHECK_PG=16
has "$log/gh.calls" '--method POST '
[ "$(last_marker)" != "$marker" ] || fail 'the same marker for another pg'
run MIGCHECK_SCHEMA=migrations/1_init.sql
[ "$(last_marker)" != "$marker" ] || fail 'the same marker for another schema'

new_repo "a pattern that matches nothing"
put migrations/2_a.sql 'SELECT 1;\n'
commit pr
merge_checkout
for pattern in 'migration/*.sql' 'migrations/*.{sql,psql}' '' $' \n'; do
	check="pattern '$pattern'"
	run MIGCHECK_MIGRATIONS="$pattern"
	equal "$code" 2 'exit code'
	equal "$(runs)" 0 'runs of migcheck'
	lacks "$tmp/summary" 'adds no new migrations'
	has "$tmp/summary" 'git glob from the root of the repository'
	has "$tmp/summary" '{a,b}'
done
run MIGCHECK_MIGRATIONS='migration/*.sql'
has "$tmp/summary" "'migration/*.sql'"
check="pattern with a trailing newline"
run MIGCHECK_MIGRATIONS=$'migrations/*.sql\n'
equal "$code" 0 'exit code'
equal "$(runs)" 1 'runs of migcheck'
marked "$tmp/summary"

new_repo "all migrations deleted"
rm "$repo/migrations/1_init.sql"
commit pr
merge_checkout
run
equal "$code" 0 'exit code'
has "$tmp/summary" 'adds no new migrations'

echo 'PASS'
