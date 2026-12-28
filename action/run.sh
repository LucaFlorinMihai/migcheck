#!/usr/bin/env bash
# Runs migcheck on the migrations a pull request adds, writes the report to the
# job summary and keeps it in one comment on the pull request. action.yml starts
# it with exec, so that the signals of a cancelled job reach it.
#
# Reads the inputs of action.yml from MIGCHECK_* variables. Exits with the
# highest exit code of migcheck, or 2 if it could not run.
set -euo pipefail

trim() {
	local s=$1
	s=${s#"${s%%[![:space:]]*}"}
	printf '%s' "${s%"${s##*[![:space:]]}"}"
}

# "migrations: |" in YAML leaves a newline at the end.
MIGCHECK_MIGRATIONS=$(trim "${MIGCHECK_MIGRATIONS-}")
# Each use of the action on a pull request has a comment of its own.
key=$(printf '%s\n' "$MIGCHECK_MIGRATIONS" "${MIGCHECK_SCHEMA-}" "${MIGCHECK_PG-}" | cksum)
marker="<!-- migcheck ${key%% *} -->"
comment_limit=65536

# Kept out of the environment of migcheck and Docker.
api_token=${MIGCHECK_TOKEN-}
unset MIGCHECK_TOKEN

pr=      # set once there is a pull request to comment on
reported= # set once the report is in the job summary
status=2 # anything that ends the script early means "could not measure"
child=   # migcheck, while it runs
log=     # tail, which copies the stderr of migcheck to the job log
muted=   # the token that turns workflow commands on again

work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/migcheck.XXXXXX") || exit 2
report=$work/report.md

finish() {
	set +e
	trap '' INT TERM
	# A background job ignores SIGINT, so migcheck gets SIGTERM. It then removes
	# its container, which takes a moment: publish meanwhile, then wait.
	if [ -n "$child" ]; then kill -TERM "$child" 2>/dev/null; fi
	# Nothing of migcheck may reach the log once commands are on again.
	if [ -n "$log" ]; then
		kill "$log" 2>/dev/null
		wait "$log" 2>/dev/null
	fi
	if [ -n "$muted" ]; then printf '\n::%s::\n' "$muted"; fi
	if [ -z "$reported" ]; then
		stop_report "${stop_reason:-The action failed; the job log says why.}"
		publish "$report"
	fi
	if [ -n "$child" ]; then wait "$child"; fi
	rm -rf "$work"
	exit "$status"
}
trap finish EXIT

interrupted() {
	status=2
	stop_reason='The run was cancelled or timed out before it finished.'
	exit
}
trap interrupted INT TERM

# escape encodes a value for a workflow command, which ends at the line.
escape() {
	local s=${1//'%'/%25}
	s=${s//$'\r'/%0D}
	printf '%s' "${s//$'\n'/%0A}"
}

die() {
	stop_reason=$1
	echo "::error::$(escape "migcheck: $1")"
	exit 2
}

# code_block fences text with more backticks than it contains in a row.
code_block() {
	local fence='```'
	while [[ $1 == *"$fence"* ]]; do fence+='`'; done
	printf '%s\n%s\n%s\n' "$fence" "$1" "$fence"
}

# code_span is code_block for text inside a line.
code_span() {
	local s=${1//[[:cntrl:]]/ } fence='`'
	if [ -z "$s" ]; then
		printf '(none)'
		return
	fi
	while [[ $s == *"$fence"* ]]; do fence+='`'; done
	if [[ $s == '`'* || $s == *'`' ]]; then s=" $s "; fi
	printf '%s%s%s' "$fence" "$s" "$fence"
}

# header starts a report. The commit shows when a comment is out of date.
header() {
	local head=${MIGCHECK_HEAD_SHA-}
	printf '%s\nCommit %s, migrations %s.\n' "$marker" \
		"$(code_span "${head:0:7}")" "$(code_span "$MIGCHECK_MIGRATIONS")"
}

# stop_report keeps the results that the report already has.
stop_report() {
	if [ ! -s "$report" ]; then header >"$report"; fi
	printf '\n## migcheck could not run\n\n' >>"$report"
	code_block "$1" >>"$report"
}

# publish FILE [update] appends the report to the job summary and puts it in the
# comment. With "update" it changes an existing comment but does not add one. The
# callers set status after it: a report that nobody can see must not pass.
publish() {
	# A signal from here on would leave the report half published.
	trap '' INT TERM
	cat "$1" >>"$GITHUB_STEP_SUMMARY"
	reported=1
	if [ -n "$pr" ]; then
		comment "$1" "${2-}"
	fi
}

gh_api() { GH_TOKEN=$api_token gh api "$@"; }

# own_comments prints the IDs of the comments with the marker that the user of
# the token wrote; anyone can post the marker. fullDatabaseId has 64 bits.
own_comments() {
	local query='query($owner: String!, $name: String!, $number: Int!, $endCursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      comments(first: 100, after: $endCursor) {
        nodes { fullDatabaseId viewerDidAuthor body }
        pageInfo { hasNextPage endCursor }
      }
    }
  }
}'
	gh_api graphql --paginate -f query="$query" \
		-f owner="${GITHUB_REPOSITORY%/*}" -f name="${GITHUB_REPOSITORY#*/}" -F number="$pr" \
		--jq ".data.repository.pullRequest.comments.nodes[] | select(.viewerDidAuthor and (.body | startswith(\"$marker\"))) | .fullDatabaseId"
}

comment() {
	if [ "${MIGCHECK_HEAD_REPO-}" != "$GITHUB_REPOSITORY" ]; then
		echo '::notice::migcheck does not comment on pull requests from forks; the report is in the job summary.'
		return
	fi
	local comments=repos/$GITHUB_REPOSITORY/issues ids id head body=$1
	local failed='::warning::migcheck could not comment on the pull request (does the job have "pull-requests: write"?); the report is in the job summary.'

	if [ "$(wc -c <"$body")" -gt "$comment_limit" ]; then
		body=$work/comment.md
		{
			head -n 2 "$1"
			printf '\n**The report is too long for a comment and is cut here. The job summary has all of it.**\n'
			# iconv -c drops a character that the cut left incomplete.
			tail -n +3 "$1" | head -c $((comment_limit - 1000)) | iconv -c -f UTF-8 -t UTF-8 || true
		} >"$body"
	fi

	if ! ids=$(own_comments); then
		echo "$failed"
		return
	fi
	id=${ids%%$'\n'*}
	if [ -z "$id" ] && [ "$2" = update ]; then return; fi
	# An older run that finishes late must not replace a newer report.
	if ! head=$(gh_api "repos/$GITHUB_REPOSITORY/pulls/$pr" --jq .head.sha); then
		echo "$failed"
		return
	fi
	if [ "$head" != "$MIGCHECK_HEAD_SHA" ]; then
		echo '::notice::migcheck does not comment: the pull request has a newer commit than the one checked here. The report is in the job summary.'
		return
	fi
	if [ -n "$id" ]; then
		gh_api --method PATCH "$comments/comments/$id" -F body=@- <"$body" >/dev/null || echo "$failed"
	else
		gh_api --method POST "$comments/$pr/comments" -F body=@- <"$body" >/dev/null || echo "$failed"
	fi
}

check_event() {
	case ${GITHUB_EVENT_NAME-} in
	pull_request) pr=$MIGCHECK_PR ;;
	pull_request_target) die 'migcheck does not run on pull_request_target: its default checkout has none of the changes of the pull request, and running the SQL of a pull request with a write token is unsafe. Use the pull_request event.' ;;
	*) die "migcheck runs on the pull_request event only, not on ${GITHUB_EVENT_NAME-}." ;;
	esac
}

# find_base sets base to the commit that HEAD is compared with.
find_base() {
	local missing='the checkout does not hold the pull request and its history: use the default "ref" of actions/checkout and set "fetch-depth: 0".'
	git rev-parse -q --verify HEAD >/dev/null || die 'no git checkout: run actions/checkout before migcheck.'
	if [ "$(git rev-parse -q --verify 'HEAD^2' || true)" = "$MIGCHECK_HEAD_SHA" ]; then
		# The merge commit of the pull request. The base SHA of the event can be
		# older than the branch that was merged.
		base=$(git rev-parse -q --verify 'HEAD^1') || die "$missing"
	else
		git merge-base --is-ancestor "$MIGCHECK_HEAD_SHA" HEAD || die "$missing"
		base=$(git merge-base "$MIGCHECK_BASE_SHA" HEAD) || die "$missing"
	fi
}

# files_in COMMIT PATHSPEC lists the files of a commit that match.
files_in() {
	git diff --name-only --no-renames "$(git hash-object -t tree /dev/null)" "$1" -- "$2"
}

# find_added fills the array added with the new migrations, 9_x before 10_x.
find_added() {
	local pattern=":(glob)$MIGCHECK_MIGRATIONS"
	local syntax='It is a git glob from the root of the repository, such as db/migrations/*.sql, without {a,b}.'
	# An empty pattern would match every file.
	[ -n "$MIGCHECK_MIGRATIONS" ] || die "the input \"migrations\" is empty. $syntax"
	# Without --no-renames a migration that resembles a deleted one is skipped.
	git diff -z --name-only --no-renames --diff-filter=A "$base" HEAD -- "$pattern" >"$work/added"
	LC_ALL=C sort -zV "$work/added" >"$work/sorted"
	mapfile -d '' added <"$work/sorted"
	# A wrong pattern must not pass. The base commit counts, so that a pull
	# request may delete every migration.
	if [ ${#added[@]} -eq 0 ] && [ -z "$(files_in HEAD "$pattern")$(files_in "$base" "$pattern")" ]; then
		die "the pattern '$MIGCHECK_MIGRATIONS' of the input \"migrations\" matches no file. $syntax"
	fi
}

# plain_utf8 prints a SQL file as UTF-8 without a byte order mark, so that files
# can be joined. PowerShell writes UTF-16.
plain_utf8() {
	case $(head -c 3 "$1" | od -An -tx1 | tr -d ' \n') in
	efbbbf) tail -c +4 "$1" ;;
	fffe* | feff*) iconv -f UTF-16 -t UTF-8 "$1" ;;
	*) cat "$1" ;;
	esac
}

# set_options fills the array options from the optional inputs.
set_options() {
	options=()
	if [ -n "${MIGCHECK_SEED-}" ]; then options+=(--seed "$MIGCHECK_SEED"); fi
	local line
	while IFS= read -r line || [ -n "$line" ]; do
		line=$(trim "$line")
		if [ -n "$line" ]; then options+=(--rows "$line"); fi
	done <<<"${MIGCHECK_ROWS-}"
	if [ -n "${MIGCHECK_TX-}" ]; then options+=(--tx "$MIGCHECK_TX"); fi
	if [ -n "${MIGCHECK_MAX_BLOCK-}" ]; then options+=(--max-block "$MIGCHECK_MAX_BLOCK"); fi
	if [ -n "${MIGCHECK_PG-}" ]; then options+=(--pg "$MIGCHECK_PG"); fi
}

# check_one runs migcheck on a migration, adds its result to the report and
# raises status to its exit code.
check_one() {
	local file=$1 schema=$2 code=0 errors message
	# Lines of the log that start with "::" are commands to the runner, and the
	# output of migcheck quotes the pull request.
	muted=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
	echo "::stop-commands::$muted"
	printf '==> %s\n' "$file"
	# In the background, because bash runs a trap only between commands, or
	# while it waits. tail shows the progress until migcheck exits.
	: >"$work/err"
	"${MIGCHECK_BIN:-migcheck}" run "./$file" --schema "$schema" \
		${options[@]+"${options[@]}"} --format markdown \
		>"$work/out" 2>>"$work/err" &
	child=$!
	tail -n +1 -s 0.1 -f --pid="$child" "$work/err" &
	log=$!
	wait "$log"
	log=
	wait "$child" || code=$?
	child=
	cat "$work/out"
	printf '\n::%s::\n' "$muted"
	muted=

	echo >>"$report"
	if [ "$code" -le 1 ]; then
		cat "$work/out" >>"$report"
	else
		errors=$'\n'$(cat "$work/err")
		if [ "$code" -eq 2 ] && [[ $errors == *$'\nmigcheck: '* ]]; then
			message="migcheck: ${errors#*$'\nmigcheck: '}"
		else
			message="migcheck stopped with exit code $code:$(tail -n 20 <<<"$errors")"
			code=2
		fi
		printf '## ERROR\n\nmigcheck could not measure this migration:\n\n' >>"$report"
		code_block "$file"$'\n'"$message" >>"$report"
	fi
	if [ "$code" -gt "$worst" ]; then worst=$code; fi
}

check_event
find_base
find_added

if [ ${#added[@]} -eq 0 ]; then
	header >"$report"
	printf '\nThis pull request adds no new migrations.\n' >>"$report"
	publish "$report" update
	status=0
	exit
fi

git cat-file blob "$base:$MIGCHECK_SCHEMA" >"$work/base_schema" ||
	die "the schema '$MIGCHECK_SCHEMA' is not in the base commit $base. It is read from the base commit, not from the pull request, so it has to be merged first."
plain_utf8 "$work/base_schema" >"$work/schema.sql" ||
	die "cannot convert '$MIGCHECK_SCHEMA' to UTF-8."

set_options
worst=0
header >"$report"
for file in "${added[@]}"; do
	check_one "$file" "$work/schema.sql"
	# The next migration runs on the schema that has this one. The lone ";" ends
	# a last statement that has none, which psql would otherwise join with what
	# follows. A RESET, because a schema or migration may leave search_path
	# changed.
	printf '\n;\nRESET search_path;\n' >>"$work/schema.sql"
	plain_utf8 "./$file" >>"$work/schema.sql" || die "cannot convert './$file' to UTF-8."
done

publish "$report"
status=$worst
