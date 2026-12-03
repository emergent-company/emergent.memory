#!/usr/bin/env bash
# Ratchet gate for `apps/cli` architectural debt and golangci-lint totals.
#
# `cli.yml`'s Lint job runs golangci-lint with `--new-from-rev`, which only
# catches a finding the change introduces. Nothing pinned the *total*, so a fix
# could land with one new finding elsewhere and the baseline drifted back up --
# exactly what `--new-from-rev` cannot see. The server has had both halves of
# that gate (`apps/server/scripts/lint-ratchet.sh`); the cli had neither until
# #1859. This is the cli counterpart: grep/awk counters for the architectural
# patterns worth pinning, and `--lint-counts` for the golangci-lint baseline.
#
# Lower the BASELINE_* values as you pay the debt down -- never raise them.
# A change that needs a higher number is the regression.
#
# Run from apps/cli/ (the script resolves its own directory).

set -euo pipefail

cd "$(dirname "$0")/.." # resolve to apps/cli/

# ── Counting ─────────────────────────────────────────────────────────────────
# A counter must be able to reach zero -- that is the point of paying debt down
# -- but `grep` exits 1 when it matches nothing and 2+ when it could not read its
# input at all (a missing path, an unreadable file, a bad pattern). A `|| true`
# treats both as zero, so the gate reads a tree it never inspected as clean.
# grep_matches separates them: exit 1 prints nothing (a real zero), exit 2+
# aborts the gate with a non-zero status.
grep_matches() {
  local out status=0
  out=$(grep "$@" 2>/dev/null) || status=$?
  if [ "$status" -gt 1 ]; then
    echo "RATCHET ERROR: grep exited $status, cannot inspect the tree: grep $*" >&2
    exit 2
  fi
  [ -z "$out" ] || printf '%s\n' "$out"
}

# count_matches prints the number of lines `grep "$@"` matches, including zero.
count_matches() {
  grep_matches "$@" | wc -l | tr -d ' '
}

# count_raw_http_calls prints non-test call sites that use the default HTTP
# client -- `http.DefaultClient` or the package-level `http.Get/Head/Post/
# PostForm` helpers. None of them has a timeout, so a hung server wedges the
# command forever; a new site should build a client with a `Timeout` (or reuse
# the configured one) instead. Full-line comments are excluded so documenting
# the rule does not trip it: `//`, the opening `/*`, and a block comment's
# continuation (`* text` / `*/`). The continuation needs the space (or the
# closing slash): a code line can legitimately start with a dereference.
count_raw_http_calls() {
  grep_matches -rn -e 'http\.DefaultClient' \
    -e 'http\.\(Get\|Head\|Post\|PostForm\)(' \
    --include='*.go' --exclude='*_test.go' "$1" \
    | awk '!/^[^:]+:[0-9]+:[[:space:]]*(\/\/|\/\*|\*[ \/])/ { n++ } END { print n + 0 }'
}

# count_os_exit_outside_main prints non-test `os.Exit(` call sites outside a
# `main.go`. Exiting from library or cobra-command code skips every deferred
# cleanup (temp files, response bodies, a terminal restore); a 1 here is the
# one legacy site in initConfig, and a new one is a regression. `cmd/main.go`
# and `cmd/<tool>/main.go` are real entry points and stay allowed.
count_os_exit_outside_main() {
  grep_matches -rn 'os\.Exit(' --include='*.go' --exclude='*_test.go' "$1" \
    | awk '!/^[^:]+:[0-9]+:[[:space:]]*(\/\/|\/\*|\*[ \/])/ {
        path = $0
        sub(/:[0-9]+:.*/, "", path)
        sub(/^\.\//, "", path)
        if (path ~ /(^|\/)cmd\/([^\/]+\/)?main\.go$/) next
        n++
      }
      END { print n + 0 }'
}

# count_log_fatal_outside_main prints non-test `log.Fatal` call sites outside a
# `main.go`. log.Fatal calls os.Exit(1) from wherever it is, which in library
# code is an unrecoverable, untestable exit; report the error to the command
# layer instead. Zero today, and it stays zero.
count_log_fatal_outside_main() {
  grep_matches -rn 'log\.Fatal' --include='*.go' --exclude='*_test.go' "$1" \
    | awk '!/^[^:]+:[0-9]+:[[:space:]]*(\/\/|\/\*|\*[ \/])/ {
        path = $0
        sub(/:[0-9]+:.*/, "", path)
        sub(/^\.\//, "", path)
        if (path ~ /(^|\/)cmd\/([^\/]+\/)?main\.go$/) next
        n++
      }
      END { print n + 0 }'
}

# --self-test exercises the counters on a scratch tree: a match counts, a
# comment or a test file does not, a main.go is exempt, and an unreadable path
# aborts instead of reading as a clean zero. It needs no checkout, so CI can run
# it before the real gate.
if [ "${1:-}" = "--self-test" ]; then
  scratch=$(mktemp -d)
  trap 'rm -rf "$scratch"' EXIT
  mkdir -p "$scratch/lib" "$scratch/cmd/tool"
  printf '%s\n' \
    'package lib' \
    '' \
    '// http.DefaultClient and http.Get are banned outside a timeout.' \
    '/* http.DefaultClient in a block comment */' \
    '/*' \
    ' * os.Exit and log.Fatal in a block continuation' \
    ' */' \
    'var a = http.DefaultClient.Do(req)' \
    'var b = http.Get(u)' \
    'os.Exit(1)' \
    'log.Fatal("boom")' \
    >"$scratch/lib/assets.go"
  printf '%s\n' \
    'package main' \
    '' \
    'func main() {' \
    '  os.Exit(1)' \
    '  log.Fatal("entry points may exit")' \
    '}' \
    >"$scratch/cmd/main.go"
  printf '%s\n' \
    'package main' \
    '' \
    'func main() {' \
    '  os.Exit(2)' \
    '  log.Fatalf("entry points may exit: %v", err)' \
    '}' \
    >"$scratch/cmd/tool/main.go"
  printf '%s\n' \
    'package lib' \
    '' \
    'var c = http.DefaultClient.Do(req)' \
    'os.Exit(3)' \
    >"$scratch/lib/assets_test.go"

  self_fail() {
    echo "self-test FAIL: $1" >&2
    exit 1
  }

  got=$(count_matches 'http\.DefaultClient' "$scratch/lib/assets.go")
  [ "$got" = 3 ] || self_fail "expected 3 matching lines, got $got"

  got=$(count_raw_http_calls "$scratch")
  [ "$got" = 2 ] || self_fail "expected 2 raw HTTP calls (comments and tests excluded), got $got"

  got=$(count_os_exit_outside_main "$scratch")
  [ "$got" = 1 ] || self_fail "expected 1 os.Exit outside main (comment, test and main.go excluded), got $got"

  got=$(count_log_fatal_outside_main "$scratch")
  [ "$got" = 1 ] || self_fail "expected 1 log.Fatal outside main (comment and both main.go entry points excluded), got $got"

  got=$(count_matches 'no\.such\.pattern' "$scratch/lib/assets.go")
  [ "$got" = 0 ] || self_fail "expected 0 matches, got $got"

  status=0
  count_matches x "$scratch/missing.go" >/dev/null 2>&1 || status=$?
  [ "$status" = 2 ] || self_fail "expected exit 2 for an unreadable path, got $status"

  echo "cli ratchet self-test ok"
  exit 0
fi

# ── Baselines (measured on dev @ 05f0788, 2026-12-03, #1859) ─────────────────
# 11 = 6 `http.DefaultClient.Do` + 5 `http.Get`: blueprint download, the MCP
# relay, embeddings, db-bench health/query, upgrade and auth discovery.
BASELINE_RAW_HTTP_CALLS=11
# 1 = initConfig's os.Exit when $HOME cannot be resolved. The other sites are
# cmd/main.go and cmd/gen/main.go, which are entry points.
BASELINE_OS_EXIT_OUTSIDE_MAIN=1
# Zero: log.Fatal belongs in a main, not a library or a cobra command.
BASELINE_LOG_FATAL_OUTSIDE_MAIN=0

raw_http_calls=$(count_raw_http_calls .)
os_exit_outside_main=$(count_os_exit_outside_main .)
log_fatal_outside_main=$(count_log_fatal_outside_main .)

fail=0

check() {
  local name="$1" actual="$2" baseline="$3"
  if [ "$actual" -gt "$baseline" ]; then
    echo "RATCHET FAIL: $name grew from $baseline to $actual"
    fail=1
  else
    echo "ratchet ok: $name = $actual (baseline $baseline)"
  fi
}

check "raw HTTP calls"             "$raw_http_calls"          "$BASELINE_RAW_HTTP_CALLS"
check "os.Exit outside main"       "$os_exit_outside_main"    "$BASELINE_OS_EXIT_OUTSIDE_MAIN"
check "log.Fatal outside main"     "$log_fatal_outside_main"  "$BASELINE_LOG_FATAL_OUTSIDE_MAIN"

# --lint-counts pins the *total* golangci-lint finding count per linter, which
# is what stops the baseline drifting back up. `cli.yml` and `ci.yml` run the
# linter with `--new-from-rev`, which only sees findings a change introduces;
# this is the half that sees the whole module. Like the server's script, it
# needs golangci-lint on PATH, so it runs only in the lint jobs (a full pass is
# too slow for a git hook); the grep counters above are what `lefthook` and
# `scripts/preflight/all.sh` run.
#
# The caps are disabled on purpose. apps/cli has no .golangci.yml, so the
# default `max-issues-per-linter: 50` and `max-same-issues: 3` apply to an
# ordinary run -- the capped count would read 50 errcheck findings no matter
# how far the real total grew, and this pin would never fail. The server's
# .golangci.yml disables both for the same reason.
if [ "${1:-}" = "--lint-counts" ]; then
  # `apps/cli/go.mod` links the local SDK/skillbundle through `replace`
  # directives and both shipped images build it in module mode; linting under
  # workspace MVS would check a dependency set the images never build.
  export GOWORK=off
  # errcheck: 830 unchecked returns/errors across the command surface, the
  # dominant debt class (unchecked Fprintf/Close/Write from the interactive
  # commands). Pay it down; never raise it.
  BASELINE_LINT_ERRCHECK=830
  # staticcheck: QF/SA style findings, dominated by S1008/ST1005-class ones.
  BASELINE_LINT_STATICCHECK=21
  BASELINE_LINT_GOVET=0
  BASELINE_LINT_INEFFASSIGN=0
  BASELINE_LINT_UNUSED=0

  if ! command -v golangci-lint >/dev/null 2>&1; then
    echo "RATCHET ERROR: golangci-lint is not on PATH, cannot count findings" >&2
    exit 2
  fi

  lint_json=$(mktemp)
  trap 'rm -f "$lint_json"' EXIT
  lint_status=0
  golangci-lint run --allow-parallel-runners \
    --max-issues-per-linter=0 --max-same-issues=0 \
    --output.json.path="$lint_json" --output.text.path=/dev/null ./... >/dev/null 2>&1 \
    || lint_status=$?
  # golangci-lint exits 1 when it *reports* issues -- the normal case here.
  # Anything above that is a configuration or tooling failure, and a count from
  # a run that never inspected the tree would read as clean, exactly the trap
  # grep_matches guards above.
  if [ "$lint_status" -gt 1 ]; then
    echo "RATCHET ERROR: golangci-lint exited $lint_status, cannot count findings" >&2
    exit 2
  fi

  lint_count() {
    local out status=0
    out=$(grep -o "\"FromLinter\":\"$1\"" "$lint_json") || status=$?
    if [ "$status" -gt 1 ]; then
      echo "RATCHET ERROR: cannot read golangci-lint output for $1" >&2
      exit 2
    fi
    printf '%s\n' "$out" | awk 'NF { n++ } END { print n + 0 }'
  }

  check "golangci errcheck"    "$(lint_count errcheck)"    "$BASELINE_LINT_ERRCHECK"
  check "golangci staticcheck" "$(lint_count staticcheck)" "$BASELINE_LINT_STATICCHECK"
  check "golangci govet"       "$(lint_count govet)"       "$BASELINE_LINT_GOVET"
  check "golangci ineffassign" "$(lint_count ineffassign)" "$BASELINE_LINT_INEFFASSIGN"
  check "golangci unused"      "$(lint_count unused)"      "$BASELINE_LINT_UNUSED"
fi

exit "$fail"
