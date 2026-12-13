#!/usr/bin/env bash
# Fail when .github/workflows/ios-release.yml documents the workflow_dispatch
# `xcode_path` input with a versioned Xcode bundle.
#
# #2098: the input read
#
#   description: 'Xcode bundle to build with (e.g. /Applications/Xcode_27.1.app). ...'
#
# 27.1 is not installed on the Mac build host (`ls -d /Applications/Xcode*.app`
# shows only /Applications/Xcode.app, 27.2 / 27B52) and 27.2 was accepted by App
# Store Connect on 2026-12-11, so the example names neither an installed bundle
# nor the accepted toolchain. An operator copying it literally gets a `select-
# xcode` failure for a bundle that does not exist, and the description implies
# the last accepted toolchain is 27.1 when it is 27.2. The example must be an
# absolute .app path the runner has (e.g. /Applications/Xcode.app), or any other
# wording that does not pin a version that can go stale.
#
# WHERE IT RUNS. scripts/preflight/all.sh, i.e. the branch-protection-required
# `ci` job. This lane's GitHub App installation token has no `workflows`
# permission -- a push touching .github/workflows/** is refused by the remote --
# so the one-line hunk is handed off as
# .github/scripts/ios-release-xcode-path.patch, the same route the promotion-*
# patches take. `--apply` is the other half of that hand-off: it applies the
# patch to the working tree and deletes it in one step, so the only thing left
# for an actor with `workflows: write` is the commit and the push. The pending
# output names that command, so the hand-off is not an artifact nothing runs.
#
# Exit codes:
#   0  the workflow satisfies the contract and no patch is left behind (with
#      --apply: the patch was applied and removed)
#   3  the workflow still names a versioned bundle and the shipped patch
#      applies to it: a PENDING hand-off, not a pass (all.sh prints PENDING,
#      never PASSED)
#   1  a violation the hand-off cannot fix: no patch, a patch that no longer
#      applies (the workflow moved under it), an input without the description,
#      or a workflow that is already clean but still carries the patch
#
# Usage: ios-release-xcode-path.sh [--root DIR] [--apply] [--self-test]
set -euo pipefail

script=$(cd "$(dirname "$0")" && pwd)/$(basename "$0")
root=
self_test=false
apply_patch=false

usage() {
  awk 'NR > 1 && /^#/ { sub(/^# ?/, ""); print; next } NR > 1 { exit }' "$0"
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --root)
      [ "$#" -ge 2 ] || { echo "ERROR: --root needs a value" >&2; exit 2; }
      root=$2
      shift 2
      ;;
    --apply)
      apply_patch=true
      shift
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

root=${root:-$(cd "$(dirname "$script")/../.." && pwd)}
workflow_rel=.github/workflows/ios-release.yml
patch_rel=.github/scripts/ios-release-xcode-path.patch

# The description of the workflow_dispatch `xcode_path` input. The input block
# is six-space indented under `on.workflow_dispatch.inputs`, its keys eight;
# anything at input indent ends the block, so a malformed edit is a finding
# rather than a silent empty read.
extract_description() {
  awk '
    /^      xcode_path:[[:space:]]*$/ { in_input = 1; next }
    in_input && /^        description:/ {
      sub(/^[[:space:]]*description:[[:space:]]*/, "")
      print
      exit
    }
    in_input && /^      [A-Za-z0-9_-]+:/ { exit }
  ' "$1"
}

names_versioned_bundle() {
  printf '%s\n' "$1" | grep -Eq 'Xcode_[0-9]+([._][0-9]+)*'
}

names_absolute_app() {
  printf '%s\n' "$1" | grep -Eq '/Applications/[A-Za-z0-9._-]+\.app'
}

patch_applies() {
  local scratch
  scratch=$(mktemp -d)
  mkdir -p "$scratch/tree/$(dirname "$workflow_rel")"
  cp "$root/$workflow_rel" "$scratch/tree/$workflow_rel"
  if (cd "$scratch/tree" && patch -p1 --batch --forward --silent <"$root/$patch_rel" >/dev/null 2>&1); then
    rm -rf "$scratch"
    return 0
  fi
  rm -rf "$scratch"
  return 1
}

# The executable half of the hand-off. A PENDING guard that only names a patch
# is a to-do nothing runs (#2106); --apply performs the edit and removes the
# patch so the credentialed actor has nothing left but the commit and push.
apply_pending_patch() {
  if [ ! -f "$root/$patch_rel" ]; then
    echo "FAIL [ios-release-xcode-path]: $patch_rel is absent -- nothing to apply (#2098)" >&2
    return 1
  fi
  local patch_abs
  patch_abs=$(cd "$root" && pwd)/$patch_rel
  if ! (cd "$root" && patch -p1 --batch --forward --silent <"$patch_abs" >/dev/null 2>&1); then
    echo "FAIL [ios-release-xcode-path]: $patch_rel does not apply to $workflow_rel -- regenerate it if the workflow moved, or delete it if the description is already fixed (#2098)" >&2
    return 1
  fi
  rm -f "$root/$patch_rel"
  echo "ok [ios-release-xcode-path]: applied $patch_rel to $workflow_rel and removed it; commit both halves and push from a credential with workflows: write (#2098)"
}

if [ "$self_test" = true ]; then
  scratch=$(mktemp -d)
  trap 'rm -rf "$scratch"' EXIT
  workflows=$scratch/.github/workflows
  mkdir -p "$workflows" "$scratch/.github/scripts"

  stale="Xcode bundle to build with (e.g. /Applications/Xcode_27.1.app). Defaults to the ACCEPTED_XCODE_PATH repository variable, then the newest installed release."
  clean="Xcode bundle to build with, as an absolute .app path the runner has (e.g. /Applications/Xcode.app). Defaults to the ACCEPTED_XCODE_PATH repository variable, then the newest installed release."
  no_app="Xcode bundle to build with."

  # The workflow_dispatch block the patch targets. The patch hunk carries three
  # context lines on either side of the description, so the fixture keeps the
  # same neighbouring keys -- that is what makes "the patch applies" a real
  # assertion instead of a string comparison.
  write_workflow() {
    cat >"$workflows/ios-release.yml" <<EOF
on:
  workflow_dispatch:
    inputs:
      version:
        description: 'Release version X.Y.Z'
        type: string
        required: false
        default: ''
      xcode_path:
        description: '$1'
        type: string
        required: false
        default: ''
EOF
  }

  write_workflow_without_xcode_input() {
    cat >"$workflows/ios-release.yml" <<EOF
on:
  workflow_dispatch:
    inputs:
      force:
        description: 'Force build even if unchanged'
        type: boolean
        default: false
EOF
  }

  run_guard_at() {
    local dir=$1 want=$2 out=$3
    shift 3
    local rc=0
    bash "$script" --root "$dir" "$@" >"$out" 2>&1 || rc=$?
    if [ "$rc" != "$want" ]; then
      echo "self-test FAIL: expected exit $want, got $rc (case: $out)" >&2
      cat "$out" >&2
      exit 1
    fi
  }

  run_guard() {
    local want=$1 out=$2
    shift 2
    run_guard_at "$scratch" "$want" "$out" "$@"
  }

  cp "$root/$patch_rel" "$scratch/$patch_rel"
  write_workflow "$stale"
  run_guard 3 "$scratch/pending.out"
  grep -Fq 'PENDING' "$scratch/pending.out" || {
    echo "self-test FAIL: exit 3 did not explain the pending hand-off" >&2
    exit 1
  }
  grep -Fq -- '--apply' "$scratch/pending.out" || {
    echo "self-test FAIL: the pending hand-off does not name the command that applies it" >&2
    exit 1
  }

  rm -f "$scratch/$patch_rel"
  write_workflow "$clean"
  run_guard 0 "$scratch/clean-no-patch.out"

  cp "$root/$patch_rel" "$scratch/$patch_rel"
  run_guard 1 "$scratch/stale-patch.out"
  grep -Fq 'still present' "$scratch/stale-patch.out" || {
    echo "self-test FAIL: a clean workflow still carrying the patch must name it stale" >&2
    exit 1
  }

  write_workflow "$stale"
  printf '# a patch for some other tree\n' >"$scratch/$patch_rel"
  run_guard 1 "$scratch/inapplicable.out"

  rm -f "$scratch/$patch_rel"
  run_guard 1 "$scratch/no-patch.out"

  write_workflow "$no_app"
  run_guard 1 "$scratch/no-app.out"

  write_workflow_without_xcode_input
  run_guard 1 "$scratch/missing-input.out"

  # --apply against the shipped workflow and the shipped patch: the hand-off is
  # only real if it patches the tree it ships against and leaves a tree the
  # guard passes. This is the state the credentialed actor commits.
  applied=$scratch/applied
  mkdir -p "$applied/.github/workflows" "$applied/.github/scripts"
  cp "$root/$workflow_rel" "$applied/$workflow_rel"
  cp "$root/$patch_rel" "$applied/$patch_rel"
  run_guard_at "$applied" 0 "$scratch/apply.out" --apply
  [ ! -f "$applied/$patch_rel" ] || {
    echo "self-test FAIL: --apply left $patch_rel behind" >&2
    exit 1
  }
  if grep -Fq 'Xcode_27' "$applied/$workflow_rel"; then
    echo "self-test FAIL: --apply left the versioned example in $workflow_rel" >&2
    exit 1
  fi
  grep -Fq '/Applications/Xcode.app' "$applied/$workflow_rel" || {
    echo "self-test FAIL: --apply did not install the non-versioned example" >&2
    exit 1
  }
  run_guard_at "$applied" 0 "$scratch/apply-guard.out"

  # --apply refuses when there is no patch, and does not consume one that does
  # not apply to the workflow in front of it.
  run_guard_at "$applied" 1 "$scratch/apply-no-patch.out" --apply
  refused=$scratch/refused
  mkdir -p "$refused/.github/workflows" "$refused/.github/scripts"
  cp "$root/$workflow_rel" "$refused/$workflow_rel"
  printf '# a patch for some other tree\n' >"$refused/$patch_rel"
  run_guard_at "$refused" 1 "$scratch/apply-refused.out" --apply
  [ -f "$refused/$patch_rel" ] || {
    echo "self-test FAIL: --apply removed a patch it could not apply" >&2
    exit 1
  }

  echo "self-test: OK (pending, clean, stale patch, inapplicable patch, no patch, no .app example, missing input, apply, apply without patch, apply refusing an inapplicable patch)"
  exit 0
fi

if [ "$apply_patch" = true ]; then
  apply_pending_patch
  exit 0
fi

if [ ! -f "$root/$workflow_rel" ]; then
  echo "FAIL [ios-release-xcode-path]: $workflow_rel is missing -- cannot verify the xcode_path example" >&2
  exit 1
fi

description=$(extract_description "$root/$workflow_rel")
if [ -z "$description" ]; then
  echo "FAIL [ios-release-xcode-path]: $workflow_rel has no workflow_dispatch xcode_path description -- cannot verify the example (#2098)" >&2
  exit 1
fi

if names_versioned_bundle "$description"; then
  if [ ! -f "$root/$patch_rel" ]; then
    echo "FAIL [ios-release-xcode-path]: $workflow_rel documents xcode_path with a versioned Xcode bundle and $patch_rel is absent -- restore the hand-off or fix the description (#2098)" >&2
    echo "  description: $description" >&2
    exit 1
  fi
  if ! patch_applies; then
    echo "FAIL [ios-release-xcode-path]: $workflow_rel documents xcode_path with a versioned Xcode bundle and $patch_rel no longer applies -- the workflow moved under the patch; regenerate it (#2098)" >&2
    echo "  description: $description" >&2
    exit 1
  fi
  echo "PENDING [ios-release-xcode-path]: $workflow_rel still documents xcode_path with a versioned Xcode bundle; $patch_rel applies and is waiting for a credential with workflows: write -- run '$0 --apply' (or 'bash .github/scripts/ios-release-xcode-path.sh --apply'), then commit the edited workflow and the deleted patch in one commit (#2098)" >&2
  exit 3
fi

if [ -f "$root/$patch_rel" ]; then
  echo "FAIL [ios-release-xcode-path]: $workflow_rel already satisfies the contract but $patch_rel is still present -- delete the patch in the same commit that applies it (#2098)" >&2
  exit 1
fi

if ! names_absolute_app "$description"; then
  echo "FAIL [ios-release-xcode-path]: $workflow_rel documents xcode_path without an absolute .app example the runner has (e.g. /Applications/Xcode.app) (#2098)" >&2
  echo "  description: $description" >&2
  exit 1
fi

echo "ok [ios-release-xcode-path]: $workflow_rel documents xcode_path with a non-versioned absolute .app example"
exit 0
