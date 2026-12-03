#!/usr/bin/env bash
# Hermetic test for pr-go-test.sh (#1860).
#
# WHY. pr-go-test.sh is the guard that puts a package-scoped `go test -short` run
# into the required `ci` job: `server / Unit Tests` has no `pull_request` trigger,
# so a branch that breaks a unit test merged green and the failure surfaced at
# the `dev -> main` promotion (#1860). The guard's whole judgement is which
# packages to run, from a diff it computes itself, so a selector that quietly
# stops selecting -- or one that turns an unresolvable base into a skip -- would
# restore the gap while staying green. This suite pins the branches that make it
# assert:
#
#   * a change in one package runs that package, and not an unrelated one;
#   * a test-file-only change runs its package too;
#   * the cross-cutting packages whose tests read source outside their own
#     directory always join the run (the motivating failure lives in
#     domain/apitoken but scans all of domain/), without duplicating a changed
#     package;
#   * a failing `go test` fails the guard and forwards Go's output;
#   * no PR context skips with a message (a push has no base to scope to), and
#     so does a pull_request event with no base ref;
#   * a pull_request event selects GITHUB_BASE_REF, and an unresolvable base
#     FAILS -- not skips -- and stops before invoking Go;
#   * a non-Go change under apps/server still runs the pinned cross-cutting
#     packages (their tests read those inputs), and a go.mod/go.sum change runs
#     the whole module; a change outside apps/server skips without invoking Go;
#     a nested module (pkg/skillbundle) is skipped; the DB-backed
#     tests/integration suite is skipped with a note;
#   * a pinned cross-cutting package that has vanished fails the guard;
#   * scripts/preflight/all.sh -- what the required `ci` job runs -- wires both
#     this suite and the guard in.
#
# Hermetic: a throwaway git repository with a stub `go` on PATH records the
# invocations and exits per case. No Go toolchain, no network, no build. The
# GITHUB_* variables the real runner exports are scrubbed by run_guard: `ci`
# runs this suite under a pull_request event, and a case that wants that context
# passes it explicitly. Without the scrub, case "no PR context" is not hermetic
# and fails in the required job.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script="$here/pr-go-test.sh"
all_sh="$here/all.sh"

for cmd in git bash grep sed dirname sort; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [pr-go-test]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
checks=0
ok() {
  checks=$((checks + 1))
  printf 'ok   [pr-go-test]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [pr-go-test]: %s\n' "$1" >&2
  if [ -n "${out:-}" ]; then
    printf '%s\n' "$out" | sed 's/^/    /' >&2
  fi
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
work="$tmp/repo"
log="$tmp/go.log"
bin="$tmp/bin"

# The stub the guard calls as `go`. It records every invocation and answers
# `test` from the FAKE_* env the case sets.
mkdir -p "$bin"
cat >"$bin/go" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${PR_GO_TEST_GO_LOG:?}"
if [ -n "${FAKE_TEST_OUTPUT+x}" ]; then
  [ -z "$FAKE_TEST_OUTPUT" ] || printf '%s\n' "$FAKE_TEST_OUTPUT"
else
  printf '%s\n' 'ok 	example.com/server/...	0.1s'
fi
exit "${FAKE_TEST_STATUS:-0}"
STUB
chmod +x "$bin/go"

# newrepo builds a throwaway module with one Go file per package the cases
# touch, commits it as the base, and records the base revision.
base=""
newrepo() {
  rm -rf "$work"
  mkdir -p "$work"
  for d in \
    apps/server/domain/foo \
    apps/server/domain/apitoken \
    apps/server/internal/routeguard \
    apps/server/domain/schemaregistry \
    apps/server/domain/schemas \
    apps/server/pkg/skillbundle \
    apps/server/tests/integration; do
    mkdir -p "$work/$d"
    printf 'package fake\n' >"$work/$d/fake.go"
  done
  printf 'package main\n' >"$work/apps/server/main.go"
  printf '# skillbundle\n' >"$work/apps/server/pkg/skillbundle/README.md"
  printf 'module example.com/server\n\ngo 1.26.6\n' >"$work/apps/server/go.mod"
  printf 'module example.com/skillbundle\n\ngo 1.26.6\n' >"$work/apps/server/pkg/skillbundle/go.mod"
  printf 'base\n' >"$work/README.md"
  git -C "$work" init -q -b dev
  git -C "$work" config user.email test@example.com
  git -C "$work" config user.name test
  git -C "$work" add -A
  git -C "$work" commit -qm base
  base=$(git -C "$work" rev-parse HEAD)
}

# commit_change FILE CONTENT: append CONTENT to FILE and commit it.
commit_change() {
  mkdir -p "$(dirname "$work/$1")"
  printf '%s\n' "$2" >>"$work/$1"
  git -C "$work" add -A
  git -C "$work" commit -qm "change $1"
}

status=0
out=""
run_guard() {
  : >"$log"
  status=0
  # Scrub the event context the runner exports (`ci` executes this suite under a
  # pull_request event, with GITHUB_EVENT_NAME/GITHUB_BASE_REF set). A case that
  # wants PR context passes those assignments explicitly and they win, because
  # env applies them after the -u flags.
  out=$(cd "$work" && env -u GITHUB_EVENT_NAME -u GITHUB_BASE_REF \
    PATH="$bin:$PATH" PR_GO_TEST_GO_LOG="$log" "$@" bash "$script" 2>&1) || status=$?
}

invoked() {
  grep -Fq -- "$1" "$log"
}

expect_status() {
  if ((status == $1)); then
    ok "$2"
  else
    no "$2 (exit ${status}, expected $1)"
  fi
}

expect_contains() {
  if grep -Fq -- "$2" <<<"$out"; then
    ok "$1"
  else
    no "$1 (output does not contain: $2)"
  fi
}

expect_go_not_invoked() {
  if [ -s "$log" ]; then
    no "$1 (go was invoked: $(cat "$log"))"
  else
    ok "$1"
  fi
}

# ---------------------------------------------------------------------------
# 1. The green path: the changed package first, then every cross-cutting
#    package, with the same -short/-count=1/timeout the unit job uses.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a change in one package passes when its tests pass"
if invoked "test -short -count=1 -timeout 10m ./domain/foo ./domain/apitoken ./internal/routeguard ./domain/schemaregistry"; then
  ok "the run selects the changed package plus the cross-cutting ones"
else
  no "the run selects the changed package plus the cross-cutting ones"
fi
expect_contains "the pass names what it ran" "pr-go-test: OK"

# ---------------------------------------------------------------------------
# 2. An unrelated package is not run (the selection is not "everything").
# ---------------------------------------------------------------------------
if invoked "./domain/schemas"; then
  no "an untouched package is not selected"
else
  ok "an untouched package is not selected"
fi

# ---------------------------------------------------------------------------
# 3. A test-file-only change still runs its package.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo_test.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a test-only change passes"
if invoked "test -short -count=1 -timeout 10m ./domain/foo ./domain/apitoken"; then
  ok "a test-file-only change selects its own package"
else
  no "a test-file-only change selects its own package"
fi

# ---------------------------------------------------------------------------
# 4. A package the cross-cutting list already names is not duplicated.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/apitoken/scope.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a change in a cross-cutting package passes"
if invoked "test -short -count=1 -timeout 10m ./domain/apitoken ./internal/routeguard ./domain/schemaregistry"; then
  ok "a changed cross-cutting package is listed once"
else
  no "a changed cross-cutting package is listed once"
fi

# ---------------------------------------------------------------------------
# 5. A Go file at the module root maps to ".".
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/main.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a module-root change passes"
if invoked "test -short -count=1 -timeout 10m . ./domain/apitoken ./internal/routeguard ./domain/schemaregistry"; then
  ok "a module-root file selects the module root package"
else
  no "a module-root file selects the module root package"
fi

# ---------------------------------------------------------------------------
# 6. The regression itself: a failing unit test fails the guard, names the
#    #1860 gap, and Go's output reaches the log.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard PR_GO_TEST_BASE="$base" FAKE_TEST_STATUS=1 \
  FAKE_TEST_OUTPUT='--- FAIL: TestRouteRequiredScopesAreMintable (0.05s)
    scope_catalogue_test.go:148: route requires "widgets:write" but it is not mintable'
expect_status 1 "a failing unit test fails the guard"
expect_contains "the failure explains the gap" "#1860"
expect_contains "the failing test's output is forwarded" "--- FAIL: TestRouteRequiredScopesAreMintable"

# ---------------------------------------------------------------------------
# 7. No PR context: skip with a message, and do not invoke Go. A push has no
#    base to scope the diff to (the full suite is the promotion's job). The
#    runner exports GITHUB_EVENT_NAME/GITHUB_BASE_REF to every step, so
#    run_guard scrubs them; this case would otherwise take the pull_request arm
#    and fail in the required `ci` job.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard
expect_status 0 "a run with no PR context skips"
expect_contains "the skip says why" "no PR base to scope to"
expect_go_not_invoked "a run with no PR context never invokes Go"

# ---------------------------------------------------------------------------
# 7b. A pull_request event with no base ref: also nothing to scope to, so skip
#     rather than diff against a half-known base.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=
expect_status 0 "a pull_request event with no base ref skips"
expect_contains "the skip says why" "no PR base to scope to"
expect_go_not_invoked "a pull_request event with no base ref never invokes Go"

# ---------------------------------------------------------------------------
# 7c. The pull_request arm resolves GITHUB_BASE_REF. The throwaway repo has no
#     origin, so the refresh fails; the guard must fall back to the local base
#     ref with a note (a stale base over-selects, never under-selects) instead
#     of failing or skipping.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
git -C "$work" update-ref refs/remotes/origin/dev "$base"
run_guard GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=dev
expect_status 0 "a pull_request event scopes to GITHUB_BASE_REF"
expect_contains "the stale-base fallback is reported" "cannot refresh refs/remotes/origin/dev"
if invoked "test -short -count=1 -timeout 10m ./domain/foo ./domain/apitoken ./internal/routeguard ./domain/schemaregistry"; then
  ok "the pull_request base selects the changed package plus the cross-cutting ones"
else
  no "the pull_request base selects the changed package plus the cross-cutting ones"
fi

# ---------------------------------------------------------------------------
# 8. FAIL CLOSED: a pull_request event whose base branch cannot be resolved
#    fails, and stops before invoking Go. A scoped run that silently skips is
#    the #1860 gap.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard GITHUB_EVENT_NAME=pull_request GITHUB_BASE_REF=no-such-branch
expect_status 1 "an unresolvable PR base fails the guard"
expect_contains "the failure names the base it could not fetch" "cannot fetch the PR base branch 'no-such-branch'"
expect_go_not_invoked "an unresolvable PR base stops before invoking Go"

# ---------------------------------------------------------------------------
# 9. FAIL CLOSED: an explicit base that does not resolve is a failure, not a
#    skip.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
run_guard PR_GO_TEST_BASE=deadbeefdeadbeefdeadbeefdeadbeefdeadbeef
expect_status 1 "an explicit base that does not resolve fails"
expect_contains "the failure names the unresolved base" "does not resolve to a commit"
expect_go_not_invoked "an unresolved explicit base stops before invoking Go"

# ---------------------------------------------------------------------------
# 10. A non-Go change under apps/server still runs the pinned cross-cutting
#     packages: their tests read those inputs (domain/schemas, fixtures), so
#     skipping would leave them unguarded.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/schemas/project.json '{}'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a non-Go server change passes"
expect_contains "the note explains the cross-cutting run" "no Go file changed under apps/server"
if invoked "test -short -count=1 -timeout 10m ./domain/apitoken ./internal/routeguard ./domain/schemaregistry"; then
  ok "a non-Go server change runs the pinned cross-cutting packages"
else
  no "a non-Go server change runs the pinned cross-cutting packages"
fi

# ---------------------------------------------------------------------------
# 10b. A go.mod/go.sum-only change selects the whole module: a dependency bump
#      can break any package, and nothing else in the PR lane compiles them all.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/go.sum 'example.com/dep v1.0.0 h1:abc='
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a go.sum-only change passes when the module's tests pass"
expect_contains "the note explains the whole-module run" "running the whole server module"
if invoked "test -short -count=1 -timeout 10m ./..."; then
  ok "a go.sum-only change runs the whole module"
else
  no "a go.sum-only change runs the whole module"
fi

# ---------------------------------------------------------------------------
# 11. A change outside apps/server selects nothing and skips.
# ---------------------------------------------------------------------------
newrepo
commit_change scripts/some.sh 'echo hi'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a change outside apps/server skips"
expect_contains "the skip names the scope" "no apps/server file changed"
expect_go_not_invoked "a change outside apps/server never invokes Go"

# ---------------------------------------------------------------------------
# 12. The nested skillbundle module is skipped: its packages do not belong to
#     `go test` run from apps/server, and ci tests it in its own step.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/pkg/skillbundle/skill.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a nested-module change skips"
expect_contains "the note names the nested module" "nested module"
expect_go_not_invoked "a nested-module change never invokes Go"

# ---------------------------------------------------------------------------
# 13. The DB-backed integration suite is skipped with a note: it needs
#     Postgres and is not part of `server / Unit Tests` either.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/tests/integration/thing_test.go '// change'
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a tests/integration change skips"
expect_contains "the note names the DB-backed suite" "DB-backed integration suite"
expect_go_not_invoked "a tests/integration change never invokes Go"

# ---------------------------------------------------------------------------
# 14. FAIL CLOSED: a pinned cross-cutting package that has vanished. Without
#     this the selector could stop reaching the invariant tests silently.
# ---------------------------------------------------------------------------
newrepo
commit_change apps/server/domain/foo/foo.go '// change'
rm -rf "$work/apps/server/domain/apitoken"
run_guard PR_GO_TEST_BASE="$base"
expect_status 1 "a vanished cross-cutting package fails the guard"
expect_contains "the failure names the pinned package" "pinned cross-cutting package apps/server/domain/apitoken is gone"

# ---------------------------------------------------------------------------
# 15. Base and HEAD equal: nothing changed, skip without invoking Go.
# ---------------------------------------------------------------------------
newrepo
run_guard PR_GO_TEST_BASE="$base"
expect_status 0 "a base equal to HEAD skips"
expect_contains "the skip names the empty diff" "no apps/server file changed"
expect_go_not_invoked "an empty diff never invokes Go"

# ---------------------------------------------------------------------------
# 16. Wiring: the suite and the guard run in scripts/preflight/all.sh, i.e. in
#     the required `ci` job, and both parse.
# ---------------------------------------------------------------------------
if grep -Fq "pr-go-test.test.sh" "$all_sh"; then
  ok "all.sh runs this regression suite"
else
  no "all.sh runs this regression suite"
fi
if grep -Fq "pr-go-test.sh" "$all_sh"; then
  ok "all.sh runs the package-scoped PR unit-test guard"
else
  no "all.sh runs the package-scoped PR unit-test guard"
fi
if bash -n "$script"; then
  ok "pr-go-test.sh parses"
else
  no "pr-go-test.sh parses"
fi
if bash -n "${BASH_SOURCE[0]}"; then
  ok "pr-go-test.test.sh parses"
else
  no "pr-go-test.test.sh parses"
fi

if ((checks > 0)); then
  printf '\n'
fi
if ((failures > 0)); then
  printf 'FAIL [pr-go-test]: %d of %d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'ok [pr-go-test]: %d checks passed\n' "$checks"
