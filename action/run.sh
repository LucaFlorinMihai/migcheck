#!/usr/bin/env bash
# Runs migcheck on the migrations a pull request adds, writes the report to the
# job summary and keeps it in one comment on the pull request.
#
# Reads the inputs of action.yml from MIGCHECK_* variables. Exits with the
# highest exit code of migcheck, or 2 if it could not run.
set -euo pipefail

marker='<!-- migcheck -->'
comment_limit=65536

# Kept out of the environment of migcheck and Docker.
api_token=${MIGCHECK_TOKEN-}
unset MIGCHECK_TOKEN

pr=      # set once there is a pull request to comment on
reported= # set once the report is published
status=2 # anything that ends the script early means "could not measure"

work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/migcheck.XXXXXX") || exit 2
report=$work/report.md

finish() {
	set +e
	if [ -z "$reported" ]; then
		stop_report "${stop_reason:-The action failed; the job log says why.}"
		publish "$report"
	fi
	rm -rf "$work"
	exit "$status"
}
trap finish EXIT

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

# stop_report keeps the results that the report already has.
stop_report() {
	if [ ! -s "$report" ]; then echo "$marker" >"$report"; fi
	printf '\n## migcheck could not run\n\n' >>"$report"
	code_block "$1" >>"$report"
}

# publish FILE [update] appends the report to the job summary and puts it in the
# comment. With "update" it changes an existing comment but does not add one.
publish() {
	reported=1
	cat "$1" >>"$GITHUB_STEP_SUMMARY"
	if [ -n "$pr" ]; then
		comment "$1" "${2-}"
	fi
}

gh_api() { GH_TOKEN=$api_token gh api "$@"; }

comment() {
	if [ "${MIGCHECK_HEAD_REPO-}" != "$GITHUB_REPOSITORY" ]; then
		echo '::notice::migcheck does not comment on pull requests from forks; the report is in the job summary.'
		return
	fi
	local comments=repos/$GITHUB_REPOSITORY/issues ids id body=$1
	local failed='::warning::migcheck could not comment on the pull request (does the job have "pull-requests: write"?); the report is in the job summary.'

	if [ "$(wc -c <"$body")" -gt "$comment_limit" ]; then
		body=$work/comment.md
		{
			printf '%s\n**The report is too long for a comment and is cut here. The job summary has all of it.**\n\n' "$marker"
			# iconv -c drops a character that the cut left incomplete.
			tail -n +2 "$1" | head -c $((comment_limit - 500)) | iconv -c -f UTF-8 -t UTF-8 || true
		} >"$body"
	fi

	if ! ids=$(gh_api --paginate "$comments/$pr/comments" \
		--jq ".[] | select((.body // \"\") | startswith(\"$marker\")) | .id"); then
		echo "$failed"
		return
	fi
	id=${ids%%$'\n'*}
	if [ -n "$id" ]; then
		gh_api --method PATCH "$comments/comments/$id" -F body=@- <"$body" >/dev/null || echo "$failed"
	elif [ "$2" != update ]; then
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
	local shallow='the commits to compare are not in the checkout: set "fetch-depth: 0" on actions/checkout.'
	git rev-parse -q --verify HEAD >/dev/null || die 'no git checkout: run actions/checkout before migcheck.'
	if [ "$(git rev-parse -q --verify 'HEAD^2' || true)" = "$MIGCHECK_HEAD_SHA" ]; then
		# The merge commit of the pull request. The base SHA of the event can be
		# older than the branch that was merged.
		base=$(git rev-parse -q --verify 'HEAD^1') || die "$shallow"
	else
		base=$(git merge-base "$MIGCHECK_BASE_SHA" HEAD) || die "$shallow"
	fi
}

# find_added fills the array added with the new migrations, 9_x before 10_x.
find_added() {
	local pattern=":(glob)$MIGCHECK_MIGRATIONS"
	# Without --no-renames a migration that resembles a deleted one is skipped.
	git diff -z --name-only --no-renames --diff-filter=A "$base" HEAD -- "$pattern" >"$work/added"
	LC_ALL=C sort -zV "$work/added" >"$work/sorted"
	mapfile -d '' added <"$work/sorted"
	if [ ${#added[@]} -eq 0 ] && [ -z "$(git ls-files -- "$pattern")" ]; then
		echo "::warning::$(escape "migcheck: no file in the repository matches '$MIGCHECK_MIGRATIONS'.")"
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

trim() {
	local s=$1
	s=${s#"${s%%[![:space:]]*}"}
	printf '%s' "${s%"${s##*[![:space:]]}"}"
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
	local file=$1 schema=$2 code=0 stop errors message
	# Lines of the log that start with "::" are commands to the runner, and the
	# output of migcheck quotes the pull request.
	stop=$(head -c 16 /dev/urandom | od -An -tx1 | tr -d ' \n')
	echo "::stop-commands::$stop"
	printf '==> %s\n' "$file"
	"${MIGCHECK_BIN:-migcheck}" run "./$file" --schema "$schema" \
		${options[@]+"${options[@]}"} --format markdown \
		2>&1 >"$work/out" | tee "$work/err" || code=${PIPESTATUS[0]}
	cat "$work/out"
	printf '\n::%s::\n' "$stop"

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
	status=0
	printf '%s\nThis pull request adds no new migrations.\n' "$marker" >"$report"
	publish "$report" update
	exit
fi

git cat-file blob "$base:$MIGCHECK_SCHEMA" >"$work/base_schema" ||
	die "the schema '$MIGCHECK_SCHEMA' is not in the base commit $base. It is read from the base commit, not from the pull request, so it has to be merged first."
plain_utf8 "$work/base_schema" >"$work/schema.sql" ||
	die "cannot convert '$MIGCHECK_SCHEMA' to UTF-8."

set_options
worst=0
echo "$marker" >"$report"
for file in "${added[@]}"; do
	check_one "$file" "$work/schema.sql"
	# The next migration runs on the schema that has this one. The lone ";" ends
	# a last statement that has none, which psql would otherwise join with what
	# follows. A RESET, because a schema or migration may leave search_path
	# changed.
	printf '\n;\nRESET search_path;\n' >>"$work/schema.sql"
	plain_utf8 "./$file" >>"$work/schema.sql" || die "cannot convert './$file' to UTF-8."
done

status=$worst
publish "$report"
