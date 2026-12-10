#!/usr/bin/env bash
# shellcheck shell=bash
# swiftlint-lint.sh — shared `swiftlint lint` runner for the Swift linters.
#
# SOURCE this file; do not execute it:
#
#   # shellcheck source=../../scripts/lib/swiftlint-lint.sh
#   # shellcheck disable=SC1091
#   . "${repo_root}/scripts/lib/swiftlint-lint.sh"
#
# Why it exists (#1779): SwiftLint exits 70 (EX_SOFTWARE) when a rule exceeds its
# own internal time limit, e.g.
#
#   error: redundantOptionalBinding rule timed out in
#     apps/ios/VoiceAgent/Memory/DeviceInfo.swift
#   ##[error]Process completed with exit code 70.
#
# A whole-tree run of a SwiftSyntax-backed rule costs more on a contended
# runner, so the identical tree linted green on one run and red on a duplicate
# run of the same SHA. `ios-lint` is a required job in the `promotion` gate, so
# that flake failed a release with no actionable finding and the only response
# was "re-run and hope".
#
# A rule timeout is a TOOL failure, not a finding:
#
#   * exit 70 whose output carries the `rule timed out` signature is retried,
#     up to SWIFTLINT_MAX_ATTEMPTS attempts (default 2 — one retry);
#   * exit 2 (`--strict` turned warnings into errors), exit 1 and every other
#     status are returned immediately — a real violation must fail fast;
#   * exit 70 WITHOUT the timeout signature is an internal error: it is printed
#     and returned as-is, never retried, so a deterministic tool defect stays a
#     failure;
#   * every attempt's output is printed, and the last attempt's verdict is the
#     one returned, so the retry never masks a finding the second attempt
#     reported;
#   * if every attempt times out, the function says the tree was not fully
#     linted and returns 70 — a dead run never reads as a clean lint.
#
# Both apps/ios/Scripts/lint-swift.sh and apps/connector.mac/Scripts/lint-swift.sh
# call this, so the two ratchets cannot drift on timeout handling — use the
# function rather than an inline `swiftlint` invocation. The contract below is
# pinned by swiftlint-lint.test.sh next to this file (run by the required `ci`
# job through scripts/preflight/all.sh), which drives a stub binary that exits a
# scripted status and prints a scripted message, so no real SwiftLint
# installation is needed to test it.

# Attempts per run, including the first.
#
# Validated here, at source time, for the same reason as
# SWIFTFORMAT_MAX_ATTEMPTS in swiftformat-lint.sh: a malformed value must not
# reach the arithmetic comparison inside the loop, where `[ abc -ge abc ]` fails
# with "integer expression expected" and returns 1 — a status that reads as a
# lint finding. An unusable value falls back to the default with a warning.
SWIFTLINT_MAX_ATTEMPTS_DEFAULT=2
case "${SWIFTLINT_MAX_ATTEMPTS:-}" in
  '')
    SWIFTLINT_MAX_ATTEMPTS=$SWIFTLINT_MAX_ATTEMPTS_DEFAULT
    ;;
  *[!0-9]*)
    printf 'lint-swift: ignoring SWIFTLINT_MAX_ATTEMPTS=%s (not a positive integer); using %d\n' \
      "$SWIFTLINT_MAX_ATTEMPTS" "$SWIFTLINT_MAX_ATTEMPTS_DEFAULT" >&2
    SWIFTLINT_MAX_ATTEMPTS=$SWIFTLINT_MAX_ATTEMPTS_DEFAULT
    ;;
  *)
    # `10#` so a zero-padded value ("03") is read as decimal rather than
    # tripping the test builtin's octal/invalid-integer handling.
    SWIFTLINT_MAX_ATTEMPTS=$((10#$SWIFTLINT_MAX_ATTEMPTS))
    if [ "$SWIFTLINT_MAX_ATTEMPTS" -lt 1 ]; then
      printf 'lint-swift: ignoring SWIFTLINT_MAX_ATTEMPTS=%s (must be at least 1); using %d\n' \
        "$SWIFTLINT_MAX_ATTEMPTS" "$SWIFTLINT_MAX_ATTEMPTS_DEFAULT" >&2
      SWIFTLINT_MAX_ATTEMPTS=$SWIFTLINT_MAX_ATTEMPTS_DEFAULT
    fi
    ;;
esac

# swiftlint_output_is_rule_timeout <output>
#
# True when SwiftLint's own output carries the internal rule-timeout signature.
# Kept as a case glob on a bash builtin: no `grep` on PATH is required, which
# matters because the lint self-tests run the scripts under a stripped PATH.
swiftlint_output_is_rule_timeout() {
  case "$1" in
    *"rule timed out"*) return 0 ;;
    *) return 1 ;;
  esac
}

# swiftlint_lint_retry_on_timeout <config> <baseline> <target>...
#
# Runs `swiftlint lint --strict --config <config> --baseline <baseline>
# <target>...`. Returns 0 on success, SwiftLint's own status for anything that
# is not a rule timeout (including exit 70 without the timeout signature), 70
# when every attempt timed out, and 2 when called without a config, a baseline
# or a target — a usage error, deliberately distinct from both a finding (2)
# and a tool timeout (70).
swiftlint_lint_retry_on_timeout() {
  if [ "$#" -lt 3 ]; then
    printf '%s\n' \
      "lint-swift: swiftlint_lint_retry_on_timeout: expected <config> <baseline> <target>..." >&2
    return 2
  fi
  local config="$1"
  local baseline="$2"
  shift 2
  if [ -z "$config" ] || [ -z "$baseline" ]; then
    # An empty path would silently drop a flag and lint without the ratchet's
    # exclusions/violation budget. Refuse instead.
    printf '%s\n' \
      "lint-swift: swiftlint_lint_retry_on_timeout: config and baseline must be non-empty" >&2
    return 2
  fi

  local attempt=1
  local rc=0
  local logfile output
  while :; do
    logfile="${TMPDIR:-/tmp}/swiftlint-lint.$$.${attempt}.log"
    if : >"$logfile" 2>/dev/null; then :; else logfile=""; fi

    rc=0
    if [ -n "$logfile" ]; then
      swiftlint lint --strict --config "$config" --baseline "$baseline" "$@" \
        >"$logfile" 2>&1 || rc=$?
      output=$(<"$logfile") || output=""
      rm -f -- "$logfile" 2>/dev/null || true
    else
      # No writable temp dir: run without capture. A timeout is then not
      # retried (its signature cannot be inspected), but the status is still
      # returned unchanged, so this degrades to plain SwiftLint, never to a
      # masked failure.
      swiftlint lint --strict --config "$config" --baseline "$baseline" "$@" || rc=$?
      output=""
    fi

    if [ -n "$output" ]; then
      printf '%s\n' "$output" >&2
    fi

    if [ "$rc" -eq 0 ]; then
      return 0
    fi

    if [ "$rc" -ne 70 ] || ! swiftlint_output_is_rule_timeout "$output"; then
      # A violation (2 under --strict), an internal error without the timeout
      # signature, or any other status: never retried, and the status is
      # returned unchanged so the caller fails on it.
      if [ "$attempt" -gt 1 ]; then
        printf 'lint-swift: swiftlint attempt %d/%d exited %d; its verdict is authoritative (not a rule timeout).\n' \
          "$attempt" "$SWIFTLINT_MAX_ATTEMPTS" "$rc" >&2
      fi
      return "$rc"
    fi

    if [ "$attempt" -ge "$SWIFTLINT_MAX_ATTEMPTS" ]; then
      printf '%s\n' \
        "lint-swift: swiftlint hit a rule timeout (exit 70, 'rule timed out') on every attempt (${attempt}/${SWIFTLINT_MAX_ATTEMPTS})." \
        "lint-swift: the tree was NOT fully linted — this is a runner-contention flake of the tool, NOT a lint finding." \
        "lint-swift: re-run the job; if it keeps timing out, the slow rule (typically a SwiftSyntax pass) needs isolating." >&2
      return 70
    fi

    attempt=$((attempt + 1))
    printf 'lint-swift: swiftlint hit a rule timeout (exit 70, "rule timed out") — retrying (attempt %d/%d); both attempts'"'"' output is shown and the last verdict wins.\n' \
      "$attempt" "$SWIFTLINT_MAX_ATTEMPTS" >&2
  done
}
