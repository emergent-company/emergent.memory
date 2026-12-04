#!/usr/bin/env bash
# Hermetic suite for promotion-dev-suite.py (#1902).
#
# #1902 has two halves, and each is a shape that can silently stop holding:
#
#   (a) the heavy suites `promotion.yml` calls must execute against a `dev` head
#       before the `dev -> main` PR is opened. The mechanism is a scheduled
#       dispatch of `promotion.yml` at ref `dev`; a schedule on `promotion.yml`
#       itself would re-test `main`, and a dispatch at any other ref re-tests the
#       wrong head.
#   (b) a failing suite must not list as `success` in the job's step list. The
#       fix removes `continue-on-error` from the `web-ui` job and gates every
#       step after `Build` on `steps.build.outcome == 'success'` so one failure
#       cannot skip its siblings behind it.
#
# The workflow hunk is `.github/scripts/promotion-dev-suite.patch` (the lane
# token cannot push `.github/workflows/**`). This suite applies it to a copy of
# the repository's workflows and then breaks each half in a different way,
# requiring the guard to reject exactly the broken shape and accept the fixed
# one:
#
#   the repository tree while baselined                     -> exit 3 (TODO)
#   patch applied, no baseline                              -> exit 0
#   fixed site still in the baseline                        -> exit 1 (stale)
#   `continue-on-error` reintroduced                         -> exit 1
#   an `if:` dropped from a post-Build step                  -> exit 1
#   a post-Build `if: success()`                             -> exit 1
#   the cron dropped                                        -> exit 1
#   the dispatch ref changed to `main`                       -> exit 1
#   the dispatch ref hidden behind `$REF`                    -> exit 1 (fail closed)
#   `actions: write` dropped                                 -> exit 1
#   a dry-run without an `on:` block                         -> exit 2
#   a `web-ui` job with no `Build` step                      -> exit 2
#   a baseline naming an unknown site                        -> exit 2
#   a baseline with more than two entries                    -> exit 2
#
# Hermetic: no network, no credentials. Needs bash, python3, patch.
set -uo pipefail

here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
root=$(cd "$here/../.." && pwd)
guard="$here/promotion-dev-suite.py"
patchfile="$here/promotion-dev-suite.patch"
repo_baseline="$here/promotion-dev-suite.baseline"

for cmd in python3 patch; do
  command -v "$cmd" >/dev/null 2>&1 || {
    printf 'FAIL [promotion-dev-suite.test]: %s is required\n' "$cmd" >&2
    exit 2
  }
done

failures=0
ok() { printf 'ok   [promotion-dev-suite.test]: %s\n' "$1"; }
no() {
  printf 'FAIL [promotion-dev-suite.test]: %s\n' "$1" >&2
  failures=$((failures + 1))
}

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
: >"$tmp/empty.baseline"

fresh_tree() { # <name> -> path of a copy with the repository's .github tree
  local dir="$tmp/$1"
  rm -rf "$dir"
  mkdir -p "$dir"
  cp -r "$root/.github" "$dir/.github"
  printf '%s' "$dir"
}

# The fixed tree: apply the hand-off patch when it is still present, otherwise
# the repository tree is the fixed shape (the patch has landed and been deleted).
fixed_tree() {
  local dir
  dir=$(fresh_tree fixed)
  if [ -f "$patchfile" ]; then
    if (cd "$dir" && patch -p1 --forward --silent <"$patchfile") >"$tmp/patch.log" 2>&1; then
      # stderr: this runs inside $( ), so the path must be the only stdout.
      ok "promotion-dev-suite.patch applies to the repository's workflows" >&2
    else
      no "promotion-dev-suite.patch does not apply (already applied? then delete the patch and both baseline entries in the same commit): $(tr '\n' ' ' <"$tmp/patch.log" | cut -c1-300)" >&2
    fi
  fi
  printf '%s' "$dir"
}

replace_once() { # <file> <old> <new>
  python3 - "$1" "$2" "$3" <<'PY'
import pathlib
import sys

path = pathlib.Path(sys.argv[1])
text = path.read_text(encoding="utf-8")
# `\n` arrives as two characters from a bash double-quoted argument; the
# fixtures are clearer with the escapes than with `$'...'` quoting.
old = sys.argv[2].replace("\\n", "\n")
new = sys.argv[3].replace("\\n", "\n")
if text.count(old) != 1:
    sys.exit(f"{path}: expected exactly one occurrence of {old[:60]!r}, found {text.count(old)}")
path.write_text(text.replace(old, new), encoding="utf-8")
PY
}

run_guard() { # <root> <baseline> -> STATUS, OUT
  OUT=$(python3 "$guard" --root "$1" --baseline "$2" 2>&1)
  STATUS=$?
}

expect() { # <want-status> <label> <root> <baseline> [<must-contain>...]
  local want=$1 label=$2 tree=$3 base=$4
  shift 4
  run_guard "$tree" "$base"
  if [ "$STATUS" -ne "$want" ]; then
    no "$label: exited $STATUS, want $want: $(printf '%s' "$OUT" | tr '\n' ' ' | cut -c1-300)"
    return
  fi
  local needle
  for needle in "$@"; do
    if ! printf '%s' "$OUT" | grep -qF -- "$needle"; then
      no "$label: output does not contain '$needle': $(printf '%s' "$OUT" | tr '\n' ' ' | cut -c1-300)"
      return
    fi
  done
  ok "$label"
}

fixed=$(fixed_tree)

# Variants are mutated copies of the FIXED tree, so each case differs from the
# accepted shape by exactly the one thing it names.
variant() { # <name> -> path
  local dir="$tmp/$1"
  rm -rf "$dir"
  mkdir -p "$dir"
  cp -r "$fixed/.github" "$dir/.github"
  printf '%s' "$dir"
}

# --- 1. the fixed shape passes ----------------------------------------------

expect 0 "the fixed tree satisfies both halves of #1902" \
  "$fixed" "$tmp/empty.baseline"

# --- 2. the repository's own baseline is a TODO, never a pass ----------------

if [ -f "$patchfile" ]; then
  expect 3 "the repository tree while baselined exits 3 (a TODO, not a pass)" \
    "$root" "$repo_baseline" "baselined, NOT satisfied" "workflows: write"
fi

# --- 3. the shrinking baseline ----------------------------------------------

printf '%s\n' ".github/workflows/web-ui.yml" >"$tmp/web-ui.baseline"
expect 1 "a fixed site still in the baseline is a stale entry" \
  "$fixed" "$tmp/web-ui.baseline" "only shrinks"

printf '%s\n' ".github/workflows/a.yml" >"$tmp/unknown.baseline"
expect 2 "a baseline naming a site the guard does not check is a hard failure" \
  "$fixed" "$tmp/unknown.baseline" "does not check"

printf '%s\n' \
  ".github/workflows/promotion-dry-run.yml" \
  ".github/workflows/web-ui.yml" \
  ".github/workflows/promotion.yml" >"$tmp/three.baseline"
expect 2 "a third baseline entry is a hard failure (the list only shrinks)" \
  "$fixed" "$tmp/three.baseline" "at most 2"

# A still-broken tree is exit 3 when both sites are baselined -- never 0.
broken=$(variant broken)
rm -f "$broken/.github/workflows/promotion-dry-run.yml"
replace_once "$broken/.github/workflows/web-ui.yml" \
  "      - name: Vet
        id: vet
        if: steps.build.outcome == 'success'
" \
  "      - name: Vet
        id: vet
        continue-on-error: true
"
printf '%s\n' \
  ".github/workflows/promotion-dry-run.yml" \
  ".github/workflows/web-ui.yml" >"$tmp/broken.baseline"
expect 3 "a baselined, still-broken tree is exit 3 (a TODO, not a pass)" \
  "$broken" "$tmp/broken.baseline" "baselined, NOT satisfied"

# --- 4. half (b): a failing suite cannot list as success ---------------------

softened=$(variant softened)
replace_once "$softened/.github/workflows/web-ui.yml" \
  "      - name: Run share specs
        id: share
        if: steps.build.outcome == 'success'
" \
  "      - name: Run share specs
        id: share
        continue-on-error: true
"
expect 1 "a reintroduced continue-on-error step is rejected" \
  "$softened" "$tmp/empty.baseline" "continue-on-error" "#1902"

no_if=$(variant no-if)
replace_once "$no_if/.github/workflows/web-ui.yml" \
  "      - name: Run share specs
        id: share
        if: steps.build.outcome == 'success'
" \
  "      - name: Run share specs
        id: share
"
expect 1 "a post-Build step with no if: is rejected (it would be skipped)" \
  "$no_if" "$tmp/empty.baseline" "no \`if:\`"

success_gate=$(variant success-gate)
replace_once "$success_gate/.github/workflows/web-ui.yml" \
  "      - name: Run share specs
        id: share
        if: steps.build.outcome == 'success'
" \
  "      - name: Run share specs
        id: share
        if: success()
"
expect 1 "a post-Build if: success() is rejected (it depends on the previous step)" \
  "$success_gate" "$tmp/empty.baseline" "depends on an earlier step"

# --- 5. half (a): the dev dry run -------------------------------------------

no_cron=$(variant no-cron)
replace_once "$no_cron/.github/workflows/promotion-dry-run.yml" \
  "    - cron: '17 4 * * *'
" \
  ""
expect 1 "a dry run with no cron entry is rejected" \
  "$no_cron" "$tmp/empty.baseline" "no \`cron:\`"

wrong_ref=$(variant wrong-ref)
replace_once "$wrong_ref/.github/workflows/promotion-dry-run.yml" \
  "gh workflow run promotion.yml --repo \"\$GITHUB_REPOSITORY\" --ref dev" \
  "gh workflow run promotion.yml --repo \"\$GITHUB_REPOSITORY\" --ref main"
expect 1 "a dispatch at ref main is rejected (it re-tests main, not dev)" \
  "$wrong_ref" "$tmp/empty.baseline" "not the \`dev\` head"

hidden_ref=$(variant hidden-ref)
replace_once "$hidden_ref/.github/workflows/promotion-dry-run.yml" \
  "gh workflow run promotion.yml --repo \"\$GITHUB_REPOSITORY\" --ref dev" \
  "gh workflow run promotion.yml --repo \"\$GITHUB_REPOSITORY\" --ref \"\$REF\""
expect 1 "a ref hidden behind a variable is rejected (the guard cannot prove it is dev)" \
  "$hidden_ref" "$tmp/empty.baseline" "not the \`dev\` head"

no_actions=$(variant no-actions)
replace_once "$no_actions/.github/workflows/promotion-dry-run.yml" \
  "      actions: write
" \
  ""
expect 1 "a dry run without actions: write is rejected" \
  "$no_actions" "$tmp/empty.baseline" "actions: write"

no_on=$(variant no-on)
replace_once "$no_on/.github/workflows/promotion-dry-run.yml" \
  "on:
  schedule:
" \
  "  schedule:
"
expect 2 "a dry run with no on: block is a hard failure (guard update)" \
  "$no_on" "$tmp/empty.baseline" "no top-level \`on:\`"

no_build=$(variant no-build)
replace_once "$no_build/.github/workflows/web-ui.yml" \
  "      - name: Build
        id: build
        working-directory: apps/web-ui/gateway
        run: go build ./...
" \
  ""
expect 2 "a web-ui job with no Build step is a hard failure (guard update)" \
  "$no_build" "$tmp/empty.baseline" "no \`Build\` step"

if [ "$failures" -ne 0 ]; then
  printf '\npromotion-dev-suite.test.sh: %d failure(s)\n' "$failures" >&2
  exit 1
fi
printf '\npromotion-dev-suite.test.sh: OK\n'
