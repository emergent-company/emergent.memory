#!/usr/bin/env bash
# Fail when the Go lint gates stop sharing one implementation.
#
# server.yml, cli.yml and ci.yml each carried a copy of the "new issues only"
# golangci-lint block: fetch the PR base, skip a null-`before` push, error on any
# other unresolvable base, then run the linter. Three copies of a fail-closed
# rule drift apart, and the drift is silent -- one copy that treats an
# unfetchable base as "nothing to check" turns a red lint green (#1859). The
# block now lives in .github/scripts/run-golangci-new-from-rev.sh, and this
# guard keeps all three call sites on it. It also pins the cli's lint ratchet
# (apps/cli/scripts/lint-ratchet.sh, wired into cli.yml and ci.yml) and ci's
# setup-go cache, so the three-way migration cannot be half-applied later.
#
# WHERE IT RUNS. scripts/preflight/all.sh, i.e. the branch-protection-required
# `ci` job. It is a guard rather than a workflow step because this lane's
# installation token has no `workflows` permission: a push touching
# .github/workflows/** is refused by the remote, so the workflow half of #1859
# is handed to a `workflows: write` credential. The hand-off is tracked as a
# shrinking baseline, exactly like .github/scripts/sandbox-runtime.baseline and
# .github/scripts/release-object-writers.baseline: each line is a TODO naming
# the workflow whose hunk is still to apply, and the same change that applies a
# hunk deletes its line. A stale line -- one naming a workflow that already
# satisfies the contract -- fails, so nobody can apply the hunk and forget the
# entry.
#
# Usage:
#   check-go-lint-wiring.sh [--root DIR] [--baseline FILE] [--self-test]
#
#   --root DIR        repository root (default: this script's repo)
#   --baseline FILE   pending-hand-off list (default:
#                     .github/scripts/check-go-lint-wiring.baseline)
#   --self-test       hermetic self-test against a scratch workflow tree
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/$(basename "$0")
root=
baseline=
self_test=false

usage() {
  sed -n '2,30p' "$0" | sed 's/^# \{0,1\}//'
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --root)
      [ "$#" -ge 2 ] || { echo "ERROR: --root needs a value" >&2; exit 2; }
      root=$2
      shift 2
      ;;
    --baseline)
      [ "$#" -ge 2 ] || { echo "ERROR: --baseline needs a value" >&2; exit 2; }
      baseline=$2
      shift 2
      ;;
    --self-test)
      self_test=true
      shift
      ;;
    -h | --help)
      usage
      exit 0
      ;;
    *)
      echo "ERROR: unknown argument '$1'" >&2
      usage >&2
      exit 2
      ;;
  esac
done

if [ "$self_test" = true ]; then
  scratch=$(mktemp -d)
  trap 'rm -rf "$scratch"' EXIT
  workflows=$scratch/.github/workflows
  mkdir -p "$workflows"

  cat >"$workflows/server.yml" <<'EOF'
      - name: golangci-lint (new issues only)
        run: .github/scripts/run-golangci-new-from-rev.sh apps/server
EOF
  cat >"$workflows/cli.yml" <<'EOF'
      - name: golangci-lint (new issues only)
        run: .github/scripts/run-golangci-new-from-rev.sh apps/cli
      - name: Architectural debt ratchet
        run: ./scripts/lint-ratchet.sh --self-test
      - name: Lint finding-count ratchet
        run: ./scripts/lint-ratchet.sh --lint-counts
EOF
  cat >"$workflows/ci.yml" <<'EOF'
      - name: Setup Go
        with:
          cache: true
      - name: golangci-lint, server (new issues only)
        run: .github/scripts/run-golangci-new-from-rev.sh apps/server
      - name: golangci-lint, cli (new issues only)
        run: .github/scripts/run-golangci-new-from-rev.sh apps/cli
      - name: Architectural debt ratchet (cli)
      - name: Lint finding-count ratchet (cli)
EOF

  empty_baseline=$scratch/empty.baseline
  : >"$empty_baseline"
  server_baseline=$scratch/server.baseline
  printf '%s\n' .github/workflows/server.yml >"$server_baseline"

  run_guard() {
    local want=$1 out=$2
    shift 2
    local status=0
    bash "$script" --root "$scratch" "$@" >"$out" 2>&1 || status=$?
    [ "$status" = "$want" ] || {
      echo "---- output ($out) ----" >&2
      cat "$out" >&2
      echo "self-test FAIL: expected exit $want, got $status" >&2
      exit 1
    }
  }
  expect_grep() {
    grep -Fq "$1" "$2" || {
      echo "---- output ($2) ----" >&2
      cat "$2" >&2
      echo "self-test FAIL: expected '$1' in the output" >&2
      exit 1
    }
  }

  # A compliant tree with an empty baseline passes.
  run_guard 0 "$scratch/ok.out" --baseline "$empty_baseline"

  # A reintroduced inline block fails, naming the file.
  cp "$workflows/server.yml" "$scratch/server.bak"
  printf '%s\n' '        run: golangci-lint run --allow-parallel-runners --new-from-rev="$BASE" ./...' \
    >>"$workflows/server.yml"
  run_guard 1 "$scratch/inline.out" --baseline "$empty_baseline"
  expect_grep '.github/workflows/server.yml' "$scratch/inline.out"
  expect_grep 'inline' "$scratch/inline.out"

  # ... but is accepted while that file is pending in the baseline.
  run_guard 0 "$scratch/pending.out" --baseline "$server_baseline"
  expect_grep 'handed off' "$scratch/pending.out"

  # A pending entry for a compliant file is stale and fails.
  cp "$scratch/server.bak" "$workflows/server.yml"
  run_guard 1 "$scratch/stale.out" --baseline "$server_baseline"
  expect_grep 'STALE BASELINE' "$scratch/stale.out"

  # A missing cli ratchet fails, and a missing ci cli step fails.
  cp "$workflows/cli.yml" "$scratch/cli.bak"
  grep -v 'lint-ratchet.sh --lint-counts' "$scratch/cli.bak" >"$workflows/cli.yml"
  run_guard 1 "$scratch/no-ratchet.out" --baseline "$empty_baseline"
  expect_grep 'lint-counts' "$scratch/no-ratchet.out"
  cp "$scratch/cli.bak" "$workflows/cli.yml"

  cp "$workflows/ci.yml" "$scratch/ci.bak"
  grep -v 'Architectural debt ratchet (cli)' "$scratch/ci.bak" >"$workflows/ci.yml"
  run_guard 1 "$scratch/no-ci-ratchet.out" --baseline "$empty_baseline"
  expect_grep 'cli architectural-debt ratchet' "$scratch/no-ci-ratchet.out"

  # A missing setup-go cache fails.
  grep -v 'cache: true' "$scratch/ci.bak" >"$workflows/ci.yml"
  run_guard 1 "$scratch/no-cache.out" --baseline "$empty_baseline"
  expect_grep 'setup-go caching' "$scratch/no-cache.out"

  echo "check-go-lint-wiring self-test ok"
  exit 0
fi

root=$(cd "${root:-$(dirname "$0")/../..}" && pwd)
baseline=${baseline:-$root/.github/scripts/check-go-lint-wiring.baseline}

if [ ! -f "$baseline" ]; then
  echo "GUARD ERROR: baseline '$baseline' does not exist" >&2
  exit 2
fi

# The baseline is a shrinking list, not an allowlist: one repo-relative workflow
# path per line, comments and blank lines ignored.
pending=()
while IFS= read -r line || [ -n "$line" ]; do
  line=${line%%#*}
  line=$(printf '%s' "$line" | tr -d '[:space:]')
  [ -z "$line" ] || pending+=("$line")
done <"$baseline"

is_pending() {
  local want=$1 entry
  for entry in "${pending[@]:-}"; do
    [ -n "$entry" ] && [ "$entry" = "$want" ] && return 0
  done
  return 1
}

fail=0
report_stale() {
  echo "STALE BASELINE: $1 already satisfies the Go lint wiring; delete its line from $baseline" >&2
  fail=1
}

assess() {
  local file=$1 findings=()
  case "$file" in
    .github/workflows/server.yml)
      grep -q 'run-golangci-new-from-rev\.sh apps/server' "$root/$file" \
        || findings+=("does not call .github/scripts/run-golangci-new-from-rev.sh apps/server")
      ;;
    .github/workflows/cli.yml)
      grep -q 'run-golangci-new-from-rev\.sh apps/cli' "$root/$file" \
        || findings+=("does not call .github/scripts/run-golangci-new-from-rev.sh apps/cli")
      grep -q 'lint-ratchet\.sh --self-test' "$root/$file" \
        || findings+=("does not run apps/cli's architectural-debt ratchet (--self-test)")
      grep -q 'lint-ratchet\.sh --lint-counts' "$root/$file" \
        || findings+=("does not run apps/cli's finding-count ratchet (--lint-counts)")
      ;;
    .github/workflows/ci.yml)
      grep -q 'run-golangci-new-from-rev\.sh apps/server' "$root/$file" \
        || findings+=("does not call .github/scripts/run-golangci-new-from-rev.sh apps/server")
      grep -q 'run-golangci-new-from-rev\.sh apps/cli' "$root/$file" \
        || findings+=("does not call .github/scripts/run-golangci-new-from-rev.sh apps/cli")
      grep -q 'Architectural debt ratchet (cli)' "$root/$file" \
        || findings+=("does not run the cli architectural-debt ratchet")
      grep -q 'Lint finding-count ratchet (cli)' "$root/$file" \
        || findings+=("does not run the cli finding-count ratchet")
      grep -q '^[[:space:]]*cache: true$' "$root/$file" \
        || findings+=("does not enable setup-go caching")
      ;;
  esac
  # The inline copy is the drift this guard exists for; it is never acceptable,
  # pending or not, once a file is being assessed.
  if grep -Fq 'new-from-rev="$BASE"' "$root/$file"; then
    findings+=("still carries the inline --new-from-rev=\"\$BASE\" block instead of the shared helper")
  fi
  [ "${#findings[@]}" -eq 0 ] || printf '%s\n' "${findings[@]}"
}

for file in .github/workflows/server.yml .github/workflows/cli.yml .github/workflows/ci.yml; do
  [ -f "$root/$file" ] || { echo "GUARD ERROR: $file is missing" >&2; exit 2; }
  findings=$(assess "$file")
  if [ -n "$findings" ]; then
    if is_pending "$file"; then
      echo "handed off (baseline): $file -- apply its hunk from #1859 and delete the entry"
    else
      echo "GO LINT WIRING FAIL: $file" >&2
      while IFS= read -r finding; do echo "  - $finding" >&2; done <<<"$findings"
      fail=1
    fi
  elif is_pending "$file"; then
    report_stale "$file"
  else
    echo "ok: $file"
  fi
done

exit "$fail"
