#!/usr/bin/env bash
# Hermetic test for registry-read-predicate.sh (#1348).
#
# WHY. registry-read-predicate.sh is the guard that puts task 2.11's
# source-scanning lint (every domain read of kb.project_object_schema_registry
# carries the live-row predicate) into the required `ci` job. Before it, the lint
# only ran on the `dev -> main` promotion, so a feature PR could reintroduce an
# unfiltered read and merge green -- the #1257 class of read, a retired row
# offered as a live type (#1348). A guard that quietly stops asserting would
# restore that gap while staying green, so this suite pins the branches that make
# it assert:
#
#   * the shipped test defines TestDomainRegistryReadsCarryTheSupersededPredicate,
#     and the guard invokes the TestDomainRegistry group with an anchored -run AND
#     -count=1, so the detector's shape fixtures run in `ci` too (the test reads
#     source through os.ReadFile, which the Go test cache does not model, so a
#     cached PASS would hide a new unfiltered read in another package);
#   * a failing lint fails the guard and forwards Go's output;
#   * a renamed or deleted test fails the guard *before* invoking Go at all --
#     `go test -run` exits 0 with "no tests to run", which would otherwise pass;
#   * `go test` exiting 0 without a `--- PASS:` line (no test matched, or the
#     test was skipped) fails the guard;
#   * scripts/preflight/all.sh -- what the required `ci` job runs -- wires both
#     this suite and the guard in.
#
# Hermetic: a throwaway git repository with a stub `go` on PATH records the
# invocations and exits per case. No Go toolchain, no network, no build.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script="$here/registry-read-predicate.sh"
all_sh="$here/all.sh"
shipped_test="$root/apps/server/domain/schemaregistry/repository_query_lint_test.go"

for cmd in git bash grep sed head; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [registry-read-predicate]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
checks=0
ok() {
  checks=$((checks + 1))
  printf 'ok   [registry-read-predicate]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [registry-read-predicate]: %s\n' "$1" >&2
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
# `test` from the FAKE_* env the case sets; anything else is a bug in the guard
# and exits loudly.
mkdir -p "$bin"
cat >"$bin/go" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${REGISTRY_PREDICATE_GO_LOG:?}"
case "${1:-}" in
  test)
    if [ -n "${FAKE_TEST_OUTPUT+x}" ]; then
      [ -z "$FAKE_TEST_OUTPUT" ] || printf '%s\n' "$FAKE_TEST_OUTPUT"
    else
      printf '%s\n' \
        '--- PASS: TestDomainRegistryReadsCarryTheSupersededPredicate (0.01s)' \
        'PASS' \
        'ok  github.com/emergent-company/emergent.memory/domain/schemaregistry  0.123s'
    fi
    exit "${FAKE_TEST_STATUS:-0}"
    ;;
  *)
    printf 'stub go: unexpected invocation: %s\n' "$*" >&2
    exit 99
    ;;
esac
STUB
chmod +x "$bin/go"

put_test() {
  cat >"$work/apps/server/domain/schemaregistry/repository_query_lint_test.go" <<EOF
package schemaregistry

import "testing"

func $1(t *testing.T) {
}
EOF
}

# fresh: a repository with the source path the guard insists on.
fresh() {
  rm -rf "$work"
  mkdir -p "$work/apps/server/domain/schemaregistry"
  git -C "$work" init -q -b dev
  put_test TestDomainRegistryReadsCarryTheSupersededPredicate
}

status=0
out=""
run_guard() {
  : >"$log"
  status=0
  out=$(cd "$work" && env PATH="$bin:$PATH" REGISTRY_PREDICATE_GO_LOG="$log" "$@" bash "$script" 2>&1) || status=$?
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

# ---------------------------------------------------------------------------
# 0. The shipped test the guard depends on still exists under that name.
# ---------------------------------------------------------------------------
if [ -f "$shipped_test" ] &&
  grep -Fq "func TestDomainRegistryReadsCarryTheSupersededPredicate(t *testing.T)" "$shipped_test"; then
  ok "apps/server/domain/schemaregistry/repository_query_lint_test.go defines TestDomainRegistryReadsCarryTheSupersededPredicate"
else
  no "apps/server/domain/schemaregistry/repository_query_lint_test.go defines TestDomainRegistryReadsCarryTheSupersededPredicate"
fi

# ---------------------------------------------------------------------------
# 1. The green path: the one test, anchored, with the cache disabled so a cached
#    PASS cannot hide a new unfiltered read in a package this run did not touch.
# ---------------------------------------------------------------------------
fresh
run_guard
expect_status 0 "a tree with a clean registry-read lint passes"
if invoked "test ./domain/schemaregistry -run ^TestDomainRegistry -count=1 -v -timeout 120s"; then
  ok "the guard runs the lint and the detector fixtures, anchored and with -count=1"
else
  no "the guard runs the lint anchored and with -count=1"
fi
expect_contains "the pass names what it scanned" "registry-read-predicate: OK"

# ---------------------------------------------------------------------------
# 2. The regression itself: the lint finds a read without the predicate. Go's
#    finding must reach the log, not be swallowed.
# ---------------------------------------------------------------------------
fresh
run_guard FAKE_TEST_STATUS=1 \
  FAKE_TEST_OUTPUT='--- FAIL: TestDomainRegistryReadsCarryTheSupersededPredicate (0.05s)
    repository_query_lint_test.go:181: domain/blueprints/repository.go:42 reads kb.project_object_schema_registry without a liveness predicate'
expect_status 1 "an unfiltered registry read fails the guard"
expect_contains "the failure says what to add" "superseded_at IS NULL"
expect_contains "the lint's finding is forwarded" "reads kb.project_object_schema_registry without a liveness predicate"

# ---------------------------------------------------------------------------
# 3. A renamed test: `go test -run` would exit 0 with "no tests to run", so the
#    guard must refuse before invoking Go at all.
# ---------------------------------------------------------------------------
fresh
put_test TestDomainRegistryReadsCarryThePredicate
run_guard
expect_status 1 "a renamed test fails the guard"
expect_contains "the failure names the missing test" "TestDomainRegistryReadsCarryTheSupersededPredicate is gone"
if [ -s "$log" ]; then
  no "a renamed test stops before invoking Go"
else
  ok "a renamed test stops before invoking Go"
fi

# ---------------------------------------------------------------------------
# 4. A deleted test file: same disarm, and the failure names the path.
# ---------------------------------------------------------------------------
fresh
rm "$work/apps/server/domain/schemaregistry/repository_query_lint_test.go"
run_guard
expect_status 1 "a deleted test file fails the guard"
expect_contains "the failure names the test file" "repository_query_lint_test.go"

# ---------------------------------------------------------------------------
# 5. No apps/server at all is a checkout problem, not a pass.
# ---------------------------------------------------------------------------
fresh
rm -rf "$work/apps/server"
run_guard
expect_status 1 "a checkout without apps/server fails the guard"
expect_contains "the failure names the missing tree" "apps/server does not exist"

# ---------------------------------------------------------------------------
# 6. `go test` exits 0 but the test never ran: -run matched nothing, or the test
#    was skipped by a build tag or t.Skip. Neither scanned the domain tree.
# ---------------------------------------------------------------------------
fresh
run_guard FAKE_TEST_STATUS=0 FAKE_TEST_OUTPUT='ok  github.com/emergent-company/emergent.memory/domain/schemaregistry  [no tests to run]'
expect_status 1 "a green go test with no matching test fails the guard"
expect_contains "the no-match failure explains the disarm" "did not run or did not pass"

fresh
run_guard FAKE_TEST_STATUS=0 FAKE_TEST_OUTPUT='--- SKIP: TestDomainRegistryReadsCarryTheSupersededPredicate (0.00s)'
expect_status 1 "a skipped lint fails the guard"
expect_contains "the skip failure names the missing PASS line" "--- PASS: TestDomainRegistryReadsCarryTheSupersededPredicate"

# ---------------------------------------------------------------------------
# 7. Wiring: the suite and the guard run in scripts/preflight/all.sh, i.e. in
#    the required `ci` job, and both parse.
# ---------------------------------------------------------------------------
if grep -Fq "registry-read-predicate.test.sh" "$all_sh"; then
  ok "all.sh runs this regression suite"
else
  no "all.sh runs this regression suite"
fi
if grep -Fq "registry-read-predicate.sh" "$all_sh"; then
  ok "all.sh runs the liveness guard"
else
  no "all.sh runs the liveness guard"
fi
if bash -n "$script"; then
  ok "registry-read-predicate.sh parses"
else
  no "registry-read-predicate.sh parses"
fi
if bash -n "${BASH_SOURCE[0]}"; then
  ok "registry-read-predicate.test.sh parses"
else
  no "registry-read-predicate.test.sh parses"
fi

if ((checks > 0)); then
  printf '\n'
fi
if ((failures > 0)); then
  printf 'FAIL [registry-read-predicate]: %d of %d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'ok [registry-read-predicate]: %d checks passed\n' "$checks"
