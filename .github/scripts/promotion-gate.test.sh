#!/usr/bin/env bash
# Hermetic suite for promotion-gate.sh (#1815).
#
# The gate exists because `promotion.yml` skipped every suite on a draft PR and
# its aggregator failed only on `failure`/`cancelled`, so the REQUIRED `promotion`
# context went green in ~2 s having run nothing on a draft `dev -> main` PR. The
# whole defect is a shell truth table inside a workflow run block, which `bash -n`
# and a YAML parse cannot see, and which every wrong edit turns green in the
# direction that matters. This suite therefore builds fixture workflows whose
# aggregator blocks differ only in what they treat as proof, and requires the
# guard to accept exactly the honest one:
#
#   the current block (ignores the draft flag, ignores `skipped`)  -> rejected
#   `.github/scripts/promotion-gate.patch` applied                 -> accepted
#   refuses a draft but still accepts a skipped suite              -> rejected
#   rejects `skipped` but never reads the draft flag                -> rejected
#   reads the draft flag but passes an unreadable value             -> rejected
#   baselined + still broken -> exit 3 (a TODO, never a pass); baselined + fixed -> rejected
#   a documented suite dropped from `needs:`                        -> hard failure (exit 2)
#   a needed suite gated by an `if:` the guard cannot read          -> hard failure (exit 2)
#   a second baseline entry                                         -> hard failure (exit 2)
#   a negated draft expression                                      -> hard failure (exit 2)
#   unreadable shape (two steps, no promotion job, no file)         -> hard failure
#
# The patch is applied to a copy of the repository's own
# `.github/workflows/promotion.yml`, so the hunk handed to a lane with
# `workflows: write` is verified, not described. Once it has landed the patch is
# deleted with the baseline entry, and this suite instead requires the workflow
# itself to pass.
#
# Hermetic: no network, no credentials. Needs bash, jq, python3, patch.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
guard="$here/promotion-gate.sh"
patchfile="$here/promotion-gate.patch"
repo_workflow="$root/.github/workflows/promotion.yml"
repo_baseline="$here/promotion-gate.baseline"

for cmd in jq python3 patch; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [promotion-gate.test]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
ok() { printf 'ok   [promotion-gate.test]: %s\n' "$1"; }
no() {
  printf 'FAIL [promotion-gate.test]: %s\n' "$1" >&2
  failures=$((failures + 1))
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/steps" "$tmp/tree/.github/workflows"
: >"$tmp/no-baseline"

# --- fixtures ----------------------------------------------------------------
# Each run block is the aggregator shell, exactly as a workflow would carry it.
cat >"$tmp/steps/buggy.sh" <<'SH'
echo "$NEEDS" | jq -r 'to_entries[] | "\(.key): \(.value.result)"'
bad=$(echo "$NEEDS" | jq -r 'to_entries[] | select(.value.result == "failure" or .value.result == "cancelled") | .key')
if [ -n "$bad" ]; then
  echo "::error::promotion suite(s) did not pass: $(echo $bad | tr '\n' ' ')"
  exit 1
fi
echo "promotion: every invoked suite passed or was skipped"
SH

# Refuses a draft, but a skipped suite (a job gated off, a suite that chose not
# to run) is still read as proof.
cat >"$tmp/steps/draft-only.sh" <<'SH'
echo "$NEEDS" | jq -r 'to_entries[] | "\(.key): \(.value.result)"'
case "${PR_DRAFT:-}" in
  true)
    echo "::error::draft: promotion suites not run"
    exit 1
    ;;
  false) ;;
  *)
    echo "::error::cannot read the PR's draft state"
    exit 1
    ;;
esac
bad=$(echo "$NEEDS" | jq -r 'to_entries[] | select(.value.result == "failure" or .value.result == "cancelled") | .key')
if [ -n "$bad" ]; then
  echo "::error::promotion suite(s) did not pass: $(echo $bad | tr '\n' ' ')"
  exit 1
fi
SH

# Rejects anything that is not `success`, but never reads the draft flag: on a
# draft it fails for the wrong reason and says nothing a reviewer can act on.
cat >"$tmp/steps/skip-only.sh" <<'SH'
bad=$(echo "$NEEDS" | jq -r 'to_entries[] | select(.value.result != "success") | .key')
if [ -n "$bad" ]; then
  echo "::error::promotion suite(s) did not pass: $(echo $bad | tr '\n' ' ')"
  exit 1
fi
SH

# Reads the draft flag, but only as `= true`: an empty/unreadable value falls
# through to a pass, which is the fail-open shape #1815 is about.
cat >"$tmp/steps/lenient.sh" <<'SH'
if [ "${PR_DRAFT:-}" = "true" ]; then
  echo "::error::draft: promotion suites not run"
  exit 1
fi
bad=$(echo "$NEEDS" | jq -r 'to_entries[] | select(.value.result != "success") | .key')
if [ -n "$bad" ]; then
  echo "::error::promotion suite(s) did not pass: $(echo $bad | tr '\n' ' ')"
  exit 1
fi
SH

# The full documented promotion contract, as the workflow's `needs:` carries it.
needs_csv="server, web-ui, cli, connector, ios, ios-test, python-sdk, server-sdk, e2e"

make_workflow() { # <out> <run-file> [<env-file>] [<needs-csv>]
  {
    printf '%s\n' \
      'name: Fixture' \
      'on:' \
      '  pull_request:' \
      '    branches: [main]' \
      'jobs:' \
      '  promotion:' \
      '    name: promotion' \
      '    if: always()' \
      "    needs: [${4:-$needs_csv}]" \
      '    runs-on: ubuntu-latest' \
      '    steps:' \
      '      - name: Require every promotion suite'
    if [ -n "${3-}" ]; then
      printf '        env:\n'
      sed -e 's/^/          /' "$3"
    fi
    printf '        run: |\n'
    sed -e 's/^/          /' "$2"
  } >"$1"
}

printf 'NEEDS: ${{ toJson(needs) }}\n' >"$tmp/steps/env-needs.txt"
printf 'NEEDS: ${{ toJson(needs) }}\nPR_DRAFT: ${{ github.event.pull_request.draft || false }}\n' \
  >"$tmp/steps/env-draft.txt"
printf 'NEEDS: ${{ toJson(needs) }}\nPR_DRAFT: ${{ !github.event.pull_request.draft }}\n' \
  >"$tmp/steps/env-negated.txt"

make_workflow "$tmp/buggy.yml" "$tmp/steps/buggy.sh" "$tmp/steps/env-needs.txt"
make_workflow "$tmp/draft-only.yml" "$tmp/steps/draft-only.sh" "$tmp/steps/env-draft.txt"
make_workflow "$tmp/skip-only.yml" "$tmp/steps/skip-only.sh" "$tmp/steps/env-needs.txt"
make_workflow "$tmp/lenient.yml" "$tmp/steps/lenient.sh" "$tmp/steps/env-draft.txt"
make_workflow "$tmp/negated.yml" "$tmp/steps/buggy.sh" "$tmp/steps/env-negated.txt"

# A promotion job with two steps is a shape this guard cannot drive: it must say
# so (exit 2), not pick one and pass.
{
  printf '%s\n' \
    'name: Fixture' \
    'jobs:' \
    '  promotion:' \
    '    runs-on: ubuntu-latest' \
    '    steps:' \
    '      - name: one' \
    '        run: |' \
    '          echo one' \
    '      - name: two' \
    '        run: |' \
    '          echo two'
} >"$tmp/two-steps.yml"

printf '%s\n' 'name: Fixture' 'jobs:' '  build:' '    runs-on: ubuntu-latest' '    steps:' \
  '      - name: ok' '        run: echo ok' >"$tmp/no-job.yml"

# A `needs:` that dropped a documented suite proves less than a promotion must:
# the guard must fail closed (exit 2), not drive the shrunken list and pass.
{
  printf '%s\n' \
    'name: Fixture' \
    'jobs:' \
    '  server:' \
    '    runs-on: ubuntu-latest' \
    '  promotion:' \
    '    needs: [server]' \
    '    runs-on: ubuntu-latest' \
    '    steps:' \
    '      - name: Require every promotion suite' \
    '        env:' \
    '          NEEDS: ${{ toJson(needs) }}' \
    '        run: |' \
    '          echo ok'
} >"$tmp/missing-suite.yml"

# A needed suite gated by a condition the guard cannot reason about would make
# the `skipped -> fail` rule break a legitimate promotion. It must hard-fail.
{
  printf '%s\n' \
    'name: Fixture' \
    'jobs:' \
    "  server:" \
    "    if: \${{ github.event.pull_request.draft == false && contains(github.event.pull_request.labels.*.name, 'skip') }}" \
    '    runs-on: ubuntu-latest' \
    '  promotion:' \
    "    needs: [$needs_csv]" \
    '    runs-on: ubuntu-latest' \
    '    steps:' \
    '      - name: Require every promotion suite' \
    '        env:' \
    '          NEEDS: ${{ toJson(needs) }}' \
    '        run: |' \
    '          echo ok'
} >"$tmp/bad-if.yml"

# --- one case ----------------------------------------------------------------

run_guard() { # <workflow> <baseline> -> GATE_STATUS, GATE_OUT
  GATE_OUT=$(PROMOTION_GATE_WORKFLOW=$1 PROMOTION_GATE_BASELINE=$2 bash "$guard" 2>&1)
  GATE_STATUS=$?
}

expect() { # <want-status> <label> <workflow> <baseline> [<must-contain>...]
  local want=$1 label=$2 wf=$3 base=$4
  shift 4
  run_guard "$wf" "$base"
  if [ "$GATE_STATUS" -ne "$want" ]; then
    no "$label: exited $GATE_STATUS, want $want: $(printf '%s' "$GATE_OUT" | tr '\n' ' ' | cut -c1-300)"
    return
  fi
  local needle
  for needle in "$@"; do
    if ! printf '%s' "$GATE_OUT" | grep -qF -- "$needle"; then
      no "$label: output does not contain '$needle': $(printf '%s' "$GATE_OUT" | tr '\n' ' ' | cut -c1-300)"
      return
    fi
  done
  ok "$label"
}

# --- 1. the rejected shapes --------------------------------------------------

expect 1 "the current aggregator (no draft read, skipped is proof) is rejected" \
  "$tmp/buggy.yml" "$tmp/no-baseline" \
  "never reads" "every suite skipped" "web-ui skipped"

expect 1 "a gate that refuses a draft but still accepts a skipped suite is rejected" \
  "$tmp/draft-only.yml" "$tmp/no-baseline" "web-ui skipped"

expect 1 "a gate that rejects skipped but never reads the draft flag is rejected" \
  "$tmp/skip-only.yml" "$tmp/no-baseline" "never reads"

expect 1 "a gate that passes an unreadable draft state is rejected (fail closed)" \
  "$tmp/lenient.yml" "$tmp/no-baseline" "draft state unreadable"

# --- 2. the fix: the patch, applied to a copy of the real workflow -----------

if [ -f "$patchfile" ]; then
  cp "$repo_workflow" "$tmp/tree/.github/workflows/promotion.yml"
  if (cd "$tmp/tree" && patch -p1 --forward --silent <"$patchfile") >"$tmp/patch.log" 2>&1; then
    ok "promotion-gate.patch applies to .github/workflows/promotion.yml"
  else
    no "promotion-gate.patch does not apply to .github/workflows/promotion.yml (already applied? then delete the patch and the baseline entry in the same PR): $(tr '\n' ' ' <"$tmp/patch.log" | cut -c1-300)"
  fi
  fixed="$tmp/tree/.github/workflows/promotion.yml"
else
  # The hunk has landed: the workflow itself is now the fixed shape.
  fixed="$repo_workflow"
fi

expect 0 "the fixed workflow passes every case of the truth table" \
  "$fixed" "$tmp/no-baseline"

printf '%s\n' "$fixed" >"$tmp/fixed.baseline"
expect 1 "a fixed workflow that is still baselined fails as a stale entry" \
  "$fixed" "$tmp/fixed.baseline" "only shrinks"

# --- 3. the shrinking baseline ----------------------------------------------

printf '%s\n' "$tmp/buggy.yml" >"$tmp/buggy.baseline"
expect 3 "a broken workflow listed in the baseline exits 3 (a TODO, not a pass)" \
  "$tmp/buggy.yml" "$tmp/buggy.baseline" "baselined, NOT satisfied" "tracked in #1900"

printf '%s\n' "$tmp/buggy.yml" "$tmp/skip-only.yml" >"$tmp/two-entries.baseline"
expect 2 "a second baseline entry is a hard failure (the list only shrinks)" \
  "$tmp/buggy.yml" "$tmp/two-entries.baseline" "only shrinks"

expect 3 "the repository's own tree is a known TODO, never a pass (baselined)" \
  "$repo_workflow" "$repo_baseline" "baselined, NOT satisfied"

# --- 4. shapes the guard cannot drive fail closed ----------------------------

expect 2 "a promotion job with two steps is a hard failure" \
  "$tmp/two-steps.yml" "$tmp/no-baseline" "exactly one step"

expect 2 "a workflow with no promotion job is a hard failure" \
  "$tmp/no-job.yml" "$tmp/no-baseline" "no \`promotion:\` job"

expect 2 "a missing workflow file is a hard failure" \
  "$tmp/absent.yml" "$tmp/no-baseline" "is missing"

expect 2 "a needs: that dropped a documented suite is a hard failure" \
  "$tmp/missing-suite.yml" "$tmp/no-baseline" "documented contract"

expect 2 "a needed suite gated by an unreadable if: is a hard failure" \
  "$tmp/bad-if.yml" "$tmp/no-baseline" "cannot reason about"

expect 2 "a negated draft expression is not the draft read (hard failure)" \
  "$tmp/negated.yml" "$tmp/no-baseline" "exact draft read"

if [ "$failures" -ne 0 ]; then
  printf '\npromotion-gate.test.sh: %d failure(s)\n' "$failures" >&2
  exit 1
fi
printf '\npromotion-gate.test.sh: OK\n'
