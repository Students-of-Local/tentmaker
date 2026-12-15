#!/usr/bin/env bash
# Run the branch setup against a local repository. No network or daemon.
set -euo pipefail
work=$(mktemp -d "${TMPDIR:-/tmp}/tm-branches.XXXXXX")
trap 'rm -rf "$work"' EXIT
RUNNER_TEMP=$work RUNNER_OS=Linux REPO=test/repo GH_TOKEN=unused
# shellcheck source=test/scenarios/lib.sh
. "$(dirname "$0")/lib.sh"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
git init -q --bare "$work/origin"
git init -q "$work/repo"
cd "$work/repo"
git remote add origin "$work/origin"
git config user.name Test
git config user.email test@example.invalid
git commit --allow-empty -qm base
BASE=$(git rev-parse HEAD)
BR_PREFIX=tm-scn/1.1/test-linux
FAILS=$work/failures
tm() {
	printf '%s\n' "$@" > "$work/args"
	echo '{"ok":true}'
}
head_of() { git --git-dir="$work/origin" rev-parse --verify "refs/heads/$1"; }
first=$(branch first)
later=$(branch later)
tm_repo_add_fresh "$first"
test "$(grep -cx -- --branch "$work/args")" = 1
grep -Fxq "$first" "$work/args"
if (tm_repo_add_fresh "$first" main) >"$work/prefix" 2>&1; then
	echo "accepted a branch outside the scenario" >&2
	exit 1
fi
test ! -s "$W/branches"
tm_repo_add_fresh "$first" "$later"
test "$(head_of "$first")" = "$BASE"
test "$(head_of "$later")" = "$BASE"
test "$(grep -cx -- --branch "$work/args")" = 2

# The first job must advance only its own branch.
mkdir -p .tm-scn
echo 'jobs: {}' > "$WF_PATH"
git add "$WF_PATH"
git commit -qm workflow
job=$(git rev-parse HEAD)
git_push "$job:refs/heads/$first"
test "$(head_of "$first")" = "$job"
test "$(head_of "$later")" = "$BASE"
if (tm_repo_add_fresh "$first" "$(branch third)") >"$work/conflict" 2>&1; then
	echo "overwrote a live job" >&2
	exit 1
fi
test "$(head_of "$first")" = "$job"
test "$(git --git-dir="$work/origin" for-each-ref refs/heads | wc -l)" -eq 2
delete_branches
test -z "$(git --git-dir="$work/origin" for-each-ref refs/heads)"

# A server without atomic pushes still seeds and cleans only new refs.
git --git-dir="$work/origin" config receive.advertiseAtomic false
: > "$work/args"
tm_repo_add_fresh "$first" "$later"
test "$(grep -cx -- --branch "$work/args")" = 2
test "$(head_of "$first")" = "$BASE"
test "$(head_of "$later")" = "$BASE"
git_push "$job:refs/heads/$first"
if (tm_repo_add_fresh "$first" "$(branch third)") >"$work/partial" 2>&1; then
	echo "accepted a conflicting branch without atomic push" >&2
	exit 1
fi
test "$(head_of "$first")" = "$job"
test "$(git --git-dir="$work/origin" for-each-ref refs/heads | wc -l)" -eq 2
delete_branches
test -z "$(git --git-dir="$work/origin" for-each-ref refs/heads)"
git --git-dir="$work/origin" config receive.advertiseAtomic true

# Never seed a checkout that already has a runnable workflow.
BASE=$job
: > "$work/args"
tm_repo_add_fresh "$first" "$later"
test "$(grep -cx -- --branch "$work/args")" = 2
test ! -s "$W/branches"
test -z "$(git --git-dir="$work/origin" for-each-ref refs/heads)"
