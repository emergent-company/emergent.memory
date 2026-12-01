#!/usr/bin/env bash
# Hermetic suite for sandbox-runtime.sh (#1678).
#
# Pins the three properties the e2e `sandbox` job relies on:
#
#   1. the five spellings the Go suite accepts canonicalise to exactly two
#      words, case-insensitively and trimmed, so a gate comparing one word
#      cannot miss a request for the other runtime;
#   2. an unrecognised value fails instead of silently mapping to a default
#      (the suite hard-errors on it, and the job must fail at the one-liner,
#      not inside a materialisation subtest);
#   3. the vocabulary here is the *same set* as the Go suites' -- a value one
#      side gains or drops without the other is the drift #1678 is about --
#      and the e2e workflow gates on the canonical value rather than the raw
#      input. That last one is the actual regression: the fix is worthless if
#      a later edit compares the raw input again.
#
# The workflow half is baselined for now (sandbox-runtime.baseline): the
# coding-agent lane's GitHub App token has no `workflows` permission, so the
# e2e.yml edit in this change could not be pushed. The guard enforces the
# contract from the moment a human applies that edit, and fails on the stale
# baseline entry until they delete it with it.
#
# Hermetic: no network, no Docker, no Go toolchain. Needs bash, awk, sed,
# sort, diff.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
script="$here/sandbox-runtime.sh"
root=$(cd "$here/../.." && pwd)

failures=0
ok() { printf 'ok   %s\n' "$1"; }
no() {
  printf 'FAIL %s\n' "$1"
  failures=$((failures + 1))
}

# --- 1. canonical output -----------------------------------------------------

expect_canonical() {
  local raw=$1 want=$2 out status
  out=$(bash "$script" "$raw" 2>&1)
  status=$?
  if [ "$status" -ne 0 ]; then
    no "raw=$(printf '%q' "$raw"): exited $status, want $want ($out)"
    return
  fi
  if [ "$out" = "$want" ]; then
    ok "raw=$(printf '%q' "$raw") -> $want"
  else
    no "raw=$(printf '%q' "$raw") -> $out, want $want"
  fi
}

expect_canonical "" standard
expect_canonical standard standard
expect_canonical STANDARD standard
expect_canonical runc standard
expect_canonical RUNC standard
expect_canonical "  runc  " standard
expect_canonical gvisor gvisor
expect_canonical GVisor gvisor
expect_canonical runsc gvisor
expect_canonical RUNSC gvisor
expect_canonical "  gvisor  " gvisor

# The workflow calls it with no argument after setting MEMORY_SANDBOX_RUNTIME
# at job level, so the environment fallback is what actually runs in CI.
out=$(MEMORY_SANDBOX_RUNTIME=runsc bash "$script" 2>&1)
status=$?
if [ "$status" -eq 0 ] && [ "$out" = "gvisor" ]; then
  ok "MEMORY_SANDBOX_RUNTIME=runsc with no argument -> gvisor"
else
  no "MEMORY_SANDBOX_RUNTIME=runsc with no argument: status=$status out=$out, want gvisor"
fi
out=$(env -u MEMORY_SANDBOX_RUNTIME bash "$script" 2>&1)
status=$?
if [ "$status" -eq 0 ] && [ "$out" = "standard" ]; then
  ok "unset MEMORY_SANDBOX_RUNTIME -> standard"
else
  no "unset MEMORY_SANDBOX_RUNTIME: status=$status out=$out, want standard"
fi

# --- 2. unrecognised values fail --------------------------------------------

expect_rejected() {
  local raw=$1 out status
  out=$(bash "$script" "$raw" 2>/dev/null)
  status=$?
  if [ "$status" -eq 0 ]; then
    no "raw=$(printf '%q' "$raw") was accepted as $out; the suite rejects it, so the job must too"
    return
  fi
  if [ -n "$out" ]; then
    no "raw=$(printf '%q' "$raw") failed but still printed a canonical value: $out"
    return
  fi
  ok "raw=$(printf '%q' "$raw") rejected"
}

expect_rejected "gvisor-ish"
expect_rejected "docker"
expect_rejected "runcs"
expect_rejected "gpu"

# --- 3a. one vocabulary: the script and the Go suites agree -----------------

# The quoted literals of the `case` clauses inside the Go switch on the runtime
# env var. Scoped to the switch (start at the switch, stop at `default:`) so a
# `case` elsewhere in the file cannot be mistaken for vocabulary. An empty
# result fails below instead of passing vacuously -- `go test -run` matching
# nothing is exactly the silent-green shape this repo keeps getting bitten by.
go_vocabulary() {
  awk '
    /switch strings\.ToLower\(strings\.TrimSpace\(/ { in_switch = 1; next }
    in_switch && /^[[:space:]]*default:/ { in_switch = 0 }
    in_switch && /^[[:space:]]*case / {
      line = $0
      while (match(line, /"[^"]*"/)) {
        tok = substr(line, RSTART + 1, RLENGTH - 2)
        if (tok != "") print tok
        line = substr(line, RSTART + RLENGTH)
      }
    }
  ' "$1" | sort -u
}

compare_vocabulary() {
  local go_file=$1 label=$2 go_tokens
  go_tokens=$(go_vocabulary "$root/$go_file")
  if [ -z "$go_tokens" ]; then
    no "$go_file: no runtime vocabulary found -- the switch shape changed; update this guard with it"
    return
  fi
  if diff -u <(printf '%s\n' "$go_tokens") <(bash "$script" --list | sort -u) >/dev/null; then
    ok "$label vocabulary matches $go_file"
  else
    printf 'FAIL %s vocabulary differs from %s:\n' "$label" "$go_file"
    diff -u <(printf '%s\n' "$go_tokens") <(bash "$script" --list | sort -u) | sed -n '1,20p'
    failures=$((failures + 1))
  fi
}

compare_vocabulary "apps/server/domain/sandbox/docker_e2e_test.go" "Docker E2E"
compare_vocabulary "apps/server/domain/agents/skill_materialize_e2e_test.go" "agent skill E2E"

# --- 3b. the workflow gates on the canonical value --------------------------

workflow_rel=".github/workflows/e2e.yml"
workflow="$root/$workflow_rel"
baseline="$here/sandbox-runtime.baseline"

# `wired <file>` prints one line per broken contract and returns non-zero when
# the file is not yet (or no longer) satisfied by the canonical-gate contract.
wired() {
  local wf=$1 errs=0
  if ! grep -q 'sandbox-runtime\.sh' "$wf"; then
    echo "  - does not call .github/scripts/sandbox-runtime.sh"
    errs=1
  fi
  if ! grep -q 'SANDBOX_RUNTIME_CANONICAL' "$wf"; then
    echo "  - never names SANDBOX_RUNTIME_CANONICAL, so nothing reads the normalised value"
    errs=1
  fi
  if grep -Eq 'env\.MEMORY_SANDBOX_RUNTIME[[:space:]]*==|"\$\{MEMORY_SANDBOX_RUNTIME\}"[[:space:]]*=' "$wf"; then
    echo "  - still compares the raw MEMORY_SANDBOX_RUNTIME: a caller forwarding runsc skips the runner assertion and every runsc grep (#1678, #1647)"
    errs=1
  fi
  return "$errs"
}

is_baselined() {
  [ -f "$baseline" ] || return 1
  sed -e 's/#.*//' -e 's/[[:space:]]*$//' "$baseline" | grep -qxF "$1"
}

if [ ! -f "$workflow" ]; then
  no "$workflow_rel is missing -- this guard needs the repository checkout"
elif is_baselined "$workflow_rel"; then
  # Listed in the shrinking baseline: the canonical gate is not applied yet, so
  # the file must still *fail* the contract. Once it passes, the entry is stale
  # and the next PR has to delete it (see sandbox-runtime.baseline).
  if errors=$(wired "$workflow"); then
    no "$workflow_rel satisfies the canonical-gate contract but is still listed in sandbox-runtime.baseline -- delete its entry in the same PR; the list only shrinks"
  else
    ok "$workflow_rel canonical gate is baselined (needs a token with workflows: write):"
    printf '%s\n' "$errors"
  fi
else
  if errors=$(wired "$workflow"); then
    ok "$workflow_rel gates only on the canonical runtime"
  else
    no "$workflow_rel does not use the normalised runtime (#1678):"
    printf '%s\n' "$errors"
  fi
fi

if [ "$failures" -ne 0 ]; then
  printf '\nsandbox-runtime.test.sh: %d failure(s)\n' "$failures"
  exit 1
fi
printf '\nsandbox-runtime.test.sh: OK\n'
