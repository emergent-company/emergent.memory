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
# patch and deletes it in one step, so the only thing left for an actor with
# `workflows: write` is the commit and the push. The pending output names that
# command, so the hand-off is not an artifact nothing runs. Because a credential
# that cannot push .github/workflows/** can still push .github/scripts/**, both
# the patch and a script taken from an untrusted branch are untrusted input to
# the credentialed lane: the pending output requires running a copy of this
# script extracted from the protected `main` branch with `--root .`, never the
# branch-controlled copy. --apply refuses a patch
# whose only target is not $workflow_rel, applies it to a scratch copy, and
# installs the result only when the sole change to the workflow is the
# xcode_path description (one hunk replacing that one line with a
# contract-satisfying value). A patch that carries a second hunk -- in the
# workflow itself or any other file -- is never applied, so a workflow
# permission or secret change cannot ride along on the hand-off.
#
# Exit codes:
#   0  the workflow satisfies the contract and no patch is left behind (with
#      --apply: the patch was applied and removed)
#   3  the workflow still names a versioned bundle and the shipped patch
#      applies to it: a PENDING hand-off, not a pass (all.sh prints PENDING,
#      never PASSED)
#   1  a violation the hand-off cannot fix: no patch, a patch that no longer
#      applies (the workflow moved under it), a patch that touches any file
#      other than the workflow, a patch whose effect is anything more than the
#      one-line xcode_path description, an input without the description, or a
#      workflow that is already clean but still carries the patch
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

if [ -z "$root" ]; then
  root=$(cd "$(dirname "$script")/../.." && pwd)
else
  root_arg=$root
  if ! root=$(cd "$root_arg" && pwd); then
    echo "ERROR: --root '$root_arg' is not a directory" >&2
    exit 2
  fi
fi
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

# Every path the patch would touch, with -p1 applied, one per line. `git apply
# --numstat -z` understands both git and plain unified diffs, works outside a
# repository so it runs against the self-test fixtures, and NUL-terminates each
# record so a path containing whitespace is not split. A patch that cannot be
# parsed yields nothing and the caller refuses it.
patch_targets() {
  (cd "$root" && git apply --numstat -z -- "$patch_rel" 2>/dev/null) |
    tr '\0' '\n' |
    awk -F '\t' 'NF >= 3 { print $3 }' || true
}

# The hand-off is only ever the one-line xcode_path hunk. `.github/scripts/**`
# is pushable without `workflows: write`, while `.github/workflows/**` is not,
# so applying a patch without checking its targets would let anyone who can
# edit the patch edit a workflow through the credentialed lane that runs
# --apply. Refuse unless exactly one file is touched and it is $workflow_rel.
patch_is_scoped_to_workflow() {
  local targets count
  targets=$(patch_targets)
  count=$(printf '%s\n' "$targets" | grep -c . || true)
  [ "$count" -eq 1 ] && [ "$targets" = "$workflow_rel" ]
}

# True when a workflow file satisfies the contract. Used to validate the
# patched candidate before it can replace the tracked workflow.
workflow_satisfies_contract() {
  local description
  description=$(extract_description "$1")
  [ -n "$description" ] || return 1
  ! names_versioned_bundle "$description" || return 1
  names_absolute_app "$description"
}

# True when $candidate is $orig with exactly one line changed -- the xcode_path
# description -- and the result satisfies the contract.
#
# A file-scope check is not enough: `git apply --numstat` reports one record per
# file, so a patch that keeps the shipped description hunk and adds a second
# hunk *in the same workflow* (say `permissions: write-all`, a `pull_request_
# target` trigger, or a step that prints a secret) still has one target and
# would otherwise be installed. Because .github/scripts/** is pushable without
# `workflows: write`, that patch is untrusted: compare orig with candidate and
# require a single hunk whose only removed and added lines are exactly the two
# description values. Anything else is refused.
patch_is_only_description_change() {
  local orig=$1 candidate=$2 changes orig_desc cand_desc removed added
  orig_desc=$(extract_description "$orig")
  cand_desc=$(extract_description "$candidate")
  [ -n "$orig_desc" ] && [ -n "$cand_desc" ] || return 1

  # The pre-state is the PENDING one, and the candidate must pass the guard that
  # a credential will run after it commits.
  names_versioned_bundle "$orig_desc" || return 1
  workflow_satisfies_contract "$candidate" || return 1

  changes=$(diff -u "$orig" "$candidate" || true)
  [ "$(printf '%s\n' "$changes" | grep -c '^@@' || true)" -eq 1 ] || return 1
  [ "$(printf '%s\n' "$changes" | grep -c '^-[^-]' || true)" -eq 1 ] || return 1
  [ "$(printf '%s\n' "$changes" | grep -c '^+[^+]' || true)" -eq 1 ] || return 1

  removed=$(printf '%s\n' "$changes" | grep '^-[^-]' |
    sed -e 's/^-//' -e 's/^[[:space:]]*description:[[:space:]]*//' -e 's/[[:space:]]*$//')
  added=$(printf '%s\n' "$changes" | grep '^+[^+]' |
    sed -e 's/^+//' -e 's/^[[:space:]]*description:[[:space:]]*//' -e 's/[[:space:]]*$//')
  [ "$removed" = "$(printf '%s' "$orig_desc" | sed 's/[[:space:]]*$//')" ] || return 1
  [ "$added" = "$(printf '%s' "$cand_desc" | sed 's/[[:space:]]*$//')" ] || return 1
}

# Apply the patch to a scratch copy of the workflow and accept it only when the
# sole change is the xcode_path description. Nothing outside the scratch
# directory is touched.
patch_applies() {
  patch_is_scoped_to_workflow || return 1
  local scratch
  scratch=$(mktemp -d) || return 1
  mkdir -p "$scratch/$(dirname "$workflow_rel")"
  cp "$root/$workflow_rel" "$scratch/$workflow_rel"
  if (cd "$scratch" && patch -p1 --batch --forward --silent <"$root/$patch_rel" >/dev/null 2>&1) &&
    patch_is_only_description_change "$root/$workflow_rel" "$scratch/$workflow_rel"; then
    rm -rf "$scratch"
    return 0
  fi
  rm -rf "$scratch"
  return 1
}

# The executable half of the hand-off. A PENDING guard that only names a patch
# is a to-do nothing runs (#2106); --apply performs the edit and removes the
# patch so the credentialed actor has nothing left but the commit and push.
# It never mutates the tree it was pointed at until the result is known to be
# good: patch --batch --forward skips hunks that no longer apply, so a failed
# run would otherwise leave a half-patched workflow for the actor to commit.
apply_pending_patch() {
  if [ ! -f "$root/$patch_rel" ]; then
    echo "FAIL [ios-release-xcode-path]: $patch_rel is absent -- nothing to apply (#2098)" >&2
    return 1
  fi

  local targets
  targets=$(patch_targets)
  if ! patch_is_scoped_to_workflow; then
    echo "FAIL [ios-release-xcode-path]: $patch_rel must touch only $workflow_rel, but it touches: ${targets:-<nothing it can parse>} -- refusing to apply it (#2106)" >&2
    return 1
  fi

  local scratch
  scratch=$(mktemp -d) || return 1
  mkdir -p "$scratch/$(dirname "$workflow_rel")"
  cp "$root/$workflow_rel" "$scratch/$workflow_rel"
  if ! (cd "$scratch" && patch -p1 --batch --forward --silent <"$root/$patch_rel" >/dev/null 2>&1); then
    rm -rf "$scratch"
    echo "FAIL [ios-release-xcode-path]: $patch_rel does not apply to $workflow_rel -- regenerate it if the workflow moved, or delete it if the description is already fixed (#2098)" >&2
    return 1
  fi
  if ! patch_is_only_description_change "$root/$workflow_rel" "$scratch/$workflow_rel"; then
    rm -rf "$scratch"
    echo "FAIL [ios-release-xcode-path]: $patch_rel changes more than the xcode_path description of $workflow_rel, or leaves it failing the contract -- refusing to apply it (#2106)" >&2
    return 1
  fi

  cp "$scratch/$workflow_rel" "$root/$workflow_rel"
  rm -rf "$scratch"
  if ! workflow_satisfies_contract "$root/$workflow_rel"; then
    echo "FAIL [ios-release-xcode-path]: $workflow_rel fails the contract after --apply -- restore it; $patch_rel was kept (#2098)" >&2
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
  grep -Fq -- 'origin/main:.github/scripts/ios-release-xcode-path.sh' "$scratch/pending.out" &&
    grep -Fq -- '/tmp/ios-release-xcode-path.sh --apply --root .' "$scratch/pending.out" || {
    echo "self-test FAIL: the pending hand-off does not name the trusted-copy --apply command" >&2
    exit 1
  }

  # The trusted-copy remediation runs the script from /tmp with `--root .`
  # from inside the repo, so a relative --root must work for PENDING and --apply.
  relative=$scratch/relative
  mkdir -p "$relative/.github/workflows" "$relative/.github/scripts"
  cp "$root/$workflow_rel" "$relative/$workflow_rel"
  cp "$root/$patch_rel" "$relative/$patch_rel"
  rc=0
  (cd "$relative" && bash "$script" --root . >"$scratch/relative-pending.out" 2>&1) || rc=$?
  if [ "$rc" -ne 3 ]; then
    echo "self-test FAIL: relative --root . PENDING exited $rc, want 3" >&2
    cat "$scratch/relative-pending.out" >&2
    exit 1
  fi
  rc=0
  (cd "$relative" && bash "$script" --apply --root . >"$scratch/relative-apply.out" 2>&1) || rc=$?
  if [ "$rc" -ne 0 ]; then
    echo "self-test FAIL: relative --root . --apply exited $rc, want 0" >&2
    cat "$scratch/relative-apply.out" >&2
    exit 1
  fi
  [ ! -f "$relative/$patch_rel" ] || {
    echo "self-test FAIL: relative --root . --apply left $patch_rel behind" >&2
    exit 1
  }
  ! grep -Fq 'Xcode_27' "$relative/$workflow_rel" || {
    echo "self-test FAIL: relative --root . --apply left the versioned example" >&2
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

  # A patch shipped from .github/scripts/** can be pushed without the
  # `workflows` permission, so --apply must not run hunks against any other
  # file even when the workflow hunk applies. Refuse and leave the tree alone.
  extra=$scratch/extra-target
  mkdir -p "$extra/.github/workflows" "$extra/.github/scripts"
  cp "$root/$workflow_rel" "$extra/$workflow_rel"
  {
    cat "$root/$patch_rel"
    cat <<'EOF'
diff --git a/.github/workflows/release.yml b/.github/workflows/release.yml
--- a/.github/workflows/release.yml
+++ b/.github/workflows/release.yml
@@ -1,1 +1,2 @@
 name: release
+permissions: write-all
EOF
  } >"$extra/$patch_rel"
  run_guard_at "$extra" 1 "$scratch/apply-extra-target.out" --apply
  grep -Fq 'must touch only' "$scratch/apply-extra-target.out" || {
    echo "self-test FAIL: --apply did not explain the extra patch target" >&2
    exit 1
  }
  [ -f "$extra/$patch_rel" ] || {
    echo "self-test FAIL: --apply consumed a patch with an extra target" >&2
    exit 1
  }
  grep -Fq 'Xcode_27' "$extra/$workflow_rel" || {
    echo "self-test FAIL: --apply mutated the workflow before refusing the extra target" >&2
    exit 1
  }
  # Such a patch must not be reported as a PENDING hand-off either.
  run_guard_at "$extra" 1 "$scratch/extra-target-pending.out"
  ! grep -Fq 'PENDING' "$scratch/extra-target-pending.out" || {
    echo "self-test FAIL: a patch with an extra target was reported as a PENDING hand-off" >&2
    exit 1
  }

  # A second hunk *in the same workflow* still leaves one --numstat target, so a
  # file-scope check alone would pass it to the credentialed lane. --apply must
  # compare the patched candidate with the original and refuse anything beyond
  # the one-line xcode_path description, leaving the tree untouched.
  same=$scratch/same-file
  mkdir -p "$same/.github/workflows" "$same/.github/scripts"
  cp "$root/$workflow_rel" "$same/$workflow_rel"
  {
    head -4 "$root/$patch_rel"
    cat <<'EOF'
@@ -1,1 +1,2 @@
 on:
+  permissions: write-all
EOF
    tail -n +5 "$root/$patch_rel"
  } >"$same/$patch_rel"
  run_guard_at "$same" 1 "$scratch/apply-same-file.out" --apply
  grep -Fq 'changes more than the xcode_path description' "$scratch/apply-same-file.out" || {
    echo "self-test FAIL: --apply did not explain the same-workflow extra hunk" >&2
    exit 1
  }
  [ -f "$same/$patch_rel" ] || {
    echo "self-test FAIL: --apply consumed a patch with a same-workflow extra hunk" >&2
    exit 1
  }
  grep -Fq 'Xcode_27.1' "$same/$workflow_rel" || {
    echo "self-test FAIL: --apply mutated the workflow before refusing a same-workflow extra hunk" >&2
    exit 1
  }
  ! grep -Fq 'permissions: write-all' "$same/$workflow_rel" || {
    echo "self-test FAIL: a same-workflow extra hunk leaked into $workflow_rel" >&2
    exit 1
  }
  run_guard_at "$same" 1 "$scratch/same-file-pending.out"
  ! grep -Fq 'PENDING' "$scratch/same-file-pending.out" || {
    echo "self-test FAIL: a same-workflow extra hunk was reported as a PENDING hand-off" >&2
    exit 1
  }

  # A patch that applies but leaves the workflow violating the contract must be
  # refused without being installed or consumed.
  wrong=$scratch/wrong-result
  mkdir -p "$wrong/.github/workflows" "$wrong/.github/scripts"
  cp "$root/$workflow_rel" "$wrong/$workflow_rel"
  sed 's|/Applications/Xcode\.app|/Applications/Xcode_27.2.app|' "$root/$patch_rel" >"$wrong/$patch_rel"
  run_guard_at "$wrong" 1 "$scratch/apply-wrong-result.out" --apply
  grep -Fq 'changes more than the xcode_path description' "$scratch/apply-wrong-result.out" || {
    echo "self-test FAIL: --apply did not explain the contract failure" >&2
    exit 1
  }
  [ -f "$wrong/$patch_rel" ] || {
    echo "self-test FAIL: --apply consumed a patch whose result fails the contract" >&2
    exit 1
  }
  grep -Fq 'Xcode_27.1' "$wrong/$workflow_rel" || {
    echo "self-test FAIL: --apply installed a workflow that fails the contract" >&2
    exit 1
  }

  echo "self-test: OK (pending, clean, stale patch, inapplicable patch, no patch, no .app example, missing input, apply, apply without patch, apply refusing an inapplicable patch, apply refusing an extra target, apply refusing a same-workflow extra hunk, apply refusing a contract-breaking result)"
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
    echo "FAIL [ios-release-xcode-path]: $workflow_rel documents xcode_path with a versioned Xcode bundle and $patch_rel does not apply to it alone, or changes more than that one description line -- the workflow moved under the patch or the patch carries another change; regenerate it (#2098)" >&2
    echo "  description: $description" >&2
    exit 1
  fi
  echo "PENDING [ios-release-xcode-path]: $workflow_rel still documents xcode_path with a versioned Xcode bundle; $patch_rel applies and is waiting for a credential with workflows: write -- run a trusted copy of this script from the protected main branch, never the branch-controlled .github/scripts copy: git show origin/main:.github/scripts/ios-release-xcode-path.sh > /tmp/ios-release-xcode-path.sh && bash /tmp/ios-release-xcode-path.sh --apply --root ., then commit the edited workflow and the deleted patch in one commit (#2098)" >&2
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
