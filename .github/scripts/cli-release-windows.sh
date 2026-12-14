#!/usr/bin/env bash
# Ensure the CLI release workflow builds Windows binaries.
#
# #2033: `cli-release.yml` cross-compiles linux and darwin only, although its
# build step already suffixes `.exe` for windows and the README plus
# deploy/install-cli.sh / deploy/self-hosted/install-online.sh download
# `memory-cli-windows-<arch>.zip`. Windows users therefore had to build from
# source with Go.
#
# WHERE IT RUNS. scripts/preflight/all.sh, i.e. the branch-protection-required
# `ci` job. This lane's GitHub App installation token has no `workflows`
# permission -- a push touching .github/workflows/** is refused by the remote --
# so the matrix/archive/verify hunks are handed off as
# .github/scripts/cli-release-windows.patch, the same route the promotion-*
# and ios-release-xcode-path hand-offs take.
#
# Exit codes:
#   0  the workflow builds windows/amd64 and windows/arm64 and no patch is left
#   3  the workflow still lacks the Windows entries and the shipped patch
#      applies to it: a PENDING hand-off, not a pass
#   1  a violation the hand-off cannot fix: no patch, a patch that no longer
#      applies (the workflow moved under it), or a workflow that is already
#      fixed but still carries the patch
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
workflow_rel=.github/workflows/cli-release.yml
patch_rel=.github/scripts/cli-release-windows.patch
workflow="$root/$workflow_rel"
patch="$root/$patch_rel"

if [ ! -f "$workflow" ]; then
  echo "ERROR: $workflow_rel is missing"
  exit 1
fi

# True when the build-cross matrix carries both Windows architectures. Reads
# the `goos:`/`goarch:` pair as a tiny state machine: a goos line starts a
# candidate entry and the matching goarch line confirms it, so a windows entry
# for the wrong arch (or an arch from a darwin entry) cannot satisfy it.
has_windows_matrix() {
  awk '
    /^[[:space:]]*-?[[:space:]]*goos:[[:space:]]*windows[[:space:]]*$/ { want = 1; next }
    /^[[:space:]]*-?[[:space:]]*goos:/ { want = 0; next }
    want && /^[[:space:]]*goarch:[[:space:]]*amd64[[:space:]]*$/ { amd64 = 1; want = 0; next }
    want && /^[[:space:]]*goarch:[[:space:]]*arm64[[:space:]]*$/ { arm64 = 1; want = 0; next }
    END { exit !(amd64 && arm64) }
  ' "$1"
}

if has_windows_matrix "$workflow"; then
  if [ -f "$patch" ]; then
    echo "ERROR: $workflow_rel already builds Windows binaries but $patch_rel is still present"
    echo "  Delete the applied hand-off patch."
    exit 1
  fi
  echo "cli-release-windows: OK ($workflow_rel builds windows/amd64 and windows/arm64)"
  exit 0
fi

if [ ! -f "$patch" ]; then
  echo "ERROR: $workflow_rel has no windows/amd64 + windows/arm64 matrix entries"
  echo "  and the hand-off patch is absent; add them to the build-cross matrix."
  exit 1
fi

if (cd "$root" && git apply --check "$patch_rel" >/dev/null 2>&1); then
  echo "cli-release-windows: PENDING -- $workflow_rel still has no Windows matrix"
  echo "  Apply $patch_rel from a lane with workflows: write."
  exit 3
fi

echo "ERROR: $workflow_rel has no Windows matrix and $patch_rel no longer applies"
echo "  (the workflow moved under it); regenerate the hand-off patch."
exit 1
