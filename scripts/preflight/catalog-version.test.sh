#!/usr/bin/env bash
# Hermetic regression suite for catalog-version.sh (issue #1419).
#
# WHY. The guard exists to replace a judgement two humans kept getting wrong by
# hand: two catalogue lanes opening on the same day both chose 1.7.0, and each
# lane's CI was green because nothing compared the number to the branch it would
# land on. Get the guard permissive and that collision returns; get it strict and
# every non-catalogue PR fails. Every case below builds a throwaway git
# repository (a local bare `origin`, no network) and asserts the exit status and
# the reported evidence.
#
# The last cases keep the guard wired into scripts/preflight/all.sh (the required
# `ci` job runs a guard nobody wired = a guard nobody runs).
#
# Usage:
#   scripts/preflight/catalog-version.test.sh
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
script="$here/catalog-version.sh"
real_root=$(cd "$here/../.." && pwd)
all_sh="$here/all.sh"

command -v git >/dev/null 2>&1 || {
  printf 'FAIL [catalog-version]: git is required\n' >&2
  exit 2
}

failures=0
checks=0
out=""
err=""
status=0

ok() {
  checks=$((checks + 1))
  printf 'ok   [catalog-version]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [catalog-version]: %s\n' "$1" >&2
  printf '%s\n' "$out" | sed 's/^/    out: /' >&2
  printf '%s\n' "$err" | sed 's/^/    err: /' >&2
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# ---------------------------------------------------------------------------
# Fixture: one bare origin, one work tree on dev.
# ---------------------------------------------------------------------------
origin="$tmp/origin.git"
work="$tmp/work"
git init -q --bare "$origin"
git init -q -b dev "$work"
git -C "$work" config user.email "test@example.com"
git -C "$work" config user.name "test"
git -C "$work" remote add origin "$origin"

manifest_rel="apps/server/domain/catalog/data/00-manifest.yaml"

write_manifest() { # <dir> <version>
  mkdir -p "$1/apps/server/domain/catalog/data"
  {
    printf 'name: schemaorg\n'
    printf 'version: %s\n' "$2"
    printf 'description: fixture\n'
  } >"$1/$manifest_rel"
}

add_type() { # <dir> <name>
  printf 'objectTypeSchemas:\n  - name: %s\n' "$2" \
    >"$1/apps/server/domain/catalog/data/10-types.yaml"
}

# write_base commits the fixture catalogue at <version> on dev and publishes it.
write_base() { # <version>
  write_manifest "$work" "$1"
  add_type "$work" "Base"
  git -C "$work" add -A
  git -C "$work" commit -q -m "base $1"
  git -C "$work" push -q origin refs/heads/dev:refs/heads/dev
}

commit_run() { # <branch> <message>
  git -C "$work" add -A
  git -C "$work" commit -q -m "$2"
  run_guard "$1"
}

begin_case() { # <branch>
  git -C "$work" fetch -q origin "+refs/heads/dev:refs/remotes/origin/dev"
  git -C "$work" reset -q --hard origin/dev
  git -C "$work" checkout -q -B "$1"
}

run_guard() {
  out="$(cd "$work" && PREFLIGHT_BASE=dev bash "$script" 2>"$tmp/err")"
  status=$?
  err="$(cat "$tmp/err")"
}

expect_status() { # <name> <want>
  if [ "$status" -eq "$2" ]; then
    ok "$1"
  else
    no "$1 (exit $status, want $2)"
  fi
}

expect_out() { # <name> <needle>
  if printf '%s' "$out" | grep -qF -- "$2"; then
    ok "$1"
  else
    no "$1 (stdout does not contain: $2)"
  fi
}

expect_err() { # <name> <needle>
  if printf '%s' "$err" | grep -qF -- "$2"; then
    ok "$1"
  else
    no "$1 (stderr does not contain: $2)"
  fi
}

write_base 1.7.0

# A patch bump above base + a new type passes.
begin_case pass-patch
write_manifest "$work" 1.7.1
add_type "$work" "Added"
commit_run pass-patch "add type at 1.7.1"
expect_status "patch bump above base passes" 0
expect_out "patch bump reports both versions" "1.7.1 > base 1.7.0"

# A minor bump above base also passes (only "strictly above" is required), and
# publishing it advances the fixture's dev to 1.8.0 for the collision cases.
begin_case pass-minor
write_manifest "$work" 1.8.0
add_type "$work" "Added"
commit_run pass-minor "add type at 1.8.0"
expect_status "minor bump above base passes" 0
git -C "$work" push -q origin refs/heads/pass-minor:refs/heads/dev

# The exact failure #1419 describes: a second lane that authored its own 1.8.0
# before this one landed. Its own tree is internally consistent -- only the
# comparison to the branch it lands on shows the collision.
begin_case collision
write_manifest "$work" 1.8.0
add_type "$work" "SecondLane"
commit_run collision "second lane also picks 1.8.0"
expect_status "a version equal to base is refused" 1
expect_err "equal-version failure names the next unused number" "next unused number, 1.8.1"

# A stale number (a rebase that kept the pre-bump value) is refused.
begin_case below
write_manifest "$work" 1.7.0
add_type "$work" "Stale"
commit_run below "keeps 1.7.0"
expect_status "a version below base is refused" 1

# A catalogue change with no bump at all is refused.
begin_case no-bump
add_type "$work" "Unbumped"
commit_run no-bump "adds a type without a bump"
expect_status "a catalogue change without a bump is refused" 1
expect_err "no-bump failure points at the manifest" "apps/server/domain/catalog/data/00-manifest.yaml"

# A malformed version is refused even when it is above base (compared numbers
# must be real numbers).
begin_case bad-semver
write_manifest "$work" 1.9
add_type "$work" "Bad"
commit_run bad-semver "bad version"
expect_status "a non-numeric version is refused" 1
expect_err "malformed version names the rule" "is not MAJOR.MINOR.PATCH"

# A branch that does not touch the catalogue is not required to bump: this is
# the ordinary "dev advanced past me" case.
begin_case untouched
printf 'unrelated\n' >"$work/README.md"
commit_run untouched "unrelated change"
expect_status "an unrelated change passes without a bump" 0
expect_out "unrelated change says so" "does not change catalogue data"

# No reachable base and no cached ref: warn and skip, like the sibling guards.
noorigin="$tmp/noorigin"
git init -q -b dev "$noorigin"
git -C "$noorigin" config user.email "test@example.com"
git -C "$noorigin" config user.name "test"
write_manifest "$noorigin" 1.9.0
add_type "$noorigin" "Alone"
git -C "$noorigin" add -A
git -C "$noorigin" commit -q -m alone
out="$(cd "$noorigin" && PREFLIGHT_BASE=dev bash "$script" 2>"$tmp/err")"
status=$?
err="$(cat "$tmp/err")"
expect_status "no reachable base skips instead of failing" 0
expect_err "skip is announced" "skipping"

# The guard and this suite are wired into the required `ci` job.
for needle in "catalog-version.sh" "catalog-version.test.sh"; do
  if grep -qF -- "$needle" "$all_sh"; then
    ok "scripts/preflight/all.sh runs $needle"
  else
    no "scripts/preflight/all.sh does not run $needle"
  fi
done

if [ "$failures" -ne 0 ]; then
  printf 'catalog-version.test: %d/%d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'catalog-version.test: %d checks passed\n' "$checks"
