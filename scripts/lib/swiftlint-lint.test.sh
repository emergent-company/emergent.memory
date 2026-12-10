#!/usr/bin/env bash
# Hermetic tests for swiftlint-lint.sh — no real SwiftLint needed.
#
# SwiftLint exits 70 (EX_SOFTWARE) when a rule exceeds its internal time limit
# (#1779). On a contended runner that turns the identical tree green on one run
# and red on another, and `ios-lint` is required in the `promotion` gate, so the
# flake blocked a release with no finding. The helper retries exit 70 *only*
# when the output carries the `rule timed out` signature, because every other
# 70 is an internal error and every other non-zero status is a finding that must
# fail fast — retrying those would hide real drift behind a flake-shaped log
# line. Each branch is pinned below with a stub `swiftlint` on PATH that exits a
# scripted status and prints a scripted message.
#
#   bash scripts/lib/swiftlint-lint.test.sh
# Every case runs the helper in a subshell with its own PATH (stub first) and
# its own exported STUB_STATE, so each case gets fresh invocation/output state.
# shellcheck disable=SC2030,SC2031
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
helper="$here/swiftlint-lint.sh"
if [ ! -f "$helper" ]; then
  echo "swiftlint-lint.test.sh: cannot find swiftlint-lint.sh next to this test ($helper)" >&2
  exit 1
fi

tmp=$(mktemp -d "${TMPDIR:-/tmp}/swiftlint-lint.test.XXXXXX") || exit 1
trap 'rm -rf "$tmp"' EXIT HUP INT TERM

failures=0
ok() { printf 'ok   %s\n' "$1"; }
no() { printf 'FAIL %s\n' "$1"; failures=$((failures + 1)); }

# The stub: records every call (one line of arguments per call), prints the
# next message from $STUB_STATE/messages (if any) and exits the next status
# from $STUB_STATE/statuses, falling back to $STUB_STATE/default once that list
# is exhausted. Messages are written to stdout and stderr so the helper sees the
# signature whatever stream SwiftLint chose.
stub_dir="$tmp/bin"
mkdir -p "$stub_dir"
cat >"$stub_dir/swiftlint" <<'STUB'
#!/usr/bin/env bash
state=${STUB_STATE:?swiftlint stub: STUB_STATE must be set}
printf '%s\n' "$*" >>"$state/calls"
n=$(wc -l <"$state/calls")
message=$(sed -n "${n}p" "$state/messages" 2>/dev/null)
if [ -n "$message" ]; then
  printf '%s\n' "$message"
  printf '%s\n' "$message" >&2
fi
status=$(sed -n "${n}p" "$state/statuses" 2>/dev/null)
[ -n "$status" ] || status=$(cat "$state/default")
exit "$status"
STUB
chmod +x "$stub_dir/swiftlint"

# run_lint <case> <statuses> <messages> <default> [max-attempts]
#
# <statuses>/<messages> are newline-separated and may be empty; <default>
# applies once the status list runs out. When [max-attempts] is given it is
# exported, otherwise the variable is unset so the helper's own default applies.
run_lint() {
  local name="$1" statuses="$2" messages="$3" default="$4" attempts="${5-}"
  local state="$tmp/$name"
  mkdir -p "$state"
  : >"$state/calls"
  printf '%s' "$default" >"$state/default"
  printf '%s' "$statuses" >"$state/statuses"
  printf '%s' "$messages" >"$state/messages"
  (
    export PATH="$stub_dir:$PATH"
    export STUB_STATE="$state"
    unset SWIFTLINT_MAX_ATTEMPTS
    if [ -n "$attempts" ]; then
      export SWIFTLINT_MAX_ATTEMPTS="$attempts"
    fi
    # shellcheck source=./swiftlint-lint.sh
    # shellcheck disable=SC1091
    . "$helper"
    swiftlint_lint_retry_on_timeout \
      "apps/ios/.swiftlint.yml" "apps/ios/.swiftlint.baseline" apps/ios
  ) >"$state/out" 2>"$state/err"
  printf '%s' "$?" >"$state/rc"
}

rc_of() { cat "$tmp/$1/rc"; }
calls_of() {
  if [ -f "$tmp/$1/calls" ]; then wc -l <"$tmp/$1/calls" | tr -d ' '; else printf '0'; fi
}
err_of() { cat "$tmp/$1/err"; }
out_of() { cat "$tmp/$1/out"; }

check() { # check <label> <expected> <actual>
  if [ "$2" = "$3" ]; then ok "$1"; else no "$1 (want '$2', got '$3')"; fi
}
check_contains() { # check_contains <label> <needle> <haystack>
  case "$3" in
    *"$2"*) ok "$1" ;;
    *) no "$1 (missing '$2' in: $3)" ;;
  esac
}
check_lacks() { # check_lacks <label> <needle> <haystack>
  case "$3" in
    *"$2"*) no "$1 (unexpected '$2' in: $3)" ;;
    *) ok "$1" ;;
  esac
}

cfg="apps/ios/.swiftlint.yml"
baseline="apps/ios/.swiftlint.baseline"
timeout_msg="error: redundantOptionalBinding rule timed out in apps/ios/Some.swift"

# ── a clean run ─────────────────────────────────────────────────────────────
run_lint clean '' '' 0
check "clean run exits 0" 0 "$(rc_of clean)"
check "clean run invokes swiftlint once" 1 "$(calls_of clean)"
check "the config, baseline and target are forwarded after lint" \
  "lint --strict --config $cfg --baseline $baseline apps/ios" "$(cat "$tmp/clean/calls")"
check_lacks "a clean run logs no retry" "retrying" "$(err_of clean)"
check_lacks "a clean run reports no timeout" "rule timeout" "$(err_of clean)"

# ── a real finding: never retried ───────────────────────────────────────────
run_lint finding '' 'error: Line Length Violation' 2
check "a --strict finding keeps exit 2" 2 "$(rc_of finding)"
check "a finding is not retried" 1 "$(calls_of finding)"
check_contains "the finding's own output is printed" \
  "Line Length Violation" "$(err_of finding)"
check_lacks "a finding logs no retry" "retrying" "$(err_of finding)"

# ── exit 70 without the timeout signature: internal error, never retried ────
run_lint internal_error '' 'Fatal error: unexpected internal state' 70
check "an internal error keeps exit 70" 70 "$(rc_of internal_error)"
check "an internal error is not retried" 1 "$(calls_of internal_error)"
check_contains "the internal error's output is printed" \
  "unexpected internal state" "$(err_of internal_error)"
check_lacks "an internal error logs no retry" "retrying" "$(err_of internal_error)"
check_lacks "an internal error is not called a timeout" \
  "rule timeout" "$(err_of internal_error)"

# ── a rule timeout: retried once, then succeeds ─────────────────────────────
run_lint timeout_then_ok '70' "$timeout_msg" 0
check "timeout then success exits 0" 0 "$(rc_of timeout_then_ok)"
check "timeout then success took two attempts" 2 "$(calls_of timeout_then_ok)"
check_contains "the timeout is logged as retryable" \
  "retrying (attempt 2/2)" "$(err_of timeout_then_ok)"
check_contains "the first attempt's output is printed" \
  "redundantOptionalBinding rule timed out" "$(err_of timeout_then_ok)"

# ── timeout on both attempts: never reported as a finding, never green ──────
run_lint always_timeout "" "$timeout_msg"$'\n'"$timeout_msg" 70
check "exhausted retries exit 70, not a violation status" 70 "$(rc_of always_timeout)"
check "exhausted retries stop at two attempts" 2 "$(calls_of always_timeout)"
check_contains "exhaustion names the rule timeout" \
  "rule timeout (exit 70, 'rule timed out') on every attempt (2/2)" "$(err_of always_timeout)"
check_contains "exhaustion says the tree was not fully linted" \
  "NOT fully linted" "$(err_of always_timeout)"
check_contains "exhaustion denies being a lint finding" \
  "NOT a lint finding" "$(err_of always_timeout)"
check_contains "both attempts' output is printed" \
  "retrying (attempt 2/2)" "$(err_of always_timeout)"

# ── timeout, then a real finding: the second verdict wins ───────────────────
run_lint timeout_then_finding '70' "$timeout_msg" 2
check "a finding after a timeout keeps exit 2" 2 "$(rc_of timeout_then_finding)"
check "a finding after a timeout took two attempts" 2 "$(calls_of timeout_then_finding)"
check_contains "the second attempt is authoritative" \
  "its verdict is authoritative" "$(err_of timeout_then_finding)"

# ── timeout, then an internal error: still fails, still not retried twice ───
run_lint timeout_then_internal '70' $'error: Some rule timed out\nFatal error: internal' 70
check "an internal error after a timeout keeps exit 70" 70 "$(rc_of timeout_then_internal)"
check "an internal error after a timeout is not retried again" 2 "$(calls_of timeout_then_internal)"

# ── a single attempt is honoured: timeout fails without a retry ─────────────
run_lint one_attempt '70' "$timeout_msg" 70 1
check "an explicit attempt count of 1 is honoured" 1 "$(calls_of one_attempt)"
check "one timed-out attempt still exits 70" 70 "$(rc_of one_attempt)"
check_contains "one attempt names the exhaustion" "every attempt (1/1)" "$(err_of one_attempt)"

# ── a malformed attempt count: falls back to the default, still 70 ──────────
run_lint bad_attempts '70' "$timeout_msg" 70 abc
check "a malformed attempt count still exits 70, not 1" 70 "$(rc_of bad_attempts)"
check "a malformed attempt count falls back to two attempts" 2 "$(calls_of bad_attempts)"
check_contains "the malformed attempt count is named" \
  "ignoring SWIFTLINT_MAX_ATTEMPTS=abc" "$(err_of bad_attempts)"
check_lacks "a malformed attempt count produces no integer error" \
  "integer expression expected" "$(err_of bad_attempts)"

run_lint zero_attempts '70' "$timeout_msg" 70 0
check "a zero attempt count still exits 70, not 1" 70 "$(rc_of zero_attempts)"
check "a zero attempt count falls back to two attempts" 2 "$(calls_of zero_attempts)"
check_contains "the zero attempt count is named" \
  "must be at least 1" "$(err_of zero_attempts)"

# ── usage: missing config/baseline/targets ─────────────────────────────────
usage_state="$tmp/usage"
mkdir -p "$usage_state"
: >"$usage_state/calls"
(
  export PATH="$stub_dir:$PATH"
  export STUB_STATE="$usage_state"
  unset SWIFTLINT_MAX_ATTEMPTS
  # shellcheck source=./swiftlint-lint.sh
  # shellcheck disable=SC1091
  . "$helper"
  swiftlint_lint_retry_on_timeout
) >"$usage_state/out" 2>"$usage_state/err"
rc=$?
check "no arguments is a usage error (2)" 2 "$rc"
check_contains "no arguments says what is missing" "expected <config> <baseline> <target>" \
  "$(cat "$usage_state/err")"

(
  export PATH="$stub_dir:$PATH"
  export STUB_STATE="$usage_state"
  unset SWIFTLINT_MAX_ATTEMPTS
  # shellcheck source=./swiftlint-lint.sh
  # shellcheck disable=SC1091
  . "$helper"
  swiftlint_lint_retry_on_timeout "$cfg" "$baseline"
) >"$usage_state/out2" 2>"$usage_state/err2"
rc=$?
check "no targets is a usage error (2), not a green run" 2 "$rc"
check_contains "no targets says what is missing" "expected <config> <baseline> <target>" \
  "$(cat "$usage_state/err2")"

(
  export PATH="$stub_dir:$PATH"
  export STUB_STATE="$usage_state"
  unset SWIFTLINT_MAX_ATTEMPTS
  # shellcheck source=./swiftlint-lint.sh
  # shellcheck disable=SC1091
  . "$helper"
  swiftlint_lint_retry_on_timeout "" "$baseline" apps/ios
) >"$usage_state/out3" 2>"$usage_state/err3"
rc=$?
check "an empty config is a usage error (2)" 2 "$rc"
check_contains "an empty config is named" "must be non-empty" "$(cat "$usage_state/err3")"
check "no usage error invokes swiftlint" 0 "$(calls_of usage)"

echo
if [ "$failures" -ne 0 ]; then
  echo "swiftlint-lint.test.sh: $failures check(s) failed" >&2
  exit 1
fi
echo "swiftlint-lint.test.sh: all checks passed"
