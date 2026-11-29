#!/usr/bin/env bash
# Hermetic test for fx-graph.sh (#1315).
#
# WHY. fx-graph.sh is the guard that puts apps/server's fx-graph construction
# into the required `ci` job. Its whole value is that it FAILS when the server
# cannot start: #1287 merged an fx dependency cycle and `dev` crash-looped for
# about an hour because nothing on a `dev` PR built the graph. A guard that
# quietly stops asserting would restore that gap while staying green, so this
# suite pins the branches that make it assert:
#
#   * the shipped test defines TestFxGraphValidates, and the guard invokes
#     `go build ./...` and `go test ./cmd/server -run ^TestFxGraphValidates$`;
#   * a compile failure fails the guard (and stops before the test);
#   * a failed graph validation fails the guard and forwards Go's output;
#   * a renamed or deleted test fails the guard *before* invoking Go at all --
#     `go test -run` exits 0 with "no tests to run", which would otherwise
#     pass;
#   * `go test` exiting 0 without a `--- PASS: TestFxGraphValidates` line (no
#     test matched, or the test was skipped) fails the guard.
#
# Hermetic: a throwaway git repository with a stub `go` on PATH records the
# invocations and exits per case. No Go toolchain, no network, no build.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
script="$here/fx-graph.sh"
all_sh="$here/all.sh"
shipped_test="$root/apps/server/cmd/server/fx_graph_test.go"

for cmd in git bash grep sed head; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [fx-graph]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
checks=0
ok() {
  checks=$((checks + 1))
  printf 'ok   [fx-graph]: %s\n' "$1"
}
no() {
  checks=$((checks + 1))
  failures=$((failures + 1))
  printf 'FAIL [fx-graph]: %s\n' "$1" >&2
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
# `build`/`test` from the FAKE_* env the case sets; anything else is a bug in
# the guard and exits loudly.
mkdir -p "$bin"
cat >"$bin/go" <<'STUB'
#!/usr/bin/env bash
printf '%s\n' "$*" >>"${FX_GRAPH_GO_LOG:?}"
case "${1:-}" in
  build)
    [ -z "${FAKE_BUILD_OUTPUT:-}" ] || printf '%s\n' "$FAKE_BUILD_OUTPUT"
    exit "${FAKE_BUILD_STATUS:-0}"
    ;;
  test)
    if [ -n "${FAKE_TEST_OUTPUT+x}" ]; then
      [ -z "$FAKE_TEST_OUTPUT" ] || printf '%s\n' "$FAKE_TEST_OUTPUT"
    else
      printf '%s\n' \
        '--- PASS: TestFxGraphValidates (0.01s)' \
        'PASS' \
        'ok  github.com/emergent-company/emergent.memory/cmd/server  0.123s'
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
  cat >"$work/apps/server/cmd/server/fx_graph_test.go" <<EOF
package main

import "testing"

func $1(t *testing.T) {
}
EOF
}

# fresh: a repository with the source path the guard insists on.
fresh() {
  rm -rf "$work"
  mkdir -p "$work/apps/server/cmd/server"
  git -C "$work" init -q -b dev
  put_test TestFxGraphValidates
}

status=0
out=""
run_guard() {
  : >"$log"
  status=0
  out=$(cd "$work" && env PATH="$bin:$PATH" FX_GRAPH_GO_LOG="$log" "$@" bash "$script" 2>&1) || status=$?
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
if [ -f "$shipped_test" ] && grep -Fq "func TestFxGraphValidates(t *testing.T)" "$shipped_test"; then
  ok "apps/server/cmd/server/fx_graph_test.go defines TestFxGraphValidates"
else
  no "apps/server/cmd/server/fx_graph_test.go defines TestFxGraphValidates"
fi

# ---------------------------------------------------------------------------
# 1. The green path: build, then the one test, with an anchored -run so a
#    future TestFxGraphValidatesSomethingElse cannot stand in for it.
# ---------------------------------------------------------------------------
fresh
run_guard
expect_status 0 "a compiling server with a valid graph passes"
if invoked "build ./..."; then
  ok "the guard builds the whole module"
else
  no "the guard builds the whole module"
fi
if invoked "test ./cmd/server -run ^TestFxGraphValidates$ -count=1 -v -timeout 120s"; then
  ok "the guard runs the graph test with an anchored name"
else
  no "the guard runs the graph test with an anchored name"
fi
expect_contains "the pass names what it validated" "fx-graph: OK"

# ---------------------------------------------------------------------------
# 2. Compile failure: the guard must fail, and stop before the test.
# ---------------------------------------------------------------------------
fresh
run_guard FAKE_BUILD_STATUS=1 FAKE_BUILD_OUTPUT='cmd/server/main.go:1: syntax error'
expect_status 1 "a build failure fails the guard"
expect_contains "the build failure names the binary" "does not compile"
expect_contains "the build failure forwards Go's output" "syntax error"
if invoked "test ./cmd/server"; then
  no "a build failure stops before the graph test"
else
  ok "a build failure stops before the graph test"
fi

# ---------------------------------------------------------------------------
# 3. The crash-loop itself: fx.ValidateApp rejects the graph (what #1287
#    shipped). Go's failure output must reach the log, not be swallowed.
# ---------------------------------------------------------------------------
fresh
run_guard FAKE_TEST_STATUS=1 \
  FAKE_TEST_OUTPUT='--- FAIL: TestFxGraphValidates (0.05s)
    fx: cycling dependencies:
    *mcp.Service -> *agents.Repository -> *projects.Service'
expect_status 1 "a graph that does not validate fails the guard"
expect_contains "the failure says the server would exit" "would exit 1 on startup"
expect_contains "Go's cycle output is forwarded" "cycling dependencies"

# ---------------------------------------------------------------------------
# 4. A renamed test: `go test -run` would exit 0 with "no tests to run", so the
#    guard must refuse before invoking Go at all.
# ---------------------------------------------------------------------------
fresh
put_test TestFxGraphValidation
run_guard
expect_status 1 "a renamed test fails the guard"
expect_contains "the failure names the missing test" "TestFxGraphValidates is gone"
if [ -s "$log" ]; then
  no "a renamed test stops before invoking Go"
else
  ok "a renamed test stops before invoking Go"
fi

# ---------------------------------------------------------------------------
# 5. A deleted test file: same disarm, and the failure names the path.
# ---------------------------------------------------------------------------
fresh
rm "$work/apps/server/cmd/server/fx_graph_test.go"
run_guard
expect_status 1 "a deleted test file fails the guard"
expect_contains "the failure names the test file" "fx_graph_test.go"

# ---------------------------------------------------------------------------
# 6. No apps/server at all is a checkout problem, not a pass.
# ---------------------------------------------------------------------------
fresh
rm -rf "$work/apps/server"
run_guard
expect_status 1 "a checkout without apps/server fails the guard"
expect_contains "the failure names the missing tree" "apps/server does not exist"

# ---------------------------------------------------------------------------
# 7. `go test` exits 0 but the test never ran: -run matched nothing, or the
#    test was skipped by a build tag or t.Skip. Neither validated the graph.
# ---------------------------------------------------------------------------
fresh
run_guard FAKE_TEST_STATUS=0 FAKE_TEST_OUTPUT='ok  github.com/emergent-company/emergent.memory/cmd/server  [no tests to run]'
expect_status 1 "a green go test with no matching test fails the guard"
expect_contains "the no-match failure explains the disarm" "did not run or did not pass"

fresh
run_guard FAKE_TEST_STATUS=0 FAKE_TEST_OUTPUT='--- SKIP: TestFxGraphValidates (0.00s)'
expect_status 1 "a skipped graph test fails the guard"
expect_contains "the skip failure names the missing PASS line" "--- PASS: TestFxGraphValidates"

# ---------------------------------------------------------------------------
# 8. Wiring: the suite and the guard run in scripts/preflight/all.sh, i.e. in
#    the required `ci` job, and both parse.
# ---------------------------------------------------------------------------
if grep -Fq "fx-graph.test.sh" "$all_sh"; then
  ok "all.sh runs this regression suite"
else
  no "all.sh runs this regression suite"
fi
if grep -Fq "fx-graph.sh" "$all_sh"; then
  ok "all.sh runs the graph guard"
else
  no "all.sh runs the graph guard"
fi
if bash -n "$script"; then
  ok "fx-graph.sh parses"
else
  no "fx-graph.sh parses"
fi
if bash -n "${BASH_SOURCE[0]}"; then
  ok "fx-graph.test.sh parses"
else
  no "fx-graph.test.sh parses"
fi

if ((checks > 0)); then
  printf '\n'
fi
if ((failures > 0)); then
  printf 'FAIL [fx-graph]: %d of %d checks failed\n' "$failures" "$checks" >&2
  exit 1
fi
printf 'ok [fx-graph]: %d checks passed\n' "$checks"
